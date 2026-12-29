package cloud

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/db"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/host"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/utility"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAssumeRole(t *testing.T) {
	versionID := "bersion_id_1"
	buildID := "build_id_1"
	taskID := "task_id"
	hostID := "host_id"
	projectID := "project_id"
	repoRefID := "repo_ref_id"
	requester := "requester"
	taskDisplayName := "display name"
	buildVariant := "build_variant"
	sessionName := "project-id-build-variant-display-name"

	roleARN := "role_arn"
	policy := "policy"
	externalID := fmt.Sprintf("%s-%s", projectID, requester)
	externalIDUntracked := fmt.Sprintf("untracked-%s-%s", repoRefID, requester)
	externalIDDebug := fmt.Sprintf("debug-%s-%s", projectID, requester)
	externalIDDebugUntracked := fmt.Sprintf("debug-untracked-%s-%s", repoRefID, requester)

	testCases := map[string]func(t *testing.T, manager STSManager, awsClientMock *awsClientMock){
		"InvalidTask": func(t *testing.T, manager STSManager, awsClientMock *awsClientMock) {
			h := host.Host{Id: hostID, IsDebug: false}
			require.NoError(t, h.Insert(t.Context()))
			_, err := manager.AssumeRole(t.Context(), taskID, hostID, AssumeRoleOptions{
				RoleARN: roleARN,
				Policy:  &policy,
			})
			require.ErrorContains(t, err, fmt.Sprintf("task '%s' not found", taskID))
		},
		"InvalidHost": func(t *testing.T, manager STSManager, awsClientMock *awsClientMock) {
			task := task.Task{Id: taskID, Project: projectID, Requester: requester}
			require.NoError(t, task.Insert(t.Context()))
			project := model.ProjectRef{Id: projectID, RepoRefId: repoRefID}
			require.NoError(t, project.Insert(t.Context()))
			repoRef := model.RepoRef{ProjectRef: model.ProjectRef{Id: repoRefID}}
			require.NoError(t, repoRef.Replace(t.Context()))
			_, err := manager.AssumeRole(t.Context(), taskID, hostID, AssumeRoleOptions{
				RoleARN: roleARN,
				Policy:  &policy,
			})
			require.ErrorContains(t, err, fmt.Sprintf("host '%s' not found", hostID))
		},
		"Success": func(t *testing.T, manager STSManager, awsClientMock *awsClientMock) {
			task := task.Task{Id: taskID, Project: projectID, Requester: requester, DisplayName: taskDisplayName, BuildVariant: buildVariant, Version: versionID, BuildId: buildID}
			require.NoError(t, task.Insert(t.Context()))
			project := model.ProjectRef{Id: projectID, RepoRefId: repoRefID}
			require.NoError(t, project.Insert(t.Context()))
			// Only being attached to a repo shouldn't affect the outcome, since
			// the project ref is a tracked branch.
			repoRef := model.RepoRef{ProjectRef: model.ProjectRef{Id: repoRefID}}
			require.NoError(t, repoRef.Replace(t.Context()))
			h := host.Host{Id: hostID, IsDebug: false}
			require.NoError(t, h.Insert(t.Context()))

			creds, err := manager.AssumeRole(t.Context(), taskID, hostID, AssumeRoleOptions{
				RoleARN:             roleARN,
				Policy:              &policy,
				DurationSeconds:     aws.Int32(int32(time.Hour.Seconds())),
				TagWorkloadIdentity: true,
			})
			require.NoError(t, err)
			// Return credentials
			assert.Equal(t, "access_key", creds.AccessKeyID)
			assert.Equal(t, "secret_key", creds.SecretAccessKey)
			assert.Equal(t, "session_token", creds.SessionToken)
			assert.WithinDuration(t, time.Now().Add(time.Hour), creds.Expiration, time.Second/4)

			// Mock implementation received the correct input from the manager.
			assert.Equal(t, roleARN, utility.FromStringPtr(awsClientMock.AssumeRoleInput.RoleArn))
			assert.Equal(t, policy, utility.FromStringPtr(awsClientMock.AssumeRoleInput.Policy))
			assert.Equal(t, externalID, utility.FromStringPtr(awsClientMock.AssumeRoleInput.ExternalId))
			assert.Equal(t, sessionName, utility.FromStringPtr(awsClientMock.AssumeRoleInput.RoleSessionName))

			tags := make(map[string]string)

			for _, tag := range awsClientMock.AssumeRoleInput.Tags {
				tags[utility.FromStringPtr(tag.Key)] = utility.FromStringPtr(tag.Value)
			}

			assert.Equal(t, map[string]string{
				"version_id": versionID,
				"task_id":    taskID,
				"build_id":   buildID,
			}, tags)
		},
		"NoTagsUnlessRequested": func(t *testing.T, manager STSManager, awsClientMock *awsClientMock) {
			task := task.Task{Id: taskID, Project: projectID, Requester: requester, Version: versionID, BuildId: buildID}
			require.NoError(t, task.Insert(t.Context()))
			project := model.ProjectRef{Id: projectID, RepoRefId: repoRefID}
			require.NoError(t, project.Insert(t.Context()))
			repoRef := model.RepoRef{ProjectRef: model.ProjectRef{Id: repoRefID}}
			require.NoError(t, repoRef.Replace(t.Context()))
			h := host.Host{Id: hostID}
			require.NoError(t, h.Insert(t.Context()))

			_, err := manager.AssumeRole(t.Context(), taskID, hostID, AssumeRoleOptions{RoleARN: roleARN})
			require.NoError(t, err)
			assert.Empty(t, awsClientMock.AssumeRoleInput.Tags)
		},
		"SourceCacheUsesTheFixedExternalID": func(t *testing.T, manager STSManager, awsClientMock *awsClientMock) {
			task := task.Task{Id: taskID, Project: projectID, Requester: requester}
			require.NoError(t, task.Insert(t.Context()))
			project := model.ProjectRef{Id: projectID, RepoRefId: repoRefID}
			require.NoError(t, project.Insert(t.Context()))
			repoRef := model.RepoRef{ProjectRef: model.ProjectRef{Id: repoRefID}}
			require.NoError(t, repoRef.Replace(t.Context()))
			// The fixed external ID wins even over the debug prefix.
			h := host.Host{Id: hostID, IsDebug: true}
			require.NoError(t, h.Insert(t.Context()))

			creds, err := manager.AssumeRole(t.Context(), taskID, hostID, AssumeRoleOptions{
				RoleARN:       roleARN,
				Policy:        &policy,
				IsSourceCache: true,
			})
			require.NoError(t, err)
			assert.Equal(t, roleARN, utility.FromStringPtr(awsClientMock.AssumeRoleInput.RoleArn))
			assert.Equal(t, evergreen.SourceCacheExternalID, utility.FromStringPtr(awsClientMock.AssumeRoleInput.ExternalId))
			assert.Equal(t, evergreen.SourceCacheExternalID, creds.ExternalID)
		},
		"Success/UntrackedBranch": func(t *testing.T, manager STSManager, awsClientMock *awsClientMock) {
			task := task.Task{Id: taskID, Project: projectID, Requester: requester}
			require.NoError(t, task.Insert(t.Context()))
			project := model.ProjectRef{
				Id:        projectID,
				RepoRefId: repoRefID,
				Enabled:   false,
				Hidden:    utility.TruePtr(),
			}
			require.True(t, project.IsUntracked())
			require.NoError(t, project.Insert(t.Context()))
			// Only being attached to a repo shouldn't affect the outcome, since
			// the project ref is a tracked branch.
			repoRef := model.RepoRef{ProjectRef: model.ProjectRef{Id: repoRefID}}
			require.NoError(t, repoRef.Replace(t.Context()))
			h := host.Host{Id: hostID, IsDebug: false}
			require.NoError(t, h.Insert(t.Context()))

			creds, err := manager.AssumeRole(t.Context(), taskID, hostID, AssumeRoleOptions{
				RoleARN:         roleARN,
				Policy:          &policy,
				DurationSeconds: aws.Int32(int32(time.Hour.Seconds())),
			})
			require.NoError(t, err)
			// Return credentials
			assert.Equal(t, "access_key", creds.AccessKeyID)
			assert.Equal(t, "secret_key", creds.SecretAccessKey)
			assert.Equal(t, "session_token", creds.SessionToken)
			assert.WithinDuration(t, time.Now().Add(time.Hour), creds.Expiration, time.Second/4)

			// Mock implementation received the correct input from the manager.
			assert.Equal(t, roleARN, utility.FromStringPtr(awsClientMock.AssumeRoleInput.RoleArn))
			assert.Equal(t, policy, utility.FromStringPtr(awsClientMock.AssumeRoleInput.Policy))
			assert.Equal(t, externalIDUntracked, utility.FromStringPtr(awsClientMock.AssumeRoleInput.ExternalId))
		},
		"Success/DebugHost": func(t *testing.T, manager STSManager, awsClientMock *awsClientMock) {
			task := task.Task{Id: taskID, Project: projectID, Requester: requester}
			require.NoError(t, task.Insert(t.Context()))
			project := model.ProjectRef{Id: projectID, RepoRefId: repoRefID}
			require.NoError(t, project.Insert(t.Context()))
			repoRef := model.RepoRef{ProjectRef: model.ProjectRef{Id: repoRefID}}
			require.NoError(t, repoRef.Replace(t.Context()))
			h := host.Host{Id: hostID, IsDebug: true}
			require.NoError(t, h.Insert(t.Context()))

			creds, err := manager.AssumeRole(t.Context(), taskID, hostID, AssumeRoleOptions{
				RoleARN:         roleARN,
				Policy:          &policy,
				DurationSeconds: aws.Int32(int32(time.Hour.Seconds())),
			})
			require.NoError(t, err)
			// Return credentials
			assert.Equal(t, "access_key", creds.AccessKeyID)
			assert.Equal(t, "secret_key", creds.SecretAccessKey)
			assert.Equal(t, "session_token", creds.SessionToken)
			assert.WithinDuration(t, time.Now().Add(time.Hour), creds.Expiration, time.Second/4)

			// Mock implementation received the correct input from the manager, with debug prefix.
			assert.Equal(t, roleARN, utility.FromStringPtr(awsClientMock.AssumeRoleInput.RoleArn))
			assert.Equal(t, policy, utility.FromStringPtr(awsClientMock.AssumeRoleInput.Policy))
			assert.Equal(t, externalIDDebug, utility.FromStringPtr(awsClientMock.AssumeRoleInput.ExternalId))
		},
		"UseDebugOverridesNonDebugHost": func(t *testing.T, manager STSManager, awsClientMock *awsClientMock) {
			task := task.Task{Id: taskID, Project: projectID, Requester: requester}
			require.NoError(t, task.Insert(t.Context()))
			project := model.ProjectRef{Id: projectID, RepoRefId: repoRefID}
			require.NoError(t, project.Insert(t.Context()))
			repoRef := model.RepoRef{ProjectRef: model.ProjectRef{Id: repoRefID}}
			require.NoError(t, repoRef.Replace(t.Context()))
			h := host.Host{Id: hostID, IsDebug: false}
			require.NoError(t, h.Insert(t.Context()))

			creds, err := manager.AssumeRole(t.Context(), taskID, hostID, AssumeRoleOptions{
				RoleARN:  roleARN,
				Policy:   &policy,
				UseDebug: true,
			})
			require.NoError(t, err)
			assert.NotEmpty(t, creds.AccessKeyID)
			assert.Equal(t, externalIDDebug, utility.FromStringPtr(awsClientMock.AssumeRoleInput.ExternalId))
		},
		"Success/DebugHost/UntrackedBranch": func(t *testing.T, manager STSManager, awsClientMock *awsClientMock) {
			task := task.Task{Id: taskID, Project: projectID, Requester: requester}
			require.NoError(t, task.Insert(t.Context()))
			project := model.ProjectRef{
				Id:        projectID,
				RepoRefId: repoRefID,
				Enabled:   false,
				Hidden:    utility.TruePtr(),
			}
			require.True(t, project.IsUntracked())
			require.NoError(t, project.Insert(t.Context()))
			repoRef := model.RepoRef{ProjectRef: model.ProjectRef{Id: repoRefID}}
			require.NoError(t, repoRef.Replace(t.Context()))
			h := host.Host{Id: hostID, IsDebug: true}
			require.NoError(t, h.Insert(t.Context()))

			creds, err := manager.AssumeRole(t.Context(), taskID, hostID, AssumeRoleOptions{
				RoleARN:         roleARN,
				Policy:          &policy,
				DurationSeconds: aws.Int32(int32(time.Hour.Seconds())),
			})
			require.NoError(t, err)
			// Return credentials
			assert.Equal(t, "access_key", creds.AccessKeyID)
			assert.Equal(t, "secret_key", creds.SecretAccessKey)
			assert.Equal(t, "session_token", creds.SessionToken)
			assert.WithinDuration(t, time.Now().Add(time.Hour), creds.Expiration, time.Second/4)

			// Mock implementation received the correct input from the manager, with debug prefix.
			assert.Equal(t, roleARN, utility.FromStringPtr(awsClientMock.AssumeRoleInput.RoleArn))
			assert.Equal(t, policy, utility.FromStringPtr(awsClientMock.AssumeRoleInput.Policy))
			assert.Equal(t, externalIDDebugUntracked, utility.FromStringPtr(awsClientMock.AssumeRoleInput.ExternalId))
		},
	}
	for tName, tCase := range testCases {
		t.Run(tName, func(t *testing.T) {
			require.NoError(t, db.ClearCollections(task.Collection, model.ProjectRefCollection, model.RepoRefCollection, host.Collection))

			manager := GetSTSManager(true)
			stsManagerImpl, ok := manager.(*stsManagerImpl)
			require.True(t, ok)
			awsClientMock, ok := stsManagerImpl.client.(*awsClientMock)
			require.True(t, ok)

			tCase(t, manager, awsClientMock)
		})
	}
}

func TestCreateRoleSessionName(t *testing.T) {
	testCases := map[string]struct {
		task            task.Task
		wantSessionName string
	}{
		"AllowedCharactersPassThroughUnchanged": {
			task:            task.Task{Project: "sys-perf", DisplayName: "compile", BuildVariant: "linux-64"},
			wantSessionName: "sys-perf-linux-64-compile",
		},
		"DisallowedCharactersAreReplacedWithHyphens": {
			task:            task.Task{Project: "project_id", DisplayName: "display name", BuildVariant: "variant.2"},
			wantSessionName: "project-id-variant.2-display-name",
		},
		"NamesLongerThan64CharactersAreTruncated": {
			task:            task.Task{Project: "p", DisplayName: strings.Repeat("a", 100), BuildVariant: "b"},
			wantSessionName: fmt.Sprintf("p-b-%s", strings.Repeat("a", 60)),
		},
	}
	for tName, tCase := range testCases {
		t.Run(tName, func(t *testing.T) {
			assert.Equal(t, tCase.wantSessionName, createRoleSessionName(&tCase.task))
		})
	}
}

func TestGetCallerIdentity(t *testing.T) {
	roleARN := "role_arn"

	testCases := map[string]func(t *testing.T, manager STSManager, awsClientMock *awsClientMock){
		"InvalidReturnedARN": func(t *testing.T, manager STSManager, awsClientMock *awsClientMock) {
			awsClientMock.GetCallerIdentityOutput = &sts.GetCallerIdentityOutput{
				Arn: nil,
			}
			_, err := manager.GetCallerIdentityARN(t.Context())
			require.ErrorContains(t, err, "caller identity ARN is nil")
		},
		"Success": func(t *testing.T, manager STSManager, awsClientMock *awsClientMock) {
			awsClientMock.GetCallerIdentityOutput = &sts.GetCallerIdentityOutput{
				Arn: &roleARN,
			}

			arn, err := manager.GetCallerIdentityARN(t.Context())
			require.NoError(t, err)
			assert.Equal(t, roleARN, arn)
		},
	}
	for tName, tCase := range testCases {
		t.Run(tName, func(t *testing.T) {
			require.NoError(t, db.ClearCollections(task.Collection))

			manager := GetSTSManager(true)
			stsManagerImpl, ok := manager.(*stsManagerImpl)
			require.True(t, ok)
			awsClientMock, ok := stsManagerImpl.client.(*awsClientMock)
			require.True(t, ok)

			tCase(t, manager, awsClientMock)
		})
	}
}
