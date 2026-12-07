package server

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	jsonpatch "github.com/evanphx/json-patch"
	"github.com/gorilla/mux"
	"github.com/stretchr/testify/require"
)

func TestListConfigsHandler(t *testing.T) {
	t.Run("returns config list", func(t *testing.T) {
		server, mock := newMockServer(t)
		now := time.Now().UTC().Truncate(time.Second)

		rows := sqlmock.NewRows([]string{"id", "config_name", "registry_url", "config", "created_at", "updated_at"}).
			AddRow(1, "test-config", "http://harbor:8080", json.RawMessage(`{"app_config":{}}`), now, now).
			AddRow(2, "prod-config", "http://harbor:8080", json.RawMessage(`{"app_config":{}}`), now, now)
		mock.ExpectQuery("SELECT .+ FROM configs").WillReturnRows(rows)

		req := httptest.NewRequest(http.MethodGet, "/api/configs", nil)
		rr := httptest.NewRecorder()
		server.ListConfigs(rr, req)

		require.Equal(t, http.StatusOK, rr.Code)
		require.Contains(t, rr.Body.String(), "test-config")
		require.Contains(t, rr.Body.String(), "prod-config")
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("empty list", func(t *testing.T) {
		server, mock := newMockServer(t)

		rows := sqlmock.NewRows([]string{"id", "config_name", "registry_url", "config", "created_at", "updated_at"})
		mock.ExpectQuery("SELECT .+ FROM configs").WillReturnRows(rows)

		req := httptest.NewRequest(http.MethodGet, "/api/configs", nil)
		rr := httptest.NewRecorder()
		server.ListConfigs(rr, req)

		require.Equal(t, http.StatusOK, rr.Code)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("db error returns 500", func(t *testing.T) {
		server, mock := newMockServer(t)

		mock.ExpectQuery("SELECT .+ FROM configs").WillReturnError(fmt.Errorf("db error"))

		req := httptest.NewRequest(http.MethodGet, "/api/configs", nil)
		rr := httptest.NewRecorder()
		server.ListConfigs(rr, req)

		require.Equal(t, http.StatusInternalServerError, rr.Code)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestGetConfigHandler(t *testing.T) {
	t.Run("found returns 200", func(t *testing.T) {
		server, mock := newMockServer(t)
		now := time.Now().UTC().Truncate(time.Second)

		rows := sqlmock.NewRows([]string{"id", "config_name", "registry_url", "config", "created_at", "updated_at"}).
			AddRow(1, "test-config", "http://harbor:8080", json.RawMessage(`{"app_config":{}}`), now, now)
		mock.ExpectQuery("SELECT .+ FROM configs WHERE config_name").
			WithArgs("test-config").
			WillReturnRows(rows)

		req := httptest.NewRequest(http.MethodGet, "/api/configs/test-config", nil)
		req = mux.SetURLVars(req, map[string]string{"config": "test-config"})

		rr := httptest.NewRecorder()
		server.GetConfig(rr, req, mux.Vars(req)["config"])

		require.Equal(t, http.StatusOK, rr.Code)
		require.Contains(t, rr.Body.String(), "test-config")
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("not found returns 404", func(t *testing.T) {
		server, mock := newMockServer(t)

		mock.ExpectQuery("SELECT .+ FROM configs WHERE config_name").
			WithArgs("nonexistent").
			WillReturnError(sql.ErrNoRows)

		req := httptest.NewRequest(http.MethodGet, "/api/configs/nonexistent", nil)
		req = mux.SetURLVars(req, map[string]string{"config": "nonexistent"})

		rr := httptest.NewRecorder()
		server.GetConfig(rr, req, mux.Vars(req)["config"])

		require.Equal(t, http.StatusNotFound, rr.Code)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestCreateConfigHandler_InvalidBody(t *testing.T) {
	server, _ := newMockServer(t)

	req := httptest.NewRequest(http.MethodPost, "/api/configs", bytes.NewReader([]byte("not json")))
	req.Header.Set("Content-Type", "application/json")

	rr := httptest.NewRecorder()
	server.CreateConfig(rr, req)

	require.Equal(t, http.StatusBadRequest, rr.Code)
}

func TestCreateConfigHandler_EmptyName(t *testing.T) {
	server, _ := newMockServer(t)

	body := mustMarshalJSON(t, map[string]string{"config_name": ""})
	req := httptest.NewRequest(http.MethodPost, "/api/configs", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	rr := httptest.NewRecorder()
	server.CreateConfig(rr, req)

	require.Equal(t, http.StatusBadRequest, rr.Code)
}

func TestDeleteConfigHandler_NotFound(t *testing.T) {
	server, mock := newMockServer(t)

	mock.ExpectQuery("SELECT .+ FROM configs WHERE config_name").
		WithArgs("nonexistent").
		WillReturnError(fmt.Errorf("db error"))

	req := httptest.NewRequest(http.MethodDelete, "/api/configs/nonexistent", nil)
	req = mux.SetURLVars(req, map[string]string{"config": "nonexistent"})

	rr := httptest.NewRecorder()
	server.DeleteConfig(rr, req, mux.Vars(req)["config"])

	require.Equal(t, http.StatusInternalServerError, rr.Code)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestDeleteConfigHandler_ConfigInUse(t *testing.T) {
	server, mock := newMockServer(t)
	now := time.Now().UTC().Truncate(time.Second)

	mock.ExpectQuery("SELECT .+ FROM configs WHERE config_name").
		WithArgs("used-config").
		WillReturnRows(sqlmock.NewRows([]string{"id", "config_name", "registry_url", "config", "created_at", "updated_at"}).
			AddRow(1, "used-config", "http://harbor:8080", json.RawMessage(`{}`), now, now))

	mock.ExpectQuery("SELECT .+ FROM satellite_configs").
		WithArgs(int32(1)).
		WillReturnRows(sqlmock.NewRows([]string{"satellite_id", "config_id"}).
			AddRow(1, 1))

	req := httptest.NewRequest(http.MethodDelete, "/api/configs/used-config", nil)
	req = mux.SetURLVars(req, map[string]string{"config": "used-config"})

	rr := httptest.NewRecorder()
	server.DeleteConfig(rr, req, mux.Vars(req)["config"])

	require.Equal(t, http.StatusBadRequest, rr.Code)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestConfigValueKeepsPeerDistribution(t *testing.T) {
	const withPeers = `{
		"app_config": {
			"peer_distribution": {
				"enabled": true,
				"gc_peers": [{"id": "satellite-b", "url": "https://satellite-b.example:5000"}]
			}
		}
	}`

	var created ConfigValue
	require.NoError(t, json.Unmarshal([]byte(withPeers), &created))
	stored, err := json.Marshal(created)
	require.NoError(t, err)
	require.Contains(t, string(stored), `"gc_peers"`)
	require.Contains(t, string(stored), "satellite-b")

	const optOut = `{"app_config":{"peer_distribution":{"enabled":false}}}`
	var disabled ConfigValue
	require.NoError(t, json.Unmarshal([]byte(optOut), &disabled))
	encoded, err := json.Marshal(disabled)
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"peer_distribution"`)
}

func TestConfigMergePatchKeepsPeerDistribution(t *testing.T) {
	const patchBody = `{"app_config":{"peer_distribution":{"enabled":true,"gc_peers":[{"id":"satellite-b","url":"https://satellite-b.example:5000"}]}}}`

	var patch ConfigMergePatch
	require.NoError(t, json.Unmarshal([]byte(patchBody), &patch))
	encoded, err := json.Marshal(patch)
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"gc_peers"`)
	require.Contains(t, string(encoded), "satellite-b")
}

func TestConfigMergePatchPreservesExplicitNull(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{name: "omitted", input: `{}`},
		{name: "explicit null", input: `{"app_config":null}`},
		{name: "object", input: `{"app_config":{"log_level":"debug"}}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var patch ConfigMergePatch
			require.NoError(t, json.Unmarshal([]byte(tt.input), &patch))

			encoded, err := json.Marshal(patch)
			require.NoError(t, err)
			require.JSONEq(t, tt.input, string(encoded))
		})
	}
}

// A patch that sets flags to false must turn them off. Re-encoding the patch
// through ConfigMergePatch dropped every false value, so they stayed true.
func TestReadConfigMergePatchTurnsFlagsOff(t *testing.T) {
	const existing = `{
		"app_config": {
			"bring_own_registry": true,
			"use_unsecure": true,
			"encrypt_config": true,
			"log_level": "info",
			"tls": {"skip_verify": true},
			"metrics": {"collect_cpu": true},
			"direct_delivery": {"enabled": true, "image_dir": "/old"},
			"registry_fallback": {"enabled": true, "registries": ["quay.io"]},
			"peer_distribution": {"enabled": true, "timeout": "10s"}
		}
	}`
	const patchBody = `{
		"app_config": {
			"bring_own_registry": false,
			"use_unsecure": false,
			"encrypt_config": false,
			"log_level": "debug",
			"tls": {"skip_verify": false},
			"metrics": {"collect_cpu": false},
			"direct_delivery": {"enabled": false, "image_dir": "/var/lib/rancher/k3s/agent/images"},
			"registry_fallback": {"enabled": false, "registries": ["docker.io"]},
			"peer_distribution": {"enabled": false, "timeout": "30s"}
		}
	}`

	req := httptest.NewRequest(http.MethodPatch, "/api/configs/test-config", bytes.NewReader([]byte(patchBody)))
	patch, err := readConfigMergePatch(httptest.NewRecorder(), req)
	require.NoError(t, err)

	patched, err := jsonpatch.MergePatch([]byte(existing), patch)
	require.NoError(t, err)

	const want = `{
		"app_config": {
			"bring_own_registry": false,
			"use_unsecure": false,
			"encrypt_config": false,
			"log_level": "debug",
			"tls": {"skip_verify": false},
			"metrics": {"collect_cpu": false},
			"direct_delivery": {"enabled": false, "image_dir": "/var/lib/rancher/k3s/agent/images"},
			"registry_fallback": {"enabled": false, "registries": ["docker.io"]},
			"peer_distribution": {"enabled": false, "timeout": "30s"}
		}
	}`
	require.JSONEq(t, want, string(patched))
}

// logLevelPatch returns a valid patch body of exactly size bytes.
func logLevelPatch(size int) string {
	const prefix, suffix = `{"app_config":{"log_level":"`, `"}}`
	return prefix + strings.Repeat("a", size-len(prefix)-len(suffix)) + suffix
}

func TestReadConfigMergePatchAcceptsBodyAtLimit(t *testing.T) {
	body := logLevelPatch(maxConfigPatchBytes)
	req := httptest.NewRequest(http.MethodPatch, "/api/configs/test-config", strings.NewReader(body))
	patch, err := readConfigMergePatch(httptest.NewRecorder(), req)
	require.NoError(t, err)
	require.Len(t, patch, maxConfigPatchBytes)
}

func TestUpdateConfigHandler_RejectsBadBody(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		code int
	}{
		{"not json", `not json`, http.StatusBadRequest},
		{"array", `[]`, http.StatusBadRequest},
		{"wrong type", `{"app_config":{"use_unsecure":"yes"}}`, http.StatusBadRequest},
		{"too large", logLevelPatch(maxConfigPatchBytes + 1), http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// No database calls are expected: reaching the database would fail with a 500.
			server, _ := newMockServer(t)
			req := httptest.NewRequest(http.MethodPatch, "/api/configs/test-config", strings.NewReader(tc.body))
			rr := httptest.NewRecorder()

			server.UpdateConfig(rr, req, "test-config")

			require.Equal(t, tc.code, rr.Code, rr.Body.String())
		})
	}
}

func TestUpdateConfigHandler_RollbackFailureDoesNotCorruptResponse(t *testing.T) {
	server, mock := newMockServer(t)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT .+ FROM configs WHERE config_name").
		WithArgs("nonexistent").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectRollback().
		WillReturnError(sql.ErrTxDone)

	body := []byte(`{"app_config":{}}`)
	req := httptest.NewRequest(http.MethodPut, "/api/configs/nonexistent", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	rr := httptest.NewRecorder()
	server.UpdateConfig(rr, req, "nonexistent")

	require.Equal(t, http.StatusNotFound, rr.Code)
	var resp map[string]any
	err := json.Unmarshal(rr.Body.Bytes(), &resp)
	require.NoError(t, err, "Response body should be valid single JSON: %s", rr.Body.String())
	require.Contains(t, rr.Body.String(), "config not found")
	require.NotContains(t, rr.Body.String(), "Failed to rollback transaction")
	require.NoError(t, mock.ExpectationsWereMet())
}
