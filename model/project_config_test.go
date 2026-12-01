package model

import (
	"testing"

	"github.com/evergreen-ci/evergreen/db"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreateConfig(t *testing.T) {
	assert.NoError(t, db.ClearCollections(ProjectConfigCollection))
	projYml := `
task_groups:
- name: task_group_name
  setup_task:
  - command: shell.exec
    params:
      script: "echo hi"
create_time: 2022-12-15T17:18:32Z
`
	pc, err := CreateProjectConfig([]byte(projYml), "")
	assert.NoError(t, err)
	assert.Nil(t, pc)

	projYml = `
task_groups:
- name: task_group_name
  setup_task:
  - command: shell.exec
    params:
      script: "echo hi"
build_baron_settings:
  ticket_create_project: BF
  ticket_create_issue_type: Bug
  ticket_search_projects: ["BF"]

github_pr_aliases:
  - variant: "^ubuntu1604$"
    task: ".*"

`
	pc, err = CreateProjectConfig([]byte(projYml), "")
	assert.NoError(t, err)
	assert.NotNil(t, pc)
	assert.Equal(t, []string{"BF"}, pc.BuildBaronSettings.TicketSearchProjects)
	assert.Equal(t, "BF", pc.BuildBaronSettings.TicketCreateProject)
	assert.Equal(t, "Bug", pc.BuildBaronSettings.TicketCreateIssueType)

	projYml = `
github_pr_aliases:
  - variant_tags: ["pr-default"]
    task: ".*"
  - variant_tags: ["pr-e2e"]
    task: ".*"
    required_labels: ["evergreen:e2e"]
`
	pc, err = CreateProjectConfig([]byte(projYml), "")
	assert.NoError(t, err)
	assert.NotNil(t, pc)
	assert.Len(t, pc.GitHubPRAliases, 2)
	assert.Empty(t, pc.GitHubPRAliases[0].RequiredLabels)
	assert.Equal(t, []string{"evergreen:e2e"}, pc.GitHubPRAliases[1].RequiredLabels)

	projYml = `
commit_queue_aliases:
  - variant: "^ubuntu1604$"
    task: ".*"
merge_queue_aliases:
  - variant: "^lint$"
    task: ".*"
`
	pc, err = CreateProjectConfig([]byte(projYml), "")
	assert.NoError(t, err)
	require.NotNil(t, pc)
	assert.Len(t, pc.CommitQueueAliases, 2)
	assert.Empty(t, pc.MergeQueueAliases)

	pp, err := createIntermediateProject([]byte(projYml), true, nil)
	require.NoError(t, err)
	require.NotNil(t, pp.projectConfigFields)
	assert.Len(t, pp.projectConfigFields.CommitQueueAliases, 2)
	assert.Empty(t, pp.projectConfigFields.MergeQueueAliases)

	projYml = `
merge_queue_aliases:
  - variant: "^lint$"
    task: ".*"
`
	pc, err = CreateProjectConfig([]byte(projYml), "")
	assert.NoError(t, err)
	require.NotNil(t, pc)
	require.Len(t, pc.CommitQueueAliases, 1)
	assert.Equal(t, "^lint$", pc.CommitQueueAliases[0].Variant)
}
