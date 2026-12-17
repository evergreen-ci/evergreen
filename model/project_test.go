package model

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/cloud/parameterstore/fakeparameter"
	"github.com/evergreen-ci/evergreen/db"
	mgobson "github.com/evergreen-ci/evergreen/db/mgo/bson"
	"github.com/evergreen-ci/evergreen/mock"
	"github.com/evergreen-ci/evergreen/model/build"
	"github.com/evergreen-ci/evergreen/model/distro"
	"github.com/evergreen-ci/evergreen/model/event"
	"github.com/evergreen-ci/evergreen/model/host"
	"github.com/evergreen-ci/evergreen/model/manifest"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/evergreen/testutil"
	"github.com/evergreen-ci/evergreen/thirdparty"
	"github.com/evergreen-ci/evergreen/util"
	"github.com/evergreen-ci/utility"
	. "github.com/smartystreets/goconvey/convey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"go.mongodb.org/mongo-driver/bson"
	"gopkg.in/yaml.v3"
)

func init() {
	testutil.Setup()
}

func TestFindProject(t *testing.T) {
	assert.NoError(t, db.Clear(ProjectRefCollection))
	projRef := &ProjectRef{
		Id: "project_test",
	}
	assert.NoError(t, projRef.Insert(t.Context()))
	Convey("When finding a project", t, func() {
		Convey("an error should be thrown if the project ref's identifier is nil", func() {
			projRef := &ProjectRef{
				Id: "",
			}
			version, project, pp, err := FindLatestVersionWithValidProject(t.Context(), projRef.Id, false)
			So(err, ShouldNotBeNil)
			So(project, ShouldBeNil)
			So(pp, ShouldBeNil)
			So(version, ShouldBeNil)
		})

		Convey("if the project file exists and is valid, the project spec within"+
			"should be unmarshalled and returned", func() {
			So(db.ClearCollections(VersionCollection, ParserProjectCollection), ShouldBeNil)
			v := &Version{
				Id:         "my_version",
				Owner:      "fakeowner",
				Repo:       "fakerepo",
				Branch:     "fakebranch",
				Identifier: "project_test",
				Requester:  evergreen.RepotrackerVersionRequester,
			}
			pp := ParserProject{
				Id: "my_version",
			}
			p := &ProjectRef{
				Id:     "project_test",
				Owner:  "fakeowner",
				Repo:   "fakerepo",
				Branch: "fakebranch",
			}
			require.NoError(t, pp.Insert(t.Context()))
			require.NoError(t, v.Insert(t.Context()), "failed to insert test version: %v", v)
			_, _, _, err := FindLatestVersionWithValidProject(t.Context(), p.Id, false)
			So(err, ShouldBeNil)

		})
		Convey("if the first version is somehow malformed, return an earlier one", func() {
			So(db.ClearCollections(VersionCollection, ParserProjectCollection), ShouldBeNil)
			badVersion := &Version{
				Id:                  "bad_version",
				Owner:               "fakeowner",
				Repo:                "fakerepo",
				Branch:              "fakebranch",
				Identifier:          "project_test",
				Requester:           evergreen.RepotrackerVersionRequester,
				RevisionOrderNumber: 10,
				Errors:              []string{"this is a bad version"},
			}
			goodVersion := &Version{
				Id:                  "good_version",
				Owner:               "fakeowner",
				Repo:                "fakerepo",
				Branch:              "fakebranch",
				Identifier:          "project_test",
				Requester:           evergreen.RepotrackerVersionRequester,
				RevisionOrderNumber: 8,
			}
			pp := &ParserProject{}
			err := util.UnmarshalYAMLWithFallback([]byte("owner: fakeowner\nrepo: fakerepo\nbranch: fakebranch"), &pp)
			So(err, ShouldBeNil)
			pp.Id = "good_version"
			So(badVersion.Insert(t.Context()), ShouldBeNil)
			So(goodVersion.Insert(t.Context()), ShouldBeNil)
			So(pp.Insert(t.Context()), ShouldBeNil)
			v, p, pp, err := FindLatestVersionWithValidProject(t.Context(), "project_test", false)
			So(err, ShouldBeNil)
			So(pp, ShouldNotBeNil)
			So(pp.Id, ShouldEqual, "good_version")
			So(p, ShouldNotBeNil)
			So(v.Id, ShouldEqual, "good_version")
		})
		Convey("if a pre generation parser project exists, it should be pulled", func() {
			So(db.ClearCollections(VersionCollection, ParserProjectCollection), ShouldBeNil)
			goodVersion := &Version{
				Id:                  "good_version",
				Owner:               "fakeowner",
				Repo:                "fakerepo",
				Branch:              "fakebranch",
				Identifier:          "project_test",
				Requester:           evergreen.RepotrackerVersionRequester,
				RevisionOrderNumber: 8,
			}
			pp := &ParserProject{}
			err := util.UnmarshalYAMLWithFallback([]byte("owner: fakeowner\nrepo: fakerepo\nbranch: fakebranch"), &pp)
			So(err, ShouldBeNil)
			pp.Id = "good_version"
			So(goodVersion.Insert(t.Context()), ShouldBeNil)
			So(pp.Insert(t.Context()), ShouldBeNil)
			pp.Id = "pre_generation_good_version"
			So(pp.Insert(t.Context()), ShouldBeNil)
			v, p, pp, err := FindLatestVersionWithValidProject(t.Context(), "project_test", true)
			So(err, ShouldBeNil)
			So(pp, ShouldNotBeNil)
			So(pp.Id, ShouldEqual, "pre_generation_good_version")
			So(p, ShouldNotBeNil)
			So(v.Id, ShouldEqual, "good_version")
		})
		Convey("error if no version exists", func() {
			So(db.ClearCollections(VersionCollection, ParserProjectCollection), ShouldBeNil)
			_, _, _, err := FindLatestVersionWithValidProject(t.Context(), "project_test", false)
			So(err, ShouldNotBeNil)
		})
	})

}

func TestFindTaskForVariantReturnsCopyWithoutMutatingProject(t *testing.T) {
	for _, test := range []struct {
		name     string
		taskName string
		unitName string
	}{
		{name: "StandaloneTask", taskName: "standalone", unitName: "standalone"},
		{name: "TaskGroup", taskName: "group", unitName: "group"},
		{name: "TaskGroupMember", taskName: "member", unitName: "group"},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := &Project{
				Tasks: []ProjectTask{
					{Name: "standalone"},
					{Name: "member", Patchable: utility.FalsePtr()},
				},
				TaskGroups: []TaskGroup{{Name: "group", Tasks: []string{"member"}}},
				BuildVariants: []BuildVariant{{
					Name:      "bv",
					Patchable: utility.TruePtr(),
					Tasks: []BuildVariantTaskUnit{
						{Name: "standalone"},
						{Name: "group", PatchOnly: utility.TruePtr()},
					},
				}},
			}

			bvt := p.FindTaskForVariant(test.taskName, "bv")
			require.NotNil(t, bvt)
			assert.Equal(t, test.unitName, bvt.Name)
			if test.taskName == "member" {
				assert.Equal(t, utility.FalsePtr(), bvt.Patchable)
				assert.Equal(t, utility.TruePtr(), bvt.PatchOnly)
			}
			assert.Nil(t, p.BuildVariants[0].Tasks[1].Patchable)

			bvt.Name = "changed"
			bvt.Disable = utility.TruePtr()
			unchanged := p.FindTaskForVariant(test.taskName, "bv")
			require.NotNil(t, unchanged)
			assert.Equal(t, test.unitName, unchanged.Name)
			assert.Nil(t, unchanged.Disable)
		})
	}
}

func TestFindBuildVariantReturnsCopyWithoutMutatingProject(t *testing.T) {
	p := &Project{BuildVariants: []BuildVariant{{Name: "first"}, {Name: "last"}}}
	bv := p.FindBuildVariant("last")
	require.NotNil(t, bv)
	assert.Equal(t, "last", bv.Name)
	bv.Name = "changed"
	bv.Activate = utility.FalsePtr()
	assert.Equal(t, "last", p.BuildVariants[1].Name)
	assert.Nil(t, p.BuildVariants[1].Activate)
	assert.Nil(t, p.FindBuildVariant("missing"))
}

func TestFindTaskGroupForTask(t *testing.T) {
	parserProject := &ParserProject{
		Tasks: []parserTask{
			{Name: "t1"},
			{Name: "t2"},
			{Name: "tg1t1"},
			{Name: "tg1t2"},
			{Name: "tg1t3"},
			{Name: "tg1t4"},
			{Name: "tg2t1"},
			{Name: "tg2t2"},
			{Name: "tg3t1"},
			{Name: "tg3t2"},
			{Name: "tg4t1"},
			{Name: "tg4t2"},
		},
		BuildVariants: []parserBV{
			{Name: "v1", Tasks: []parserBVTaskUnit{
				{Name: "t1"},
				{Name: "t2"},
				{Name: "tg1t1"},
				{Name: "tg1t2"},
				{Name: "tg1t3"},
				{Name: "tg1t4"},
				{Name: "tg3"},
			}},
			{Name: "v2", Tasks: []parserBVTaskUnit{
				{Name: "t1"},
				{Name: "tg2t1"},
				{Name: "tg2t2"},
			}},
		},
		TaskGroups: []parserTaskGroup{
			{Name: "tg1", Tasks: []string{"tg1t1", "tg1t2", "tg1t3", "tg1t4"}},
			{Name: "tg2", Tasks: []string{"tg2t1", "tg2t2"}},
			{Name: "tg3", Tasks: []string{"tg3t1", "tg3t2"}},
		},
	}
	p, err := TranslateProject(t.Context(), parserProject)
	require.NoError(t, err)
	assert.NotNil(t, p)

	t.Run("NotFoundTaskGroupWhenDefinedIndividually", func(t *testing.T) {
		tg1Tasks := []string{"tg1t1", "tg1t2", "tg1t3", "tg1t4"}
		for _, task := range tg1Tasks {
			tg := p.FindTaskGroupForTask("v1", task)
			require.Nil(t, tg, "finding task group for task %s", task)
		}

		tg2Tasks := []string{"tg2t1", "tg2t2"}
		for _, task := range tg2Tasks {
			tg := p.FindTaskGroupForTask("v2", task)
			require.Nil(t, tg, "finding task group for task %s", task)
		}
	})

	t.Run("FindsTaskGroupWhenDefinedAsATaskGroup", func(t *testing.T) {
		tg3Tasks := []string{"tg3t1", "tg3t2"}
		for _, task := range tg3Tasks {
			tg := p.FindTaskGroupForTask("v1", task)
			require.NotNil(t, tg, "finding task group for task %s", task)
			assert.Equal(t, "tg3", tg.Name)
		}
	})

	t.Run("ReturnsNilForNonTaskGroupTask", func(t *testing.T) {
		tg := p.FindTaskGroupForTask("v1", "t1")
		assert.Nil(t, tg)
	})
}

func TestFindTaskGroupForTaskPreservesVariantOrderAndReturnsCopy(t *testing.T) {
	p := &Project{
		TaskGroups: []TaskGroup{
			{Name: "first", Tasks: []string{"shared"}, MaxHosts: 1},
			{Name: "second", Tasks: []string{"shared"}, MaxHosts: 2},
		},
		BuildVariants: []BuildVariant{
			{Name: "bv", Tasks: []BuildVariantTaskUnit{{Name: "second"}, {Name: "first"}}},
		},
	}

	tg := p.FindTaskGroupForTask("bv", "shared")
	require.NotNil(t, tg)
	assert.Equal(t, "second", tg.Name)
	assert.Equal(t, 2, tg.MaxHosts)

	tg.Name = "changed"
	tg.MaxHosts = 3
	assert.Equal(t, "second", p.TaskGroups[1].Name)
	assert.Equal(t, 2, p.TaskGroups[1].MaxHosts)

	p.BuildVariants[0].Tasks = []BuildVariantTaskUnit{{Name: "first"}, {Name: "second"}}
	tg = p.FindTaskGroupForTask("bv", "shared")
	require.NotNil(t, tg)
	assert.Equal(t, "first", tg.Name)
	assert.Equal(t, 1, tg.MaxHosts)
	assert.Nil(t, p.FindTaskGroupForTask("missing", "shared"))
}

func TestGetVariantMappings(t *testing.T) {

	Convey("With a project", t, func() {

		Convey("getting variant mappings should return a map of the build"+
			" variant names to their display names", func() {

			project := &Project{
				BuildVariants: []BuildVariant{
					{
						Name:        "bv1",
						DisplayName: "bv1",
					},
					{
						Name:        "bv2",
						DisplayName: "dsp2",
					},
					{
						Name:        "blecch",
						DisplayName: "blecchdisplay",
					},
				},
			}

			mappings := project.GetVariantMappings()
			So(len(mappings), ShouldEqual, 3)
			So(mappings["bv1"], ShouldEqual, "bv1")
			So(mappings["bv2"], ShouldEqual, "dsp2")
			So(mappings["blecch"], ShouldEqual, "blecchdisplay")

		})

	})

}

func TestPopulateBVT(t *testing.T) {

	Convey("With a test Project and BuildVariantTaskUnit", t, func() {

		project := &Project{
			Tasks: []ProjectTask{
				{
					Name:            "task1",
					ExecTimeoutSecs: 500,
					Stepback:        utility.FalsePtr(),
					DependsOn:       []TaskUnitDependency{{Name: "other"}},
					Priority:        1000,
					Patchable:       utility.FalsePtr(),
				},
			},
			BuildVariants: []BuildVariant{
				{
					Name:  "test",
					Tasks: []BuildVariantTaskUnit{{Name: "task1", Variant: "test", Priority: 5}},
				},
			},
		}

		Convey("updating a BuildVariantTaskUnit with unset fields", func() {
			bvt := project.BuildVariants[0].Tasks[0]
			projectTask := project.FindProjectTask("task1")
			So(projectTask, ShouldNotBeNil)
			So(projectTask.Name, ShouldEqual, "task1")
			bvt.Populate(*projectTask, project.BuildVariants[0])

			Convey("should inherit the unset fields from the Project", func() {
				So(bvt.Name, ShouldEqual, "task1")
				So(bvt.Stepback, ShouldNotBeNil)
				So(bvt.Patchable, ShouldNotBeNil)
				So(len(bvt.DependsOn), ShouldEqual, 1)

				Convey("but not set fields", func() { So(bvt.Priority, ShouldEqual, 5) })
			})
		})

		Convey("updating a BuildVariantTaskUnit with set fields", func() {
			bvt := BuildVariantTaskUnit{
				Name:      "task1",
				Variant:   "bv",
				Stepback:  utility.TruePtr(),
				DependsOn: []TaskUnitDependency{{Name: "task2"}, {Name: "task3"}},
			}
			projectTask := project.FindProjectTask("task1")
			So(projectTask, ShouldNotBeNil)
			So(projectTask.Name, ShouldEqual, "task1")
			bvt.Populate(*projectTask, project.BuildVariants[0])

			Convey("should not inherit set fields from the Project", func() {
				So(bvt.Name, ShouldEqual, "task1")
				So(bvt.Stepback, ShouldNotBeNil)
				So(*bvt.Stepback, ShouldBeTrue)
				So(len(bvt.DependsOn), ShouldEqual, 2)

				Convey("but unset fields should", func() { So(bvt.Priority, ShouldEqual, 1000) })
			})
		})
	})
}

func TestIgnoresAllFiles(t *testing.T) {
	Convey("With test Project.Ignore setups and a list of.py, .yml, and .md files", t, func() {
		files := []string{
			"src/cool/test.py",
			"etc/other_config.yml",
			"README.md",
		}
		Convey("a project with an empty ignore field should never ignore files", func() {
			p := &Project{Ignore: []string{}}
			So(p.IgnoresAllFiles(files), ShouldBeFalse)
		})
		Convey("a project with a * ignore field should always ignore files", func() {
			p := &Project{Ignore: []string{"*"}}
			So(p.IgnoresAllFiles(files), ShouldBeTrue)
		})
		Convey("a project that ignores .py files should not ignore all files", func() {
			p := &Project{Ignore: []string{"*.py"}}
			So(p.IgnoresAllFiles(files), ShouldBeFalse)
		})
		Convey("a project that ignores .py, .yml, and .md files should ignore all files", func() {
			p := &Project{Ignore: []string{"*.py", "*.yml", "*.md"}}
			So(p.IgnoresAllFiles(files), ShouldBeTrue)
		})
		Convey("a project that ignores all files by name should ignore all files", func() {
			p := &Project{Ignore: []string{
				"src/cool/test.py",
				"etc/other_config.yml",
				"README.md",
			}}
			So(p.IgnoresAllFiles(files), ShouldBeTrue)
		})
		Convey("a project that ignores all files by dir should ignore all files", func() {
			p := &Project{Ignore: []string{"src/*", "etc/*", "README.md"}}
			So(p.IgnoresAllFiles(files), ShouldBeTrue)
		})
		Convey("a project with negations should not ignore all files", func() {
			p := &Project{Ignore: []string{"*", "!src/cool/*"}}
			So(p.IgnoresAllFiles(files), ShouldBeFalse)
		})
		Convey("a project with a negated filetype should not ignore all files", func() {
			p := &Project{Ignore: []string{"src/*", "!*.py", "*yml", "*.md"}}
			So(p.IgnoresAllFiles(files), ShouldBeFalse)
		})
	})
}

func TestPopulateExpansions(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	require.NoError(db.ClearCollections(VersionCollection, patch.Collection, ProjectRefCollection,
		task.Collection, ParserProjectCollection))
	defer func() {
		require.NoError(db.ClearCollections(VersionCollection, patch.Collection, ProjectRefCollection,
			task.Collection, ParserProjectCollection))
	}()

	h := host.Host{
		Id: "h",
		Distro: distro.Distro{
			Id:      "d1",
			Arch:    "linux_amd64",
			WorkDir: "/home/evg",
			Expansions: []distro.Expansion{
				{
					Key:   "note",
					Value: "huge success",
				},
				{
					Key:   "cake",
					Value: "truth",
				},
			},
		},
	}
	projectRef := &ProjectRef{
		Id:         "mci",
		Identifier: "mci-favorite",
		Owner:      "my_org",
		Repo:       "my_repo",
		RemotePath: "evergreen.yml",
		TestSelection: TestSelectionSettings{
			Allowed:        utility.TruePtr(),
			DefaultEnabled: utility.TruePtr(),
		},
	}
	require.NoError(projectRef.Insert(t.Context()))
	v := &Version{
		Id:                  "v1",
		Branch:              "main",
		Author:              "somebody",
		AuthorEmail:         "somebody@somewhere.com",
		RevisionOrderNumber: 42,
		Requester:           evergreen.GitTagRequester,
		TriggeredByGitTag: GitTag{
			Tag: "release",
		},
	}
	require.NoError(v.Insert(t.Context()))
	taskDoc := &task.Task{
		Id:           "t1",
		DisplayName:  "magical task",
		Version:      "v1",
		Execution:    0,
		BuildId:      "b1",
		BuildVariant: "magic",
		Revision:     "0ed7cbd33263043fa95aadb3f6068ef8d076854a",
		Project:      "mci",
		Requester:    evergreen.GitTagRequester,
	}

	expansions, err := PopulateExpansions(t.Context(), taskDoc, &h, "")
	require.NoError(err)
	require.Len(map[string]string(expansions), 29)
	assert.Equal("0", expansions.Get("execution"))
	assert.Equal("v1", expansions.Get("version_id"))
	assert.Equal("t1", expansions.Get("task_id"))
	assert.Equal("magical task", expansions.Get("task_name"))
	assert.Equal("b1", expansions.Get("build_id"))
	assert.Equal("magic", expansions.Get("build_variant"))
	assert.Equal("false", expansions.Get("is_test_selection_enabled"))
	assert.Equal("0ed7cbd33263043fa95aadb3f6068ef8d076854a", expansions.Get("revision"))
	assert.Equal("0ed7cbd33263043fa95aadb3f6068ef8d076854a", expansions.Get("github_commit"))
	assert.Equal("mci-favorite", expansions.Get("project"))
	assert.Equal("mci", expansions.Get("project_id"))
	assert.Equal("mci-favorite", expansions.Get("project_identifier"))
	assert.Equal("my_org", expansions.Get("github_org"))
	assert.Equal("my_repo", expansions.Get("github_repo"))
	assert.Equal("evergreen.yml", expansions.Get("config_file_path"))
	assert.Equal("main", expansions.Get("branch_name"))
	assert.Equal("somebody", expansions.Get("author"))
	assert.Equal("somebody@somewhere.com", expansions.Get("author_email"))
	assert.Equal("d1", expansions.Get("distro_id"))
	assert.Equal("linux_amd64", expansions.Get("distro_arch"))
	assert.Equal("release", expansions.Get("triggered_by_git_tag"))
	assert.True(expansions.Exists("created_at"))
	assert.Equal("42", expansions.Get("revision_order_id"))
	assert.Equal("", expansions.Get("is_patch"))
	assert.False(expansions.Exists("is_commit_queue"))
	assert.Equal("github_tag", expansions.Get("requester"))
	assert.False(expansions.Exists("github_pr_number"))
	assert.False(expansions.Exists("github_author"))
	taskDoc.TestSelectionEnabled = true

	require.NoError(VersionUpdateOne(t.Context(), bson.M{VersionIdKey: v.Id}, bson.M{
		"$set": bson.M{VersionRequesterKey: evergreen.RepotrackerVersionRequester},
	}))
	taskDoc.Requester = evergreen.RepotrackerVersionRequester
	expansions, err = PopulateExpansions(t.Context(), taskDoc, &h, "")
	require.NoError(err)
	assert.Equal("false", expansions.Get("is_test_selection_enabled"))

	projectRef.TestSelection.MainlineDefaultEnabled = utility.TruePtr()
	require.NoError(projectRef.Replace(t.Context()))
	expansions, err = PopulateExpansions(t.Context(), taskDoc, &h, "")
	require.NoError(err)
	assert.Equal("true", expansions.Get("is_test_selection_enabled"))

	require.NoError(VersionUpdateOne(t.Context(), bson.M{VersionIdKey: v.Id}, bson.M{
		"$set": bson.M{VersionRequesterKey: evergreen.PatchVersionRequester},
	}))
	taskDoc.Requester = evergreen.PatchVersionRequester
	p := patch.Patch{
		Version: v.Id,
	}
	require.NoError(p.Insert(t.Context()))

	expansions, err = PopulateExpansions(t.Context(), taskDoc, &h, "")
	require.NoError(err)
	require.Len(map[string]string(expansions), 29)
	assert.Equal("true", expansions.Get("is_test_selection_enabled"))
	assert.Equal("true", expansions.Get("is_patch"))
	assert.Equal("patch", expansions.Get("requester"))
	assert.Equal("my_repo", expansions.Get("github_repo"))
	assert.False(expansions.Exists("is_commit_queue"))
	assert.False(expansions.Exists("github_pr_number"))
	assert.False(expansions.Exists("github_author"))
	assert.False(expansions.Exists("triggered_by_git_tag"))
	require.NoError(db.ClearCollections(patch.Collection))

	require.NoError(VersionUpdateOne(t.Context(), bson.M{VersionIdKey: v.Id}, bson.M{
		"$set": bson.M{VersionRequesterKey: evergreen.GithubMergeRequester},
	}))
	p = patch.Patch{
		Version: v.Id,
		GithubMergeData: thirdparty.GithubMergeGroup{
			Org:        "my_org",
			Repo:       "my_repo",
			HeadBranch: "merge_head_branch",
			HeadSHA:    "merge_head_sha",
			HeadCommit: "merge_head_commit",
		},
	}
	require.NoError(p.Insert(t.Context()))
	expansions, err = PopulateExpansions(t.Context(), taskDoc, &h, "")
	require.NoError(err)
	require.Len(map[string]string(expansions), 32)
	assert.Equal("true", expansions.Get("is_patch"))
	assert.Equal("true", expansions.Get("is_commit_queue"))
	assert.Equal("true", expansions.Get("is_merge_queue"))
	assert.Equal("github_merge_queue", expansions.Get("requester"))
	assert.Equal("my_org", expansions.Get("github_org"))
	assert.Equal("my_repo", expansions.Get("github_repo"))
	assert.Equal("merge_head_branch", expansions.Get("github_head_branch"))
	require.NoError(db.ClearCollections(patch.Collection))

	require.NoError(VersionUpdateOne(t.Context(), bson.M{VersionIdKey: v.Id}, bson.M{
		"$set": bson.M{VersionRequesterKey: evergreen.GithubPRRequester},
	}))
	p = patch.Patch{
		Version:         v.Id,
		GithubPatchData: thirdparty.GithubPatch{HeadOwner: "my_org"},
	}
	require.NoError(p.Insert(t.Context()))
	expansions, err = PopulateExpansions(t.Context(), taskDoc, &h, "")
	require.NoError(err)
	require.Len(map[string]string(expansions), 33)
	assert.Equal("true", expansions.Get("is_patch"))
	assert.Equal("github_pr", expansions.Get("requester"))
	assert.False(expansions.Exists("is_commit_queue"))
	assert.False(expansions.Exists("triggered_by_git_tag"))
	assert.True(expansions.Exists("github_repo"))
	assert.True(expansions.Exists("github_author"))
	assert.True(expansions.Exists("github_pr_number"))
	assert.True(expansions.Exists("github_pr_head_branch"))
	assert.True(expansions.Exists("github_pr_base_branch"))
	assert.True(expansions.Exists("github_commit"))
	require.NoError(db.ClearCollections(patch.Collection))

	require.NoError(VersionUpdateOne(t.Context(), bson.M{VersionIdKey: v.Id}, bson.M{
		"$set": bson.M{VersionRequesterKey: evergreen.GithubMergeRequester},
	}))
	mergeQueuePRPatch := patch.Patch{
		Version: v.Id,
		GithubPatchData: thirdparty.GithubPatch{
			PRNumber:          43,
			BaseOwner:         "my_org",
			BaseRepo:          "my_repo",
			HeadOwner:         "my_org",
			HeadHash:          "def456",
			BaseBranch:        "main",
			HeadBranch:        "trunk-merge/pr-42/0d4f0f6a",
			Author:            thirdparty.TrunkGitHubAppLogin,
			TrunkMergeQueuePR: true,
		},
	}
	require.NoError(mergeQueuePRPatch.Insert(t.Context()))
	expansions, err = PopulateExpansions(t.Context(), taskDoc, &h, "")
	require.NoError(err)
	assert.Equal("github_merge_queue", expansions.Get("requester"))
	assert.Equal("true", expansions.Get("is_commit_queue"))
	assert.Equal("true", expansions.Get("is_merge_queue"))
	assert.Equal("43", expansions.Get("github_pr_number"))
	assert.Equal("trunk-merge/pr-42/0d4f0f6a", expansions.Get("github_pr_head_branch"))
	assert.Equal("main", expansions.Get("github_pr_base_branch"))
	assert.Equal("def456", expansions.Get("github_commit"))
	assert.Equal("trunk-merge/pr-42/0d4f0f6a", expansions.Get("github_head_branch"))
	require.NoError(db.ClearCollections(patch.Collection))
	require.NoError(VersionUpdateOne(t.Context(), bson.M{VersionIdKey: v.Id}, bson.M{
		"$set": bson.M{VersionRequesterKey: evergreen.GithubPRRequester},
	}))

	patchDoc := &patch.Patch{
		Version: v.Id,
		GithubPatchData: thirdparty.GithubPatch{
			PRNumber:   42,
			BaseOwner:  "my_org",
			BaseRepo:   "my_repo",
			HeadOwner:  "my_org",
			Author:     "octocat",
			HeadHash:   "abc123",
			BaseBranch: "main",
			HeadBranch: "zackary_bisect",
		},
	}
	require.NoError(patchDoc.Insert(t.Context()))

	expansions, err = PopulateExpansions(t.Context(), taskDoc, &h, "")
	require.NoError(err)
	require.Len(map[string]string(expansions), 33)
	assert.Equal("github_pr", expansions.Get("requester"))
	assert.Equal("true", expansions.Get("is_patch"))
	assert.Equal("my_repo", expansions.Get("github_repo"))
	assert.Equal("octocat", expansions.Get("github_author"))
	assert.Equal("42", expansions.Get("github_pr_number"))
	assert.Equal("42", expansions.Get("github_pr_number"))
	assert.Equal("main", expansions.Get("github_pr_base_branch"))
	assert.Equal("zackary_bisect", expansions.Get("github_pr_head_branch"))
	assert.Equal("abc123", expansions.Get("github_commit"))
	assert.Equal("my_org", expansions.Get("github_org"))

	upstreamTask := task.Task{
		Id:       "upstreamTask",
		Status:   evergreen.TaskFailed,
		Revision: "abc",
		Project:  "upstreamProject",
		Version:  "upstreamVersion",
	}
	assert.NoError(upstreamTask.Insert(t.Context()))
	upstreamProject := ProjectRef{
		Id:     "upstreamProject",
		Branch: "idk",
	}
	require.NoError(upstreamProject.Insert(t.Context()))
	taskDoc.TriggerID = "upstreamTask"
	taskDoc.TriggerType = ProjectTriggerLevelTask
	expansions, err = PopulateExpansions(t.Context(), taskDoc, &h, "")
	require.NoError(err)
	require.Len(map[string]string(expansions), 42)
	assert.Equal(taskDoc.TriggerID, expansions.Get("trigger_event_identifier"))
	assert.Equal(taskDoc.TriggerType, expansions.Get("trigger_event_type"))
	assert.Equal(upstreamTask.Revision, expansions.Get("trigger_revision"))
	assert.Equal(upstreamTask.Status, expansions.Get("trigger_status"))
	assert.Equal(upstreamTask.Version, expansions.Get("trigger_version"))
	assert.Equal(upstreamProject.Branch, expansions.Get("trigger_branch"))
}

func TestPopulateExpansionsChildPatch(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	require.NoError(db.ClearCollections(VersionCollection, patch.Collection, ProjectRefCollection, task.Collection))

	h := host.Host{
		Id: "h",
		Distro: distro.Distro{
			Id:      "d1",
			WorkDir: "/home/evg",
		},
	}

	projectRef := &ProjectRef{
		Id:         "mci",
		Identifier: "mci-favorite",
		Owner:      "my_org",
		Repo:       "my_repo",
	}
	require.NoError(projectRef.Insert(t.Context()))

	// Create parent patch and project
	parentRef := &ProjectRef{
		Id:         "parentProject",
		Identifier: "parent project",
		Owner:      "parent_org",
		Repo:       "parent_repo",
		Branch:     "parent_branch",
	}
	require.NoError(parentRef.Insert(t.Context()))

	parentPatch := &patch.Patch{
		Id:      mgobson.NewObjectId(),
		Project: "parentProject",
	}
	require.NoError(parentPatch.Insert(t.Context()))

	// Create child version with parent patch ID
	childVersion := &Version{
		Id:            "childVersion",
		Branch:        "childBranch",
		Author:        "childAuthor",
		Requester:     evergreen.PatchVersionRequester,
		ParentPatchID: parentPatch.Id.Hex(),
	}
	require.NoError(childVersion.Insert(t.Context()))
	childPatch := &patch.Patch{
		Version: childVersion.Id,
		Triggers: patch.TriggerInfo{
			ParentAsModule: "parentModule",
		},
	}
	require.NoError(childPatch.Insert(t.Context()))

	taskDoc := &task.Task{
		Id:           "t1",
		DisplayName:  "test task",
		Version:      childVersion.Id,
		Execution:    0,
		BuildId:      "b1",
		BuildVariant: "bv1",
		Revision:     "abc123",
		Project:      "mci",
	}

	expansions, err := PopulateExpansions(t.Context(), taskDoc, &h, "")
	require.NoError(err)

	assert.Equal(childVersion.ParentPatchID, expansions.Get("parent_patch_id"))
	assert.Equal(childPatch.Triggers.ParentAsModule, expansions.Get("parent_project_module"))
}

type projectSuite struct {
	project *Project
	vars    ProjectVars
	aliases []ProjectAlias
	suite.Suite
}

func TestProjectSuite(t *testing.T) {
	suite.Run(t, &projectSuite{})
}

func (s *projectSuite) SetupTest() {
	s.Require().NoError(db.ClearCollections(ProjectRefCollection, ProjectVarsCollection, fakeparameter.Collection, ProjectAliasCollection, VersionCollection, build.Collection, task.Collection))
	pRef := ProjectRef{
		Id: "project",
	}
	s.Require().NoError(pRef.Insert(s.T().Context()))
	s.vars = ProjectVars{
		Id: pRef.Id,
	}
	s.Require().NoError(s.vars.Insert(s.T().Context()))

	s.aliases = []ProjectAlias{
		{
			ProjectID: pRef.Id,
			Alias:     "all",
			Variant:   ".*",
			Task:      ".*",
		},
		{
			ProjectID: pRef.Id,
			Alias:     "bv2",
			Variant:   ".*_2",
			Task:      ".*",
		},
		{
			ProjectID: pRef.Id,
			Alias:     "2tasks",
			Variant:   ".*",
			Task:      ".*_2",
		},
		{
			ProjectID: pRef.Id,
			Alias:     "aTags",
			Variant:   ".*",
			TaskTags:  []string{"a"},
		},
		{
			ProjectID: pRef.Id,
			Alias:     "2tasks(obsolete)", // Remains from times when tags and tasks were allowed together
			Variant:   ".*",
			Task:      ".*_2",
		},
		{
			ProjectID: pRef.Id,
			Alias:     "memes",
			Variant:   ".*",
			Task:      "memes",
		},
		{
			ProjectID: pRef.Id,
			Alias:     "disabled_stuff",
			Variant:   "bv_3",
			Task:      "disabled_.*",
		},
		{
			ProjectID: pRef.Id,
			Alias:     "part_of_memes",
			Variant:   "bv_1",
			TaskTags:  []string{"part_of_memes"},
		},
		{
			ProjectID:   pRef.Id,
			Alias:       "even_bvs",
			VariantTags: []string{"even"},
			TaskTags:    []string{"a"},
		},
	}
	for _, alias := range s.aliases {
		s.NoError(alias.Upsert(s.T().Context()))
	}
	s.project = &Project{
		Identifier: pRef.Id,
		BuildVariants: []BuildVariant{
			{
				Name: "bv_1",
				Tasks: []BuildVariantTaskUnit{
					{
						Name:    "a_task_1",
						Variant: "bv_1",
						CreateCheckRun: &CheckRun{
							PathToOutputs: "",
						},
					},
					{
						Name:    "a_task_2",
						Variant: "bv_1",
						CreateCheckRun: &CheckRun{
							PathToOutputs: "",
						},
					},
					{
						Name:    "b_task_1",
						Variant: "bv_1",
					},
					{
						Name:    "b_task_2",
						Variant: "bv_1",
					},
					{
						Name:    "9001_task",
						Variant: "bv_1",
						DependsOn: []TaskUnitDependency{
							{
								Name:    "a_task_2",
								Variant: "bv_2",
							},
						},
					},
					{
						Name:    "very_task",
						Variant: "bv_1",
					},
					{
						Name:      "another_disabled_task",
						Variant:   "bv_1",
						Patchable: utility.FalsePtr(),
					},
				},
				DisplayTasks: []patch.DisplayTask{
					{
						Name:      "memes",
						ExecTasks: []string{"9001_task", "very_task", "another_disabled_task"},
					},
				},
			},
			{
				Name: "bv_2",
				Tags: []string{"even"},
				Tasks: []BuildVariantTaskUnit{
					{
						Name:    "a_task_1",
						Variant: "bv_2",
					},
					{
						Name:    "a_task_2",
						Variant: "bv_2",
					},
					{
						Name:    "b_task_1",
						Variant: "bv_2",
					},
					{
						Name:    "b_task_2",
						Variant: "bv_2",
					},
					{
						Name:      "another_disabled_task",
						Variant:   "bv_2",
						Patchable: utility.TruePtr(),
					},
				},
			},
			{
				Name: "bv_3",
				Tasks: []BuildVariantTaskUnit{
					{
						Name:    "disabled_task",
						Variant: "bv_3",
						Disable: utility.TruePtr(),
					},
				},
			},
		},
		Tasks: []ProjectTask{
			{
				Name: "a_task_1",
				Tags: []string{"a", "1"},
			},
			{
				Name: "a_task_2",
				Tags: []string{"a", "2"},
				Commands: []PluginCommandConf{
					{
						Command: "shell.exec",
					},
					{
						Command: "generate.tasks",
					},
				},
			},
			{
				Name: "b_task_1",
				Tags: []string{"b", "1"},
				Commands: []PluginCommandConf{
					{
						Command: "shell.exec",
					},
					{
						Function: "go generate a thing",
					},
				},
			},
			{
				Name: "b_task_2",
				Tags: []string{"b", "2"},
			},
			{
				Name: "9001_task",
			},
			{
				Name: "very_task",
				Tags: []string{"part_of_memes"},
			},
			{
				Name: "disabled_task",
			},
			{
				Name:      "another_disabled_task",
				Patchable: utility.FalsePtr(),
			},
		},
		Functions: map[string]*YAMLCommandSet{
			"go generate a thing": {
				MultiCommand: []PluginCommandConf{
					{
						Command: "shell.exec",
					},
					{
						Command: "generate.tasks",
					},
					{
						Command: "shell.exec",
					},
				},
			},
		},
	}
}

func (s *projectSuite) TestAliasResolution() {
	// test that .* on variants and tasks selects everything
	pairs, err := s.project.BuildProjectTVPairsWithAlias([]ProjectAlias{s.aliases[0]}, evergreen.PatchVersionRequester, "")
	s.NoError(err)
	s.Len(pairs.ExecTasks, 11)
	pairStrs := make([]string, len(pairs.ExecTasks))
	for i, p := range pairs.ExecTasks {
		pairStrs[i] = p.String()
	}
	s.Contains(pairStrs, "bv_1/a_task_1")
	s.Contains(pairStrs, "bv_1/a_task_2")
	s.Contains(pairStrs, "bv_1/b_task_1")
	s.Contains(pairStrs, "bv_1/b_task_2")
	s.Contains(pairStrs, "bv_1/9001_task")
	s.Contains(pairStrs, "bv_1/very_task")
	s.Contains(pairStrs, "bv_2/a_task_1")
	s.Contains(pairStrs, "bv_2/a_task_2")
	s.Contains(pairStrs, "bv_2/b_task_1")
	s.Contains(pairStrs, "bv_2/b_task_2")
	s.Contains(pairStrs, "bv_2/another_disabled_task")
	s.Require().Len(pairs.DisplayTasks, 1)
	s.Equal("bv_1/memes", pairs.DisplayTasks[0].String())

	// test that the .*_2 regex on variants selects just bv_2
	pairs, err = s.project.BuildProjectTVPairsWithAlias([]ProjectAlias{s.aliases[1]}, evergreen.PatchVersionRequester, "")
	s.NoError(err)
	s.Len(pairs.ExecTasks, 5)
	for _, pair := range pairs.ExecTasks {
		s.Equal("bv_2", pair.Variant)
	}
	s.Empty(pairs.DisplayTasks)

	// test that the .*_2 regex on tasks selects just the _2 tasks
	pairs, err = s.project.BuildProjectTVPairsWithAlias([]ProjectAlias{s.aliases[2]}, evergreen.PatchVersionRequester, "")
	s.NoError(err)
	s.Len(pairs.ExecTasks, 4)
	for _, pair := range pairs.ExecTasks {
		s.Contains(pair.TaskName, "task_2")
	}
	s.Empty(pairs.DisplayTasks)

	// test that the 'a' tag only selects 'a' tasks
	pairs, err = s.project.BuildProjectTVPairsWithAlias([]ProjectAlias{s.aliases[3]}, evergreen.PatchVersionRequester, "")
	s.NoError(err)
	s.Len(pairs.ExecTasks, 4)
	for _, pair := range pairs.ExecTasks {
		s.Contains(pair.TaskName, "a_task")
	}
	s.Empty(pairs.DisplayTasks)

	// test that the .*_2 regex selects the union of both
	pairs, err = s.project.BuildProjectTVPairsWithAlias([]ProjectAlias{s.aliases[4]}, evergreen.PatchVersionRequester, "")
	s.NoError(err)
	s.Len(pairs.ExecTasks, 4)
	for _, pair := range pairs.ExecTasks {
		s.NotEqual("b_task_1", pair.TaskName)
	}
	s.Empty(pairs.DisplayTasks)

	// test for display tasks
	pairs, err = s.project.BuildProjectTVPairsWithAlias([]ProjectAlias{s.aliases[5]}, evergreen.PatchVersionRequester, "")
	s.NoError(err)
	s.Empty(pairs.ExecTasks)
	s.Require().Len(pairs.DisplayTasks, 1)
	s.Equal("bv_1/memes", pairs.DisplayTasks[0].String())

	// test for alias including a task belong to a disabled variant
	pairs, err = s.project.BuildProjectTVPairsWithAlias([]ProjectAlias{s.aliases[6]}, evergreen.PatchVersionRequester, "")
	s.NoError(err)
	s.Empty(pairs.ExecTasks)
	s.Empty(pairs.DisplayTasks)

	pairs, err = s.project.BuildProjectTVPairsWithAlias([]ProjectAlias{s.aliases[8]}, evergreen.PatchVersionRequester, "")
	s.NoError(err)
	s.Require().Len(pairs.ExecTasks, 2)
	s.Equal("bv_2/a_task_1", pairs.ExecTasks[0].String())
	s.Equal("bv_2/a_task_2", pairs.ExecTasks[1].String())
	s.Empty(pairs.DisplayTasks)
}

func (s *projectSuite) TestCheckRunCount() {
	pairs := TaskVariantPairs{
		ExecTasks: TVPairSet{
			TVPair{
				Variant:  "bv_1",
				TaskName: "a_task_1",
			},
			TVPair{
				Variant:  "bv_1",
				TaskName: "a_task_2",
			},
			TVPair{
				Variant:  "bv_1",
				TaskName: "a_task_3",
			},
		},
	}

	checkRunCount := s.project.GetNumCheckRunsFromTaskVariantPairs(&pairs)
	s.Equal(2, checkRunCount)

	variantTasks := []patch.VariantTasks{
		{
			Variant: "bv_1",
			Tasks:   []string{"a_task_1", "a_task_2", "a_task_3"},
		},
	}
	checkRunCount = s.project.GetNumCheckRunsFromVariantTasks(variantTasks)
	s.Equal(2, checkRunCount)

}
func (s *projectSuite) TestBuildProjectTVPairs() {
	// test all expansions
	patchDoc := patch.Patch{
		BuildVariants: []string{"all"},
		Tasks:         []string{"all"},
	}

	s.project.BuildProjectTVPairs(s.T().Context(), &patchDoc, []string{evergreen.PatchVersionRequester})

	s.Len(patchDoc.BuildVariants, 2)
	s.ElementsMatch([]string{"bv_1", "bv_2"}, patchDoc.BuildVariants)
	s.Len(patchDoc.Tasks, 7)
	s.ElementsMatch([]string{
		"a_task_1",
		"a_task_2",
		"b_task_1",
		"b_task_2",
		"9001_task",
		"very_task",
		"another_disabled_task"}, patchDoc.Tasks)
	for _, vt := range patchDoc.VariantsTasks {
		switch vt.Variant {
		case "bv_1":
			s.ElementsMatch([]string{
				"a_task_1",
				"a_task_2",
				"b_task_1",
				"b_task_2",
				"9001_task",
				"very_task",
			}, vt.Tasks)
			s.Len(vt.DisplayTasks, 1)
		case "bv_2":
			s.ElementsMatch([]string{
				"a_task_1",
				"a_task_2",
				"b_task_1",
				"b_task_2",
				"another_disabled_task",
			}, vt.Tasks)
			s.Empty(vt.DisplayTasks)
		default:
			s.Fail("unexpected variant '%s'", vt.Variant)
		}
	}

	// test all tasks expansion with named buildvariant expands unnamed buildvariant
	patchDoc.BuildVariants = []string{"bv_1"}
	patchDoc.Tasks = []string{"all"}
	patchDoc.VariantsTasks = []patch.VariantTasks{}

	s.project.BuildProjectTVPairs(s.T().Context(), &patchDoc, []string{evergreen.PatchVersionRequester})

	s.Len(patchDoc.BuildVariants, 2)
	s.Len(patchDoc.Tasks, 6)

	// test all variants expansion with named task
	patchDoc.BuildVariants = []string{"all"}
	patchDoc.VariantsTasks = []patch.VariantTasks{}

	s.project.BuildProjectTVPairs(s.T().Context(), &patchDoc, []string{evergreen.PatchVersionRequester})

	s.Len(patchDoc.BuildVariants, 2)
	s.Len(patchDoc.Tasks, 6)
}

func (s *projectSuite) TestResolvePatchVTsMultipleAliases() {
	req := (&patch.Patch{}).GetRequester()
	flatten := func(vts []patch.VariantTasks) []string {
		var out []string
		for _, vt := range vts {
			for _, t := range vt.Tasks {
				out = append(out, vt.Variant+"/"+t)
			}
		}
		return out
	}
	resolve := func(aliases ...string) []string {
		_, _, vts := s.project.ResolvePatchVTs(s.T().Context(), &patch.Patch{}, req, aliases, false, "")
		return flatten(vts)
	}

	// A duplicated alias resolves to the same pairs, with no duplicates.
	single := resolve("aTags")
	dup := resolve("aTags", "aTags")
	s.NotEmpty(single)
	s.ElementsMatch(single, dup)
	s.Len(dup, len(utility.UniqueStrings(dup)))

	// Two different (overlapping) aliases union their pairs, deduped.
	a := resolve("bv2")
	b := resolve("2tasks")
	union := resolve("bv2", "2tasks")
	s.ElementsMatch(utility.UniqueStrings(append(append([]string{}, a...), b...)), union)
}

func (s *projectSuite) TestResolvePatchVTs() {
	// Specifying all.
	patchDoc := patch.Patch{
		BuildVariants: []string{"all"},
		Tasks:         []string{"all"},
	}

	bvs, tasks, variantTasks := s.project.ResolvePatchVTs(s.T().Context(), &patchDoc, patchDoc.GetRequester(), nil, true, "")
	s.Len(bvs, 2)
	s.ElementsMatch([]string{"bv_1", "bv_2"}, bvs)
	s.Len(tasks, 7)
	s.ElementsMatch([]string{
		"a_task_1",
		"a_task_2",
		"b_task_1",
		"b_task_2",
		"9001_task",
		"very_task",
		"another_disabled_task"}, tasks)
	s.Len(variantTasks, 2)
	for _, vt := range variantTasks {
		switch vt.Variant {
		case "bv_1":
			s.ElementsMatch([]string{
				"a_task_1",
				"a_task_2",
				"b_task_1",
				"b_task_2",
				"9001_task",
				"very_task",
			}, vt.Tasks)
			s.Len(vt.DisplayTasks, 1)
		case "bv_2":
			s.ElementsMatch([]string{
				"a_task_1",
				"a_task_2",
				"b_task_1",
				"b_task_2",
				"another_disabled_task",
			}, vt.Tasks)
			s.Empty(vt.DisplayTasks)
		default:
			s.Fail("unexpected variant '%s'", vt.Variant)
		}
	}

	// Build variant and tasks override regex.
	patchDoc = patch.Patch{
		BuildVariants:      []string{"all"},
		Tasks:              []string{"all"},
		RegexBuildVariants: []string{"^bv_"},
		RegexTasks:         []string{"_1$"},
	}

	bvs, tasks, variantTasks = s.project.ResolvePatchVTs(s.T().Context(), &patchDoc, patchDoc.GetRequester(), nil, true, "")
	s.Len(bvs, 2)
	s.Len(tasks, 7)
	s.Len(variantTasks, 2)

	// Regex build variants and tasks.
	patchDoc = patch.Patch{
		RegexBuildVariants: []string{".*"},
		RegexTasks:         []string{"_1$"},
	}

	bvs, tasks, variantTasks = s.project.ResolvePatchVTs(s.T().Context(), &patchDoc, patchDoc.GetRequester(), nil, true, "")
	s.Len(bvs, 2)
	s.Contains(bvs, "bv_1")
	s.Contains(bvs, "bv_2")
	s.Len(tasks, 2)
	s.Contains(tasks, "a_task_1")
	s.Contains(tasks, "b_task_1")
	s.Len(variantTasks, 2)
	for _, vt := range variantTasks {
		s.Len(vt.Tasks, 2)
		s.Contains(vt.Tasks, "a_task_1")
		s.Contains(vt.Tasks, "b_task_1")
		s.Empty(vt.DisplayTasks)
		s.Contains([]string{"bv_1", "bv_2"}, vt.Variant)
	}

	// Specifying all build variants and giving it regex tasks.
	patchDoc = patch.Patch{
		BuildVariants: []string{"all"},
		RegexTasks:    []string{"_1$"},
	}

	bvs, tasks, variantTasks = s.project.ResolvePatchVTs(s.T().Context(), &patchDoc, patchDoc.GetRequester(), nil, true, "")
	s.Len(bvs, 2)
	s.Contains(bvs, "bv_1")
	s.Contains(bvs, "bv_2")
	s.Len(tasks, 2)
	s.Contains(tasks, "a_task_1")
	s.Contains(tasks, "b_task_1")
	s.Len(variantTasks, 2)
	for _, vt := range variantTasks {
		s.Len(vt.Tasks, 2)
		s.Contains(vt.Tasks, "a_task_1")
		s.Contains(vt.Tasks, "b_task_1")
		s.Empty(vt.DisplayTasks)
		s.Contains([]string{"bv_1", "bv_2"}, vt.Variant)
	}

	// Specifying build variants and giving it regex tasks.
	patchDoc = patch.Patch{
		BuildVariants: []string{"bv_1", "bv_2"},
		RegexTasks:    []string{"_1$"},
	}

	bvs, tasks, variantTasks = s.project.ResolvePatchVTs(s.T().Context(), &patchDoc, patchDoc.GetRequester(), nil, true, "")
	s.Len(bvs, 2)
	s.Contains(bvs, "bv_1")
	s.Contains(bvs, "bv_2")
	s.Len(tasks, 2)
	s.Contains(tasks, "a_task_1")
	s.Contains(tasks, "b_task_1")
	s.Len(variantTasks, 2)
	for _, vt := range variantTasks {
		s.Len(vt.Tasks, 2)
		s.Contains(vt.Tasks, "a_task_1")
		s.Contains(vt.Tasks, "b_task_1")
		s.Empty(vt.DisplayTasks)
		s.Contains([]string{"bv_1", "bv_2"}, vt.Variant)
	}

	// Alias adds on to the selected regex tasks.
	patchDoc = patch.Patch{
		RegexBuildVariants: []string{".*"},
		RegexTasks:         []string{"_1$"},
	}

	bvs, tasks, variantTasks = s.project.ResolvePatchVTs(s.T().Context(), &patchDoc, patchDoc.GetRequester(), []string{"aTags"}, true, "")
	s.Len(bvs, 2)
	s.Contains(bvs, "bv_1")
	s.Contains(bvs, "bv_2")
	s.Len(tasks, 3)
	s.Contains(tasks, "a_task_1")
	s.Contains(tasks, "a_task_2")
	s.Contains(tasks, "b_task_1")
	s.Len(variantTasks, 2)
	for _, vt := range variantTasks {
		s.Len(vt.Tasks, 3)
		s.Contains(vt.Tasks, "a_task_1")
		s.Contains(vt.Tasks, "a_task_2")
		s.Contains(vt.Tasks, "b_task_1")
		s.Empty(vt.DisplayTasks)
		s.Contains([]string{"bv_1", "bv_2"}, vt.Variant)
	}

	// Specifying tags only.
	patchDoc = patch.Patch{
		BuildVariants: []string{".even"},
		Tasks:         []string{".a", ".1"},
	}

	bvs, tasks, variantTasks = s.project.ResolvePatchVTs(s.T().Context(), &patchDoc, patchDoc.GetRequester(), nil, true, "")
	s.Len(bvs, 1)
	s.Contains(bvs, "bv_2")
	s.Len(tasks, 3)
	s.Contains(tasks, "a_task_1")
	s.Contains(tasks, "b_task_1")
	s.Contains(tasks, "a_task_2")
	s.Len(variantTasks, 1)
	for _, vt := range variantTasks {
		s.Len(vt.Tasks, 3)
		s.Contains(vt.Tasks, "a_task_1")
		s.Contains(vt.Tasks, "b_task_1")
		s.Contains(vt.Tasks, "a_task_2")
		s.Empty(vt.DisplayTasks)
		s.Contains([]string{"bv_2"}, vt.Variant)
	}

	// Specifying tags and names.
	patchDoc = patch.Patch{
		BuildVariants: []string{".even", "bv_1"},
		Tasks:         []string{".a", ".1", "b_task_2"},
	}

	bvs, tasks, variantTasks = s.project.ResolvePatchVTs(s.T().Context(), &patchDoc, patchDoc.GetRequester(), nil, true, "")
	s.Len(bvs, 2)
	s.Contains(bvs, "bv_1")
	s.Contains(bvs, "bv_2")
	s.Len(tasks, 4)
	s.Contains(tasks, "a_task_1")
	s.Contains(tasks, "b_task_1")
	s.Contains(tasks, "a_task_2")
	s.Contains(tasks, "b_task_2")
	s.Len(variantTasks, 2)
	for _, vt := range variantTasks {
		s.Len(vt.Tasks, 4)
		s.Contains(vt.Tasks, "a_task_1")
		s.Contains(vt.Tasks, "b_task_1")
		s.Contains(vt.Tasks, "a_task_2")
		s.Contains(vt.Tasks, "b_task_2")
		s.Empty(vt.DisplayTasks)
		s.Contains([]string{"bv_1", "bv_2"}, vt.Variant)
	}

	// Specifying tags, regex, and names.
	patchDoc = patch.Patch{
		BuildVariants: []string{".even", "bv_1"},
		Tasks:         []string{".a"},
		RegexTasks:    []string{"_1$"},
	}

	bvs, tasks, variantTasks = s.project.ResolvePatchVTs(s.T().Context(), &patchDoc, patchDoc.GetRequester(), nil, true, "")
	s.Len(bvs, 2)
	s.Contains(bvs, "bv_1")
	s.Contains(bvs, "bv_2")
	s.Len(tasks, 3)
	s.Contains(tasks, "a_task_1")
	s.Contains(tasks, "b_task_1")
	s.Contains(tasks, "a_task_2")
	s.Len(variantTasks, 2)
	for _, vt := range variantTasks {
		s.Len(vt.Tasks, 3)
		s.Contains(vt.Tasks, "a_task_1")
		s.Contains(vt.Tasks, "b_task_1")
		s.Contains(vt.Tasks, "a_task_2")
		s.Empty(vt.DisplayTasks)
		s.Contains([]string{"bv_1", "bv_2"}, vt.Variant)
	}

}

func (s *projectSuite) TestBuildProjectTVPairsWithAlias() {
	patchDoc := patch.Patch{}

	s.project.BuildProjectTVPairs(s.T().Context(), &patchDoc, []string{"2tasks(obsolete)"})

	s.Len(patchDoc.BuildVariants, 2)
	s.Contains(patchDoc.BuildVariants, "bv_1")
	s.Contains(patchDoc.BuildVariants, "bv_2")
	s.Len(patchDoc.Tasks, 2)
	s.Contains(patchDoc.Tasks, "a_task_2")
	s.Contains(patchDoc.Tasks, "b_task_2")

	for _, vt := range patchDoc.VariantsTasks {
		s.Len(vt.Tasks, 2)
		s.Contains(vt.Tasks, "a_task_2")
		s.Contains(vt.Tasks, "b_task_2")
		s.Empty(vt.DisplayTasks)
		if vt.Variant != "bv_1" && vt.Variant != "bv_2" {
			s.T().Fail()
		}
	}
}

func (s *projectSuite) TestBuildProjectTVPairsWithBadBuildVariant() {
	patchDoc := patch.Patch{
		BuildVariants: []string{"bv_1", "bv_2", "totallynotreal"},
		Tasks:         []string{"a_task_1", "b_task_1"},
	}

	s.project.BuildProjectTVPairs(s.T().Context(), &patchDoc, nil)

	s.Require().Len(patchDoc.Tasks, 2)
	s.Contains(patchDoc.Tasks, "a_task_1")
	s.Contains(patchDoc.Tasks, "b_task_1")
	s.Contains(patchDoc.BuildVariants, "bv_1")
	s.Contains(patchDoc.BuildVariants, "bv_2")
	s.Len(patchDoc.VariantsTasks, 2)
	for _, vt := range patchDoc.VariantsTasks {
		if vt.Variant == "bv_1" || vt.Variant == "bv_2" {
			s.Len(vt.Tasks, 2)
			s.Contains(vt.Tasks, "a_task_1")
			s.Contains(vt.Tasks, "b_task_1")
		} else {
			s.T().Fail()
		}
		s.Empty(vt.DisplayTasks)
	}
}

func (s *projectSuite) TestBuildProjectTVPairsWithAliasWithTags() {
	patchDoc := patch.Patch{}

	s.project.BuildProjectTVPairs(s.T().Context(), &patchDoc, []string{"aTags"})

	s.Len(patchDoc.BuildVariants, 2)
	s.Contains(patchDoc.BuildVariants, "bv_1")
	s.Contains(patchDoc.BuildVariants, "bv_2")
	s.Len(patchDoc.Tasks, 2)
	s.Contains(patchDoc.Tasks, "a_task_1")
	s.Contains(patchDoc.Tasks, "a_task_2")

	for _, vt := range patchDoc.VariantsTasks {
		s.Len(vt.Tasks, 2)
		s.Contains(vt.Tasks, "a_task_1")
		s.Contains(vt.Tasks, "a_task_2")
		if vt.Variant != "bv_1" && vt.Variant != "bv_2" {
			s.T().Fail()
		}
		s.Empty(vt.DisplayTasks)
	}
}

func (s *projectSuite) TestBuildProjectTVPairsWithAliasWithDisplayTask() {
	patchDoc := patch.Patch{}

	s.project.BuildProjectTVPairs(s.T().Context(), &patchDoc, []string{"memes"})
	s.Len(patchDoc.BuildVariants, 2)
	s.Contains(patchDoc.BuildVariants, "bv_1")
	s.Contains(patchDoc.BuildVariants, "bv_2")
	s.Len(patchDoc.Tasks, 3)
	s.Contains(patchDoc.Tasks, "very_task")
	s.Require().Len(patchDoc.VariantsTasks, 2)
	for _, vt := range patchDoc.VariantsTasks {
		if vt.Variant == "bv_1" {
			s.Contains(vt.Tasks, "very_task")
			s.Require().Len(vt.DisplayTasks, 1)
			s.Equal("memes", vt.DisplayTasks[0].Name)

		} else if vt.Variant == "bv_2" {
			s.Contains(vt.Tasks, "a_task_2")
			s.Empty(vt.DisplayTasks)

		} else {
			s.T().Fail()
		}
	}

}

func (s *projectSuite) TestBuildProjectTVPairsWithDisabledBuildVariant() {
	patchDoc := patch.Patch{}

	s.project.BuildProjectTVPairs(s.T().Context(), &patchDoc, []string{"disabled_stuff"})
	s.Empty(patchDoc.BuildVariants)
	s.Empty(patchDoc.Tasks)
	s.Empty(patchDoc.VariantsTasks)

	patchDoc = patch.Patch{
		BuildVariants: []string{"bv_3"},
		Tasks:         []string{"disabled_task"},
	}

	s.project.BuildProjectTVPairs(s.T().Context(), &patchDoc, nil)
	s.Empty(patchDoc.BuildVariants)
	s.Empty(patchDoc.Tasks)
	s.Empty(patchDoc.VariantsTasks)
}

func (s *projectSuite) TestBuildProjectTVPairsWithDisplayTaskWithDependencies() {
	patchDoc := patch.Patch{
		BuildVariants: []string{"bv_1", "bv_2"},
		Tasks:         []string{"memes"},
	}

	s.project.BuildProjectTVPairs(s.T().Context(), &patchDoc, nil)
	s.Len(patchDoc.BuildVariants, 2)
	s.Contains(patchDoc.BuildVariants, "bv_1")
	s.Contains(patchDoc.BuildVariants, "bv_2")
	s.Len(patchDoc.Tasks, 3)
	s.Contains(patchDoc.Tasks, "very_task")
	s.Contains(patchDoc.Tasks, "a_task_2")
	s.Require().Len(patchDoc.VariantsTasks, 2)

	for _, vt := range patchDoc.VariantsTasks {
		if vt.Variant == "bv_1" {
			s.Len(vt.Tasks, 2)
			s.Contains(vt.Tasks, "very_task")
			s.Require().Len(vt.DisplayTasks, 1)
			s.Equal("memes", vt.DisplayTasks[0].Name)
			s.Len(vt.DisplayTasks[0].ExecTasks, 3)
			s.Contains(vt.DisplayTasks[0].ExecTasks, "9001_task")
			s.Contains(vt.DisplayTasks[0].ExecTasks, "very_task")
			s.Contains(vt.DisplayTasks[0].ExecTasks, "another_disabled_task")
		} else if vt.Variant == "bv_2" {
			s.Len(vt.Tasks, 1)
			s.Contains(vt.Tasks, "a_task_2")
			s.Empty(vt.DisplayTasks)

		} else {
			s.T().Fail()
		}
	}
}

func (s *projectSuite) TestBuildProjectTVPairsWithExecutionTaskFromTags() {
	patchDoc := patch.Patch{}
	s.project.BuildProjectTVPairs(s.T().Context(), &patchDoc, []string{"part_of_memes"})
	s.Len(patchDoc.BuildVariants, 2)
	s.Contains(patchDoc.BuildVariants, "bv_1")
	s.Len(patchDoc.Tasks, 3)
	s.Contains(patchDoc.Tasks, "very_task")
	s.Contains(patchDoc.Tasks, "9001_task")
	s.Contains(patchDoc.Tasks, "a_task_2")
	s.Len(patchDoc.VariantsTasks, 2)
	for _, vt := range patchDoc.VariantsTasks {
		if vt.Variant == "bv_1" {
			s.Len(vt.Tasks, 2)
			s.Contains(vt.Tasks, "very_task")
			s.Contains(patchDoc.Tasks, "9001_task")
			s.Len(vt.DisplayTasks, 1)
		} else if vt.Variant == "bv_2" {
			s.Len(vt.Tasks, 1)
			s.Contains(vt.Tasks, "a_task_2")
			s.Empty(vt.DisplayTasks)
		}
	}
}

func (s *projectSuite) TestBuildProjectTVPairsWithExecutionTask() {
	patchDoc := patch.Patch{
		BuildVariants: []string{"bv_1"},
		Tasks:         []string{"9001_task"},
	}
	s.project.BuildProjectTVPairs(s.T().Context(), &patchDoc, nil)
	s.Len(patchDoc.BuildVariants, 2)
	s.Contains(patchDoc.BuildVariants, "bv_1")
	s.Contains(patchDoc.BuildVariants, "bv_2")
	s.Len(patchDoc.Tasks, 3)
	s.Contains(patchDoc.Tasks, "9001_task")
	s.Len(patchDoc.VariantsTasks, 2)
}

func (s *projectSuite) TestNewPatchTaskIdTable() {
	p := &Project{
		Identifier: "project_id",
		Tasks: []ProjectTask{
			{
				Name: "task1",
			},
			{
				Name: "task2",
			},
			{
				Name: "task3",
			},
		},
		BuildVariants: []BuildVariant{
			{
				Name:  "test",
				Tasks: []BuildVariantTaskUnit{{Name: "group_1", Variant: "test"}},
			},
		},
		TaskGroups: []TaskGroup{
			{
				Name: "group_1",
				Tasks: []string{
					"task1",
					"task2",
				},
			},
		},
	}
	v := &Version{
		Revision: "revision",
	}
	pairs := TaskVariantPairs{
		ExecTasks: TVPairSet{
			TVPair{
				Variant:  "test",
				TaskName: "group_1",
			},
		},
	}

	config, err := NewTaskIdConfig(p, v, pairs, "project_identifier")
	s.Require().NoError(err)
	s.Empty(config.DisplayTasks)
	s.Len(config.ExecutionTasks, 2)
	s.Equal("project_identifier_test_task1_revision_01_01_01_00_00_00",
		config.ExecutionTasks[TVPair{
			Variant:  "test",
			TaskName: "task1",
		}])
	s.Equal("project_identifier_test_task2_revision_01_01_01_00_00_00",
		config.ExecutionTasks[TVPair{
			Variant:  "test",
			TaskName: "task2",
		}])
}

// TestRoundTripIntermediateProjectWithDependsOn ensures that inlining works correctly in depends_on.
func (s *projectSuite) TestRoundTripIntermediateProjectWithDependsOn() {
	projYml := `
tasks:
- name: test
  depends_on:
    - name: dist-test
`
	intermediate, err := createIntermediateProject([]byte(projYml), false, nil)
	s.NoError(err)
	marshaled, err := yaml.Marshal(intermediate)
	s.NoError(err)
	unmarshaled := ParserProject{}
	s.NoError(yaml.Unmarshal(marshaled, &unmarshaled))
}

func (s *projectSuite) TestFetchVersionsBuildsAndTasks() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	v1 := Version{
		Id:                  "v1",
		Identifier:          s.project.Identifier,
		Revision:            "asdf1",
		Requester:           evergreen.RepotrackerVersionRequester,
		CreateTime:          time.Now(),
		RevisionOrderNumber: 1,
	}
	s.NoError(v1.Insert(s.T().Context()))
	v2 := Version{
		Id:                  "v2",
		Identifier:          s.project.Identifier,
		Revision:            "asdf2",
		Requester:           evergreen.RepotrackerVersionRequester,
		CreateTime:          time.Now().Add(1 * time.Minute),
		RevisionOrderNumber: 2,
	}
	s.NoError(v2.Insert(s.T().Context()))
	v3 := Version{
		Id:                  "v3",
		Identifier:          s.project.Identifier,
		Revision:            "asdf3",
		Requester:           evergreen.RepotrackerVersionRequester,
		CreateTime:          time.Now().Add(5 * time.Minute),
		RevisionOrderNumber: 3,
	}
	s.NoError(v3.Insert(s.T().Context()))
	b1 := build.Build{
		Id:       "b1",
		Version:  v1.Id,
		Revision: v1.Revision,
		Tasks:    []build.TaskCache{{Id: "t1"}, {Id: "t2"}},
	}
	s.NoError(b1.Insert(s.T().Context()))
	b2 := build.Build{
		Id:       "b2",
		Version:  v2.Id,
		Revision: v2.Revision,
	}
	s.NoError(b2.Insert(s.T().Context()))
	b3 := build.Build{
		Id:       "b3",
		Version:  v3.Id,
		Revision: v3.Revision,
	}
	s.NoError(b3.Insert(s.T().Context()))
	t1 := task.Task{
		Id:      "t1",
		BuildId: b1.Id,
		Version: v1.Id,
	}
	s.NoError(t1.Insert(s.T().Context()))
	t2 := task.Task{
		Id:      "t2",
		BuildId: b1.Id,
		Version: v1.Id,
	}
	s.NoError(t2.Insert(s.T().Context()))

	versions, builds, tasks, err := FetchVersionsBuildsAndTasks(ctx, s.project, 0, 10, false)
	s.NoError(err)
	s.Equal(v3.Id, versions[0].Id)
	s.Equal(v2.Id, versions[1].Id)
	s.Equal(v1.Id, versions[2].Id)
	s.Equal(b1.Id, builds[v1.Id][0].Id)
	s.Equal(b2.Id, builds[v2.Id][0].Id)
	s.Equal(b3.Id, builds[v3.Id][0].Id)
	s.Equal(v1.Revision, builds[v1.Id][0].Revision)
	s.Equal(v2.Revision, builds[v2.Id][0].Revision)
	s.Equal(v3.Revision, builds[v3.Id][0].Revision)
	s.Equal(t1.Id, tasks[b1.Id][0].Id)
	s.Equal(t2.Id, tasks[b1.Id][1].Id)
}

func (s *projectSuite) TestIsGenerateTask() {
	s.False(s.project.IsGenerateTask("a_task_1"))
	s.True(s.project.IsGenerateTask("a_task_2"))
	s.True(s.project.IsGenerateTask("b_task_1"))
	s.False(s.project.IsGenerateTask("b_task_2"))
	s.False(s.project.IsGenerateTask("9001_task"))
	s.False(s.project.IsGenerateTask("very_task"))
	s.False(s.project.IsGenerateTask("disabled_task"))
	s.False(s.project.IsGenerateTask("another_disabled_task"))
	s.False(s.project.IsGenerateTask("task_does_not_exist"))

	s.project.buildTaskCache()
	s.True(s.project.IsGenerateTask("a_task_2"))
	s.False(s.project.IsGenerateTask("a_task_1"))
}

func (s *projectSuite) TestFindAllTasksMap() {
	allTasks := s.project.FindAllTasksMap()
	s.Len(allTasks, 8)
	task := allTasks["a_task_1"]
	s.Len(task.Tags, 2)
}

type FindProjectsSuite struct {
	setup    func() error
	teardown func() error
	suite.Suite
}

const (
	repoProjectId  = "repo_mci"
	projEventCount = 10
)

func TestFindProjectsSuite(t *testing.T) {
	s := new(FindProjectsSuite)
	s.setup = func() error {
		s.Require().NoError(db.ClearCollections(ProjectRefCollection, ProjectVarsCollection, fakeparameter.Collection))

		projectWithVars := &ProjectRef{
			Id:         projectId,
			Identifier: projectId,
		}
		projects := []*ProjectRef{
			{
				Id:          "projectA",
				Identifier:  "projectA",
				Enabled:     true,
				CommitQueue: CommitQueueParams{Enabled: utility.TruePtr()},
				Owner:       "evergreen-ci",
				Repo:        "gimlet",
				Branch:      "main",
			},
			{
				Id:          "projectB",
				Identifier:  "projectB",
				Enabled:     true,
				CommitQueue: CommitQueueParams{Enabled: utility.TruePtr()},
				Owner:       "evergreen-ci",
				Repo:        "evergreen",
				Branch:      "main",
			},
			{
				Id:          "projectC",
				Identifier:  "projectC",
				Enabled:     true,
				CommitQueue: CommitQueueParams{Enabled: utility.TruePtr()},
				Owner:       "mongodb",
				Repo:        "mongo",
				Branch:      "main",
			},
			{
				Id:          "projectA-hidden",
				Hidden:      utility.TruePtr(),
				Enabled:     true,
				CommitQueue: CommitQueueParams{Enabled: utility.TruePtr()},
				Owner:       "evergreen-ci",
				Repo:        "gimlet",
				Branch:      "main",
			},
			{
				Id:          "projectB-hidden",
				Hidden:      utility.TruePtr(),
				Enabled:     true,
				CommitQueue: CommitQueueParams{Enabled: utility.TruePtr()},
				Owner:       "evergreen-ci",
				Repo:        "evergreen",
				Branch:      "main",
			},
			{
				Id:          "projectC-hidden",
				Hidden:      utility.TruePtr(),
				Enabled:     true,
				CommitQueue: CommitQueueParams{Enabled: utility.TruePtr()},
				Owner:       "mongodb",
				Repo:        "mongo",
				Branch:      "main",
			},
			{
				Id:         "projectD",
				Identifier: "projectD",
			},
			{
				Id:         "projectE",
				Identifier: "projectE",
			},
			{
				Id:         "projectF",
				Identifier: "projectF",
			},
			{
				Id:     "projectF-hidden",
				Hidden: utility.TruePtr(),
			},
			{
				Id:          "507f1f77bcf86cd799439011",
				Identifier:  "id-1",
				Enabled:     true,
				CommitQueue: CommitQueueParams{Enabled: utility.TruePtr()},
				Owner:       "mongodb",
				Repo:        "test-repo",
				Branch:      "main",
			},
			{
				Id:          "507f1f77bcf86cd799439012",
				Identifier:  "id-2",
				Enabled:     true,
				CommitQueue: CommitQueueParams{Enabled: utility.TruePtr()},
				Owner:       "mongodb",
				Repo:        "test-repo",
				Branch:      "main",
			},
			projectWithVars,
		}

		for _, p := range projects {
			if err := p.Insert(t.Context()); err != nil {
				return err
			}
			if _, err := GetNewRevisionOrderNumber(t.Context(), p.Id); err != nil {
				return err
			}
		}

		vars := &ProjectVars{
			Id:          projectId,
			Vars:        map[string]string{"a": "1", "b": "3"},
			PrivateVars: map[string]bool{"b": true},
		}
		s.NoError(vars.Insert(t.Context()))
		checkParametersNamespacedByProject(s.T(), *vars)

		repoWithVars := &RepoRef{ProjectRef{
			Id: repoProjectId,
		}}
		s.Require().NoError(repoWithVars.Replace(t.Context()))
		repoVars := &ProjectVars{
			Id:          repoProjectId,
			Vars:        map[string]string{"a": "a_from_repo", "c": "new"},
			PrivateVars: map[string]bool{"a": true},
		}
		s.NoError(repoVars.Insert(t.Context()))
		checkParametersNamespacedByProject(s.T(), *repoVars)

		before := getMockProjectSettings()
		after := getMockProjectSettings()
		after.GithubHooksEnabled = false

		h :=
			event.EventLogEntry{
				Timestamp:    time.Now(),
				ResourceType: event.EventResourceTypeProject,
				EventType:    event.EventTypeProjectModified,
				ResourceId:   projectId,
				Data: &ProjectChangeEvent{
					User:   username,
					Before: NewProjectSettingsEvent(before),
					After:  NewProjectSettingsEvent(after),
				},
			}

		s.Require().NoError(db.ClearCollections(event.EventCollection))
		for range projEventCount {
			eventShallowCpy := h
			s.NoError(eventShallowCpy.Log(t.Context()))
		}

		return nil
	}

	s.teardown = func() error {
		return db.Clear(ProjectRefCollection)
	}

	suite.Run(t, s)
}

func (s *FindProjectsSuite) SetupSuite() { s.Require().NoError(s.setup()) }

func (s *FindProjectsSuite) TearDownSuite() {
	s.Require().NoError(s.teardown())
}

func (s *FindProjectsSuite) TestFetchTooManyAsc() {
	projects, err := FindNonHiddenProjects(s.T().Context(), "", 8, 1, "", "", false)
	s.NoError(err)
	s.NotNil(projects)
	s.Len(projects, 8)
}

func (s *FindProjectsSuite) TestFetchTooManyDesc() {
	projects, err := FindNonHiddenProjects(s.T().Context(), "zzz", 8, -1, "", "", false)
	s.NoError(err)
	s.NotNil(projects)
	s.Len(projects, 8)
}

func (s *FindProjectsSuite) TestFetchExactNumber() {
	projects, err := FindNonHiddenProjects(s.T().Context(), "", 3, 1, "", "", false)
	s.NoError(err)
	s.NotNil(projects)
	s.Len(projects, 3)
}

func (s *FindProjectsSuite) TestFetchTooFewAsc() {
	projects, err := FindNonHiddenProjects(s.T().Context(), "", 2, 1, "", "", false)
	s.NoError(err)
	s.NotNil(projects)
	s.Len(projects, 2)
}

func (s *FindProjectsSuite) TestFetchTooFewDesc() {
	projects, err := FindNonHiddenProjects(s.T().Context(), "zzz", 2, -1, "", "", false)
	s.NoError(err)
	s.NotNil(projects)
	s.Len(projects, 2)
}

func (s *FindProjectsSuite) TestFetchKeyWithinBoundAsc() {
	projects, err := FindNonHiddenProjects(s.T().Context(), "projectB", 1, 1, "", "", false)
	s.NoError(err)
	s.Len(projects, 1)
}

func (s *FindProjectsSuite) TestFetchKeyWithinBoundDesc() {
	projects, err := FindNonHiddenProjects(s.T().Context(), "projectD", 1, -1, "", "", false)
	s.NoError(err)
	s.Len(projects, 1)
}

func (s *FindProjectsSuite) TestFetchKeyOutOfBoundAsc() {
	projects, err := FindNonHiddenProjects(s.T().Context(), "zzz", 1, 1, "", "", false)
	s.NoError(err)
	s.Empty(projects)
}

func (s *FindProjectsSuite) TestFetchKeyOutOfBoundDesc() {
	projects, err := FindNonHiddenProjects(s.T().Context(), "aaa", 1, -1, "", "", false)
	s.NoError(err)
	s.Empty(projects)
}

func (s *FindProjectsSuite) TestFilterByOwnerName() {
	// Test filtering by owner "evergreen-ci" - should return projectA and projectB
	projects, err := FindNonHiddenProjects(s.T().Context(), "", 10, 1, "evergreen-ci", "", false)
	s.NoError(err)
	s.Require().Len(projects, 2)
	// Results should be sorted by ID, so projectA comes first
	s.Equal("projectA", projects[0].Id)
	s.Equal("evergreen-ci", projects[0].Owner)
	s.Equal("projectB", projects[1].Id)
	s.Equal("evergreen-ci", projects[1].Owner)
}

func (s *FindProjectsSuite) TestFilterByRepoName() {
	// Test filtering by repo "mongo" - should return projectC
	projects, err := FindNonHiddenProjects(s.T().Context(), "", 10, 1, "", "mongo", false)
	s.NoError(err)
	s.Require().Len(projects, 1)
	s.Equal("projectC", projects[0].Id)
	s.Equal("mongo", projects[0].Repo)
}

func (s *FindProjectsSuite) TestFilterByOwnerAndRepo() {
	// Test filtering by both owner "evergreen-ci" and repo "evergreen" - should return projectB
	projects, err := FindNonHiddenProjects(s.T().Context(), "", 10, 1, "evergreen-ci", "evergreen", false)
	s.NoError(err)
	s.Require().Len(projects, 1)
	s.Equal("projectB", projects[0].Id)
	s.Equal("evergreen-ci", projects[0].Owner)
	s.Equal("evergreen", projects[0].Repo)
}

func (s *FindProjectsSuite) TestFilterNoMatches() {
	// Test filtering with non-existent owner/repo combination
	projects, err := FindNonHiddenProjects(s.T().Context(), "", 10, 1, "nonexistent", "repo", false)
	s.NoError(err)
	s.Empty(projects)
}

func (s *FindProjectsSuite) TestFetchByIdentifierAsc() {
	projects, err := FindNonHiddenProjects(s.T().Context(), "id-1", 10, 1, "", "", false)
	s.NoError(err)
	s.Require().Len(projects, 9)
	s.Equal("id-1", projects[0].Identifier)
	s.Equal("id-2", projects[1].Identifier)
}

func (s *FindProjectsSuite) TestFetchByIdentifierDesc() {
	projects, err := FindNonHiddenProjects(s.T().Context(), "projectF", 10, -1, "", "", false)
	s.NoError(err)
	s.Require().Len(projects, 8)
	s.Equal("projectE", projects[0].Identifier)
	s.Equal("projectD", projects[1].Identifier)
}

func (s *FindProjectsSuite) TestFilterByActiveOnly() {
	projects, err := FindNonHiddenProjects(s.T().Context(), "", 10, 1, "", "", false)
	s.NoError(err)
	s.NotNil(projects)
	s.Len(projects, 9)

	projects, err = FindNonHiddenProjects(s.T().Context(), "", 10, 1, "", "", true)
	s.NoError(err)
	s.NotNil(projects)
	s.Require().Len(projects, 5)

	for _, p := range projects {
		s.True(p.Enabled, "project %s should be enabled", p.Identifier)
	}
}

func (s *FindProjectsSuite) TestFilterByActiveWithOwnerAndRepo() {
	projects, err := FindNonHiddenProjects(s.T().Context(), "", 10, 1, "mongodb", "test-repo", true)
	s.NoError(err)
	s.NotNil(projects)
	s.Require().Len(projects, 2)
	for _, p := range projects {
		s.True(p.Enabled)
		s.Equal("mongodb", p.Owner)
		s.Equal("test-repo", p.Repo)
	}
}

func (s *FindProjectsSuite) TestGetProjectWithCommitQueueByOwnerRepoAndBranch() {
	projRef, err := FindOneProjectRefWithCommitQueueByOwnerRepoAndBranch(s.T().Context(), "octocat", "hello-world", "main")
	s.NoError(err)
	s.Nil(projRef)

	projRef, err = FindOneProjectRefWithCommitQueueByOwnerRepoAndBranch(s.T().Context(), "evergreen-ci", "evergreen", "main")
	s.NoError(err)
	s.NotNil(projRef)
}

func (s *FindProjectsSuite) TestGetProjectSettings() {
	projRef := &ProjectRef{
		Owner:   "admin",
		Enabled: true,
		Id:      projectId,
		Admins:  []string{},
		Repo:    "SomeRepo",
	}
	projectSettingsEvent, err := GetProjectSettings(s.T().Context(), projRef)
	s.NoError(err)
	s.NotNil(projectSettingsEvent)
}

func (s *FindProjectsSuite) TestGetProjectSettingsNoRepo() {
	projRef := &ProjectRef{
		Owner:   "admin",
		Enabled: true,
		Id:      projectId,
		Admins:  []string{},
	}
	projectSettingsEvent, err := GetProjectSettings(s.T().Context(), projRef)
	s.NoError(err)
	s.NotNil(projectSettingsEvent)
	s.False(projectSettingsEvent.GithubHooksEnabled)
}

func TestModuleList(t *testing.T) {
	assert := assert.New(t)

	projModules := ModuleList{
		{Name: "enterprise", Owner: "something", Repo: "enterprise", Branch: "main"},
		{Name: "wt", Owner: "else", Repo: "wt", Branch: "develop"},
	}

	manifest1 := manifest.Manifest{
		Modules: map[string]*manifest.Module{
			"wt":         {Branch: "develop", Repo: "wt", Owner: "else", Revision: "123"},
			"enterprise": {Branch: "main", Repo: "enterprise", Owner: "something", Revision: "abc"},
		},
	}
	assert.True(projModules.IsIdentical(manifest1))

	manifest2 := manifest.Manifest{
		Modules: map[string]*manifest.Module{
			"wt":         {Branch: "different branch", Repo: "wt", Owner: "else", Revision: "123"},
			"enterprise": {Branch: "main", Repo: "enterprise", Owner: "something", Revision: "abc"},
		},
	}
	assert.False(projModules.IsIdentical(manifest2))

	manifest3 := manifest.Manifest{
		Modules: map[string]*manifest.Module{
			"wt":         {Branch: "develop", Repo: "wt", Owner: "else", Revision: "123"},
			"enterprise": {Branch: "main", Repo: "enterprise", Owner: "something", Revision: "abc"},
			"extra":      {Branch: "main", Repo: "repo", Owner: "something", Revision: "abc"},
		},
	}
	assert.False(projModules.IsIdentical(manifest3))

	manifest4 := manifest.Manifest{
		Modules: map[string]*manifest.Module{
			"wt": {Branch: "develop", Repo: "wt", Owner: "else", Revision: "123"},
		},
	}
	assert.False(projModules.IsIdentical(manifest4))
}

func TestIsWikiRepo(t *testing.T) {
	assert.True(t, IsWikiRepo("mongo.wiki"))
	assert.True(t, IsWikiRepo("mongo.wiki.git"))
	assert.False(t, IsWikiRepo("mongo"))
	assert.False(t, IsWikiRepo("wiki"))
}

func TestInjectTaskGroupInfo(t *testing.T) {
	tg := TaskGroup{
		Name:     "group-one",
		MaxHosts: 42,
		Tasks:    []string{"one", "two"},
	}

	t.Run("PopulatedFirst", func(t *testing.T) {
		tk := &task.Task{
			DisplayName: "one",
		}

		tg.InjectInfo(tk)

		assert.Equal(t, 42, tk.TaskGroupMaxHosts)
		assert.Equal(t, 1, tk.TaskGroupOrder)
	})
	t.Run("PopulatedSecond", func(t *testing.T) {
		tk := &task.Task{
			DisplayName: "two",
		}

		tg.InjectInfo(tk)

		assert.Equal(t, 42, tk.TaskGroupMaxHosts)
		assert.Equal(t, 2, tk.TaskGroupOrder)
	})
	t.Run("Missed", func(t *testing.T) {
		tk := &task.Task{}

		tg.InjectInfo(tk)

		assert.Equal(t, 42, tk.TaskGroupMaxHosts)
		assert.Equal(t, 0, tk.TaskGroupOrder)
	})
}

func TestGetAllVariantTasks(t *testing.T) {
	for testName, testCase := range map[string]struct {
		project  Project
		expected []patch.VariantTasks
	}{
		"IncludesAllTasksInBVs": {
			project: Project{
				BuildVariants: []BuildVariant{
					{
						Name: "bv1",
						Tasks: []BuildVariantTaskUnit{
							{Name: "t1", Variant: "bv1"},
							{Name: "t2", Variant: "bv1"},
						},
					}, {
						Name: "bv2",
						Tasks: []BuildVariantTaskUnit{
							{Name: "t2", Variant: "bv2"},
							{Name: "t3", Variant: "bv2"},
						},
					},
				},
			},
			expected: []patch.VariantTasks{
				{
					Variant: "bv1",
					Tasks:   []string{"t1", "t2"},
				}, {
					Variant: "bv2",
					Tasks:   []string{"t2", "t3"},
				},
			},
		},
		"IncludesAllDisplayTasksInBVs": {
			project: Project{
				BuildVariants: []BuildVariant{
					{
						Name: "bv1",
						DisplayTasks: []patch.DisplayTask{
							{
								Name:      "dt1",
								ExecTasks: []string{"et1", "et2"},
							},
						},
					}, {
						Name: "bv2",
						DisplayTasks: []patch.DisplayTask{
							{
								Name:      "dt2",
								ExecTasks: []string{"et2", "et3"},
							},
						},
					},
				},
			},
			expected: []patch.VariantTasks{
				{
					Variant: "bv1",
					DisplayTasks: []patch.DisplayTask{
						{
							Name:      "dt1",
							ExecTasks: []string{"et1", "et2"},
						},
					},
				}, {
					Variant: "bv2",
					DisplayTasks: []patch.DisplayTask{
						{
							Name:      "dt2",
							ExecTasks: []string{"et2", "et3"},
						},
					},
				},
			},
		},
	} {
		t.Run(testName, func(t *testing.T) {
			vts := testCase.project.GetAllVariantTasks()
			checkEqualVTs(t, testCase.expected, vts)
		})
	}
}

// checkEqualVT checks that the two VariantTasks are identical.
func checkEqualVT(t *testing.T, expected patch.VariantTasks, actual patch.VariantTasks) {
	missingExpected, missingActual := utility.StringSliceSymmetricDifference(expected.Tasks, actual.Tasks)
	assert.Empty(t, missingExpected, "unexpected tasks '%s' for build variant'%s'", missingExpected, expected.Variant)
	assert.Empty(t, missingActual, "missing expected tasks '%s' for build variant '%s'", missingActual, actual.Variant)

	expectedDTs := map[string]patch.DisplayTask{}
	for _, dt := range expected.DisplayTasks {
		expectedDTs[dt.Name] = dt
	}
	actualDTs := map[string]patch.DisplayTask{}
	for _, dt := range actual.DisplayTasks {
		actualDTs[dt.Name] = dt
	}
	assert.Len(t, actualDTs, len(expectedDTs))
	for _, expectedDT := range expectedDTs {
		actualDT, ok := actualDTs[expectedDT.Name]
		if !assert.True(t, ok, "display task '%s'") {
			continue
		}
		missingExpected, missingActual = utility.StringSliceSymmetricDifference(expectedDT.ExecTasks, actualDT.ExecTasks)
		assert.Empty(t, missingExpected, "unexpected exec tasks '%s' for display task '%s' in build variant '%s'", missingExpected, expectedDT.Name, expected.Variant)
		assert.Empty(t, missingActual, "missing exec tasks '%s' for display task '%s' in build variant '%s'", missingActual, actualDT.Name, actual.Variant)
	}
}

// checkEqualVTs checks that the two slices of VariantTasks are identical sets.
func checkEqualVTs(t *testing.T, expected []patch.VariantTasks, actual []patch.VariantTasks) {
	assert.Len(t, actual, len(expected))
	for _, expectedVT := range expected {
		var found bool
		for _, actualVT := range actual {
			if actualVT.Variant != expectedVT.Variant {
				continue
			}
			found = true
			checkEqualVT(t, expectedVT, actualVT)
			break
		}
		assert.True(t, found, "build variant '%s' not found", expectedVT.Variant)
	}
}

func TestExtractDisplayTasks(t *testing.T) {
	p := Project{
		BuildVariants: []BuildVariant{
			{
				Name: "bv0",
				DisplayTasks: []patch.DisplayTask{
					{Name: "dt0", ExecTasks: []string{"dt0_et0", "dt0_et1"}},
					{Name: "dt1", ExecTasks: []string{"dt1_et0", "dt1_et1"}},
				},
			}},
	}

	incomingPairs := TaskVariantPairs{
		DisplayTasks: TVPairSet{{Variant: "bv0", TaskName: "dt0"}},
		ExecTasks:    TVPairSet{{Variant: "bv0", TaskName: "dt1_et0"}},
	}

	resultingPairs := p.extractDisplayTasks(incomingPairs)

	expectedDisplayTasks := []string{"dt0", "dt1"}
	expectedExecTasks := []string{"dt0_et0", "dt0_et1", "dt1_et0", "dt1_et1"}
	assert.Len(t, resultingPairs.DisplayTasks, len(expectedDisplayTasks))
	assert.Len(t, resultingPairs.ExecTasks, len(expectedExecTasks))
	for _, tvPair := range resultingPairs.DisplayTasks {
		assert.Contains(t, expectedDisplayTasks, tvPair.TaskName)
	}
	for _, tvPair := range resultingPairs.ExecTasks {
		assert.Contains(t, expectedExecTasks, tvPair.TaskName)
	}
}

func TestVariantTasksForSelectors(t *testing.T) {
	require.NoError(t, db.Clear(ProjectAliasCollection))
	projectID := "mci"
	alias := "alias"
	patchAlias := ProjectAlias{
		ProjectID: projectID,
		Alias:     alias,
		Variant:   "bv0",
		Task:      "t0",
	}
	require.NoError(t, patchAlias.Upsert(t.Context()))

	project := Project{
		Identifier: projectID,
		BuildVariants: []BuildVariant{
			{
				Name:         "bv0",
				DisplayTasks: []patch.DisplayTask{{Name: "dt0", ExecTasks: []string{"t0"}}},
				Tasks: []BuildVariantTaskUnit{
					{Name: "t0", Variant: "bv0"},
					{Name: "t1", Variant: "bv0", DependsOn: []TaskUnitDependency{{Name: "t0", Variant: "bv0"}}}},
			},
		},
		Tasks: []ProjectTask{
			{Name: "t0"},
			{Name: "t1", DependsOn: []TaskUnitDependency{{Name: "t0", Variant: "bv0"}}},
		},
	}

	for testName, test := range map[string]func(*testing.T){
		"patch alias selector": func(t *testing.T) {
			definitions := []patch.PatchTriggerDefinition{{TaskSpecifiers: []patch.TaskSpecifier{{PatchAlias: alias}}}}
			vts, err := project.VariantTasksForSelectors(t.Context(), definitions, "")
			assert.NoError(t, err)
			require.Len(t, vts, 1)
			require.Len(t, vts[0].Tasks, 1)
			assert.Equal(t, "t0", vts[0].Tasks[0])
		},
		"selector with dependency": func(t *testing.T) {
			definitions := []patch.PatchTriggerDefinition{{TaskSpecifiers: []patch.TaskSpecifier{{VariantRegex: "bv0", TaskRegex: "t1"}}}}
			vts, err := project.VariantTasksForSelectors(t.Context(), definitions, "")
			assert.NoError(t, err)
			require.Len(t, vts, 1)
			require.Len(t, vts[0].Tasks, 2)
			assert.Contains(t, vts[0].Tasks, "t0")
			assert.Contains(t, vts[0].Tasks, "t1")
		},
		"selector with display task": func(t *testing.T) {
			definitions := []patch.PatchTriggerDefinition{{TaskSpecifiers: []patch.TaskSpecifier{{VariantRegex: "bv0", TaskRegex: "dt0"}}}}
			vts, err := project.VariantTasksForSelectors(t.Context(), definitions, "")
			assert.NoError(t, err)
			require.Len(t, vts, 1)
			require.Len(t, vts[0].Tasks, 1)
			assert.Contains(t, vts[0].Tasks, "t0")
			require.Len(t, vts[0].DisplayTasks, 1)
			assert.Equal(t, "dt0", vts[0].DisplayTasks[0].Name)
		},
	} {
		t.Run(testName, test)
	}
}

func TestSkipOnRequester(t *testing.T) {
	t.Run("PatchRequester", func(t *testing.T) {
		requester := evergreen.PatchVersionRequester
		userRequester := evergreen.PatchVersionUserRequester

		t.Run("Runnable", func(t *testing.T) {
			bvt := BuildVariantTaskUnit{}
			assert.False(t, bvt.SkipOnRequester(requester))
		})
		t.Run("PatchableFalse", func(t *testing.T) {
			bvt := BuildVariantTaskUnit{Patchable: utility.FalsePtr()}
			assert.True(t, bvt.SkipOnRequester(requester))
		})
		t.Run("GitTagOnly", func(t *testing.T) {
			bvt := BuildVariantTaskUnit{GitTagOnly: utility.TruePtr()}
			assert.True(t, bvt.SkipOnRequester(requester))
		})
		t.Run("AllowedRequester", func(t *testing.T) {
			bvt := BuildVariantTaskUnit{AllowedRequesters: []evergreen.UserRequester{userRequester}}
			assert.False(t, bvt.SkipOnRequester(requester))
		})
		t.Run("NotAllowedRequester", func(t *testing.T) {
			bvt := BuildVariantTaskUnit{AllowedRequesters: []evergreen.UserRequester{evergreen.GitTagUserRequester}}
			assert.True(t, bvt.SkipOnRequester(requester))
		})
		t.Run("AllowedRequesterHasHigherPrecedenceThanPatchableFalse", func(t *testing.T) {
			bvt := BuildVariantTaskUnit{
				Patchable:         utility.FalsePtr(),
				AllowedRequesters: []evergreen.UserRequester{userRequester},
			}
			assert.False(t, bvt.SkipOnRequester(requester))
		})
	})

	t.Run("NonPatchRequester", func(t *testing.T) {
		requester := evergreen.RepotrackerVersionRequester
		userRequester := evergreen.RepotrackerVersionUserRequester

		t.Run("Runnable", func(t *testing.T) {
			bvt := BuildVariantTaskUnit{}
			assert.False(t, bvt.SkipOnRequester(requester))
		})
		t.Run("PatchOnly", func(t *testing.T) {
			bvt := BuildVariantTaskUnit{PatchOnly: utility.TruePtr()}
			assert.True(t, bvt.SkipOnRequester(requester))
		})
		t.Run("GitTagOnly", func(t *testing.T) {
			bvt := BuildVariantTaskUnit{GitTagOnly: utility.TruePtr()}
			assert.True(t, bvt.SkipOnRequester(requester))
		})
		t.Run("AllowedRequester", func(t *testing.T) {
			bvt := BuildVariantTaskUnit{AllowedRequesters: []evergreen.UserRequester{userRequester}}
			assert.False(t, bvt.SkipOnRequester(requester))
		})
		t.Run("NotAllowedRequester", func(t *testing.T) {
			bvt := BuildVariantTaskUnit{AllowedRequesters: []evergreen.UserRequester{evergreen.PatchVersionUserRequester}}
			assert.True(t, bvt.SkipOnRequester(requester))
		})
		t.Run("AllowedRequesterHasHigherPrecedenceThanPatchOnly", func(t *testing.T) {
			bvt := BuildVariantTaskUnit{
				PatchOnly:         utility.TruePtr(),
				AllowedRequesters: []evergreen.UserRequester{userRequester},
			}
			assert.False(t, bvt.SkipOnRequester(requester))
		})
	})

	t.Run("GitTagRequester", func(t *testing.T) {
		requester := evergreen.GitTagRequester
		userRequester := evergreen.GitTagUserRequester

		t.Run("Runnable", func(t *testing.T) {
			bvt := BuildVariantTaskUnit{}
			assert.False(t, bvt.SkipOnRequester(requester))
		})
		t.Run("PatchOnly", func(t *testing.T) {
			bvt := BuildVariantTaskUnit{PatchOnly: utility.TruePtr()}
			assert.True(t, bvt.SkipOnRequester(requester))
		})
		t.Run("AllowForGitTagFalse", func(t *testing.T) {
			bvt := BuildVariantTaskUnit{AllowForGitTag: utility.FalsePtr()}
			assert.True(t, bvt.SkipOnRequester(requester))
		})
		t.Run("AllowedRequester", func(t *testing.T) {
			bvt := BuildVariantTaskUnit{AllowedRequesters: []evergreen.UserRequester{userRequester}}
			assert.False(t, bvt.SkipOnRequester(requester))
		})
		t.Run("NotAllowedRequester", func(t *testing.T) {
			bvt := BuildVariantTaskUnit{AllowedRequesters: []evergreen.UserRequester{evergreen.PatchVersionUserRequester}}
			assert.True(t, bvt.SkipOnRequester(requester))
		})
		t.Run("AllowedRequesterHasHigherPrecedenceThanPatchOnly", func(t *testing.T) {
			bvt := BuildVariantTaskUnit{
				PatchOnly:         utility.TruePtr(),
				AllowedRequesters: []evergreen.UserRequester{userRequester},
			}
			assert.False(t, bvt.SkipOnRequester(requester))
		})
	})
}

func TestSkipOnPatchBuild(t *testing.T) {
	t.Run("ReturnsFalseByDefault", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{}
		assert.False(t, bvt.SkipOnPatchBuild())
	})
	t.Run("ReturnsFalseWithPatchable", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{Patchable: utility.TruePtr()}
		assert.False(t, bvt.SkipOnPatchBuild())
	})
	t.Run("ReturnsTrueWithNotPatchable", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{Patchable: utility.FalsePtr()}
		assert.True(t, bvt.SkipOnPatchBuild())
	})
	t.Run("ReturnsFalseWithAllowedRequester", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{AllowedRequesters: []evergreen.UserRequester{evergreen.GithubPRUserRequester, evergreen.AdHocUserRequester}}
		assert.False(t, bvt.SkipOnPatchBuild())
	})
	t.Run("ReturnsTrueWithNotAllowedRequester", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{AllowedRequesters: []evergreen.UserRequester{evergreen.AdHocUserRequester}}
		assert.True(t, bvt.SkipOnPatchBuild())
	})
	t.Run("ReturnsFalseWithAllowedRequesterAndNotPatchable", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{Patchable: utility.FalsePtr(), AllowedRequesters: []evergreen.UserRequester{evergreen.GithubPRUserRequester}}
		assert.False(t, bvt.SkipOnPatchBuild())
	})
}

func TestSkipOnNonPatchBuild(t *testing.T) {
	t.Run("ReturnsFalseByDefault", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{}
		assert.False(t, bvt.SkipOnNonPatchBuild())
	})
	t.Run("ReturnsFalseWithNotPatchOnly", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{PatchOnly: utility.FalsePtr()}
		assert.False(t, bvt.SkipOnNonPatchBuild())
	})
	t.Run("ReturnsTrueWithPatchOnly", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{PatchOnly: utility.TruePtr()}
		assert.True(t, bvt.SkipOnNonPatchBuild())
	})
	t.Run("ReturnsFalseWithAllowedRequester", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{AllowedRequesters: []evergreen.UserRequester{evergreen.GithubPRUserRequester, evergreen.AdHocUserRequester}}
		assert.False(t, bvt.SkipOnNonPatchBuild())
	})
	t.Run("ReturnsTrueWithNotAllowedRequester", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{AllowedRequesters: []evergreen.UserRequester{evergreen.GithubPRUserRequester}}
		assert.True(t, bvt.SkipOnNonPatchBuild())
	})
	t.Run("ReturnsFalseWithAllowedRequesterAndPatchOnly", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{PatchOnly: utility.TruePtr(), AllowedRequesters: []evergreen.UserRequester{evergreen.AdHocUserRequester}}
		assert.False(t, bvt.SkipOnNonPatchBuild())
	})
}

func TestSkipOnGitTagBuild(t *testing.T) {
	t.Run("ReturnsFalseByDefault", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{}
		assert.False(t, bvt.SkipOnGitTagBuild())
	})
	t.Run("ReturnsFalseWithGitTagAllowed", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{AllowForGitTag: utility.TruePtr()}
		assert.False(t, bvt.SkipOnGitTagBuild())
	})
	t.Run("ReturnsTrueWithNotGitTagAllowed", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{AllowForGitTag: utility.FalsePtr()}
		assert.True(t, bvt.SkipOnGitTagBuild())
	})
	t.Run("ReturnsFalseWithAllowedRequester", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{AllowedRequesters: []evergreen.UserRequester{evergreen.GitTagUserRequester}}
		assert.False(t, bvt.SkipOnGitTagBuild())
	})
	t.Run("ReturnsTrueWithNotAllowedRequester", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{AllowedRequesters: []evergreen.UserRequester{evergreen.AdHocUserRequester}}
		assert.True(t, bvt.SkipOnGitTagBuild())
	})
	t.Run("ReturnsFalseWithAllowedRequesterAndGitTagNotAllowed", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{AllowForGitTag: utility.FalsePtr(), AllowedRequesters: []evergreen.UserRequester{evergreen.GitTagUserRequester}}
		assert.False(t, bvt.SkipOnGitTagBuild())
	})
}

func TestSkipOnNonGitTagBuild(t *testing.T) {
	t.Run("ReturnsFalseByDefault", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{}
		assert.False(t, bvt.SkipOnNonGitTagBuild())
	})
	t.Run("ReturnsFalseWithNotGitTagOnly", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{GitTagOnly: utility.FalsePtr()}
		assert.False(t, bvt.SkipOnNonGitTagBuild())
	})
	t.Run("ReturnsTrueWithGitTagOnly", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{GitTagOnly: utility.TruePtr()}
		assert.True(t, bvt.SkipOnNonGitTagBuild())
	})
	t.Run("ReturnsFalseWithAllowedRequester", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{AllowedRequesters: []evergreen.UserRequester{evergreen.AdHocUserRequester}}
		assert.False(t, bvt.SkipOnNonGitTagBuild())
	})
	t.Run("ReturnsTrueWithNotAllowedRequester", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{AllowedRequesters: []evergreen.UserRequester{evergreen.GitTagUserRequester}}
		assert.True(t, bvt.SkipOnNonGitTagBuild())
	})
	t.Run("ReturnsFalseWithAllowedRequesterAndGitTagOnly", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{GitTagOnly: utility.TruePtr(), AllowedRequesters: []evergreen.UserRequester{evergreen.AdHocUserRequester}}
		assert.False(t, bvt.SkipOnNonGitTagBuild())
	})
}

func TestSkipOnBranch(t *testing.T) {
	t.Run("ReturnsFalseWithNoFilters", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{}
		assert.False(t, bvt.skipOnBranch("master"))
	})
	t.Run("ReturnsFalseWithEmptyBranch", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{AllowedBranches: []string{"^master$"}}
		assert.False(t, bvt.skipOnBranch(""))
	})
	t.Run("AllowedBranchesMatchReturnsNotSkipped", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{AllowedBranches: []string{"^master$"}}
		assert.False(t, bvt.skipOnBranch("master"))
	})
	t.Run("AllowedBranchesNoMatchReturnsSkipped", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{AllowedBranches: []string{"^master$"}}
		assert.True(t, bvt.skipOnBranch("v20260415"))
	})
	t.Run("AllowedBranchesPartialMatchWorks", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{AllowedBranches: []string{"master"}}
		assert.False(t, bvt.skipOnBranch("my-master-branch"))
	})
	t.Run("AllowedBranchesMultiplePatternsAnyMatch", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{AllowedBranches: []string{"^master$", "^main$"}}
		assert.False(t, bvt.skipOnBranch("main"))
		assert.True(t, bvt.skipOnBranch("release"))
	})
	t.Run("IgnoredBranchesMatchReturnsSkipped", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{IgnoredBranches: []string{`^v\d+`}}
		assert.True(t, bvt.skipOnBranch("v20260415"))
	})
	t.Run("IgnoredBranchesNoMatchReturnsNotSkipped", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{IgnoredBranches: []string{`^v\d+`}}
		assert.False(t, bvt.skipOnBranch("master"))
	})
	t.Run("AllowedBranchesTakesPrecedenceOverIgnored", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{
			AllowedBranches: []string{"^master$"},
			IgnoredBranches: []string{".*"},
		}
		assert.False(t, bvt.skipOnBranch("master"))
		assert.True(t, bvt.skipOnBranch("release"))
	})
	t.Run("InvalidRegexIsSkipped", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{AllowedBranches: []string{"[invalid"}}
		assert.True(t, bvt.skipOnBranch("master"))
	})
	t.Run("InvalidRegexInIgnoredDoesNotSkip", func(t *testing.T) {
		bvt := BuildVariantTaskUnit{IgnoredBranches: []string{"[invalid"}}
		assert.False(t, bvt.skipOnBranch("master"))
	})
}

func TestDependencyGraph(t *testing.T) {
	p := Project{
		BuildVariants: []BuildVariant{
			{
				Name: "ubuntu",
				Tasks: []BuildVariantTaskUnit{
					{Name: "compile", Variant: "ubuntu", DependsOn: []TaskUnitDependency{{Name: "setup"}}},
					{Name: "setup", Variant: "ubuntu"},
				},
			},
			{
				Name: "rhel",
				Tasks: []BuildVariantTaskUnit{
					{Name: "compile", Variant: "rhel", DependsOn: []TaskUnitDependency{{Name: "setup"}}},
					{Name: "setup", Variant: "rhel"},
				},
			},
		},
	}
	depGraph := p.DependencyGraph()
	assert.NotNil(t, depGraph.GetDependencyEdge(task.TaskNode{Name: "compile", Variant: "ubuntu"}, task.TaskNode{Name: "setup", Variant: "ubuntu"}))
	assert.NotNil(t, depGraph.GetDependencyEdge(task.TaskNode{Name: "compile", Variant: "rhel"}, task.TaskNode{Name: "setup", Variant: "rhel"}))
}

func TestFindAllBuildVariantTasks(t *testing.T) {
	t.Run("TaskGroup", func(t *testing.T) {
		tasks := []ProjectTask{
			{Name: "in_group_0"},
			{Name: "in_group_1"},
		}
		const bvName = "bv"
		const tgName = "task_group"
		bvTasks := []BuildVariantTaskUnit{{Name: tgName, IsGroup: true, Variant: bvName}}
		groups := []TaskGroup{{Name: bvTasks[0].Name, Tasks: []string{tasks[0].Name, tasks[1].Name}}}
		p := Project{
			Tasks:         tasks,
			BuildVariants: []BuildVariant{{Name: bvName, Tasks: bvTasks}},
			TaskGroups:    groups,
		}

		bvts := p.FindAllBuildVariantTasks()
		require.Len(t, bvts, len(tasks))
		for i, bvtu := range bvts {
			assert.Equal(t, tasks[i].Name, bvtu.Name)
			assert.Equal(t, bvName, bvtu.Variant)
			assert.False(t, bvtu.IsGroup)
			assert.True(t, bvtu.IsPartOfGroup)
			assert.Equal(t, tgName, bvtu.GroupName)
		}
	})
}

func TestFindExpandedTaskForVariant(t *testing.T) {
	const (
		bvName = "bv"
		tgName = "task_group"
	)
	batchTime := 15
	ps := "group-ps"
	p := Project{
		Tasks: []ProjectTask{
			{Name: "standalone", Priority: 1},
			{Name: "in_group_0"},
			{Name: "in_group", Priority: 2},
		},
		BuildVariants: []BuildVariant{{
			Name: bvName,
			Tasks: []BuildVariantTaskUnit{
				{Name: "standalone", Variant: bvName},
				{
					Name:              tgName,
					IsGroup:           true,
					Variant:           bvName,
					AllowedBranches:   []string{"^group$"},
					IgnoredBranches:   []string{"^ignored$"},
					ExecTimeoutSecs:   30,
					BatchTime:         &batchTime,
					PS:                &ps,
					CreateCheckRun:    &CheckRun{},
					AllowedRequesters: []evergreen.UserRequester{evergreen.AdHocUserRequester},
				},
			},
		}},
		TaskGroups: []TaskGroup{{Name: tgName, MaxHosts: 1, Tasks: []string{"in_group_0", "in_group"}}},
	}

	t.Run("StandaloneTask", func(t *testing.T) {
		bvt := p.FindExpandedTaskForVariant("standalone", bvName)
		require.NotNil(t, bvt)
		assert.Equal(t, "standalone", bvt.Name)
		assert.Equal(t, int64(1), bvt.Priority)
		assert.False(t, bvt.IsGroup)
		assert.False(t, bvt.IsPartOfGroup)
		assert.Empty(t, bvt.GroupName)
	})

	t.Run("TaskGroupMember", func(t *testing.T) {
		bvt := p.FindExpandedTaskForVariant("in_group", bvName)
		require.NotNil(t, bvt)
		assert.Equal(t, "in_group", bvt.Name)
		assert.Equal(t, int64(2), bvt.Priority)
		assert.False(t, bvt.IsGroup)
		assert.True(t, bvt.IsPartOfGroup)
		assert.Equal(t, tgName, bvt.GroupName)
		assert.Equal(t, []string{"^group$"}, bvt.AllowedBranches)
		assert.Equal(t, []string{"^ignored$"}, bvt.IgnoredBranches)
		assert.Equal(t, 30, bvt.ExecTimeoutSecs)
		assert.Equal(t, &batchTime, bvt.BatchTime)
		assert.Equal(t, &ps, bvt.PS)
		assert.NotNil(t, bvt.CreateCheckRun)
		assert.Equal(t, []evergreen.UserRequester{evergreen.AdHocUserRequester}, bvt.AllowedRequesters)
		require.Len(t, bvt.DependsOn, 1)
		assert.Equal(t, TaskUnitDependency{
			Name:    "in_group_0",
			Variant: bvName,
			Status:  evergreen.TaskSucceeded,
		}, bvt.DependsOn[0])
	})

	t.Run("MissingTask", func(t *testing.T) {
		assert.Nil(t, p.FindExpandedTaskForVariant("missing", bvName))
	})

	t.Run("TaskGroupParent", func(t *testing.T) {
		assert.Nil(t, p.FindExpandedTaskForVariant(tgName, bvName))
	})

	t.Run("MissingVariant", func(t *testing.T) {
		assert.Nil(t, p.FindExpandedTaskForVariant("standalone", "missing"))
	})
}

func TestDependenciesForTaskUnit(t *testing.T) {
	for testName, testCase := range map[string]struct {
		expectedDependencies []task.DependencyEdge
		taskUnits            []BuildVariantTaskUnit
		project              *Project
	}{
		"WithExplicitVariants": {
			taskUnits: []BuildVariantTaskUnit{
				{
					Name:    "compile",
					Variant: "ubuntu",
					DependsOn: []TaskUnitDependency{
						{
							Name:    "setup",
							Variant: "rhel",
						},
					},
				},
				{Name: "setup", Variant: "rhel"},
			},
			expectedDependencies: []task.DependencyEdge{
				{From: task.TaskNode{Name: "compile", Variant: "ubuntu"}, To: task.TaskNode{Name: "setup", Variant: "rhel"}},
			},
		},
		"WithDependencyVariantsBasedOnTaskUnit": {
			taskUnits: []BuildVariantTaskUnit{
				{
					Name:    "compile",
					Variant: "ubuntu",
					DependsOn: []TaskUnitDependency{
						{
							Name: "setup",
						},
					},
				},
				{Name: "setup", Variant: "rhel"},
				{Name: "compile", Variant: "rhel"},
				{Name: "setup", Variant: "ubuntu"},
			},
			expectedDependencies: []task.DependencyEdge{
				{From: task.TaskNode{Name: "compile", Variant: "ubuntu"}, To: task.TaskNode{Name: "setup", Variant: "ubuntu"}},
			},
		},
		"WithOneTaskAndAllVariants": {
			taskUnits: []BuildVariantTaskUnit{
				{
					Name:    "compile",
					Variant: "ubuntu",
					DependsOn: []TaskUnitDependency{
						{
							Name:    "setup",
							Variant: AllVariants,
						},
					},
				},
				{Name: "setup", Variant: "rhel"},
				{Name: "compile", Variant: "rhel"},
				{Name: "setup", Variant: "ubuntu"},
			},
			expectedDependencies: []task.DependencyEdge{
				{From: task.TaskNode{Name: "compile", Variant: "ubuntu"}, To: task.TaskNode{Name: "setup", Variant: "ubuntu"}},
				{From: task.TaskNode{Name: "compile", Variant: "ubuntu"}, To: task.TaskNode{Name: "setup", Variant: "rhel"}},
			},
		},
		"WithAllTasksAndOneVariant": {
			taskUnits: []BuildVariantTaskUnit{
				{
					Name:    "compile",
					Variant: "ubuntu",
					DependsOn: []TaskUnitDependency{
						{
							Name:    AllDependencies,
							Variant: "rhel",
						},
					},
				},
				{Name: "setup", Variant: "rhel"},
				{Name: "compile", Variant: "rhel"},
				{Name: "setup", Variant: "ubuntu"},
			},
			expectedDependencies: []task.DependencyEdge{
				{From: task.TaskNode{Name: "compile", Variant: "ubuntu"}, To: task.TaskNode{Name: "setup", Variant: "rhel"}},
				{From: task.TaskNode{Name: "compile", Variant: "ubuntu"}, To: task.TaskNode{Name: "compile", Variant: "rhel"}},
			},
		},
		"WithAllTasksAndOneVariantBasedOnTaskUnit": {
			taskUnits: []BuildVariantTaskUnit{
				{
					Name:    "compile",
					Variant: "ubuntu",
					DependsOn: []TaskUnitDependency{
						{
							Name: AllDependencies,
						},
					},
				},
				{Name: "setup", Variant: "rhel"},
				{Name: "compile", Variant: "rhel"},
				{Name: "setup", Variant: "ubuntu"},
			},
			expectedDependencies: []task.DependencyEdge{
				{From: task.TaskNode{Name: "compile", Variant: "ubuntu"}, To: task.TaskNode{Name: "setup", Variant: "ubuntu"}},
			},
		},
		"WithAllTasksAndAllVariants": {
			taskUnits: []BuildVariantTaskUnit{
				{
					Name:    "compile",
					Variant: "ubuntu",
					DependsOn: []TaskUnitDependency{
						{
							Name:    AllDependencies,
							Variant: AllVariants,
						},
					},
				},
				{Name: "setup", Variant: "rhel"},
				{Name: "compile", Variant: "rhel"},
				{Name: "setup", Variant: "ubuntu"},
			},
			expectedDependencies: []task.DependencyEdge{
				{From: task.TaskNode{Name: "compile", Variant: "ubuntu"}, To: task.TaskNode{Name: "setup", Variant: "ubuntu"}},
				{From: task.TaskNode{Name: "compile", Variant: "ubuntu"}, To: task.TaskNode{Name: "setup", Variant: "rhel"}},
				{From: task.TaskNode{Name: "compile", Variant: "ubuntu"}, To: task.TaskNode{Name: "compile", Variant: "rhel"}},
			},
		},
		"ByStatus": {
			taskUnits: []BuildVariantTaskUnit{
				{
					Name:    "compile",
					Variant: "ubuntu",
					DependsOn: []TaskUnitDependency{
						{
							Name:    "setup",
							Variant: "rhel",
							Status:  evergreen.TaskSucceeded,
						},
						{
							Name:    "setup",
							Variant: "ubuntu",
							Status:  task.AllStatuses,
						},
					},
				},
				{Name: "setup", Variant: "rhel"},
				{Name: "setup", Variant: "ubuntu"},
			},
			expectedDependencies: []task.DependencyEdge{
				{Status: evergreen.TaskSucceeded, From: task.TaskNode{Name: "compile", Variant: "ubuntu"}, To: task.TaskNode{Name: "setup", Variant: "rhel"}},
				{Status: task.AllStatuses, From: task.TaskNode{Name: "compile", Variant: "ubuntu"}, To: task.TaskNode{Name: "setup", Variant: "ubuntu"}},
			},
		},
		"WithSingleHostTaskGroup": {
			taskUnits: []BuildVariantTaskUnit{
				{
					Name:      "task1",
					Variant:   "ubuntu",
					GroupName: "my_task_group",
				},
				{
					Name:      "task2",
					Variant:   "ubuntu",
					GroupName: "my_task_group",
				},
				{
					Name:      "task3",
					Variant:   "ubuntu",
					GroupName: "my_task_group",
				},
			},
			project: &Project{
				TaskGroups: []TaskGroup{
					{
						Name:     "my_task_group",
						MaxHosts: 1,
						Tasks:    []string{"task1", "task2", "task3"},
					},
				},
			},
			expectedDependencies: []task.DependencyEdge{
				{Status: evergreen.TaskSucceeded, From: task.TaskNode{Name: "task2", Variant: "ubuntu"}, To: task.TaskNode{Name: "task1", Variant: "ubuntu"}},
				{Status: evergreen.TaskSucceeded, From: task.TaskNode{Name: "task3", Variant: "ubuntu"}, To: task.TaskNode{Name: "task2", Variant: "ubuntu"}},
			},
		},
		"WithMultiHostTaskGroup": {
			taskUnits: []BuildVariantTaskUnit{
				{
					Name:      "task1",
					Variant:   "ubuntu",
					GroupName: "my_task_group",
					DependsOn: []TaskUnitDependency{
						{Name: "task2"},
					},
				},
				{
					Name:      "task2",
					Variant:   "ubuntu",
					GroupName: "my_task_group",
					DependsOn: []TaskUnitDependency{
						{Name: "task1"},
					},
				},
			},
			project: &Project{
				TaskGroups: []TaskGroup{
					{
						Name:     "my_task_group",
						MaxHosts: 5,
						Tasks:    []string{"task1", "task2"},
					},
				},
			},
			expectedDependencies: []task.DependencyEdge{
				{From: task.TaskNode{Name: "task1", Variant: "ubuntu"}, To: task.TaskNode{Name: "task2", Variant: "ubuntu"}},
				{From: task.TaskNode{Name: "task2", Variant: "ubuntu"}, To: task.TaskNode{Name: "task1", Variant: "ubuntu"}},
			},
		},
		"WithTaskGroupNotFound": {
			taskUnits: []BuildVariantTaskUnit{
				{
					Name:      "task1",
					Variant:   "ubuntu",
					GroupName: "nonexistent_group",
				},
			},
			project:              &Project{},
			expectedDependencies: []task.DependencyEdge{},
		},
		"WithSingleHostTaskGroupAndExistingDependencies": {
			taskUnits: []BuildVariantTaskUnit{
				{
					Name:      "task2",
					Variant:   "ubuntu",
					GroupName: "my_task_group",
					DependsOn: []TaskUnitDependency{
						{
							Name:    "external_task",
							Variant: "ubuntu",
						},
					},
				},
				{
					Name:    "external_task",
					Variant: "ubuntu",
				},
				{
					Name:      "task1",
					Variant:   "ubuntu",
					GroupName: "my_task_group",
				},
			},
			project: &Project{
				TaskGroups: []TaskGroup{
					{
						Name:     "my_task_group",
						MaxHosts: 1,
						Tasks:    []string{"task1", "task2"},
					},
				},
			},
			expectedDependencies: []task.DependencyEdge{
				{Status: evergreen.TaskSucceeded, From: task.TaskNode{Name: "task2", Variant: "ubuntu"}, To: task.TaskNode{Name: "task1", Variant: "ubuntu"}},
				{From: task.TaskNode{Name: "task2", Variant: "ubuntu"}, To: task.TaskNode{Name: "external_task", Variant: "ubuntu"}},
			},
		},
	} {
		t.Run(testName, func(t *testing.T) {
			project := testCase.project
			if project == nil {
				project = &Project{}
			}
			dependencies := dependenciesForTaskUnit(testCase.taskUnits, project)
			assert.Len(t, dependencies, len(testCase.expectedDependencies))
			for _, expectedDep := range testCase.expectedDependencies {
				assert.Contains(t, dependencies, expectedDep)
			}
		})
	}
}

func TestGetVariantsAndTasksFromPatchProject(t *testing.T) {
	ctx := t.Context()

	env := &mock.Environment{}
	require.NoError(t, env.Configure(ctx))

	patchedProject := `
buildvariants:
  - name: bv1
    display_name: bv1_display
    run_on:
      - ubuntu1604-test
    tasks:
      - name: task1
        disable: true
      - name: task2
      - name: task3
        depends_on:
          - name: task1
            status: success
tasks:
  - name: task1
  - name: task2
    disable: true
  - name: task3
`

	defer func() {
		assert.NoError(t, db.ClearCollections(VersionCollection, ParserProjectCollection))
	}()

	for tName, tCase := range map[string]func(t *testing.T, p *patch.Patch, pp *ParserProject){
		"SucceedsWithParserProjectInDB": func(t *testing.T, p *patch.Patch, pp *ParserProject) {
			require.NoError(t, pp.Insert(t.Context()))
			p.ProjectStorageMethod = evergreen.ProjectStorageMethodDB

			variantsAndTasks, err := GetVariantsAndTasksFromPatchProject(ctx, env.Settings(), p)
			require.NoError(t, err)
			assert.Len(t, variantsAndTasks.Tasks, 2)
			require.NotNil(t, variantsAndTasks.Variants)
			assert.Len(t, variantsAndTasks.Variants["bv1"].Tasks, 1)
			assert.Equal(t, "task3", variantsAndTasks.Variants["bv1"].Tasks[0].Name)
		},
		"SucceedsWithAlreadyFinalizedPatch": func(t *testing.T, p *patch.Patch, pp *ParserProject) {
			v := Version{
				Id:                   p.Id.Hex(),
				ProjectStorageMethod: evergreen.ProjectStorageMethodDB,
			}
			require.NoError(t, v.Insert(t.Context()))
			require.NoError(t, pp.Insert(t.Context()))
			p.Version = v.Id

			variantsAndTasks, err := GetVariantsAndTasksFromPatchProject(ctx, env.Settings(), p)
			require.NoError(t, err)
			assert.Len(t, variantsAndTasks.Tasks, 2)
			require.NotZero(t, variantsAndTasks)
			assert.Len(t, variantsAndTasks.Variants["bv1"].Tasks, 1)
			assert.Equal(t, "task3", variantsAndTasks.Variants["bv1"].Tasks[0].Name)
		},
		"FailsWithUnfinalizedPatchDoesntHaveParserProjectStorage": func(t *testing.T, p *patch.Patch, pp *ParserProject) {
			_, err := GetVariantsAndTasksFromPatchProject(ctx, env.Settings(), p)
			assert.Error(t, err)
		},
	} {
		t.Run(tName, func(t *testing.T) {
			require.NoError(t, db.ClearCollections(VersionCollection, ParserProjectCollection))

			project := &Project{}
			pp, err := LoadProjectInto(ctx, []byte(patchedProject), nil, "", project)
			require.NoError(t, err)

			p := &patch.Patch{
				Id: mgobson.NewObjectId(),
			}
			pp.Id = p.Id.Hex()

			tCase(t, p, pp)
		})
	}
}
func (s *projectSuite) TestTagNegation() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const projYml = `
tasks:
  - name: performance-test
    commands:
      - command: shell.exec
        params:
          script: echo "performance test"
  - name: other
    commands:
      - command: shell.exec
        params:
          script: echo "other"
  - name: print
    commands:
      - command: shell.exec
        params:
          script: echo "print"
buildvariants:
  - name: performance-variant
    tags: ["performance"]
    display_name: performance-variant
    run_on:
      - ubuntu1604-small
    tasks:
      - name: performance-test
  - name: other-variant
    tags: ["other"]
    display_name: other-variant
    run_on:
      - ubuntu1604-small
    tasks:
      - name: other
  - name: print-variant
    tags: ["print"]
    display_name: print-variant
    run_on:
      - ubuntu1604-small
    tasks:
      - name: print

patch_aliases:
  - alias: "my alias"
    # Do not run variants tagged with performance or other
    variant_tags: ["!performance !other"]
    task: ".*"
`

	p := &Project{}
	_, err := LoadProjectInto(ctx, []byte(projYml), nil, "", p)
	s.Require().NoError(err)

	pc, err := CreateProjectConfig([]byte(projYml), "")
	s.NoError(err)
	s.NotNil(pc)

	alias := pc.PatchAliases[0]
	pairs, err := p.BuildProjectTVPairsWithAlias([]ProjectAlias{alias}, evergreen.PatchVersionRequester, "")
	s.NoError(err)
	s.Len(pairs.ExecTasks, 1)
	pairStrs := make([]string, len(pairs.ExecTasks))
	for i, p := range pairs.ExecTasks {
		pairStrs[i] = p.String()
	}
	s.Contains(pairStrs, "print-variant/print")

	for _, pair := range pairs.ExecTasks {
		s.NotEqual("performance-variant", pair.Variant)
		s.NotEqual("other-variant", pair.Variant)
	}
}

func (s *projectSuite) TestBuildVariantPathsMatchAny() {
	Convey("With test BuildVariant.Paths setups and a list of .py, .yml, and .md files", s.T(), func() {
		files := []string{
			"src/cool/test.py",
			"etc/other_config.yml",
			"README.md",
		}
		Convey("a build variant with an empty paths field should always match", func() {
			bv := &BuildVariant{Paths: []string{}}
			So(bv.ChangedFilesMatchPaths(files), ShouldBeTrue)
		})
		Convey("a build variant with no paths field should always match", func() {
			bv := &BuildVariant{}
			So(bv.ChangedFilesMatchPaths(files), ShouldBeTrue)
		})
		Convey("a build variant that matches .py files should match", func() {
			bv := &BuildVariant{Paths: []string{"*.py"}}
			So(bv.ChangedFilesMatchPaths(files), ShouldBeTrue)
		})
		Convey("a build variant that matches .go files should not match", func() {
			bv := &BuildVariant{Paths: []string{"*.go"}}
			So(bv.ChangedFilesMatchPaths(files), ShouldBeFalse)
		})
		Convey("a build variant that matches multiple patterns should match if any match", func() {
			bv := &BuildVariant{Paths: []string{"*.go", "*.py"}}
			So(bv.ChangedFilesMatchPaths(files), ShouldBeTrue)
		})
		Convey("a build variant that matches specific files should match", func() {
			bv := &BuildVariant{Paths: []string{"README.md"}}
			So(bv.ChangedFilesMatchPaths(files), ShouldBeTrue)
		})
		Convey("a build variant that excludes all specific files should not match.", func() {
			bv := &BuildVariant{Paths: []string{"!README.md", "!etc/other_config.yml", "!src/cool/test.py"}}
			So(bv.ChangedFilesMatchPaths(files), ShouldBeFalse)
		})
		Convey("a build variant that matches directory patterns should match", func() {
			bv := &BuildVariant{Paths: []string{"src/*"}}
			So(bv.ChangedFilesMatchPaths(files), ShouldBeTrue)
		})
		Convey("a build variant with negations should work correctly", func() {
			bv := &BuildVariant{Paths: []string{"!*.md"}}
			So(bv.ChangedFilesMatchPaths(files), ShouldBeTrue) // matches .py and .yml files
		})
		Convey("a build variant that excludes all files should not match", func() {
			bv := &BuildVariant{Paths: []string{"!*"}}
			So(bv.ChangedFilesMatchPaths(files), ShouldBeFalse)
		})
		Convey("my current problem should match", func() {
			bv := &BuildVariant{Paths: []string{"!README.md"}}
			files = []string{"evergreen.yml"}
			So(bv.ChangedFilesMatchPaths(files), ShouldBeTrue)
		})
		Convey("if a parent directory is ignored and child directory is not-ignored, file should be fetched", func() {
			bv := &BuildVariant{Paths: []string{"!server/**", "server/conf/**"}}
			files = []string{"server/conf/conf-test-e2e.properties"}
			So(bv.ChangedFilesMatchPaths(files), ShouldBeTrue)
		})
		Convey("if a parent directory is enabled and child directory is ignored, file in the child directory should be ignored", func() {
			bv := &BuildVariant{Paths: []string{"server/**", "!server/conf/**"}}
			files = []string{"server/conf/conf-test-e2e.properties"}
			So(bv.ChangedFilesMatchPaths(files), ShouldBeFalse)
		})
		Convey("if a parent directory is enabled and file is un-ignored, file should be fetched", func() {
			bv := &BuildVariant{Paths: []string{"server/**", "!server/conf/**", "server/conf/conf-test*.properties"}}
			files = []string{"server/conf/conf-test-e2e.properties"}
			So(bv.ChangedFilesMatchPaths(files), ShouldBeTrue)
		})
	})
}

func TestFindProjectTaskWithCache(t *testing.T) {
	project := &Project{
		Tasks: []ProjectTask{
			{Name: "task1"},
			{Name: "task2"},
			{Name: "task3"},
		},
	}

	// Without cache (fallback)
	task := project.FindProjectTask("task2")
	assert.NotNil(t, task)
	assert.Equal(t, "task2", task.Name)

	// With cache
	project.buildTaskCache()
	task = project.FindProjectTask("task2")
	assert.NotNil(t, task)
	assert.Equal(t, "task2", task.Name)

	// Not found
	task = project.FindProjectTask("nonexistent")
	assert.Nil(t, task)

	// Test first task
	task = project.FindProjectTask("task1")
	assert.NotNil(t, task)
	assert.Equal(t, "task1", task.Name)

	// Test last task
	task = project.FindProjectTask("task3")
	assert.NotNil(t, task)
	assert.Equal(t, "task3", task.Name)
}

func BenchmarkFindProjectTask(b *testing.B) {
	// Create project with many tasks
	project := &Project{}
	for i := range 5000 {
		project.Tasks = append(project.Tasks, ProjectTask{
			Name: fmt.Sprintf("task%d", i),
		})
	}

	b.Run("WithoutCache", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_ = project.FindProjectTask("task4999")
		}
	})

	b.Run("WithCache", func(b *testing.B) {
		project.buildTaskCache()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = project.FindProjectTask("task4999")
		}
	})
}

func TestVerifyCheckRunLimit(t *testing.T) {
	const settingsLimit = 5

	t.Run("WithAppAuthBelowLimitShouldNotError", func(t *testing.T) {
		assert.NoError(t, VerifyCheckRunLimit(settingsLimit-1, settingsLimit, true))
	})
	t.Run("WithAppAuthAtLimitShouldNotError", func(t *testing.T) {
		assert.NoError(t, VerifyCheckRunLimit(settingsLimit, settingsLimit, true))
	})
	t.Run("WithAppAuthAboveLimitShouldError", func(t *testing.T) {
		assert.Error(t, VerifyCheckRunLimit(settingsLimit+1, settingsLimit, true))
	})
	t.Run("WithoutAppAuthBelowThresholdShouldNotError", func(t *testing.T) {
		assert.NoError(t, VerifyCheckRunLimit(CheckRunGitHubAppAuthThreshold-1, settingsLimit, false))
	})
	t.Run("WithoutAppAuthAtThresholdShouldNotError", func(t *testing.T) {
		assert.NoError(t, VerifyCheckRunLimit(CheckRunGitHubAppAuthThreshold, settingsLimit, false))
	})
	t.Run("WithoutAppAuthAboveThresholdShouldError", func(t *testing.T) {
		assert.Error(t, VerifyCheckRunLimit(CheckRunGitHubAppAuthThreshold+1, settingsLimit, false))
	})
	t.Run("WithoutAppAuthIgnoresSettingsLimit", func(t *testing.T) {
		assert.NoError(t, VerifyCheckRunLimit(settingsLimit+1, settingsLimit, false))
	})
	t.Run("WithAppAuthIgnoresThreshold", func(t *testing.T) {
		assert.NoError(t, VerifyCheckRunLimit(CheckRunGitHubAppAuthThreshold+1, CheckRunGitHubAppAuthThreshold+2, true))
	})
}

func TestDedupeTVPairs(t *testing.T) {
	t.Run("PreservesTaskAcrossDifferentVariants", func(t *testing.T) {
		pairs := TVPairSet{
			{Variant: "ubuntu2004", TaskName: "taskA"},
			{Variant: "ubuntu2204", TaskName: "taskA"},
		}
		result := dedupeTVPairs(pairs)
		require.Len(t, result, 2)
		assert.Contains(t, result, TVPair{Variant: "ubuntu2004", TaskName: "taskA"})
		assert.Contains(t, result, TVPair{Variant: "ubuntu2204", TaskName: "taskA"})
	})
	t.Run("RemovesDuplicatePairOnSameVariant", func(t *testing.T) {
		pairs := TVPairSet{
			{Variant: "ubuntu2004", TaskName: "taskA"},
			{Variant: "ubuntu2004", TaskName: "taskA"},
		}
		result := dedupeTVPairs(pairs)
		require.Len(t, result, 1)
		assert.Equal(t, TVPair{Variant: "ubuntu2004", TaskName: "taskA"}, result[0])
	})
}
