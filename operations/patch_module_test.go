package operations

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetChangedEvergreenConfigFiles(t *testing.T) {
	dir := t.TempDir()
	git := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		return string(out)
	}
	writeFile := func(name, contents string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(contents), 0644))
	}

	git("init", "-q")
	git("commit", "-q", "--allow-empty", "-m", "base")
	base := git("rev-parse", "HEAD")[:40]

	// The alias is defined in another file, so this only parses as part of the full project.
	writeFile("evergreen/variants.yml", "buildvariants:\n  - name: bv\n    run_on: *distro\n")
	writeFile("evergreen/tasks.yaml", "tasks: []\n")
	writeFile("evergreen/modules.yml", "modules:\n  - name: m\n")
	writeFile("suites/core.yml", "test_kind: js_test\nselector:\n  roots:\n    - jstests/core/*.js\n")
	writeFile("notes.txt", "tasks:\n  - name: t\n")
	git("add", ".")
	git("commit", "-q", "-m", "changes")
	writeFile("evergreen/uncommitted.yml", "functions:\n  f: []\n")
	git("add", ".")

	t.Run("CommittedRefReturnsOnlyCommittedConfigFiles", func(t *testing.T) {
		assert.ElementsMatch(t, []string{"evergreen/variants.yml", "evergreen/tasks.yaml", "evergreen/modules.yml"}, getChangedEvergreenConfigFiles(t.Context(), dir, base, "HEAD"))
	})
	t.Run("EmptyRefIncludesUncommittedConfigFiles", func(t *testing.T) {
		assert.ElementsMatch(t, []string{"evergreen/variants.yml", "evergreen/tasks.yaml", "evergreen/modules.yml", "evergreen/uncommitted.yml"}, getChangedEvergreenConfigFiles(t.Context(), dir, base, ""))
	})
}
