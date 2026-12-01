package operations

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetEvergreenConfigFilesReturnsOnlyEvergreenConfig(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "evergreen"), 0755))
	files := map[string]string{
		"evergreen/tasks.yml": `
tasks:
  - name: my_task
    commands:
      - command: shell.exec
`,
		"evergreen/functions.yaml": `
functions:
  my_func:
    - command: shell.exec
`,
		"suite.yml": `
test_kind: js_test
selector:
  roots:
    - jstests/core/*.js
`,
		"not_yaml.txt": "tasks:\n  - name: my_task\n",
	}
	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(content), 0644))
	}

	configFiles := getEvergreenConfigFiles(root, []string{
		"evergreen/tasks.yml",
		"evergreen/functions.yaml",
		"suite.yml",
		"not_yaml.txt",
		"missing.yml",
	})
	assert.ElementsMatch(t, []string{"evergreen/tasks.yml", "evergreen/functions.yaml"}, configFiles)
}
