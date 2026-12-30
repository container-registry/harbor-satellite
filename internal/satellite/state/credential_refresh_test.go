package state

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/container-registry/harbor-satellite/pkg/config"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestExecuteRequestsRefreshWhenRegistryRejectsCredentials(t *testing.T) {
	tests := map[string]struct {
		status int
		want   int
	}{
		"unauthorized": {http.StatusUnauthorized, 1},
		"forbidden":    {http.StatusForbidden, 1},
		"not found":    {http.StatusNotFound, 0},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v2/" {
					return
				}
				w.WriteHeader(tt.status)
			}))
			t.Cleanup(srv.Close)

			cm := degradedTestManager(t, false, "")
			cm.With(
				config.SetStateURL(srv.URL+"/satellite/state:latest"),
				config.SetStateAuth("source-user", "old-secret", config.URL(srv.URL)),
			)
			var calls int
			process := NewFetchAndReplicateStateProcess(cm, "", t.TempDir(), "", nil)
			process.SetCredentialRefresh(func() { calls++ })

			require.Error(t, process.Execute(context.Background()))
			require.Error(t, process.Execute(context.Background()))
			require.Equal(t, tt.want, calls)
		})
	}
}

func TestCredentialRefreshBackoff(t *testing.T) {
	var calls int
	log := zerolog.Nop()
	refresh := credentialRefresh{trigger: func() { calls++ }}
	rejected := &transport.Error{StatusCode: http.StatusUnauthorized}
	now := time.Now()

	for i, wait := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute} {
		refresh.observe(rejected, now, &log)
		require.Equal(t, i+1, calls)
		refresh.observe(rejected, now.Add(wait-time.Second), &log)
		require.Equal(t, i+1, calls)
		now = now.Add(wait)
	}

	for range 10 {
		refresh.observe(rejected, refresh.next, &log)
	}
	require.Equal(t, maxRefreshBackoff, refresh.backoff)

	calls = 0
	refresh.observe(nil, now, &log)
	refresh.observe(rejected, now, &log)
	require.Equal(t, 1, calls)
}
