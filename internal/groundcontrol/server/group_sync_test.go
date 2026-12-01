package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

type syncGroupRow struct {
	id       int32
	name     string
	projects []string
}

func TestSyncGroupKeepsProjectsFromOtherGroups(t *testing.T) {
	projects, steps := runSyncGroup(t, http.StatusOK, []GroupArtifact{
		{Repository: "store-a/app", Tag: []string{"latest"}},
	}, []syncGroupRow{
		{id: 1, name: "edge-a", projects: []string{"store-a"}},
		{id: 2, name: "edge-b", projects: []string{"store-b"}},
	}, false)

	require.Equal(t, []string{"state", "robot"}, steps)
	require.Equal(t, []string{"store-a", "store-b"}, projects)
}

func TestSyncGroupDropsProjectRemovedFromSyncedGroup(t *testing.T) {
	// store-old used to be on edge-a. This sync marks it deleted, and the
	// group row that comes back no longer lists it.
	projects, steps := runSyncGroup(t, http.StatusOK, []GroupArtifact{
		{Repository: "store-old/app", Tag: []string{"latest"}, Deleted: true},
		{Repository: "store-a/app", Tag: []string{"latest"}},
	}, []syncGroupRow{
		{id: 1, name: "edge-a", projects: []string{"store-a"}},
		{id: 2, name: "edge-b", projects: []string{"store-b"}},
	}, false)

	require.Equal(t, []string{"state", "robot"}, steps)
	require.Equal(t, []string{"store-a", "store-b"}, projects)
	require.NotContains(t, projects, "store-old")
}

func TestSyncGroupDedupesProjectsSharedByGroups(t *testing.T) {
	projects, _ := runSyncGroup(t, http.StatusOK, []GroupArtifact{
		{Repository: "store-a/app", Tag: []string{"latest"}},
		{Repository: "store-b/app", Tag: []string{"latest"}},
	}, []syncGroupRow{
		{id: 1, name: "edge-a", projects: []string{"store-a", "store-b"}},
		{id: 2, name: "edge-b", projects: []string{"store-b", "store-c"}},
	}, false)

	require.Equal(t, []string{"store-a", "store-b", "store-c"}, projects)
}

func TestSyncGroupLeavesRobotsAloneWhenStatePushFails(t *testing.T) {
	projects, steps := runSyncGroup(t, http.StatusInternalServerError, []GroupArtifact{
		{Repository: "store-a/app", Tag: []string{"latest"}},
	}, []syncGroupRow{
		{id: 1, name: "edge-a", projects: []string{"store-a"}},
		{id: 2, name: "edge-b", projects: []string{"store-b"}},
	}, true)

	require.Equal(t, []string{"state"}, steps)
	require.Empty(t, projects)
}

func TestSyncGroupRejectsMissingHarborProject(t *testing.T) {
	// If a referenced Harbor project does not exist, SyncGroup should fail
	// fast with 400 Bad Request. No DB work and no state push happen, so
	// the sqlmock has no expectations to meet.
	server, mock := newMockServer(t)
	fake := &fakeGroupSync{projectExists: func(_ context.Context, name string) (bool, error) {
		return name == "store-a", nil
	}}
	server.groupSync = fake

	body, err := json.Marshal(GroupSyncRequest{
		Group: "edge-a",
		Artifacts: []GroupArtifact{
			{Repository: "store-a/app", Tag: []string{"latest"}},
			{Repository: "store-missing/app", Tag: []string{"latest"}},
		},
	})
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/api/groups/sync", bytes.NewReader(body))
	rr := httptest.NewRecorder()
	server.SyncGroup(rr, req)

	require.Equal(t, http.StatusBadRequest, rr.Code)
	require.Contains(t, rr.Body.String(), "store-missing")
	require.Empty(t, fake.steps)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestSyncGroupSkipsReservedSatelliteProjectInValidation(t *testing.T) {
	// The reserved "satellite" project is created later by
	// CreateSatelliteProject when Harbor reports it missing, so the
	// validation loop must skip it. Otherwise a group referencing e.g.
	// satellite/alpine returns 400 on a fresh Harbor instead of reaching
	// the create-or-find branch that provisions it.
	server, mock := newMockServer(t)
	now := time.Now().UTC().Truncate(time.Second)

	group := syncGroupRow{id: 1, name: "edge-a", projects: []string{"satellite", "store-a"}}

	fake := &fakeGroupSync{projectExists: func(_ context.Context, name string) (bool, error) {
		// Fresh Harbor: satellite does not exist yet, store-a does.
		return name == "store-a", nil
	}}
	server.groupSync = fake

	mock.ExpectBegin()
	mock.ExpectExec("pg_advisory_xact_lock").WithArgs(membershipLockID).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("INSERT INTO groups").WillReturnRows(groupRows(now, group))
	mock.ExpectQuery("WHERE group_id").WithArgs(group.id).
		WillReturnRows(sqlmock.NewRows([]string{"satellite_id", "group_id"}).AddRow(7, group.id))
	mock.ExpectQuery("FROM robot_accounts").
		WithArgs(int32(7)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "robot_name", "robot_secret_hash", "robot_id", "satellite_id", "robot_expiry", "created_at", "updated_at",
		}).AddRow(3, "robot$sat", "hash", "99", 7, nil, now, now))
	mock.ExpectQuery("WHERE satellite_id").WithArgs(int32(7)).
		WillReturnRows(sqlmock.NewRows([]string{"satellite_id", "group_id"}).AddRow(7, group.id))
	mock.ExpectQuery("WHERE id").WithArgs(group.id).WillReturnRows(groupRows(now, group))
	mock.ExpectCommit()

	body, err := json.Marshal(GroupSyncRequest{
		Group: "edge-a",
		Artifacts: []GroupArtifact{
			{Repository: "satellite/alpine", Tag: []string{"latest"}},
			{Repository: "store-a/app", Tag: []string{"latest"}},
		},
	})
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/api/groups/sync", bytes.NewReader(body))
	rr := httptest.NewRecorder()
	server.SyncGroup(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	require.Equal(t, []string{"state", "robot"}, fake.steps)
	require.Equal(t, []string{"satellite", "store-a"}, fake.projects)
	require.True(t, fake.satelliteProjectNew, "CreateSatelliteProject should run when Harbor reports satellite missing")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestSyncGroupReportsHarborLookupFailureAsBadGateway(t *testing.T) {
	// If the Harbor project lookup itself errors, SyncGroup should respond
	// with 502 Bad Gateway and the underlying error should surface in the
	// message.
	server, mock := newMockServer(t)
	fake := &fakeGroupSync{projectExists: func(context.Context, string) (bool, error) {
		return false, errors.New("harbor unreachable")
	}}
	server.groupSync = fake

	body, err := json.Marshal(GroupSyncRequest{
		Group: "edge-a",
		Artifacts: []GroupArtifact{
			{Repository: "store-a/app", Tag: []string{"latest"}},
		},
	})
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/api/groups/sync", bytes.NewReader(body))
	rr := httptest.NewRecorder()
	server.SyncGroup(rr, req)

	require.Equal(t, http.StatusBadGateway, rr.Code)
	require.Contains(t, rr.Body.String(), "store-a")
	require.Contains(t, rr.Body.String(), "harbor unreachable")
	require.Empty(t, fake.steps)
	require.NoError(t, mock.ExpectationsWereMet())
}

func runSyncGroup(t *testing.T, wantStatus int, artifacts []GroupArtifact, groups []syncGroupRow, failState bool) ([]string, []string) {
	t.Helper()

	server, mock := newMockServer(t)
	now := time.Now().UTC().Truncate(time.Second)

	fake := &fakeGroupSync{failState: failState}
	server.groupSync = fake

	mock.ExpectBegin()
	mock.ExpectExec("pg_advisory_xact_lock").WithArgs(membershipLockID).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("INSERT INTO groups").
		WillReturnRows(groupRows(now, groups[0]))
	memberRows := sqlmock.NewRows([]string{"satellite_id", "group_id"}).AddRow(7, groups[0].id)
	mock.ExpectQuery("WHERE group_id").WithArgs(groups[0].id).WillReturnRows(memberRows)

	if !failState {
		mock.ExpectQuery("FROM robot_accounts").
			WithArgs(int32(7)).
			WillReturnRows(sqlmock.NewRows([]string{
				"id", "robot_name", "robot_secret_hash", "robot_id", "satellite_id", "robot_expiry", "created_at", "updated_at",
			}).AddRow(3, "robot$sat", "hash", "99", 7, nil, now, now))
		membership := sqlmock.NewRows([]string{"satellite_id", "group_id"})
		for _, group := range groups {
			membership.AddRow(7, group.id)
		}
		mock.ExpectQuery("WHERE satellite_id").WithArgs(int32(7)).WillReturnRows(membership)
		for _, group := range groups {
			mock.ExpectQuery("WHERE id").WithArgs(group.id).WillReturnRows(groupRows(now, group))
		}
		mock.ExpectCommit()
	} else {
		mock.ExpectRollback()
	}

	body, err := json.Marshal(GroupSyncRequest{Group: groups[0].name, Artifacts: artifacts})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/groups/sync", bytes.NewReader(body))
	rr := httptest.NewRecorder()
	server.SyncGroup(rr, req)

	require.Equal(t, wantStatus, rr.Code)
	require.NoError(t, mock.ExpectationsWereMet())
	return fake.projects, fake.steps
}

func groupRows(now time.Time, group syncGroupRow) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"id", "group_name", "registry_url", "projects", "created_at", "updated_at"}).
		AddRow(group.id, group.name, "http://harbor:8080", pq.Array(group.projects), now, now)
}

// fakeGroupSync records the Harbor calls SyncGroup makes.
type fakeGroupSync struct {
	failState           bool
	projectExists       func(ctx context.Context, name string) (bool, error)
	steps               []string
	projects            []string
	satelliteProjectNew bool
}

func (f *fakeGroupSync) ProjectExists(ctx context.Context, name string) (bool, error) {
	if f.projectExists != nil {
		return f.projectExists(ctx, name)
	}
	return true, nil
}

func (f *fakeGroupSync) CreateSatelliteProject(context.Context) (bool, error) {
	f.satelliteProjectNew = true
	return true, nil
}

func (f *fakeGroupSync) CreateStateArtifact(context.Context, GroupSyncRequest) error {
	f.steps = append(f.steps, "state")
	if f.failState {
		return errors.New("state push failed")
	}
	return nil
}

func (f *fakeGroupSync) UpdateRobotProjects(_ context.Context, projects []string, _ string) error {
	f.steps = append(f.steps, "robot")
	f.projects = append([]string(nil), projects...)
	return nil
}
