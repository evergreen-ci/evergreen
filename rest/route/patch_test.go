package route

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/db"
	mgobson "github.com/evergreen-ci/evergreen/db/mgo/bson"
	"github.com/evergreen-ci/evergreen/mock"
	serviceModel "github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/build"
	"github.com/evergreen-ci/evergreen/model/manifest"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/evergreen/model/user"
	"github.com/evergreen-ci/evergreen/rest/data"
	restModel "github.com/evergreen-ci/evergreen/rest/model"
	"github.com/evergreen-ci/evergreen/testutil"
	"github.com/evergreen-ci/evergreen/units"
	"github.com/evergreen-ci/evergreen/util"
	"github.com/evergreen-ci/gimlet"
	"github.com/evergreen-ci/utility"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

////////////////////////////////////////////////////////////////////////
//
// Tests for fetch patch by id route

type PatchByIdSuite struct {
	objIds []string
	route  *patchByIdHandler
	suite.Suite
}

func TestPatchByIdSuite(t *testing.T) {
	suite.Run(t, new(PatchByIdSuite))
}

func (s *PatchByIdSuite) SetupSuite() {
	s.NoError(db.ClearCollections(patch.Collection))
	s.objIds = []string{"aabbccddeeff001122334455", "aabbccddeeff001122334456"}

	patches := []patch.Patch{
		{Id: patch.NewId(s.objIds[0])},
		{Id: patch.NewId(s.objIds[1])},
	}
	for _, p := range patches {
		s.NoError(p.Insert(s.T().Context()))
	}
}

func (s *PatchByIdSuite) SetupTest() {
	s.route = makeFetchPatchByID().(*patchByIdHandler)
}

func (s *PatchByIdSuite) TestFindById() {
	s.route.patchId = s.objIds[0]
	res := s.route.Run(context.TODO())
	s.NotNil(res)
	s.Equal(http.StatusOK, res.Status(), "%+v", res.Data())

	p, ok := res.Data().(*restModel.APIPatch)
	s.True(ok)
	s.Equal(utility.ToStringPtr(s.objIds[0]), p.Id)
}
func (s *PatchByIdSuite) TestFindByIdFail() {
	newId := mgobson.NewObjectId()
	for _, i := range s.objIds {
		s.NotEqual(newId, i)
	}

	s.route.patchId = newId.Hex()
	res := s.route.Run(context.TODO())
	s.Equal(http.StatusNotFound, res.Status())
}

////////////////////////////////////////////////////////////////////////
//
// Tests for fetch patch by project route

type PatchesByProjectSuite struct {
	now   time.Time
	route *patchesByProjectHandler
	suite.Suite
}

func TestPatchesByProjectSuite(t *testing.T) {
	suite.Run(t, new(PatchesByProjectSuite))
}

func (s *PatchesByProjectSuite) SetupSuite() {
	s.NoError(db.ClearCollections(patch.Collection, serviceModel.ProjectRefCollection))
	s.now = time.Date(2009, time.November, 10, 23, 0, 0, 0, time.Local)
	proj1 := "project1"
	proj1Identifier := "project_one"
	proj2 := "project2"
	proj2Identifier := "project_two"
	proj3 := "project3"
	proj3Identifier := "project_three"
	nowPlus2 := s.now.Add(time.Second * 2)
	nowPlus4 := s.now.Add(time.Second * 4)
	nowPlus6 := s.now.Add(time.Second * 6)
	nowPlus8 := s.now.Add(time.Second * 8)
	nowPlus10 := s.now.Add(time.Second * 10)
	projects := []serviceModel.ProjectRef{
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
	}
	patches := []patch.Patch{
		{Project: proj1, CreateTime: s.now},
		{Project: proj2, CreateTime: nowPlus2},
		{Project: proj1, CreateTime: nowPlus4},
		{Project: proj1, CreateTime: nowPlus6},
		{Project: proj2, CreateTime: nowPlus8},
		{Project: proj1, CreateTime: nowPlus10},
	}
	for _, p := range patches {
		s.NoError(p.Insert(s.T().Context()))
	}
	for _, proj := range projects {
		s.NoError(proj.Insert(s.T().Context()))
	}
}

func (s *PatchesByProjectSuite) SetupTest() {
	s.route = makePatchesByProjectRoute().(*patchesByProjectHandler)
	s.route.url = "https://evergreen.example.net"
}

func (s *PatchesByProjectSuite) TestPaginatorShouldSucceedIfNoResults() {
	s.route.projectId = "project3"
	s.route.key = s.now
	s.route.limit = 1

	resp := s.route.Run(context.Background())
	s.NotNil(resp)
	s.Equal(http.StatusOK, resp.Status(), "%+v", resp.Data())
}

func (s *PatchesByProjectSuite) TestPaginatorShouldFailIfNoProject() {
	s.route.projectId = "zzz"
	s.route.key = s.now
	s.route.limit = 1

	resp := s.route.Run(context.Background())
	s.NotNil(resp)
	s.Equal(http.StatusInternalServerError, resp.Status())
}

func (s *PatchesByProjectSuite) TestPaginatorShouldReturnResultsIfDataExists() {
	s.route.projectId = "project1"
	s.route.key = s.now.Add(time.Second * 7)
	s.route.limit = 2

	resp := s.route.Run(context.Background())
	s.NotNil(resp)

	payload := resp.Data().([]any)
	s.NotNil(payload)

	s.Len(payload, 2)
	s.Equal(s.now.Add(time.Second*6), *(payload[0]).(restModel.APIPatch).CreateTime)
	s.Equal(s.now.Add(time.Second*4), *(payload[1]).(restModel.APIPatch).CreateTime)

	pages := resp.Pages()
	s.NotNil(pages)
	s.Nil(pages.Prev)
	s.NotNil(pages.Next)

	nextTime := s.now.Format(restModel.APITimeFormat)
	s.Equal(nextTime, pages.Next.Key)
}

func (s *PatchesByProjectSuite) TestPaginatorShouldReturnEmptyResultsIfDataIsEmpty() {
	s.route.projectId = "project2"
	s.route.key = s.now.Add(time.Hour)
	s.route.limit = 100

	resp := s.route.Run(context.Background())
	s.Len(resp.Data().([]any), 2)

	s.Nil(resp.Pages())
}

func (s *PatchesByProjectSuite) TestInvalidTimesAsKeyShouldError() {
	inputs := []string{
		"200096-01-02T15:04:05.000Z",
		"15:04:05.000Z",
		"invalid",
	}

	for _, i := range inputs {
		for range 3 {
			req, err := http.NewRequest(http.MethodGet, "https://example.net/foo/?limit=10&start_at="+i, nil)
			s.Require().NoError(err)
			err = s.route.Parse(context.Background(), req)
			s.Error(err)
		}
	}
}

func (s *PatchesByProjectSuite) TestValidTimesAsKeyShouldNotError() {
	inputs := []string{
		"2023-10-01T12:30:45.000Z", // valid time
		"2000-01-01T00:00:00.000Z", // start of the 21st century
		"2050-12-31T23:59:59.999Z", // end-of-year edge case

		// Edge cases for formatting
		"2023-01-01T00:00:00.000Z", // start of a day
		"2023-05-01T15:04:05.123Z", // random valid timestamp
		"2023-10-01T00:00:00.000Z", // midnight edge case
	}

	for _, i := range inputs {
		s.Run("Time:"+i, func() {
			req, err := http.NewRequest(http.MethodGet, "https://example.net/foo/?limit=10&start_at="+i, nil)
			s.Require().NoError(err)
			err = s.route.Parse(context.Background(), req)
			s.NoError(err)
		})
		s.Run("TimeWrappedInQuotes:"+i, func() {
			req, err := http.NewRequest(http.MethodGet, "https://example.net/foo/?limit=10&start_at=\""+i+"\"", nil)
			s.Require().NoError(err)
			err = s.route.Parse(context.Background(), req)
			s.NoError(err)
		})
	}
}

func (s *PatchesByProjectSuite) TestEmptyTimeShouldSetNow() {
	req, err := http.NewRequest(http.MethodGet, "https://example.net/foo/?limit=10", nil)
	s.Require().NoError(err)
	s.NoError(s.route.Parse(context.Background(), req))
	s.InDelta(time.Now().UnixNano(), s.route.key.UnixNano(), float64(time.Second))
}

////////////////////////////////////////////////////////////////////////
//
// Tests for abort patch route

type PatchAbortSuite struct {
	objIds []string

	suite.Suite
}

func TestPatchAbortSuite(t *testing.T) {
	suite.Run(t, new(PatchAbortSuite))
}

func (s *PatchAbortSuite) SetupSuite() {
	s.NoError(db.ClearCollections(serviceModel.ProjectRefCollection, patch.Collection, task.Collection, serviceModel.VersionCollection, build.Collection))
	s.objIds = []string{"aabbccddeeff001122334455", "aabbccddeeff001122334456", "aabbccddeeff001122334457"}
	version1 := "version1"
	version2 := "version2"

	projectRef := serviceModel.ProjectRef{
		Id:         "project_id",
		Identifier: "project_identifier",
	}
	s.NoError(projectRef.Insert(s.T().Context()))

	patches := []patch.Patch{
		{Id: patch.NewId(s.objIds[0]), Version: version1, Activated: true, Project: projectRef.Id},
		{Id: patch.NewId(s.objIds[1]), Version: version2, Activated: true, Project: projectRef.Id},
		{Id: patch.NewId(s.objIds[2]), Activated: true, Project: projectRef.Id, Author: "user1"},
	}
	versions := []*serviceModel.Version{
		{Id: version1},
		{Id: version2},
	}

	tasks := []*task.Task{
		{Id: "task1", Version: "version1", Aborted: false, Status: evergreen.TaskStarted},
		{Id: "task2", Version: "version2", Aborted: false, Status: evergreen.TaskDispatched},
	}

	builds := []*build.Build{
		{Id: "build1"},
	}

	for _, item := range versions {
		s.NoError(item.Insert(s.T().Context()))
	}
	for _, item := range tasks {
		s.NoError(item.Insert(s.T().Context()))
	}
	for _, item := range builds {
		s.NoError(item.Insert(s.T().Context()))
	}
	for _, p := range patches {
		s.NoError(p.Insert(s.T().Context()))
	}
}

func (s *PatchAbortSuite) TestAbort() {
	ctx := context.Background()
	ctx = gimlet.AttachUser(ctx, &user.DBUser{Id: "user1"})

	rm := makeAbortPatch().(*patchAbortHandler)
	rm.patchId = s.objIds[0]
	res := rm.Run(ctx)
	s.NotNil(res)
	s.Equal(http.StatusOK, res.Status())

	task1, err := task.FindOneId(ctx, "task1")
	s.NoError(err)
	s.True(task1.Aborted)
	task2, err := task.FindOneId(ctx, "task2")
	s.NoError(err)
	s.False(task2.Aborted)
	p, ok := (res.Data()).(*restModel.APIPatch)
	s.True(ok)
	s.Equal(utility.ToStringPtr(s.objIds[0]), p.Id)

	rm.patchId = s.objIds[1]
	res = rm.Run(ctx)
	s.Equal(http.StatusOK, res.Status())
	s.NotNil(res)

	task1, err = task.FindOneId(ctx, "task1")
	s.NoError(err)
	s.True(task1.Aborted)
	task2, err = task.FindOneId(ctx, "task2")
	s.NoError(err)
	s.True(task2.Aborted)
	p, ok = (res.Data()).(*restModel.APIPatch)
	s.True(ok)
	s.Equal(utility.ToStringPtr(s.objIds[1]), p.Id)

	rm.patchId = s.objIds[2]
	res = rm.Run(ctx)
	s.Equal(http.StatusNotFound, res.Status())

	deletedPatch, err := patch.FindOneId(ctx, s.objIds[2])
	s.NoError(err)
	s.Nil(deletedPatch)
}

func (s *PatchAbortSuite) TestAbortFail() {
	ctx := context.Background()
	ctx = gimlet.AttachUser(ctx, &user.DBUser{Id: "user1"})

	rm := makeAbortPatch().(*patchAbortHandler)
	newId := mgobson.NewObjectId()
	for _, i := range s.objIds {
		s.NotEqual(newId, i)
	}

	rm.patchId = newId.Hex()
	res := rm.Run(ctx)
	s.Equal(http.StatusNotFound, res.Status())
}

////////////////////////////////////////////////////////////////////////
//
// Tests for change patch status route

type PatchesChangeStatusSuite struct {
	objIds []string

	suite.Suite
}

func TestPatchesChangeStatusSuite(t *testing.T) {
	suite.Run(t, new(PatchesChangeStatusSuite))
}

func (s *PatchesChangeStatusSuite) SetupSuite() {
	s.NoError(db.ClearCollections(patch.Collection, serviceModel.ProjectRefCollection, build.Collection, task.Collection, serviceModel.VersionCollection))
	s.objIds = []string{"aabbccddeeff001122334455", "aabbccddeeff001122334456"}

	patches := []patch.Patch{
		{Id: patch.NewId(s.objIds[0]), Version: "v1", Project: "proj", PatchNumber: 7, Author: "user1"},
		{Id: patch.NewId(s.objIds[1]), Version: "v1", Project: "proj", PatchNumber: 0},
	}
	for _, p := range patches {
		s.NoError(p.Insert(s.T().Context()))
	}
	v := &serviceModel.Version{Id: "v1"}
	s.NoError(v.Insert(s.T().Context()))
	b := build.Build{Id: "b0", Version: "v1", Activated: true}
	s.NoError(b.Insert(s.T().Context()))
	tasks := []task.Task{
		{Id: "t0", BuildId: "b0", Activated: true, Status: evergreen.TaskUndispatched},
		{Id: "t1", BuildId: "b0", Activated: true, Status: evergreen.TaskSucceeded},
	}
	for _, t := range tasks {
		s.NoError(t.Insert(s.T().Context()))
	}
}

func (s *PatchesChangeStatusSuite) TestChangeStatus() {
	p := serviceModel.ProjectRef{
		Id:         "proj",
		Identifier: "proj",
	}
	s.NoError(p.Insert(s.T().Context()))
	ctx := context.Background()
	ctx = gimlet.AttachUser(ctx, &user.DBUser{Id: "user1"})
	env := testutil.NewEnvironment(ctx, s.T())
	rm := makeChangePatchStatus(env).(*patchChangeStatusHandler)

	rm.patchId = s.objIds[0]
	var tmpTrue = true
	rm.Activated = &tmpTrue
	var tmpSeven = int64(7)
	rm.Priority = &tmpSeven
	res := rm.Run(ctx)
	s.NotNil(res)
	p1, err := data.FindPatchById(s.T().Context(), s.objIds[0])
	s.NoError(err)
	p2, err := data.FindPatchById(s.T().Context(), s.objIds[1])
	s.NoError(err)
	s.Equal(7, p1.PatchNumber)
	s.Equal(0, p2.PatchNumber)
	s.True(p1.Activated)
}

func TestPatchOwnershipChecks(t *testing.T) {
	const (
		owner   = "owner"
		other   = "other"
		project = "proj"
	)

	setup := func(t *testing.T) (unfinalized, finalized patch.Patch) {
		require.NoError(t, db.ClearCollections(patch.Collection, serviceModel.ProjectRefCollection, serviceModel.VersionCollection, build.Collection, task.Collection))
		pRef := serviceModel.ProjectRef{Id: project, Identifier: project}
		require.NoError(t, pRef.Insert(t.Context()))
		unfinalized = patch.Patch{Id: mgobson.NewObjectId(), Author: owner, Project: project}
		require.NoError(t, unfinalized.Insert(t.Context()))
		finalized = patch.Patch{Id: mgobson.NewObjectId(), Author: owner, Project: project, Activated: true}
		finalized.Version = finalized.Id.Hex()
		require.NoError(t, finalized.Insert(t.Context()))
		v := &serviceModel.Version{Id: finalized.Version}
		require.NoError(t, v.Insert(t.Context()))
		tsk := task.Task{Id: "t0", Version: finalized.Version, Activated: true, Status: evergreen.TaskStarted}
		require.NoError(t, tsk.Insert(t.Context()))
		return unfinalized, finalized
	}
	userCtx := func(t *testing.T, username string) context.Context {
		return gimlet.AttachUser(t.Context(), &user.DBUser{Id: username})
	}

	t.Run("AbortUnfinalizedPatchByNonOwnerShouldBeForbidden", func(t *testing.T) {
		p, _ := setup(t)
		rh := makeAbortPatch().(*patchAbortHandler)
		rh.patchId = p.Id.Hex()
		resp := rh.Run(userCtx(t, other))
		assert.Equal(t, http.StatusForbidden, resp.Status())

		dbPatch, err := patch.FindOneId(t.Context(), p.Id.Hex())
		require.NoError(t, err)
		assert.NotNil(t, dbPatch)
	})

	t.Run("AbortFinalizedPatchByNonOwnerShouldSucceed", func(t *testing.T) {
		_, p := setup(t)
		rh := makeAbortPatch().(*patchAbortHandler)
		rh.patchId = p.Id.Hex()
		resp := rh.Run(userCtx(t, other))
		assert.Equal(t, http.StatusOK, resp.Status())

		tsk, err := task.FindOneId(t.Context(), "t0")
		require.NoError(t, err)
		require.NotNil(t, tsk)
		assert.True(t, tsk.Aborted)
	})

	t.Run("ActivateByNonOwnerShouldBeForbidden", func(t *testing.T) {
		p, _ := setup(t)
		rh := makeChangePatchStatus(testutil.NewEnvironment(t.Context(), t)).(*patchChangeStatusHandler)
		rh.patchId = p.Id.Hex()
		rh.Activated = utility.TruePtr()
		resp := rh.Run(userCtx(t, other))
		assert.Equal(t, http.StatusForbidden, resp.Status())

		dbPatch, err := patch.FindOneId(t.Context(), p.Id.Hex())
		require.NoError(t, err)
		require.NotNil(t, dbPatch)
		assert.False(t, dbPatch.Activated)
		assert.Empty(t, dbPatch.Version)
	})

	t.Run("DeactivateFinalizedPatchByNonOwnerShouldBeForbidden", func(t *testing.T) {
		_, p := setup(t)
		rh := makeChangePatchStatus(testutil.NewEnvironment(t.Context(), t)).(*patchChangeStatusHandler)
		rh.patchId = p.Id.Hex()
		rh.Activated = utility.FalsePtr()
		resp := rh.Run(userCtx(t, other))
		assert.Equal(t, http.StatusForbidden, resp.Status())

		dbPatch, err := patch.FindOneId(t.Context(), p.Id.Hex())
		require.NoError(t, err)
		require.NotNil(t, dbPatch)
		assert.True(t, dbPatch.Activated)
	})

	t.Run("DeactivateWithPriorityByNonOwnerShouldBeForbiddenAndLeavePriorityUnchanged", func(t *testing.T) {
		_, p := setup(t)
		rh := makeChangePatchStatus(testutil.NewEnvironment(t.Context(), t)).(*patchChangeStatusHandler)
		rh.patchId = p.Id.Hex()
		rh.Activated = utility.FalsePtr()
		rh.Priority = utility.ToInt64Ptr(5)
		resp := rh.Run(userCtx(t, other))
		assert.Equal(t, http.StatusForbidden, resp.Status())

		tsk, err := task.FindOneId(t.Context(), "t0")
		require.NoError(t, err)
		require.NotNil(t, tsk)
		assert.Zero(t, tsk.Priority)
	})

	t.Run("SetPriorityByNonOwnerShouldSucceed", func(t *testing.T) {
		_, p := setup(t)
		rh := makeChangePatchStatus(testutil.NewEnvironment(t.Context(), t)).(*patchChangeStatusHandler)
		rh.patchId = p.Id.Hex()
		rh.Priority = utility.ToInt64Ptr(5)
		resp := rh.Run(userCtx(t, other))
		assert.Equal(t, http.StatusOK, resp.Status())
	})
}

////////////////////////////////////////////////////////////////////////
//
// Tests for restart patch by id route

type PatchRestartSuite struct {
	objIds []string

	suite.Suite
}

func TestPatchRestartSuite(t *testing.T) {
	suite.Run(t, new(PatchRestartSuite))
}

func (s *PatchRestartSuite) SetupSuite() {
	s.NoError(db.ClearCollections(patch.Collection, serviceModel.VersionCollection, task.Collection, serviceModel.ProjectRefCollection))
	projectRef := serviceModel.ProjectRef{
		Id:         "project_id",
		Identifier: "project_identifier",
	}
	s.NoError(projectRef.Insert(s.T().Context()))

	s.objIds = []string{"aabbccddeeff001122334455", "aabbccddeeff001122334456"}
	version1 := "version1"

	versions := []serviceModel.Version{
		{
			Id: s.objIds[0],
		},
		{
			Id: s.objIds[1],
		},
	}
	tasks := []task.Task{
		{
			Id:      "task1",
			Version: s.objIds[0],
		},
	}
	patches := []patch.Patch{
		{Id: patch.NewId(s.objIds[0]), Version: version1, Project: projectRef.Id},
		{Id: patch.NewId(s.objIds[1]), Project: projectRef.Id},
	}
	for _, p := range patches {
		s.NoError(p.Insert(s.T().Context()))
	}
	for _, v := range versions {
		s.NoError(v.Insert(s.T().Context()))
	}
	for _, t := range tasks {
		s.NoError(t.Insert(s.T().Context()))
	}
}

func (s *PatchRestartSuite) TestRestart() {
	ctx := context.Background()
	ctx = gimlet.AttachUser(ctx, &user.DBUser{Id: "user1"})

	rm := makeRestartPatch().(*patchRestartHandler)
	rm.patchId = s.objIds[0]
	res := rm.Run(ctx)
	s.NotNil(res)

	s.Equal(http.StatusOK, res.Status())
	restartedPatch, err := data.FindPatchById(s.T().Context(), s.objIds[0])
	s.NoError(err)
	s.Equal(evergreen.PatchVersionRequester, *restartedPatch.Requester)
}

////////////////////////////////////////////////////////////////////////
//
// Tests for fetch patches for current user

type PatchesByUserSuite struct {
	now   time.Time
	route *patchesByUserHandler

	suite.Suite
}

func TestPatchesByUserSuite(t *testing.T) {
	s := new(PatchesByUserSuite)
	suite.Run(t, s)
}

func (s *PatchesByUserSuite) SetupTest() {
	ctx := s.T().Context()
	s.NoError(db.ClearCollections(patch.Collection, serviceModel.ProjectRefCollection, evergreen.ScopeCollection, evergreen.RoleCollection))

	projectRef := serviceModel.ProjectRef{
		Id:         "project_id",
		Identifier: "project_identifier",
	}
	s.NoError(projectRef.Insert(ctx))

	rm := evergreen.GetEnvironment().RoleManager()
	s.NoError(rm.AddScope(ctx, gimlet.Scope{
		ID:        "project_id_scope",
		Resources: []string{projectRef.Id},
		Type:      evergreen.ProjectResourceType,
	}))
	s.NoError(rm.UpdateRole(ctx, gimlet.Role{
		ID:    "project_viewer",
		Scope: "project_id_scope",
		Permissions: gimlet.Permissions{
			evergreen.PermissionTasks: evergreen.TasksView.Value,
		},
	}))

	s.route = &patchesByUserHandler{
		url: "http://evergreen.example.net/",
	}
	s.now = time.Date(2009, time.November, 10, 23, 0, 0, 0, time.Local)
	user1 := "user1"
	user2 := "user2"
	nowPlus2 := s.now.Add(time.Second * 2)
	nowPlus4 := s.now.Add(time.Second * 4)
	nowPlus6 := s.now.Add(time.Second * 6)
	nowPlus8 := s.now.Add(time.Second * 8)
	nowPlus10 := s.now.Add(time.Second * 10)
	patches := []patch.Patch{
		{Author: user1, CreateTime: s.now, Project: projectRef.Id},
		{Author: user2, CreateTime: nowPlus2, Project: projectRef.Id},
		{Author: user1, CreateTime: nowPlus4, Project: projectRef.Id},
		{Author: user1, CreateTime: nowPlus6, Project: projectRef.Id},
		{Author: user2, CreateTime: nowPlus8, Project: projectRef.Id},
		{Author: user1, CreateTime: nowPlus10, Project: projectRef.Id},
	}
	for _, p := range patches {
		s.NoError(p.Insert(ctx))
	}
}

func (s *PatchesByUserSuite) userCtx() context.Context {
	return gimlet.AttachUser(s.T().Context(), &user.DBUser{Id: "caller", SystemRoles: []string{"project_viewer"}})
}

func (s *PatchesByUserSuite) TestPaginatorShouldSucceedIfNoResults() {
	s.route.user = "zzz"
	s.route.key = s.now
	s.route.limit = 1

	resp := s.route.Run(s.userCtx())
	s.NotNil(resp)
	s.Equal(http.StatusOK, resp.Status(), "%+v", resp.Data())
}

func (s *PatchesByUserSuite) TestPaginatorShouldReturnResultsIfDataExists() {
	s.route.user = "user1"
	s.route.key = s.now.Add(time.Second * 7)
	s.route.limit = 2

	resp := s.route.Run(s.userCtx())
	s.Equal(http.StatusOK, resp.Status())
	payload := resp.Data().([]any)

	s.Len(payload, 2)
	s.Equal(s.now.Add(time.Second*6), *(payload[0]).(restModel.APIPatch).CreateTime)
	s.Equal(s.now.Add(time.Second*4), *(payload[1]).(restModel.APIPatch).CreateTime)

	pageData := resp.Pages()

	s.Nil(pageData.Prev)
	s.NotNil(pageData.Next)

	nextTime := s.now.Format(restModel.APITimeFormat)
	s.Equal(nextTime, pageData.Next.Key)
}

func (s *PatchesByUserSuite) TestPaginatorShouldReturnEmptyResultsIfDataIsEmpty() {
	s.route.user = "user2"
	s.route.key = s.now.Add(time.Hour)
	s.route.limit = 100

	resp := s.route.Run(s.userCtx())
	s.NotNil(resp)
	s.Equal(http.StatusOK, resp.Status())

	s.Len(resp.Data().([]any), 2)

	s.Nil(resp.Pages())
}

func (s *PatchesByUserSuite) TestInvalidTimesAsKeyShouldError() {
	inputs := []string{
		"200096-01-02T15:04:05.000Z",
		"15:04:05.000Z",
		"invalid",
	}

	for _, i := range inputs {
		for range 3 {
			req, err := http.NewRequest(http.MethodGet, "https://example.net/foo/?limit=10&start_at="+i, nil)
			s.Require().NoError(err)
			err = s.route.Parse(context.Background(), req)
			s.Require().Error(err)
			s.Contains(err.Error(), i)
		}
	}
}

func (s *PatchesByUserSuite) TestEmptyTimeShouldSetNow() {
	req, err := http.NewRequest(http.MethodGet, "https://example.net/foo/?limit=10", nil)
	s.Require().NoError(err)
	s.NoError(s.route.Parse(context.Background(), req))
	s.InDelta(time.Now().UnixNano(), s.route.key.UnixNano(), float64(time.Second))
}

func TestPatchesByUserPermissionFiltering(t *testing.T) {
	require.NoError(t, db.ClearCollections(patch.Collection, serviceModel.ProjectRefCollection, evergreen.ScopeCollection, evergreen.RoleCollection))
	t.Cleanup(func() {
		assert.NoError(t, db.ClearCollections(patch.Collection, serviceModel.ProjectRefCollection, evergreen.ScopeCollection, evergreen.RoleCollection))
	})

	allowedProject := serviceModel.ProjectRef{Id: "allowed_project", Identifier: "allowed_identifier"}
	restrictedProject := serviceModel.ProjectRef{Id: "restricted_project", Identifier: "restricted_identifier"}
	require.NoError(t, allowedProject.Insert(t.Context()))
	require.NoError(t, restrictedProject.Insert(t.Context()))

	now := time.Date(2024, time.January, 1, 0, 0, 0, 0, time.UTC)
	patches := []patch.Patch{
		{Author: "target", CreateTime: now, Project: allowedProject.Id},
		{Author: "target", CreateTime: now.Add(time.Second), Project: restrictedProject.Id},
		{Author: "target", CreateTime: now.Add(2 * time.Second), Project: allowedProject.Id},
		{Author: "target", CreateTime: now.Add(3 * time.Second), Project: restrictedProject.Id},
		{Author: "target", CreateTime: now.Add(4 * time.Second), Project: allowedProject.Id},
		{Author: "target", CreateTime: now.Add(5 * time.Second), Project: restrictedProject.Id},
	}
	for _, p := range patches {
		require.NoError(t, p.Insert(t.Context()))
	}

	rm := evergreen.GetEnvironment().RoleManager()
	require.NoError(t, rm.AddScope(t.Context(), gimlet.Scope{
		ID:        "allowed_scope",
		Resources: []string{allowedProject.Id},
		Type:      evergreen.ProjectResourceType,
	}))
	require.NoError(t, rm.UpdateRole(t.Context(), gimlet.Role{
		ID:    "viewer_role",
		Scope: "allowed_scope",
		Permissions: gimlet.Permissions{
			evergreen.PermissionTasks: evergreen.TasksView.Value,
		},
	}))

	require.NoError(t, rm.AddScope(t.Context(), gimlet.Scope{
		ID:        "super_scope",
		Resources: []string{evergreen.SuperUserPermissionsID},
		Type:      evergreen.SuperUserResourceType,
	}))
	require.NoError(t, rm.UpdateRole(t.Context(), gimlet.Role{
		ID:    "super_role",
		Scope: "super_scope",
		Permissions: gimlet.Permissions{
			evergreen.PermissionProjectCreate: evergreen.ProjectCreate.Value,
		},
	}))

	t.Run("ExcludesUnpermittedProjects", func(t *testing.T) {
		caller := &user.DBUser{Id: "caller", SystemRoles: []string{"viewer_role"}}
		userCtx := gimlet.AttachUser(t.Context(), caller)

		route := &patchesByUserHandler{
			user:  "target",
			key:   now.Add(10 * time.Second),
			limit: 10,
			url:   "http://evergreen.example.net/",
		}
		resp := route.Run(userCtx)
		require.Equal(t, http.StatusOK, resp.Status())

		payload := resp.Data().([]any)
		assert.Len(t, payload, 3)
		for _, item := range payload {
			ap := item.(restModel.APIPatch)
			assert.Equal(t, allowedProject.Id, utility.FromStringPtr(ap.ProjectId))
		}
	})

	t.Run("NoRolesSeesNoPatches", func(t *testing.T) {
		caller := &user.DBUser{Id: "no_roles", SystemRoles: []string{}}
		userCtx := gimlet.AttachUser(t.Context(), caller)

		route := &patchesByUserHandler{
			user:  "target",
			key:   now.Add(10 * time.Second),
			limit: 10,
			url:   "http://evergreen.example.net/",
		}
		resp := route.Run(userCtx)
		require.Equal(t, http.StatusOK, resp.Status())

		payload := resp.Data().([]any)
		assert.Len(t, payload, 0)
	})

	t.Run("CallerListingOwnPatchesSeesAll", func(t *testing.T) {
		caller := &user.DBUser{Id: "target", SystemRoles: []string{}}
		userCtx := gimlet.AttachUser(t.Context(), caller)

		route := &patchesByUserHandler{
			user:  "target",
			key:   now.Add(10 * time.Second),
			limit: 10,
			url:   "http://evergreen.example.net/",
		}
		resp := route.Run(userCtx)
		require.Equal(t, http.StatusOK, resp.Status())

		payload := resp.Data().([]any)
		assert.Len(t, payload, 6)
	})

	t.Run("SuperUserSeesAllPatches", func(t *testing.T) {
		caller := &user.DBUser{Id: "admin", SystemRoles: []string{"super_role"}}
		userCtx := gimlet.AttachUser(t.Context(), caller)

		route := &patchesByUserHandler{
			user:  "target",
			key:   now.Add(10 * time.Second),
			limit: 10,
			url:   "http://evergreen.example.net/",
		}
		resp := route.Run(userCtx)
		require.Equal(t, http.StatusOK, resp.Status())

		payload := resp.Data().([]any)
		assert.Len(t, payload, 6)
	})

}

type CountEstimatedGeneratedTasksSuite struct {
	route *countEstimatedGeneratedTasksHandler
	suite.Suite
}

func TestCountEstimatedGeneratedTasksSuite(t *testing.T) {
	suite.Run(t, new(CountEstimatedGeneratedTasksSuite))
}

func (s *CountEstimatedGeneratedTasksSuite) SetupSuite() {
	s.NoError(db.ClearCollections(patch.Collection, task.Collection))

	p := patch.Patch{Id: patch.NewId("aabbccddeeff001122334455"), Project: "proj"}
	s.NoError(p.Insert(s.T().Context()))

	tasks := []task.Task{
		{Id: "t0", DisplayName: "t0", BuildVariant: "v1", Version: "aabbccddeeff001122334455", Project: "proj", GenerateTask: true, EstimatedNumActivatedGeneratedTasks: utility.ToIntPtr(5)},
		{Id: "t1", DisplayName: "t1", BuildVariant: "v1", Version: "aabbccddeeff001122334455", Project: "proj", GenerateTask: true, EstimatedNumActivatedGeneratedTasks: utility.ToIntPtr(20)},
		{Id: "t2", DisplayName: "t2", BuildVariant: "v1", Version: "aabbccddeeff001122334455", Project: "proj", GenerateTask: true, EstimatedNumActivatedGeneratedTasks: utility.ToIntPtr(100)},
		{Id: "t3", DisplayName: "t3", BuildVariant: "v2", Version: "aabbccddeeff001122334455", Project: "proj", GenerateTask: true, EstimatedNumActivatedGeneratedTasks: utility.ToIntPtr(35)},
		{Id: "t4", DisplayName: "t4", BuildVariant: "v2", Version: "aabbccddeeff001122334455", Project: "proj", GenerateTask: true, EstimatedNumActivatedGeneratedTasks: utility.ToIntPtr(60)},
		{Id: "t5", DisplayName: "t5", BuildVariant: "v2", Version: "aabbccddeeff001122334455", Project: "proj", GenerateTask: true, EstimatedNumActivatedGeneratedTasks: utility.ToIntPtr(99)},
	}
	for _, t := range tasks {
		s.NoError(t.Insert(s.T().Context()))
	}

}

func (s *CountEstimatedGeneratedTasksSuite) SetupTest() {
	s.route = makeCountEstimatedGeneratedTasks().(*countEstimatedGeneratedTasksHandler)
}

func (s *CountEstimatedGeneratedTasksSuite) TestFindById() {
	tvPairs := []serviceModel.TVPair{
		{
			Variant:  "v1",
			TaskName: "t1",
		},
		{
			Variant:  "v1",
			TaskName: "t2",
		},
		{
			Variant:  "nonexistent",
			TaskName: "t2",
		},
		{
			Variant:  "v1",
			TaskName: "nonexistent",
		},
	}
	tvPairsJSON, err := json.Marshal(tvPairs)
	s.Require().NoError(err)
	req, err := http.NewRequest(http.MethodGet, "https://example.net/foo/?limit=10", bytes.NewBuffer(tvPairsJSON))
	s.Require().NoError(err)
	s.NoError(s.route.Parse(context.Background(), req))
	s.Require().Len(s.route.files, 4)
	s.Equal("t1", s.route.files[0].TaskName)
	s.Equal("v1", s.route.files[0].Variant)
	s.Equal("t2", s.route.files[1].TaskName)
	s.Equal("v1", s.route.files[1].Variant)

	s.route.patchId = "aabbccddeeff001122334455"
	res := s.route.Run(context.TODO())
	s.Require().NotNil(res)
	s.Require().Equal(http.StatusOK, res.Status())
	result := (res.Data()).(*restModel.APINumTasksToFinalize)
	s.Equal(utility.ToIntPtr(120), result.NumTasksToFinalize)
}

func TestPatchRawModulesHandler(t *testing.T) {
	require.NoError(t, db.ClearCollections(patch.Collection))
	require.NoError(t, db.ClearGridCollections(patch.GridFSPrefix))
	patchString := `main diff`
	require.NoError(t, db.WriteGridFile(t.Context(), patch.GridFSPrefix, "testPatch", strings.NewReader(patchString)))
	patchString = `module1 diff`
	require.NoError(t, db.WriteGridFile(t.Context(), patch.GridFSPrefix, "module1Patch", strings.NewReader(patchString)))
	patchString = `module2 diff`
	require.NoError(t, db.WriteGridFile(t.Context(), patch.GridFSPrefix, "module2Patch", strings.NewReader(patchString)))
	patchId := mgobson.NewObjectId()
	patchToInsert := patch.Patch{
		Id: patchId,
		Patches: []patch.ModulePatch{
			{
				ModuleName: "",
				PatchSet: patch.PatchSet{
					PatchFileId:    "testPatch",
					CommitMessages: []string{"Commit 1", "Commit 2"},
				},
			},
			{
				ModuleName: "module1",
				PatchSet: patch.PatchSet{
					PatchFileId:    "module1Patch",
					CommitMessages: []string{"Commit 1", "Commit 2"},
				},
			},
			{
				ModuleName: "module2",
				PatchSet: patch.PatchSet{
					PatchFileId:    "module2Patch",
					CommitMessages: []string{"Commit 1", "Commit 2"},
				},
			},
		},
		LocalModuleIncludes: []patch.LocalModuleInclude{
			{
				Module:      "module1",
				FileName:    "evergreen.yml",
				FileContent: []byte("module config override"),
			},
		},
	}
	assert.NoError(t, patchToInsert.Insert(t.Context()))

	route := &moduleRawHandler{
		patchID: patchId.Hex(),
	}

	ctx := t.Context()
	response := route.Run(ctx)

	rawModulesResponse, ok := response.Data().(*restModel.APIRawPatch)
	require.True(t, ok)

	rp := rawModulesResponse.Patch
	modules := rawModulesResponse.RawModules
	assert.Equal(t, "main diff", rp.Diff)
	assert.Len(t, modules, 2)

	assert.Equal(t, "module1", modules[0].Name)
	assert.Equal(t, "module1 diff", modules[0].Diff)

	assert.Equal(t, "module2", modules[1].Name)
	assert.Equal(t, "module2 diff", modules[1].Diff)

	require.Len(t, rawModulesResponse.LocalModuleIncludes, 1)
	assert.Equal(t, "module1", rawModulesResponse.LocalModuleIncludes[0].Module)
	assert.Equal(t, "evergreen.yml", rawModulesResponse.LocalModuleIncludes[0].FileName)
	assert.Equal(t, []byte("module config override"), rawModulesResponse.LocalModuleIncludes[0].FileContent)
}

func TestPatchRawHandler(t *testing.T) {
	require.NoError(t, db.ClearCollections(patch.Collection))
	require.NoError(t, db.ClearGridCollections(patch.GridFSPrefix))
	patchString := `main diff`
	require.NoError(t, db.WriteGridFile(t.Context(), patch.GridFSPrefix, "testPatch", strings.NewReader(patchString)))
	patchString = `module1 diff`
	require.NoError(t, db.WriteGridFile(t.Context(), patch.GridFSPrefix, "module1Patch", strings.NewReader(patchString)))
	patchId := "aabbccddeeff001122334455"
	patchToInsert := patch.Patch{
		Id: patch.NewId(patchId),
		Patches: []patch.ModulePatch{
			{
				ModuleName: "main",
				PatchSet: patch.PatchSet{
					PatchFileId:    "testPatch",
					CommitMessages: []string{"Commit 1", "Commit 2"},
				},
			},
			{
				ModuleName: "module1",
				PatchSet: patch.PatchSet{
					PatchFileId:    "module1Patch",
					CommitMessages: []string{"Commit 1", "Commit 2"},
				},
			},
		},
	}
	assert.NoError(t, patchToInsert.Insert(t.Context()))

	route := &patchRawHandler{
		patchID:    patchId,
		moduleName: "main",
	}

	response := route.Run(context.Background())
	assert.Equal(t, http.StatusOK, response.Status())
	assert.Equal(t, "main diff", response.Data())

	route.moduleName = "module1"
	response = route.Run(context.Background())
	assert.Equal(t, http.StatusOK, response.Status())
	assert.Equal(t, "module1 diff", response.Data())
}

func TestSchedulePatchRoute(t *testing.T) {
	ctx := t.Context()

	ctx = gimlet.AttachUser(ctx, &user.DBUser{Id: "user"})
	env := &mock.Environment{}
	require.NoError(t, env.Configure(ctx))

	const config = `
functions:
  "fetch source" :
    - command: git.get_project
      params:
        directory: src
    - command: shell.exec
      params:
        working_dir: src
        script: |
          echo "this is a 2nd command in the function!"
          ls
  "debug":
    command: shell.exec
    params:
      script: |
        echo "i am a debug function."
  "run a task that fails" :
    command: shell.exec
    params:
      working_dir: src
      script: |
        echo "this is a function with only a single command to run!"
        ./run.py results fail
  "run a task that passes" :
    command: shell.exec
    params:
      working_dir: src
      script: |
        ./run.py results pass
  "run a function with an arg":
    command: shell.exec
    params:
      working_dir: src
      script: |
        echo "I was called with ${foobar}"
pre:
  command: shell.exec
  params:
    script: |
      rm -rf src || true
      echo "pre-task run. JUST ONE COMMAND"
post:
  - command: shell.exec
    params:
      script: |
        echo "post-task run."
        true
  - command: attach.results
    params:
      file_location: src/results.json

task_groups:
  - name: task_group
    max_hosts: 1
    tasks:
      - task_group_task_1
      - task_group_task_2
      - task_group_task_3

tasks:
- name: task_group_task_1
  commands:
    - func: "fetch source"

- name: task_group_task_2
  commands:
    - func: "fetch source"

- name: task_group_task_3
  commands:
    - func: "fetch source"

- name: compile
  depends_on: []
  commands:
    - func: "fetch source"
    - func: "run a task that passes" 
    - func: "run a function with an arg"
      vars:
        foobar: "TESTING: ONE"
    - func: "run a function with an arg"
      vars:
        foobar: "TESTING: TWO"

- name: passing_test 
  depends_on: 
  - name: compile
  commands:
    - func: "fetch source"
    - func: "run a task that passes"

- name: failing_test 
  depends_on: 
  - name: compile
  commands:
    - func: "fetch source"
    - func: "run a task that fails"

- name: timeout_test
  depends_on: 
  - name: compile
  commands:
    - func: "fetch source"
    - command: shell.exec
      timeout_secs: 20
      params:
        working_dir: src
        script: |
           echo "this is going to timeout"
           ./run.py timeout
modules:
- name: render-module
  repo: git@github.com:evergreen-ci/render.git
  prefix: modules
  branch: main

buildvariants:
- name: osx-108
  display_name: OSX
  modules: ~
  run_on:
  - localtestdistro
  expansions:
    test_flags: "blah blah"
  tasks:
  - name: compile
  - name: passing_test
  - name: failing_test
  - name: timeout_test
- name: ubuntu_task_group
  display_name: Ubuntu task group
  run_on:
  - ubuntu1404-test
  tasks:
  - name: task_group
- name: ubuntu
  display_name: Ubuntu
  modules: ["render-module"]
  run_on:
  - ubuntu1404-test
  expansions:
    test_flags: "blah blah"
  tasks:
  - name: compile
  - name: passing_test
  - name: failing_test
  - name: timeout_test`
	require.NoError(t, db.ClearCollections(serviceModel.ParserProjectCollection, serviceModel.ProjectRefCollection, patch.Collection, evergreen.ConfigCollection, task.Collection, serviceModel.VersionCollection, build.Collection))
	require.NoError(t, db.CreateCollections(serviceModel.ParserProjectCollection, build.Collection, task.Collection, serviceModel.VersionCollection, serviceModel.ParserProjectCollection, manifest.Collection))
	require.NoError(t, db.EnsureIndex(task.Collection, mongo.IndexModel{Keys: task.TaskHistoricalDataIndex}))
	settings := testutil.TestConfig()
	testutil.ConfigureIntegrationTest(t, settings)
	require.NoError(t, settings.Set(ctx))
	projectRef := &serviceModel.ProjectRef{
		Id:         "sample",
		Owner:      "evergreen-ci",
		Repo:       "sample",
		Branch:     "main",
		RemotePath: "evergreen.yml",
		Enabled:    true,
		BatchTime:  180,
	}
	require.NoError(t, projectRef.Insert(t.Context()))
	unfinalized := patch.Patch{
		Id:                   mgobson.NewObjectId(),
		Project:              projectRef.Id,
		Author:               "user",
		Githash:              "3c7bfeb82d492dc453e7431be664539c35b5db4b",
		ProjectStorageMethod: evergreen.ProjectStorageMethodDB,
		PatchedProjectConfig: config,
	}
	require.NoError(t, unfinalized.Insert(t.Context()))

	pp := &serviceModel.ParserProject{}
	require.NoError(t, util.UnmarshalYAMLWithFallback([]byte(config), pp))
	pp.Id = unfinalized.Id.Hex()
	require.NoError(t, pp.Insert(t.Context()))

	handler := makeSchedulePatchHandler(env).(*schedulePatchHandler)

	// nonexistent patch ID should error
	req, err := http.NewRequest(http.MethodPost, "", nil)
	req = gimlet.SetURLVars(req, map[string]string{"patch_id": mgobson.NewObjectId().Hex()})
	assert.NoError(t, err)
	assert.Error(t, handler.Parse(ctx, req))

	// valid request, scheduling patch for the first time
	handler = makeSchedulePatchHandler(env).(*schedulePatchHandler)
	description := "some text"
	body := patchTasks{
		Description: description,
		Variants:    []patchVariant{{Id: "ubuntu", Tasks: []string{"compile", "passing_test"}}},
	}
	jsonBody, err := json.Marshal(&body)
	assert.NoError(t, err)
	req, err = http.NewRequest(http.MethodPost, "", bytes.NewBuffer(jsonBody))
	req = gimlet.SetURLVars(req, map[string]string{"patch_id": unfinalized.Id.Hex()})
	assert.NoError(t, err)
	assert.NoError(t, handler.Parse(ctx, req))
	resp := handler.Run(ctx)
	respVersion := resp.Data().(restModel.APIVersion)
	assert.Equal(t, unfinalized.Id.Hex(), *respVersion.Id)
	assert.Equal(t, description, *respVersion.Message)
	tasks, err := task.Find(ctx, task.ByVersion(*respVersion.Id))
	assert.NoError(t, err)
	assert.Len(t, tasks, 2)
	foundCompile := false
	foundPassing := false
	for _, t := range tasks {
		if t.DisplayName == "compile" {
			foundCompile = true
		}
		if t.DisplayName == "passing_test" {
			foundPassing = true
		}
	}
	assert.True(t, foundCompile)
	assert.True(t, foundPassing)

	dbPatch, err := patch.FindOneId(t.Context(), unfinalized.Id.Hex())
	require.NotNil(t, dbPatch)
	assert.NoError(t, err)
	assert.Equal(t, len(dbPatch.VariantsTasks[0].Tasks), len(tasks))

	// valid request, reconfiguring a finalized patch
	handler = makeSchedulePatchHandler(env).(*schedulePatchHandler)
	body = patchTasks{
		Variants: []patchVariant{{Id: "ubuntu", Tasks: []string{"failing_test"}}},
	}
	jsonBody, err = json.Marshal(&body)
	assert.NoError(t, err)
	req, err = http.NewRequest(http.MethodPost, "", bytes.NewBuffer(jsonBody))
	req = gimlet.SetURLVars(req, map[string]string{"patch_id": unfinalized.Id.Hex()})
	assert.NoError(t, err)
	assert.NoError(t, handler.Parse(ctx, req))
	resp = handler.Run(ctx)
	respVersion = resp.Data().(restModel.APIVersion)
	assert.Equal(t, unfinalized.Id.Hex(), *respVersion.Id)
	assert.Equal(t, description, *respVersion.Message)
	tasks, err = task.Find(ctx, task.ByVersion(*respVersion.Id))
	assert.NoError(t, err)
	assert.Len(t, tasks, 3)
	foundCompile = false
	foundPassing = false
	foundFailing := false
	for _, t := range tasks {
		if t.DisplayName == "compile" {
			foundCompile = true
		}
		if t.DisplayName == "passing_test" {
			foundPassing = true
		}
		if t.DisplayName == "failing_test" {
			foundFailing = true
		}
	}
	assert.True(t, foundFailing)
	assert.True(t, foundPassing)
	assert.True(t, foundCompile)

	// ensure that the patch contains both the previously-scheduled and newly-scheduled tasks,
	// and didn't overwrite the previous tasks with the new tasks
	dbPatch, err = patch.FindOneId(t.Context(), unfinalized.Id.Hex())
	require.NotNil(t, dbPatch)
	assert.NoError(t, err)
	assert.Equal(t, len(dbPatch.VariantsTasks[0].Tasks), len(tasks))

	// * should select all tasks
	patch2 := patch.Patch{
		Id:                   mgobson.NewObjectId(),
		Project:              projectRef.Id,
		Author:               "user",
		Githash:              "3c7bfeb82d492dc453e7431be664539c35b5db4b",
		ProjectStorageMethod: evergreen.ProjectStorageMethodDB,
		PatchedProjectConfig: config,
	}
	assert.NoError(t, patch2.Insert(t.Context()))

	err = util.UnmarshalYAMLWithFallback([]byte(config), &pp)
	require.NoError(t, err)
	pp.Id = patch2.Id.Hex()
	require.NoError(t, pp.Insert(t.Context()))

	handler = makeSchedulePatchHandler(env).(*schedulePatchHandler)
	body = patchTasks{
		Variants: []patchVariant{{Id: "ubuntu", Tasks: []string{"*"}}},
	}
	jsonBody, err = json.Marshal(&body)
	assert.NoError(t, err)
	req, err = http.NewRequest(http.MethodPost, "", bytes.NewBuffer(jsonBody))
	req = gimlet.SetURLVars(req, map[string]string{"patch_id": patch2.Id.Hex()})
	assert.NoError(t, err)
	assert.NoError(t, handler.Parse(ctx, req))
	resp = handler.Run(ctx)
	respVersion = resp.Data().(restModel.APIVersion)
	assert.Equal(t, patch2.Id.Hex(), *respVersion.Id)
	assert.Equal(t, "", *respVersion.Message)
	tasks, err = task.Find(ctx, task.ByVersion(*respVersion.Id))
	assert.NoError(t, err)
	assert.Len(t, tasks, 4)

	// Scheduling a single host task group task should schedule all tasks before it in
	// the task group
	patch3 := patch.Patch{
		Id:                   mgobson.NewObjectId(),
		Project:              projectRef.Id,
		Author:               "user",
		Githash:              "3c7bfeb82d492dc453e7431be664539c35b5db4b",
		ProjectStorageMethod: evergreen.ProjectStorageMethodDB,
		PatchedProjectConfig: config,
	}
	assert.NoError(t, patch3.Insert(t.Context()))

	err = util.UnmarshalYAMLWithFallback([]byte(config), &pp)
	require.NoError(t, err)
	pp.Id = patch3.Id.Hex()
	require.NoError(t, pp.Insert(t.Context()))
	handler = makeSchedulePatchHandler(env).(*schedulePatchHandler)
	body = patchTasks{
		Variants: []patchVariant{{Id: "ubuntu_task_group", Tasks: []string{"task_group_task_2"}}},
	}
	jsonBody, err = json.Marshal(&body)
	assert.NoError(t, err)
	req, err = http.NewRequest(http.MethodPost, "", bytes.NewBuffer(jsonBody))
	req = gimlet.SetURLVars(req, map[string]string{"patch_id": patch3.Id.Hex()})
	assert.NoError(t, err)
	assert.NoError(t, handler.Parse(ctx, req))
	resp = handler.Run(ctx)
	respVersion = resp.Data().(restModel.APIVersion)
	assert.Equal(t, patch3.Id.Hex(), *respVersion.Id)
	assert.Equal(t, "", *respVersion.Message)
	tasks, err = task.Find(ctx, task.ByVersion(*respVersion.Id))
	assert.NoError(t, err)
	assert.Len(t, tasks, 2)
}

func TestSchedulePatchActivatesInactiveTasks(t *testing.T) {
	ctx := t.Context()

	ctx = gimlet.AttachUser(ctx, &user.DBUser{Id: "user"})
	env := &mock.Environment{}
	require.NoError(t, env.Configure(ctx))

	generatedProject := []string{`
{
  "buildvariants": [
    {
      "name": "testBV1",
      "tasks": [
        {
          "name": "shouldDependOnVersionGen",
          "activate": false
        },
        {
          "name": "some_task_group",
        }
      ],
    },
    {
      "name": "testBV2",
      "tasks": [
        {
          "name": "shouldDependOnDependencyTask",
          "activate": false
        }
      ],
    },
    {
      "name": "testBV3",
      "tasks": [
        {
          "name": "shouldDependOnDependencyTask",
          "activate": false
        }
      ],
    }
  ],
  "tasks": [
    {
      "name": "shouldDependOnVersionGen",
      "commands": [
        {
          "command": "shell.exec",
          "params": {
            "working_dir": "src",
            "script": "echo noop"
          }
        }
      ]
    },
    {
      "name": "shouldDependOnDependencyTask",
      "commands": [
        {
          "command": "shell.exec",
          "params": {
            "working_dir": "src",
            "script": "echo noop"
          }
        }
      ],
      "depends_on": [
        {
          "name": "dependencyTask"
        }
      ]
    },
    {
      "name": "tg_task1",
	  "tags": ["tg_task"],
	  "disable": true,
      "commands": [
        {
          "command": "shell.exec",
          "params": {
            "script": "echo noop"
          }
        }
      ]
	},
    {
      "name": "tg_task2",
	  "tags": ["tg_task"],
      "commands": [
        {
          "command": "shell.exec",
          "params": {
            "script": "echo noop"
          }
        }
      ]
    },
    {
      "name": "tg_task333",
	  "tags": ["tg_task"],
      "commands": [
        {
          "command": "shell.exec",
          "params": {
            "script": "echo noop"
          }
        }
      ]
	}
  ],
  "task_groups": [
    {
	  "name": "some_task_group",
      "max_hosts": 2,
      "tasks": [".tg_task"]
    }
  ]
}
`}
	const config = `
buildvariants:
  - display_name: Generate Tasks for Version
    name: generate-tasks-for-version
    run_on:
      - ubuntu1604-test
    tasks:
      - name: version_gen

  - display_name: TestBV1
    name: testBV1
    run_on:
      - ubuntu1604-test
    tasks:
      - name: placeholder
        depends_on:
          - name: version_gen
            variant: generate-tasks-for-version
            omit_generated_tasks: true

  - name: testBV2
    display_name: TestBV2
    run_on:
      - ubuntu1604-test
    tasks:
      - name: dependencyTask
      - name: placeholder

  - name: testBV3
    display_name: TestBV3
    run_on:
      - ubuntu1604-test
    tasks:
      - name: placeholder
    depends_on:
      - name: version_gen
        variant: generate-tasks-for-version
      - name: dependencyTask
        variant: testBV4

  - name: testBV4
    display_name: TestBV4
    run_on:
      - ubuntu1604-test
    tasks:
      - name: dependencyTask
      - name: dependencyTaskShouldActivate
      - name: shouldNotActivate
      - name: depOfShouldNotActivate
      - name: shouldActivate

tasks:
  - name: placeholder
    depends_on:
        - name: version_gen
          variant: generate-tasks-for-version
    commands:
        - command: shell.exec
          params:
            working_dir: src
            script: |
              echo "noop2"

  - name: dependencyTask
    depends_on:
      - name: shouldNotActivate
    commands:
        - command: shell.exec
          params:
               script: |
                echo "noop2"

  - name: dependencyTaskShouldActivate
    depends_on:
      - name: shouldActivate
    commands:
        - command: shell.exec
          params:
               script: |
                echo "noop2"

  - name: shouldNotActivate
    depends_on:
      - name: depOfShouldNotActivate
    commands:
        - command: shell.exec
          params:
            script: |
                echo "noop2"

  - name: shouldActivate
    commands:
        - command: shell.exec
          params:
            script: |
                echo "noop2"

  - name: depOfShouldNotActivate
    commands:
        - command: shell.exec
          params:
            script: |
                echo "noop2"

  - name: version_gen
    commands:
        - command: generate.tasks
          params:
            files:
              - src/evergreen.json
`
	require.NoError(t, db.ClearCollections(serviceModel.ParserProjectCollection, serviceModel.ProjectRefCollection, patch.Collection, evergreen.ConfigCollection, task.Collection, serviceModel.VersionCollection, build.Collection))
	require.NoError(t, db.CreateCollections(serviceModel.ParserProjectCollection, build.Collection, task.Collection, serviceModel.VersionCollection, serviceModel.ParserProjectCollection, manifest.Collection))
	require.NoError(t, db.EnsureIndex(task.Collection, mongo.IndexModel{
		Keys: task.TaskHistoricalDataIndex,
	}))
	settings := env.Settings()
	testutil.ConfigureIntegrationTest(t, settings)
	require.NoError(t, settings.Set(ctx))
	projectRef := &serviceModel.ProjectRef{
		Id:         "sample",
		Owner:      "evergreen-ci",
		Repo:       "sample",
		Branch:     "main",
		RemotePath: "evergreen.yml",
		Enabled:    true,
		BatchTime:  180,
	}
	require.NoError(t, projectRef.Insert(t.Context()))
	unfinalized := patch.Patch{
		Id:                   mgobson.NewObjectId(),
		Project:              projectRef.Id,
		Author:               "user",
		Githash:              "3c7bfeb82d492dc453e7431be664539c35b5db4b",
		ProjectStorageMethod: evergreen.ProjectStorageMethodDB,
		PatchedProjectConfig: config,
	}
	require.NoError(t, unfinalized.Insert(t.Context()))

	pp := &serviceModel.ParserProject{}
	require.NoError(t, util.UnmarshalYAMLWithFallback([]byte(config), pp))
	pp.Id = unfinalized.Id.Hex()
	require.NoError(t, pp.Insert(t.Context()))

	// schedule patch with task generator for the first run
	handler := makeSchedulePatchHandler(env).(*schedulePatchHandler)
	description := "some text"
	body := patchTasks{
		Description: description,
		Variants:    []patchVariant{{Id: "generate-tasks-for-version", Tasks: []string{"version_gen"}}},
	}
	jsonBody, err := json.Marshal(&body)
	assert.NoError(t, err)
	req, err := http.NewRequest(http.MethodPost, "", bytes.NewBuffer(jsonBody))
	req = gimlet.SetURLVars(req, map[string]string{"patch_id": unfinalized.Id.Hex()})
	assert.NoError(t, err)
	assert.NoError(t, handler.Parse(ctx, req))
	resp := handler.Run(ctx)
	respVersion := resp.Data().(restModel.APIVersion)
	assert.Equal(t, unfinalized.Id.Hex(), *respVersion.Id)
	assert.Equal(t, description, *respVersion.Message)
	tasks, err := task.Find(ctx, task.ByVersion(*respVersion.Id))
	assert.NoError(t, err)
	assert.Len(t, tasks, 1)
	// manually set the task as running and store its generated JSON for simplicity
	err = task.UpdateOne(ctx, task.ById(tasks[0].Id), bson.M{
		"$set": bson.M{
			task.StatusKey: evergreen.TaskStarted,
		}})
	assert.NoError(t, err)
	require.NoError(t, task.GeneratedJSONInsert(ctx, env.Settings(), &tasks[0], generatedProject))
	j := units.NewGenerateTasksJob(env, tasks[0].Version, tasks[0].Id, "1")
	j.Run(context.Background())
	assert.NoError(t, j.Error())

	// now re-configure with tasks that have already been generated but are inactive
	// this task has two dependencies which should also be activated
	handler = makeSchedulePatchHandler(env).(*schedulePatchHandler)
	body = patchTasks{
		Variants: []patchVariant{
			{Id: "testBV4", Tasks: []string{"dependencyTask"}},
		},
	}
	jsonBody, err = json.Marshal(&body)
	assert.NoError(t, err)
	req, err = http.NewRequest(http.MethodPost, "", bytes.NewBuffer(jsonBody))
	req = gimlet.SetURLVars(req, map[string]string{"patch_id": unfinalized.Id.Hex()})
	assert.NoError(t, err)
	assert.NoError(t, handler.Parse(ctx, req))
	resp = handler.Run(ctx)
	respVersion = resp.Data().(restModel.APIVersion)
	assert.Equal(t, unfinalized.Id.Hex(), *respVersion.Id)
	assert.Equal(t, description, *respVersion.Message)
	tasks, err = task.Find(ctx, task.ByVersion(*respVersion.Id))
	assert.NoError(t, err)
	// affirm that pre-existing inactive tasks are all activated now
	for _, foundTask := range tasks {
		if foundTask.BuildVariant == "testBV4" {
			assert.True(t, foundTask.Activated)
		}
	}

	// Check that scheduling a task group works.
	handler = makeSchedulePatchHandler(env).(*schedulePatchHandler)
	body = patchTasks{
		Variants: []patchVariant{
			{Id: "testBV1", Tasks: []string{"some_task_group"}},
		},
	}
	jsonBody, err = json.Marshal(&body)
	assert.NoError(t, err)
	req, err = http.NewRequest(http.MethodPost, "", bytes.NewBuffer(jsonBody))
	req = gimlet.SetURLVars(req, map[string]string{"patch_id": unfinalized.Id.Hex()})
	assert.NoError(t, err)
	assert.NoError(t, handler.Parse(ctx, req))
	resp = handler.Run(ctx)

	respVersion = resp.Data().(restModel.APIVersion)
	assert.Equal(t, unfinalized.Id.Hex(), *respVersion.Id)
	assert.Equal(t, description, *respVersion.Message)
	tasks, err = task.Find(ctx, task.ByVersion(*respVersion.Id))
	assert.NoError(t, err)
	numTGTasksScheduled := 0
	for _, foundTask := range tasks {
		if foundTask.BuildVariant == "testBV1" && foundTask.TaskGroup == "some_task_group" {
			assert.True(t, foundTask.Activated)
			numTGTasksScheduled++
		}
	}
	assert.Equal(t, 2, numTGTasksScheduled, "should have scheduled all task group tasks, except not the disabled one")
}

func TestMergeQueueStatsHandlerParse(t *testing.T) {
	for tName, tCase := range map[string]struct {
		query         string
		expectedStart time.Time
		expectedEnd   time.Time
		expectsError  bool
	}{
		"ExplicitRangeIsUsed": {
			query:         "start_time=2026-12-01T00:00:00.000Z&end_time=2026-12-02T12:00:00.000Z",
			expectedStart: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			expectedEnd:   time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC),
		},
		"MissingStartTimeDefaultsToOneDayBeforeEndTime": {
			query:         "end_time=2026-12-02T00:00:00.000Z",
			expectedStart: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			expectedEnd:   time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
		},
		"StartTimeAfterEndTimeShouldError": {
			query:        "start_time=2026-12-02T00:00:00.000Z&end_time=2026-12-01T00:00:00.000Z",
			expectsError: true,
		},
		"StartTimeEqualToEndTimeShouldError": {
			query:        "start_time=2026-12-01T00:00:00.000Z&end_time=2026-12-01T00:00:00.000Z",
			expectsError: true,
		},
		"MaxRangeIsAllowed": {
			query:         "start_time=2026-11-24T00:00:00.000Z&end_time=2026-12-01T00:00:00.000Z",
			expectedStart: time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC),
			expectedEnd:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		},
		"RangeLongerThanMaxShouldError": {
			query:        "start_time=2026-11-24T00:00:00.000Z&end_time=2026-12-01T00:00:00.001Z",
			expectsError: true,
		},
		"InvalidTimeShouldError": {
			query:        "start_time=yesterday",
			expectsError: true,
		},
	} {
		t.Run(tName, func(t *testing.T) {
			r, err := http.NewRequest(http.MethodGet, "/projects/my-project/merge_queue_stats?"+tCase.query, nil)
			require.NoError(t, err)

			h := makeGetMergeQueueStats().(*mergeQueueStatsHandler)
			err = h.Parse(t.Context(), r)
			if tCase.expectsError {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.True(t, tCase.expectedStart.Equal(h.startTime))
			assert.True(t, tCase.expectedEnd.Equal(h.endTime))
		})
	}

	t.Run("NoQueryParamsDefaultsToLastDay", func(t *testing.T) {
		r, err := http.NewRequest(http.MethodGet, "/projects/my-project/merge_queue_stats", nil)
		require.NoError(t, err)

		h := makeGetMergeQueueStats().(*mergeQueueStatsHandler)
		before := time.Now()
		require.NoError(t, h.Parse(t.Context(), r))
		after := time.Now()

		assert.False(t, h.endTime.Before(before))
		assert.False(t, h.endTime.After(after))
		assert.True(t, h.endTime.Add(-24*time.Hour).Equal(h.startTime))
	})
}

func TestMergeQueueStatsHandlerRun(t *testing.T) {
	require.NoError(t, db.ClearCollections(patch.Collection))
	t.Cleanup(func() { require.NoError(t, db.ClearCollections(patch.Collection)) })

	end := time.Now()
	require.NoError(t, db.Insert(t.Context(), patch.Collection, patch.Patch{
		Id:         mgobson.NewObjectId(),
		Project:    "my-project",
		Alias:      evergreen.CommitQueueAlias,
		Status:     evergreen.VersionSucceeded,
		CreateTime: end.Add(-time.Hour),
	}))

	t.Run("ReturnsStatsForProject", func(t *testing.T) {
		ctx := context.WithValue(t.Context(), RequestContext, &serviceModel.Context{
			ProjectRef: &serviceModel.ProjectRef{Id: "my-project"},
		})
		h := &mergeQueueStatsHandler{startTime: end.Add(-24 * time.Hour), endTime: end}
		resp := h.Run(ctx)
		require.Equal(t, http.StatusOK, resp.Status())

		stats, ok := resp.Data().(restModel.APIMergeQueueStats)
		require.True(t, ok)
		assert.Equal(t, restModel.APIMergeQueueStats{Succeeded: 1}, stats)
	})

	t.Run("MissingProjectReturnsNotFound", func(t *testing.T) {
		ctx := context.WithValue(t.Context(), RequestContext, &serviceModel.Context{})
		h := &mergeQueueStatsHandler{startTime: end.Add(-24 * time.Hour), endTime: end}
		assert.Equal(t, http.StatusNotFound, h.Run(ctx).Status())
	})
}
