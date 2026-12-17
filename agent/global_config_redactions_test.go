package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSecretsFromFiles(t *testing.T) {
	t.Run("GitconfigInsteadOfTokenIsExtracted", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ".gitconfig")
		require.NoError(t, os.WriteFile(path, []byte(`[url "https://x-access-token:tok12345678@github.com/"]
	insteadOf = git@github.com:
`), 0600))
		assert.Equal(t, []string{"tok12345678"}, secretsFromFiles([]string{path}))
	})

	t.Run("GitCredentialsPasswordsAreExtracted", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ".git-credentials")
		require.NoError(t, os.WriteFile(path, []byte("https://user:pass123456@example.com\nhttps://token:abc9876543@github.com\n"), 0600))
		assert.ElementsMatch(t, []string{"pass123456", "abc9876543"}, secretsFromFiles([]string{path}))
	})

	t.Run("NetrcPasswordsAreExtracted", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ".netrc")
		require.NoError(t, os.WriteFile(path, []byte("machine github.com\nlogin someone\npassword netrc1234567\n"), 0600))
		assert.Equal(t, []string{"netrc1234567"}, secretsFromFiles([]string{path}))
	})

	t.Run("OneLineNetrcPasswordsAreExtracted", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ".netrc")
		require.NoError(t, os.WriteFile(path, []byte("machine github.com login someone password netrc1234567\n"), 0600))
		assert.Equal(t, []string{"netrc1234567"}, secretsFromFiles([]string{path}))
	})

	t.Run("PasswordsOutsideNetrcFilesAreIgnored", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ".gitconfig")
		require.NoError(t, os.WriteFile(path, []byte("# the password rotation happened on 2026-01-01\n"), 0600))
		assert.Empty(t, secretsFromFiles([]string{path}))
	})

	t.Run("XDGConfigIsScanned", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".config", "git"), 0700))
		path := filepath.Join(dir, ".config", "git", "config")
		require.NoError(t, os.WriteFile(path, []byte(`[url "https://x-access-token:xdgtoken123@github.com/"]
	insteadOf = git@github.com:
`), 0600))
		assert.Equal(t, []string{"xdgtoken123"}, globalConfigSecrets(dir))
	})

	t.Run("UsernameOnlyUserInfoIsOnlyASecretInTokenFormat", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ".gitconfig")
		require.NoError(t, os.WriteFile(path, []byte(`[url "https://x-access-token@github.com/"]
	insteadOf = git@github.com:
[url "https://ghs_faketoken123@github.com/"]
	insteadOf = https://github.com/
`), 0600))
		assert.Equal(t, []string{"ghs_faketoken123"}, secretsFromFiles([]string{path}))
	})

	t.Run("NonCredentialFilesYieldNothing", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ".gitconfig")
		require.NoError(t, os.WriteFile(path, []byte(`[user]
	email = someone@example.com
[url "https://github.com/"]
	insteadOf = git@github.com:
`), 0600))
		assert.Empty(t, secretsFromFiles([]string{path}))
	})

	t.Run("MissingFilesAreSkipped", func(t *testing.T) {
		assert.Empty(t, secretsFromFiles([]string{filepath.Join(t.TempDir(), "does-not-exist")}))
	})

	t.Run("DuplicatesAreDeduplicated", func(t *testing.T) {
		dir := t.TempDir()
		first := filepath.Join(dir, "first")
		second := filepath.Join(dir, "second")
		require.NoError(t, os.WriteFile(first, []byte("https://user:shared12345@example.com\n"), 0600))
		require.NoError(t, os.WriteFile(second, []byte("https://user:shared12345@example.com\n"), 0600))
		assert.Equal(t, []string{"shared12345"}, secretsFromFiles([]string{first, second}))
	})

	t.Run("ScanIsCapped", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ".git-credentials")
		var content string
		for i := range maxGlobalConfigRedactions + 10 {
			content += "https://user:pass" + string(rune('a'+i%26)) + string(rune('a'+i/26)) + "123456@example.com\n"
		}
		require.NoError(t, os.WriteFile(path, []byte(content), 0600))
		assert.Len(t, secretsFromFiles([]string{path}), maxGlobalConfigRedactions)
	})
}
