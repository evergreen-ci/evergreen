package agent

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// globalConfigFiles are the host-level files that may hold credential-bearing
// URLs. Credentials in them are added outside any task, so the task's
// redaction list does not know them.
var globalConfigFiles = []string{"/etc/gitconfig", ".gitconfig", ".git-credentials", ".netrc"}

// maxGlobalConfigRedactions caps the scan so a pathological credential file
// cannot make every log line pay for hundreds of replacements.
const maxGlobalConfigRedactions = 32

// credentialURLPattern matches credential-bearing URLs anywhere in a config
// file; the password component is the secret.
var credentialURLPattern = regexp.MustCompile(`(?i)\b(?:https?|git|ssh)://([^@\s"']+)@`)

// netrcPasswordPattern matches the password field of a .netrc entry.
var netrcPasswordPattern = regexp.MustCompile(`(?m)^\s*password\s+(\S+)`)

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
		if len(secrets) >= maxGlobalConfigRedactions {
			return secrets
		}
		content, err := os.ReadFile(path)
		if err != nil {
			// The files are optional.
			continue
		}
		for _, match := range credentialURLPattern.FindAllStringSubmatch(string(content), -1) {
			add(passwordFromUserInfo(match[1]))
			if len(secrets) >= maxGlobalConfigRedactions {
				break
			}
		}
		for _, match := range netrcPasswordPattern.FindAllStringSubmatch(string(content), -1) {
			add(match[1])
			if len(secrets) >= maxGlobalConfigRedactions {
				break
			}
		}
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
