package state

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/container-registry/harbor-satellite/internal/shared/logger"
	"github.com/container-registry/harbor-satellite/pkg/config"
	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/stretchr/testify/require"
)

type fakeSpiffeClient struct {
	connectErr error
	svidErr    error
	httpClient *http.Client
	spiffeID   spiffeid.ID
}

func (f *fakeSpiffeClient) Connect(_ context.Context) error {
	return f.connectErr
}

func (f *fakeSpiffeClient) GetSPIFFEID() (spiffeid.ID, error) {
	if f.svidErr != nil {
		return spiffeid.ID{}, f.svidErr
	}
	return f.spiffeID, nil
}

func (f *fakeSpiffeClient) CreateHTTPClient() (*http.Client, error) {
	if f.httpClient == nil {
		return &http.Client{}, nil
	}
	return f.httpClient, nil
}

func (f *fakeSpiffeClient) Close() error {
	return nil
}

func newSpiffeTestCM(t *testing.T, gcURL, override string) (*config.ConfigManager, string) {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	cfg := &config.Config{
		AppConfig: config.AppConfig{
			GroundControlURL:  config.URL(gcURL),
			HarborRegistryURL: override,
			SPIFFE: config.SPIFFEConfig{
				Enabled: true,
			},
		},
	}
	cm, err := config.NewConfigManager(
		cfgPath,
		filepath.Join(dir, "prev.json"),
		"", gcURL, false, cfg,
	)
	require.NoError(t, err)
	return cm, cfgPath
}

func newTestAuditCtx(t *testing.T) (context.Context, string) {
	t.Helper()
	auditPath := filepath.Join(t.TempDir(), "audit.log")
	a, err := logger.NewAuditLogger(logger.AuditConfig{
		Enabled: true,
		Syslog: logger.SyslogConfig{
			Enabled: true,
			Target:  logger.SyslogTargetFile,
			File:    logger.SyslogFileConfig{Path: auditPath},
		},
	}, logger.ComponentSatellite)
	require.NoError(t, err)
	return logger.WithAuditLogger(context.Background(), a), auditPath
}

func readSpiffeAuditEntries(t *testing.T, path string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var entries []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		brace := strings.IndexByte(line, '{')
		require.GreaterOrEqual(t, brace, 0, "line should contain JSON audit record: %q", line)
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(line[brace:]), &entry))
		entries = append(entries, entry)
	}
	return entries
}

func newTestSpiffeProcess(cm *config.ConfigManager, client spiffeRegistrationClient) *SpiffeZtrProcess {
	return &SpiffeZtrProcess{
		name:         config.SPIFFEZTRConfigJobName,
		mu:           &sync.Mutex{},
		Done:         make(chan struct{}, 1),
		cm:           cm,
		spiffeClient: client,
	}
}

func TestSpiffeZtrProcess_Execute_RegistryOverrideAndAuditSuccess(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodGet, r.Method)
		require.Equal(t, "/"+SPIFFEZeroTouchRegistrationRoute, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		err := json.NewEncoder(w).Encode(config.StateConfig{
			RegistryCredentials: config.RegistryCredentials{
				URL:      "http://host.docker.internal:8080",
				Username: "robot$sat1",
				Password: "secret",
			},
			StateURL: "http://host.docker.internal:8080/satellite/satellite-state/sat1/state:latest",
		})
		require.NoError(t, err)
	}))
	t.Cleanup(srv.Close)

	sid, err := spiffeid.FromString("spiffe://example.org/satellite/sat1")
	require.NoError(t, err)

	tests := []struct {
		name         string
		override     string
		wantAuthURL  string
		wantStateURL string
	}{
		{
			name:         "applies override when HarborRegistryURL is set",
			override:     "https://harbor.example.com",
			wantAuthURL:  "https://harbor.example.com",
			wantStateURL: "https://harbor.example.com/satellite/satellite-state/sat1/state:latest",
		},
		{
			name:         "preserves original URLs when HarborRegistryURL is empty",
			override:     "",
			wantAuthURL:  "http://host.docker.internal:8080",
			wantStateURL: "http://host.docker.internal:8080/satellite/satellite-state/sat1/state:latest",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cm, cfgPath := newSpiffeTestCM(t, srv.URL, tc.override)
			ctx, auditPath := newTestAuditCtx(t)
			proc := newTestSpiffeProcess(cm, &fakeSpiffeClient{
				spiffeID:   sid,
				httpClient: srv.Client(),
			})

			require.NoError(t, proc.Execute(ctx))

			select {
			case <-proc.Done:
			default:
				t.Fatal("expected Done channel to be closed on success")
			}

			got := cm.GetStateConfig()
			require.Equal(t, config.URL(tc.wantAuthURL), got.RegistryCredentials.URL)
			require.Equal(t, tc.wantStateURL, got.StateURL)

			raw, err := os.ReadFile(cfgPath)
			require.NoError(t, err)
			var persisted config.Config
			require.NoError(t, json.Unmarshal(raw, &persisted))
			require.Equal(t, config.URL(tc.wantAuthURL), persisted.StateConfig.RegistryCredentials.URL)
			require.Equal(t, tc.wantStateURL, persisted.StateConfig.StateURL)

			entries := readSpiffeAuditEntries(t, auditPath)
			require.Len(t, entries, 1)
			require.Equal(t, "satellite.register.success", entries[0]["event_type"])
			require.Equal(t, "satellite", entries[0]["actor_type"])
			details, ok := entries[0]["details"].(map[string]any)
			require.True(t, ok)
			require.Equal(t, "spiffe_ztr", details["flow"])
			require.Equal(t, srv.URL, details["ground_control_url"])
		})
	}
}

func TestSpiffeZtrProcess_Execute_AuditOnFailure(t *testing.T) {
	t.Parallel()

	sid, err := spiffeid.FromString("spiffe://example.org/satellite/sat1")
	require.NoError(t, err)

	tests := []struct {
		name       string
		statusCode int
		respBody   string
		override   string
		connectErr error
		wantReason string
		wantErrSub string
	}{
		{
			name:       "connect failure",
			connectErr: errors.New("spire agent unavailable"),
			wantReason: string(logger.ReasonRegistrationFailed),
			wantErrSub: "connect to SPIRE agent",
		},
		{
			name:       "registration HTTP failure",
			statusCode: http.StatusInternalServerError,
			wantReason: string(logger.ReasonRegistrationFailed),
			wantErrSub: "registration failed",
		},
		{
			name:       "invalid state auth config",
			statusCode: http.StatusOK,
			respBody:   `{"auth":{"username":"sat1"}}`,
			wantReason: string(logger.ReasonInvalidStateAuthConfig),
			wantErrSub: "invalid state auth config received",
		},
		{
			name:       "registry override failure",
			statusCode: http.StatusOK,
			respBody:   `{"auth":{"url":"http://host.docker.internal:8080","username":"robot$sat1","password":"secret"},"state":"http://host.docker.internal:8080/state:latest"}`,
			override:   "://invalid-override",
			wantReason: string(logger.ReasonRegistrationFailed),
			wantErrSub: "missing protocol scheme",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.statusCode != http.StatusOK {
					w.WriteHeader(tc.statusCode)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, err := w.Write([]byte(tc.respBody))
				require.NoError(t, err)
			}))
			t.Cleanup(srv.Close)

			cm, _ := newSpiffeTestCM(t, srv.URL, tc.override)
			ctx, auditPath := newTestAuditCtx(t)
			proc := newTestSpiffeProcess(cm, &fakeSpiffeClient{
				connectErr: tc.connectErr,
				spiffeID:   sid,
				httpClient: srv.Client(),
			})

			err := proc.Execute(ctx)
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.wantErrSub)

			entries := readSpiffeAuditEntries(t, auditPath)
			require.Len(t, entries, 1)
			require.Equal(t, "satellite.register.failure", entries[0]["event_type"])
			require.Equal(t, "satellite", entries[0]["actor_type"])
			require.Equal(t, tc.wantReason, entries[0]["reason"])
			details, ok := entries[0]["details"].(map[string]any)
			require.True(t, ok)
			require.Equal(t, "spiffe_ztr", details["flow"])
			require.Equal(t, srv.URL, details["ground_control_url"])
		})
	}
}
