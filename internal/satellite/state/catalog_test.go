package state

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/container-registry/harbor-satellite/internal/shared/logger"
	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func testContext() context.Context {
	log := zerolog.Nop()
	return context.WithValue(context.Background(), logger.LoggerKey, &log)
}

func writeJSON(t *testing.T, w http.ResponseWriter, v any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	require.NoError(t, json.NewEncoder(w).Encode(v))
}

func TestComputeManifestSize(t *testing.T) {
	tests := []struct {
		name     string
		manifest string
		wantSize int64
		wantErr  bool
	}{
		{
			name: "valid manifest with config and layers",
			manifest: `{
				"schemaVersion": 2,
				"config": {"size": 1500},
				"layers": [
					{"size": 10000},
					{"size": 20000}
				]
			}`,
			wantSize: 31500,
		},
		{
			name: "empty layers",
			manifest: `{
				"schemaVersion": 2,
				"config": {"size": 500},
				"layers": []
			}`,
			wantSize: 500,
		},
		{
			name: "single layer",
			manifest: `{
				"schemaVersion": 2,
				"config": {"size": 0},
				"layers": [{"size": 42}]
			}`,
			wantSize: 42,
		},
		{
			name: "multi-arch OCI index returns error",
			manifest: `{
				"schemaVersion": 2,
				"mediaType": "application/vnd.oci.image.index.v1+json",
				"manifests": [{"digest": "sha256:aaa", "size": 500}]
			}`,
			wantErr: true,
		},
		{
			name: "docker manifest list returns error",
			manifest: `{
				"schemaVersion": 2,
				"mediaType": "application/vnd.docker.distribution.manifest.list.v2+json",
				"manifests": [{"digest": "sha256:bbb", "size": 600}]
			}`,
			wantErr: true,
		},
		{
			name:     "invalid json",
			manifest: `not json`,
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			size, err := computeManifestSize([]byte(tt.manifest))
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantSize, size)
		})
	}
}

func TestFetchCatalog(t *testing.T) {
	t.Run("returns repository list", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, "/v2/_catalog", r.URL.Path)
			writeJSON(t, w, catalogResponse{Repositories: []string{"library/nginx", "library/alpine"}})
		}))
		defer srv.Close()

		client := srv.Client()
		addr := strings.TrimPrefix(srv.URL, "http://")
		repos, err := fetchCatalog(context.Background(), client, addr, "", "", true)
		require.NoError(t, err)
		require.Equal(t, []string{"library/nginx", "library/alpine"}, repos)
	})

	t.Run("empty catalog", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(t, w, catalogResponse{Repositories: []string{}})
		}))
		defer srv.Close()

		client := srv.Client()
		addr := strings.TrimPrefix(srv.URL, "http://")
		repos, err := fetchCatalog(context.Background(), client, addr, "", "", true)
		require.NoError(t, err)
		require.Empty(t, repos)
	})

	t.Run("server error returns error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		client := srv.Client()
		addr := strings.TrimPrefix(srv.URL, "http://")
		_, err := fetchCatalog(context.Background(), client, addr, "", "", true)
		require.Error(t, err)
		require.Contains(t, err.Error(), "500")
	})

	t.Run("unreachable server returns error", func(t *testing.T) {
		client := &http.Client{}
		_, err := fetchCatalog(context.Background(), client, "127.0.0.1:1", "", "", true)
		require.Error(t, err)
	})

	t.Run("authenticated registry requires credentials", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			user, pass, ok := r.BasicAuth()
			if !ok || user != "testuser" || pass != "testpass" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			writeJSON(t, w, catalogResponse{Repositories: []string{"private/repo"}})
		}))
		defer srv.Close()

		client := srv.Client()
		addr := strings.TrimPrefix(srv.URL, "http://")

		// Without credentials - should fail
		_, err := fetchCatalog(context.Background(), client, addr, "", "", true)
		require.Error(t, err)
		require.Contains(t, err.Error(), "401")

		// With correct credentials - should succeed
		repos, err := fetchCatalog(context.Background(), client, addr, "testuser", "testpass", true)
		require.NoError(t, err)
		require.Equal(t, []string{"private/repo"}, repos)

		// With wrong credentials - should fail
		_, err = fetchCatalog(context.Background(), client, addr, "wrong", "creds", true)
		require.Error(t, err)
		require.Contains(t, err.Error(), "401")
	})
}

func TestFetchTags(t *testing.T) {
	t.Run("returns tag list", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, "/v2/library/nginx/tags/list", r.URL.Path)
			writeJSON(t, w, tagsResponse{Tags: []string{"latest", "1.25"}})
		}))
		defer srv.Close()

		client := srv.Client()
		addr := strings.TrimPrefix(srv.URL, "http://")
		tags, err := fetchTags(context.Background(), client, addr, "library/nginx", "", "", true)
		require.NoError(t, err)
		require.Equal(t, []string{"latest", "1.25"}, tags)
	})

	t.Run("empty tags", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(t, w, tagsResponse{Tags: []string{}})
		}))
		defer srv.Close()

		client := srv.Client()
		addr := strings.TrimPrefix(srv.URL, "http://")
		tags, err := fetchTags(context.Background(), client, addr, "library/nginx", "", "", true)
		require.NoError(t, err)
		require.Empty(t, tags)
	})

	t.Run("server error returns error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		client := srv.Client()
		addr := strings.TrimPrefix(srv.URL, "http://")
		_, err := fetchTags(context.Background(), client, addr, "nonexistent", "", "", true)
		require.Error(t, err)
	})

	t.Run("authenticated registry requires credentials", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			user, pass, ok := r.BasicAuth()
			if !ok || user != "testuser" || pass != "testpass" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			writeJSON(t, w, tagsResponse{Tags: []string{"v1", "v2"}})
		}))
		defer srv.Close()

		client := srv.Client()
		addr := strings.TrimPrefix(srv.URL, "http://")

		// Without credentials - should fail
		_, err := fetchTags(context.Background(), client, addr, "private/repo", "", "", true)
		require.Error(t, err)
		require.Contains(t, err.Error(), "401")

		// With correct credentials - should succeed
		tags, err := fetchTags(context.Background(), client, addr, "private/repo", "testuser", "testpass", true)
		require.NoError(t, err)
		require.Equal(t, []string{"v1", "v2"}, tags)
	})
}

func TestCollectCachedImages(t *testing.T) {
	t.Run("empty catalog returns empty slice", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(t, w, catalogResponse{Repositories: []string{}})
		}))
		defer srv.Close()

		addr := strings.TrimPrefix(srv.URL, "http://")
		ctx := testContext()
		images, err := collectCachedImages(ctx, addr, "", "", true)
		require.NoError(t, err)
		require.Empty(t, images)
		require.NotNil(t, images)
	})

	t.Run("skips repos with failed tag fetch", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v2/_catalog" {
				writeJSON(t, w, catalogResponse{Repositories: []string{"badrepo"}})
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		addr := strings.TrimPrefix(srv.URL, "http://")
		ctx := testContext()
		images, err := collectCachedImages(ctx, addr, "", "", true)
		require.NoError(t, err)
		require.Empty(t, images)
	})

	t.Run("unreachable registry returns error", func(t *testing.T) {
		ctx := testContext()
		_, err := collectCachedImages(ctx, "127.0.0.1:1", "", "", true)
		require.Error(t, err)
	})

	t.Run("authenticated registry with valid credentials", func(t *testing.T) {
		manifest := `{
			"schemaVersion": 2,
			"mediaType": "application/vnd.oci.image.manifest.v1+json",
			"config": {"mediaType": "application/vnd.oci.image.config.v1+json", "size": 1000, "digest": "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
			"layers": [{"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip", "size": 5000, "digest": "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}]
		}`
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			user, pass, ok := r.BasicAuth()
			if !ok || user != "u" || pass != "p" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			switch r.URL.Path {
			case "/v2/_catalog":
				writeJSON(t, w, catalogResponse{Repositories: []string{"app/one"}})
			case "/v2/app/one/tags/list":
				writeJSON(t, w, tagsResponse{Tags: []string{"v1"}})
			case "/v2/app/one/manifests/v1":
				w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
				if _, err := w.Write([]byte(manifest)); err != nil {
					t.Errorf("writing manifest: %v", err)
				}
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		addr := strings.TrimPrefix(srv.URL, "http://")
		ctx := testContext()
		images, err := collectCachedImages(ctx, addr, "u", "p", true)
		require.NoError(t, err)
		require.Len(t, images, 1)
		require.Contains(t, images[0].Reference, "app/one:v1")
	})

	t.Run("authenticated registry without credentials fails", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			user, pass, ok := r.BasicAuth()
			if !ok || user != "u" || pass != "p" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			switch r.URL.Path {
			case "/v2/_catalog":
				writeJSON(t, w, catalogResponse{Repositories: []string{"app/one"}})
			case "/v2/app/one/tags/list":
				writeJSON(t, w, tagsResponse{Tags: []string{"v1"}})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		addr := strings.TrimPrefix(srv.URL, "http://")
		ctx := testContext()
		_, err := collectCachedImages(ctx, addr, "", "", true)
		require.Error(t, err)
		require.Contains(t, err.Error(), "401")
	})

	t.Run("authenticated registry with wrong credentials fails", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			user, pass, ok := r.BasicAuth()
			if !ok || user != "u" || pass != "p" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			switch r.URL.Path {
			case "/v2/_catalog":
				writeJSON(t, w, catalogResponse{Repositories: []string{"app/one"}})
			case "/v2/app/one/tags/list":
				writeJSON(t, w, tagsResponse{Tags: []string{"v1"}})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		addr := strings.TrimPrefix(srv.URL, "http://")
		ctx := testContext()
		_, err := collectCachedImages(ctx, addr, "wrong", "creds", true)
		require.Error(t, err)
		require.Contains(t, err.Error(), "401")
	})
}

func TestCollectImageInfo_MissingManifest(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/":
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "https://")
	_, err := collectImageInfo(addr+"/library/nginx:latest", crane.WithContext(context.Background()), "", "", true)
	require.Error(t, err)
}

func TestCollectImageInfo_FullFlow(t *testing.T) {
	configDigest := "sha256:aabbccddee00112233445566778899aabbccddee00112233445566778899aabb"
	layer1Digest := "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	layer2Digest := "sha256:2222222222222222222222222222222222222222222222222222222222222222"

	manifest := fmt.Sprintf(`{
		"schemaVersion": 2,
		"mediaType": "application/vnd.oci.image.manifest.v1+json",
		"config": {"mediaType": "application/vnd.oci.image.config.v1+json", "size": 1000, "digest": "%s"},
		"layers": [
			{"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip", "size": 5000, "digest": "%s"},
			{"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip", "size": 3000, "digest": "%s"}
		]
	}`, configDigest, layer1Digest, layer2Digest)

	expectedDigest := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(manifest)))

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/":
			w.WriteHeader(http.StatusOK)
		case "/v2/library/nginx/manifests/latest":
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			_, err := w.Write([]byte(manifest))
			require.NoError(t, err)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "https://")

	img, err := collectImageInfo(addr+"/library/nginx:latest", crane.WithContext(context.Background()), "", "", true)
	require.NoError(t, err)
	require.Contains(t, img.Reference, "library/nginx:latest@"+expectedDigest)
	require.Equal(t, int64(9000), img.SizeBytes)
}
