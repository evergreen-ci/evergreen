package agent

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// globalHomeConfigFiles are the home-directory files that may hold
// credential-bearing URLs. The agent also cleans these up between tasks
// (globalFilesToCleanup in agent.go), so the two lists must not drift.
var globalHomeConfigFiles = []string{".gitconfig", ".config/git/config", ".git-credentials", ".netrc"}

// globalConfigFiles is the full scan list: the system-wide git config plus the
// home-directory files. Credentials in them are added outside any task, so
// the task's redaction list does not know them.
var globalConfigFiles = append([]string{"/etc/gitconfig"}, globalHomeConfigFiles...)

// maxGlobalConfigRedactions caps how many secrets get registered, so a
// pathological credential file cannot make every log line pay for hundreds of
// replacements. The scan itself is unbounded, but these files are tiny.
const maxGlobalConfigRedactions = 32

// credentialURLPattern matches credential-bearing URLs anywhere in a config
// file; the password component is the secret.
var credentialURLPattern = regexp.MustCompile(`(?i)\b(?:https?|git|ssh)://([^@\s"']+)@`)

// netrcPasswordPattern matches the password field of a .netrc entry. Entries
// are often written all on one line, so the password need not start a line.
// It is only applied to .netrc files; elsewhere the word "password" is too
// likely to appear in a non-secret context.
var netrcPasswordPattern = regexp.MustCompile(`password\s+(\S+)`)

// globalConfigSecrets scans the host's global git config files and returns the
// credential values found in them so they can be registered for redaction.
func globalConfigSecrets(homeDir string) []string {
	var paths []string
	for _, f := range globalConfigFiles {
		if filepath.IsAbs(f) {
			paths = append(paths, f)
			continue
		}
		paths = append(paths, filepath.Join(homeDir, f))
	}
	return secretsFromFiles(paths)
}

// secretsFromFiles extracts the credential values from the given files:
// password components of URLs in git configs and credential stores, and
// password fields in netrc files. The result is deduplicated and capped at
// maxGlobalConfigRedactions entries.
func secretsFromFiles(paths []string) []string {
	var secrets []string
	seen := map[string]bool{}
	add := func(secret string) {
		secret = strings.TrimSpace(secret)
		if !isCredentialValue(secret) || seen[secret] {
			return
		}
		seen[secret] = true
		secrets = append(secrets, secret)
	}

	for _, path := range paths {
		content, err := os.ReadFile(path)
		if err != nil {
			// The files are optional.
			continue
		}
		for _, match := range credentialURLPattern.FindAllStringSubmatch(string(content), -1) {
			add(passwordFromUserInfo(match[1]))
		}
		if strings.HasSuffix(path, ".netrc") {
			for _, match := range netrcPasswordPattern.FindAllStringSubmatch(string(content), -1) {
				add(match[1])
			}
		}
	}
	if len(secrets) > maxGlobalConfigRedactions {
		secrets = secrets[:maxGlobalConfigRedactions]
	}
	return secrets
}

// passwordFromUserInfo returns the password component of a URL userinfo
// ("user:password"); a token without a password component is only a secret
// when it matches a known token format.
func passwordFromUserInfo(userinfo string) string {
	if _, password, found := strings.Cut(userinfo, ":"); found {
		return password
	}
	if strings.HasPrefix(userinfo, "ghs_") || strings.HasPrefix(userinfo, "ghp_") || strings.HasPrefix(userinfo, "github_pat_") {
		return userinfo
	}
	return ""
}

// isCredentialValue filters out userinfo components that cannot be secrets,
// such as plain usernames.
func isCredentialValue(v string) bool {
	return v != "" && len(v) >= 8 && !strings.ContainsAny(v, "/@")
}
