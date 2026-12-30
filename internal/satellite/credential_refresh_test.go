package satellite

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/container-registry/harbor-satellite/internal/satellite/events"
	"github.com/container-registry/harbor-satellite/internal/satellite/state"
	"github.com/container-registry/harbor-satellite/pkg/config"
	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func pushSatelliteState(t *testing.T, registryURL string) {
	t.Helper()
	body, err := json.Marshal(state.SatelliteState{})
	require.NoError(t, err)

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "artifacts.json", Mode: 0o600, Size: int64(len(body))}))
	_, err = tw.Write(body)
	require.NoError(t, err)
	require.NoError(t, tw.Close())

	layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(buf.Bytes())), nil
	})
	require.NoError(t, err)
	img, err := mutate.AppendLayers(empty.Image, layer)
	require.NoError(t, err)
	require.NoError(t, crane.Push(img, strings.TrimPrefix(registryURL, "http://")+"/satellite/state:latest", crane.Insecure))
}

func writeJSON(t *testing.T, w http.ResponseWriter, v any) {
	t.Helper()
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Errorf("write response: %v", err)
	}
}

func TestSatelliteRecoversWhenRobotSecretIsRotated(t *testing.T) {
	var secret atomic.Value
	var fetched atomic.Int32
	reg := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
	open := httptest.NewServer(reg)
	t.Cleanup(open.Close)
	pushSatelliteState(t, open.URL)
	secret.Store("first")

	harbor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pass, _ := r.BasicAuth(); pass != secret.Load() {
			w.Header().Set("WWW-Authenticate", `Basic realm="harbor"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if strings.Contains(r.URL.Path, "/manifests/") {
			fetched.Add(1)
		}
		reg.ServeHTTP(w, r)
	}))
	t.Cleanup(harbor.Close)

	groundControl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/refresh") {
			writeJSON(t, w, map[string]any{"secret": secret.Load()})
			return
		}
		writeJSON(t, w, map[string]any{})
	}))
	t.Cleanup(groundControl.Close)

	dir := t.TempDir()
	cm, err := config.NewConfigManager(filepath.Join(dir, "config.json"), filepath.Join(dir, "prev.json"), "", groundControl.URL, false, &config.Config{
		StateConfig: config.StateConfig{
			StateURL:            harbor.URL + "/satellite/state:latest",
			RegistryCredentials: config.RegistryCredentials{URL: config.URL(harbor.URL), Username: "robot$sat", Password: "first"},
		},
		AppConfig: config.AppConfig{
			UseUnsecure:              true,
			StateReplicationInterval: "@every 50ms",
			HeartbeatInterval:        "@every 1h",
		},
	})
	require.NoError(t, err)

	nop := zerolog.Nop()
	ctx, cancel := context.WithCancel(context.Background())
	sat := NewSatellite(cm, nil, "", filepath.Join(dir, "store"), "", events.NewEventScheduler(&nop))
	require.NoError(t, sat.Run(ctx))
	t.Cleanup(func() {
		cancel()
		sat.Stop(context.Background())
	})
	require.Eventually(t, func() bool { return fetched.Load() > 2 }, 10*time.Second, 20*time.Millisecond)

	secret.Store("second")
	fetched.Store(0)
	require.Eventually(t, func() bool { return fetched.Load() > 0 }, 10*time.Second, 20*time.Millisecond)
	require.Equal(t, "second", cm.GetSourceRegistryPassword())
}
