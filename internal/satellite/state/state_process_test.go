package state

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/container-registry/harbor-satellite/internal/satellite/store"
	"github.com/container-registry/harbor-satellite/pkg/config"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"oras.land/oras-go/v2/errdef"
)

func TestSetupReplicationSelectsStore(t *testing.T) {
	newManager := func(t *testing.T, byo bool) *config.ConfigManager {
		t.Helper()
		dir := t.TempDir()
		cm, err := config.NewConfigManager(
			filepath.Join(dir, "config.json"),
			filepath.Join(dir, "prev.json"),
			"token",
			"http://gc:8080",
			false,
			&config.Config{
				StateConfig: config.StateConfig{
					RegistryCredentials: config.RegistryCredentials{
						URL:      "http://source.example.com",
						Username: "source-user",
						Password: "source-password",
					},
					StateURL: "http://source.example.com/satellite/state:latest",
				},
				AppConfig: config.AppConfig{
					BringOwnRegistry: byo,
					UseUnsecure:      true,
					LocalRegistryCredentials: config.RegistryCredentials{
						URL:      "http://destination.example.com",
						Username: "destination-user",
						Password: "destination-password",
					},
				},
			},
		)
		require.NoError(t, err)
		return cm
	}

	t.Run("enabled peers wrap the local store", func(t *testing.T) {
		cm := newManager(t, false)
		cm.With(func(cfg *config.Config) {
			cfg.AppConfig.PeerDistribution = config.PeerDistributionConfig{
				Enabled:      true,
				ReachoutSats: "global",
				StaticPeers: []config.PeerDescriptor{{
					ID:  "sat-a",
					URL: "http://127.0.0.1:8585",
				}},
			}
		})
		process := &FetchAndReplicateStateProcess{cm: cm, storeRoot: t.TempDir()}

		storage, _, _, _, _, _, _, _, err := process.setupReplication()
		require.NoError(t, err)
		require.IsType(t, &store.PeerFillingStore{}, storage)
	})

	t.Run("default uses local OCI store", func(t *testing.T) {
		root := t.TempDir()
		process := &FetchAndReplicateStateProcess{cm: newManager(t, false), storeRoot: root}

		storage, source, _, _, _, destination, _, _, err := process.setupReplication()
		require.NoError(t, err)
		require.IsType(t, &store.OCIStore{}, storage)
		require.IsType(t, &store.RegistryStore{}, source)
		require.Equal(t, root, destination)
	})

	t.Run("default reuses the opened OCI store on the next setup", func(t *testing.T) {
		process := &FetchAndReplicateStateProcess{cm: newManager(t, false), storeRoot: t.TempDir()}

		first, _, _, _, _, _, _, _, err := process.setupReplication()
		require.NoError(t, err)
		second, _, _, _, _, _, _, _, err := process.setupReplication()
		require.NoError(t, err)
		require.Same(t, first, second)
	})

	t.Run("default reuses injected local OCI store", func(t *testing.T) {
		root := t.TempDir()
		shared, err := store.NewOCIStore(root)
		require.NoError(t, err)
		remote, err := store.NewRegistryStore(store.RegistryOptions{Endpoint: "source.example.com"})
		require.NoError(t, err)
		process := &FetchAndReplicateStateProcess{cm: newManager(t, false), storeRoot: root}
		process.SetStores(shared, remote)

		storage, source, _, _, _, destination, _, _, err := process.setupReplication()
		require.NoError(t, err)
		require.Same(t, shared, storage)
		require.Same(t, remote, source)
		require.Equal(t, root, destination)
	})

	t.Run("BYO uses remote registry store", func(t *testing.T) {
		process := &FetchAndReplicateStateProcess{cm: newManager(t, true), storeRoot: t.TempDir()}

		storage, source, _, _, _, destination, _, _, err := process.setupReplication()
		require.NoError(t, err)
		require.IsType(t, &store.RegistryStore{}, storage)
		require.IsType(t, &store.RegistryStore{}, source)
		require.Equal(t, "destination.example.com", destination)
	})

	t.Run("BYO reuses injected stores", func(t *testing.T) {
		root := t.TempDir()
		shared, err := store.NewOCIStore(root)
		require.NoError(t, err)
		remote, err := store.NewRegistryStore(store.RegistryOptions{Endpoint: "source.example.com"})
		require.NoError(t, err)
		process := &FetchAndReplicateStateProcess{cm: newManager(t, true), storeRoot: root}
		process.SetStores(shared, remote)

		storage, source, _, _, _, _, _, _, err := process.setupReplication()
		require.NoError(t, err)
		require.Same(t, shared, storage)
		require.Same(t, remote, source)
	})

	plainRegistry := httptest.NewServer(registry.New())
	t.Cleanup(plainRegistry.Close)
	secureRegistry := httptest.NewTLSServer(registry.New())
	t.Cleanup(secureRegistry.Close)
	for _, scenario := range []struct {
		name, sourceURL, destinationURL string
	}{
		{"HTTP source and HTTPS destination", plainRegistry.URL, secureRegistry.URL},
		{"HTTPS source and HTTP destination", secureRegistry.URL, plainRegistry.URL},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			cm := newManager(t, true)
			cm.With(
				config.SetUseUnsecure(false),
				config.SetStateAuth("source-user", "source-password", config.URL(scenario.sourceURL)),
				config.SetLocalRegistryURL(scenario.destinationURL),
				func(cfg *config.Config) { cfg.AppConfig.TLS.SkipVerify = true },
			)
			process := &FetchAndReplicateStateProcess{cm: cm, storeRoot: t.TempDir()}
			destination, source, _, _, _, _, _, _, err := process.setupReplication()
			require.NoError(t, err)
			artifact := store.Artifact{Name: "team/app", Tag: "missing"}
			for _, contentStore := range []store.Store{source, destination} {
				_, err := contentStore.Pull(context.Background(), artifact, store.PullResourceManifest)
				require.ErrorIs(t, err, errdef.ErrNotFound, "request should reach the registry using its own transport")
			}
		})
	}
}

func TestPeerStoreTransportFollowsPeerURL(t *testing.T) {
	plain := httptest.NewServer(registry.New())
	t.Cleanup(plain.Close)
	secure := httptest.NewTLSServer(registry.New())
	t.Cleanup(secure.Close)

	artifact := store.Artifact{Name: "team/app", Tag: "missing"}
	pull := func(t *testing.T, peerURL string, skipVerify bool) {
		t.Helper()
		dir := t.TempDir()
		cm, err := config.NewConfigManager(
			filepath.Join(dir, "config.json"),
			filepath.Join(dir, "prev.json"),
			"token",
			"http://gc:8080",
			false,
			&config.Config{
				StateConfig: config.StateConfig{
					RegistryCredentials: config.RegistryCredentials{
						URL:      "https://source.example.com",
						Username: "source-user",
						Password: "source-password",
					},
					StateURL: "https://source.example.com/satellite/state:latest",
				},
				AppConfig: config.AppConfig{UseUnsecure: true},
			},
		)
		require.NoError(t, err)
		cm.With(func(cfg *config.Config) {
			cfg.AppConfig.PeerDistribution = config.PeerDistributionConfig{
				Enabled:      true,
				ReachoutSats: "global",
				StaticPeers: []config.PeerDescriptor{{
					ID:  "sat-a",
					URL: config.URL(peerURL),
					TLS: config.TLSConfig{SkipVerify: skipVerify},
				}},
			}
		})

		process := &FetchAndReplicateStateProcess{cm: cm, storeRoot: t.TempDir()}
		peerStores := process.peerStores()
		require.Len(t, peerStores, 1)
		_, err = peerStores[0].Pull(context.Background(), artifact, store.PullResourceManifest)
		require.ErrorIs(t, err, errdef.ErrNotFound)
	}

	t.Run("https peer stays on TLS when use_unsecure is set", func(t *testing.T) {
		pull(t, secure.URL, true)
	})
	t.Run("http peer stays on plain HTTP", func(t *testing.T) {
		pull(t, plain.URL, false)
	})
}

func TestPeerStoreSkipsNonOverlappingPeer(t *testing.T) {
	eligible := httptest.NewServer(registry.New())
	t.Cleanup(eligible.Close)
	var skippedHits atomic.Int32
	skipped := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		skippedHits.Add(1)
	}))
	t.Cleanup(skipped.Close)

	dir := t.TempDir()
	cm, err := config.NewConfigManager(
		filepath.Join(dir, "config.json"),
		filepath.Join(dir, "prev.json"),
		"token",
		"http://gc:8080",
		false,
		&config.Config{
			StateConfig: config.StateConfig{
				RegistryCredentials: config.RegistryCredentials{
					URL:      "https://source.example.com",
					Username: "source-user",
					Password: "source-password",
				},
				StateURL: "https://source.example.com/satellite/state:latest",
			},
			AppConfig: config.AppConfig{UseUnsecure: true},
		},
	)
	require.NoError(t, err)
	cm.With(func(cfg *config.Config) {
		cfg.AppConfig.PeerDistribution = config.PeerDistributionConfig{
			Enabled:      true,
			ReachoutSats: "group",
			LocalGroups:  []string{"edge-site-a"},
			StaticPeers: []config.PeerDescriptor{
				{ID: "satellite-a", URL: config.URL(eligible.URL), Groups: []string{"edge-site-a"}},
				{ID: "satellite-b", URL: config.URL(skipped.URL), Groups: []string{"other-site"}},
			},
		}
	})

	process := &FetchAndReplicateStateProcess{cm: cm, storeRoot: t.TempDir()}
	var buf bytes.Buffer
	log := zerolog.New(&buf)
	process.logGroupFilterSkips(&log)
	got := process.peerStores()

	require.Len(t, got, 1)
	labeled, ok := got[0].(interface{ Label() string })
	require.True(t, ok)
	require.Equal(t, eligible.URL, labeled.Label())
	_, err = got[0].Pull(context.Background(), store.Artifact{Name: "team/app", Tag: "missing"}, store.PullResourceManifest)
	require.ErrorIs(t, err, errdef.ErrNotFound)
	require.Zero(t, skippedHits.Load())
	require.Contains(t, buf.String(), "peer skipped because groups do not overlap")
	require.Contains(t, buf.String(), skipped.URL)
	require.Contains(t, buf.String(), "satellite-b")
}

func TestCanExecute(t *testing.T) {
	process := &FetchAndReplicateStateProcess{name: "test"}

	tests := []struct {
		name              string
		satelliteStateURL string
		destination       string
		srcURL            string
		srcUsername       string
		srcPassword       string
		expectCanExecute  bool
		expectMsgContains string
	}{
		{
			name:              "all fields present",
			satelliteStateURL: "https://registry.example.com/state",
			destination:       "https://remote.example.com",
			srcURL:            "https://source.example.com",
			srcUsername:       "user",
			srcPassword:       "pass",
			expectCanExecute:  true,
			expectMsgContains: "all conditions fulfilled",
		},
		{
			name:              "missing satelliteStateURL",
			satelliteStateURL: "",
			destination:       "https://remote.example.com",
			srcURL:            "https://source.example.com",
			srcUsername:       "user",
			srcPassword:       "pass",
			expectCanExecute:  false,
			expectMsgContains: "satelliteState is empty",
		},
		{
			name:              "missing destination",
			satelliteStateURL: "https://registry.example.com/state",
			destination:       "",
			srcURL:            "https://source.example.com",
			srcUsername:       "user",
			srcPassword:       "pass",
			expectCanExecute:  false,
			expectMsgContains: "store destination is empty",
		},
		{
			name:              "missing srcUsername",
			satelliteStateURL: "https://registry.example.com/state",
			destination:       "https://remote.example.com",
			srcURL:            "https://source.example.com",
			srcUsername:       "",
			srcPassword:       "pass",
			expectCanExecute:  false,
			expectMsgContains: "username is empty",
		},
		{
			name:              "missing srcPassword",
			satelliteStateURL: "https://registry.example.com/state",
			destination:       "https://remote.example.com",
			srcURL:            "https://source.example.com",
			srcUsername:       "user",
			srcPassword:       "",
			expectCanExecute:  false,
			expectMsgContains: "password is empty",
		},
		{
			name:              "missing srcURL",
			satelliteStateURL: "https://registry.example.com/state",
			destination:       "https://remote.example.com",
			srcURL:            "",
			srcUsername:       "user",
			srcPassword:       "pass",
			expectCanExecute:  false,
			expectMsgContains: "source registry is empty",
		},
		{
			name:              "multiple missing fields",
			satelliteStateURL: "",
			destination:       "",
			srcURL:            "",
			srcUsername:       "",
			srcPassword:       "",
			expectCanExecute:  false,
			expectMsgContains: "missing",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			canExecute, reason := process.CanExecute(
				tt.satelliteStateURL,
				tt.destination,
				tt.srcURL,
				tt.srcUsername,
				tt.srcPassword,
			)

			require.Equal(t, tt.expectCanExecute, canExecute)
			require.Contains(t, reason, tt.expectMsgContains)
		})
	}
}

func TestGetChanges(t *testing.T) {
	process := &FetchAndReplicateStateProcess{name: "test"}
	logger := zerolog.Nop()

	t.Run("new state with no old entities replicates all", func(t *testing.T) {
		newState := &State{
			Registry: "registry.example.com",
			Artifacts: []Artifact{
				{Name: "image1", Repository: "repo1", Tags: []string{"v1"}, Digest: "sha256:abc"},
				{Name: "image2", Repository: "repo2", Tags: []string{"v2"}, Digest: "sha256:def"},
			},
		}

		toDelete, toReplicate, _ := process.GetChanges(newState, &logger, nil)

		require.Empty(t, toDelete)
		require.Len(t, toReplicate, 2)
	})

	t.Run("same entities no changes", func(t *testing.T) {
		oldEntities := []Entity{
			{Name: "image1", Repository: "repo1", Tag: "v1", Digest: "sha256:abc"},
		}

		newState := &State{
			Registry: "registry.example.com",
			Artifacts: []Artifact{
				{Name: "image1", Repository: "repo1", Tags: []string{"v1"}, Digest: "sha256:abc"},
			},
		}

		toDelete, toReplicate, _ := process.GetChanges(newState, &logger, oldEntities)

		require.Empty(t, toDelete)
		require.Empty(t, toReplicate)
	})

	t.Run("added entity replicates new", func(t *testing.T) {
		oldEntities := []Entity{
			{Name: "image1", Repository: "repo1", Tag: "v1", Digest: "sha256:abc"},
		}

		newState := &State{
			Registry: "registry.example.com",
			Artifacts: []Artifact{
				{Name: "image1", Repository: "repo1", Tags: []string{"v1"}, Digest: "sha256:abc"},
				{Name: "image2", Repository: "repo2", Tags: []string{"v2"}, Digest: "sha256:def"},
			},
		}

		toDelete, toReplicate, _ := process.GetChanges(newState, &logger, oldEntities)

		require.Empty(t, toDelete)
		require.Len(t, toReplicate, 1)
		require.Equal(t, "image2", toReplicate[0].Name)
	})

	t.Run("removed entity deletes old", func(t *testing.T) {
		oldEntities := []Entity{
			{Name: "image1", Repository: "repo1", Tag: "v1", Digest: "sha256:abc"},
			{Name: "image2", Repository: "repo2", Tag: "v2", Digest: "sha256:def"},
		}

		newState := &State{
			Registry: "registry.example.com",
			Artifacts: []Artifact{
				{Name: "image1", Repository: "repo1", Tags: []string{"v1"}, Digest: "sha256:abc"},
			},
		}

		toDelete, toReplicate, _ := process.GetChanges(newState, &logger, oldEntities)

		require.Len(t, toDelete, 1)
		require.Equal(t, "image2", toDelete[0].Name)
		require.Empty(t, toReplicate)
	})

	t.Run("changed digest deletes old and replicates new", func(t *testing.T) {
		oldEntities := []Entity{
			{Name: "image1", Repository: "repo1", Tag: "v1", Digest: "sha256:old"},
		}

		newState := &State{
			Registry: "registry.example.com",
			Artifacts: []Artifact{
				{Name: "image1", Repository: "repo1", Tags: []string{"v1"}, Digest: "sha256:new"},
			},
		}

		toDelete, toReplicate, _ := process.GetChanges(newState, &logger, oldEntities)

		require.Len(t, toDelete, 1)
		require.Equal(t, "sha256:old", toDelete[0].Digest)
		require.Len(t, toReplicate, 1)
		require.Equal(t, "sha256:new", toReplicate[0].Digest)
	})
}

func TestFetchEntitiesFromState(t *testing.T) {
	t.Run("multiple artifacts with multiple tags", func(t *testing.T) {
		state := &State{
			Registry: "registry.example.com",
			Artifacts: []Artifact{
				{Name: "image1", Repository: "repo1", Tags: []string{"v1", "latest"}, Digest: "sha256:abc"},
				{Name: "image2", Repository: "repo2", Tags: []string{"v2"}, Digest: "sha256:def"},
			},
		}

		entities := FetchEntitiesFromState(state)

		require.Len(t, entities, 3)
		require.Equal(t, "v1", entities[0].Tag)
		require.Equal(t, "latest", entities[1].Tag)
		require.Equal(t, "v2", entities[2].Tag)
	})

	t.Run("empty state returns empty entities", func(t *testing.T) {
		state := &State{
			Registry:  "registry.example.com",
			Artifacts: []Artifact{},
		}

		entities := FetchEntitiesFromState(state)
		require.Empty(t, entities)
	})
}

func TestPersistState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	process := &FetchAndReplicateStateProcess{
		stateFilePath:       path,
		currentConfigDigest: "sha256:config",
		stateMap: []StateMap{
			{
				url: "http://registry.example.com/group1",
				Entities: []Entity{
					{Name: "alpine", Repository: "library", Tag: "latest", Digest: "sha256:abc123"},
				},
			},
		},
	}

	require.NoError(t, process.PersistState())

	loaded, err := LoadState(path)
	require.NoError(t, err)
	require.NotNil(t, loaded)
	require.Equal(t, "sha256:config", loaded.ConfigDigest)
	require.Len(t, loaded.Groups, 1)
	require.Equal(t, "http://registry.example.com/group1", loaded.Groups[0].URL)
	require.Equal(t, process.stateMap[0].Entities, loaded.Groups[0].Entities)
}

func TestRemoveNullTagArtifacts(t *testing.T) {
	process := &FetchAndReplicateStateProcess{name: "test"}

	t.Run("filters out null tags", func(t *testing.T) {
		state := &State{
			Registry: "registry.example.com",
			Artifacts: []Artifact{
				{Name: "image1", Repository: "repo1", Tags: []string{"v1"}, Digest: "sha256:abc"},
				{Name: "image2", Repository: "repo2", Tags: nil, Digest: "sha256:def"},
				{Name: "image3", Repository: "repo3", Tags: []string{}, Digest: "sha256:ghi"},
			},
		}

		result := process.RemoveNullTagArtifacts(state)

		require.Len(t, result.GetArtifacts(), 1)
		require.Equal(t, "image1", result.GetArtifacts()[0].GetName())
	})

	t.Run("keeps artifacts with valid tags", func(t *testing.T) {
		state := &State{
			Registry: "registry.example.com",
			Artifacts: []Artifact{
				{Name: "image1", Repository: "repo1", Tags: []string{"v1", "latest"}, Digest: "sha256:abc"},
			},
		}

		result := process.RemoveNullTagArtifacts(state)

		require.Len(t, result.GetArtifacts(), 1)
	})
}

func TestUpdateStateMap(t *testing.T) {
	t.Run("add new state and remove old", func(t *testing.T) {
		process := &FetchAndReplicateStateProcess{
			stateMap: []StateMap{
				{url: "url1"},
				{url: "url2"},
			},
		}
		newStates := []string{"url2", "url3"}
		changed := process.updateStateMap(newStates)
		require.True(t, changed)
		require.Len(t, process.stateMap, 2)
		require.Equal(t, "url2", process.stateMap[0].url)
		require.Equal(t, "url3", process.stateMap[1].url)
	})

	t.Run("no change", func(t *testing.T) {
		process := &FetchAndReplicateStateProcess{
			stateMap: []StateMap{
				{url: "url2"},
				{url: "url3"},
			},
		}
		newStates := []string{"url2", "url3"}
		changed := process.updateStateMap(newStates)
		require.False(t, changed)
		require.Len(t, process.stateMap, 2)
	})
}
