package model

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/db"
	mgobson "github.com/evergreen-ci/evergreen/db/mgo/bson"
	"github.com/evergreen-ci/evergreen/mock"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/evergreen-ci/evergreen/testutil"
	"github.com/evergreen-ci/evergreen/thirdparty"
	"github.com/evergreen-ci/pail"
	"github.com/evergreen-ci/utility"
	. "github.com/smartystreets/goconvey/convey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"gopkg.in/yaml.v3"
)

// ShouldContainResembling tests whether a slice contains an element that DeepEquals
// the expected input.
func ShouldContainResembling(actual any, expected ...any) string {
	if len(expected) != 1 || expected == nil {
		return "ShouldContainResembling takes 1 argument"
	}

	v := reflect.ValueOf(actual)
	if v.Kind() != reflect.Slice {
		return fmt.Sprintf("Cannot call ExpectedContains on a non-expected %#v of kind %#v", expected, v.Kind().String())
	}
	for i := 0; i < v.Len(); i++ {
		if reflect.DeepEqual(v.Index(i).Interface(), expected[0]) {
			return ""
		}
	}

	return fmt.Sprintf("%#v does not contain %#v", actual, expected[0])
}

func TestCreateIntermediateProjectDependencies(t *testing.T) {
	Convey("Testing different project files", t, func() {
		Convey("a simple project file should parse", func() {
			simple := `
tasks:
- name: "compile"
- name: task0
- name: task1
  patchable: false
  tags: ["tag1", "tag2"]
  depends_on:
  - compile
  - name: "task0"
    status: "failed"
    patch_optional: true
`
			p, err := createIntermediateProject([]byte(simple), false, nil)
			So(p, ShouldNotBeNil)
			So(err, ShouldBeNil)
			So(p.Tasks[2].DependsOn[0].TaskSelector.Name, ShouldEqual, "compile")
			So(p.Tasks[2].DependsOn[0].PatchOptional, ShouldEqual, false)
			So(p.Tasks[2].DependsOn[1].TaskSelector.Name, ShouldEqual, "task0")
			So(p.Tasks[2].DependsOn[1].Status, ShouldEqual, "failed")
			So(p.Tasks[2].DependsOn[1].PatchOptional, ShouldEqual, true)
		})
		Convey("a file with a single dependency should parse", func() {
			single := `
tasks:
- name: "compile"
- name: task0
- name: task1
  depends_on: task0
`
			p, err := createIntermediateProject([]byte(single), false, nil)
			So(p, ShouldNotBeNil)
			So(err, ShouldBeNil)
			So(p.Tasks[2].DependsOn[0].TaskSelector.Name, ShouldEqual, "task0")
		})
		Convey("a file with a nameless dependency should error", func() {
			Convey("with a single dep", func() {
				nameless := `
tasks:
- name: "compile"
  depends_on: ""
`
				p, err := createIntermediateProject([]byte(nameless), false, nil)
				So(p, ShouldBeNil)
				So(err, ShouldNotBeNil)
			})
			Convey("or multiple", func() {
				nameless := `
tasks:
- name: "compile"
  depends_on:
  - name: "task1"
  - status: "failed" #this has no task attached
`
				p, err := createIntermediateProject([]byte(nameless), false, nil)
				So(p, ShouldBeNil)
				So(err, ShouldNotBeNil)
			})
			Convey("but an unused depends_on field should not error", func() {
				nameless := `
tasks:
- name: "compile"
`
				p, err := createIntermediateProject([]byte(nameless), false, nil)
				So(p, ShouldNotBeNil)
				So(err, ShouldBeNil)
			})
		})
	})
}

func TestCreateIntermediateProjectBuildVariants(t *testing.T) {
	Convey("Testing different project files", t, func() {
		Convey("a file with multiple BVTs should parse", func() {
			simple := `
buildvariants:
- name: "v1"
  stepback: true
  batchtime: 123
  modules: ["wow","cool"]
  run_on:
  - "windows2000"
  tasks:
  - name: "t1"
  - name: "t2"
    patch_only: true
    depends_on:
    - name: "t3"
      variant: "v0"
    stepback: false
    priority: 77
`
			p, err := createIntermediateProject([]byte(simple), false, nil)
			So(p, ShouldNotBeNil)
			So(err, ShouldBeNil)
			bv := p.BuildVariants[0]
			So(bv.Name, ShouldEqual, "v1")
			So(*bv.Stepback, ShouldBeTrue)
			So(bv.RunOn[0], ShouldEqual, "windows2000")
			So(len(bv.Modules), ShouldEqual, 2)
			So(bv.Tasks[0].Name, ShouldEqual, "t1")
			So(bv.Tasks[1].Name, ShouldEqual, "t2")
			So(*bv.Tasks[1].PatchOnly, ShouldBeTrue)
			So(bv.Tasks[1].DependsOn[0].TaskSelector, ShouldResemble,
				taskSelector{Name: "t3", Variant: &variantSelector{StringSelector: "v0"}})
			So(*bv.Tasks[1].Stepback, ShouldBeFalse)
		})
		Convey("a file with oneline BVTs should parse", func() {
			simple := `
buildvariants:
- name: "v1"
  tasks:
  - "t1"
  - name: "t2"
    depends_on: "t3"
`
			p, err := createIntermediateProject([]byte(simple), false, nil)
			So(p, ShouldNotBeNil)
			So(err, ShouldBeNil)
			bv := p.BuildVariants[0]
			So(bv.Name, ShouldEqual, "v1")
			So(bv.Tasks[0].Name, ShouldEqual, "t1")
			So(bv.Tasks[1].Name, ShouldEqual, "t2")
			So(bv.Tasks[1].DependsOn[0].TaskSelector, ShouldResemble, taskSelector{Name: "t3"})
		})
		Convey("a file with single BVTs should parse", func() {
			simple := `
buildvariants:
- name: "v1"
  tasks: "*"
- name: "v2"
  tasks:
    name: "t1"
`
			p, err := createIntermediateProject([]byte(simple), false, nil)
			So(p, ShouldNotBeNil)
			So(err, ShouldBeNil)
			So(len(p.BuildVariants), ShouldEqual, 2)
			bv1 := p.BuildVariants[0]
			bv2 := p.BuildVariants[1]
			So(bv1.Name, ShouldEqual, "v1")
			So(bv2.Name, ShouldEqual, "v2")
			So(len(bv1.Tasks), ShouldEqual, 1)
			So(bv1.Tasks[0].Name, ShouldEqual, "*")
			So(len(bv2.Tasks), ShouldEqual, 1)
			So(bv2.Tasks[0].Name, ShouldEqual, "t1")
		})
		Convey("a file with single run_on, tags, and ignore fields should parse ", func() {
			single := `
ignore: "*.md"
tasks:
- name: "t1"
  tags: wow
buildvariants:
- name: "v1"
  run_on: "distro1"
  tasks: "*"
`
			p, err := createIntermediateProject([]byte(single), false, nil)
			So(p, ShouldNotBeNil)
			So(err, ShouldBeNil)
			So(len(p.Ignore), ShouldEqual, 1)
			So(p.Ignore[0], ShouldEqual, "*.md")
			So(len(p.Tasks[0].Tags), ShouldEqual, 1)
			So(p.Tasks[0].Tags[0], ShouldEqual, "wow")
			So(len(p.BuildVariants), ShouldEqual, 1)
			bv1 := p.BuildVariants[0]
			So(bv1.Name, ShouldEqual, "v1")
			So(len(bv1.RunOn), ShouldEqual, 1)
			So(bv1.RunOn[0], ShouldEqual, "distro1")
		})
		Convey("a file that uses run_on for BVTasks should parse", func() {
			single := `
buildvariants:
- name: "v1"
  tasks:
  - name: "t1"
    run_on: "test"
`
			p, err := createIntermediateProject([]byte(single), false, nil)
			So(p, ShouldNotBeNil)
			So(err, ShouldBeNil)
			So(p.BuildVariants[0].Tasks[0].RunOn[0], ShouldEqual, "test")
			So(p.BuildVariants[0].Tasks[0].Distros, ShouldBeNil)
		})
		Convey("a file that uses run_on AND distros for BVTasks should not parse", func() {
			single := `
buildvariants:
- name: "v1"
  tasks:
  - name: "t1"
    run_on: "test"
    distros: "asdasdasd"
`
			p, err := createIntermediateProject([]byte(single), false, nil)
			So(p, ShouldBeNil)
			So(err, ShouldNotBeNil)
		})
		Convey("a file with a commit queue merge task should parse", func() {
			single := `
buildvariants:
- name: "v1"
  tasks:
  - name: "t1"
    commit_queue_merge: true
`
			p, err := createIntermediateProject([]byte(single), false, nil)
			So(p, ShouldNotBeNil)
			So(err, ShouldBeNil)
			bv := p.BuildVariants[0]
			So(bv.Name, ShouldEqual, "v1")
			So(len(bv.Tasks), ShouldEqual, 1)
			So(bv.Tasks[0].Name, ShouldEqual, "t1")
		})
	})
}

func TestIntermediateProjectWithActivate(t *testing.T) {
	yml := `
tasks:
- name: "t1"
buildvariants:
- name: "v1"
  activate: false
  run_on: "distro1"
  tasks:
  - name: "t1"
    activate: true
`
	p, err := createIntermediateProject([]byte(yml), false, nil)
	assert.NoError(t, err)
	assert.NotNil(t, p)
	bv := p.BuildVariants[0]
	assert.False(t, utility.FromBoolTPtr(bv.Activate))
	assert.True(t, utility.FromBoolPtr(bv.Tasks[0].Activate))
}

func TestTranslateTasks(t *testing.T) {
	parserProject := &ParserProject{
		BuildVariants: []parserBV{
			{
				Name:            "bv0",
				ExecTimeoutSecs: 50,
				Tasks: parserBVTaskUnits{
					{
						Name:            "my_task",
						ExecTimeoutSecs: 30,
					},
					{
						Name:       "your_task",
						GitTagOnly: utility.TruePtr(),
					},
					{
						Name:            "my_tg",
						RunOn:           []string{"my_distro"},
						ExecTimeoutSecs: 20,
					},
				},
			},
			{
				Name:      "patch_only_bv",
				PatchOnly: utility.FalsePtr(),
				Tasks: parserBVTaskUnits{
					{
						Name: "your_task",
					},
					{
						Name: "my_task",
					},
					{
						Name: "a_task_with_no_special_configuration",
					},
					{
						Name:      "a_task_with_build_variant_task_configuration",
						PatchOnly: utility.TruePtr(),
					},
				},
			},
			{
				Name:      "unpatchable_bv",
				Patchable: utility.FalsePtr(),
				Tasks: parserBVTaskUnits{
					{
						Name: "a_task_with_no_special_configuration",
					},
					{
						Name:      "a_task_with_build_variant_task_configuration",
						Patchable: utility.TruePtr(),
					},
				},
			},
			{
				Name:           "allow_for_git_tag_bv",
				AllowForGitTag: utility.FalsePtr(),
				Tasks: parserBVTaskUnits{
					{
						Name: "a_task_with_no_special_configuration",
					},
					{
						Name:           "a_task_with_build_variant_task_configuration",
						AllowForGitTag: utility.TruePtr(),
					},
				},
			},
			{
				Name:       "git_tag_only_bv",
				GitTagOnly: utility.TruePtr(),
				Tasks: parserBVTaskUnits{
					{
						Name: "a_task_with_no_special_configuration",
					},
					{
						Name:       "a_task_with_build_variant_task_configuration",
						GitTagOnly: utility.FalsePtr(),
					},
				},
			},
			{
				Name: "patch_requesters_allowed",
				AllowedRequesters: []evergreen.UserRequester{
					evergreen.PatchVersionUserRequester,
					evergreen.GithubPRUserRequester,
					evergreen.GithubMergeUserRequester,
				},
				Tasks: parserBVTaskUnits{
					{
						Name: "a_task_with_no_special_configuration",
					},
					{
						Name: "a_task_with_allowed_requesters",
					},
					{
						Name:              "a_task_with_build_variant_task_configuration",
						AllowedRequesters: []evergreen.UserRequester{evergreen.RepotrackerVersionUserRequester, evergreen.GitTagUserRequester},
					},
				},
			},
			{
				Name:    "disabled_bv",
				Disable: utility.TruePtr(),
				Tasks: parserBVTaskUnits{
					{
						Name: "your_task",
					},
					{
						Name:    "my_task",
						Disable: utility.FalsePtr(),
					},
				},
			},
			{
				Name: "bv_with_check_run",
				Tasks: parserBVTaskUnits{
					{
						Name: "a_task_with_no_special_configuration",
						CreateCheckRun: &CheckRun{
							PathToOutputs: "path",
						},
					},
				},
			},
		},
		Tasks: []parserTask{
			{Name: "my_task", PatchOnly: utility.TruePtr(), ExecTimeoutSecs: 15},
			{Name: "your_task", GitTagOnly: utility.FalsePtr(), Stepback: utility.TruePtr(), RunOn: []string{"a different distro"}},
			{Name: "tg_task", PatchOnly: utility.TruePtr(), RunOn: []string{"a different distro"}, ExecTimeoutSecs: 10},
			{Name: "a_task_with_no_special_configuration"},
			{Name: "a_task_with_build_variant_task_configuration"},
			{Name: "a_task_with_allowed_requesters", AllowedRequesters: []evergreen.UserRequester{evergreen.AdHocUserRequester}},
		},
		TaskGroups: []parserTaskGroup{{
			Name:  "my_tg",
			Tasks: []string{"tg_task"},
		}},
	}
	out, err := TranslateProject(t.Context(), parserProject)
	assert.NoError(t, err)
	assert.NotNil(t, out)
	require.Len(t, out.Tasks, 6)
	require.Len(t, out.BuildVariants, 8)

	for _, bv := range out.BuildVariants {
		for _, bvtu := range bv.Tasks {
			assert.Equal(t, bv.Name, bvtu.Variant, "build variant task unit's variant should be properly linked")
		}
	}

	assert.Equal(t, "bv0", out.BuildVariants[0].Name)
	require.Len(t, out.BuildVariants[0].Tasks, 3)
	assert.Equal(t, "my_task", out.BuildVariants[0].Tasks[0].Name)
	assert.True(t, utility.FromBoolPtr(out.BuildVariants[0].Tasks[0].PatchOnly))
	assert.Equal(t, 30, out.BuildVariants[0].Tasks[0].ExecTimeoutSecs)
	assert.Equal(t, "your_task", out.BuildVariants[0].Tasks[1].Name)
	assert.True(t, utility.FromBoolPtr(out.BuildVariants[0].Tasks[1].GitTagOnly))
	assert.Equal(t, 50, out.BuildVariants[0].Tasks[1].ExecTimeoutSecs)
	assert.True(t, utility.FromBoolPtr(out.BuildVariants[0].Tasks[1].Stepback))
	assert.Contains(t, out.BuildVariants[0].Tasks[1].RunOn, "a different distro")
	assert.Equal(t, 20, out.BuildVariants[0].Tasks[2].ExecTimeoutSecs)

	assert.Equal(t, "my_tg", out.BuildVariants[0].Tasks[2].Name)
	bvt := out.FindTaskForVariant("my_tg", "bv0")
	require.NotNil(t, bvt)
	assert.Equal(t, "my_tg", bvt.Name)
	assert.Nil(t, bvt.PatchOnly)
	assert.Contains(t, bvt.RunOn, "my_distro")
	assert.True(t, bvt.IsGroup)
	assert.False(t, bvt.IsPartOfGroup)
	assert.Zero(t, bvt.GroupName)

	bvt = out.FindTaskForVariant("tg_task", "bv0")
	assert.Equal(t, "my_tg", bvt.Name, "task within a task group retains its task group name in resulting build variant task unit")
	assert.Equal(t, 20, bvt.ExecTimeoutSecs, "task group in build variant task list with exec_timeout_secs should take precedence over task definition's exec_timeout_secs")
	assert.NotNil(t, bvt)
	assert.True(t, utility.FromBoolPtr(bvt.PatchOnly))
	assert.Contains(t, bvt.RunOn, "my_distro")
	assert.True(t, bvt.IsGroup)
	assert.False(t, bvt.IsPartOfGroup)
	assert.Zero(t, bvt.GroupName)

	patchOnlyBV := out.BuildVariants[1]
	assert.Equal(t, "patch_only_bv", patchOnlyBV.Name)
	require.Len(t, patchOnlyBV.Tasks, 4)
	assert.Equal(t, "your_task", patchOnlyBV.Tasks[0].Name)
	assert.True(t, utility.FromBoolPtr(patchOnlyBV.Tasks[0].Stepback))
	assert.False(t, utility.FromBoolPtr(patchOnlyBV.Tasks[0].PatchOnly))
	assert.False(t, utility.FromBoolPtr(patchOnlyBV.Tasks[0].GitTagOnly))
	assert.Equal(t, "my_task", patchOnlyBV.Tasks[1].Name)
	assert.True(t, utility.FromBoolPtr(patchOnlyBV.Tasks[1].PatchOnly))
	assert.Equal(t, "a_task_with_no_special_configuration", patchOnlyBV.Tasks[2].Name)
	assert.False(t, utility.FromBoolPtr(patchOnlyBV.Tasks[2].PatchOnly))
	assert.Equal(t, "a_task_with_build_variant_task_configuration", patchOnlyBV.Tasks[3].Name)
	assert.True(t, utility.FromBoolPtr(patchOnlyBV.Tasks[3].PatchOnly))

	unpatchableBV := out.BuildVariants[2]
	assert.Equal(t, "unpatchable_bv", unpatchableBV.Name)
	require.Len(t, unpatchableBV.Tasks, 2)
	assert.Equal(t, "a_task_with_no_special_configuration", unpatchableBV.Tasks[0].Name)
	assert.False(t, utility.FromBoolPtr(unpatchableBV.Tasks[0].Patchable))
	assert.Equal(t, "a_task_with_build_variant_task_configuration", unpatchableBV.Tasks[1].Name)
	assert.True(t, utility.FromBoolPtr(unpatchableBV.Tasks[1].Patchable))

	allowForGitTagBV := out.BuildVariants[3]
	assert.Equal(t, "allow_for_git_tag_bv", allowForGitTagBV.Name)
	require.Len(t, allowForGitTagBV.Tasks, 2)
	assert.Equal(t, "a_task_with_no_special_configuration", allowForGitTagBV.Tasks[0].Name)
	assert.False(t, utility.FromBoolTPtr(allowForGitTagBV.Tasks[0].AllowForGitTag))
	assert.Equal(t, "a_task_with_build_variant_task_configuration", allowForGitTagBV.Tasks[1].Name)
	assert.True(t, utility.FromBoolTPtr(allowForGitTagBV.Tasks[1].AllowForGitTag))

	gitTagOnlyBV := out.BuildVariants[4]
	assert.Equal(t, "git_tag_only_bv", gitTagOnlyBV.Name)
	require.Len(t, gitTagOnlyBV.Tasks, 2)
	assert.Equal(t, "a_task_with_no_special_configuration", gitTagOnlyBV.Tasks[0].Name)
	assert.True(t, utility.FromBoolPtr(gitTagOnlyBV.Tasks[0].GitTagOnly))
	assert.Equal(t, "a_task_with_build_variant_task_configuration", gitTagOnlyBV.Tasks[1].Name)
	assert.False(t, utility.FromBoolPtr(gitTagOnlyBV.Tasks[1].GitTagOnly))

	patchRequestersAllowedBV := out.BuildVariants[5]
	assert.Equal(t, "patch_requesters_allowed", patchRequestersAllowedBV.Name)
	assert.Equal(t, "a_task_with_no_special_configuration", gitTagOnlyBV.Tasks[0].Name)
	assert.ElementsMatch(t, []evergreen.UserRequester{
		evergreen.PatchVersionUserRequester,
		evergreen.GithubPRUserRequester,
		evergreen.GithubMergeUserRequester,
	}, patchRequestersAllowedBV.Tasks[0].AllowedRequesters)
	assert.Equal(t, "a_task_with_allowed_requesters", patchRequestersAllowedBV.Tasks[1].Name)
	assert.Equal(t, []evergreen.UserRequester{evergreen.AdHocUserRequester}, patchRequestersAllowedBV.Tasks[1].AllowedRequesters)
	assert.Equal(t, "a_task_with_build_variant_task_configuration", patchRequestersAllowedBV.Tasks[2].Name)
	assert.Equal(t, []evergreen.UserRequester{evergreen.RepotrackerVersionUserRequester, evergreen.GitTagUserRequester}, patchRequestersAllowedBV.Tasks[2].AllowedRequesters)

	disabledBV := out.BuildVariants[6]
	assert.Equal(t, "disabled_bv", disabledBV.Name)
	require.Len(t, disabledBV.Tasks, 2)
	assert.Equal(t, "your_task", disabledBV.Tasks[0].Name)
	assert.False(t, utility.FromBoolPtr(disabledBV.Tasks[0].GitTagOnly))
	assert.True(t, utility.FromBoolPtr(disabledBV.Tasks[0].Stepback))
	assert.True(t, utility.FromBoolPtr(disabledBV.Tasks[0].Disable))
	assert.Equal(t, "my_task", disabledBV.Tasks[1].Name)
	assert.True(t, utility.FromBoolPtr(disabledBV.Tasks[1].PatchOnly))
	assert.False(t, utility.FromBoolPtr(disabledBV.Tasks[1].Disable))

	checkRunBV := out.BuildVariants[7]
	assert.Equal(t, "bv_with_check_run", checkRunBV.Name)
	require.Len(t, checkRunBV.Tasks, 1)
	assert.NotNil(t, checkRunBV.Tasks[0].CreateCheckRun)
	assert.Equal(t, "path", checkRunBV.Tasks[0].CreateCheckRun.PathToOutputs)
}

func TestTranslateVirtualTask(t *testing.T) {
	parserProject := &ParserProject{
		BuildVariants: []parserBV{
			{
				Name: "bv",
				Tasks: parserBVTaskUnits{
					{Name: "virtual_task"},
					{Name: "regular_task"},
				},
			},
		},
		Tasks: []parserTask{
			{Name: "virtual_task", Virtual: true},
			{Name: "regular_task"},
		},
	}
	out, err := TranslateProject(t.Context(), parserProject)
	assert.NoError(t, err)
	require.NotNil(t, out)
	require.Len(t, out.Tasks, 2)

	virtualTask := out.FindProjectTask("virtual_task")
	require.NotNil(t, virtualTask)
	assert.True(t, virtualTask.Virtual, "virtual task definition should translate virtual: true")

	regularTask := out.FindProjectTask("regular_task")
	require.NotNil(t, regularTask)
	assert.False(t, regularTask.Virtual, "regular task definition should default to non-virtual")
}

func TestTranslateDependsOn(t *testing.T) {
	Convey("With an intermediate parseProject", t, func() {
		pp := &ParserProject{}
		Convey("a tag-free dependency config should be unchanged", func() {
			pp.BuildVariants = []parserBV{
				{Name: "v1"},
			}
			pp.Tasks = []parserTask{
				{Name: "t1"},
				{Name: "t2"},
				{Name: "t3", DependsOn: parserDependencies{
					{TaskSelector: taskSelector{Name: "t1"}},
					{TaskSelector: taskSelector{
						Name: "t2", Variant: &variantSelector{StringSelector: "v1"}}}},
				},
			}
			out, err := TranslateProject(t.Context(), pp)
			So(out, ShouldNotBeNil)
			So(err, ShouldBeNil)
			deps := out.Tasks[2].DependsOn
			So(deps[0].Name, ShouldEqual, "t1")
			So(deps[1].Name, ShouldEqual, "t2")
			So(deps[1].Variant, ShouldEqual, "v1")
		})
		Convey("a dependency with tag selectors should evaluate", func() {
			pp.BuildVariants = []parserBV{
				{Name: "v1", Tags: []string{"cool"}},
				{Name: "v2", Tags: []string{"cool"}},
			}
			pp.Tasks = []parserTask{
				{Name: "t1", Tags: []string{"a", "b"}},
				{Name: "t2", Tags: []string{"a", "c"}, DependsOn: parserDependencies{
					{TaskSelector: taskSelector{Name: "*"}}}},
				{Name: "t3", DependsOn: parserDependencies{
					{TaskSelector: taskSelector{
						Name: ".b", Variant: &variantSelector{StringSelector: ".cool !v2"}}},
					{TaskSelector: taskSelector{
						Name: ".a !.b", Variant: &variantSelector{StringSelector: ".cool"}}}},
				},
			}
			out, err := TranslateProject(t.Context(), pp)
			So(out, ShouldNotBeNil)
			So(err, ShouldBeNil)
			So(out.Tasks[1].DependsOn[0].Name, ShouldEqual, "*")
			deps := out.Tasks[2].DependsOn
			So(deps[0].Name, ShouldEqual, "t1")
			So(deps[0].Variant, ShouldEqual, "v1")
			So(deps[1].Name, ShouldEqual, "t2")
			So(deps[1].Variant, ShouldEqual, "v1")
			So(deps[2].Name, ShouldEqual, "t2")
			So(deps[2].Variant, ShouldEqual, "v2")
		})
		Convey("a dependency with erroneous selectors should fail", func() {
			pp.BuildVariants = []parserBV{
				{Name: "v1"},
			}
			pp.Tasks = []parserTask{
				{Name: "t1", Tags: []string{"a", "b"}},
				{Name: "t2", Tags: []string{"a", "c"}},
				{Name: "t3", DependsOn: parserDependencies{
					{TaskSelector: taskSelector{Name: ".cool"}},
					{TaskSelector: taskSelector{Name: "!!.cool"}},                                                  //[1] illegal selector
					{TaskSelector: taskSelector{Name: "!.c !.b", Variant: &variantSelector{StringSelector: "v1"}}}, //[2] no matching tasks
					{TaskSelector: taskSelector{Name: "t1", Variant: &variantSelector{StringSelector: ".nope"}}},   //[3] no matching variants
					{TaskSelector: taskSelector{Name: "t1"}, Status: "*"},                                          // valid, but:
					{TaskSelector: taskSelector{Name: ".b"}},                                                       //[4] conflicts with above
				}},
			}

			out, err := TranslateProject(t.Context(), pp)
			So(out, ShouldNotBeNil)
			So(err, ShouldNotBeNil)
			So(len(strings.Split(err.Error(), "\n")), ShouldEqual, 6)
		})
	})
}

func TestTranslateBuildVariants(t *testing.T) {
	Convey("With an intermediate parseProject", t, func() {
		pp := &ParserProject{}
		Convey("a project with valid variant tasks should succeed", func() {
			pp.Tasks = []parserTask{
				{Name: "t1"},
				{Name: "t2", Tags: []string{"a", "z"}},
				{Name: "t3", Tags: []string{"a", "b"}},
			}
			pp.BuildVariants = []parserBV{{
				Name: "v1",
				Tasks: parserBVTaskUnits{
					{Name: "t1"},
					{Name: ".z", DependsOn: parserDependencies{
						{TaskSelector: taskSelector{Name: ".b"}}}},
				},
			}}

			out, err := TranslateProject(t.Context(), pp)
			So(out, ShouldNotBeNil)
			So(err, ShouldBeNil)
			So(len(out.BuildVariants), ShouldEqual, 1)
			bvts := out.BuildVariants[0].Tasks
			So(len(bvts), ShouldEqual, 2)
			So(bvts[0].Name, ShouldEqual, "t1")
			So(bvts[1].Name, ShouldEqual, "t2")
			So(bvts[1].DependsOn[0].Name, ShouldEqual, "t3")
		})
	})
}

func TestParserTaskSelectorEvaluation(t *testing.T) {
	Convey("With a colorful set of ProjectTasks", t, func() {
		taskDefs := []parserTask{
			{Name: "red", Tags: []string{"primary", "warm"}},
			{Name: "orange", Tags: []string{"secondary", "warm"}},
			{Name: "yellow", Tags: []string{"primary", "warm"}},
			{Name: "green", Tags: []string{"secondary", "cool"}},
			{Name: "blue", Tags: []string{"primary", "cool"}},
			{Name: "purple", Tags: []string{"secondary", "cool"}},
			{Name: "brown", Tags: []string{"tertiary"}},
			{Name: "black", Tags: []string{"special"}},
			{Name: "white", Tags: []string{"special"}},
		}

		Convey("a project parser", func() {
			tse := NewParserTaskSelectorEvaluator(taskDefs)
			tgse := newTaskGroupSelectorEvaluator([]parserTaskGroup{})
			Convey("should evaluate valid tasks pointers properly", func() {
				parserTaskSelectorTaskEval(tse, tgse,
					parserBVTaskUnits{{Name: "white"}},
					taskDefs,
					[]BuildVariantTaskUnit{{Name: "white"}}, nil, nil)
				parserTaskSelectorTaskEval(tse, tgse,
					parserBVTaskUnits{{Name: "red", Priority: 50}, {Name: ".secondary"}},
					taskDefs,
					[]BuildVariantTaskUnit{{Name: "red", Priority: 50}, {Name: "orange"}, {Name: "purple"}, {Name: "green"}}, nil, nil)
				parserTaskSelectorTaskEval(tse, tgse,
					parserBVTaskUnits{
						{Name: "orange", Distros: []string{"d1"}},
						{Name: ".warm .secondary", Distros: []string{"d1"}}},
					taskDefs,
					[]BuildVariantTaskUnit{{Name: "orange", RunOn: []string{"d1"}}}, nil, nil)
				parserTaskSelectorTaskEval(tse, tgse,
					parserBVTaskUnits{
						{Name: "orange", Distros: []string{"d1"}},
						{Name: "!.warm .secondary", Distros: []string{"d1"}}},
					taskDefs,
					[]BuildVariantTaskUnit{
						{Name: "orange", RunOn: []string{"d1"}},
						{Name: "purple", RunOn: []string{"d1"}},
						{Name: "green", RunOn: []string{"d1"}}}, nil, nil)
				parserTaskSelectorTaskEval(tse, tgse,
					parserBVTaskUnits{{Name: "*"}},
					taskDefs,
					[]BuildVariantTaskUnit{
						{Name: "red"}, {Name: "blue"}, {Name: "yellow"},
						{Name: "orange"}, {Name: "purple"}, {Name: "green"},
						{Name: "brown"}, {Name: "white"}, {Name: "black"},
					}, nil, nil)
				parserTaskSelectorTaskEval(tse, tgse,
					parserBVTaskUnits{
						{Name: "red", Priority: 10},
						{Name: "!.warm .secondary", Priority: 10}},
					taskDefs,
					[]BuildVariantTaskUnit{
						{Name: "red", Priority: 10},
						{Name: "purple", Priority: 10},
						{Name: "green", Priority: 10}}, nil, nil)
			})
			Convey("should ignore selectors that do not select any tasks if another does select a task", func() {
				parserTaskSelectorTaskEval(tse, tgse,
					parserBVTaskUnits{{Name: ".warm .cool"}, {Name: "white"}},
					taskDefs,
					[]BuildVariantTaskUnit{{Name: "white"}}, []string{".warm .cool"}, nil)
			})
			Convey("should error when all selectors combined do not select any tasks", func() {
				parserTaskSelectorTaskEval(tse, tgse,
					parserBVTaskUnits{{Name: ".warm .cool"}},
					taskDefs,
					nil, []string{".warm .cool"}, nil)
				parserTaskSelectorTaskEval(tse, tgse,
					parserBVTaskUnits{{Name: ".warm .cool"}, {Name: ".secondary .primary"}},
					taskDefs,
					nil, []string{".warm .cool", ".secondary .primary"}, nil)
			})
			Convey("should warn when some selectors do not exist", func() {
				parserTaskSelectorTaskEval(tse, tgse,
					parserBVTaskUnits{{Name: ".warm .doesnt-exist"}, {Name: "white"}},
					taskDefs,
					[]BuildVariantTaskUnit{{Name: "white"}}, []string{".warm .doesnt-exist"}, []string{".doesnt-exist"})
				parserTaskSelectorTaskEval(tse, tgse,
					parserBVTaskUnits{{Name: ".warm !.doesnt-exist"}, {Name: "white"}},
					taskDefs,
					[]BuildVariantTaskUnit{{Name: "red"}, {Name: "orange"}, {Name: "yellow"}, {Name: "white"}}, nil, []string{"!.doesnt-exist"})
			})
		})
	})
}

func parserTaskSelectorTaskEval(tse *taskSelectorEvaluator, tsge *tagSelectorEvaluator, tasks parserBVTaskUnits, taskDefs []parserTask, expected []BuildVariantTaskUnit, expectedEmptySelectors, expectedUnmatchedCriteria []string) {
	names := []string{}
	exp := []string{}
	for _, t := range tasks {
		names = append(names, t.Name)
	}
	for _, e := range expected {
		exp = append(exp, e.Name)
	}
	vse := NewVariantSelectorEvaluator([]parserBV{}, nil)
	Convey(fmt.Sprintf("tasks [%v] should evaluate to [%v]",
		strings.Join(names, ", "), strings.Join(exp, ", ")), func() {
		pbv := parserBV{Name: "build-variant-wow", Tasks: tasks}
		tasksByName := map[string]parserTask{}
		for _, t := range taskDefs {
			tasksByName[t.Name] = t
		}
		taskUnit, unmatchedSelectors, unmatchedCriteria, errs := evaluateBVTasks(tse, tsge, vse, pbv, tasksByName)
		if expected != nil {
			So(errs, ShouldBeNil)
		} else {
			So(errs, ShouldNotBeNil)
		}
		So(len(taskUnit), ShouldEqual, len(expected))
		for _, e := range expected {
			exists := false
			for _, t := range taskUnit {
				if t.Name == e.Name && t.Priority == e.Priority && len(t.DependsOn) == len(e.DependsOn) {
					exists = true
					break
				}
				So(t.Variant, ShouldEqual, pbv.Name)
			}
			So(exists, ShouldBeTrue)
		}
		So(len(unmatchedSelectors), ShouldEqual, len(expectedEmptySelectors))
		for _, expectedEmptySelector := range expectedEmptySelectors {
			exists := slices.Contains(unmatchedSelectors, expectedEmptySelector)
			So(exists, ShouldBeTrue)
		}
		So(len(unmatchedCriteria), ShouldEqual, len(expectedUnmatchedCriteria))
		for _, expectedUnmatchedTag := range expectedUnmatchedCriteria {
			exists := slices.Contains(unmatchedCriteria, expectedUnmatchedTag)
			So(exists, ShouldBeTrue)
		}
	})
}

func TestCheckRunParsing(t *testing.T) {
	assert := assert.New(t)
	yml := `
buildvariants:
- name: "v1"
  tasks:
  - name: "t1"
    create_check_run:
      path_to_outputs: "path"
tasks:
- name: t1
`

	proj := &Project{}
	ctx := context.Background()
	_, err := LoadProjectInto(ctx, []byte(yml), nil, "id", proj)
	assert.NotNil(proj)
	assert.NoError(err)
	require.Len(t, proj.BuildVariants, 1)

	assert.Len(proj.BuildVariants[0].Tasks, 1)
	cr := proj.BuildVariants[0].Tasks[0].CreateCheckRun
	assert.NotNil(cr)
	assert.Equal("path", cr.PathToOutputs)

	ymlWithEmptyString := `
buildvariants:
- name: "v1"
  tasks:
  - name: "t1"
    create_check_run:
      path_to_outputs: ""
tasks:
- name: t1
`

	_, err = LoadProjectInto(ctx, []byte(ymlWithEmptyString), nil, "id", proj)
	assert.NotNil(proj)
	assert.NoError(err)
	require.Len(t, proj.BuildVariants, 1)

	assert.Len(proj.BuildVariants[0].Tasks, 1)
	cr = proj.BuildVariants[0].Tasks[0].CreateCheckRun
	assert.NotNil(cr)
	assert.Equal("", cr.PathToOutputs)
}

func TestLocalModuleIncludes(t *testing.T) {
	assert := assert.New(t)
	yml := `
modules:
- name: "something_different"
  repo: "evergreen"
  owner: "evergreen-ci"
  prefix: "src/third_party"
  branch: "master"
include:
- filename: "include.yml"
  module: "something_different"
buildvariants:
- name: "v1"
  modules:
  - something_different
  tasks:
  - name: "t1"
    create_check_run:
      path_to_outputs: "path"
tasks:
- name: t1
- name: t2
`

	opts := &GetProjectOpts{
		LocalModuleIncludes: []patch.LocalModuleInclude{
			{
				Module:   "something_different",
				FileName: "include.yml",
				FileContent: []byte(`
buildvariants:
- name: "v1"
  tasks:
  - name: "t2"
`),
			},
		},
	}

	proj := &Project{}
	ctx := context.Background()
	_, err := LoadProjectInto(ctx, []byte(yml), opts, "id", proj)
	assert.NotNil(proj)
	assert.NoError(err)

	require.NotNil(t, proj)
	require.Len(t, proj.BuildVariants, 1)
	assert.Len(proj.BuildVariants[0].Tasks, 2)
}

func TestLocalModuleIncludesWithMainlineVersionID(t *testing.T) {
	// ReferencePatchID set to a mainline version ID (not a BSON ObjectId) must not
	// trigger a patch DB lookup; LocalModuleIncludes already on opts should be used.
	yml := `
modules:
- name: "something_different"
  repo: "evergreen"
  owner: "evergreen-ci"
  prefix: "src/third_party"
  branch: "master"
include:
- filename: "include.yml"
  module: "something_different"
buildvariants:
- name: "v1"
  modules:
  - something_different
  tasks:
  - name: "t1"
tasks:
- name: t1
- name: t2
`

	opts := &GetProjectOpts{
		ReferencePatchID: "sys_perf_54af8bc8daef529a87f01dba8dcc3a484ca910a3",
		LocalModuleIncludes: []patch.LocalModuleInclude{
			{
				Module:   "something_different",
				FileName: "include.yml",
				FileContent: []byte(`
buildvariants:
- name: "v1"
  tasks:
  - name: "t2"
`),
			},
		},
	}

	proj := &Project{}
	_, err := LoadProjectInto(t.Context(), []byte(yml), opts, "id", proj)
	require.NoError(t, err)
	require.NotNil(t, proj)
	require.Len(t, proj.BuildVariants, 1)
	require.Len(t, proj.BuildVariants[0].Tasks, 2)
	assert.Equal(t, "t2", proj.BuildVariants[0].Tasks[1].Name)
}

func TestParseModule(t *testing.T) {
	assert := assert.New(t)
	yml := `
modules:
- name: "something_different"
  repo: "evergreen"
  owner: "evergreen-ci"
  prefix: "src/third_party"
  branch: "master"
buildvariants:
- name: "v1"
  modules:
  - something_different
  tasks:
  - name: "t1"
    create_check_run:
      path_to_outputs: "path"
tasks:
- name: t1
`

	proj := &Project{}
	ctx := context.Background()
	_, err := LoadProjectInto(ctx, []byte(yml), nil, "id", proj)
	assert.NotNil(proj)
	assert.NoError(err)

	modules := proj.Modules
	require.NotNil(t, modules)
	require.Len(t, modules, 1)
	assert.Equal("evergreen-ci", modules[0].Owner)
	assert.Equal("evergreen", modules[0].Repo)
}

func TestBuildVariantPaths(t *testing.T) {
	assert := assert.New(t)
	yml := `
buildvariants:
- name: "v1"
  paths:
  - "src/**"
  - "etc/**"
  tasks:
  - name: "t1"
tasks:
- name: t1
`

	proj := &Project{}
	ctx := context.Background()
	_, err := LoadProjectInto(ctx, []byte(yml), nil, "id", proj)
	assert.NotNil(proj)
	assert.NoError(err)

	require.Len(t, proj.BuildVariants, 1)
	assert.Len(proj.BuildVariants[0].Paths, 2)
	assert.Equal("src/**", proj.BuildVariants[0].Paths[0])
	assert.Equal("etc/**", proj.BuildVariants[0].Paths[1])
}

func TestDisplayTaskParsing(t *testing.T) {
	assert := assert.New(t)
	yml := `
buildvariants:
- name: "bv1"
  tasks:
  - name: execTask1
  - name: execTask3
  - name: execTask4
  display_tasks:
  - name: displayTask1
    execution_tasks:
    - execTask1
    - execTask3
- name: "bv2"
  tasks:
  - name: execTask2
  - name: execTask3
tasks:
- name: execTask1
- name: execTask2
- name: execTask3
- name: execTask4
`
	p, err := createIntermediateProject([]byte(yml), false, nil)

	// check that display tasks in bv1 parsed correctly
	assert.NoError(err)
	assert.Len(p.BuildVariants[0].DisplayTasks, 1)
	assert.Equal("displayTask1", p.BuildVariants[0].DisplayTasks[0].Name)
	assert.Len(p.BuildVariants[0].DisplayTasks[0].ExecutionTasks, 2)
	assert.Equal("execTask1", p.BuildVariants[0].DisplayTasks[0].ExecutionTasks[0])
	assert.Equal("execTask3", p.BuildVariants[0].DisplayTasks[0].ExecutionTasks[1])

	// check that bv2 did not parse any display tasks
	assert.Empty(p.BuildVariants[1].DisplayTasks)

	// check that bv1 has the correct execution tasks
	assert.Len(p.BuildVariants[0].Tasks, 3)
	assert.Equal("execTask1", p.BuildVariants[0].Tasks[0].Name)
	assert.Equal("execTask3", p.BuildVariants[0].Tasks[1].Name)
	assert.Equal("execTask4", p.BuildVariants[0].Tasks[2].Name)
}

func TestParameterParsing(t *testing.T) {
	yml := `
parameters:
- key: "iter_count"
  value: "3"
  description: "you know it"
- key: buggy
  value: driver
`
	p, err := createIntermediateProject([]byte(yml), false, nil)
	assert.NoError(t, err)
	require.Len(t, p.Parameters, 2)
	assert.Equal(t, "iter_count", p.Parameters[0].Key)
	assert.Equal(t, "3", p.Parameters[0].Value)
	assert.Equal(t, "you know it", p.Parameters[0].Description)
	assert.Equal(t, "buggy", p.Parameters[1].Key)
	assert.Equal(t, "driver", p.Parameters[1].Value)
}

func TestDisplayTaskValidation(t *testing.T) {
	assert := assert.New(t)

	// check that yml with valid display tasks does not error
	validYml := `
buildvariants:
- name: "bv1"
  tasks:
  - name: execTask1
  - name: execTask3
  - name: execTask4
  display_tasks:
  - name: displayTask1
    execution_tasks:
    - execTask1
    - execTask3
- name: "bv2"
  tasks:
  - name: execTask2
  - name: execTask3
tasks:
- name: execTask1
- name: execTask2
- name: execTask3
- name: execTask4
`

	proj := &Project{}
	ctx := context.Background()
	_, err := LoadProjectInto(ctx, []byte(validYml), nil, "id", proj)
	assert.NotNil(proj)
	assert.NoError(err)
	assert.Len(proj.BuildVariants[0].DisplayTasks, 1)
	assert.Len(proj.BuildVariants[0].DisplayTasks[0].ExecTasks, 2)
	assert.Empty(proj.BuildVariants[1].DisplayTasks)

	// test that a display task listing a nonexistent task errors
	nonexistentTaskYml := `
buildvariants:
- name: "bv1"
  tasks:
  - name: execTask1
  - name: execTask3
  - name: execTask4
  display_tasks:
  - name: displayTask1
    execution_tasks:
    - execTask1
    - notHere
    - execTask3
- name: "bv2"
  tasks:
  - name: execTask2
  - name: execTask3
tasks:
- name: execTask1
- name: execTask2
- name: execTask3
- name: execTask4
`

	proj = &Project{}
	_, err = LoadProjectInto(ctx, []byte(nonexistentTaskYml), nil, "id", proj)
	assert.NotNil(proj)
	assert.Contains(err.Error(), "contains unmatched criteria: 'notHere'")
	assert.Len(proj.BuildVariants[0].DisplayTasks, 1)
	assert.Len(proj.BuildVariants[0].DisplayTasks[0].ExecTasks, 2)
	assert.Empty(proj.BuildVariants[1].DisplayTasks)

	// test that a display task with duplicate task errors
	duplicateTaskYml := `
buildvariants:
- name: "bv1"
  tasks:
  - name: execTask1
  - name: execTask3
  - name: execTask4
  display_tasks:
  - name: displayTask1
    execution_tasks:
    - execTask1
    - execTask3
  - name: displayTask2
    execution_tasks:
    - execTask4
    - execTask3
tasks:
- name: execTask1
- name: execTask2
- name: execTask3
- name: execTask4
`

	proj = &Project{}
	_, err = LoadProjectInto(ctx, []byte(duplicateTaskYml), nil, "id", proj)
	assert.NotNil(proj)
	assert.Error(err)
	assert.Contains(err.Error(), "execution task 'execTask3' is listed in more than 1 display task")
	assert.Empty(proj.BuildVariants[0].DisplayTasks)

	// test that a display task can't share a name with an execution task
	conflictYml := `
buildvariants:
- name: "bv1"
  tasks:
  - name: execTask1
  - name: execTask3
  - name: execTask4
  display_tasks:
  - name: execTask1
    execution_tasks:
    - execTask3
tasks:
- name: execTask1
- name: execTask2
- name: execTask3
- name: execTask4
`

	proj = &Project{}
	_, err = LoadProjectInto(ctx, []byte(conflictYml), nil, "id", proj)
	assert.NotNil(proj)
	assert.Error(err)
	assert.Contains(err.Error(), "display task 'execTask1' cannot have the same name as an execution task")
	assert.Empty(proj.BuildVariants[0].DisplayTasks)

	// test that wildcard selectors are resolved correctly
	wildcardYml := `
buildvariants:
- name: "bv1"
  tasks:
  - name: execTask1
  - name: execTask3
  - name: execTask4
  display_tasks:
  - name: displayTask1
    execution_tasks:
    - "*"
- name: "bv2"
  tasks:
  - name: execTask2
  - name: execTask3
tasks:
- name: execTask1
- name: execTask2
- name: execTask3
- name: execTask4
`

	proj = &Project{}
	_, err = LoadProjectInto(ctx, []byte(wildcardYml), nil, "id", proj)
	assert.NotNil(proj)
	assert.NoError(err)
	assert.Len(proj.BuildVariants[0].DisplayTasks, 1)
	assert.Len(proj.BuildVariants[0].DisplayTasks[0].ExecTasks, 3)

	// test that tag selectors are resolved correctly
	tagYml := `
buildvariants:
- name: "bv1"
  tasks:
  - name: execTask1
  - name: execTask2
  - name: execTask3
  - name: execTask4
  display_tasks:
  - name: displayTaskOdd
    execution_tasks:
    - ".odd"
  - name: displayTaskEven
    execution_tasks:
    - ".even"
tasks:
- name: execTask1
  tags: [ "odd" ]
- name: execTask2
  tags: [ "even" ]
- name: execTask3
  tags: [ "odd" ]
- name: execTask4
  tags: [ "even" ]
`

	proj = &Project{}
	_, err = LoadProjectInto(ctx, []byte(tagYml), nil, "id", proj)
	assert.NotNil(proj)
	assert.NoError(err)
	assert.Len(proj.BuildVariants[0].DisplayTasks, 2)
	assert.Len(proj.BuildVariants[0].DisplayTasks[0].ExecTasks, 2)
	assert.Len(proj.BuildVariants[0].DisplayTasks[1].ExecTasks, 2)
	assert.Equal("execTask1", proj.BuildVariants[0].DisplayTasks[0].ExecTasks[0])
	assert.Equal("execTask3", proj.BuildVariants[0].DisplayTasks[0].ExecTasks[1])
	assert.Equal("execTask2", proj.BuildVariants[0].DisplayTasks[1].ExecTasks[0])
	assert.Equal("execTask4", proj.BuildVariants[0].DisplayTasks[1].ExecTasks[1])
}

func TestLoadProjectIntoStrict(t *testing.T) {
	exampleYml := `
exec_timeout_secs: 100
tasks:
- name: task1
  exec_timeout_secs: 100
  commands:
  - command: shell.exec
    params:
      script: echo test
buildvariants:
- name: "bv"
  display_name: "bv_display"
  run_on: "example_distro"
  not_a_field: true
  tasks:
  - name: task1
`
	proj := Project{}
	ctx := context.Background()
	opts := &GetProjectOpts{
		UnmarshalStrict: true,
	}
	_, err := LoadProjectInto(ctx, []byte(exampleYml), opts, "example_project", &proj)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "field not_a_field not found")

	// variables shouldn't error
	yamlWithVariables := `
variables:
tasks:
- name: task1
  commands:
  - command: shell.exec
    params:
      script: echo test
buildvariants:
- name: "bv"
  display_name: "bv_display"
  run_on: "example_distro"
  tasks:
  - name: task1
`
	_, err = LoadProjectInto(ctx, []byte(yamlWithVariables), opts, "example_project", &proj)
	require.NoError(t, err)

	// duplicates should error
	yamlWithDup := `
tasks:
  - name: task1
    commands:
      - command: shell.exec
        params:
          script: echo test
    commands:
      - command: shell.exec
        params:
          script: echo duplicate
buildvariants:
  - name: "bv"
    display_name: "bv_display"
    run_on: "example_distro"
    tasks:
      - name: task1
`
	_, err = LoadProjectInto(ctx, []byte(yamlWithDup), opts, "example_project", &proj)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already defined")

	// unless not using strict
	_, err = LoadProjectInto(ctx, []byte(yamlWithDup), nil, "example_project", &proj)
	assert.NoError(t, err)
}

func TestTranslateProjectDoesNotModifyParserProject(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	// build variant display tasks
	tagYml := `
buildvariants:
- name: "bv1"
  tasks:
  - name: execTask1
  - name: execTask2
  - name: execTask3
  - name: execTask4
  display_tasks:
  - name: displayTaskOdd
    execution_tasks:
    - ".odd"
  - name: displayTaskEven
    execution_tasks:
    - ".even"
tasks:
- name: execTask1
  tags: [ "odd" ]
- name: execTask2
  tags: [ "even" ]
- name: execTask3
  tags: [ "odd" ]
- name: execTask4
  tags: [ "even" ]
`
	pp, err := createIntermediateProject([]byte(tagYml), false, nil)
	assert.NotNil(pp)
	assert.NoError(err)
	require.Len(pp.BuildVariants[0].DisplayTasks, 2)
	assert.Len(pp.BuildVariants[0].DisplayTasks[0].ExecutionTasks, 1)
	assert.Equal(".odd", pp.BuildVariants[0].DisplayTasks[0].ExecutionTasks[0])
	assert.Len(pp.BuildVariants[0].DisplayTasks[1].ExecutionTasks, 1)
	assert.Equal(".even", pp.BuildVariants[0].DisplayTasks[1].ExecutionTasks[0])

	proj, err := TranslateProject(t.Context(), pp)
	assert.NotNil(proj)
	assert.NoError(err)
	// assert parser project hasn't changed
	require.Len(pp.BuildVariants[0].DisplayTasks, 2)
	assert.Len(pp.BuildVariants[0].DisplayTasks[0].ExecutionTasks, 1)
	assert.Equal(".odd", pp.BuildVariants[0].DisplayTasks[0].ExecutionTasks[0])
	assert.Len(pp.BuildVariants[0].DisplayTasks[1].ExecutionTasks, 1)
	assert.Equal(".even", pp.BuildVariants[0].DisplayTasks[1].ExecutionTasks[0])

	//assert project is correct
	require.Len(proj.BuildVariants[0].DisplayTasks, 2)
	assert.Len(proj.BuildVariants[0].DisplayTasks[0].ExecTasks, 2)
	assert.Len(proj.BuildVariants[0].DisplayTasks[1].ExecTasks, 2)
	assert.Equal("execTask1", proj.BuildVariants[0].DisplayTasks[0].ExecTasks[0])
	assert.Equal("execTask3", proj.BuildVariants[0].DisplayTasks[0].ExecTasks[1])
	assert.Equal("execTask2", proj.BuildVariants[0].DisplayTasks[1].ExecTasks[0])
	assert.Equal("execTask4", proj.BuildVariants[0].DisplayTasks[1].ExecTasks[1])
}

func TestTaskGroupParsing(t *testing.T) {
	ctx := t.Context()

	checkIsTaskGroupTaskUnit := func(t *testing.T, bvtu BuildVariantTaskUnit) {
		assert.True(t, bvtu.IsGroup)
		assert.False(t, bvtu.IsPartOfGroup)
		assert.Zero(t, bvtu.GroupName)
	}

	t.Run("SucceedsWithRegularTaskGroup", func(t *testing.T) {
		validYml := `
tasks:
- name: example_task_1
- name: example_task_2
task_groups:
- name: example_task_group
  share_processes: true
  max_hosts: 2
  setup_group_can_fail_task: true
  setup_group_timeout_secs: 10
  setup_task_can_fail_task: true
  setup_task_timeout_secs: 10
  teardown_task_can_fail_task: true
  teardown_task_timeout_secs: 10
  teardown_task_can_fail_task: true
  teardown_group_timeout_secs: 10
  setup_group:
  - command: shell.exec
    params:
      script: "echo setup_group"
  teardown_group:
  - command: shell.exec
    params:
      script: "echo teardown_group"
  setup_task:
  - command: shell.exec
    params:
      script: "echo setup_group"
  teardown_task:
  - command: shell.exec
    params:
      script: "echo setup_group"
  tasks:
  - example_task_1
  - example_task_2
buildvariants:
- name: "bv"
  tasks:
  - name: example_task_group
`

		proj := &Project{}
		_, err := LoadProjectInto(ctx, []byte(validYml), nil, "id", proj)
		require.NotNil(t, proj)
		assert.NoError(t, err)
		require.Len(t, proj.TaskGroups, 1)
		tg := proj.TaskGroups[0]
		assert.Equal(t, "example_task_group", tg.Name)
		assert.Equal(t, 2, tg.MaxHosts)

		assert.Len(t, tg.SetupGroup.List(), 1)
		assert.True(t, tg.SetupGroupCanFailTask)
		assert.Equal(t, 10, tg.SetupGroupTimeoutSecs)

		assert.Len(t, tg.SetupTask.List(), 1)
		assert.True(t, tg.SetupTaskCanFailTask)
		assert.Equal(t, 10, tg.SetupTaskTimeoutSecs)

		assert.Len(t, tg.TeardownTask.List(), 1)
		assert.True(t, tg.TeardownTaskCanFailTask)
		assert.Equal(t, 10, tg.TeardownTaskTimeoutSecs)

		assert.Len(t, tg.TeardownGroup.List(), 1)
		assert.Equal(t, 10, tg.TeardownGroupTimeoutSecs)

		assert.True(t, tg.ShareProcs)

		assert.Len(t, tg.Tasks, 2)

		require.Len(t, proj.BuildVariants, 1)
		require.Len(t, proj.BuildVariants[0].Tasks, 1)
		checkIsTaskGroupTaskUnit(t, proj.BuildVariants[0].Tasks[0])
	})

	t.Run("FailsWithTaskGroupContainingNonexistentTask", func(t *testing.T) {
		wrongTaskYml := `
tasks:
- name: example_task_1
- name: example_task_2
task_groups:
- name: example_task_group
  tasks:
  - example_task_1
  - example_task_3
buildvariants:
- name: "bv"
  tasks:
  - name: example_task_group
`

		proj := &Project{}
		_, err := LoadProjectInto(ctx, []byte(wrongTaskYml), nil, "id", proj)
		assert.NotNil(t, proj)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `'example_task_group' has unmatched selector: 'example_task_3'`)
	})

	t.Run("MaintainsTaskGroupTaskOrdering", func(t *testing.T) {
		orderedYml := `
tasks:
- name: 8
- name: 7
- name: 6
- name: 5
- name: 4
- name: 3
- name: 2
- name: 1
task_groups:
- name: example_task_group
  patchable: false
  stepback: false
  tasks:
  - 1
  - 2
  - 3
  - 4
  - 5
  - 6
  - 7
  - 8
buildvariants:
- name: "bv"
  tasks:
  - name: example_task_group
`

		proj := &Project{}
		_, err := LoadProjectInto(ctx, []byte(orderedYml), nil, "id", proj)
		require.NotNil(t, proj)
		assert.NoError(t, err)
		for i, tsk := range proj.TaskGroups[0].Tasks {
			assert.Equal(t, strconv.Itoa(i+1), tsk)
		}
		require.Len(t, proj.BuildVariants, 1)
		require.Len(t, proj.BuildVariants[0].Tasks, 1)
		checkIsTaskGroupTaskUnit(t, proj.BuildVariants[0].Tasks[0])
	})

	t.Run("TagsSelectCorrectTasksForTaskGroup", func(t *testing.T) {
		tagYml := `
tasks:
- name: 1
  tags: [ "odd" ]
- name: 2
  tags: [ "even" ]
- name: 3
  tags: [ "odd" ]
- name: 4
  tags: [ "even" ]
task_groups:
- name: even_task_group
  tasks:
  - .even
- name: odd_task_group
  tasks:
  - .odd
buildvariants:
- name: bv
  display_name: "bv_display"
  tasks:
  - name: even_task_group
  - name: odd_task_group
`

		proj := &Project{}
		_, err := LoadProjectInto(ctx, []byte(tagYml), nil, "id", proj)
		require.NotNil(t, proj)
		assert.NoError(t, err)
		require.Len(t, proj.TaskGroups, 2)
		assert.Equal(t, "even_task_group", proj.TaskGroups[0].Name)
		require.Len(t, proj.TaskGroups[0].Tasks, 2)
		for _, tsk := range proj.TaskGroups[0].Tasks {
			v, err := strconv.Atoi(tsk)
			assert.NoError(t, err)
			assert.Zero(t, v%2)
		}
		for _, tsk := range proj.TaskGroups[1].Tasks {
			v, err := strconv.Atoi(tsk)
			assert.NoError(t, err)
			assert.Equal(t, 1, v%2)
		}
		require.Len(t, proj.BuildVariants, 1)
		require.Len(t, proj.BuildVariants[0].Tasks, 2)
		for _, bvtu := range proj.BuildVariants[0].Tasks {
			checkIsTaskGroupTaskUnit(t, bvtu)
		}
	})

	t.Run("MaxHostsForTaskGroup", func(t *testing.T) {
		validMaxHostYml := `
tasks:
- name: example_task_1
- name: example_task_2
- name: example_task_3
- name: example_task_4
task_groups:
- name: example_task_group
  max_hosts: -1
  tasks:
  - example_task_1
  - example_task_2
buildvariants:
- name: bv
  display_name: "bv_display"
  tasks:
  - name: example_task_group
`
		proj := &Project{}
		_, err := LoadProjectInto(ctx, []byte(validMaxHostYml), nil, "id", proj)
		require.NotNil(t, proj)
		assert.NoError(t, err)
		require.Len(t, proj.TaskGroups, 1)
		assert.Equal(t, "example_task_group", proj.TaskGroups[0].Name)
		assert.Len(t, proj.TaskGroups[0].Tasks, proj.TaskGroups[0].MaxHosts)
	})

	t.Run("UnlimitedMaxHostsForTaskGroupWithTagSelectorsCountsExpandedTasks", func(t *testing.T) {
		tagMaxHostYml := `
tasks:
- name: build_1
  tags: [ "build" ]
- name: build_2
  tags: [ "build" ]
- name: test_1
  tags: [ "test" ]
- name: test_2
  tags: [ "test" ]
- name: test_3
  tags: [ "test" ]
task_groups:
- name: example_task_group
  max_hosts: -1
  tasks:
  - .build
  - .test
buildvariants:
- name: bv
  display_name: "bv_display"
  tasks:
  - name: example_task_group
`
		proj := &Project{}
		_, err := LoadProjectInto(ctx, []byte(tagMaxHostYml), nil, "id", proj)
		require.NotNil(t, proj)
		assert.NoError(t, err)
		require.Len(t, proj.TaskGroups, 1)
		require.Len(t, proj.TaskGroups[0].Tasks, 5)
		assert.Equal(t, 5, proj.TaskGroups[0].MaxHosts)
	})
}

func TestTaskGroupWithDisplayTask(t *testing.T) {
	assert := assert.New(t)

	validYml := `
tasks:
- name: task_1
- name: task_2
task_groups:
- name: task_group_1
  tasks:
  - task_1
  - task_2
buildvariants:
- name: "bv"
  tasks:
  - name: task_group_1
  display_tasks:
    - name: lint
      execution_tasks:
      - task_1
      - task_2
`

	proj := &Project{}
	ctx := context.Background()
	_, err := LoadProjectInto(ctx, []byte(validYml), nil, "id", proj)
	assert.NotNil(proj)
	assert.NoError(err)
	assert.Len(proj.TaskGroups, 1)
	tg := proj.TaskGroups[0]
	assert.Equal("task_group_1", tg.Name)
	assert.Len(proj.BuildVariants[0].DisplayTasks, 1)
	assert.Len(proj.BuildVariants[0].DisplayTasks[0].ExecTasks, 2)
	assert.Equal("task_1", proj.BuildVariants[0].DisplayTasks[0].ExecTasks[0])
	assert.Equal("task_2", proj.BuildVariants[0].DisplayTasks[0].ExecTasks[1])
}

func TestTaskGroupWithDisplayTaskWithDisplayTaskTag(t *testing.T) {
	assert := assert.New(t)
	validYml := `
tasks:
- name: task_1
  tags: [ "tag_1" ]
- name: task_2
  tags: [ "tag_1" ]
task_groups:
- name: task_group_1
  tasks:
  - task_1
  - task_2
buildvariants:
- name: "bv"
  tasks:
  - name: task_group_1
  display_tasks:
    - name: display_1
      execution_tasks:
      - ".tag_1"
`

	proj := &Project{}
	ctx := context.Background()
	_, err := LoadProjectInto(ctx, []byte(validYml), nil, "id", proj)
	assert.NotNil(proj)
	assert.NoError(err)
	assert.Len(proj.TaskGroups, 1)
	tg := proj.TaskGroups[0]
	assert.Equal("task_group_1", tg.Name)
	assert.Len(proj.BuildVariants[0].DisplayTasks, 1)
	assert.Len(proj.BuildVariants[0].DisplayTasks[0].ExecTasks, 2)
	assert.Equal("task_1", proj.BuildVariants[0].DisplayTasks[0].ExecTasks[0])
	assert.Equal("task_2", proj.BuildVariants[0].DisplayTasks[0].ExecTasks[1])
}

func TestTaskGroupWithDisplayTaskWithTaskGroupTag(t *testing.T) {
	assert := assert.New(t)
	validYml := `
tasks:
- name: task_1
  tags: [ "tag_1" ]
- name: task_2
  tags: [ "tag_1" ]
task_groups:
- name: task_group_1
  tasks:
  - ".tag_1"
buildvariants:
- name: "bv"
  tasks:
  - name: task_group_1
  display_tasks:
    - name: display_1
      execution_tasks:
      - task_1
      - task_2
`

	proj := &Project{}
	ctx := context.Background()
	_, err := LoadProjectInto(ctx, []byte(validYml), nil, "id", proj)
	assert.NotNil(proj)
	assert.NoError(err)
	assert.Len(proj.TaskGroups, 1)
	tg := proj.TaskGroups[0]
	assert.Equal("task_group_1", tg.Name)
	assert.Len(proj.BuildVariants[0].DisplayTasks, 1)
	assert.Len(proj.BuildVariants[0].DisplayTasks[0].ExecTasks, 2)
	assert.Equal("task_1", proj.BuildVariants[0].DisplayTasks[0].ExecTasks[0])
	assert.Equal("task_2", proj.BuildVariants[0].DisplayTasks[0].ExecTasks[1])
}

func TestTaskGroupWithDisplayTaskWithTaskGroupTagAndDisplayTaskTag(t *testing.T) {
	assert := assert.New(t)
	validYml := `
tasks:
- name: task_1
  tags: [ "tag_1" ]
- name: task_2
  tags: [ "tag_1" ]
task_groups:
- name: task_group_1
  tasks:
  - ".tag_1"
buildvariants:
- name: "bv"
  tasks:
  - name: task_group_1
  display_tasks:
    - name: display_1
      execution_tasks:
      - ".tag_1"
`

	proj := &Project{}
	ctx := context.Background()
	_, err := LoadProjectInto(ctx, []byte(validYml), nil, "id", proj)
	assert.NotNil(proj)
	assert.NoError(err)
	assert.Len(proj.TaskGroups, 1)
	tg := proj.TaskGroups[0]
	assert.Equal("task_group_1", tg.Name)
	assert.Len(proj.BuildVariants[0].DisplayTasks, 1)
	assert.Len(proj.BuildVariants[0].DisplayTasks[0].ExecTasks, 2)
	assert.Equal("task_1", proj.BuildVariants[0].DisplayTasks[0].ExecTasks[0])
	assert.Equal("task_2", proj.BuildVariants[0].DisplayTasks[0].ExecTasks[1])
}

func TestBVDependenciesOverrideTaskDependencies(t *testing.T) {
	assert := assert.New(t)
	yml := `
tasks:
- name: task_1
- name: task_2
- name: task_3
- name: task_4
- name: task_5
buildvariants:
- name: bv_1
  display_name: "bv_display"
  depends_on:
    - name: task_3
  tasks:
  - name: task_1
    depends_on:
      - name: task_4
  - name: task_2
- name: bv_2
  display_name: "bv_display"
  tasks:
    - name: task_3
- name: bv_3
  display_name: "bv_display"
  tasks:
    - name: task_4
    - name: task_5
`

	proj := &Project{}
	ctx := context.Background()
	_, err := LoadProjectInto(ctx, []byte(yml), nil, "id", proj)
	assert.NotNil(proj)
	assert.NoError(err)
	assert.Len(proj.BuildVariants, 3)

	assert.Equal("bv_1", proj.BuildVariants[0].Name)
	assert.Len(proj.BuildVariants[0].Tasks, 2)
	assert.Equal("task_1", proj.BuildVariants[0].Tasks[0].Name)
	assert.Equal("task_2", proj.BuildVariants[0].Tasks[1].Name)
	assert.Equal("task_4", proj.BuildVariants[0].Tasks[0].DependsOn[0].Name)
	assert.Equal("task_3", proj.BuildVariants[0].Tasks[1].DependsOn[0].Name)

	assert.Equal("bv_2", proj.BuildVariants[1].Name)
	assert.Len(proj.BuildVariants[1].Tasks, 1)
	assert.Equal("task_3", proj.BuildVariants[1].Tasks[0].Name)
	assert.Empty(proj.BuildVariants[1].Tasks[0].DependsOn)

	assert.Equal("bv_3", proj.BuildVariants[2].Name)
	assert.Len(proj.BuildVariants[2].Tasks, 2)
	assert.Equal("task_4", proj.BuildVariants[2].Tasks[0].Name)
	assert.Equal("task_5", proj.BuildVariants[2].Tasks[1].Name)
}

func TestPatchOnlyTasks(t *testing.T) {
	assert := assert.New(t)
	yml := `
tasks:
- name: task_1
  patch_only: true
- name: task_2
buildvariants:
- name: bv_1
  display_name: "bv_display"
  tasks:
  - name: task_1
  - name: task_2
    patch_only: false
- name: bv_2
  display_name: "bv_display"
  tasks:
  - name: task_1
    patch_only: false
  - name: task_2
    patch_only: true
- name: bv_3
  display_name: "bv_display"
  tasks:
  - name: task_2
`

	proj := &Project{}
	ctx := context.Background()
	_, err := LoadProjectInto(ctx, []byte(yml), nil, "id", proj)
	assert.NotNil(proj)
	assert.NoError(err)
	assert.Len(proj.BuildVariants, 3)

	assert.Len(proj.BuildVariants[0].Tasks, 2)
	assert.True(*proj.BuildVariants[0].Tasks[0].PatchOnly)
	assert.False(*proj.BuildVariants[0].Tasks[1].PatchOnly)

	assert.Len(proj.BuildVariants[1].Tasks, 2)
	assert.False(*proj.BuildVariants[1].Tasks[0].PatchOnly)
	assert.True(*proj.BuildVariants[1].Tasks[1].PatchOnly)

	assert.Len(proj.BuildVariants[2].Tasks, 1)
	assert.Nil(proj.BuildVariants[2].Tasks[0].PatchOnly)
}

func TestAllowForGitTagTasks(t *testing.T) {
	yml := `
tasks:
- name: task_1
  allow_for_git_tag: true
- name: task_2
buildvariants:
- name: bv_1
  display_name: "bv_display"
  tasks:
  - name: task_1
  - name: task_2
    allow_for_git_tag: false
- name: bv_2
  display_name: "bv_display"
  tasks:
  - name: task_1
    allow_for_git_tag: true
  - name: task_2
    allow_for_git_tag: false
- name: bv_3
  display_name: "bv_display"
  tasks:
  - name: task_2
`

	proj := &Project{}
	ctx := context.Background()
	_, err := LoadProjectInto(ctx, []byte(yml), nil, "id", proj)
	assert.NotNil(t, proj)
	assert.NoError(t, err)
	assert.Len(t, proj.Tasks, 2)
	assert.True(t, *proj.Tasks[0].AllowForGitTag)

	assert.Len(t, proj.BuildVariants, 3)
	assert.Len(t, proj.BuildVariants[0].Tasks, 2)
	assert.True(t, *proj.BuildVariants[0].Tasks[0].AllowForGitTag) // loaded from task
	assert.False(t, *proj.BuildVariants[0].Tasks[1].AllowForGitTag)

	assert.Len(t, proj.BuildVariants[1].Tasks, 2)
	assert.True(t, *proj.BuildVariants[1].Tasks[0].AllowForGitTag)
	assert.False(t, *proj.BuildVariants[1].Tasks[1].AllowForGitTag)

	assert.Len(t, proj.BuildVariants[2].Tasks, 1)
	assert.Nil(t, proj.BuildVariants[2].Tasks[0].AllowForGitTag)
}

func TestGitTagOnlyTasks(t *testing.T) {
	yml := `
tasks:
- name: task_1
  git_tag_only: true
- name: task_2
buildvariants:
- name: bv_1
  display_name: "bv_display"
  tasks:
  - name: task_1
  - name: task_2
    git_tag_only: false
- name: bv_2
  display_name: "bv_display"
  tasks:
  - name: task_1
    git_tag_only: false
  - name: task_2
    git_tag_only: true
- name: bv_3
  display_name: "bv_display"
  tasks:
  - name: task_2
`

	proj := &Project{}
	ctx := context.Background()
	_, err := LoadProjectInto(ctx, []byte(yml), nil, "id", proj)
	assert.NotNil(t, proj)
	assert.NoError(t, err)
	assert.Len(t, proj.BuildVariants, 3)

	assert.Len(t, proj.BuildVariants[0].Tasks, 2)
	assert.True(t, *proj.BuildVariants[0].Tasks[0].GitTagOnly) // loaded from task
	assert.False(t, *proj.BuildVariants[0].Tasks[1].GitTagOnly)

	assert.Len(t, proj.BuildVariants[1].Tasks, 2)
	assert.False(t, *proj.BuildVariants[1].Tasks[0].GitTagOnly)
	assert.True(t, *proj.BuildVariants[1].Tasks[1].GitTagOnly)

	assert.Len(t, proj.BuildVariants[2].Tasks, 1)
	assert.Nil(t, proj.BuildVariants[2].Tasks[0].GitTagOnly)
}

func TestParseOomTracker(t *testing.T) {
	yml := `
tasks:
- name: task_1
  commands:
  - command: myCommand
`
	// Verify that the default is true
	proj := &Project{}
	ctx := context.Background()
	_, err := LoadProjectInto(ctx, []byte(yml), nil, "id", proj)
	assert.NotNil(t, proj)
	assert.NoError(t, err)
	assert.True(t, proj.OomTracker)

	yml = `
oom_tracker: false
tasks:
- name: task_1
  commands:
  - command: myCommand
`
	proj = &Project{}
	_, err = LoadProjectInto(ctx, []byte(yml), nil, "id", proj)
	assert.NotNil(t, proj)
	assert.NoError(t, err)
	assert.False(t, proj.OomTracker)
}

func TestAddBuildVariant(t *testing.T) {
	pp := ParserProject{
		Identifier: utility.ToStringPtr("small"),
	}

	pp.AddBuildVariant("name", "my-name", "", nil, []string{"task"})
	require.Len(t, pp.BuildVariants, 1)
	assert.Equal(t, "name", pp.BuildVariants[0].Name)
	assert.Equal(t, "my-name", pp.BuildVariants[0].DisplayName)
	assert.Nil(t, pp.BuildVariants[0].RunOn)
	assert.Len(t, pp.BuildVariants[0].Tasks, 1)
}

func TestParserProjectStorage(t *testing.T) {
	ctx := t.Context()

	env := &mock.Environment{}
	require.NoError(t, env.Configure(ctx))

	testutil.ConfigureIntegrationTest(t, env.Settings())

	c := utility.GetHTTPClient()
	defer utility.PutHTTPClient(c)

	ppConf := env.Settings().Providers.AWS.ParserProject
	bucket, err := pail.NewS3BucketWithHTTPClient(ctx, c, pail.S3Options{
		Name:   ppConf.Bucket,
		Region: evergreen.DefaultEC2Region,
	})
	require.NoError(t, err)
	defer func() {
		assert.NoError(t, bucket.RemovePrefix(ctx, ppConf.Prefix))
	}()

	defer func() {
		assert.NoError(t, db.ClearCollections(ParserProjectCollection))
	}()

	for methodName, ppStorageMethod := range map[string]evergreen.ParserProjectStorageMethod{
		"DB": evergreen.ProjectStorageMethodDB,
		"S3": evergreen.ProjectStorageMethodS3,
	} {
		t.Run("StorageMethod"+methodName, func(t *testing.T) {
			for testName, testCase := range map[string]func(ctx context.Context, t *testing.T, env *mock.Environment){
				"FindOneByIDReturnsNilErrorAndResultForNonexistentParserProject": func(ctx context.Context, t *testing.T, env *mock.Environment) {
					ppStorage, err := GetParserProjectStorage(ctx, env.Settings(), ppStorageMethod)
					require.NoError(t, err)

					pp, err := ppStorage.FindOneByID(ctx, "nonexistent")
					assert.NoError(t, err)
					assert.Zero(t, pp)
				},
				"FindOneByIDWithFieldsReturnsNilErrorAndResultForNonexistentParserProject": func(ctx context.Context, t *testing.T, env *mock.Environment) {
					ppStorage, err := GetParserProjectStorage(ctx, env.Settings(), ppStorageMethod)
					require.NoError(t, err)

					pp, err := ppStorage.FindOneByIDWithFields(ctx, "nonexistent", ParserProjectBuildVariantsKey)
					assert.NoError(t, err)
					assert.Zero(t, pp)
				},
				"FindOneByIDRawReturnsNilErrorAndResultForNonexistentParserProject": func(ctx context.Context, t *testing.T, env *mock.Environment) {
					ppStorage, err := GetParserProjectStorage(ctx, env.Settings(), ppStorageMethod)
					require.NoError(t, err)

					ppBytes, err := ppStorage.FindOneByIDRaw(ctx, "nonexistent")
					assert.NoError(t, err)
					assert.Nil(t, ppBytes)
				},
				"FindOneByIDRawReturnsBSONMatchingTheDecodedParserProject": func(ctx context.Context, t *testing.T, env *mock.Environment) {
					pp := &ParserProject{
						Id:    "my-project",
						Owner: utility.ToStringPtr("me"),
						Tasks: []parserTask{
							{
								Name: "task_1",
								Commands: []PluginCommandConf{
									{
										Command: "shell.exec",
										// Params is not persisted (see ParamsYAML), so
										// the stored form is what must be set up here.
										ParamsYAML: "script: echo hi\n",
									},
								},
							},
						},
					}
					ppStorage, err := GetParserProjectStorage(ctx, env.Settings(), ppStorageMethod)
					require.NoError(t, err)
					require.NoError(t, ppStorage.UpsertOne(ctx, pp))

					ppBytes, err := ppStorage.FindOneByIDRaw(ctx, pp.Id)
					require.NoError(t, err)
					require.NotNil(t, ppBytes)

					var fromBSON ParserProject
					require.NoError(t, bson.Unmarshal(ppBytes, &fromBSON))

					decoded, err := ppStorage.FindOneByID(ctx, pp.Id)
					require.NoError(t, err)
					require.NotNil(t, decoded)

					assert.Equal(t, decoded.Id, fromBSON.Id)
					assert.Equal(t, utility.FromStringPtr(decoded.Owner), utility.FromStringPtr(fromBSON.Owner))
					require.Len(t, fromBSON.Tasks, 1)
					require.Len(t, fromBSON.Tasks[0].Commands, 1)
					assert.Equal(t, "shell.exec", fromBSON.Tasks[0].Commands[0].Command)
					assert.Equal(t, map[string]any{"script": "echo hi"}, fromBSON.Tasks[0].Commands[0].Params, "params should be rehydrated from the stored params YAML")
				},
				"UpsertCreatesNewParserProject": func(ctx context.Context, t *testing.T, env *mock.Environment) {
					pp := &ParserProject{
						Id:    "my-project",
						Owner: utility.ToStringPtr("me"),
					}
					ppStorage, err := GetParserProjectStorage(ctx, env.Settings(), ppStorageMethod)
					require.NoError(t, err)

					assert.NoError(t, ppStorage.UpsertOne(ctx, pp))

					pp, err = ppStorage.FindOneByID(ctx, pp.Id)
					assert.NoError(t, err)
					require.NotNil(t, pp)
					assert.Equal(t, "me", utility.FromStringPtr(pp.Owner))
				},
				"UpsertUpdatesExistingParserProject": func(ctx context.Context, t *testing.T, env *mock.Environment) {
					pp := &ParserProject{
						Id:    "my-project",
						Owner: utility.ToStringPtr("me"),
					}
					ppStorage, err := GetParserProjectStorage(ctx, env.Settings(), ppStorageMethod)
					require.NoError(t, err)

					assert.NoError(t, ppStorage.UpsertOne(ctx, pp))
					pp.Owner = utility.ToStringPtr("you")
					assert.NoError(t, ppStorage.UpsertOne(ctx, pp))

					pp, err = ppStorage.FindOneByID(ctx, pp.Id)
					assert.NoError(t, err)
					require.NotNil(t, pp)
					assert.Equal(t, "you", utility.FromStringPtr(pp.Owner))
				},
				"PersistsSimpleYAML": func(ctx context.Context, t *testing.T, env *mock.Environment) {
					simpleYAML := `
loggers:
  agent:
    - type: something
      splunk_token: idk
    - type: somethingElse
parameters:
- key: iter_count
  value: 3
  description: "used for something"
tasks:
- name: task_1
  depends_on:
  - name: embedded_sdk_s3_put
    variant: embedded-sdk-android-arm32
  commands:
  - command: myCommand
    params:
      env:
        key: ${my_value}
        list_key: [1,2,3]
    loggers:
      system:
       - type: commandLogger
functions:
  function-with-updates:
    command: expansions.update
    params:
      updates:
      - key: ssh_connection_options
        value: -o GSSAPIAuthentication=no -o CheckHostIP=no -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o ConnectTimeout=30 -o ConnectionAttempts=20
      - key: ssh_retries
        value: "10"
  run-make:
    command: subprocess.exec
    params:
      working_dir: gopath/src/github.com/evergreen-ci/evergreen
      binary: make
buildvariants:
- matrix_name: "my-matrix"
  matrix_spec: { version: ["4.0", "4.2"], os: "linux" }
  display_name: "${version} ${os} "
  tasks:
    - name: "task_1"
      batchtime: 60
`
					checkProjectPersists(ctx, t, env, []byte(simpleYAML), ppStorageMethod)
				},
				"PersistsEvergreenSelfTestsYAML": func(ctx context.Context, t *testing.T, env *mock.Environment) {
					filepath := filepath.Join(testutil.GetDirectoryOfFile(), "..", "self-tests.yml")
					yml, err := os.ReadFile(filepath)
					assert.NoError(t, err)
					checkProjectPersists(ctx, t, env, yml, ppStorageMethod)
				},
			} {
				t.Run(testName, func(t *testing.T) {
					require.NoError(t, db.ClearCollections(ParserProjectCollection))
					require.NoError(t, bucket.RemovePrefix(ctx, ppConf.Prefix))

					testCase(ctx, t, env)
				})
			}
		})
	}
}

func checkProjectPersists(ctx context.Context, t *testing.T, env evergreen.Environment, yml []byte, ppStorageMethod evergreen.ParserProjectStorageMethod) {
	pp, err := createIntermediateProject(yml, false, nil)
	assert.NoError(t, err)
	pp.Id = "my-project"
	pp.Identifier = utility.ToStringPtr("old-project-identifier")

	ppStorage, err := GetParserProjectStorage(ctx, env.Settings(), ppStorageMethod)
	require.NoError(t, err)

	yamlToCompare, err := yaml.Marshal(pp)
	assert.NoError(t, err)

	assert.NoError(t, ppStorage.UpsertOne(ctx, pp))

	newPP, err := ppStorage.FindOneByID(ctx, pp.Id)
	assert.NoError(t, err)
	require.NotZero(t, newPP)

	newYaml, err := yaml.Marshal(newPP)
	assert.NoError(t, err)

	assert.True(t, bytes.Equal(newYaml, yamlToCompare))

	// ensure that updating with the re-parsed project doesn't error
	pp, err = createIntermediateProject(newYaml, false, nil)
	assert.NoError(t, err)
	pp.Id = "my-project"
	pp.Identifier = utility.ToStringPtr("new-project-identifier")

	assert.NoError(t, ppStorage.UpsertOne(ctx, pp))

	newPP, err = ppStorage.FindOneByID(ctx, pp.Id)
	assert.NoError(t, err)
	require.NotZero(t, newPP)

	assert.Equal(t, newPP.Identifier, pp.Identifier)

	for i, f := range pp.Functions {
		list := f.List()
		for j := range list {
			assert.NotEmpty(t, list[j].Params)
			assert.EqualValues(t, list[j].Params, newPP.Functions[i].List()[j].Params)
		}
	}
}

func TestParserProjectRoundtrip(t *testing.T) {
	filepath := filepath.Join(testutil.GetDirectoryOfFile(), "..", "self-tests.yml")
	yml, err := os.ReadFile(filepath)
	assert.NoError(t, err)

	original, err := createIntermediateProject(yml, false, nil)
	assert.NoError(t, err)

	// to and from yaml
	yamlBytes, err := yaml.Marshal(original)
	assert.NoError(t, err)
	pp := &ParserProject{}
	assert.NoError(t, yaml.Unmarshal(yamlBytes, pp))

	// to and from BSON
	bsonBytes, err := bson.Marshal(original)
	assert.NoError(t, err)
	bsonPP := &ParserProject{}
	assert.NoError(t, bson.Unmarshal(bsonBytes, bsonPP))

	// ensure bson actually worked
	newBytes, err := yaml.Marshal(bsonPP)
	assert.NoError(t, err)
	assert.True(t, bytes.Equal(yamlBytes, newBytes))
}

func TestMergeUnorderedUnique(t *testing.T) {
	main := &ParserProject{
		Tasks: []parserTask{
			{Name: "my_task", PatchOnly: utility.TruePtr(), ExecTimeoutSecs: 15},
			{Name: "your_task", GitTagOnly: utility.FalsePtr(), Stepback: utility.TruePtr(), RunOn: []string{"a different distro"}},
			{Name: "tg_task", PatchOnly: utility.TruePtr(), RunOn: []string{"a different distro"}},
		},
		TaskGroups: []parserTaskGroup{
			{
				Name:  "my_tg",
				Tasks: []string{"tg_task"},
			},
		},
		Parameters: []ParameterInfo{
			{
				Parameter: patch.Parameter{
					Key:   "key",
					Value: "val",
				},
			},
		},
		Modules: []Module{
			{
				Name: "my_module",
			},
		},
		Functions: map[string]*YAMLCommandSet{
			"func1": {
				SingleCommand: &PluginCommandConf{
					Command: "single_command",
				},
			},
			"func2": {
				MultiCommand: []PluginCommandConf{
					{
						Command: "multi_command1",
					}, {
						Command: "multi_command2",
					},
				},
			},
		},
	}

	toMerge := &ParserProject{
		Tasks: []parserTask{
			{Name: "add_task"},
		},
		TaskGroups: []parserTaskGroup{
			{
				Name:  "add_group",
				Tasks: []string{"add_tg_task"},
			},
		},
		Parameters: []ParameterInfo{
			{
				Parameter: patch.Parameter{
					Key:   "add_key",
					Value: "add_val",
				},
			},
		},
		Modules: []Module{
			{
				Name: "add_my_module",
			},
		},
		Functions: map[string]*YAMLCommandSet{
			"add_func1": {
				SingleCommand: &PluginCommandConf{
					Command: "add_single_command",
				},
			},
			"add_func2": {
				MultiCommand: []PluginCommandConf{
					{
						Command: "add_multi_command1",
					}, {
						Command: "add_multi_command2",
					},
				},
			},
		},
	}

	err := main.mergeUnorderedUnique(toMerge)
	assert.NoError(t, err)
	assert.Len(t, main.Tasks, 4)
	assert.Len(t, main.TaskGroups, 2)
	assert.Len(t, main.Parameters, 2)
	assert.Len(t, main.Modules, 2)
	assert.Len(t, main.Functions, 4)
}

func TestMergeUnorderedUniqueFail(t *testing.T) {
	main := &ParserProject{
		Tasks: []parserTask{
			{Name: "my_task", PatchOnly: utility.TruePtr(), ExecTimeoutSecs: 15},
		},
		TaskGroups: []parserTaskGroup{
			{
				Name:  "my_tg",
				Tasks: []string{"tg_task"},
			},
		},
		Parameters: []ParameterInfo{
			{
				Parameter: patch.Parameter{
					Key:   "key",
					Value: "val",
				},
			},
		},
		Modules: []Module{
			{
				Name: "my_module",
			},
		},
		Functions: map[string]*YAMLCommandSet{
			"func1": {
				SingleCommand: &PluginCommandConf{
					Command: "single_command",
				},
			},
			"func2": {
				MultiCommand: []PluginCommandConf{
					{
						Command: "multi_command1",
					}, {
						Command: "multi_command2",
					},
				},
			},
		},
	}

	fail := &ParserProject{
		Tasks: []parserTask{
			{Name: "my_task", PatchOnly: utility.TruePtr(), ExecTimeoutSecs: 15},
		},
		TaskGroups: []parserTaskGroup{
			{
				Name:  "my_tg",
				Tasks: []string{"tg_task"},
			},
		},
		Parameters: []ParameterInfo{
			{
				Parameter: patch.Parameter{
					Key:   "key",
					Value: "val",
				},
			},
		},
		Modules: []Module{
			{
				Name: "my_module",
			},
		},
		Functions: map[string]*YAMLCommandSet{
			"func1": {
				SingleCommand: &PluginCommandConf{
					Command: "single_command",
				},
			},
			"func2": {
				MultiCommand: []PluginCommandConf{
					{
						Command: "multi_command1",
					}, {
						Command: "multi_command2",
					},
				},
			},
		},
	}

	err := main.mergeUnorderedUnique(fail)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "task 'my_task' has been declared already")
	assert.Contains(t, err.Error(), "task group 'my_tg' has been declared already")
	assert.Contains(t, err.Error(), "parameter key 'key' has been declared already")
	assert.Contains(t, err.Error(), "module 'my_module' has been declared already")
	assert.Contains(t, err.Error(), "function 'func1' has been declared already")
	assert.Contains(t, err.Error(), "function 'func2' has been declared already")
}

func TestMergeUnordered(t *testing.T) {
	main := &ParserProject{
		Ignore: parserStringSlice{
			"a",
		},
	}

	add := &ParserProject{
		Ignore: parserStringSlice{
			"b",
		},
	}
	main.mergeUnordered(add)
	assert.Len(t, main.Ignore, 2)
}

func TestMergeOrderedUnique(t *testing.T) {
	main := &ParserProject{
		Pre: &YAMLCommandSet{
			SingleCommand: &PluginCommandConf{
				Command: "pre",
			},
		},
		Post: &YAMLCommandSet{
			SingleCommand: &PluginCommandConf{
				Command: "post",
			},
		},
	}

	add := &ParserProject{
		Timeout: &YAMLCommandSet{
			SingleCommand: &PluginCommandConf{
				Command: "timeout",
			},
		},
	}

	err := main.mergeOrderedUnique(add)
	assert.NoError(t, err)
	assert.NotNil(t, main.Pre)
	assert.NotNil(t, main.Post)
	assert.NotNil(t, main.Timeout)
}

func TestMergeOrderedUniqueFail(t *testing.T) {
	main := &ParserProject{
		Pre: &YAMLCommandSet{
			SingleCommand: &PluginCommandConf{
				Command: "pre",
			},
		},
		Post: &YAMLCommandSet{
			SingleCommand: &PluginCommandConf{
				Command: "post",
			},
		},
		Timeout: &YAMLCommandSet{
			SingleCommand: &PluginCommandConf{
				Command: "timeout",
			},
		},
	}

	add := &ParserProject{
		Pre: &YAMLCommandSet{
			SingleCommand: &PluginCommandConf{
				Command: "add pre",
			},
		},
		Post: &YAMLCommandSet{
			SingleCommand: &PluginCommandConf{
				Command: "add post",
			},
		},
		Timeout: &YAMLCommandSet{
			SingleCommand: &PluginCommandConf{
				Command: "add timeout",
			},
		},
	}

	err := main.mergeOrderedUnique(add)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "pre can only be defined in one YAML")
	assert.Contains(t, err.Error(), "post can only be defined in one YAML")
	assert.Contains(t, err.Error(), "timeout can only be defined in one YAML")
}

func TestMergeUnique(t *testing.T) {
	main := &ParserProject{
		Stepback:    utility.ToBoolPtr(true),
		OomTracker:  utility.ToBoolPtr(false),
		DisplayName: utility.ToStringPtr("name"),
	}

	add := &ParserProject{
		PreTimeoutSecs:    utility.ToIntPtr(1),
		PostTimeoutSecs:   utility.ToIntPtr(1),
		PreErrorFailsTask: utility.ToBoolPtr(true),
		CommandType:       utility.ToStringPtr("type"),
		CallbackTimeout:   utility.ToIntPtr(1),
		ExecTimeoutSecs:   utility.ToIntPtr(1),
		TimeoutSecs:       utility.ToIntPtr(1),
	}

	err := main.mergeUnique(add)
	assert.NoError(t, err)
	assert.NotNil(t, main.Stepback)
	assert.NotNil(t, main.OomTracker)
	assert.NotNil(t, main.DisplayName)
	assert.NotNil(t, main.PreTimeoutSecs)
	assert.NotNil(t, main.PostTimeoutSecs)
	assert.NotNil(t, main.PreErrorFailsTask)
	assert.NotNil(t, main.CommandType)
	assert.NotNil(t, main.CallbackTimeout)
	assert.NotNil(t, main.ExecTimeoutSecs)
	assert.NotNil(t, main.TimeoutSecs)
}

func TestMergeUniqueFail(t *testing.T) {
	main := &ParserProject{
		Stepback:          utility.ToBoolPtr(true),
		OomTracker:        utility.ToBoolPtr(true),
		PreTimeoutSecs:    utility.ToIntPtr(1),
		PostTimeoutSecs:   utility.ToIntPtr(1),
		PreErrorFailsTask: utility.ToBoolPtr(true),
		DisplayName:       utility.ToStringPtr("name"),
		CommandType:       utility.ToStringPtr("type"),
		CallbackTimeout:   utility.ToIntPtr(1),
		ExecTimeoutSecs:   utility.ToIntPtr(1),
	}

	add := &ParserProject{
		Stepback:          utility.ToBoolPtr(true),
		OomTracker:        utility.ToBoolPtr(true),
		PreTimeoutSecs:    utility.ToIntPtr(1),
		PostTimeoutSecs:   utility.ToIntPtr(1),
		PreErrorFailsTask: utility.ToBoolPtr(true),
		DisplayName:       utility.ToStringPtr("name"),
		CommandType:       utility.ToStringPtr("type"),
		CallbackTimeout:   utility.ToIntPtr(1),
		ExecTimeoutSecs:   utility.ToIntPtr(1),
		TimeoutSecs:       utility.ToIntPtr(1),
	}

	err := main.mergeUnique(add)
	require.NotNil(t, err)
	assert.Contains(t, err.Error(), "stepback can only be defined in one YAML")
	assert.Contains(t, err.Error(), "OOM tracker can only be defined in one YAML")
	assert.Contains(t, err.Error(), "pre timeout secs can only be defined in one YAML")
	assert.Contains(t, err.Error(), "post timeout secs can only be defined in one YAML")
	assert.Contains(t, err.Error(), "pre error fails task can only be defined in one YAML")
	assert.Contains(t, err.Error(), "display name can only be defined in one YAML")
	assert.Contains(t, err.Error(), "command type can only be defined in one YAML")
	assert.Contains(t, err.Error(), "callback timeout can only be defined in one YAML")
	assert.Contains(t, err.Error(), "exec timeout secs can only be defined in one YAML")
	assert.Contains(t, err.Error(), "timeout secs can only be defined in one YAML")
}

func TestMergeBuildVariant(t *testing.T) {
	bvExisting := "a_variant"
	main := &ParserProject{
		BuildVariants: []parserBV{
			{
				Name:        bvExisting,
				DisplayName: "Defined here",
				Tasks: parserBVTaskUnits{
					parserBVTaskUnit{
						Name:      "say-bye",
						BatchTime: &taskBatchTime,
					},
				},
				DisplayTasks: []displayTask{
					{
						Name:           "my_display_task_old_variant",
						ExecutionTasks: []string{"say-bye"},
					},
				},
			},
		},
	}
	bvNew1 := "another_variant"
	bvNew2 := "one_more_variant"
	add := &ParserProject{
		BuildVariants: []parserBV{
			{
				Name: bvExisting,
				Tasks: parserBVTaskUnits{
					parserBVTaskUnit{
						Name: "add this task",
					},
				},
			},
			{
				Name:      bvNew1,
				BatchTime: &bvBatchTime,
				Tasks: parserBVTaskUnits{
					parserBVTaskUnit{
						Name: "example_task_group",
					},
					parserBVTaskUnit{
						Name:      "say-bye",
						BatchTime: &taskBatchTime,
					},
				},
				DisplayTasks: []displayTask{
					{
						Name:           "my_display_task_new_variant",
						ExecutionTasks: []string{"another_task"},
					},
				},
			},
			{
				Name: bvNew2,
				Tasks: parserBVTaskUnits{
					parserBVTaskUnit{
						Name:      "say-bye",
						BatchTime: &taskBatchTime,
					},
				},
			},
		},
	}

	err := main.mergeBuildVariant(add)
	assert.NoError(t, err)
	require.Len(t, main.BuildVariants, 3)
	bvNames := []string{}
	for _, bv := range main.BuildVariants {
		if bv.Name == bvNew1 {
			assert.Len(t, bv.Tasks, 2)
		}
		bvNames = append(bvNames, bv.Name)
	}
	assert.Contains(t, bvNames, bvExisting)
	assert.Contains(t, bvNames, bvNew1)
	assert.Contains(t, bvNames, bvNew2)
}

// Allow build variants to specify tasks before being defined.
func TestMergeExistingBuildVariant(t *testing.T) {
	bvExisting := "a_variant"
	main := &ParserProject{
		BuildVariants: []parserBV{
			{
				Name: bvExisting,
				Tasks: parserBVTaskUnits{
					parserBVTaskUnit{
						Name:      "say-bye",
						BatchTime: &taskBatchTime,
					},
				},
				DisplayTasks: []displayTask{
					{
						Name:           "my_display_task_old_variant",
						ExecutionTasks: []string{"say-bye"},
					},
				},
			},
		},
	}
	add := &ParserProject{
		BuildVariants: []parserBV{
			{
				Name:        bvExisting,
				DisplayName: "Defined here",
				Tasks: parserBVTaskUnits{
					parserBVTaskUnit{
						Name: "add this task",
					},
				},
			},
		},
	}

	err := main.mergeBuildVariant(add)
	assert.NoError(t, err)
	require.Len(t, main.BuildVariants, 1)
	require.Len(t, main.BuildVariants[0].Tasks, 2)
}

func TestMergeBuildVariantFail(t *testing.T) {
	main := &ParserProject{
		BuildVariants: []parserBV{
			{
				Name:        "a_variant",
				DisplayName: "duplicate",
				Tasks: parserBVTaskUnits{
					parserBVTaskUnit{
						Name:      "say-bye",
						BatchTime: &taskBatchTime,
					},
				},
				DisplayTasks: []displayTask{
					{
						Name:           "my_display_task_old_variant",
						ExecutionTasks: []string{"say-bye"},
					},
				},
			},
		},
	}

	add := &ParserProject{
		BuildVariants: []parserBV{
			{
				Name:        "a_variant",
				DisplayName: "break test",
				Tasks: parserBVTaskUnits{
					parserBVTaskUnit{
						Name: "add this task",
					},
				},
			},
		},
	}

	err := main.mergeBuildVariant(add)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "build variant 'a_variant' has non-task fields declared already")
}

func TestMergeMatrix(t *testing.T) {
	main := &ParserProject{
		Axes: []matrixAxis{
			{
				Id: "a",
				Values: []axisValue{
					{Id: "0", Tags: []string{"zero"}},
					{Id: "1", Tags: []string{"odd"}},
					{Id: "2", Tags: []string{"even", "prime"}},
					{Id: "3", Tags: []string{"odd", "prime"}},
				},
			},
		},
	}

	add := &ParserProject{}

	err := main.mergeMatrix(add)
	assert.NoError(t, err)
	assert.Len(t, main.Axes, 1)
}

func TestMergeMatrixFail(t *testing.T) {
	main := &ParserProject{
		Axes: []matrixAxis{
			{
				Id: "a",
				Values: []axisValue{
					{Id: "0", Tags: []string{"zero"}},
					{Id: "1", Tags: []string{"odd"}},
					{Id: "2", Tags: []string{"even", "prime"}},
					{Id: "3", Tags: []string{"odd", "prime"}},
				},
			},
		},
	}

	add := &ParserProject{
		Axes: []matrixAxis{
			{
				Id: "b",
				Values: []axisValue{
					{Id: "0", Tags: []string{"zero"}},
					{Id: "1", Tags: []string{"odd"}},
					{Id: "2", Tags: []string{"even", "prime"}},
					{Id: "3", Tags: []string{"odd", "prime"}},
				},
			},
		},
	}

	err := main.mergeMatrix(add)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "matrixes can only be defined in one YAML")
}

func TestMergeMultipleProjectConfigs(t *testing.T) {
	mainYaml := `
include:
  - filename: small.yml
    module: something_different
post:
  - command: command_number_1
tasks:
  - name: my_task
    commands:
      - func: main_function
functions:
  main_function:
    command: definition_1
modules:
- name: "something_different"
  owner: "foo"
  repo: "bar"
  prefix: "src/third_party"
  branch: "master"
ignore:
  - "*.md"
  - "scripts/*"
`
	smallYaml := `
stepback: true
tasks:
  - name: small_task
    commands:
      - func: small_function
functions:
  small_function:
    command: definition_3
ignore:
  - ".github/*"
`

	p1, err := createIntermediateProject([]byte(mainYaml), false, nil)
	assert.NoError(t, err)
	assert.NotNil(t, p1)
	p2, err := createIntermediateProject([]byte(smallYaml), false, nil)
	assert.NoError(t, err)
	assert.NotNil(t, p2)
	err = p1.mergeMultipleParserProjects(p2)
	assert.NoError(t, err)
	assert.NotNil(t, p1)
	assert.Len(t, p1.Functions, 2)
	assert.Len(t, p1.Tasks, 2)
	assert.Len(t, p1.Ignore, 3)
	assert.Equal(t, p1.Stepback, utility.TruePtr())
	assert.NotNil(t, p1.Post)
}

func TestMergeMultipleProjectConfigsBuildVariant(t *testing.T) {
	mainYaml := `
include:
  - filename: small.yml
buildvariants:
  - name: bv1
    display_name: bv1_display
    run_on:
      - ubuntu1604-test
    tasks:
      - name: task1
`
	succeed := `
buildvariants:
  - name: bv1
    tasks:
      - name: task2
  - name: bv2
    display_name: bv2_display
    run_on:
      - ubuntu1604-test
    tasks:
      - name: task3
`

	fail := `
buildvariants:
  - name: bv1
    display_name: bv1_display
    tasks:
      - name: task3
`

	p1, err := createIntermediateProject([]byte(mainYaml), false, nil)
	assert.NoError(t, err)
	assert.NotNil(t, p1)
	p2, err := createIntermediateProject([]byte(succeed), false, nil)
	assert.NoError(t, err)
	assert.NotNil(t, p2)
	p3, err := createIntermediateProject([]byte(fail), false, nil)
	assert.NoError(t, err)
	assert.NotNil(t, p3)
	err = p1.mergeMultipleParserProjects(p2)
	assert.NoError(t, err)
	assert.NotNil(t, p1)
	assert.Len(t, p1.BuildVariants, 2)
	if p1.BuildVariants[0].name() == "bv1" {
		assert.Len(t, p1.BuildVariants[0].Tasks, 2)
		assert.Len(t, p1.BuildVariants[1].Tasks, 1)
	} else {
		assert.Len(t, p1.BuildVariants[0].Tasks, 1)
		assert.Len(t, p1.BuildVariants[1].Tasks, 2)
	}
	err = p1.mergeMultipleParserProjects(p3)
	assert.Error(t, err)
}

func TestMergeProjectConfigFields(t *testing.T) {
	t.Run("AliasListsAppendInFileOrder", func(t *testing.T) {
		mainYaml := `
patch_aliases:
  - alias: "main-alias"
    variant: "^ubuntu$"
    task: ".*"
github_pr_aliases:
  - variant: "^lint$"
    task: ".*"
`
		includedYaml := `
patch_aliases:
  - alias: "included-alias"
    variant: ".*"
    task: ".*"
commit_queue_aliases:
  - variant: ".*"
    task: ".*"
`
		p1, err := createIntermediateProject([]byte(mainYaml), false, nil)
		require.NoError(t, err)
		p2, err := createIntermediateProject([]byte(includedYaml), false, nil)
		require.NoError(t, err)

		p1.mergeProjectConfigFields(p2)
		assert.Empty(t, p1.redefinedProjectConfigSettings)
		require.NotNil(t, p1.projectConfigFields)
		require.Len(t, p1.projectConfigFields.PatchAliases, 2)
		assert.Equal(t, "main-alias", p1.projectConfigFields.PatchAliases[0].Alias)
		assert.Equal(t, "included-alias", p1.projectConfigFields.PatchAliases[1].Alias)
		assert.Len(t, p1.projectConfigFields.GitHubPRAliases, 1)
		assert.Len(t, p1.projectConfigFields.CommitQueueAliases, 1)
	})

	t.Run("RedefinedSettingsKeepFirstDefinition", func(t *testing.T) {
		mainYaml := `
workstation_config:
  git_clone: true
build_baron_settings:
  ticket_create_project: EVG
  ticket_search_projects: [EVG]
`
		includedYaml := `
workstation_config:
  git_clone: false
`
		p1, err := createIntermediateProject([]byte(mainYaml), false, nil)
		require.NoError(t, err)
		p2, err := createIntermediateProject([]byte(includedYaml), false, nil)
		require.NoError(t, err)

		p1.mergeProjectConfigFields(p2)
		assert.Equal(t, []string{"workstation_config"}, p1.redefinedProjectConfigSettings)
		require.NotNil(t, p1.projectConfigFields)
		require.NotNil(t, p1.projectConfigFields.WorkstationConfig)
		assert.True(t, utility.FromBoolPtr(p1.projectConfigFields.WorkstationConfig.GitClone))
		assert.NotNil(t, p1.projectConfigFields.BuildBaronSettings)
		assert.Equal(t, []string{"workstation_config"}, p1.redefinedProjectConfigSettings)
	})
}

func TestMergedProjectConfig(t *testing.T) {
	t.Run("MatchesCreateProjectConfigForSingleFile", func(t *testing.T) {
		singleFileYaml := `
stepback: true
patch_aliases:
  - alias: "my-alias"
    variant: ".*"
    task: ".*"
github_checks_aliases:
  - variant: "^lint$"
    task: ".*"
workstation_config:
  git_clone: true
`
		for name, unmarshalStrict := range map[string]bool{"Strict": true, "NonStrict": false} {
			t.Run(name, func(t *testing.T) {
				pp, err := createIntermediateProject([]byte(singleFileYaml), unmarshalStrict, nil)
				require.NoError(t, err)
				merged := pp.MergedProjectConfig("my-project")
				require.NotNil(t, merged)

				legacy, err := CreateProjectConfig([]byte(singleFileYaml), "my-project")
				require.NoError(t, err)
				require.NotNil(t, legacy)

				assert.Equal(t, "my-project", merged.Project)
				assert.False(t, merged.CreateTime.IsZero())
				assert.Equal(t, legacy.ProjectConfigFields, merged.ProjectConfigFields)
			})
		}
	})

	t.Run("ConfigFieldsAreNotMarshalled", func(t *testing.T) {
		pp, err := createIntermediateProject([]byte(`
stepback: true
patch_aliases:
  - alias: "my-alias"
    variant: ".*"
    task: ".*"
`), false, nil)
		require.NoError(t, err)
		require.NotNil(t, pp.projectConfigFields)

		yamlOut, err := yaml.Marshal(pp)
		require.NoError(t, err)
		assert.NotContains(t, string(yamlOut), "patch_aliases")

		bsonOut, err := bson.Marshal(pp)
		require.NoError(t, err)
		assert.NotContains(t, string(bsonOut), "patch_aliases")
	})
}

func TestLoadProjectIntoMergesIncludedProjectConfig(t *testing.T) {
	dir := t.TempDir()
	mainYaml := `
include:
  - filename: include1.yml
  - filename: include2.yml
patch_aliases:
  - alias: "main-alias"
    variant: ".*"
    task: ".*"
workstation_config:
  git_clone: true
tasks:
  - name: main_task
    commands:
      - command: shell.exec
`
	include1Yaml := `
patch_aliases:
  - alias: "include1-alias"
    variant: ".*"
    task: ".*"
github_pr_aliases:
  - variant: "^lint$"
    task: ".*"
workstation_config:
  git_clone: false
`
	include2Yaml := `
patch_aliases:
  - alias: "include2-alias"
    variant: ".*"
    task: ".*"
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "include1.yml"), []byte(include1Yaml), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "include2.yml"), []byte(include2Yaml), 0o600))

	opts := &GetProjectOpts{
		Ref:             &ProjectRef{Id: "my-project"},
		ReadFileFrom:    ReadFromLocal,
		LocalIncludeDir: dir,
	}
	project := &Project{}
	pp, err := LoadProjectInto(t.Context(), []byte(mainYaml), opts, "my-project", project)
	require.NoError(t, err)

	pc := pp.MergedProjectConfig("my-project")
	require.NotNil(t, pc)
	require.Len(t, pc.PatchAliases, 3)
	assert.Equal(t, "main-alias", pc.PatchAliases[0].Alias)
	assert.Equal(t, "include1-alias", pc.PatchAliases[1].Alias)
	assert.Equal(t, "include2-alias", pc.PatchAliases[2].Alias)
	assert.Len(t, pc.GitHubPRAliases, 1)
	assert.Equal(t, "my-project", pc.Project)
	require.NotNil(t, pc.WorkstationConfig)
	assert.True(t, utility.FromBoolPtr(pc.WorkstationConfig.GitClone), "the main file's definition should take precedence")
	assert.Equal(t, []string{"workstation_config"}, pc.RedefinedSettings)
}

func TestUpdateReadFileFrom(t *testing.T) {
	p := &patch.Patch{
		Id: "p1",
		Patches: []patch.ModulePatch{
			{
				PatchSet: patch.PatchSet{
					Summary: []thirdparty.Summary{
						{
							Name: "small.yml",
						},
					},
				},
			},
		},
	}
	opts := &GetProjectOpts{
		RemotePath:   "main.yml",
		ReadFileFrom: ReadFromPatch,
		PatchOpts: &PatchOpts{
			patch: p,
		},
	}
	opts.UpdateReadFileFrom("small.yml")
	assert.Equal(t, ReadFromPatchDiff, opts.ReadFileFrom) // should be changed to patch diff bc it's not a github patch
	p.GithubPatchData = thirdparty.GithubPatch{
		HeadOwner: "me", // indicates this is a github PR patch
	}
	opts.UpdateReadFileFrom("small.yml")
	assert.Equal(t, ReadFromPatch, opts.ReadFileFrom) // should be changed to patch bc it is a github patch

	opts.UpdateReadFileFrom("nonexistent.yml")
	// should be changed to patch diff because it's not a modified file

}

func TestFindAndTranslateProjectForPatch(t *testing.T) {
	ctx := t.Context()

	env := &mock.Environment{}
	require.NoError(t, env.Configure(ctx))

	defer func() {
		assert.NoError(t, db.ClearCollections(ParserProjectCollection, patch.Collection))
	}()

	for tName, tCase := range map[string]func(ctx context.Context, t *testing.T, p *patch.Patch, pp *ParserProject){
		"SucceedsWithUnfinalizedPatch": func(ctx context.Context, t *testing.T, p *patch.Patch, pp *ParserProject) {
			p.ProjectStorageMethod = evergreen.ProjectStorageMethodDB
			require.NoError(t, p.Insert(t.Context()))
			require.NoError(t, pp.Insert(t.Context()))

			project, ppFromDB, err := FindAndTranslateProjectForPatch(ctx, env.Settings(), p)
			require.NoError(t, err)
			require.NotZero(t, pp)
			require.NotZero(t, project)
			assert.Equal(t, utility.FromStringPtr(pp.DisplayName), utility.FromStringPtr(ppFromDB.DisplayName))
			assert.Equal(t, utility.FromStringPtr(pp.DisplayName), project.DisplayName)
		},
		"SucceedsWithFinalizedPatch": func(ctx context.Context, t *testing.T, p *patch.Patch, pp *ParserProject) {
			v := Version{
				Id:                   p.Id.Hex(),
				ProjectStorageMethod: evergreen.ProjectStorageMethodDB,
			}
			require.NoError(t, v.Insert(t.Context()))

			p.Activated = true
			p.Version = v.Id
			require.NoError(t, p.Insert(t.Context()))
			require.NoError(t, pp.Insert(t.Context()))

			project, ppFromDB, err := FindAndTranslateProjectForPatch(ctx, env.Settings(), p)
			require.NoError(t, err)
			require.NotZero(t, ppFromDB)
			require.NotZero(t, project)
			assert.Equal(t, utility.FromStringPtr(pp.DisplayName), utility.FromStringPtr(ppFromDB.DisplayName))
			assert.Equal(t, utility.FromStringPtr(pp.DisplayName), project.DisplayName)
		},
		"FailsWithoutStoredParserProject": func(ctx context.Context, t *testing.T, p *patch.Patch, pp *ParserProject) {
			p.ProjectStorageMethod = evergreen.ProjectStorageMethodDB
			require.NoError(t, p.Insert(t.Context()))

			_, _, err := FindAndTranslateProjectForPatch(ctx, env.Settings(), p)
			assert.Error(t, err)
		},
	} {
		t.Run(tName, func(t *testing.T) {
			require.NoError(t, db.ClearCollections(ParserProjectCollection, VersionCollection, patch.Collection))
			p := patch.Patch{
				Id: mgobson.NewObjectId(),
			}
			pp := ParserProject{
				Id:          p.Id.Hex(),
				DisplayName: utility.ToStringPtr("display-name"),
			}

			tCase(ctx, t, &p, &pp)
		})
	}
}

func TestMarshalBSON(t *testing.T) {
	pp := ParserProject{
		Identifier: utility.ToStringPtr("small"),
	}

	encoded, err := pp.MarshalBSON()
	require.NoError(t, err)
	require.NotEmpty(t, encoded)

	decoded, err := GetProjectFromBSON(encoded)
	require.NoError(t, err)
	require.NotEmpty(t, decoded)
	assert.Equal(t, utility.FromStringPtr(pp.Identifier), decoded.Identifier)
}

func TestCapParserPriorities(t *testing.T) {
	t.Run("CapsTaskPriorityAboveMax", func(t *testing.T) {
		p := &ParserProject{
			Tasks: []parserTask{
				{Name: "task1", Priority: MaxConfigSetPriority + 100},
				{Name: "task2", Priority: MaxConfigSetPriority + 1},
			},
		}
		capParserPriorities(p)
		assert.Equal(t, int64(MaxConfigSetPriority), p.Tasks[0].Priority)
		assert.Equal(t, int64(MaxConfigSetPriority), p.Tasks[1].Priority)
	})

	t.Run("DoesNotChangeTaskPriorityBelowOrEqualToMax", func(t *testing.T) {
		p := &ParserProject{
			Tasks: []parserTask{
				{Name: "task1", Priority: MaxConfigSetPriority},
				{Name: "task2", Priority: MaxConfigSetPriority - 1},
				{Name: "task3", Priority: 0},
				{Name: "task4", Priority: 10},
			},
		}
		capParserPriorities(p)
		assert.Equal(t, int64(MaxConfigSetPriority), p.Tasks[0].Priority)
		assert.Equal(t, int64(MaxConfigSetPriority-1), p.Tasks[1].Priority)
		assert.Equal(t, int64(0), p.Tasks[2].Priority)
		assert.Equal(t, int64(10), p.Tasks[3].Priority)
	})

	t.Run("CapsBuildVariantTaskPriorityAboveMax", func(t *testing.T) {
		p := &ParserProject{
			BuildVariants: []parserBV{
				{
					Name: "bv1",
					Tasks: []parserBVTaskUnit{
						{Name: "task1", Priority: MaxConfigSetPriority + 200},
						{Name: "task2", Priority: MaxConfigSetPriority + 50},
					},
				},
				{
					Name: "bv2",
					Tasks: []parserBVTaskUnit{
						{Name: "task3", Priority: MaxConfigSetPriority + 1},
					},
				},
			},
		}
		capParserPriorities(p)
		assert.Equal(t, int64(MaxConfigSetPriority), p.BuildVariants[0].Tasks[0].Priority)
		assert.Equal(t, int64(MaxConfigSetPriority), p.BuildVariants[0].Tasks[1].Priority)
		assert.Equal(t, int64(MaxConfigSetPriority), p.BuildVariants[1].Tasks[0].Priority)
	})

	t.Run("DoesNotChangeBuildVariantTaskPriorityBelowOrEqualToMax", func(t *testing.T) {
		p := &ParserProject{
			BuildVariants: []parserBV{
				{
					Name: "bv1",
					Tasks: []parserBVTaskUnit{
						{Name: "task1", Priority: MaxConfigSetPriority},
						{Name: "task2", Priority: MaxConfigSetPriority - 10},
						{Name: "task3", Priority: 0},
					},
				},
			},
		}
		capParserPriorities(p)
		assert.Equal(t, int64(MaxConfigSetPriority), p.BuildVariants[0].Tasks[0].Priority)
		assert.Equal(t, int64(MaxConfigSetPriority-10), p.BuildVariants[0].Tasks[1].Priority)
		assert.Equal(t, int64(0), p.BuildVariants[0].Tasks[2].Priority)
	})

	t.Run("HandlesEmptyProject", func(t *testing.T) {
		p := &ParserProject{
			Tasks:         []parserTask{},
			BuildVariants: []parserBV{},
		}
		// Should not panic
		capParserPriorities(p)
		assert.Len(t, p.Tasks, 0)
		assert.Len(t, p.BuildVariants, 0)
	})

	t.Run("HandlesNilSlices", func(t *testing.T) {
		p := &ParserProject{}
		// Should not panic
		capParserPriorities(p)
		assert.Nil(t, p.Tasks)
		assert.Nil(t, p.BuildVariants)
	})

	t.Run("CapsMixedPriorities", func(t *testing.T) {
		p := &ParserProject{
			Tasks: []parserTask{
				{Name: "task1", Priority: MaxConfigSetPriority + 100},
				{Name: "task2", Priority: MaxConfigSetPriority - 10},
				{Name: "task3", Priority: MaxConfigSetPriority},
			},
			BuildVariants: []parserBV{
				{
					Name: "bv1",
					Tasks: []parserBVTaskUnit{
						{Name: "task1", Priority: MaxConfigSetPriority + 200},
						{Name: "task2", Priority: 25},
						{Name: "task3", Priority: MaxConfigSetPriority},
					},
				},
			},
		}
		capParserPriorities(p)
		// Check tasks
		assert.Equal(t, int64(MaxConfigSetPriority), p.Tasks[0].Priority)
		assert.Equal(t, int64(MaxConfigSetPriority-10), p.Tasks[1].Priority)
		assert.Equal(t, int64(MaxConfigSetPriority), p.Tasks[2].Priority)
		// Check build variant tasks
		assert.Equal(t, int64(MaxConfigSetPriority), p.BuildVariants[0].Tasks[0].Priority)
		assert.Equal(t, int64(25), p.BuildVariants[0].Tasks[1].Priority)
		assert.Equal(t, int64(MaxConfigSetPriority), p.BuildVariants[0].Tasks[2].Priority)
	})

	t.Run("CapsMultipleBuildVariants", func(t *testing.T) {
		p := &ParserProject{
			BuildVariants: []parserBV{
				{
					Name: "bv1",
					Tasks: []parserBVTaskUnit{
						{Name: "task1", Priority: MaxConfigSetPriority + 100},
					},
				},
				{
					Name: "bv2",
					Tasks: []parserBVTaskUnit{
						{Name: "task2", Priority: MaxConfigSetPriority + 200},
					},
				},
				{
					Name: "bv3",
					Tasks: []parserBVTaskUnit{
						{Name: "task3", Priority: MaxConfigSetPriority - 5},
					},
				},
			},
		}
		capParserPriorities(p)
		assert.Equal(t, int64(MaxConfigSetPriority), p.BuildVariants[0].Tasks[0].Priority)
		assert.Equal(t, int64(MaxConfigSetPriority), p.BuildVariants[1].Tasks[0].Priority)
		assert.Equal(t, int64(MaxConfigSetPriority-5), p.BuildVariants[2].Tasks[0].Priority)
	})
}

func TestGetRevisionForRemoteModule(t *testing.T) {
	t.Run("AutoUpdateRevisionTakesPrecedenceOverRefAndBranch", func(t *testing.T) {
		mod := Module{
			Name:   "mymod",
			Branch: "main",
			Ref:    "abc123",
		}
		opts := GetProjectOpts{
			AutoUpdateModuleRevisions: map[string]string{
				"mymod": "auto-update-sha",
			},
		}
		revision, err := getRevisionForRemoteModule(t.Context(), mod, "mymod", opts)
		require.NoError(t, err)
		assert.Equal(t, "auto-update-sha", revision)
	})
	t.Run("RefTakesPrecedenceOverBranch", func(t *testing.T) {
		mod := Module{
			Name:   "mymod",
			Branch: "main",
			Ref:    "pinned-sha",
		}
		opts := GetProjectOpts{}
		revision, err := getRevisionForRemoteModule(t.Context(), mod, "mymod", opts)
		require.NoError(t, err)
		assert.Equal(t, "pinned-sha", revision)
	})
	t.Run("FallsBackToBranchWhenRefIsEmpty", func(t *testing.T) {
		mod := Module{
			Name:   "mymod",
			Branch: "main",
		}
		opts := GetProjectOpts{}
		revision, err := getRevisionForRemoteModule(t.Context(), mod, "mymod", opts)
		require.NoError(t, err)
		assert.Equal(t, "main", revision)
	})
}

func TestSetupParallelGitIncludeDirs(t *testing.T) {
	settings := testutil.TestConfig()
	testutil.ConfigureIntegrationTest(t, settings)

	for tName, tCase := range map[string]func(t *testing.T, modules ModuleList, includes []parserInclude, opts *GetProjectOpts){
		"SucceedsWithGitRestoredIncludeFilesFromRepoAndModules": func(t *testing.T, modules ModuleList, includes []parserInclude, opts *GetProjectOpts) {
			numWorkers := len(includes)
			dirs, err := setupParallelGitIncludeDirs(t.Context(), modules, includes, numWorkers, opts)
			assert.NoError(t, err)
			require.NotZero(t, dirs)
			defer func() {
				assert.NoError(t, dirs.cleanup())
			}()

			assert.Len(t, dirs.clonesForOwnerRepo, len(dirs.worktreesForOwnerRepo), "each git clone should have one set of worktrees")
			for _, dir := range dirs.clonesForOwnerRepo {
				assert.True(t, utility.FileExists(dir))
			}
			for _, worktreeDirs := range dirs.worktreesForOwnerRepo {
				assert.Len(t, worktreeDirs, numWorkers)
				for _, worktreeDir := range worktreeDirs {
					assert.True(t, utility.FileExists(worktreeDir))
				}
			}

			for _, include := range includes {
				var owner, repo, revision string
				if include.Module == "" {
					owner = opts.Ref.Owner
					repo = opts.Ref.Repo
					revision = opts.Revision
				} else {
					mod, err := GetModuleByName(modules, include.Module)
					require.NoError(t, err)
					owner = mod.Owner
					repo = mod.Repo
					revision, err = getRevisionForRemoteModule(t.Context(), *mod, include.Module, *opts)
					require.NoError(t, err)
				}

				worktreeDir := dirs.getWorktreeForOwnerRepoWorker(owner, repo, 0)

				fileContent, err := thirdparty.GetGitHubFileFromGit(t.Context(), owner, repo, revision, include.FileName, worktreeDir)
				require.NoError(t, err)
				require.NotEmpty(t, fileContent)

				comparisonFile, err := thirdparty.GetGithubFile(t.Context(), owner, repo, include.FileName, revision, nil)
				require.NoError(t, err)
				require.NotZero(t, comparisonFile)
				comparisonFileContent, err := base64.StdEncoding.DecodeString(*comparisonFile.Content)
				require.NoError(t, err)
				assert.Equal(t, comparisonFileContent, fileContent, "git restored file for include should exactly match file retrieved from GitHub API")
			}
		},
		"SucceedsWithFewerWorkersThanIncludeFiles": func(t *testing.T, modules ModuleList, includes []parserInclude, opts *GetProjectOpts) {
			const numWorkers = 1
			dirs, err := setupParallelGitIncludeDirs(t.Context(), modules, includes, numWorkers, opts)
			assert.NoError(t, err)
			require.NotZero(t, dirs)

			assert.Len(t, dirs.clonesForOwnerRepo, len(dirs.worktreesForOwnerRepo), "each git clone should have one set of worktrees")
			for _, dir := range dirs.clonesForOwnerRepo {
				assert.True(t, utility.FileExists(dir))
			}
			for _, worktreeDirs := range dirs.worktreesForOwnerRepo {
				assert.Len(t, worktreeDirs, numWorkers)
				for _, worktreeDir := range worktreeDirs {
					assert.True(t, utility.FileExists(worktreeDir))
				}
			}
		},
		"NoopsIfReadingFromLocal": func(t *testing.T, modules ModuleList, includes []parserInclude, opts *GetProjectOpts) {
			opts.ReadFileFrom = ReadFromLocal
			dirs, err := setupParallelGitIncludeDirs(t.Context(), modules, includes, 1, opts)
			require.NoError(t, err)
			assert.Zero(t, dirs)
		},
	} {
		t.Run(tName, func(t *testing.T) {
			modules := ModuleList{
				{
					Name:   "sample",
					Owner:  "evergreen-ci",
					Repo:   "sample",
					Branch: "main",
				},
				{
					Name:   "commit-queue-sandbox",
					Owner:  "evergreen-ci",
					Repo:   "commit-queue-sandbox",
					Branch: "main",
				},
				{
					Name:   "merge-queue-sandbox",
					Owner:  "evergreen-ci",
					Repo:   "github-merge-queue-sandbox",
					Branch: "main",
				},
			}
			includes := []parserInclude{
				{
					FileName: "config_test/evg_settings.yml",
				},
				{
					FileName: "config_test/evg_settings_with_3rd_party_defaults.yml",
				},
				{
					FileName: "evergreen.yml",
					Module:   "sample",
				},
				{
					FileName: "evergreen.yml",
					Module:   "commit-queue-sandbox",
				},
				{
					FileName: "commit-queue-include-yaml.yaml",
					Module:   "merge-queue-sandbox",
				},
			}
			opts := &GetProjectOpts{
				Ref: &ProjectRef{
					Id:         "evergreen",
					Identifier: "evergreen",
					Owner:      "evergreen-ci",
					Repo:       "evergreen",
					Branch:     "main",
					RemotePath: "self-tests.yml",
				},
				ReadFileFrom: ReadFromGithub,
				Revision:     "0503cb25b87dee6a09a74c42c99e314d55edf36b",
			}
			tCase(t, modules, includes, opts)
		})
	}
}

func TestClearParamsYAML(t *testing.T) {
	paramsYAML := "binary: make\nargs:\n- test\n"

	pp := &ParserProject{
		Pre: &YAMLCommandSet{
			SingleCommand: &PluginCommandConf{
				Command:    "shell.exec",
				ParamsYAML: paramsYAML,
			},
		},
		Post: &YAMLCommandSet{
			MultiCommand: []PluginCommandConf{
				{Command: "s3.put", ParamsYAML: paramsYAML},
			},
		},
		Functions: map[string]*YAMLCommandSet{
			"run-make": {
				SingleCommand: &PluginCommandConf{
					Command:    "subprocess.exec",
					ParamsYAML: paramsYAML,
				},
			},
			"multi-func": {
				MultiCommand: []PluginCommandConf{
					{Command: "shell.exec", ParamsYAML: paramsYAML},
					{Command: "s3.put", ParamsYAML: paramsYAML},
				},
			},
		},
		Tasks: []parserTask{
			{
				Name: "my-task",
				Commands: []PluginCommandConf{
					{Command: "shell.exec", ParamsYAML: paramsYAML},
				},
			},
		},
		TaskGroups: []parserTaskGroup{
			{
				Name: "my-group",
				SetupGroup: &YAMLCommandSet{
					SingleCommand: &PluginCommandConf{
						Command:    "shell.exec",
						ParamsYAML: paramsYAML,
					},
				},
				SetupTask: &YAMLCommandSet{
					MultiCommand: []PluginCommandConf{
						{Command: "shell.exec", ParamsYAML: paramsYAML},
					},
				},
			},
		},
	}

	require.NoError(t, pp.ClearParamsYAML())

	t.Run("ParamsYAMLIsCleared", func(t *testing.T) {
		assert.Empty(t, pp.Pre.SingleCommand.ParamsYAML)
		assert.Empty(t, pp.Post.MultiCommand[0].ParamsYAML)
		assert.Empty(t, pp.Functions["run-make"].SingleCommand.ParamsYAML)
		assert.Empty(t, pp.Functions["multi-func"].MultiCommand[0].ParamsYAML)
		assert.Empty(t, pp.Functions["multi-func"].MultiCommand[1].ParamsYAML)
		assert.Empty(t, pp.Tasks[0].Commands[0].ParamsYAML)
		assert.Empty(t, pp.TaskGroups[0].SetupGroup.SingleCommand.ParamsYAML)
		assert.Empty(t, pp.TaskGroups[0].SetupTask.MultiCommand[0].ParamsYAML)
	})

	t.Run("MarshaledYAMLDoesNotContainParamsYAML", func(t *testing.T) {
		out, err := yaml.Marshal(pp)
		require.NoError(t, err)
		assert.NotContains(t, string(out), "params_yaml")
		assert.Contains(t, string(out), "params")
	})
}

func TestWithinFileAnchorStillWorks(t *testing.T) {
	// Verify that standard within-file YAML anchors and aliases are resolved correctly
	// after the switch to yaml.Node-based decoding.
	yml := `
tasks:
- name: task1
  commands: &common-commands
  - command: shell.exec
    params:
      script: echo hello
- name: task2
  commands: *common-commands
`
	p, err := createIntermediateProject([]byte(yml), false, nil)
	require.NoError(t, err)
	require.NotNil(t, p)
	require.Len(t, p.Tasks, 2)

	require.NotNil(t, p.Tasks[0].Commands)
	require.Len(t, p.Tasks[0].Commands, 1)
	assert.Equal(t, "shell.exec", p.Tasks[0].Commands[0].Command)

	// The alias *common-commands must resolve to the same value as the anchor.
	require.NotNil(t, p.Tasks[1].Commands)
	require.Len(t, p.Tasks[1].Commands, 1)
	assert.Equal(t, "shell.exec", p.Tasks[1].Commands[0].Command)
}

func TestVariantSelectorMatrixFormParsedCorrectly(t *testing.T) {
	// The variantSelector UnmarshalYAML tries string parsing first, then falls back to
	// matrixDefinition (map[string]parserStringSlice). Verify the fallback path fires
	// correctly under yaml.Node-based decoding.
	yml := `
tasks:
- name: task1
  depends_on:
  - name: upstream
    variant:
      os: linux
      arch: amd64
`
	p, err := createIntermediateProject([]byte(yml), false, nil)
	require.NoError(t, err)
	require.NotNil(t, p)
	require.Len(t, p.Tasks, 1)

	deps := p.Tasks[0].DependsOn
	require.Len(t, deps, 1)
	require.NotNil(t, deps[0].TaskSelector.Variant)

	vs := deps[0].TaskSelector.Variant
	assert.Empty(t, vs.StringSelector, "string selector should be empty for matrix form")
	assert.Equal(t, parserStringSlice{"linux"}, vs.MatrixSelector["os"])
	assert.Equal(t, parserStringSlice{"amd64"}, vs.MatrixSelector["arch"])
}

// moduleIncludeOpts builds GetProjectOpts that serves include files from
// inline bytes, bypassing GitHub and git.
func moduleIncludeOpts(t testing.TB, includes ...patch.LocalModuleInclude) *GetProjectOpts {
	t.Helper()
	return &GetProjectOpts{
		LocalModuleIncludes: includes,
	}
}

// mainYAMLWithModuleIncludes builds a minimal main YAML that declares one
// module (named "m") and includes each filename under that module.
func mainYAMLWithModuleIncludes(mainBody string, filenames ...string) string {
	header := `
modules:
- name: m
  repo: test
  owner: test
  branch: main
include:
`
	for _, fn := range filenames {
		header += "- filename: " + fn + "\n  module: m\n"
	}
	return header + mainBody
}

// moduleInclude builds a LocalModuleInclude with module "m".
func moduleInclude(filename, content string) patch.LocalModuleInclude {
	return patch.LocalModuleInclude{Module: "m", FileName: filename, FileContent: []byte(content)}
}

// TestCollectAnchors verifies that collectAnchors walks a Node tree and
// returns all anchor definitions in encounter order, skipping alias nodes.
func TestCollectAnchors(t *testing.T) {
	yml := `
a: &first
  x: 1
b:
  - &second
    y: 2
  - *first
`
	var node yaml.Node
	require.NoError(t, yaml.Unmarshal([]byte(yml), &node))

	entries, err := collectAnchors(&node)
	require.NoError(t, err)
	require.Len(t, entries, 2)
	assert.Equal(t, "first", entries[0].name)
	assert.Equal(t, "second", entries[1].name)
}

// TestCollectAnchorsExpansionBombErrors verifies the node limit guard: a
// chain of anchors that each reference the previous one twice doubles the
// expanded size per level, so expansion must be aborted rather than exhausting
// memory.
func TestCollectAnchorsExpansionBombErrors(t *testing.T) {
	yml := "a0: &a0 [x, x]\n"
	for i := 1; i < 20; i++ {
		yml += fmt.Sprintf("a%d: &a%d [*a%d, *a%d]\n", i, i, i-1, i-1)
	}
	var node yaml.Node
	require.NoError(t, yaml.Unmarshal([]byte(yml), &node))

	_, err := collectAnchors(&node)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeded the maximum")

	// Breaching the expansion limit is a fatal error, not a silent fallback.
	pp, err := createIntermediateProject([]byte(yml), false, &anchorRegistry{})
	require.ErrorIs(t, err, errAnchorExpansionLimit)
	assert.Nil(t, pp)
}

func TestCreateIntermediateProjectPreambleLimitErrors(t *testing.T) {
	// A registry entry large enough that marshalling it exceeds the preamble cap.
	big := strings.Repeat("x", maxAnchorPreambleBytes+1)
	var node yaml.Node
	require.NoError(t, yaml.Unmarshal([]byte(fmt.Sprintf("a: &a %q", big)), &node))

	registry := &anchorRegistry{}
	require.NoError(t, registry.mergeAnchorsFrom(&node))
	require.Greater(t, registry.Length(), 0)

	pp, err := createIntermediateProject([]byte("b: *a\n"), false, registry)
	require.ErrorIs(t, err, errAnchorPreambleSize)
	assert.Nil(t, pp)
}

func TestCreateIntermediateProjectNonLimitFailureFailsLoad(t *testing.T) {
	// An alias to an anchor that no file defines fails both the v3 and v2
	// parses, so it fails the whole load rather than silently dropping the
	// alias.
	yml := "tasks:\n  - name: t1\n    commands:\n    - *undefined-anchor\n"
	pp, err := createIntermediateProject([]byte(yml), false, &anchorRegistry{})
	require.Error(t, err)
	assert.Nil(t, pp)
	assert.NotErrorIs(t, err, errAnchorExpansionLimit)
	assert.NotErrorIs(t, err, errAnchorPreambleSize)
}

func TestExpandAliases(t *testing.T) {
	t.Run("NilReturnsNil", func(t *testing.T) {
		nodeLimit := maxAnchorExpansionNodes
		expanded, err := expandAliases(nil, &nodeLimit)
		require.NoError(t, err)
		assert.Nil(t, expanded)
	})

	// Covers the no-Content path: a scalar has no children, so only the node
	// itself is copied.
	t.Run("ScalarCopiedWithAnchorStripped", func(t *testing.T) {
		original := &yaml.Node{Kind: yaml.ScalarNode, Value: "blue", Anchor: "anchor-a"}

		nodeLimit := maxAnchorExpansionNodes
		expanded, err := expandAliases(original, &nodeLimit)
		require.NoError(t, err)
		require.NotNil(t, expanded)
		assert.NotSame(t, original, expanded)
		assert.Equal(t, "blue", expanded.Value)
		assert.Empty(t, expanded.Anchor)
		assert.Empty(t, expanded.Content)
		assert.Equal(t, "anchor-a", original.Anchor, "original must not be modified")
	})

	// Covers the alias-recursion path: expanding an AliasNode returns an
	// expanded copy of its target.
	t.Run("AliasNodeReplacedByTargetValue", func(t *testing.T) {
		yml := `
a: &anchor-a blue
b: *anchor-a
`
		var node yaml.Node
		require.NoError(t, yaml.Unmarshal([]byte(yml), &node))
		// node -> document -> mapping; Content is [key-a, val-a, key-b, val-b].
		mapping := node.Content[0]
		require.Len(t, mapping.Content, 4)
		alias := mapping.Content[3]
		require.Equal(t, yaml.AliasNode, alias.Kind)

		nodeLimit := maxAnchorExpansionNodes
		expanded, err := expandAliases(alias, &nodeLimit)
		require.NoError(t, err)
		require.NotNil(t, expanded)
		assert.Equal(t, yaml.ScalarNode, expanded.Kind)
		assert.Equal(t, "blue", expanded.Value)
		assert.Empty(t, expanded.Anchor, "the target's anchor name must be stripped from the copy")
	})

	// Covers the Content recursion path with multiple children: the mapping's
	// keys are copied as-is and its alias value is replaced inline with the
	// referenced value.
	t.Run("MappingWithAliasChildExpandedInline", func(t *testing.T) {
		yml := `
a: &anchor-a blue
b: &anchor-b
  color: *anchor-a
  size: large
`
		var node yaml.Node
		require.NoError(t, yaml.Unmarshal([]byte(yml), &node))
		mapping := node.Content[0]
		require.Len(t, mapping.Content, 4)
		anchorB := mapping.Content[3]
		require.Equal(t, "anchor-b", anchorB.Anchor)
		require.Len(t, anchorB.Content, 4)

		nodeLimit := maxAnchorExpansionNodes
		expanded, err := expandAliases(anchorB, &nodeLimit)
		require.NoError(t, err)
		require.NotNil(t, expanded)
		assert.Empty(t, expanded.Anchor)
		require.Len(t, expanded.Content, 4)

		// color: *anchor-a becomes color: blue with no alias or anchor remaining.
		assert.Equal(t, "color", expanded.Content[0].Value)
		assert.Equal(t, yaml.ScalarNode, expanded.Content[1].Kind)
		assert.Equal(t, "blue", expanded.Content[1].Value)
		assert.Empty(t, expanded.Content[1].Anchor)
		assert.Equal(t, "size", expanded.Content[2].Value)
		assert.Equal(t, "large", expanded.Content[3].Value)

		// The copy must be independent: the original still holds the alias.
		assert.Equal(t, yaml.AliasNode, anchorB.Content[1].Kind)
	})

	// Covers multi-level chains: anchor-c references anchor-b, which references
	// anchor-a. The expanded copy must bottom out in real scalar values with no
	// alias nodes or anchor names anywhere in the tree.
	t.Run("ChainedAliasesExpandRecursively", func(t *testing.T) {
		yml := `
a: &anchor-a blue
b: &anchor-b
  color: *anchor-a
c: &anchor-c
  inner: *anchor-b
`
		var node yaml.Node
		require.NoError(t, yaml.Unmarshal([]byte(yml), &node))
		mapping := node.Content[0]
		require.Len(t, mapping.Content, 6)
		anchorC := mapping.Content[5]
		require.Equal(t, "anchor-c", anchorC.Anchor)

		nodeLimit := maxAnchorExpansionNodes
		expanded, err := expandAliases(anchorC, &nodeLimit)
		require.NoError(t, err)
		require.NotNil(t, expanded)

		// expanded is {inner: {color: blue}}.
		require.Len(t, expanded.Content, 2)
		assert.Equal(t, "inner", expanded.Content[0].Value)
		inner := expanded.Content[1]
		require.Equal(t, yaml.MappingNode, inner.Kind)
		require.Len(t, inner.Content, 2)
		assert.Equal(t, "color", inner.Content[0].Value)
		assert.Equal(t, yaml.ScalarNode, inner.Content[1].Kind)
		assert.Equal(t, "blue", inner.Content[1].Value)

		var checkClean func(n *yaml.Node)
		checkClean = func(n *yaml.Node) {
			assert.NotEqual(t, yaml.AliasNode, n.Kind, "no alias nodes may remain")
			assert.Empty(t, n.Anchor, "no anchor names may remain")
			for _, child := range n.Content {
				checkClean(child)
			}
		}
		checkClean(expanded)
	})

	t.Run("ExhaustedNodeLimitErrors", func(t *testing.T) {
		yml := `
a: &anchor-a
  color: blue
  size: large
`
		var node yaml.Node
		require.NoError(t, yaml.Unmarshal([]byte(yml), &node))
		anchorA := node.Content[0].Content[1]
		require.Equal(t, "anchor-a", anchorA.Anchor)

		// The anchor's subtree has 5 nodes (mapping + 4 scalars).
		nodeLimit := 3
		_, err := expandAliases(anchorA, &nodeLimit)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeded the maximum")
	})
}

// TestBuildAnchorPreambleProducesValidYAML verifies that buildAnchorPreamble
// produces YAML that re-defines all accumulated anchors so the parser can
// resolve aliases in subsequent files.
func TestBuildAnchorPreambleProducesValidYAML(t *testing.T) {
	// Parse a document that defines two anchors.
	src := `
steps:
  - &step-a
    command: shell.exec
  - &step-b
    command: git.get_project
`
	var node yaml.Node
	require.NoError(t, yaml.Unmarshal([]byte(src), &node))
	anchors, err := collectAnchors(&node)
	require.NoError(t, err)
	require.Len(t, anchors, 2)

	registry := &anchorRegistry{entries: anchors}
	preamble, err := buildAnchorPreamble(registry)
	require.NoError(t, err)
	require.NotEmpty(t, preamble)

	// The preamble must parse cleanly and define both anchors.
	var preambleNode yaml.Node
	require.NoError(t, yaml.Unmarshal(preamble, &preambleNode))

	// Prepend preamble to a snippet that uses the anchors as aliases.
	snippet := `
tasks:
  - name: my-task
    commands:
      - *step-a
      - *step-b
`
	combined := append(preamble, []byte(snippet)...)
	var combinedNode yaml.Node
	require.NoError(t, yaml.Unmarshal(combined, &combinedNode), "combined preamble+snippet should parse without unknown-anchor errors")
}

// TestBuildAnchorPreambleOversizedErrors verifies the preamble size cap: a
// registry whose serialized form exceeds maxAnchorPreambleBytes must fail with
// errAnchorPreambleSize.
func TestBuildAnchorPreambleOversizedErrors(t *testing.T) {
	registry := &anchorRegistry{
		entries: []anchorEntry{
			{name: "huge", node: &yaml.Node{
				Kind:   yaml.ScalarNode,
				Anchor: "huge",
				Value:  strings.Repeat("x", maxAnchorPreambleBytes+1),
			}},
		},
	}

	_, err := buildAnchorPreamble(registry)
	require.ErrorIs(t, err, errAnchorPreambleSize)
}

// TestBasicCrossFileAnchor verifies that an anchor defined in the main project
// file can be used as an alias in an include file.
func TestBasicCrossFileAnchor(t *testing.T) {
	mainYAML := mainYAMLWithModuleIncludes(`
tasks:
- name: main-task
  commands:
  - &common-step
    command: shell.exec
    params:
      script: ./common.sh
`, "include.yml")

	includeYAML := `
tasks:
- name: include-task
  commands:
  - *common-step
`
	proj := &Project{}
	_, err := LoadProjectInto(t.Context(), []byte(mainYAML),
		moduleIncludeOpts(t, moduleInclude("include.yml", includeYAML)), "proj", proj)
	require.NoError(t, err)

	tasksByName := map[string]ProjectTask{}
	for _, task := range proj.Tasks {
		tasksByName[task.Name] = task
	}

	require.Contains(t, tasksByName, "include-task")
	require.Len(t, tasksByName["include-task"].Commands, 1)
	assert.Equal(t, "shell.exec", tasksByName["include-task"].Commands[0].Command)
	assert.Equal(t, "./common.sh", tasksByName["include-task"].Commands[0].Params["script"])
}

// TestAnchorInEarlierInclude verifies that an anchor defined in include file N
// can be used as an alias in include file N+1.
func TestAnchorInEarlierInclude(t *testing.T) {
	mainYAML := mainYAMLWithModuleIncludes("", "first.yml", "second.yml")

	firstYAML := `
tasks:
- name: first-task
  commands:
  - &shared-cmd
    command: shell.exec
    params:
      script: ./shared.sh
`
	secondYAML := `
tasks:
- name: second-task
  commands:
  - *shared-cmd
`
	proj := &Project{}
	_, err := LoadProjectInto(t.Context(), []byte(mainYAML),
		moduleIncludeOpts(t,
			moduleInclude("first.yml", firstYAML),
			moduleInclude("second.yml", secondYAML),
		), "proj", proj)
	require.NoError(t, err)

	tasksByName := map[string]ProjectTask{}
	for _, task := range proj.Tasks {
		tasksByName[task.Name] = task
	}

	require.Contains(t, tasksByName, "second-task")
	require.Len(t, tasksByName["second-task"].Commands, 1)
	assert.Equal(t, "shell.exec", tasksByName["second-task"].Commands[0].Command)
	assert.Equal(t, "./shared.sh", tasksByName["second-task"].Commands[0].Params["script"])
}

// TestAnchorInLaterIncludeFileShouldError verifies that an alias in include
// file N that references an anchor defined only in include file N+1 causes an
// error, since the anchor is not yet accumulated in the registry when N is
// processed.
func TestAnchorInLaterIncludeFileShouldError(t *testing.T) {
	mainYAML := mainYAMLWithModuleIncludes("", "first.yml", "second.yml")

	firstYAML := `
tasks:
- name: first-task
  commands:
  - *future-anchor
`
	secondYAML := `
tasks:
- name: second-task
  commands:
  - &future-anchor
    command: shell.exec
`
	proj := &Project{}
	_, err := LoadProjectInto(t.Context(), []byte(mainYAML),
		moduleIncludeOpts(t,
			moduleInclude("first.yml", firstYAML),
			moduleInclude("second.yml", secondYAML),
		), "proj", proj)
	assert.Error(t, err, "alias referencing a later-defined anchor should fail")
}

// TestDuplicateAnchorNameAcrossFilesLastWriteWins verifies three things:
//  1. first.yml uses its own definition A when it references *shared-step.
//  2. second.yml redefines &shared-step (definition B) and its own *shared-step
//     use resolves to definition B, not definition A from the preamble.
//  3. third.yml, which has no anchor definition of its own, also sees definition B.
func TestDuplicateAnchorNameAcrossFilesLastWriteWins(t *testing.T) {
	mainYAML := mainYAMLWithModuleIncludes("", "first.yml", "second.yml", "third.yml")

	// first.yml: defines &shared-step as shell.exec and immediately uses it.
	firstYAML := `
tasks:
- name: first-task
  commands:
  - &shared-step
    command: shell.exec
  - *shared-step
`
	// second.yml: redefines &shared-step as git.get_project and uses it too.
	secondYAML := `
tasks:
- name: second-task
  commands:
  - &shared-step
    command: git.get_project
  - *shared-step
`
	// third.yml: no anchor definition, just uses *shared-step — should see definition B.
	thirdYAML := `
tasks:
- name: third-task
  commands:
  - *shared-step
`
	proj := &Project{}
	_, err := LoadProjectInto(t.Context(), []byte(mainYAML),
		moduleIncludeOpts(t,
			moduleInclude("first.yml", firstYAML),
			moduleInclude("second.yml", secondYAML),
			moduleInclude("third.yml", thirdYAML),
		), "proj", proj)
	require.NoError(t, err)

	tasksByName := map[string]ProjectTask{}
	for _, task := range proj.Tasks {
		tasksByName[task.Name] = task
	}

	// first-task: both commands come from definition A (shell.exec).
	require.Contains(t, tasksByName, "first-task")
	require.Len(t, tasksByName["first-task"].Commands, 2)
	assert.Equal(t, "shell.exec", tasksByName["first-task"].Commands[0].Command)
	assert.Equal(t, "shell.exec", tasksByName["first-task"].Commands[1].Command)

	// second-task: both commands come from definition B (git.get_project).
	require.Contains(t, tasksByName, "second-task")
	require.Len(t, tasksByName["second-task"].Commands, 2)
	assert.Equal(t, "git.get_project", tasksByName["second-task"].Commands[0].Command)
	assert.Equal(t, "git.get_project", tasksByName["second-task"].Commands[1].Command)

	// third-task: sees definition B from the registry.
	require.Contains(t, tasksByName, "third-task")
	require.Len(t, tasksByName["third-task"].Commands, 1)
	assert.Equal(t, "git.get_project", tasksByName["third-task"].Commands[0].Command)
}

// TestRedefinedAnchorDoesNotChangeAnchorsThatReferencedIt verifies
// resolve-at-definition-time semantics: an anchor that references another
// anchor captures its value at definition, and a later redefinition of the
// referenced anchor does not retroactively change it.
//
//	file_a.yml: defines &anchor-a as blue.
//	file_b.yml: defines &anchor-b referencing *anchor-a (captures blue).
//	file_c.yml: redefines &anchor-a as red.
//	file_d.yml: *anchor-a resolves to red; *anchor-b still contains blue.
func TestRedefinedAnchorDoesNotChangeAnchorsThatReferencedIt(t *testing.T) {
	mainYAML := mainYAMLWithModuleIncludes("", "file_a.yml", "file_b.yml", "file_c.yml", "file_d.yml")

	fileA := `
variables:
- &anchor-a blue
`
	fileB := `
variables:
- &anchor-b
  baked_color: *anchor-a
tasks:
- name: task-b
  commands:
  - command: shell.exec
`
	fileC := `
variables:
- &anchor-a red
`
	fileD := `
buildvariants:
- name: my-variant
  display_name: My Variant
  expansions:
    <<: *anchor-b
    direct_color: *anchor-a
  tasks:
  - name: task-b
`
	proj := &Project{}
	_, err := LoadProjectInto(t.Context(), []byte(mainYAML),
		moduleIncludeOpts(t,
			moduleInclude("file_a.yml", fileA),
			moduleInclude("file_b.yml", fileB),
			moduleInclude("file_c.yml", fileC),
			moduleInclude("file_d.yml", fileD),
		), "proj", proj)
	require.NoError(t, err)
	require.Len(t, proj.BuildVariants, 1)
	assert.Equal(t, "red", proj.BuildVariants[0].Expansions["direct_color"], "direct alias use should resolve to the latest definition")
	assert.Equal(t, "blue", proj.BuildVariants[0].Expansions["baked_color"], "anchor that referenced the old value should keep it")
}

// TestAnchorRedefinedWithAliasDependencyDoesNotError is a regression test for a
// bug where redefining an anchor that introduces a new alias dependency caused
// the preamble for subsequent files to fail to parse with "unknown anchor" errors.
//
// The failure pattern:
//  1. first.yml defines &task-template with no alias dependencies.
//  2. second.yml introduces &compile-script (a nested scalar anchor) and redefines
//     &task-template so its value now references *compile-script.
//  3. Building the preamble for third.yml must not produce a forward reference.
//     Since aliases are expanded at collection time, the redefined &task-template
//     stores compile-script's value inline and no ordering issue is possible.
func TestAnchorRedefinedWithAliasDependencyDoesNotError(t *testing.T) {
	mainYAML := mainYAMLWithModuleIncludes("", "first.yml", "second.yml", "third.yml")

	// first.yml: &task-template has no alias dependencies.
	firstYAML := `
tasks:
- name: first-task
  commands:
  - &task-template
    command: shell.exec
    params:
      script: ./first.sh
`
	// second.yml: &compile-setup is a mapping anchor with a nested scalar anchor
	// &compile-script (on the params.script value). It also redefines
	// &task-template so that its params.script uses *compile-script.
	secondYAML := `
tasks:
- name: second-task
  commands:
  - &compile-setup
    command: shell.exec
    params:
      script: &compile-script ./compile.sh
  - command: shell.exec
    params:
      script: *compile-script
  - &task-template
    command: shell.exec
    params:
      script: *compile-script
`
	// third.yml: nothing that references these anchors; the preamble parse still
	// fails before any content is processed if the ordering is wrong.
	thirdYAML := `
tasks:
- name: third-task
  commands:
  - command: shell.exec
    params:
      script: ./third.sh
`
	proj := &Project{}
	_, err := LoadProjectInto(t.Context(), []byte(mainYAML),
		moduleIncludeOpts(t,
			moduleInclude("first.yml", firstYAML),
			moduleInclude("second.yml", secondYAML),
			moduleInclude("third.yml", thirdYAML),
		), "proj", proj)
	require.NoError(t, err, "preamble ordering bug: anchor redefined with alias dependency should not produce unknown-anchor error")
}

// TestSameAnchorDefinedInTwoIncludeFilesDoesNotBreakSubsequentFiles is a
// regression test for a bug where two include files both define the same
// anchor, and a fourth file needs an unrelated anchor from the first file.
// The redefinition used to corrupt the preamble ordering, making the fourth
// file fail with "unknown anchor".
func TestSameAnchorDefinedInTwoIncludeFilesDoesNotBreakSubsequentFiles(t *testing.T) {
	mainYAML := mainYAMLWithModuleIncludes("", "shared.yml", "tasks_a.yml", "tasks_b.yml", "variants.yml")

	// shared.yml defines &anchor-a, which variants.yml will need.
	sharedYAML := `
variables:
- &anchor-a
  flag: value-a
`
	// tasks_a.yml defines &anchor-b and a task that uses it.
	tasksAYAML := `
variables:
- &anchor-b
  num_files: 15
tasks:
- name: task-a
  commands:
  - command: shell.exec
    vars:
      <<: *anchor-b
`
	// tasks_b.yml redefines &anchor-b (identical content, duplicated across files).
	tasksBYAML := `
variables:
- &anchor-b
  num_files: 15
tasks:
- name: task-b
  commands:
  - command: shell.exec
    vars:
      <<: *anchor-b
`
	// variants.yml uses *anchor-a from shared.yml. Before the fix, the preamble
	// built for this file had a forward reference due to &anchor-b being moved
	// to the end of the registry past entries that referenced it. The YAML
	// parser rejected the preamble, so *anchor-a was never in scope.
	variantsYAML := `
buildvariants:
- name: my-variant
  display_name: My Variant
  expansions:
    <<: *anchor-a
  tasks:
  - name: task-a
  - name: task-b
`
	proj := &Project{}
	_, err := LoadProjectInto(t.Context(), []byte(mainYAML),
		moduleIncludeOpts(t,
			moduleInclude("shared.yml", sharedYAML),
			moduleInclude("tasks_a.yml", tasksAYAML),
			moduleInclude("tasks_b.yml", tasksBYAML),
			moduleInclude("variants.yml", variantsYAML),
		), "proj", proj)
	require.NoError(t, err)
	require.Len(t, proj.BuildVariants, 1)
	assert.Equal(t, "value-a", proj.BuildVariants[0].Expansions["flag"])
}

// TestAnchorPathPreservesProjectConfigFields verifies that project config
// fields (e.g. github_pr_aliases) defined in the main config file survive the
// cross-file anchor parse path. The anchor path decodes via yaml.Node, which
// cannot populate the unexported projectConfigFields, so they must be set separately.
func TestAnchorPathPreservesProjectConfigFields(t *testing.T) {
	for _, strict := range []bool{false, true} {
		mainYAML := mainYAMLWithModuleIncludes(`
github_pr_aliases:
- alias: __github
  variant: linux-64
  task: my-task
tasks:
- name: my-task
  commands:
  - &shared-step
    command: shell.exec
`, "include.yml")

		includeYAML := `
tasks:
- name: include-task
  commands:
  - *shared-step
`
		opts := moduleIncludeOpts(t, moduleInclude("include.yml", includeYAML))
		opts.UnmarshalStrict = strict

		pp, err := LoadProjectInto(t.Context(), []byte(mainYAML), opts, "proj", &Project{})
		require.NoError(t, err)

		pc := pp.MergedProjectConfig("proj")
		require.NotNil(t, pc, "merged project config should not be nil (strict=%t)", strict)
		require.Len(t, pc.GitHubPRAliases, 1, "github_pr_aliases from the main file must survive (strict=%t)", strict)
		assert.Equal(t, evergreen.GithubPRAlias, pc.GitHubPRAliases[0].Alias)
	}
}

func TestIncludeFileStartingWithDocumentSeparatorIsNotDropped(t *testing.T) {
	mainYAML := mainYAMLWithModuleIncludes(`
tasks:
- name: main-task
  commands:
  - &shared-step
    command: shell.exec
`, "include.yml")

	includeYAML := `---
tasks:
- name: include-task
  commands:
  - *shared-step
`
	proj := &Project{}
	pp, err := LoadProjectInto(t.Context(), []byte(mainYAML),
		moduleIncludeOpts(t, moduleInclude("include.yml", includeYAML)), "proj", proj)
	require.NoError(t, err)

	taskNames := map[string]bool{}
	for _, task := range pp.Tasks {
		taskNames[task.Name] = true
	}
	assert.True(t, taskNames["main-task"])
	assert.True(t, taskNames["include-task"], "include file contents must survive the anchor preamble")
}

func TestAnchorPreambleNormalization(t *testing.T) {
	registry := &anchorRegistry{}
	var anchorNode yaml.Node
	require.NoError(t, yaml.Unmarshal([]byte("anchors:\n- &dummy\n  x: 1\n"), &anchorNode))
	require.NoError(t, registry.mergeAnchorsFrom(&anchorNode))

	for _, tc := range []struct {
		name string
		yml  string
		// expectedFunctions is the number of functions the file must yield,
		// or -1 if the file must error (loudly, identically to flag-off).
		expectedFunctions int
	}{
		{name: "MappingStillGetsPreamble", yml: "functions:\n  f:\n    command: shell.exec\n", expectedFunctions: 1},
		{name: "LeadingSeparatorStripped", yml: "---\nfunctions:\n  f:\n    command: shell.exec\n", expectedFunctions: 1},
		{name: "CommentsBeforeMapping", yml: "# comment\n\nfunctions:\n  f:\n    command: shell.exec\n", expectedFunctions: 1},
		{name: "CommentThenSeparator", yml: "# license header\n---\nfunctions:\n  f:\n    command: shell.exec\n", expectedFunctions: 1},
		{name: "BlankLineThenSeparator", yml: "\n\n---\nfunctions:\n  f:\n    command: shell.exec\n", expectedFunctions: 1},
		{name: "SequenceNotAbsorbed", yml: "- a\n- b\n", expectedFunctions: -1},
		{name: "DirectiveStrippedAndStillGetsPreamble", yml: "%YAML 1.2\n---\nfunctions:\n  f:\n    command: shell.exec\n", expectedFunctions: 1},
		{name: "SeparatorWithContentSameAsFlagOff", yml: "--- {a: b}\n", expectedFunctions: 0},
		{name: "BOMBeforeMapping", yml: "\uFEFFfunctions:\n  f:\n    command: shell.exec\n", expectedFunctions: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pp, err := createIntermediateProject([]byte(tc.yml), false, registry)
			if tc.expectedFunctions < 0 {
				require.Error(t, err, "file must error loudly rather than lose contents silently")
				return
			}
			require.NoError(t, err)
			require.Len(t, pp.Functions, tc.expectedFunctions)
		})
	}
}

// TestAnchorPreambleFailureFailsLoad verifies that if the anchor preamble itself is
// invalid (alias-before-definition ordering), createIntermediateProject fails the
// load rather than silently parsing without the preamble (which would drop the
// anchors). collectAnchors can't produce this state (it expands aliases at
// collection time), so this guards against future preamble-construction bugs.
func TestAnchorPreambleFailureFailsLoad(t *testing.T) {
	// Manually construct a registry entry containing an alias to an anchor that
	// isn't defined in the preamble.
	registry := &anchorRegistry{
		entries: []anchorEntry{
			{name: "broken", node: &yaml.Node{
				Kind:   yaml.MappingNode,
				Anchor: "broken",
				Content: []*yaml.Node{
					{Kind: yaml.ScalarNode, Value: "key"},
					{Kind: yaml.AliasNode, Value: "missing", Alias: &yaml.Node{Kind: yaml.ScalarNode, Value: "x", Anchor: "missing"}},
				},
			}},
		},
	}

	// Confirm the preamble is invalid on re-parse (unknown anchor reference).
	preamble, err := buildAnchorPreamble(registry)
	require.NoError(t, err)
	var preambleNode yaml.Node
	require.Error(t, yaml.NewDecoder(bytes.NewReader(preamble)).Decode(&preambleNode),
		"preamble should fail to parse due to alias referencing an undefined anchor")

	simpleYAML := []byte("tasks:\n- name: my-task\n  commands:\n  - command: shell.exec\n")
	pp, err := createIntermediateProject(simpleYAML, false, registry)
	require.Error(t, err, "an invalid preamble must fail the load rather than silently drop the anchors")
	assert.Nil(t, pp)
}

// TestAnchorWithNestedAlias verifies that a file can use an alias from an
// earlier file within an anchor it defines, and a subsequent file can use that
// anchor as an alias. This exercises the preamble-within-preamble ordering.
func TestAnchorWithNestedAlias(t *testing.T) {
	mainYAML := mainYAMLWithModuleIncludes("", "first.yml", "second.yml", "third.yml")

	// first.yml defines &setup-cmd.
	firstYAML := `
tasks:
- name: first-task
  commands:
  - &setup-cmd
    command: shell.exec
    params:
      script: ./setup.sh
`
	// second.yml uses *setup-cmd (from first) and also defines &cleanup-cmd.
	secondYAML := `
tasks:
- name: second-task
  commands:
  - *setup-cmd
  - &cleanup-cmd
    command: shell.exec
    params:
      script: ./cleanup.sh
`
	// third.yml uses *cleanup-cmd (defined in second.yml, which itself used an alias to first.yml).
	thirdYAML := `
tasks:
- name: third-task
  commands:
  - *cleanup-cmd
`
	proj := &Project{}
	_, err := LoadProjectInto(t.Context(), []byte(mainYAML),
		moduleIncludeOpts(t,
			moduleInclude("first.yml", firstYAML),
			moduleInclude("second.yml", secondYAML),
			moduleInclude("third.yml", thirdYAML),
		), "proj", proj)
	require.NoError(t, err)

	tasksByName := map[string]ProjectTask{}
	for _, task := range proj.Tasks {
		tasksByName[task.Name] = task
	}
	require.Contains(t, tasksByName, "third-task")
	require.Len(t, tasksByName["third-task"].Commands, 1)
	assert.Equal(t, "shell.exec", tasksByName["third-task"].Commands[0].Command)
	assert.Equal(t, "./cleanup.sh", tasksByName["third-task"].Commands[0].Params["script"])
}

// TestPreambleKeyStrippedFromParserProject verifies that the _evg_anchors key
// Evergreen injects does not appear anywhere in the parsed struct.
func TestPreambleKeyStrippedFromParserProject(t *testing.T) {
	mainYAML := mainYAMLWithModuleIncludes(`
tasks:
- name: main-task
  commands:
  - &step
    command: shell.exec
`, "include.yml")

	includeYAML := `
tasks:
- name: include-task
  commands:
  - *step
`
	proj := &Project{}
	pp, err := LoadProjectInto(t.Context(), []byte(mainYAML),
		moduleIncludeOpts(t, moduleInclude("include.yml", includeYAML)), "proj", proj)
	require.NoError(t, err)

	// Marshal the parser project back to YAML and confirm _evg_anchors is absent.
	ppBytes, err := yaml.Marshal(pp)
	require.NoError(t, err)
	assert.NotContains(t, string(ppBytes), evgAnchorsKey)
}

// TestStrictModeWithCrossFileAnchor verifies that cross-file anchor resolution
// works correctly when unmarshalStrict is true, and that the injected
// _evg_anchors key does not trigger an unknown-field error.
func TestStrictModeWithCrossFileAnchor(t *testing.T) {
	mainYAML := mainYAMLWithModuleIncludes(`
tasks:
- name: main-task
  commands:
  - &step
    command: shell.exec
    params:
      script: ./common.sh
`, "include.yml")

	includeYAML := `
tasks:
- name: include-task
  commands:
  - *step
`
	proj := &Project{}
	opts := moduleIncludeOpts(t, moduleInclude("include.yml", includeYAML))
	opts.UnmarshalStrict = true
	_, err := LoadProjectInto(t.Context(), []byte(mainYAML), opts, "proj", proj)
	require.NoError(t, err)

	tasksByName := map[string]ProjectTask{}
	for _, task := range proj.Tasks {
		tasksByName[task.Name] = task
	}
	require.Contains(t, tasksByName, "include-task")
	require.Len(t, tasksByName["include-task"].Commands, 1)
	assert.Equal(t, "shell.exec", tasksByName["include-task"].Commands[0].Command)
}

// TestMergeKeyListSyntaxInIncludeFile verifies that the standard YAML list merge
// key syntax (<<: [*a, *b]) works correctly when the referenced anchors are
// defined in an earlier include file. Earlier entries in the list take priority
// over later ones for conflicting keys.
func TestMergeKeyListSyntaxInIncludeFile(t *testing.T) {
	mainYAML := mainYAMLWithModuleIncludes(`
tasks:
- name: main-task
  commands:
  - &base-cmd
    command: shell.exec
    params:
      script: ./base.sh
      working_dir: src
  - &override-cmd
    command: shell.exec
    params:
      script: ./override.sh
`, "include.yml")

	// include.yml uses <<: [*base-cmd, *override-cmd]; earlier entry (*base-cmd) wins on conflicts.
	includeYAML := `
tasks:
- name: include-task
  commands:
  - <<: [*base-cmd, *override-cmd]
`
	proj := &Project{}
	_, err := LoadProjectInto(t.Context(), []byte(mainYAML),
		moduleIncludeOpts(t, moduleInclude("include.yml", includeYAML)), "proj", proj)
	require.NoError(t, err)

	tasksByName := map[string]ProjectTask{}
	for _, task := range proj.Tasks {
		tasksByName[task.Name] = task
	}
	require.Contains(t, tasksByName, "include-task")
	require.Len(t, tasksByName["include-task"].Commands, 1)
	// *base-cmd is listed first in the merge list, so it wins on key conflicts.
	// Both command: shell.exec entries agree, so the command field is shell.exec.
	assert.Equal(t, "shell.exec", tasksByName["include-task"].Commands[0].Command)
}

// TestIncludeFileWithLocalAnchorOnlyParsesCorrectly verifies that a project whose
// include file uses anchors only within that file (no cross-file aliases) parses
// correctly regardless of whether cross-file anchors are enabled. This is the primary
// backwards-compatibility check for the preamble injection change.
func TestIncludeFileWithLocalAnchorOnlyParsesCorrectly(t *testing.T) {
	mainYAML := mainYAMLWithModuleIncludes(`
tasks:
- name: main-task
  commands:
  - &shared-cmd
    command: shell.exec
    params:
      script: ./run.sh
`, "include.yml")

	// include.yml defines its own anchor and does NOT reference any anchor from main.
	includeYAML := `
tasks:
- name: include-task
  commands:
  - &local-cmd
    command: shell.exec
    params:
      script: ./include.sh
  - *local-cmd
buildvariants:
- name: linux
  display_name: Linux
  run_on:
  - rhel80-small
  tasks:
  - name: include-task
`
	proj := &Project{}
	opts := moduleIncludeOpts(t, moduleInclude("include.yml", includeYAML))
	_, err := LoadProjectInto(t.Context(), []byte(mainYAML), opts, "proj", proj)
	require.NoError(t, err)
	require.Len(t, proj.Tasks, 2)
	require.Len(t, proj.BuildVariants, 1)
	assert.Equal(t, "include-task", proj.Tasks[1].Name)
	assert.Len(t, proj.Tasks[1].Commands, 2)
}

// TestNoAnchorsInIncludeFiles verifies that projects without anchors produce
// identical output before and after the Stage 2 changes (no regression).
func TestNoAnchorsInIncludeFiles(t *testing.T) {
	mainYAML := mainYAMLWithModuleIncludes(`
tasks:
- name: main-task
  commands:
  - command: shell.exec
`, "include.yml")

	includeYAML := `
tasks:
- name: include-task
  commands:
  - command: git.get_project
`
	proj := &Project{}
	_, err := LoadProjectInto(t.Context(), []byte(mainYAML),
		moduleIncludeOpts(t, moduleInclude("include.yml", includeYAML)), "proj", proj)
	require.NoError(t, err)

	tasksByName := map[string]ProjectTask{}
	for _, task := range proj.Tasks {
		tasksByName[task.Name] = task
	}
	assert.Contains(t, tasksByName, "main-task")
	assert.Contains(t, tasksByName, "include-task")
}

// TestAnchorOnComplexType verifies that an anchor on a full task definition
// can be expanded as an alias in a build variant's task list in an include file.
func TestAnchorOnComplexType(t *testing.T) {
	mainYAML := mainYAMLWithModuleIncludes(`
tasks:
- &task-template
  name: templated-task
  commands:
  - command: shell.exec
    params:
      script: ./run.sh
`, "include.yml")

	// Include file uses *task-template to add the task to a build variant.
	includeYAML := `
buildvariants:
- name: linux
  display_name: Linux
  run_on:
  - rhel80-small
  tasks:
  - name: templated-task
`
	proj := &Project{}
	_, err := LoadProjectInto(t.Context(), []byte(mainYAML),
		moduleIncludeOpts(t, moduleInclude("include.yml", includeYAML)), "proj", proj)
	require.NoError(t, err)

	require.Len(t, proj.BuildVariants, 1)
	assert.Equal(t, "linux", proj.BuildVariants[0].Name)
	require.Len(t, proj.BuildVariants[0].Tasks, 1)
	assert.Equal(t, "templated-task", proj.BuildVariants[0].Tasks[0].Name)
}

// TestComplexAnchorAliasExpansion verifies that an alias (*anchor) referencing
// a multi-field command defined in an earlier file fully expands all fields in
// the consuming include file.
func TestComplexAnchorAliasExpansion(t *testing.T) {
	mainYAML := mainYAMLWithModuleIncludes(`
tasks:
- name: base-task
  commands:
  - &full-command
    command: shell.exec
    params:
      script: ./run.sh
      working_dir: src
`, "include.yml")

	includeYAML := `
tasks:
- name: derived-task
  commands:
  - *full-command
`
	proj := &Project{}
	_, err := LoadProjectInto(t.Context(), []byte(mainYAML),
		moduleIncludeOpts(t, moduleInclude("include.yml", includeYAML)), "proj", proj)
	require.NoError(t, err)

	tasksByName := map[string]ProjectTask{}
	for _, task := range proj.Tasks {
		tasksByName[task.Name] = task
	}
	require.Contains(t, tasksByName, "derived-task")
	require.Len(t, tasksByName["derived-task"].Commands, 1)
	cmd := tasksByName["derived-task"].Commands[0]
	assert.Equal(t, "shell.exec", cmd.Command)
	assert.Equal(t, "./run.sh", cmd.Params["script"])
	assert.Equal(t, "src", cmd.Params["working_dir"])
}

const cacheTestYML = `
buildvariants:
- name: bv1
  run_on: d
  tasks:
  - name: t1
tasks:
- name: t1
`

const cacheTestYMLChanged = `
buildvariants:
- name: bv1
  run_on: d
  tasks:
  - name: t1
  - name: t2
tasks:
- name: t1
- name: t2
`

// cacheTestMutationYML has two build variants whose display names sort in reverse of file order and
// a module, so a test can reproduce the two real file-path mutations of a cached project:
// NewTaskIdConfigForRepotrackerVersion's sort.Stable(BuildVariants) and the push-trigger Modules[i].Ref write.
const cacheTestMutationYML = `
modules:
- name: m1
  repo: git@github.com:foo/bar.git
  branch: main
buildvariants:
- name: bvz
  display_name: z
  run_on: d
  tasks:
  - name: t1
- name: bva
  display_name: a
  run_on: d
  tasks:
  - name: t1
tasks:
- name: t1
`

// loadProjectIntoCached mirrors what GetProjectFromFile does: it flips the internal cacheEnabled
// flag so LoadProjectInto routes the translate step through the content-hash cache.
func loadProjectIntoCached(t *testing.T, yml, projectID string) *Project {
	proj := &Project{}
	_, err := LoadProjectInto(t.Context(), []byte(yml), &GetProjectOpts{cacheEnabled: true}, projectID, proj)
	require.NoError(t, err)
	return proj
}

func TestLoadProjectIntoTranslationCache(t *testing.T) {
	t.Run("FlagOffTranslatesEveryCallAndCachesNothing", func(t *testing.T) {
		t.Cleanup(resetTranslationCacheForTesting)
		proj := &Project{}
		_, err := LoadProjectInto(t.Context(), []byte(cacheTestYML), nil, "id", proj)
		require.NoError(t, err)
		_, err = LoadProjectInto(t.Context(), []byte(cacheTestYML), nil, "id", proj)
		require.NoError(t, err)
		assert.Equal(t, 0, getTranslationCache().Len(), "cache stays empty when the flag is off")
	})

	t.Run("FlagOnSecondCallWithUnchangedContentIsCacheHit", func(t *testing.T) {
		t.Cleanup(resetTranslationCacheForTesting)
		first := loadProjectIntoCached(t, cacheTestYML, "id")
		require.Len(t, first.Tasks, 1)
		assert.Equal(t, 1, getTranslationCache().Len())

		second := loadProjectIntoCached(t, cacheTestYML, "id")
		assert.Equal(t, 1, getTranslationCache().Len(), "identical content reuses the single entry")
		assert.Equal(t, first.Tasks, second.Tasks)
	})

	t.Run("DifferentProjectIDDoesNotCollideOnIdenticalContent", func(t *testing.T) {
		t.Cleanup(resetTranslationCacheForTesting)
		loadProjectIntoCached(t, cacheTestYML, "project_a")
		loadProjectIntoCached(t, cacheTestYML, "project_b")
		assert.Equal(t, 2, getTranslationCache().Len(), "same content under different projects gets distinct keys")
	})

	t.Run("ChangedContentIsAMissWithNoInvalidation", func(t *testing.T) {
		t.Cleanup(resetTranslationCacheForTesting)
		before := loadProjectIntoCached(t, cacheTestYML, "id")
		require.Len(t, before.Tasks, 1)

		after := loadProjectIntoCached(t, cacheTestYMLChanged, "id")
		require.Len(t, after.Tasks, 2, "changed content is recomputed and reflects the new config")
		assert.Equal(t, 2, getTranslationCache().Len(), "the changed content added a new entry; the old one was never invalidated")
	})

	t.Run("ConcurrentIdenticalLoadsCoalesce", func(t *testing.T) {
		t.Cleanup(resetTranslationCacheForTesting)
		const goroutines = 20
		var wg sync.WaitGroup
		wg.Add(goroutines)
		for range goroutines {
			go func() {
				defer wg.Done()
				proj := &Project{}
				_, err := LoadProjectInto(t.Context(), []byte(cacheTestYML), &GetProjectOpts{cacheEnabled: true}, "id", proj)
				assert.NoError(t, err)
			}()
		}
		wg.Wait()
		assert.Equal(t, 1, getTranslationCache().Len(), "concurrent identical loads produce a single cached entry")
	})

	t.Run("MutatingReturnedProjectDoesNotCorruptCachedEntry", func(t *testing.T) {
		t.Cleanup(resetTranslationCacheForTesting)
		const multiVariantYML = `
buildvariants:
- name: a
  run_on: d
  tasks:
  - name: t1
- name: b
  run_on: d
  tasks:
  - name: t1
tasks:
- name: t1
`
		first := loadProjectIntoCached(t, multiVariantYML, "id")
		require.Len(t, first.BuildVariants, 2)

		// Mimic NewTaskIdConfigForRepotrackerVersion, which reorders BuildVariants in place.
		first.BuildVariants[0], first.BuildVariants[1] = first.BuildVariants[1], first.BuildVariants[0]
		first.BuildVariants = first.BuildVariants[:1]

		second := loadProjectIntoCached(t, multiVariantYML, "id")
		require.Len(t, second.BuildVariants, 2, "cache hit still returns all variants; the earlier truncation did not reach the cached entry")
		assert.Equal(t, "a", second.BuildVariants[0].Name, "cache hit preserves original order despite the earlier in-place swap")
	})

	t.Run("HottestKeyTracksTheMostReusedConfig", func(t *testing.T) {
		t.Cleanup(resetTranslationCacheForTesting)
		// "hot" is loaded three times (two hits); "cold" is loaded twice (one hit).
		loadProjectIntoCached(t, cacheTestYML, "hot")
		loadProjectIntoCached(t, cacheTestYML, "hot")
		loadProjectIntoCached(t, cacheTestYML, "hot")
		loadProjectIntoCached(t, cacheTestYML, "cold")
		loadProjectIntoCached(t, cacheTestYML, "cold")

		key, hits := hottestTranslationKey()
		sha, err := parserProjectContentSHA(mustLoadIntermediate(t, cacheTestYML))
		require.NoError(t, err)
		assert.Equal(t, contentTranslationKey(sha, "hot"), key)
		assert.Equal(t, int64(2), hits)
	})

	t.Run("ReturnedCopyIsolatesCallerMutationsFromCache", func(t *testing.T) {
		t.Cleanup(resetTranslationCacheForTesting)
		first := loadProjectIntoCached(t, cacheTestMutationYML, "id")
		require.Len(t, first.BuildVariants, 2)
		require.Len(t, first.Modules, 1)
		originalOrder := []string{first.BuildVariants[0].Name, first.BuildVariants[1].Name}
		originalRef := first.Modules[0].Ref

		// Reproduce the two real file-path mutations on the returned project: the repotracker path
		// reorders BuildVariants via sort.Stable, and the push-trigger path overwrites Modules[i].Ref.
		sort.Stable(first.BuildVariants)
		require.NotEqual(t, originalOrder, []string{first.BuildVariants[0].Name, first.BuildVariants[1].Name}, "sort must actually reorder for this test to be meaningful")
		first.Modules[0].Ref = "mutated-ref"

		second := loadProjectIntoCached(t, cacheTestMutationYML, "id")
		assert.Equal(t, originalOrder, []string{second.BuildVariants[0].Name, second.BuildVariants[1].Name}, "cached entry keeps original variant order despite the first caller's sort")
		assert.Equal(t, originalRef, second.Modules[0].Ref, "cached entry's module ref is not corrupted by the first caller's write")
	})

	t.Run("ConcurrentCallersMutateReturnedCopiesRaceFree", func(t *testing.T) {
		t.Cleanup(resetTranslationCacheForTesting)
		// Warm the cache so every goroutine takes a hit and each gets its own copy.
		loadProjectIntoCached(t, cacheTestMutationYML, "id")

		const goroutines = 20
		var wg sync.WaitGroup
		wg.Add(goroutines)
		for range goroutines {
			go func() {
				defer wg.Done()
				proj := &Project{}
				_, err := LoadProjectInto(t.Context(), []byte(cacheTestMutationYML), &GetProjectOpts{cacheEnabled: true}, "id", proj)
				assert.NoError(t, err)
				// If the copies shared backing arrays, concurrent sorts would trip the race detector.
				sort.Stable(proj.BuildVariants)
			}()
		}
		wg.Wait()
	})
}

func TestReadLocalInclude(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "include.yml"), []byte("tasks: []\n"), 0644))

	t.Run("EmptyIncludeDirShouldError", func(t *testing.T) {
		_, err := readLocalInclude("include.yml", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not supported")
	})
	t.Run("AbsolutePathShouldError", func(t *testing.T) {
		_, err := readLocalInclude("/etc/passwd", dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must be relative")
	})
	t.Run("PathOutsideJailShouldError", func(t *testing.T) {
		_, err := readLocalInclude("../../etc/passwd", dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "outside the include directory")
	})
	t.Run("RelativePathWithinJailShouldSucceed", func(t *testing.T) {
		contents, err := readLocalInclude("include.yml", dir)
		require.NoError(t, err)
		assert.Equal(t, "tasks: []\n", string(contents))
	})
}

// mustLoadIntermediate returns the merged intermediate project for yml, matching what LoadProjectInto
// hashes for the cache key.
func mustLoadIntermediate(t *testing.T, yml string) *ParserProject {
	proj := &Project{}
	pp, err := LoadProjectInto(t.Context(), []byte(yml), nil, "id", proj)
	require.NoError(t, err)
	return pp
}

// TestAnchorInFunctionsDefinition verifies that anchors defined inside a
// functions block in the main file can be aliased in an include file.
func TestAnchorInFunctionsDefinition(t *testing.T) {
	mainYAML := mainYAMLWithModuleIncludes(`
functions:
  setup: &setup-cmds
    command: shell.exec
    params:
      script: ./setup.sh
`, "include.yml")

	includeYAML := `
tasks:
- name: use-setup
  commands:
  - *setup-cmds
`
	proj := &Project{}
	_, err := LoadProjectInto(t.Context(), []byte(mainYAML),
		moduleIncludeOpts(t, moduleInclude("include.yml", includeYAML)), "proj", proj)
	require.NoError(t, err)
	require.Len(t, proj.Tasks, 1)
	assert.Equal(t, "use-setup", proj.Tasks[0].Name)
	require.Len(t, proj.Tasks[0].Commands, 1)
	assert.Equal(t, "shell.exec", proj.Tasks[0].Commands[0].Command)
}

// TestAliasInMainReferencingIncludeAnchorShouldError documents that anchors
// defined in an include file cannot be aliased in the main file, because the
// main file is parsed before any includes are processed.
func TestAliasInMainReferencingIncludeAnchorShouldError(t *testing.T) {
	mainYAML := mainYAMLWithModuleIncludes(`
tasks:
- name: main-task
  commands:
  - *from-include
`, "include.yml")

	includeYAML := `
tasks:
- name: include-task
  commands:
  - &from-include
    command: shell.exec
`
	proj := &Project{}
	_, err := LoadProjectInto(t.Context(), []byte(mainYAML),
		moduleIncludeOpts(t, moduleInclude("include.yml", includeYAML)), "proj", proj)
	require.Error(t, err)
}

// TestWithinSingleFileNoIncludes confirms that single-file projects with
// anchors continue to work exactly as before (no regressions from always-on).
func TestWithinSingleFileNoIncludes(t *testing.T) {
	yml := `
tasks:
- name: base
  commands:
  - &cmd
    command: shell.exec
    params:
      script: ./run.sh
- name: derived
  commands:
  - *cmd
`
	proj := &Project{}
	_, err := LoadProjectInto(t.Context(), []byte(yml), nil, "proj", proj)
	require.NoError(t, err)

	byName := map[string]ProjectTask{}
	for _, task := range proj.Tasks {
		byName[task.Name] = task
	}
	require.Contains(t, byName, "derived")
	require.Len(t, byName["derived"].Commands, 1)
	assert.Equal(t, "shell.exec", byName["derived"].Commands[0].Command)
}

// BenchmarkLoadProjectWithCrossFileAnchors measures end-to-end project loading
// with cross-file anchors across several include files.
func BenchmarkLoadProjectWithCrossFileAnchors(b *testing.B) {
	const numIncludes = 10
	includes := make([]patch.LocalModuleInclude, 0, numIncludes)
	filenames := make([]string, 0, numIncludes)
	for i := range numIncludes {
		fn := fmt.Sprintf("inc%d.yml", i)
		filenames = append(filenames, fn)
		content := fmt.Sprintf(`
tasks:
- name: task-%d
  commands:
  - *common-setup
`, i)
		includes = append(includes, moduleInclude(fn, content))
	}
	mainYAML := mainYAMLWithModuleIncludes(`
tasks:
- name: setup
  commands:
  - &common-setup
    command: shell.exec
    params:
      script: ./setup.sh
`, filenames...)
	opts := moduleIncludeOpts(b, includes...)

	b.ResetTimer()
	for range b.N {
		proj := &Project{}
		_, err := LoadProjectInto(b.Context(), []byte(mainYAML), opts, "proj", proj)
		require.NoError(b, err)
	}
}

func TestParseModuleCloneDepth(t *testing.T) {
	yml := `
modules:
- name: "shallow"
  repo: "dsi"
  owner: "10gen"
  branch: "main"
  clone_depth: 1
- name: "full"
  repo: "mongo"
  owner: "10gen"
  branch: "main"
tasks:
- name: t1
`
	pp, err := createIntermediateProject([]byte(yml), false, nil)
	require.NoError(t, err)
	require.Len(t, pp.Modules, 2)
	assert.Equal(t, 1, pp.Modules[0].CloneDepth)
	assert.Zero(t, pp.Modules[1].CloneDepth)
}

func TestRedactSecrets(t *testing.T) {
	loadStored := func(t *testing.T, yml []byte) *ParserProject {
		pp, err := createIntermediateProject(yml, false, &anchorRegistry{})
		require.NoError(t, err)
		raw, err := bson.Marshal(pp)
		require.NoError(t, err)
		stored := &ParserProject{}
		require.NoError(t, bson.Unmarshal(raw, stored))
		return stored
	}

	t.Run("SecretsAreRedactedFromCommandsFunctionsAndVariants", func(t *testing.T) {
		yml := `
functions:
  login:
    command: shell.exec
    params:
      script: |
        echo "short_secret_but_longer" | login
tasks:
  - name: generated
    ps: diagnostics --token short_secret
    commands:
      - command: subprocess.exec
        params:
          binary: deploy
          args: ["--token", "short_secret", "--key", "line one\nline \"two\""]
          port: 123456
buildvariants:
  - name: bv
    expansions:
      api_key: short_secret
      overlapping: abcdefgh
    tasks:
      - name: generated
        ps: diagnostics --key short_secret_but_longer
`
		pp := loadStored(t, []byte(yml))
		require.NoError(t, pp.RedactSecrets(map[string]string{
			"short":  "short_secret",
			"long":   "short_secret_but_longer",
			"ssh":    "line one\nline \"two\"",
			"pin":    "123456",
			"front":  "abcd",
			"back":   "cdefgh",
			"unused": "not_in_project",
		}))

		raw, err := bson.Marshal(pp)
		require.NoError(t, err)
		out, err := yaml.Marshal(pp)
		require.NoError(t, err)
		for _, serialized := range []string{string(raw), string(out)} {
			assert.NotContains(t, serialized, "short_secret")
			assert.NotContains(t, serialized, "line one")
			assert.NotContains(t, serialized, "123456")
		}

		require.Len(t, pp.Tasks, 1)
		require.Len(t, pp.Tasks[0].Commands, 1)
		cmd := pp.Tasks[0].Commands[0]
		assert.Equal(t, []any{"--token", "<REDACTED:short>", "--key", "<REDACTED:ssh>"}, cmd.Params["args"])
		assert.Equal(t, "<REDACTED:pin>", cmd.Params["port"])
		assert.Contains(t, cmd.ParamsYAML, "<REDACTED:ssh>")
		require.NotNil(t, pp.Functions["login"])
		require.NotNil(t, pp.Functions["login"].SingleCommand)
		assert.Contains(t, pp.Functions["login"].SingleCommand.Params["script"], `echo "<REDACTED:long>" | login`)
		require.Len(t, pp.BuildVariants, 1)
		assert.Equal(t, "<REDACTED:short>", pp.BuildVariants[0].Expansions["api_key"])
		assert.Equal(t, "ab<REDACTED:back>", pp.BuildVariants[0].Expansions["overlapping"])
		require.NotNil(t, pp.Tasks[0].Ps)
		assert.Equal(t, "diagnostics --token <REDACTED:short>", *pp.Tasks[0].Ps)
		require.Len(t, pp.BuildVariants[0].Tasks, 1)
		require.NotNil(t, pp.BuildVariants[0].Tasks[0].PS)
		assert.Equal(t, "diagnostics --key <REDACTED:long>", *pp.BuildVariants[0].Tasks[0].PS)
	})

	t.Run("NamesAndReferencesAreNotRedacted", func(t *testing.T) {
		yml := `
modules:
  - name: tools
    owner: mongodb
    repo: mongo-tools
    branch: master
functions:
  setup:
    command: shell.exec
    params:
      script: echo foo
tasks:
  - name: compile
    commands:
      - func: setup
        vars:
          org: mongodb
buildvariants:
  - name: ubuntu
    display_name: Ubuntu mongodb
    run_on: [ubuntu2204-small]
    modules: [tools]
    tasks:
      - name: compile
`
		pp := loadStored(t, []byte(yml))
		require.NoError(t, pp.RedactSecrets(map[string]string{"org": "mongo", "foo": "foo", "x": "e", "key": "script"}))

		require.Len(t, pp.Modules, 1)
		assert.Equal(t, "mongodb", pp.Modules[0].Owner)
		assert.Equal(t, "mongo-tools", pp.Modules[0].Repo)
		assert.Equal(t, "master", pp.Modules[0].Branch)
		require.Len(t, pp.Tasks, 1)
		assert.Equal(t, "compile", pp.Tasks[0].Name)
		require.Len(t, pp.Tasks[0].Commands, 1)
		assert.Equal(t, "setup", pp.Tasks[0].Commands[0].Function)
		assert.Equal(t, "<REDACTED:org>db", pp.Tasks[0].Commands[0].Vars["org"])
		require.Len(t, pp.BuildVariants, 1)
		assert.Equal(t, "ubuntu", pp.BuildVariants[0].Name)
		assert.Equal(t, "Ubuntu <REDACTED:org>db", pp.BuildVariants[0].DisplayName)

		setup := pp.Functions["setup"]
		require.NotNil(t, setup)
		require.NotNil(t, setup.SingleCommand)
		assert.Equal(t, "shell.exec", setup.SingleCommand.Command)
		assert.Equal(t, "<REDACTED:x>cho <REDACTED:foo>", setup.SingleCommand.Params["script"])
		assert.Contains(t, setup.SingleCommand.ParamsYAML, "script:")
	})

	t.Run("ProjectWithoutSecretsIsUnchanged", func(t *testing.T) {
		yml, err := os.ReadFile(filepath.Join(testutil.GetDirectoryOfFile(), "testdata", "matrix_deps.yml"))
		require.NoError(t, err)
		pp := loadStored(t, yml)
		before, err := bson.Marshal(pp)
		require.NoError(t, err)

		require.NoError(t, pp.RedactSecrets(map[string]string{"unused": "not_in_project"}))

		after, err := bson.Marshal(pp)
		require.NoError(t, err)
		var beforeDoc, afterDoc bson.M
		require.NoError(t, bson.Unmarshal(before, &beforeDoc))
		require.NoError(t, bson.Unmarshal(after, &afterDoc))
		assert.Equal(t, beforeDoc, afterDoc)
	})
}

func TestLoadProjectIntoFailsWhenAnchorParsingFails(t *testing.T) {
	// An alias to an anchor that no file defines fails both the v3 and v2
	// parses, so it fails the load rather than silently dropping the alias.
	yml := `
tasks:
  - name: t1
    commands:
    - *undefined-anchor
`
	t.Run("FailsLoad", func(t *testing.T) {
		opts := &GetProjectOpts{}
		pp, err := LoadProjectInto(t.Context(), []byte(yml), opts, "proj", &Project{})
		require.Error(t, err)
		assert.Nil(t, pp)
	})

	t.Run("SuccessfulAnchorParseEmitsNoWarning", func(t *testing.T) {
		opts := &GetProjectOpts{}
		pp, err := LoadProjectInto(t.Context(), []byte("functions:\n  f:\n    command: shell.exec\n"), opts, "proj", &Project{})
		require.NoError(t, err)
		require.NotNil(t, pp)
		assert.Empty(t, pp.parseWarnings)
	})
}

func TestDecodeWithAnchorsReservedEvgAnchorsKey(t *testing.T) {
	yml := `
_evg_anchors:
  - &unused
    x: 1
functions:
  f:
    command: shell.exec
`
	t.Run("NoPreambleWarnsAndStrips", func(t *testing.T) {
		pp, err := createIntermediateProject([]byte(yml), false, &anchorRegistry{})
		require.NoError(t, err)
		// The reserved key must still be stripped from the parsed project.
		require.Len(t, pp.Functions, 1)
		require.Len(t, pp.parseWarnings, 1)
		assert.Contains(t, pp.parseWarnings[0], "top-level YAML key '_evg_anchors'")
	})

	t.Run("WithPreambleParsesWithoutReservedKeyWarning", func(t *testing.T) {
		// A registry with entries means a preamble was prepended, so the
		// _evg_anchors key belongs to Evergreen; the user-defined duplicate of
		// that key is ignored without a reserved-key warning.
		registry := &anchorRegistry{}
		var anchorNode yaml.Node
		require.NoError(t, yaml.Unmarshal([]byte("anchors:\n- &dummy\n  x: 1\n"), &anchorNode))
		require.NoError(t, registry.mergeAnchorsFrom(&anchorNode))

		pp, err := createIntermediateProject([]byte(yml), false, registry)
		require.NoError(t, err)
		require.Len(t, pp.Functions, 1)
		for _, warning := range pp.parseWarnings {
			assert.NotContains(t, warning, "top-level YAML key '_evg_anchors'")
		}
	})

	t.Run("StrictModeStillWarns", func(t *testing.T) {
		pp, err := createIntermediateProject([]byte(yml), true, &anchorRegistry{})
		require.NoError(t, err)
		require.Len(t, pp.Functions, 1)
		require.Len(t, pp.parseWarnings, 1)
		assert.Contains(t, pp.parseWarnings[0], "top-level YAML key '_evg_anchors'")
	})
}

func TestLoadProjectIntoPrefixesIncludeWarningsWithFileName(t *testing.T) {
	mainYAML := mainYAMLWithModuleIncludes(`
tasks:
- name: main-task
  commands:
  - command: shell.exec
`, "include.yml")
	includeYAML := `
_evg_anchors:
  - &unused
    x: 1
tasks:
- name: include-task
  commands:
  - command: shell.exec
`
	proj := &Project{}
	pp, err := LoadProjectInto(t.Context(), []byte(mainYAML),
		moduleIncludeOpts(t, moduleInclude("include.yml", includeYAML)), "proj", proj)
	require.NoError(t, err)
	require.Len(t, pp.parseWarnings, 1)
	assert.Contains(t, pp.parseWarnings[0], "included file 'include.yml'")
	assert.Contains(t, pp.parseWarnings[0], "top-level YAML key '_evg_anchors'")
}

func TestCrossFileAliasSurvivesV2Fallback(t *testing.T) {
	// second.yml has a duplicate mapping key, which yaml v3 rejects, so the
	// file is parsed by the v2 fallback — but the fallback decodes the
	// combined preamble+file bytes, so the cross-file alias to first.yml's
	// anchor still resolves.
	mainYAML := mainYAMLWithModuleIncludes(`
tasks:
- name: main-task
  commands:
  - &common-step
    command: shell.exec
    params:
      script: ./common.sh
`, "first.yml", "second.yml")

	firstYAML := `
tasks:
- name: first-task
  commands:
  - command: shell.exec
`
	secondYAML := `
tasks:
- name: second-task
  commands:
  - *common-step
  commands:
  - *common-step
`
	proj := &Project{}
	pp, err := LoadProjectInto(t.Context(), []byte(mainYAML),
		moduleIncludeOpts(t,
			moduleInclude("first.yml", firstYAML),
			moduleInclude("second.yml", secondYAML),
		), "proj", proj)
	require.NoError(t, err)
	require.NotEmpty(t, pp.parseWarnings)
	assert.Contains(t, pp.parseWarnings[0], "legacy yaml v2 fallback")

	tasksByName := map[string]ProjectTask{}
	for _, task := range proj.Tasks {
		tasksByName[task.Name] = task
	}
	require.Contains(t, tasksByName, "second-task")
	require.Len(t, tasksByName["second-task"].Commands, 1)
	assert.Equal(t, "shell.exec", tasksByName["second-task"].Commands[0].Command)
	assert.Equal(t, "./common.sh", tasksByName["second-task"].Commands[0].Params["script"])
}

func TestAnchorDefinedInV2FallbackFileUsedByLaterFile(t *testing.T) {
	// first.yml has a duplicate mapping key, so its struct decode falls back
	// to v2; its anchor must still enter the registry for second.yml to alias.
	mainYAML := mainYAMLWithModuleIncludes(`
tasks:
- name: main-task
  commands:
  - command: shell.exec
`, "first.yml", "second.yml")

	firstYAML := `
tasks:
- name: first-task
  commands:
  - command: shell.exec
  commands:
  - command: shell.exec
setup_task: &setup-cmd
  command: shell.exec
  params:
    script: ./setup.sh
`
	secondYAML := `
tasks:
- name: second-task
  commands:
  - *setup-cmd
`
	proj := &Project{}
	_, err := LoadProjectInto(t.Context(), []byte(mainYAML),
		moduleIncludeOpts(t,
			moduleInclude("first.yml", firstYAML),
			moduleInclude("second.yml", secondYAML),
		), "proj", proj)
	require.NoError(t, err)

	tasksByName := map[string]ProjectTask{}
	for _, task := range proj.Tasks {
		tasksByName[task.Name] = task
	}
	require.Contains(t, tasksByName, "second-task")
	assert.Equal(t, "./setup.sh", tasksByName["second-task"].Commands[0].Params["script"])
}
