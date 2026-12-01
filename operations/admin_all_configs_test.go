package operations

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/evergreen-ci/evergreen/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestFetchAndWriteConfigsSkipsUnsafeIdentifiers checks that an identifier from
// the server can never choose a traversal path for the output file.
func TestFetchAndWriteConfigsSkipsUnsafeIdentifiers(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/projects/") && strings.HasSuffix(r.URL.Path, "/versions") {
			_, _ = w.Write([]byte(`{"versions": [{"version_id": "v1"}]}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/config") {
			_, _ = w.Write([]byte("tasks: []\n"))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)

	dir := t.TempDir()
	c := &legacyClient{APIRoot: server.URL}
	projects := []model.ProjectRef{
		{Id: "p1", Identifier: "safe_project", Enabled: true},
		{Id: "p2", Identifier: "../evil", Enabled: true},
		{Id: "p3", Identifier: "a/b", Enabled: true},
		{Id: "p4", Identifier: "..", Enabled: true},
		{Id: "p5", Identifier: "", Enabled: true},
	}
	require.NoError(t, fetchAndWriteConfigs(t.Context(), c, projects, false, dir))

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "safe_project.yml", entries[0].Name())

	// Nothing escaped the target directory.
	parent := filepath.Dir(dir)
	siblings, err := os.ReadDir(parent)
	require.NoError(t, err)
	assert.Len(t, siblings, 1, "no files should be written outside the target directory")
}
