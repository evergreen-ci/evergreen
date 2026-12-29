package model

import (
	"testing"

	"github.com/evergreen-ci/evergreen/model/artifact"
	"github.com/evergreen-ci/evergreen/testutil"
	"github.com/evergreen-ci/utility"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestArtifactModels(t *testing.T) {
	assert := assert.New(t)
	entry := artifact.Entry{
		TaskId:          "myTask",
		TaskDisplayName: "task",
		BuildId:         "b1",
		Execution:       1,
		Files: []artifact.File{
			{
				Name: "file1",
				Link: "https://example.com/file1",
				AssociatedLinks: []artifact.AssociatedLink{
					{
						Name: "hello_world",
						Link: "https://hello_world.example.com",
					},
				},
			},
			{
				Name:            "file2",
				Link:            "https://example.com/file2",
				AssociatedLinks: []artifact.AssociatedLink{},
			},
		},
	}
	apiEntry := APIEntry{}
	apiEntry.BuildFromService(entry)

	origEntry := apiEntry.ToService()
	assert.EqualValues(entry, origEntry)
}

func TestAPIFileBuildFromService(t *testing.T) {
	assert := assert.New(t)
	file := artifact.File{
		Name:           "file1",
		Link:           "https://example.com/file1",
		Visibility:     "public",
		IgnoreForFetch: true,
		ContentType:    "text/plain",
		AssociatedLinks: []artifact.AssociatedLink{
			{
				Name: "hello_world",
				Link: "https://hello_world.example.com",
			},
		},
	}
	apiFile := APIFile{}
	apiFile.BuildFromService(file)

	origFile := apiFile.ToService()
	assert.EqualValues(file, origFile)

	env := testutil.NewEnvironment(t.Context(), t)
	apiFile.GetLogURL(env, "t1", 1)
	assert.Equal("https://localhost:4173/taskFile/t1/1/file1", utility.FromStringPtr(apiFile.URLParsley))

	file = artifact.File{
		Name:           "some complex/file name",
		Link:           "https://example.com/file1",
		Visibility:     "public",
		IgnoreForFetch: true,
		ContentType:    "text/plain",
	}
	apiFile = APIFile{}
	apiFile.BuildFromService(file)
	apiFile.GetLogURL(env, "t1", 1)
	assert.Equal("https://localhost:4173/taskFile/t1/1/some%20complex%2Ffile%20name", utility.FromStringPtr(apiFile.URLParsley))

}

func TestAPIFileBuildFromServiceValidatesLinks(t *testing.T) {
	for name, invalidURL := range map[string]string{
		"JavaScript": "javascript:alert(1)",
		"Data":       "data:text/html,<script>alert(1)</script>",
		"Malformed":  "https://[invalid",
		"Hostless":   "https:///report.html",
	} {
		t.Run(name, func(t *testing.T) {
			apiFile := APIFile{}
			apiFile.BuildFromService(artifact.File{
				Name: "report",
				Link: invalidURL,
				AssociatedLinks: []artifact.AssociatedLink{
					{Name: "unsafe", Link: invalidURL},
					{Name: "valid", Link: "https://example.com/coverage.html"},
				},
			})

			assert.Equal(t, "", utility.FromStringPtr(apiFile.Link))
			require.Len(t, apiFile.AssociatedLinks, 1)
			assert.Equal(t, "valid", utility.FromStringPtr(apiFile.AssociatedLinks[0].Name))
			assert.Equal(t, "https://example.com/coverage.html", utility.FromStringPtr(apiFile.AssociatedLinks[0].Link))
		})
	}

	for _, link := range []string{
		"http://example.com/report.html",
		"https://example.com/report.html",
		"https://example.com/report100%.html",
		"t2://internal.example.com/report",
	} {
		t.Run(link, func(t *testing.T) {
			apiFile := APIFile{}
			apiFile.BuildFromService(artifact.File{
				Link: link,
				AssociatedLinks: []artifact.AssociatedLink{
					{Name: "coverage", Link: link},
				},
			})

			assert.Equal(t, link, utility.FromStringPtr(apiFile.Link))
			require.Len(t, apiFile.AssociatedLinks, 1)
			assert.Equal(t, link, utility.FromStringPtr(apiFile.AssociatedLinks[0].Link))
		})
	}
}

func TestAPIFileGetLogURLOnlyForStreamableContentType(t *testing.T) {
	env := testutil.NewEnvironment(t.Context(), t)

	for name, testCase := range map[string]struct {
		contentType    string
		expectsParsley bool
	}{
		"StreamableTypeGetsRawLink": {
			contentType:    "text/plain",
			expectsParsley: true,
		},
		"AmbiguousMultiValuedTypeGetsNoRawLink": {
			contentType: "text/plain,text/html",
		},
		"UnstreamableTypeGetsNoRawLink": {
			contentType: "text/html",
		},
	} {
		t.Run(name, func(t *testing.T) {
			file := artifact.File{
				Name:        "file1",
				Link:        "l1",
				Visibility:  "public",
				ContentType: testCase.contentType,
			}
			apiFile := APIFile{}
			apiFile.BuildFromService(file)
			apiFile.GetLogURL(env, "t1", 1)
			require.Equal(t, testCase.expectsParsley, apiFile.URLParsley != nil)
		})
	}
}
