package data

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/db"
	mgobson "github.com/evergreen-ci/evergreen/db/mgo/bson"
	"github.com/evergreen-ci/evergreen/model"
	dbModel "github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/evergreen/model/user"
	"github.com/evergreen-ci/evergreen/testutil"
	"github.com/evergreen-ci/gimlet"
	"github.com/google/go-github/v70/github"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

////////////////////////////////////////////////////////////////////////
//
// Tests for fetch patch by project route

type PatchConnectorFetchByProjectSuite struct {
	time     time.Time
	setup    func() error
	teardown func() error
	suite.Suite
}

func TestPatchConnectorFetchByProjectSuite(t *testing.T) {
	s := new(PatchConnectorFetchByProjectSuite)
	suite.Run(t, s)
}

func (s *PatchConnectorFetchByProjectSuite) SetupSuite() {
	s.NoError(db.ClearCollections(patch.Collection, dbModel.ProjectRefCollection))
	s.setup = func() error {
		s.time = time.Date(2009, time.November, 10, 23, 0, 0, 0, time.Local)

		proj1 := "project1"
		proj1Identifier := "project_one"
		proj2 := "project2"
		proj2Identifier := "project_two"
		proj3 := "project3"
		proj3Identifier := "project_three"
		proj4 := "project4"
		proj4Identifier := "project_four"
		nowPlus2 := s.time.Add(time.Second * 2)
		nowPlus4 := s.time.Add(time.Second * 4)
		nowPlus6 := s.time.Add(time.Second * 6)
		nowPlus8 := s.time.Add(time.Second * 8)
		nowPlus10 := s.time.Add(time.Second * 10)
		nowPlus12 := s.time.Add(time.Second * 12)
		projects := []dbModel.ProjectRef{
			{
				Id:         proj1,
				Identifier: proj1Identifier,
			},
			{
				Id:         proj2,
				Identifier: proj2Identifier,
			},
			{
				Id:         proj3,
				Identifier: proj3Identifier,
			},
			{
				Id:         proj4,
				Identifier: proj4Identifier,
			},
		}
		patches := []patch.Patch{
			{Project: proj1, CreateTime: s.time},
			{Project: proj2, CreateTime: nowPlus2},
			{Project: proj1, CreateTime: nowPlus4},
			{Project: proj1, CreateTime: nowPlus6},
			{Project: proj2, CreateTime: nowPlus8},
			{Project: proj1, CreateTime: nowPlus10},
			{Project: proj3, CreateTime: nowPlus12},
		}
		for _, p := range patches {
			s.NoError(p.Insert(s.T().Context()))
		}
		for _, proj := range projects {
			s.NoError(proj.Insert(s.T().Context()))
		}

		return nil
	}

	s.teardown = func() error { return db.Clear(patch.Collection) }
	s.Require().NoError(s.setup())
}

func (s *PatchConnectorFetchByProjectSuite) TearDownSuite() {
	s.Require().NoError(s.teardown())
}

func (s *PatchConnectorFetchByProjectSuite) TestFetchTooManyAsc() {
	patches, err := FindPatchesByProject(s.T().Context(), "project2", s.time.Add(time.Second*10), 3)
	s.NoError(err)
	s.NotNil(patches)
	if s.Len(patches, 2) {
		s.Equal("project2", *patches[0].ProjectId)
		s.Equal("project2", *patches[1].ProjectId)
		s.True(patches[1].CreateTime.Before(*patches[0].CreateTime))
	}
}

func (s *PatchConnectorFetchByProjectSuite) TestFetchTooManyDesc() {
	patches, err := FindPatchesByProject(s.T().Context(), "project2", s.time.Add(time.Second*10), 3)
	s.NoError(err)
	s.NotNil(patches)
	if s.Len(patches, 2) {
		s.Equal("project2", *patches[0].ProjectId)
		s.Equal("project2", *patches[1].ProjectId)
		s.True(patches[0].CreateTime.After(*patches[1].CreateTime))
	}
}

func (s *PatchConnectorFetchByProjectSuite) TestFetchExactNumber() {
	patches, err := FindPatchesByProject(s.T().Context(), "project2", s.time.Add(time.Second*10), 1)
	s.NoError(err)
	s.NotNil(patches)

	s.Len(patches, 1)
	s.Equal("project2", *patches[0].ProjectId)
}

func (s *PatchConnectorFetchByProjectSuite) TestFetchTooFew() {
	patches, err := FindPatchesByProject(s.T().Context(), "project1", s.time.Add(time.Second*10), 1)
	s.NoError(err)
	s.NotNil(patches)
	s.Len(patches, 1)
	s.Equal(s.time.Add(time.Second*10), *patches[0].CreateTime)
}

func (s *PatchConnectorFetchByProjectSuite) TestProjectNonexistentFail() {
	_, err := FindPatchesByProject(s.T().Context(), "zzz", s.time, 1)
	s.Error(err)
}

func (s *PatchConnectorFetchByProjectSuite) TestEmptyPatchesOkay() {
	patches, err := FindPatchesByProject(s.T().Context(), "project4", s.time, 1)
	s.NoError(err)
	s.Empty(patches)
}

func (s *PatchConnectorFetchByProjectSuite) TestFetchKeyWithinBound() {
	patches, err := FindPatchesByProject(s.T().Context(), "project1", s.time.Add(time.Second*6), 1)
	s.NoError(err)
	s.NotNil(patches)
	s.Len(patches, 1)
	s.Equal(s.time.Add(time.Second*6), *patches[0].CreateTime)
}

func (s *PatchConnectorFetchByProjectSuite) TestFetchKeyOutOfBound() {
	patches, err := FindPatchesByProject(s.T().Context(), "project1", s.time.Add(-time.Hour), 1)
	s.NoError(err)
	s.Empty(patches)
}

func (s *PatchConnectorFetchByProjectSuite) TestFindPatchesByIdentifier() {
	patches, err := FindPatchesByProject(s.T().Context(), "project_three", s.time.Add(time.Second*14), 1)
	s.NoError(err)
	s.NotNil(patches)
	s.Len(patches, 1)
	s.Equal("project3", *patches[0].ProjectId)
}

////////////////////////////////////////////////////////////////////////
//
// Tests for fetch patch by id route

type PatchConnectorFetchByIdSuite struct {
	objIds   []string
	setup    func() error
	teardown func() error
	suite.Suite
}

func TestPatchConnectorFetchByIdSuite(t *testing.T) {
	s := new(PatchConnectorFetchByIdSuite)
	suite.Run(t, s)
}

func (s *PatchConnectorFetchByIdSuite) SetupSuite() {
	s.NoError(db.ClearCollections(patch.Collection, dbModel.ProjectRefCollection, dbModel.VersionCollection, model.ProjectRefCollection))
	s.setup = func() error {
		projectRef := model.ProjectRef{
			Id:         "project_id",
			Identifier: "project_identifier",
		}
		s.NoError(projectRef.Insert(s.T().Context()))

		version := dbModel.Version{
			Id: "version1",
		}
		s.NoError(version.Insert(s.T().Context()))

		s.objIds = []string{"aabbccddeeff001122334455", "aabbccddeeff001122334456"}
		patches := []patch.Patch{
			{Id: patch.NewId(s.objIds[0]), Project: projectRef.Id},
			{Id: patch.NewId(s.objIds[1]), Project: projectRef.Id},
		}

		for _, p := range patches {
			if err := p.Insert(s.T().Context()); err != nil {
				return err
			}
		}

		return nil
	}

	s.teardown = func() error {
		return db.Clear(patch.Collection)
	}

	s.Require().NoError(s.setup())
}

func (s *PatchConnectorFetchByIdSuite) TearDownSuite() {
	s.Require().NoError(s.teardown())
}

func (s *PatchConnectorFetchByIdSuite) TestFetchById() {
	p, err := FindPatchById(s.T().Context(), s.objIds[0])
	s.Require().NoError(err)
	s.Require().NotNil(p)
	s.Equal(s.objIds[0], *p.Id)
}

func (s *PatchConnectorFetchByIdSuite) TestFetchByIdFail() {
	newId := mgobson.NewObjectId()
	for _, i := range s.objIds {
		s.NotEqual(newId, i)
	}
	p, err := FindPatchById(s.T().Context(), newId.Hex())
	s.Error(err)
	s.Nil(p)
}

////////////////////////////////////////////////////////////////////////
//
// Tests for abort patch by id route

type PatchConnectorAbortByIdSuite struct {
	objIds   []string
	setup    func() error
	teardown func() error
	prBody   []byte

	suite.Suite
}

func TestPatchConnectorAbortByIdSuite(t *testing.T) {
	s := new(PatchConnectorAbortByIdSuite)
	suite.Run(t, s)
}

func (s *PatchConnectorAbortByIdSuite) SetupSuite() {
	s.NoError(db.ClearCollections(patch.Collection, dbModel.ProjectRefCollection, dbModel.VersionCollection, model.ProjectRefCollection))
	s.setup = func() error {
		projectRef := model.ProjectRef{
			Id:         "project_id",
			Identifier: "project_identifier",
		}
		s.NoError(projectRef.Insert(s.T().Context()))

		version := dbModel.Version{
			Id: "version1",
		}
		s.NoError(version.Insert(s.T().Context()))
		s.objIds = []string{"aabbccddeeff001122334455", "aabbccddeeff001122334456"}
		patches := []patch.Patch{
			{Id: patch.NewId(s.objIds[0]), Version: version.Id, Project: projectRef.Id},
			{Id: patch.NewId(s.objIds[1]), Project: projectRef.Id},
		}
		for _, p := range patches {
			s.NoError(p.Insert(s.T().Context()))
		}

		return nil
	}

	s.teardown = func() error { return nil }

	s.Require().NoError(s.setup())
	var err error
	s.prBody, err = os.ReadFile(filepath.Join(testutil.GetDirectoryOfFile(), "..", "route", "testdata", "pull_request.json"))
	s.NoError(err)
	s.Len(s.prBody, 32977)
}

func (s *PatchConnectorAbortByIdSuite) TearDownSuite() {
	s.Require().NoError(s.teardown())
}

func (s *PatchConnectorAbortByIdSuite) TestAbortByPullRequest() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	eventInterface, err := github.ParseWebHook("pull_request", s.prBody)
	s.NoError(err)
	event, ok := eventInterface.(*github.PullRequestEvent)
	s.True(ok)
	s.Contains(AbortPatchesFromPullRequest(ctx, event).Error(), "pull request data is malformed")

	now := github.Timestamp{
		Time: time.Now().Round(time.Millisecond),
	}
	event.PullRequest.ClosedAt = &now
	s.NoError(AbortPatchesFromPullRequest(ctx, event))
}

func (s *PatchConnectorAbortByIdSuite) TestVerifyPullRequestEventForAbort() {
	eventInterface, err := github.ParseWebHook("pull_request", s.prBody)
	s.NoError(err)
	event, ok := eventInterface.(*github.PullRequestEvent)
	s.True(ok)
	owner, repo, err := verifyPullRequestEventForAbort(event)
	s.Empty(owner)
	s.Empty(repo)
	s.Require().NotNil(err)
	s.Contains(err.Error(), "pull request data is malformed")

	now := github.Timestamp{
		Time: time.Now().Round(time.Millisecond),
	}
	event.PullRequest.ClosedAt = &now
	event.Repo.FullName = github.String("somethingmalformed")
	owner, repo, err = verifyPullRequestEventForAbort(event)
	s.Error(err)
	s.Empty(owner)
	s.Empty(repo)

	event.Repo.FullName = github.String("baxterthehacker/public-repo")
	owner, repo, err = verifyPullRequestEventForAbort(event)
	s.NoError(err)
	s.Equal("baxterthehacker", owner)
	s.Equal("public-repo", repo)
}

////////////////////////////////////////////////////////////////////////
//
// Tests for change patch status route

type PatchConnectorChangeStatusSuite struct {
	objIds   []string
	DB       bool
	setup    func() error
	teardown func() error
	suite.Suite
}

func TestPatchConnectorChangeStatusSuite(t *testing.T) {
	s := new(PatchConnectorChangeStatusSuite)
	suite.Run(t, s)
}

func (s *PatchConnectorChangeStatusSuite) SetupSuite() {
	s.NoError(db.ClearCollections(patch.Collection, dbModel.ProjectRefCollection, task.Collection, dbModel.VersionCollection, model.ProjectRefCollection))
	s.setup = func() error {
		s.objIds = []string{"aabbccddeeff001122334455", "aabbccddeeff001122334456"}

		projectRef := model.ProjectRef{
			Id:         "project_id",
			Identifier: "project_identifier",
		}
		s.NoError(projectRef.Insert(s.T().Context()))

		patches := []*patch.Patch{
			{Id: patch.NewId(s.objIds[0]), Version: s.objIds[0], Project: projectRef.Id},
			{Id: patch.NewId(s.objIds[1]), Version: s.objIds[1], Project: projectRef.Id},
		}
		task := task.Task{
			Id:      "t1",
			Version: s.objIds[0],
		}
		s.NoError(task.Insert(s.T().Context()))
		for _, p := range patches {
			s.NoError(p.Insert(s.T().Context()))
		}
		for _, id := range s.objIds {
			version := dbModel.Version{
				Id: id,
			}
			s.NoError(version.Insert(s.T().Context()))
		}

		return nil
	}

	s.teardown = func() error {
		return db.Clear(patch.Collection)
	}

	s.Require().NoError(s.setup())
}

func (s *PatchConnectorChangeStatusSuite) TearDownSuite() {
	s.Require().NoError(s.teardown())
}

func (s *PatchConnectorChangeStatusSuite) TestSetActivation() {
	err := SetPatchActivated(context.Background(), s.objIds[0], "user1", true)
	s.NoError(err)
	p, err := FindPatchById(s.T().Context(), s.objIds[0])
	s.NoError(err)
	s.Require().NotNil(p)
	s.True(p.Activated)

	err = SetPatchActivated(context.Background(), s.objIds[0], "user1", false)
	s.NoError(err)
	p, err = FindPatchById(s.T().Context(), s.objIds[0])
	s.NoError(err)
	s.False(p.Activated)

	err = SetPatchActivated(context.Background(), "aabbcccceeee001122334456", "user1", true)
	s.Error(err)
	s.Contains(err.Error(), "could not find patch")
}

////////////////////////////////////////////////////////////////////////
//
// Tests for fetch patches for current user route

type PatchConnectorFetchByUserSuite struct {
	time time.Time

	suite.Suite
}

func TestPatchConnectorFetchByUserSuite(t *testing.T) {
	s := new(PatchConnectorFetchByUserSuite)
	suite.Run(t, s)
}

func (s *PatchConnectorFetchByUserSuite) SetupSuite() {
	s.NoError(db.ClearCollections(patch.Collection, model.ProjectRefCollection))
	projectRef := model.ProjectRef{
		Id:         "project_id",
		Identifier: "project_identifier",
	}
	s.NoError(projectRef.Insert(s.T().Context()))

	s.time = time.Date(2009, time.November, 10, 23, 0, 0, 0, time.Local)
	user1 := "user1"
	user2 := "user2"
	nowPlus2 := s.time.Add(time.Second * 2)
	nowPlus4 := s.time.Add(time.Second * 4)
	nowPlus6 := s.time.Add(time.Second * 6)
	nowPlus8 := s.time.Add(time.Second * 8)
	nowPlus10 := s.time.Add(time.Second * 10)
	patches := []patch.Patch{
		{Author: user1, CreateTime: s.time, Project: projectRef.Id},
		{Author: user2, CreateTime: nowPlus2, Project: projectRef.Id},
		{Author: user1, CreateTime: nowPlus4, Project: projectRef.Id},
		{Author: user1, CreateTime: nowPlus6, Project: projectRef.Id},
		{Author: user2, CreateTime: nowPlus8, Project: projectRef.Id},
		{Author: user1, CreateTime: nowPlus10, Project: projectRef.Id},
	}
	for _, p := range patches {
		s.NoError(p.Insert(s.T().Context()))
	}
}

func (s *PatchConnectorFetchByUserSuite) TestFetchTooMany() {
	patches, err := FindPatchesByUser(s.T().Context(), "user2", s.time.Add(time.Second*10), 3, nil)
	s.NoError(err)
	s.NotNil(patches)
	s.Len(patches, 2)
	s.Equal("user2", *patches[0].Author)
	s.Equal("user2", *patches[1].Author)
	s.True(patches[0].CreateTime.After(*patches[1].CreateTime))
}

func (s *PatchConnectorFetchByUserSuite) TestFetchExactNumber() {
	patches, err := FindPatchesByUser(s.T().Context(), "user2", s.time.Add(time.Second*10), 1, nil)
	s.NoError(err)
	if s.NotNil(patches) && s.Len(patches, 1) {
		s.Equal("user2", *patches[0].Author)
	}
}

func (s *PatchConnectorFetchByUserSuite) TestFetchTooFew() {
	patches, err := FindPatchesByUser(s.T().Context(), "user1", s.time.Add(time.Second*10), 1, nil)
	s.NoError(err)
	s.NotNil(patches)
	s.Len(patches, 1)
	s.Equal(s.time.Add(time.Second*10), *patches[0].CreateTime)
}

func (s *PatchConnectorFetchByUserSuite) TestFetchNonexistentFail() {
	patches, err := FindPatchesByUser(s.T().Context(), "zzz", s.time, 1, nil)
	s.NoError(err)
	s.Empty(patches)
}

func (s *PatchConnectorFetchByUserSuite) TestFetchKeyWithinBound() {
	patches, err := FindPatchesByUser(s.T().Context(), "user1", s.time.Add(time.Second*6), 1, nil)
	s.NoError(err)
	s.NotNil(patches)
	s.Len(patches, 1)
	s.Equal(s.time.Add(time.Second*6), *patches[0].CreateTime)
}

func (s *PatchConnectorFetchByUserSuite) TestFetchKeyOutOfBound() {
	patches, err := FindPatchesByUser(s.T().Context(), "user1", s.time.Add(-time.Hour), 1, nil)
	s.NoError(err)
	s.Empty(patches)
}

func TestGetRawPatches(t *testing.T) {
	assert.NoError(t, db.Clear(patch.Collection))
	p := patch.Patch{
		Id:      mgobson.NewObjectId(),
		Githash: "hashbrown",
		Patches: []patch.ModulePatch{
			{ModuleName: "different", Githash: "home fries"},
		},
		LocalModuleIncludes: []patch.LocalModuleInclude{
			{
				Module:      "myModule",
				FileName:    "config.yml",
				FileContent: []byte("some yaml content"),
			},
		},
	}
	assert.NoError(t, p.Insert(t.Context()))
	raw, err := GetRawPatches(t.Context(), p.Id.Hex())
	assert.NoError(t, err)
	// Verify that we populate the raw patch patch githash regardless of whether we have changes.
	assert.Equal(t, p.Githash, raw.Patch.Githash)
	assert.Equal(t, "", raw.Patch.Name)
	require.Len(t, raw.RawModules, 1)
	assert.Equal(t, raw.RawModules[0].Name, p.Patches[0].ModuleName)
	assert.Equal(t, raw.RawModules[0].Githash, p.Patches[0].Githash)

	require.Len(t, raw.LocalModuleIncludes, 1)
	assert.Equal(t, "myModule", raw.LocalModuleIncludes[0].Module)
	assert.Equal(t, "config.yml", raw.LocalModuleIncludes[0].FileName)
	assert.Equal(t, []byte("some yaml content"), raw.LocalModuleIncludes[0].FileContent)
}

func TestUpdatePatchModule(t *testing.T) {
	require.NoError(t, db.ClearCollections(patch.Collection))
	require.NoError(t, db.ClearGridCollections(patch.GridFSPrefix))

	p := patch.Patch{
		Id:      patch.NewId("aabbccddeeff001122334499"),
		Project: "project",
		Githash: "abc123",
	}
	require.NoError(t, p.Insert(t.Context()))

	validDiff := "diff --git a/foo.txt b/foo.txt\n" +
		"index 0000000..1111111 100644\n" +
		"--- a/foo.txt\n" +
		"+++ b/foo.txt\n" +
		"@@ -1 +1 @@\n" +
		"-hello\n" +
		"+world\n"
	require.NoError(t, UpdatePatchModule(t.Context(), p.Id.Hex(), "myModule", "def456", validDiff))

	found, err := patch.FindOneId(t.Context(), p.Id.Hex())
	require.NoError(t, err)
	require.NotNil(t, found)
	require.Len(t, found.Patches, 1)
	assert.Equal(t, "myModule", found.Patches[0].ModuleName)
	assert.Equal(t, "def456", found.Patches[0].Githash)
	assert.NotEmpty(t, found.Patches[0].PatchSet.PatchFileId)

	gridFile, err := db.GetGridFile(t.Context(), patch.GridFSPrefix, found.Patches[0].PatchSet.PatchFileId)
	require.NoError(t, err)
	defer gridFile.Close()
	content, err := io.ReadAll(gridFile)
	require.NoError(t, err)
	assert.Equal(t, validDiff, string(content))
}

func TestPermittedProjectsForUserPatches(t *testing.T) {
	testutil.EnablePermissionsForTests()
	// Permissions are enabled by default in this package's tests, so restore
	// that state; disabling them on cleanup leaks into downstream authz tests.
	t.Cleanup(testutil.EnablePermissionsForTests)

	require.NoError(t, db.ClearCollections(evergreen.RoleCollection, evergreen.ScopeCollection))
	roleManager := evergreen.GetEnvironment().RoleManager()
	require.NoError(t, roleManager.AddScope(t.Context(), gimlet.Scope{
		ID:        "project_scope",
		Type:      evergreen.ProjectResourceType,
		Resources: []string{"project_id"},
	}))
	require.NoError(t, roleManager.UpdateRole(t.Context(), gimlet.Role{
		ID:    "view_project",
		Scope: "project_scope",
		Permissions: gimlet.Permissions{
			evergreen.PermissionTasks: evergreen.TasksView.Value,
		},
	}))
	require.NoError(t, roleManager.AddScope(t.Context(), gimlet.Scope{
		ID:        "superuser_scope",
		Type:      evergreen.SuperUserResourceType,
		Resources: []string{evergreen.SuperUserPermissionsID},
	}))
	require.NoError(t, roleManager.UpdateRole(t.Context(), gimlet.Role{
		ID:    "superuser_role",
		Scope: "superuser_scope",
		Permissions: gimlet.Permissions{
			evergreen.PermissionProjectCreate: evergreen.ProjectCreate.Value,
		},
	}))

	for tName, tCase := range map[string]struct {
		callerRoles []string
		authorID    string
		expected    []string
	}{
		"CallerListingOwnPatchesIsUnrestricted": {
			callerRoles: []string{},
			authorID:    "caller",
			expected:    nil,
		},
		"SuperUserIsUnrestricted": {
			callerRoles: []string{"superuser_role"},
			authorID:    "other",
			expected:    nil,
		},
		"CallerWithProjectRoleGetsViewableProjects": {
			callerRoles: []string{"view_project"},
			authorID:    "other",
			expected:    []string{"project_id"},
		},
		"CallerWithNoRolesGetsEmptyNonNil": {
			callerRoles: []string{},
			authorID:    "other",
			expected:    []string{},
		},
	} {
		t.Run(tName, func(t *testing.T) {
			caller := &user.DBUser{Id: "caller", SystemRoles: tCase.callerRoles}
			permitted, err := PermittedProjectsForUserPatches(t.Context(), caller, tCase.authorID)
			require.NoError(t, err)
			assert.Equal(t, tCase.expected, permitted)
		})
	}
}
