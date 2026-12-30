package cloud

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"
	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/host"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/mongodb/grip"
	"github.com/pkg/errors"
)

// STSManager is an interface which handles STS operations.
// It's main purpose is to expose a friendly API for our own API server.
type STSManager interface {
	// AssumeRole gets the credentials for a role as the given task.
	AssumeRole(ctx context.Context, taskID, hostID string, opts AssumeRoleOptions) (AssumeRoleCredentials, error)
	// GetCallerIdentityARN gets the caller identity's ARN.
	GetCallerIdentityARN(ctx context.Context) (string, error)
}

// GetSTSManager returns either a real or mock STSManager.
func GetSTSManager(mock bool) STSManager {
	var client AWSClient = &awsClientImpl{}
	if mock {
		client = &awsClientMock{}
	}

	return &stsManagerImpl{
		client: client,
	}
}

type stsManagerImpl struct {
	client AWSClient
}

// AssumeRoleOptions are the options for assuming a role.
// Some internal options are not present and are set by the manager
// (e.g. the external ID).
type AssumeRoleOptions struct {
	// RoleARN is the Amazon Resource Name (ARN) of the role to assume.
	RoleARN string
	// Policy is an optional field that can be used to restrict the permissions.
	Policy *string
	// DurationSeconds is an optional field of the duration of the role session.
	// It defaults to 15 minutes.
	DurationSeconds *int32
	// UseDebug indicates whether the debug prefix on the external ID will be used.
	UseDebug bool
	// TagWorkloadIdentity indicates whether the role session should be tagged
	// with the task's workload identity.
	TagWorkloadIdentity bool
	// IsSourceCache indicates the assumption is for the source cache role, which
	// uses the fixed external ID rather than the task-computed one.
	IsSourceCache bool
}

// AssumeRoleCredentials are the credentials to be returned from
// assuming a role.
type AssumeRoleCredentials struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	Expiration      time.Time

	// ExternalID is the external ID used to assume the role.
	ExternalID string
}

// AssumeRole gets the credentials for a role as the given task. It handles
// the AWS API call and generating the ExternalID for the request.
func (s *stsManagerImpl) AssumeRole(ctx context.Context, taskID, hostID string, opts AssumeRoleOptions) (AssumeRoleCredentials, error) {
	if err := s.setupClient(ctx); err != nil {
		return AssumeRoleCredentials{}, errors.Wrap(err, "creating AWS client")
	}
	t, err := task.FindOneId(ctx, taskID)
	if err != nil {
		return AssumeRoleCredentials{}, errors.Wrapf(err, "finding task '%s'", taskID)
	}
	if t == nil {
		return AssumeRoleCredentials{}, fmt.Errorf("task '%s' not found", taskID)
	}
	p, err := model.GetProjectRefForTask(ctx, taskID)
	if err != nil {
		return AssumeRoleCredentials{}, errors.Wrapf(err, "getting project '%s' for task '%s'", t.Project, taskID)
	}
	if p == nil {
		return AssumeRoleCredentials{}, fmt.Errorf("project '%s' not found for task '%s'", t.Project, taskID)
	}

	dbHost, err := host.FindOneId(ctx, hostID)
	if err != nil {
		return AssumeRoleCredentials{}, errors.Wrapf(err, "finding host '%s'", hostID)
	}
	if dbHost == nil {
		return AssumeRoleCredentials{}, fmt.Errorf("host '%s' not found", hostID)
	}

	var externalID string
	if opts.IsSourceCache {
		externalID = evergreen.SourceCacheExternalID
	} else {
		externalID = CreateExternalID(t, p, opts.UseDebug || dbHost.IsDebug)
	}
	creds, err := s.assumeRole(ctx, externalID, createRoleSessionName(t), createSessionTags(t, opts), opts)
	if err != nil {
		return AssumeRoleCredentials{}, errors.Wrapf(err, "assuming role: '%v'", err)
	}
	return AssumeRoleCredentials{
		AccessKeyID:     *creds.Credentials.AccessKeyId,
		SecretAccessKey: *creds.Credentials.SecretAccessKey,
		SessionToken:    *creds.Credentials.SessionToken,
		Expiration:      *creds.Credentials.Expiration,
		ExternalID:      externalID,
	}, nil
}

func (s *stsManagerImpl) assumeRole(ctx context.Context, externalID, sessionName string, tags []ststypes.Tag, opts AssumeRoleOptions) (*sts.AssumeRoleOutput, error) {
	output, err := s.client.AssumeRole(ctx, &sts.AssumeRoleInput{
		RoleArn:         &opts.RoleARN,
		Policy:          opts.Policy,
		DurationSeconds: opts.DurationSeconds,
		ExternalId:      aws.String(externalID),
		RoleSessionName: aws.String(sessionName),
		Tags:            tags,
	})
	if err != nil {
		return nil, errors.Wrapf(err, "assuming role")
	}
	if err := validateAssumeRoleOutput(output); err != nil {
		return nil, errors.Wrap(err, "validating assume role output")
	}
	return output, nil
}

func (s *stsManagerImpl) setupClient(ctx context.Context) error {
	return s.client.Create(ctx, "", evergreen.DefaultEC2Region)
}

// GetCallerIdentityARN gets the caller identity's ARN.
func (s *stsManagerImpl) GetCallerIdentityARN(ctx context.Context) (string, error) {
	if err := s.setupClient(ctx); err != nil {
		return "", errors.Wrapf(err, "creating AWS client")
	}
	output, err := s.client.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return "", errors.Wrapf(err, "assuming role")
	}
	if output.Arn == nil {
		return "", errors.New("caller identity ARN is nil")
	}
	return *output.Arn, nil
}

// CreateExternalID returns the STS external ID used to assume roles on behalf
// of the given task.
// The external ID is used as a trust boundary for the AssumeRole call. It is an
// unconfigurable computed value from the task's properties to avoid the
// confused deputy problem since Evergreen assumes many roles on behalf of
// tasks.
func CreateExternalID(task *task.Task, projectRef *model.ProjectRef, isDebug bool) string {
	externalID := createExternalIDHelper(task, projectRef)
	if isDebug {
		return model.DebugExternalIDPrefix + externalID
	}
	return externalID
}

func createExternalIDHelper(task *task.Task, projectRef *model.ProjectRef) string {
	if projectRef.IsUntracked() {
		return fmt.Sprintf("%s%s-%s", model.UntrackedExternalIDPrefix, projectRef.RepoRefId, task.Requester)
	}
	return fmt.Sprintf("%s-%s", task.Project, task.Requester)

}

// createSessionTags returns the session tags attached to the assumed role
// session so that role policies can target the task's workload identity. Tags
// are only set when requested, and never for the source cache role.
func createSessionTags(t *task.Task, opts AssumeRoleOptions) []ststypes.Tag {
	if !opts.TagWorkloadIdentity || opts.IsSourceCache {
		return nil
	}

	const (
		sessionTagVersionID = "version_id"
		sessionTagTaskID    = "task_id"
		sessionTagBuildID   = "build_id"
	)

	return []ststypes.Tag{
		{Key: aws.String(sessionTagVersionID), Value: aws.String(t.Version)},
		{Key: aws.String(sessionTagTaskID), Value: aws.String(t.Id)},
		{Key: aws.String(sessionTagBuildID), Value: aws.String(t.BuildId)},
	}
}

// createRoleSessionName returns a human-readable session name that follows
// AWS naming conventions.
// https://docs.aws.amazon.com/STS/latest/APIReference/API_AssumeRole.html#API_AssumeRole_RequestParameters
func createRoleSessionName(task *task.Task) string {
	sessionName := fmt.Sprintf("%s-%s-%s", task.Project, task.BuildVariant, task.DisplayName)
	sessionName = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			return r
		case strings.ContainsRune("+=,.@-", r):
			return r
		default:
			return '-'
		}
	}, sessionName)
	if len(sessionName) > 64 {
		return sessionName[:64]
	}
	return sessionName
}

func validateAssumeRoleOutput(assumeRole *sts.AssumeRoleOutput) error {
	if assumeRole == nil || assumeRole.Credentials == nil {
		return errors.New("assume role output is nil")
	}
	catcher := grip.NewBasicCatcher()
	catcher.NewWhen(assumeRole.Credentials.AccessKeyId == nil, "access key ID is nil")
	catcher.NewWhen(assumeRole.Credentials.SecretAccessKey == nil, "secret access key is nil")
	catcher.NewWhen(assumeRole.Credentials.SessionToken == nil, "session token is nil")
	catcher.NewWhen(assumeRole.Credentials.Expiration == nil, "expiration is nil")
	return catcher.Resolve()
}
