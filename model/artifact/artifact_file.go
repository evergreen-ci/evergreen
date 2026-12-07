package artifact

import (
	"context"
	"fmt"
	"mime"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/pail"
	"github.com/mongodb/grip"
	"github.com/pkg/errors"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const Collection = "artifact_files"

const (
	// strings for setting visibility
	Public  = "public"
	Private = "private"
	None    = "none"
	Signed  = "signed"
)

// Sources for the credentials used to presign a file, recorded on presign
// spans: a role-backed file, credentials resolved from project settings, or
// the credentials stored on the artifact.
const (
	credsSourceNone     = "none"
	credsSourceResolver = "resolver"
	credsSourceArtifact = "artifact"
)

var ValidVisibilities = []string{Public, Private, None, Signed, ""}

const (
	minimumPresignDuration = time.Second
	maximumPresignDuration = 7 * 24 * time.Hour
)

// Entry stores groups of names and links (not content!) for
// files uploaded to the api server by a running agent. These links could
// be for build or task-relevant files (things like extra results,
// test coverage, etc.)
type Entry struct {
	TaskId          string    `json:"task" bson:"task"`
	TaskDisplayName string    `json:"task_name" bson:"task_name"`
	BuildId         string    `json:"build" bson:"build"`
	Files           []File    `json:"files" bson:"files"`
	Execution       int       `json:"execution" bson:"execution"`
	CreateTime      time.Time `json:"create_time" bson:"create_time"`
}

// Params stores file entries as key-value pairs, for easy parameter parsing.
//
//	Key = Human-readable name for file
//	Value = link for the file
type Params map[string]string

// AssociatedLink represents a link related to a file besides the main artifact link.
type AssociatedLink struct {
	Name            string `json:"name" bson:"name"`
	Link            string `json:"link" bson:"link"`
	DoNotEncodeLink bool   `json:"do_not_encode_link,omitempty" bson:"do_not_encode_link,omitempty"`
}

// File is a pairing of name and link for easy storage/display
type File struct {
	// Name is a human-readable name for the file being linked, e.g. "Coverage Report"
	Name string `json:"name" bson:"name"`
	// Link is the link to the file, e.g. "http://fileserver/coverage.html"
	Link string `json:"link" bson:"link"`
	// Visibility determines who can see the file in the UI
	Visibility string `json:"visibility" bson:"visibility"`
	// When true, these artifacts are excluded from reproduction
	IgnoreForFetch bool `bson:"fetch_ignore,omitempty" json:"ignore_for_fetch"`
	// AWSKey is the key with which the file was uploaded to S3.
	AWSKey string `json:"aws_key,omitempty" bson:"aws_key,omitempty"`
	// AWSSecret is the secret with which the file was uploaded to S3.
	AWSSecret string `json:"aws_secret,omitempty" bson:"aws_secret,omitempty"`
	// AWSRoleARN is the role ARN with which the file was uploaded to S3.
	AWSRoleARN string `json:"aws_role_arn,omitempty" bson:"aws_role_arn,omitempty"`
	// AWSKeyVarName is the name of the project variable that supplied AWSKey.
	AWSKeyVarName string `json:"aws_key_var_name,omitempty" bson:"aws_key_var_name,omitempty"`
	// AWSSecretVarName is the name of the project variable that supplied AWSSecret.
	AWSSecretVarName string `json:"aws_secret_var_name,omitempty" bson:"aws_secret_var_name,omitempty"`
	// AWSAccountID is the resolved account ID for key+secret uploads (empty when AWSRoleARN is set).
	AWSAccountID string `json:"aws_account_id,omitempty" bson:"aws_account_id,omitempty"`
	// ExternalID is the external ID with which the file was uploaded to S3.
	ExternalID string `json:"external_id,omitempty" bson:"external_id,omitempty"`
	// Bucket is the aws bucket in which the file is stored.
	Bucket string `json:"bucket,omitempty" bson:"bucket,omitempty"`
	// Region is the AWS region of the bucket. Empty means us-east-1.
	Region string `json:"region,omitempty" bson:"region,omitempty"`
	// FileKey is the path to the file in the bucket.
	FileKey string `json:"filekey,omitempty" bson:"filekey,omitempty"`
	// ContentType is the content type of the file.
	ContentType string `json:"content_type" bson:"content_type"`
	// FileSize is the size of the file in bytes.
	FileSize int64 `json:"file_size,omitempty" bson:"file_size,omitempty"`
	// PutRequests is the number of S3 PUT requests made to upload this file.
	PutRequests int `json:"put_requests,omitempty" bson:"put_requests,omitempty"`
	// PutCost is the calculated S3 PUT request cost for uploading this file.
	PutCost float64 `json:"put_cost,omitempty" bson:"put_cost,omitempty"`
	// AssociatedLinks is a list of links related to the file besides the main artifact link.
	AssociatedLinks []AssociatedLink `json:"associated_links,omitempty" bson:"associated_links,omitempty"`
	// DoNotEncodeLink indicates that the file link should not be escaped.
	DoNotEncodeLink bool `json:"do_not_encode_link,omitempty" bson:"do_not_encode_link,omitempty"`
	// PresignDuration is how long a presigned URL for this file remains valid.
	PresignDuration time.Duration `json:"presign_duration,omitempty" bson:"presign_duration,omitempty"`
}

func (f *File) validate() error {
	catcher := grip.NewBasicCatcher()

	catcher.ErrorfWhen(f.Bucket == "", "bucket is required")
	catcher.ErrorfWhen(f.FileKey == "", "file key is required")

	return catcher.Resolve()
}

// CanonicalizeStreamingContentType returns the canonical header value to serve
// if the task-supplied content type exactly matches an allowlist entry,
// including its parameters, and false otherwise. Parsing (not prefix-matching)
// rejects ambiguous values like "text/plain,text/html". Callers must serve the
// returned value, not the stored string.
func CanonicalizeStreamingContentType(contentType string, allowlist []string) (string, bool) {
	parsedType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return "", false
	}
	for _, allowed := range allowlist {
		allowedType, allowedParams, err := mime.ParseMediaType(allowed)
		if err != nil || !strings.EqualFold(parsedType, allowedType) {
			continue
		}
		matched := true
		for key, value := range allowedParams {
			if !strings.EqualFold(params[key], value) {
				matched = false
				break
			}
		}
		if matched {
			return mime.FormatMediaType(parsedType, params), true
		}
	}
	return "", false
}

// StripHiddenFiles is a helper for only showing users the files they are
// allowed to see. It also pre-signs file URLs.
func StripHiddenFiles(ctx context.Context, files []File, hasUser bool, resolver CredentialResolver) ([]File, error) {
	publicFiles := []File{}
	for _, file := range files {
		switch {
		case file.Visibility == None:
			continue
		case (file.Visibility == Private || file.Visibility == Signed) && !hasUser:
			continue
		case file.Visibility == Signed && hasUser:
			link, err := PresignFile(ctx, file, resolver)
			if err != nil {
				return nil, errors.Wrapf(err, "presigning url for file '%s'", file.Name)
			}
			file.Link = link
			publicFiles = append(publicFiles, file)
		default:
			publicFiles = append(publicFiles, file)
		}
	}
	return publicFiles, nil
}

// signURLLifetime returns how long a lazy sign URL for the file stays valid,
// which matches how long an eagerly presigned URL for it would last.
func signURLLifetime(file File) time.Duration {
	if file.PresignDuration != 0 {
		return file.PresignDuration
	}
	return pail.PresignExpireTime
}

func lazySignURL(baseURL, taskID string, execution int, file File, appSecret []byte) string {
	token, expiry := GenerateSignToken(appSecret, taskID, execution, file.Name, signURLLifetime(file))
	return fmt.Sprintf("%s/rest/v2/tasks/%s/artifact/sign?execution=%d&name=%s&token=%s&exp=%d",
		baseURL, url.PathEscape(taskID), execution, url.QueryEscape(file.Name), url.QueryEscape(token), expiry)
}

// StripHiddenFilesLazy filters files by visibility and replaces signed file
// links with lazy redirect URLs that include a token, instead of eagerly
// presigning them.
func StripHiddenFilesLazy(files []File, hasUser bool, baseURL string, taskID string, execution int, appSecret []byte) []File {
	publicFiles := []File{}
	for _, file := range files {
		switch {
		case file.Visibility == None:
			continue
		case (file.Visibility == Private || file.Visibility == Signed) && !hasUser:
			continue
		case file.Visibility == Signed && hasUser:
			file.Link = lazySignURL(baseURL, taskID, execution, file, appSecret)
			publicFiles = append(publicFiles, file)
		default:
			publicFiles = append(publicFiles, file)
		}
	}
	return publicFiles
}

// Credentials are the static AWS credentials used to presign an artifact URL. A
// file uploaded with a role ARN needs none, since STS mints credentials per
// presign.
type Credentials struct {
	AWSKey    string
	AWSSecret string
}

// CredentialResolver resolves the static credentials to presign a file with from
// the owning project's current configuration. A nil result or an error means the
// credentials stored on the artifact should be used. Resolvers cache per task, so
// they must not be shared across requests. Use
// model.NewArtifactCredentialResolver to construct one.
type CredentialResolver func(ctx context.Context, file File) (*Credentials, error)

// credentialsForPresign prefers resolved credentials over the ones stored on the
// artifact, and returns none at all for a file uploaded with a role ARN. Along
// with the credentials it returns the source they came from.
func credentialsForPresign(ctx context.Context, file File, resolver CredentialResolver) (Credentials, string) {
	if file.AWSRoleARN != "" {
		return Credentials{}, credsSourceNone
	}

	creds := Credentials{
		AWSKey:    file.AWSKey,
		AWSSecret: file.AWSSecret,
	}

	resolved, err := resolver(ctx, file)
	if err == nil && resolved != nil {
		return *resolved, credsSourceResolver
	}

	return creds, credsSourceArtifact
}

// PresignFile generates a presigned S3 URL for the given artifact file.
func PresignFile(ctx context.Context, file File, resolver CredentialResolver) (string, error) {
	if err := file.validate(); err != nil {
		return "", errors.Wrap(err, "file validation failed")
	}
	if file.PresignDuration != 0 {
		if file.AWSRoleARN != "" {
			return "", errors.New("presign duration cannot be used with role-backed credentials")
		}
		if err := ValidatePresignDuration(file.PresignDuration); err != nil {
			return "", err
		}
	}

	ctx, span := tracer.Start(ctx, evergreen.ArtifactPresignOtelSpanName,
		trace.WithAttributes(
			attribute.String(evergreen.ArtifactPresignBucketOtelAttribute, file.Bucket),
			attribute.String(evergreen.ArtifactPresignRegionOtelAttribute, file.Region),
			attribute.Int(evergreen.ArtifactPresignDurationSecondsOtelAttribute, int(file.PresignDuration.Seconds())),
		))
	defer span.End()

	creds, credsSource := credentialsForPresign(ctx, file, resolver)
	span.SetAttributes(attribute.String(evergreen.ArtifactPresignCredsSourceOtelAttribute, credsSource))

	var externalID *string
	if file.ExternalID != "" {
		externalID = &file.ExternalID
	}

	// The expiry window also serves as pail's minimum remaining lifetime for reusing assumed-role credentials, so it must be well below the 15m STS credential duration for the cache to be effective.
	requestParams := pail.PreSignRequestParams{
		Bucket:                file.Bucket,
		FileKey:               file.FileKey,
		Region:                file.Region,
		SignatureExpiryWindow: evergreen.PresignCredentialsLifetime,
		PresignDuration:       file.PresignDuration,
		AWSKey:                creds.AWSKey,
		AWSSecret:             creds.AWSSecret,
		AWSRoleARN:            file.AWSRoleARN,
		ExternalID:            externalID,
	}
	url, err := pail.PreSign(ctx, requestParams)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "presigning artifact URL")
		return "", err
	}
	return url, nil
}

var regionPattern = regexp.MustCompile(`^[a-z]{2,4}(-[a-z]+)+-[0-9]{1,2}$`)

// maxRegionLength is well above the longest AWS region name, which keeps a
// region within a single DNS label.
const maxRegionLength = 32

// validateRegion checks that a region looks like an AWS region, such as
// us-east-2.
func validateRegion(region string) error {
	if len(region) > maxRegionLength || !regionPattern.MatchString(region) {
		return errors.Errorf("region '%s' is not a valid AWS region", region)
	}
	return nil
}

// ValidatePresignDuration checks that a configured duration is supported by S3.
func ValidatePresignDuration(duration time.Duration) error {
	if duration < minimumPresignDuration || duration > maximumPresignDuration {
		return errors.Errorf("presign duration must be between %s and %s", minimumPresignDuration, maximumPresignDuration)
	}
	return nil
}

func GetAllArtifacts(ctx context.Context, tasks []TaskIDAndExecution) ([]File, error) {
	artifacts, err := FindAll(ctx, ByTaskIdsAndExecutions(tasks))
	if err != nil {
		return nil, errors.Wrap(err, "finding artifact files for task")
	}
	if artifacts == nil {
		taskIds := []string{}
		for _, t := range tasks {
			taskIds = append(taskIds, t.TaskID)
		}
		artifacts, err = FindAll(ctx, ByTaskIds(taskIds))
		if err != nil {
			return nil, errors.Wrap(err, "finding artifact files for task without execution number")
		}
		if artifacts == nil {
			return []File{}, nil
		}
	}
	files := []File{}
	for _, artifact := range artifacts {
		files = append(files, artifact.Files...)
	}
	return files, nil
}

// ValidateFiles checks that artifact and associated links are absolute HTTP(S) or T2 URLs,
// and that any region looks like an AWS region.
// DoNotEncodeLink affects escaping but does not bypass validation.
func ValidateFiles(files []File) error {
	_, err := RemoveInvalidFiles(files)
	return err
}

// RemoveInvalidFiles returns the files with anything that fails ValidateFiles removed.
// An artifact with an invalid link or region is removed entirely, whereas an invalid
// associated link only removes that associated link from its artifact. The returned
// error describes everything that was removed and is nil if all files are valid.
func RemoveInvalidFiles(files []File) ([]File, error) {
	catcher := grip.NewBasicCatcher()
	valid := make([]File, 0, len(files))
	for _, file := range files {
		if err := ValidateLink(file.Link); err != nil {
			catcher.Wrapf(err, "validating link for artifact '%s'", file.Name)
			continue
		}
		if file.Region != "" {
			if err := validateRegion(file.Region); err != nil {
				catcher.Wrapf(err, "validating region for artifact '%s'", file.Name)
				continue
			}
		}
		if len(file.AssociatedLinks) > 0 {
			validLinks := make([]AssociatedLink, 0, len(file.AssociatedLinks))
			for _, link := range file.AssociatedLinks {
				if err := ValidateLink(link.Link); err != nil {
					catcher.Wrapf(err, "validating associated link '%s' for artifact '%s'", link.Name, file.Name)
					continue
				}
				validLinks = append(validLinks, link)
			}
			file.AssociatedLinks = validLinks
		}
		valid = append(valid, file)
	}
	return valid, catcher.Resolve()
}

// ValidateLink checks that an artifact link is an absolute HTTP(S) or T2 URL with a host.
// It validates the URL authority separately from the path because S3 object keys may
// contain characters that are escaped later when signing.
func ValidateLink(link string) error {
	if strings.TrimSpace(link) != link {
		return errors.New("URL must not have leading or trailing whitespace")
	}
	// S3 paths can contain unescaped object keys that are escaped when signing.
	// Validate the scheme and authority without parsing the path.
	if i := strings.Index(link, "://"); i >= 0 {
		if end := strings.IndexAny(link[i+3:], "/?#"); end >= 0 {
			link = link[:i+3+end]
		}
	}
	u, err := url.Parse(link)
	if err != nil {
		return errors.Wrap(err, "parsing URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "t2" {
		return errors.Errorf("URL scheme '%s' must be 'http', 'https', or 't2'", u.Scheme)
	}
	if u.Hostname() == "" {
		return errors.New("URL must have a host name")
	}
	return nil
}

// EscapeFiles escapes the base of the file link to avoid issues opening links
// with special characters in the UI. Note that it will not escape path segments
// other than the base (i.e. the last one).
// Note: Links will not be escaped if the file or associated link's DoNotEncode field
// is set to true, or if the link already appears to be escaped.
// For example, "url.com/something+another/file#1.tar.gz" will be escaped to "url.com/something+another/file%231.tar.gz".
func EscapeFiles(files []File) []File {
	var escapedFiles []File
	for _, file := range files {
		if !file.DoNotEncodeLink {
			file.Link = escapeFile(file.Link)
		}

		escapedAssociatedLinks := make([]AssociatedLink, len(file.AssociatedLinks))
		for i, link := range file.AssociatedLinks {
			escapedAssociatedLinks[i] = link
			if !link.DoNotEncodeLink {
				escapedAssociatedLinks[i].Link = escapeFile(link.Link)
			}
		}
		file.AssociatedLinks = escapedAssociatedLinks

		escapedFiles = append(escapedFiles, file)
	}
	return escapedFiles
}

func escapeFile(path string) string {
	base := filepath.Base(path)
	i := strings.LastIndex(path, base)
	if i < 0 {
		return path
	}
	if looksAlreadyEscaped(base) {
		// If the artifact provides a link that already appears to have an
		// escaped base segment, skip escaping the file name to avoid
		// double-escaping.
		return path
	}

	return path[:i] + strings.Replace(path[i:], base, url.QueryEscape(base), 1)
}

// looksAlreadyEscaped checks whether a given URL path segment appears to be
// already escaped. This can happen if the user manually escapes the URL.
func looksAlreadyEscaped(pathSegment string) bool {
	if !strings.Contains(pathSegment, "%") {
		return false
	}

	unescaped, err := url.QueryUnescape(pathSegment)
	if err != nil {
		// Attempting to unescape didn't work, which means pathSegment is not a
		// valid escaped string. For example, unescaping could error if the URL
		// happens to contain a percent sign in it but isn't actually escaped.
		return false
	}

	// If unescaping and re-escaping gives the original pathSegment, then the
	// pathSegment has already been properly escaped.
	return unescaped != pathSegment && url.QueryEscape(unescaped) == pathSegment
}
