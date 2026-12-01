package model

import (
	"fmt"
	"net/url"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/model/artifact"
	"github.com/evergreen-ci/evergreen/util"
	"github.com/evergreen-ci/utility"
)

type APIAssociatedLink struct {
	Name *string `json:"name" extensions:"!x-nullable"`
	Link *string `json:"url" extensions:"!x-nullable"`
}

type APIFile struct {
	// Human-readable name of the file
	Name *string `json:"name" extensions:"!x-nullable"`
	// Link to the file
	Link       *string `json:"url" extensions:"!x-nullable"`
	URLParsley *string `json:"url_parsley" extensions:"x-nullable"`
	// Determines who can see the file in the UI
	Visibility *string `json:"visibility" extensions:"!x-nullable"`
	// When true, these artifacts are excluded from reproduction
	IgnoreForFetch  bool                `json:"ignore_for_fetch"`
	ContentType     *string             `json:"content_type" extensions:"!x-nullable"`
	AssociatedLinks []APIAssociatedLink `json:"associated_links" extensions:"!x-nullable"`
}

type APIEntry struct {
	TaskId          *string   `json:"task_id"`
	TaskDisplayName *string   `json:"task_name"`
	BuildId         *string   `json:"build"`
	Files           []APIFile `json:"files"`
	Execution       int       `json:"execution"`
}

func (f *APIFile) BuildFromService(file artifact.File) {
	f.ContentType = utility.ToStringPtr(file.ContentType)
	f.Name = utility.ToStringPtr(file.Name)
	link := file.Link
	if util.CheckURL(link) != nil {
		link = ""
	}
	f.Link = utility.ToStringPtr(link)
	f.Visibility = utility.ToStringPtr(file.Visibility)
	f.IgnoreForFetch = file.IgnoreForFetch

	associatedLinks := []APIAssociatedLink{}
	for _, link := range file.AssociatedLinks {
		if util.CheckURL(link.Link) != nil {
			continue
		}
		apiLink := APIAssociatedLink{
			Name: utility.ToStringPtr(link.Name),
			Link: utility.ToStringPtr(link.Link),
		}
		associatedLinks = append(associatedLinks, apiLink)
	}
	f.AssociatedLinks = associatedLinks

}

func (f *APIFile) GetLogURL(env evergreen.Environment, taskID string, execution int) {
	settings := env.Settings()

	contentType := utility.FromStringPtr(f.ContentType)
	if contentType == "" {
		return
	}
	if _, ok := artifact.CanonicalizeStreamingContentType(contentType, settings.Ui.FileStreamingContentTypes); ok {
		fileName := utility.FromStringPtr(f.Name)
		if fileName == "" {
			return
		}
		f.URLParsley = utility.ToStringPtr(fmt.Sprintf("%s/taskFile/%s/%d/%s", settings.Ui.ParsleyUrl, taskID, execution, url.PathEscape(fileName)))
	}
}

func (f *APIFile) ToService() artifact.File {
	associatedLinks := []artifact.AssociatedLink{}
	for _, link := range f.AssociatedLinks {
		associatedLinks = append(associatedLinks, artifact.AssociatedLink{
			Name: utility.FromStringPtr(link.Name),
			Link: utility.FromStringPtr(link.Link),
		})
	}

	return artifact.File{
		ContentType:     utility.FromStringPtr(f.ContentType),
		Name:            utility.FromStringPtr(f.Name),
		Link:            utility.FromStringPtr(f.Link),
		Visibility:      utility.FromStringPtr(f.Visibility),
		IgnoreForFetch:  f.IgnoreForFetch,
		AssociatedLinks: associatedLinks,
	}
}

func (e *APIEntry) BuildFromService(v artifact.Entry) {
	e.TaskId = utility.ToStringPtr(v.TaskId)
	e.TaskDisplayName = utility.ToStringPtr(v.TaskDisplayName)
	e.BuildId = utility.ToStringPtr(v.BuildId)
	e.Execution = v.Execution
	for _, file := range v.Files {
		apiFile := APIFile{}
		apiFile.BuildFromService(file)
		e.Files = append(e.Files, apiFile)
	}
}

func (e *APIEntry) ToService() artifact.Entry {
	entry := artifact.Entry{
		TaskId:          utility.FromStringPtr(e.TaskId),
		TaskDisplayName: utility.FromStringPtr(e.TaskDisplayName),
		BuildId:         utility.FromStringPtr(e.BuildId),
		Execution:       e.Execution,
	}
	for _, apiFile := range e.Files {
		entry.Files = append(entry.Files, apiFile.ToService())
	}

	return entry
}
