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
	"github.com/container-registry/harbor-satellite/internal/shared/env"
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

type captureConfigArg struct {
	got *[]byte
}

func (a captureConfigArg) Match(v driver.Value) bool {
	switch b := v.(type) {
	case []byte:
		*a.got = append([]byte(nil), b...)
	case string:
		*a.got = []byte(b)
	default:
		return false
	}
	return true
}

func TestUpdateConfigHandler_RejectsInvalidPatchShape(t *testing.T) {
	server, _ := newMockServer(t)

	req := httptest.NewRequest(http.MethodPatch, "/api/configs/test-config", bytes.NewReader([]byte(`{"app_config":"not-an-object"}`)))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()

	server.UpdateConfig(rr, req, "test-config")

	require.Equal(t, http.StatusBadRequest, rr.Code)
}

func TestUpdateConfigHandler_PreservesFalseValues(t *testing.T) {
	harborServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer harborServer.Close()

	prevURL, prevUser, prevPass := env.GC.Harbor.URL, env.GC.Harbor.Username, env.GC.Harbor.Password
	env.GC.Harbor.URL = harborServer.URL
	env.GC.Harbor.Username = "admin"
	env.GC.Harbor.Password = "password"
	t.Cleanup(func() {
		env.GC.Harbor.URL = prevURL
		env.GC.Harbor.Username = prevUser
		env.GC.Harbor.Password = prevPass
	})

	server, mock := newMockServer(t)
	now := time.Now().UTC().Truncate(time.Second)
	existingConfig := `{"app_config":{"bring_own_registry":true,"use_unsecure":true,"encrypt_config":true,"log_level":"info","tls":{"skip_verify":true},"metrics":{"collect_cpu":true},"direct_delivery":{"enabled":true,"image_dir":"/var/lib/rancher/k3s/agent/images"},"registry_fallback":{"enabled":true,"registries":["docker.io"]},"peer_distribution":{"enabled":true,"timeout":"30s"}}}`

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT .+ FROM configs WHERE config_name").
		WithArgs("test-config").
		WillReturnRows(sqlmock.NewRows([]string{"id", "config_name", "registry_url", "config", "created_at", "updated_at"}).
			AddRow(1, "test-config", "http://harbor:8080", json.RawMessage(existingConfig), now, now))

	var updatedConfig []byte
	mock.ExpectQuery("UPDATE configs").
		WithArgs("test-config", harborServer.URL, captureConfigArg{got: &updatedConfig}).
		WillReturnError(fmt.Errorf("stop after capturing config"))
	mock.ExpectRollback()

	patch := []byte(`{"app_config":{"bring_own_registry":false,"use_unsecure":false,"encrypt_config":false,"log_level":"debug","tls":{"skip_verify":false},"metrics":{"collect_cpu":false},"direct_delivery":{"enabled":false,"image_dir":"/var/lib/rancher/k3s/agent/images"},"registry_fallback":{"enabled":false,"registries":["docker.io"]},"peer_distribution":{"enabled":false,"timeout":"30s"}}}`)
	req := httptest.NewRequest(http.MethodPatch, "/api/configs/test-config", bytes.NewReader(patch))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()

	server.UpdateConfig(rr, req, "test-config")

	require.NotEmpty(t, updatedConfig, "handler should attempt to persist the merged config")
	var merged map[string]any
	require.NoError(t, json.Unmarshal(updatedConfig, &merged))
	appConfig, ok := merged["app_config"].(map[string]any)
	require.True(t, ok, "merged config should contain app_config")
	require.Equal(t, "debug", appConfig["log_level"])

	for _, key := range []string{"bring_own_registry", "use_unsecure", "encrypt_config"} {
		val, exists := appConfig[key]
		require.Truef(t, exists, "%s should be present after patch", key)
		require.Equalf(t, false, val, "%s should be false after patch", key)
	}

	tlsConfig, ok := appConfig["tls"].(map[string]any)
	require.True(t, ok, "merged config should contain app_config.tls")
	require.Equal(t, false, tlsConfig["skip_verify"])

	metricsConfig, ok := appConfig["metrics"].(map[string]any)
	require.True(t, ok, "merged config should contain app_config.metrics")
	require.Equal(t, false, metricsConfig["collect_cpu"])

	directDelivery, ok := appConfig["direct_delivery"].(map[string]any)
	require.True(t, ok, "merged config should contain app_config.direct_delivery")
	require.Equal(t, false, directDelivery["enabled"])

	registryFallback, ok := appConfig["registry_fallback"].(map[string]any)
	require.True(t, ok, "merged config should contain app_config.registry_fallback")
	require.Equal(t, false, registryFallback["enabled"])

	peerDistribution, ok := appConfig["peer_distribution"].(map[string]any)
	require.True(t, ok, "merged config should contain app_config.peer_distribution")
	require.Equal(t, false, peerDistribution["enabled"])

	require.NoError(t, mock.ExpectationsWereMet())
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
