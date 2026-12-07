package server

import (
	"bytes"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/container-registry/harbor-satellite/internal/groundcontrol/database"
	"github.com/gorilla/mux"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func newMockServer(t *testing.T) (*Server, sqlmock.Sqlmock) {
	t.Helper()

	db, mock, err := sqlmock.New()
	require.NoError(t, err)

	t.Cleanup(func() {
		mock.ExpectClose()
		require.NoError(t, db.Close())
	})

	return &Server{
		db:        db,
		dbQueries: database.New(db),
	}, mock
}

func TestSyncHandler_WithCachedImages(t *testing.T) {
	server, mock := newMockServer(t)

	now := time.Now().UTC().Truncate(time.Second)

	// Mock GetSatellite
	satRows := sqlmock.NewRows([]string{"id", "name", "created_at", "updated_at", "last_seen", "heartbeat_interval"}).
		AddRow(1, "edge-01", now, now, sql.NullTime{}, sql.NullString{})
	mock.ExpectQuery("SELECT .+ FROM satellites WHERE name").
		WithArgs("edge-01").
		WillReturnRows(satRows)

	// Mock GetRobotAccBySatelliteID
	robotRows := sqlmock.NewRows([]string{"id", "robot_name", "robot_secret_hash", "robot_id", "satellite_id", "robot_expiry", "created_at", "updated_at"}).
		AddRow(1, "robot$satellite-edge-01", "hashed-secret", "100", 1, sql.NullTime{}, now, now)
	mock.ExpectQuery("SELECT .+ FROM robot_accounts WHERE satellite_id").
		WithArgs(int32(1)).
		WillReturnRows(robotRows)

	// Mock BatchInsertArtifacts
	mock.ExpectExec("INSERT INTO artifacts").
		WithArgs(
			pq.Array([]string{
				"localhost:8585/library/nginx:latest@sha256:abc",
				"localhost:8585/library/alpine:3.18@sha256:def",
			}),
			pq.Array([]int64{50000, 5000}),
		).
		WillReturnResult(sqlmock.NewResult(0, 2))

	// Mock GetArtifactIDsByReferences
	artifactRows := sqlmock.NewRows([]string{"id", "reference", "size_bytes", "created_at"}).
		AddRow(int32(10), "localhost:8585/library/nginx:latest@sha256:abc", int64(50000), now).
		AddRow(int32(11), "localhost:8585/library/alpine:3.18@sha256:def", int64(5000), now)
	mock.ExpectQuery("SELECT .+ FROM artifacts").
		WithArgs(pq.Array([]string{
			"localhost:8585/library/nginx:latest@sha256:abc",
			"localhost:8585/library/alpine:3.18@sha256:def",
		})).
		WillReturnRows(artifactRows)

	// Mock InsertSatelliteStatus (with artifact_ids)
	statusRows := sqlmock.NewRows([]string{
		"id", "satellite_id", "activity", "latest_state_digest", "latest_config_digest",
		"cpu_percent", "memory_used_bytes", "storage_used_bytes", "last_sync_duration_ms",
		"image_count", "reported_at", "created_at", "artifact_ids",
	}).AddRow(
		1, 1, "", sql.NullString{}, sql.NullString{},
		sql.NullString{}, sql.NullInt64{}, sql.NullInt64{}, sql.NullInt64{},
		sql.NullInt32{Int32: 2, Valid: true}, now, now, pq.Array([]int32{10, 11}),
	)
	mock.ExpectQuery("INSERT INTO satellite_status").WillReturnRows(statusRows)

	// Mock UpdateSatelliteLastSeen
	mock.ExpectExec("UPDATE satellites SET last_seen").WillReturnResult(sqlmock.NewResult(0, 1))

	reqBody := SatelliteStatusRequest{
		Name:               "edge-01",
		ImageCount:         2,
		RequestCreatedTime: now,
		CachedImages: []CachedImageReport{
			{Reference: "localhost:8585/library/nginx:latest@sha256:abc", SizeBytes: 50000},
			{Reference: "localhost:8585/library/alpine:3.18@sha256:def", SizeBytes: 5000},
		},
	}
	body := mustMarshalJSON(t, reqBody)
	req := httptest.NewRequest(http.MethodPost, "/satellites/sync", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	rr := httptest.NewRecorder()
	server.SyncSatellite(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	require.NoError(t, mock.ExpectationsWereMet())
}

// serverReceiveTime checks that reported_at comes from Ground Control's clock.
type serverReceiveTime struct {
	since time.Time
}

func (m serverReceiveTime) Match(value driver.Value) bool {
	reportedAt, ok := value.(time.Time)
	return ok && !reportedAt.Before(m.since) && !reportedAt.After(time.Now()) && reportedAt.Location() == time.UTC
}

func TestSyncHandler_NoCachedImages(t *testing.T) {
	server, mock := newMockServer(t)

	now := time.Now().UTC().Truncate(time.Second)

	satRows := sqlmock.NewRows([]string{"id", "name", "created_at", "updated_at", "last_seen", "heartbeat_interval"}).
		AddRow(1, "edge-01", now, now, sql.NullTime{}, sql.NullString{})
	mock.ExpectQuery("SELECT .+ FROM satellites WHERE name").
		WithArgs("edge-01").
		WillReturnRows(satRows)

	// Mock GetRobotAccBySatelliteID
	robotRows := sqlmock.NewRows([]string{"id", "robot_name", "robot_secret_hash", "robot_id", "satellite_id", "robot_expiry", "created_at", "updated_at"}).
		AddRow(1, "robot$satellite-edge-01", "hashed-secret", "100", 1, sql.NullTime{}, now, now)
	mock.ExpectQuery("SELECT .+ FROM robot_accounts WHERE satellite_id").
		WithArgs(int32(1)).
		WillReturnRows(robotRows)

	statusRows := sqlmock.NewRows([]string{
		"id", "satellite_id", "activity", "latest_state_digest", "latest_config_digest",
		"cpu_percent", "memory_used_bytes", "storage_used_bytes", "last_sync_duration_ms",
		"image_count", "reported_at", "created_at", "artifact_ids",
	}).AddRow(
		1, 1, "", sql.NullString{}, sql.NullString{},
		sql.NullString{}, sql.NullInt64{}, sql.NullInt64{}, sql.NullInt64{},
		sql.NullInt32{Int32: 0, Valid: true}, now, now, pq.Array([]int32(nil)),
	)
	mock.ExpectQuery("INSERT INTO satellite_status").
		WithArgs(int32(1), "", nil, nil, "0.00", int64(0), int64(0), int64(0), int32(0),
			serverReceiveTime{since: time.Now()}, pq.Array([]int32(nil))).
		WillReturnRows(statusRows)

	mock.ExpectExec("UPDATE satellites SET last_seen").WillReturnResult(sqlmock.NewResult(0, 1))

	reqBody := SatelliteStatusRequest{
		Name:               "edge-01",
		RequestCreatedTime: now.Add(24 * time.Hour),
	}
	body := mustMarshalJSON(t, reqBody)
	req := httptest.NewRequest(http.MethodPost, "/satellites/sync", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	rr := httptest.NewRecorder()
	server.SyncSatellite(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestSyncHandler_UnknownSatellite(t *testing.T) {
	server, mock := newMockServer(t)

	mock.ExpectQuery("SELECT .+ FROM satellites WHERE name").
		WithArgs("unknown").
		WillReturnError(sql.ErrNoRows)

	reqBody := SatelliteStatusRequest{
		Name:               "unknown",
		RequestCreatedTime: time.Now().UTC(),
	}
	body := mustMarshalJSON(t, reqBody)
	req := httptest.NewRequest(http.MethodPost, "/satellites/sync", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	rr := httptest.NewRecorder()
	server.SyncSatellite(rr, req)

	require.Equal(t, http.StatusForbidden, rr.Code)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestGetCachedImagesHandler(t *testing.T) {
	t.Run("returns cached images for satellite", func(t *testing.T) {
		server, mock := newMockServer(t)

		now := time.Now().UTC().Truncate(time.Second)

		satRows := sqlmock.NewRows([]string{"id", "name", "created_at", "updated_at", "last_seen", "heartbeat_interval"}).
			AddRow(1, "edge-01", now, now, sql.NullTime{}, sql.NullString{})
		mock.ExpectQuery("SELECT .+ FROM satellites WHERE name").
			WithArgs("edge-01").
			WillReturnRows(satRows)

		artifactRows := sqlmock.NewRows([]string{"id", "reference", "size_bytes", "created_at"}).
			AddRow(int32(10), "localhost:8585/library/nginx:latest@sha256:abc", int64(50000), now).
			AddRow(int32(11), "localhost:8585/library/alpine:3.18@sha256:def", int64(5000), now)
		mock.ExpectQuery("SELECT .+ FROM artifacts").
			WithArgs(int32(1)).
			WillReturnRows(artifactRows)

		req := httptest.NewRequest(http.MethodGet, "/api/satellites/edge-01/images", nil)
		req = mux.SetURLVars(req, map[string]string{"satellite": "edge-01"})

		rr := httptest.NewRecorder()
		server.GetCachedImages(rr, req, mux.Vars(req)["satellite"])

		require.Equal(t, http.StatusOK, rr.Code)

		var artifacts []struct {
			ID        int32     `json:"ID"`
			Reference string    `json:"Reference"`
			SizeBytes int64     `json:"SizeBytes"`
			CreatedAt time.Time `json:"CreatedAt"`
		}
		err := json.NewDecoder(rr.Body).Decode(&artifacts)
		require.NoError(t, err)
		require.Len(t, artifacts, 2)
		require.Equal(t, "localhost:8585/library/nginx:latest@sha256:abc", artifacts[0].Reference)
		require.Equal(t, int64(50000), artifacts[0].SizeBytes)
		require.Equal(t, "localhost:8585/library/alpine:3.18@sha256:def", artifacts[1].Reference)
		require.Equal(t, int64(5000), artifacts[1].SizeBytes)

		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("satellite not found returns 404", func(t *testing.T) {
		server, mock := newMockServer(t)

		mock.ExpectQuery("SELECT .+ FROM satellites WHERE name").
			WithArgs("nonexistent").
			WillReturnError(sql.ErrNoRows)

		req := httptest.NewRequest(http.MethodGet, "/api/satellites/nonexistent/images", nil)
		req = mux.SetURLVars(req, map[string]string{"satellite": "nonexistent"})

		rr := httptest.NewRecorder()
		server.GetCachedImages(rr, req, mux.Vars(req)["satellite"])

		require.Equal(t, http.StatusNotFound, rr.Code)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("no cached images returns empty array", func(t *testing.T) {
		server, mock := newMockServer(t)

		now := time.Now().UTC().Truncate(time.Second)

		satRows := sqlmock.NewRows([]string{"id", "name", "created_at", "updated_at", "last_seen", "heartbeat_interval"}).
			AddRow(1, "edge-01", now, now, sql.NullTime{}, sql.NullString{})
		mock.ExpectQuery("SELECT .+ FROM satellites WHERE name").
			WithArgs("edge-01").
			WillReturnRows(satRows)

		emptyRows := sqlmock.NewRows([]string{"id", "reference", "size_bytes", "created_at"})
		mock.ExpectQuery("SELECT .+ FROM artifacts").
			WithArgs(int32(1)).
			WillReturnRows(emptyRows)

		req := httptest.NewRequest(http.MethodGet, "/api/satellites/edge-01/images", nil)
		req = mux.SetURLVars(req, map[string]string{"satellite": "edge-01"})

		rr := httptest.NewRecorder()
		server.GetCachedImages(rr, req, mux.Vars(req)["satellite"])

		require.Equal(t, http.StatusOK, rr.Code)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestSyncHandler_InvalidBody(t *testing.T) {
	server, _ := newMockServer(t)

	req := httptest.NewRequest(http.MethodPost, "/satellites/sync", bytes.NewReader([]byte("not json")))
	req.Header.Set("Content-Type", "application/json")

	rr := httptest.NewRecorder()
	server.SyncSatellite(rr, req)

	require.Equal(t, http.StatusBadRequest, rr.Code)
}

func TestSyncHandler_InvalidHeartbeatInterval(t *testing.T) {
	server, mock := newMockServer(t)

	now := time.Now().UTC().Truncate(time.Second)

	satRows := sqlmock.NewRows([]string{"id", "name", "created_at", "updated_at", "last_seen", "heartbeat_interval"}).
		AddRow(1, "edge-01", now, now, sql.NullTime{}, sql.NullString{})
	mock.ExpectQuery("SELECT .+ FROM satellites WHERE name").
		WithArgs("edge-01").
		WillReturnRows(satRows)

	reqBody := SatelliteStatusRequest{
		Name:                "edge-01",
		StateReportInterval: "bad-format",
		RequestCreatedTime:  now,
	}
	body := mustMarshalJSON(t, reqBody)
	req := httptest.NewRequest(http.MethodPost, "/satellites/sync", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	rr := httptest.NewRecorder()
	server.SyncSatellite(rr, req)

	require.Equal(t, http.StatusBadRequest, rr.Code)
	require.NoError(t, mock.ExpectationsWereMet())
}

// state_report_interval is optional, so a sync without it must still succeed
// when the robot has an expiry, and the refresh check must use the default interval.
func TestSyncHandler_RobotExpiryWithoutHeartbeatInterval(t *testing.T) {
	tests := []struct {
		name        string
		interval    string
		expiresIn   time.Duration
		wantRefresh bool
	}{
		{name: "no interval, robot expires within two default intervals", interval: "", expiresIn: 3 * time.Minute, wantRefresh: true},
		{name: "no interval, robot expires later", interval: "", expiresIn: time.Hour, wantRefresh: false},
		{name: "reported interval is used over the default", interval: "@every 00h00m30s", expiresIn: 3 * time.Minute, wantRefresh: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, mock := newMockServer(t)

			now := time.Now().UTC().Truncate(time.Second)

			satRows := sqlmock.NewRows([]string{"id", "name", "created_at", "updated_at", "last_seen", "heartbeat_interval"}).
				AddRow(1, "edge-01", now, now, sql.NullTime{}, sql.NullString{})
			mock.ExpectQuery("SELECT .+ FROM satellites WHERE name").
				WithArgs("edge-01").
				WillReturnRows(satRows)

			expiry := sql.NullTime{Time: time.Now().Add(tt.expiresIn), Valid: true}
			robotRows := sqlmock.NewRows([]string{"id", "robot_name", "robot_secret_hash", "robot_id", "satellite_id", "robot_expiry", "created_at", "updated_at"}).
				AddRow(1, "robot$satellite-edge-01", "hashed-secret", "100", 1, expiry, now, now)
			mock.ExpectQuery("SELECT .+ FROM robot_accounts WHERE satellite_id").
				WithArgs(int32(1)).
				WillReturnRows(robotRows)

			statusRows := sqlmock.NewRows([]string{
				"id", "satellite_id", "activity", "latest_state_digest", "latest_config_digest",
				"cpu_percent", "memory_used_bytes", "storage_used_bytes", "last_sync_duration_ms",
				"image_count", "reported_at", "created_at", "artifact_ids",
			}).AddRow(
				1, 1, "", sql.NullString{}, sql.NullString{},
				sql.NullString{}, sql.NullInt64{}, sql.NullInt64{}, sql.NullInt64{},
				sql.NullInt32{Int32: 0, Valid: true}, now, now, pq.Array([]int32(nil)),
			)
			mock.ExpectQuery("INSERT INTO satellite_status").WillReturnRows(statusRows)
			mock.ExpectExec("UPDATE satellites SET last_seen").WillReturnResult(sqlmock.NewResult(0, 1))

			reqBody := SatelliteStatusRequest{
				Name:                "edge-01",
				StateReportInterval: tt.interval,
				RequestCreatedTime:  now,
			}
			body := mustMarshalJSON(t, reqBody)
			req := httptest.NewRequest(http.MethodPost, "/satellites/sync", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")

			rr := httptest.NewRecorder()
			server.SyncSatellite(rr, req)

			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

			var resp SatelliteSyncResponse
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
			if tt.wantRefresh {
				require.Contains(t, resp.Events, "refresh_credentials")
			} else {
				require.NotContains(t, resp.Events, "refresh_credentials")
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestSyncHandler_BatchInsertArtifactsFails(t *testing.T) {
	server, mock := newMockServer(t)

	now := time.Now().UTC().Truncate(time.Second)

	satRows := sqlmock.NewRows([]string{"id", "name", "created_at", "updated_at", "last_seen", "heartbeat_interval"}).
		AddRow(1, "edge-01", now, now, sql.NullTime{}, sql.NullString{})
	mock.ExpectQuery("SELECT .+ FROM satellites WHERE name").
		WithArgs("edge-01").
		WillReturnRows(satRows)

	// Mock GetRobotAccBySatelliteID
	robotRows := sqlmock.NewRows([]string{"id", "robot_name", "robot_secret_hash", "robot_id", "satellite_id", "robot_expiry", "created_at", "updated_at"}).
		AddRow(1, "robot$satellite-edge-01", "hashed-secret", "100", 1, sql.NullTime{}, now, now)
	mock.ExpectQuery("SELECT .+ FROM robot_accounts WHERE satellite_id").
		WithArgs(int32(1)).
		WillReturnRows(robotRows)

	mock.ExpectExec("INSERT INTO artifacts").
		WithArgs(
			pq.Array([]string{"localhost:8585/nginx:latest@sha256:abc"}),
			pq.Array([]int64{50000}),
		).
		WillReturnError(fmt.Errorf("db connection lost"))

	reqBody := SatelliteStatusRequest{
		Name:               "edge-01",
		RequestCreatedTime: now,
		CachedImages: []CachedImageReport{
			{Reference: "localhost:8585/nginx:latest@sha256:abc", SizeBytes: 50000},
		},
	}
	body := mustMarshalJSON(t, reqBody)
	req := httptest.NewRequest(http.MethodPost, "/satellites/sync", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	rr := httptest.NewRecorder()
	server.SyncSatellite(rr, req)

	require.Equal(t, http.StatusInternalServerError, rr.Code)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestGetCachedImagesHandler_DBFailure(t *testing.T) {
	server, mock := newMockServer(t)

	now := time.Now().UTC().Truncate(time.Second)

	satRows := sqlmock.NewRows([]string{"id", "name", "created_at", "updated_at", "last_seen", "heartbeat_interval"}).
		AddRow(1, "edge-01", now, now, sql.NullTime{}, sql.NullString{})
	mock.ExpectQuery("SELECT .+ FROM satellites WHERE name").
		WithArgs("edge-01").
		WillReturnRows(satRows)

	mock.ExpectQuery("SELECT .+ FROM artifacts").
		WithArgs(int32(1)).
		WillReturnError(fmt.Errorf("db timeout"))

	req := httptest.NewRequest(http.MethodGet, "/api/satellites/edge-01/images", nil)
	req = mux.SetURLVars(req, map[string]string{"satellite": "edge-01"})

	rr := httptest.NewRecorder()
	server.GetCachedImages(rr, req, mux.Vars(req)["satellite"])

	require.Equal(t, http.StatusInternalServerError, rr.Code)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestCachedImageJSON(t *testing.T) {
	t.Run("serialization roundtrip", func(t *testing.T) {
		original := SatelliteStatusRequest{
			Name:       "edge-01",
			ImageCount: 2,
			CachedImages: []CachedImageReport{
				{Reference: "localhost:8585/nginx:latest@sha256:abc", SizeBytes: 50000},
				{Reference: "localhost:8585/alpine:3.18@sha256:def", SizeBytes: 5000},
			},
		}

		data, err := json.Marshal(original)
		require.NoError(t, err)

		var decoded SatelliteStatusRequest
		err = json.Unmarshal(data, &decoded)
		require.NoError(t, err)

		require.Equal(t, original.Name, decoded.Name)
		require.Equal(t, original.ImageCount, decoded.ImageCount)
		require.Len(t, decoded.CachedImages, 2)
		require.Equal(t, original.CachedImages[0].Reference, decoded.CachedImages[0].Reference)
		require.Equal(t, original.CachedImages[0].SizeBytes, decoded.CachedImages[0].SizeBytes)
		require.Equal(t, original.CachedImages[1].Reference, decoded.CachedImages[1].Reference)
		require.Equal(t, original.CachedImages[1].SizeBytes, decoded.CachedImages[1].SizeBytes)
	})

	t.Run("omits cached_images when empty", func(t *testing.T) {
		original := SatelliteStatusRequest{
			Name:       "edge-01",
			ImageCount: 0,
		}

		data, err := json.Marshal(original)
		require.NoError(t, err)
		require.NotContains(t, string(data), "cached_images")
	})
}
