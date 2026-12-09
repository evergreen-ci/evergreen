package thirdparty

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/evergreen-ci/utility"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/message"
	"github.com/pkg/errors"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const (
	gitHubURL = "github.com"
)

// Summary stores summary patch information
type Summary struct {
	Name        string `bson:"filename"`
	Additions   int    `bson:"additions"`
	Deletions   int    `bson:"deletions"`
	Description string `bson:"description,omitempty"`
}

type Commit struct {
	Summaries []Summary `bson:"summaries"`
	Message   string    `bson:"message"`
	Patch     string    `bson:"patch"`
}

// GitApplyNumstat attempts to apply a given patch; it returns the patch's bytes
// if it is successful
func GitApplyNumstat(patch string) (*bytes.Buffer, error) {
	handle, err := os.CreateTemp("", utility.RandomString())
	if err != nil {
		return nil, errors.Wrapf(err, "creating local patch file")
	}
	defer func() {
		bg := context.Background()
		grip.Error(bg, handle.Close())
		grip.Error(bg, os.Remove(handle.Name()))
	}()
	// convert the patch to bytes
	buf := []byte(patch)
	buffer := bytes.NewBuffer(buf)
	for {
		// read a chunk
		n, err := buffer.Read(buf)
		if err != nil && err != io.EOF {
			return nil, errors.Wrapf(err, "reading supplied patch file")
		}
		if n == 0 {
			break
		}
		// write a chunk
		if _, err := handle.Write(buf[:n]); err != nil {
			return nil, errors.Wrapf(err, "writing supplied patch file")
		}
	}

	// pseudo-validate the patch set by attempting to get a summary
	var summaryBuffer bytes.Buffer
	cmd := exec.Command("git", "apply", "--numstat", handle.Name())
	cmd.Stdout = &summaryBuffer
	cmd.Stderr = &summaryBuffer
	cmd.Dir = filepath.Dir(handle.Name())

	// this should never happen if patch is initially validated
	if err := cmd.Start(); err != nil {
		return nil, errors.Wrapf(err, "starting 'git apply --numstat': 424 - %v",
			summaryBuffer.String())
	}

	// this should never happen if patch is initially validated
	if err := cmd.Wait(); err != nil {
		return nil, errors.Wrapf(err, "running 'git apply --numstat': 562 - %v",
			summaryBuffer.String())
	}
	return &summaryBuffer, nil
}

// ParseGitSummary takes in a buffer of data and parses it into a slice of
// git summaries. It returns an error if it is unable to parse the data
func ParseGitSummary(ctx context.Context, gitOutput fmt.Stringer) (summaries []Summary, err error) {
	// separate stats per file
	fileStats := strings.Split(gitOutput.String(), "\n")

	var additions, deletions int

	for _, fileDetails := range fileStats {
		details := strings.SplitN(fileDetails, "\t", 3)
		// we expect to get the number of additions,
		// the number of deletions, and the filename
		if len(details) != 3 {
			grip.Debug(ctx, message.Fields{
				"message": "file stat details has unexpected length",
				"details": details,
				"length":  len(details),
			})
			continue
		}

		additions, err = strconv.Atoi(details[0])
		if err != nil {
			if details[0] == "-" {
				grip.Warningf(ctx, "Line addition count for %v is '%v' assuming "+
					"binary data diff, using 0", details[2], details[0])
				additions = 0
			} else {
				return nil, errors.Wrap(err, "getting patch additions summary")
			}
		}

		deletions, err = strconv.Atoi(details[1])
		if err != nil {
			if details[1] == "-" {
				grip.Warningf(ctx, "Line deletion count for %v is '%v' assuming "+
					"binary data diff, using 0", details[2], details[1])
				deletions = 0
			} else {
				return nil, errors.Wrap(err, "getting patch deletions summary")
			}
		}

		summary := Summary{
			Name:      details[2],
			Additions: additions,
			Deletions: deletions,
		}
		summaries = append(summaries, summary)
	}
	return summaries, nil
}

func GetPatchSummaries(ctx context.Context, patchContent string) ([]Summary, error) {
	summaries := []Summary{}
	if patchContent != "" {
		gitOutput, err := GitApplyNumstat(patchContent)
		if err != nil {
			return nil, errors.Wrap(err, "validating patch")
		}
		if gitOutput == nil {
			return nil, errors.New("validating patch: `git apply --numstat` returned empty")
		}

		summaries, err = ParseGitSummary(ctx, gitOutput)
		if err != nil {
			return nil, errors.Wrap(err, "parsing git summary")
		}
	}
	return summaries, nil
}

func ParseGitUrl(url string) (string, string, error) {
	var owner, repo string
	httpsPrefix := "https://"
	if after, ok := strings.CutPrefix(url, httpsPrefix); ok {
		url = after
		split := strings.Split(url, "/")
		if len(split) != 3 {
			// this covers the case of a GitHub API URL of the form
			// https://api.github.com/repos/<owner>/<repo>
			if split[0] == "api.github.com" && len(split) > 3 {
				return split[2], split[3], nil
			}
			return owner, repo, errors.Errorf("Invalid Git URL format '%s'", url)
		}
		owner = split[1]
		splitRepo := strings.Split(split[2], ".")
		if len(splitRepo) != 2 {
			return owner, repo, errors.Errorf("Invalid Git URL format '%s'", url)
		}
		repo = splitRepo[0]
	} else {
		splitModule := strings.Split(url, ":")
		if len(splitModule) != 2 {
			return owner, repo, errors.Errorf("Invalid Git URL format '%s'", url)
		}
		splitOwner := strings.Split(splitModule[1], "/")
		if len(splitOwner) != 2 {
			return owner, repo, errors.Errorf("Invalid Git URL format '%s'", url)
		}
		owner = splitOwner[0]
		splitRepo := strings.Split(splitOwner[1], ".")
		if len(splitRepo) != 2 {
			return owner, repo, errors.Errorf("Invalid Git URL format '%s'", url)
		}
		repo = splitRepo[0]
	}

	if len(owner) == 0 || len(repo) == 0 {
		return "", "", errors.Errorf("Couldn't parse owner and repo from %s", url)
	}
	return owner, repo, nil
}

func FormGitURL(owner, repo, token string) string {
	if token != "" {
		return fmt.Sprintf("https://%s:x-oauth-basic@%s/%s/%s.git", token, gitHubURL, owner, repo)
	}

	return fmt.Sprintf("https://%s/%s/%s.git", gitHubURL, owner, repo)
}

func FormGitURLForApp(owner, repo, token string) string {
	if token != "" {
		return fmt.Sprintf("https://x-access-token:%s@%s/%s/%s.git", token, gitHubURL, owner, repo)
	}

	return fmt.Sprintf("https://%s/%s/%s.git", gitHubURL, owner, repo)
}

// ParseGitVersion parses the git version number from the version string and returns a boolean indicating if it's an Apple Git version.
func ParseGitVersion(version string) (string, error) {
	appleGitRegex := `(?: \(Apple Git-[\w\.]+\))?$`
	matches := regexp.MustCompile(`^git version ` +
		// capture the version major.minor(.patch(.build(.etc...)))
		`(\w+(?:\.\w+)+)` +
		// match and capture Apple git's addition to the version string
		appleGitRegex,
	).FindStringSubmatch(version)
	if len(matches) != 2 {
		return "", errors.Errorf("could not parse git version number from version string '%s'", version)
	}

	return matches[1], nil
}

// GetGitHubFileFromGit retrieves a single file's contents from GitHub using
// git. If a worktree is specified, it will retrieve the file using that
// preloaded git worktree. Ref must be a commit hash or branch.
func GetGitHubFileFromGit(ctx context.Context, owner, repo, ref, file, worktree string) (fileContent []byte, err error) {
	ctx, span := tracer.Start(ctx, "GetGitHubFileFromGit")
	defer span.End()
	defer func() { recordGitSpanError(span, err) }()

	var dir string
	if worktree == "" {
		dir, err = GitCloneMinimal(ctx, owner, repo, ref)
		if err != nil {
			return nil, errors.Wrap(err, "git cloning repository")
		}
		defer func() {
			grip.Warning(ctx, message.WrapError(os.RemoveAll(dir), message.Fields{
				"message": "could not clean up git clone directory",
				"owner":   owner,
				"repo":    repo,
				"ref":     ref,
				"file":    file,
			}))
		}()
	} else {
		dir = worktree
	}

	fileContent, err := getGitHubFileWithCache(ctx, span, owner, repo, ref, dir, file)
	return fileContent, errors.Wrap(err, "restoring git file")
}

// GitOperationTimeout is the maximum time to wait for a git operation to
// complete.
const GitOperationTimeout = 15 * time.Second

// gitOperationWaitDelay bounds how long to wait for a single git command to
// return after the command times out. This is intentionally short because git
// commands are expected to return quickly.
const gitOperationWaitDelay = 100 * time.Millisecond

// GitCloneMinimal performs a minimal git clone of a repository using the GitHub
// app. The minimal clone contains only git metadata for the one revision and
// has no file content. Callers are expected to clean up the returned git
// directory when it is no longer needed.
func GitCloneMinimal(ctx context.Context, owner, repo, revision string) (cloneDir string, err error) {
	ctx, span := tracer.Start(ctx, "gitCloneMinimal", trace.WithAttributes(
		attribute.String(githubOwnerAttribute, owner),
		attribute.String(githubRepoAttribute, repo),
		attribute.String(githubRefAttribute, revision),
	))
	defer span.End()
	defer func() { recordGitSpanError(span, err) }()

	ctx, cancel := context.WithTimeout(ctx, GitOperationTimeout)
	defer cancel()

	token, err := getInstallationToken(ctx, owner, repo, nil)
	if err != nil {
		return "", errors.Wrap(err, "creating GitHub app installation token")
	}

	tmpDir, err := os.MkdirTemp("", fmt.Sprintf("git-clone-%s-%s-%s-", owner, repo, revision))
	if err != nil {
		return "", errors.Wrap(err, "creating temp dir for git clone")
	}

	repoURL := FormGitURLForApp(owner, repo, token)

	// Clone the repository with the bare minimum metadata for just the one
	// commit. Don't fetch any actual file blobs yet.
	cmd := exec.CommandContext(ctx, "git", "clone",
		fmt.Sprintf("--revision=%s", revision),
		// Shallow clone: only fetch the one commit rather than the full commit
		// history.
		"--depth=1",
		// Partial clone: don't fetch any file blobs initially (so the repo
		// contains no actual file contents).
		"--filter=blob:none",
		// Don't populate the working directory with any of the files initially.
		"--no-checkout",
		// Don't fetch tags as they're unnecessary extra data.
		"--no-tags",
		repoURL,
		tmpDir,
	)
	cmd.WaitDelay = gitOperationWaitDelay
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		grip.Warning(ctx, message.WrapError(err, message.Fields{
			"message":          "minimal git clone failed",
			"owner":            owner,
			"repo":             repo,
			"revision":         revision,
			"stdout":           stdout.String(),
			"stderr":           stderr.String(),
			"is_context_error": ctx.Err() != nil,
		}))
		catcher := grip.NewBasicCatcher()
		catcher.Add(ctx.Err())
		catcher.Wrapf(err, "git cloning repo '%s/%s'", owner, repo)
		catcher.Wrap(os.RemoveAll(tmpDir), "cleaning up temp dir after failed git clone")
		return "", catcher.Resolve()
	}

	return tmpDir, nil
}

// recordGitSpanError marks the span as errored if the git operation failed. A
// missing file is an expected outcome, so it is not recorded as an error.
func recordGitSpanError(span trace.Span, err error) {
	if err == nil || IsFileNotFound(err) {
		return
	}
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
}

var fullCommitSHARegexp = regexp.MustCompile("(?i)^[0-9a-f]{40}$")

// IsFullCommitSHA returns whether the ref is a full 40-character commit SHA.
func IsFullCommitSHA(ref string) bool {
	return fullCommitSHARegexp.MatchString(ref)
}

// GitHubCommitURL returns the GitHub API URL for a commit, in the same format
// that the GitHub API returns for the commit.
func GitHubCommitURL(owner, repo, sha string) string {
	return fmt.Sprintf("https://api.github.com/repos/%s/%s/commits/%s", owner, repo, sha)
}

// GitLsRemote returns the commit SHA that the first of the given refs that
// exists in the repo points to, using git rather than the GitHub API. Refs
// must be full ref names (e.g. "refs/heads/main", "refs/tags/v1") or "HEAD".
// Annotated tags resolve to the commit they point to. It returns an error if
// none of the refs exist.
func GitLsRemote(ctx context.Context, owner, repo string, refs ...string) (string, error) {
	ctx, span := tracer.Start(ctx, "GitLsRemote", trace.WithAttributes(
		attribute.String(githubOwnerAttribute, owner),
		attribute.String(githubRepoAttribute, repo),
		attribute.String(githubRefAttribute, strings.Join(refs, ",")),
	))
	defer span.End()

	ctx, cancel := context.WithTimeout(ctx, GitOperationTimeout)
	defer cancel()

	token, err := getInstallationToken(ctx, owner, repo, nil)
	if err != nil {
		return "", errors.Wrap(err, "creating GitHub app installation token")
	}

	patterns := make([]string, 0, 2*len(refs))
	for _, ref := range refs {
		patterns = append(patterns, ref)
		if strings.HasPrefix(ref, "refs/tags/") {
			patterns = append(patterns, peeledRef(ref))
		}
	}

	// Pass "--" so git never interprets a user-provided ref as an option.
	args := append([]string{"ls-remote", "--", FormGitURLForApp(owner, repo, token)}, patterns...)
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.WaitDelay = gitOperationWaitDelay
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		grip.Warning(ctx, message.WrapError(err, message.Fields{
			"message":          "git ls-remote failed",
			"owner":            owner,
			"repo":             repo,
			"refs":             refs,
			"stdout":           stdout.String(),
			"stderr":           stderr.String(),
			"is_context_error": ctx.Err() != nil,
		}))
		catcher := grip.NewBasicCatcher()
		catcher.Add(ctx.Err())
		catcher.Wrapf(err, "running git ls-remote in repo '%s/%s'", owner, repo)
		err = catcher.Resolve()
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return "", err
	}

	sha, ok := parseLsRemote(stdout.String(), refs)
	if !ok {
		return "", errors.Errorf("refs %v not found in repo '%s/%s'", refs, owner, repo)
	}
	return sha, nil
}

// peeledRef returns the name git ls-remote uses for the commit that an
// annotated tag points to.
func peeledRef(ref string) string {
	return ref + "^{}"
}

// parseLsRemote returns the commit SHA for the first of the refs found in git
// ls-remote output. Each line of the output is a SHA and a ref name separated
// by a tab. Annotated tags have a second line with a "^{}" suffix that gives
// the commit the tag points to, e.g.:
//
//	9fceb02d0ae598e95dc970b74767f19372d61af8	refs/heads/main
//	7b2e1f3a6c9d4e8f0a1b2c3d4e5f6a7b8c9d0e1f	refs/tags/v1
//	9fceb02d0ae598e95dc970b74767f19372d61af8	refs/tags/v1^{}
func parseLsRemote(output string, refs []string) (string, bool) {
	shas := map[string]string{}
	for line := range strings.SplitSeq(output, "\n") {
		sha, name, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if ok {
			shas[name] = sha
		}
	}
	for _, ref := range refs {
		if sha, ok := shas[peeledRef(ref)]; ok {
			return sha, true
		}
		if sha, ok := shas[ref]; ok {
			return sha, true
		}
	}
	return "", false
}

// GitCreateWorktree creates a new git worktree in worktreeDir based on gitDir.
// It does not perform a checkout. Callers are assumed to have already cloned
// the repo into gitDir and HEAD is assumed to be already pointing to the
// desired revision.
func GitCreateWorktree(ctx context.Context, gitDir, worktreeDir string) (err error) {
	ctx, span := tracer.Start(ctx, "GitCreateWorktree")
	defer span.End()
	defer func() { recordGitSpanError(span, err) }()

	ctx, cancel := context.WithTimeout(ctx, GitOperationTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "git", "worktree", "add",
		"--no-checkout",
		"--detach",
		worktreeDir)
	cmd.Dir = gitDir
	cmd.WaitDelay = gitOperationWaitDelay
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return errors.Wrapf(ctx.Err(), "creating git worktree '%s'", worktreeDir)
		}
		grip.Warning(ctx, message.WrapError(err, message.Fields{
			"message":          "git worktree add failed",
			"worktree_dir":     worktreeDir,
			"stdout":           stdout.String(),
			"stderr":           stderr.String(),
			"is_context_error": ctx.Err() != nil,
		}))
		catcher := grip.NewBasicCatcher()
		catcher.Add(ctx.Err())
		catcher.Wrapf(err, "git creating worktree '%s'", worktreeDir)
		return catcher.Resolve()
	}

	return nil
}

const gitErrorFileNotFound = "did not match any file(s) known to git"

// GitRestoreFile restores a git file within the given git directory and returns
// its contents. Callers are assumed to have already cloned the repo into dir
// and HEAD is assumed to be already pointing to the desired revision.
func GitRestoreFile(ctx context.Context, owner, repo, revision, gitDir string, fileName string) (contents []byte, err error) {
	ctx, span := tracer.Start(ctx, "GitRestoreFile", trace.WithAttributes(
		attribute.String(githubOwnerAttribute, owner),
		attribute.String(githubRepoAttribute, repo),
		attribute.String(githubRefAttribute, revision),
		attribute.String(githubPathAttribute, fileName),
	))
	defer span.End()
	defer func() { recordGitSpanError(span, err) }()

	ctx, cancel := context.WithTimeout(ctx, GitOperationTimeout)
	defer cancel()

	// Validate that the file is within the git directory to prevent attempts to
	// access files outside the git repo. The requested file could be
	// user-provided (e.g. an include file), which is not trusted.
	if err := validateFileIsWithinDirectory(gitDir, fileName); err != nil {
		return nil, errors.Wrapf(err, "validating file path '%s' is within git repo directory", fileName)
	}

	// Pass "--" so git never interprets the user-provided filename as an option,
	// and use a literal pathspec so leading ':' cannot invoke pathspec magic.
	cmd := exec.CommandContext(ctx, "git", "restore", "--source=HEAD", "--", ":(literal)"+fileName)
	cmd.Dir = gitDir
	cmd.WaitDelay = gitOperationWaitDelay
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if strings.Contains(stderr.String(), gitErrorFileNotFound) {
			// To mirror GetGithubFile's behavior, return a FileNotFoundError if
			// the file doesn't exist in the repo at the given revision.
			return nil, FileNotFoundError{filepath: fileName}
		}
		grip.Warning(ctx, message.WrapError(err, message.Fields{
			"message":          "git restore failed",
			"owner":            owner,
			"repo":             repo,
			"revision":         revision,
			"stdout":           stdout.String(),
			"stderr":           stderr.String(),
			"file_name":        fileName,
			"is_context_error": ctx.Err() != nil,
		}))
		catcher := grip.NewBasicCatcher()
		catcher.Add(ctx.Err())
		catcher.Wrapf(err, "git restoring file '%s'", fileName)
		return nil, catcher.Resolve()
	}

	// Validate that the restored file is not a symlink to prevent attempts to
	// access a different file in the file system (e.g. a file in the git repo
	// that symlinks to `~/.ssh/id_rsa`).
	if err := validateFileIsNotSymlink(gitDir, fileName); err != nil {
		return nil, errors.Wrapf(err, "validating file '%s' is not a symlink", fileName)
	}

	contents, err = os.ReadFile(filepath.Join(gitDir, fileName))
	if err != nil {
		return nil, errors.Wrapf(err, "reading restored file '%s'", fileName)
	}
	return contents, nil
}

// ValidatePathWithinDirectory ensures that the given relative path resolves
// to a location contained within the specified directory.
func ValidatePathWithinDirectory(dir, path string) error {
	// Normalize the path (e.g. removes redundant separators, resolves ".").
	cleanPath := filepath.Clean(path)

	if filepath.IsAbs(cleanPath) {
		return errors.Errorf("path '%s' must be a relative path, not absolute", path)
	}

	fullPath := filepath.Join(dir, cleanPath)

	// Use filepath.Rel to verify fullPath is within dir to rule out any other
	// complex path manipulations.
	relPath, err := filepath.Rel(dir, fullPath)
	if err != nil {
		return errors.Wrap(err, "verifying that the path is relative to the directory")
	}

	// If the relative path points to a parent directory, it may escape the
	// directory.
	if relPath == ".." || strings.HasPrefix(relPath, ".."+string(filepath.Separator)) {
		return errors.Errorf("path '%s' escapes directory using '..'", path)
	}

	return nil
}

// validateFileIsWithinDirectory ensures that the given file path is contained
// within the specified directory and is safe to pass to git as a pathspec.
func validateFileIsWithinDirectory(dir, file string) error {
	// Reject values that git could interpret as an option or a magic pathspec
	// rather than a literal filename.
	if strings.HasPrefix(filepath.Clean(file), "-") {
		return errors.Errorf("file '%s' cannot begin with '-'", file)
	}
	if strings.HasPrefix(file, ":") {
		return errors.Errorf("file '%s' cannot begin with ':'", file)
	}

	// Reject parent-directory components to prevent attempts to escape the directory.
	if slices.Contains(strings.FieldsFunc(file, func(r rune) bool {
		return r == '/' || r == '\\'
	}), "..") {
		return errors.Errorf("file '%s' cannot traverse directories using '..'", file)
	}

	return ValidatePathWithinDirectory(dir, file)
}

// validateFileIsNotSymlink checks that the specified file is not a symlink.
// This protects against symlinks in the git repo pointing outside the
// repository or to unintended files (e.g. a symlink that attempts to read a git
// metadata file).
func validateFileIsNotSymlink(dir, file string) error {
	fullFilePath := filepath.Join(dir, file)
	// Use lstat to get info about the file itself, not its target. In the case
	// of a symlink, it'll get info about the symlink itself and not the file it
	// points to.
	fileInfo, err := os.Lstat(fullFilePath)
	if err != nil {
		return errors.Wrapf(err, "getting stat for file '%s'", file)
	}

	if fileInfo.Mode()&os.ModeSymlink != 0 {
		return errors.Errorf("file '%s' is a symlink, which is disallowed", file)
	}

	return nil
}
