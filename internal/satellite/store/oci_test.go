package store

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/go-containerregistry/pkg/registry"
	specs "github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/errdef"
	orasremote "oras.land/oras-go/v2/registry/remote"
)

func TestOCIStoreReplicatesAndStreamsManifestGraph(t *testing.T) {
	remote, manifestPayload, manifestDesc, layer, layerDesc := testArtifact(t)
	local, err := NewOCIStore(t.TempDir())
	require.NoError(t, err)
	artifact := Artifact{Name: "team/app", Tag: "latest"}

	_, err = local.Pull(context.Background(), artifact, PullResourceManifest)
	require.ErrorIs(t, err, errdef.ErrNotFound)
	require.NoError(t, local.Replicate(context.Background(), remote, []Artifact{artifact}))
	descriptor, err := local.Pull(context.Background(), artifact, PullResourceManifest)
	require.NoError(t, err)
	require.Equal(t, manifestDesc, descriptor)
	response, err := local.Fetch(context.Background(), artifact, descriptor, PullResourceManifest, nil)
	require.NoError(t, err)
	payload, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, manifestPayload, payload)

	blobArtifact := Artifact{Name: "team/app", Digest: layerDesc.Digest.String()}
	blobDescriptor, err := local.Pull(context.Background(), blobArtifact, PullResourceBlob)
	require.NoError(t, err)
	blobResponse, err := local.Fetch(context.Background(), blobArtifact, blobDescriptor, PullResourceBlob, nil)
	require.NoError(t, err)
	blobPayload, err := io.ReadAll(blobResponse.Body)
	require.NoError(t, err)
	require.NoError(t, blobResponse.Body.Close())
	require.Equal(t, layer, blobPayload)
}

func TestOCIStoreDropsStagedGraphWhenDigestDiffers(t *testing.T) {
	remote, _, manifestDesc, _, _ := testArtifact(t)
	local, err := NewOCIStore(t.TempDir())
	require.NoError(t, err)
	artifact := Artifact{Name: "team/app", Tag: "latest", Digest: manifestDesc.Digest.String()}
	remoteTarget, err := remote.targetFor(artifact)
	require.NoError(t, err)
	staged, err := local.stage(context.Background(), remote, remoteTarget, artifact)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, staged.cleanup()) })

	rejected := artifact
	rejected.Digest = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	func() {
		local.mu.Lock()
		defer local.mu.Unlock()
		err = local.publish(context.Background(), staged, rejected)
	}()
	require.ErrorContains(t, err, "does not match group list digest")
	_, err = local.Pull(context.Background(), Artifact{Name: "team/app", Tag: "latest"}, PullResourceManifest)
	require.ErrorIs(t, err, errdef.ErrNotFound)
}

func TestOCIStoreStandaloneBlobReplication(t *testing.T) {
	remote, _, _, layer, layerDesc := testArtifact(t)
	local, err := NewOCIStore(t.TempDir())
	require.NoError(t, err)
	artifact := Artifact{Name: "team/app", Digest: layerDesc.Digest.String()}
	require.NoError(t, local.Replicate(context.Background(), remote, []Artifact{artifact}))
	descriptor, err := local.Pull(context.Background(), artifact, PullResourceBlob)
	require.NoError(t, err)
	response, err := local.Fetch(context.Background(), artifact, descriptor, PullResourceBlob, nil)
	require.NoError(t, err)
	payload, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, layer, payload)
}

func TestOCIStoreResolvesRetainedManifestByDigestWithinRepository(t *testing.T) {
	remote, _, manifestDesc, _, _ := testArtifact(t)
	local, err := NewOCIStore(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, local.Replicate(context.Background(), remote, []Artifact{{Name: "team/app", Tag: "latest"}}))

	digestRef := Artifact{Name: "team/app", Tag: manifestDesc.Digest.String()}
	desc, err := local.Pull(context.Background(), digestRef, PullResourceManifest)
	require.NoError(t, err)
	require.Equal(t, manifestDesc.Digest, desc.Digest)
	require.Equal(t, manifestDesc.MediaType, desc.MediaType)

	_, err = local.Pull(context.Background(), Artifact{Name: "another/app", Tag: manifestDesc.Digest.String()}, PullResourceManifest)
	require.ErrorIs(t, err, errdef.ErrNotFound)
}

func TestOCIStoreMultiArchChildManifestPreservesMediaTypeAndRejectsBlobs(t *testing.T) {
	remote, fixture := multiArchFixture(t, []byte("standalone-blob-payload"))
	root := t.TempDir()
	local, err := NewOCIStore(root)
	require.NoError(t, err)
	require.NoError(t, local.Replicate(context.Background(), remote, []Artifact{
		{Name: "team/app", Tag: "latest"},
		{Name: "team/app", Digest: fixture.standalone.Digest.String()},
	}))

	// Warm provenance cache right after Replicate.
	assertMultiArchPulls(t, local, fixture)

	// Cold store reopen (simulates process restart / post-GC provenance miss).
	closeLock(local.lock)
	reopened, err := NewOCIStore(root)
	require.NoError(t, err)
	t.Cleanup(func() { closeLock(reopened.lock) })
	assertMultiArchPulls(t, reopened, fixture)

	// Removing the parent tag must evict provenance and child manifest resolution.
	require.NoError(t, reopened.Delete(context.Background(), []Artifact{{Name: "team/app", Tag: "latest"}}))
	_, err = reopened.Pull(context.Background(), Artifact{Name: "team/app", Tag: fixture.child.Digest.String()}, PullResourceManifest)
	require.ErrorIs(t, err, errdef.ErrNotFound)
}

func TestOCIStoreRetaggingEvictsReplacedChildManifestProvenance(t *testing.T) {
	remote, fixture := multiArchFixture(t, []byte("unused-standalone"))
	local, err := NewOCIStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { closeLock(local.lock) })

	require.NoError(t, local.Replicate(context.Background(), remote, []Artifact{{Name: "team/app", Tag: "latest"}}))
	_, err = local.Pull(context.Background(), Artifact{Name: "team/app", Tag: fixture.child.Digest.String()}, PullResourceManifest)
	require.NoError(t, err)

	opts, err := remote.options()
	require.NoError(t, err)
	repo, err := orasremote.NewRepository(normalizeRegistry(opts.Endpoint) + "/team/app")
	require.NoError(t, err)
	repo.PlainHTTP = opts.PlainHTTP

	newConfig := content.NewDescriptorFromBytes(ocispec.MediaTypeImageConfig, []byte(`{"architecture":"arm64","os":"linux"}`))
	newManifestBody, err := json.Marshal(ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest,
		Config: newConfig, Layers: []ocispec.Descriptor{fixture.layer},
	})
	require.NoError(t, err)
	newManifest := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, newManifestBody)
	require.NoError(t, repo.Push(context.Background(), newConfig, bytes.NewReader([]byte(`{"architecture":"arm64","os":"linux"}`))))
	require.NoError(t, repo.PushReference(context.Background(), newManifest, bytes.NewReader(newManifestBody), "latest"))

	require.NoError(t, local.Replicate(context.Background(), remote, []Artifact{{Name: "team/app", Tag: "latest"}}))
	_, err = local.Pull(context.Background(), Artifact{Name: "team/app", Tag: fixture.child.Digest.String()}, PullResourceManifest)
	require.ErrorIs(t, err, errdef.ErrNotFound)
}

type multiArchFixtureDescriptors struct {
	index      ocispec.Descriptor
	child      ocispec.Descriptor
	config     ocispec.Descriptor
	layer      ocispec.Descriptor
	standalone ocispec.Descriptor
}

func multiArchFixture(t *testing.T, standalone []byte) (*RegistryStore, multiArchFixtureDescriptors) {
	t.Helper()
	server := httptest.NewServer(registry.New())
	t.Cleanup(server.Close)
	address := strings.TrimPrefix(server.URL, "http://")
	repo, err := orasremote.NewRepository(address + "/team/app")
	require.NoError(t, err)
	repo.PlainHTTP = true

	layer := []byte("multiarch-child-layer")
	layerDesc := content.NewDescriptorFromBytes("application/vnd.example.layer.v1", layer)
	configPayload := []byte(`{"architecture":"amd64","os":"linux"}`)
	configDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageConfig, configPayload)
	childPayload, err := json.Marshal(ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    configDesc,
		Layers:    []ocispec.Descriptor{layerDesc},
	})
	require.NoError(t, err)
	childDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, childPayload)
	childDesc.Platform = &ocispec.Platform{Architecture: "amd64", OS: "linux"}
	indexPayload, err := json.Marshal(ocispec.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageIndex,
		Manifests: []ocispec.Descriptor{childDesc},
	})
	require.NoError(t, err)
	indexDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageIndex, indexPayload)
	standaloneDesc := content.NewDescriptorFromBytes("application/octet-stream", standalone)

	require.NoError(t, repo.Push(context.Background(), layerDesc, bytes.NewReader(layer)))
	require.NoError(t, repo.Push(context.Background(), configDesc, bytes.NewReader(configPayload)))
	require.NoError(t, repo.Push(context.Background(), childDesc, bytes.NewReader(childPayload)))
	require.NoError(t, repo.PushReference(context.Background(), indexDesc, bytes.NewReader(indexPayload), "latest"))
	require.NoError(t, repo.Push(context.Background(), standaloneDesc, bytes.NewReader(standalone)))

	remote, err := NewRegistryStore(RegistryOptions{Endpoint: address, PlainHTTP: true})
	require.NoError(t, err)
	return remote, multiArchFixtureDescriptors{
		index: indexDesc, child: childDesc, config: configDesc, layer: layerDesc, standalone: standaloneDesc,
	}
}

func assertMultiArchPulls(t *testing.T, s *OCIStore, fixture multiArchFixtureDescriptors) {
	t.Helper()
	resolvedIndex, err := s.Pull(context.Background(), Artifact{Name: "team/app", Tag: "latest"}, PullResourceManifest)
	require.NoError(t, err)
	require.Equal(t, fixture.index.MediaType, resolvedIndex.MediaType)

	resolvedChild, err := s.Pull(context.Background(), Artifact{Name: "team/app", Tag: fixture.child.Digest.String()}, PullResourceManifest)
	require.NoError(t, err)
	require.Equal(t, fixture.child.MediaType, resolvedChild.MediaType)
	require.Equal(t, fixture.child.Digest, resolvedChild.Digest)
	require.Equal(t, fixture.child.Size, resolvedChild.Size)

	for _, invalid := range []Artifact{
		{Name: "team/app", Tag: fixture.layer.Digest.String()},
		{Name: "team/app", Tag: fixture.config.Digest.String()},
		{Name: "team/app", Tag: fixture.standalone.Digest.String()},
		{Name: "other/app", Tag: fixture.child.Digest.String()},
	} {
		_, err = s.Pull(context.Background(), invalid, PullResourceManifest)
		require.ErrorIs(t, err, errdef.ErrNotFound)
	}

	blobDesc, err := s.Pull(context.Background(), Artifact{Name: "team/app", Digest: fixture.standalone.Digest.String()}, PullResourceBlob)
	require.NoError(t, err)
	require.Equal(t, fixture.standalone.Digest, blobDesc.Digest)
}

func TestOCIStoreDeleteRetainsSharedContentAndMissingDeleteIsIdempotent(t *testing.T) {
	remote, manifestPayload, _, layer, layerDesc := testArtifact(t)
	var secondManifest ocispec.Manifest
	require.NoError(t, json.Unmarshal(manifestPayload, &secondManifest))
	secondManifest.Annotations = map[string]string{"org.opencontainers.image.version": "second"}
	secondPayload, err := json.Marshal(secondManifest)
	require.NoError(t, err)
	secondDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, secondPayload)
	repository, err := remote.repository(Artifact{Name: "team/app"})
	require.NoError(t, err)
	require.NoError(t, repository.PushReference(context.Background(), secondDesc, bytes.NewReader(secondPayload), "second"))

	local, err := NewOCIStore(t.TempDir())
	require.NoError(t, err)
	latest := Artifact{Name: "team/app", Tag: "latest"}
	second := Artifact{Name: "team/app", Tag: "second"}
	require.NoError(t, local.Replicate(context.Background(), remote, []Artifact{latest, second}))
	require.NoError(t, local.Delete(context.Background(), []Artifact{latest}))
	require.NoError(t, local.Delete(context.Background(), []Artifact{latest}))

	desc, err := local.Pull(context.Background(), second, PullResourceManifest)
	require.NoError(t, err)
	require.Equal(t, secondDesc.Digest, desc.Digest)
	blob := Artifact{Name: "team/app", Digest: layerDesc.Digest.String()}
	blobDesc, err := local.Pull(context.Background(), blob, PullResourceBlob)
	require.NoError(t, err)
	response, err := local.Fetch(context.Background(), blob, blobDesc, PullResourceBlob, nil)
	require.NoError(t, err)
	payload, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, layer, payload)

	require.NoError(t, local.Delete(context.Background(), []Artifact{second}))
	_, err = local.Pull(context.Background(), blob, PullResourceBlob)
	require.ErrorIs(t, err, errdef.ErrNotFound)
}

func TestNewOCIStoreRemovesStaleStages(t *testing.T) {
	root := t.TempDir()
	stale := filepath.Join(root, ".stage", "copy-dead")
	require.NoError(t, os.MkdirAll(stale, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(stale, "index.json"), []byte("{}"), 0o600))
	kept := filepath.Join(root, ".stage", "notes")
	require.NoError(t, os.WriteFile(kept, []byte("keep"), 0o600))

	_, err := NewOCIStore(root)
	require.NoError(t, err)
	_, err = os.Stat(stale)
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(kept)
	require.NoError(t, err)
}

func TestReplicateDoesNotRefetchLayersAlreadyPresent(t *testing.T) {
	layer := []byte("shared-base-layer")
	layerDesc := content.NewDescriptorFromBytes("application/vnd.example.layer.v1", layer)
	var layerFetches atomic.Int32
	upstream := registry.New()
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/v2/team/app/blobs/"+layerDesc.Digest.String() {
			layerFetches.Add(1)
		}
		upstream.ServeHTTP(response, request)
	}))
	t.Cleanup(server.Close)
	address := strings.TrimPrefix(server.URL, "http://")
	repo, err := orasremote.NewRepository(address + "/team/app")
	require.NoError(t, err)
	repo.PlainHTTP = true

	firstConfig := []byte(`{"architecture":"amd64","os":"linux"}`)
	secondConfig := []byte(`{"architecture":"amd64","os":"linux","variant":"v2"}`)
	pushTagged := func(tag string, configPayload []byte) {
		t.Helper()
		configDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageConfig, configPayload)
		manifestPayload, marshalErr := json.Marshal(ocispec.Manifest{
			Versioned: specs.Versioned{SchemaVersion: 2},
			MediaType: ocispec.MediaTypeImageManifest,
			Config:    configDesc,
			Layers:    []ocispec.Descriptor{layerDesc},
		})
		require.NoError(t, marshalErr)
		manifestDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, manifestPayload)
		require.NoError(t, repo.Push(context.Background(), layerDesc, bytes.NewReader(layer)))
		require.NoError(t, repo.Push(context.Background(), configDesc, bytes.NewReader(configPayload)))
		require.NoError(t, repo.PushReference(context.Background(), manifestDesc, bytes.NewReader(manifestPayload), tag))
	}
	pushTagged("v1", firstConfig)

	remote, err := NewRegistryStore(RegistryOptions{Endpoint: address, PlainHTTP: true})
	require.NoError(t, err)
	local, err := NewOCIStore(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, local.Replicate(context.Background(), remote, []Artifact{{Name: "team/app", Tag: "v1"}}))
	require.Positive(t, layerFetches.Load())
	fetchedForFirst := layerFetches.Load()

	pushTagged("v2", secondConfig)
	require.NoError(t, local.Replicate(context.Background(), remote, []Artifact{{Name: "team/app", Tag: "v2"}}))
	require.Equal(t, fetchedForFirst, layerFetches.Load())

	descriptor, err := local.Pull(context.Background(), Artifact{Name: "team/app", Tag: "v2"}, PullResourceManifest)
	require.NoError(t, err)
	blob, err := local.Pull(context.Background(), Artifact{Name: "team/app", Digest: layerDesc.Digest.String()}, PullResourceBlob)
	require.NoError(t, err)
	require.Equal(t, layerDesc.Digest, blob.Digest)
	response, err := local.Fetch(context.Background(), Artifact{Name: "team/app", Tag: "v2"}, descriptor, PullResourceManifest, nil)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
}

func TestOCIStorePinnedBlobSurvivesDeleteBeforePublish(t *testing.T) {
	layer := []byte("shared-base-layer")
	layerDesc := content.NewDescriptorFromBytes("application/vnd.example.layer.v1", layer)
	var layerFetches atomic.Int32
	upstream := registry.New()
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/v2/team/app/blobs/"+layerDesc.Digest.String() {
			layerFetches.Add(1)
		}
		upstream.ServeHTTP(response, request)
	}))
	t.Cleanup(server.Close)
	address := strings.TrimPrefix(server.URL, "http://")
	repo, err := orasremote.NewRepository(address + "/team/app")
	require.NoError(t, err)
	repo.PlainHTTP = true

	pushTagged := func(tag string, configPayload []byte) {
		t.Helper()
		configDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageConfig, configPayload)
		manifestPayload, marshalErr := json.Marshal(ocispec.Manifest{
			Versioned: specs.Versioned{SchemaVersion: 2},
			MediaType: ocispec.MediaTypeImageManifest,
			Config:    configDesc,
			Layers:    []ocispec.Descriptor{layerDesc},
		})
		require.NoError(t, marshalErr)
		manifestDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, manifestPayload)
		require.NoError(t, repo.Push(context.Background(), layerDesc, bytes.NewReader(layer)))
		require.NoError(t, repo.Push(context.Background(), configDesc, bytes.NewReader(configPayload)))
		require.NoError(t, repo.PushReference(context.Background(), manifestDesc, bytes.NewReader(manifestPayload), tag))
	}
	pushTagged("v1", []byte(`{"architecture":"amd64","os":"linux"}`))

	remote, err := NewRegistryStore(RegistryOptions{Endpoint: address, PlainHTTP: true})
	require.NoError(t, err)
	local, err := NewOCIStore(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, local.Replicate(context.Background(), remote, []Artifact{{Name: "team/app", Tag: "v1"}}))
	fetchedForFirst := layerFetches.Load()

	pushTagged("v2", []byte(`{"architecture":"amd64","os":"linux","variant":"v2"}`))
	next := Artifact{Name: "team/app", Tag: "v2"}
	remoteTarget, err := remote.targetFor(next)
	require.NoError(t, err)
	staged, err := local.stage(context.Background(), remote, remoteTarget, next)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, staged.cleanup())
	})

	blobName := filepath.Join(ocispec.ImageBlobsDir, layerDesc.Digest.Algorithm().String(), layerDesc.Digest.Encoded())
	stageBlob, err := os.Stat(filepath.Join(staged.dir, blobName))
	require.NoError(t, err)
	servingBlob, err := os.Stat(filepath.Join(local.root, blobName))
	require.NoError(t, err)
	require.True(t, os.SameFile(stageBlob, servingBlob))

	require.NoError(t, local.Delete(context.Background(), []Artifact{{Name: "team/app", Tag: "v1"}}))
	_, err = os.Stat(filepath.Join(local.root, blobName))
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(filepath.Join(staged.dir, blobName))
	require.NoError(t, err)

	func() {
		local.mu.Lock()
		defer local.mu.Unlock()
		require.NoError(t, local.publish(context.Background(), staged, next))
	}()
	require.Equal(t, fetchedForFirst, layerFetches.Load())
	published, err := os.Stat(filepath.Join(local.root, blobName))
	require.NoError(t, err)
	stagedBlob, err := os.Stat(filepath.Join(staged.dir, blobName))
	require.NoError(t, err)
	require.True(t, os.SameFile(published, stagedBlob))

	descriptor, err := local.Pull(context.Background(), next, PullResourceManifest)
	require.NoError(t, err)
	blob, err := local.Pull(context.Background(), Artifact{Name: "team/app", Digest: layerDesc.Digest.String()}, PullResourceBlob)
	require.NoError(t, err)
	require.Equal(t, layerDesc.Digest, blob.Digest)
	response, err := local.Fetch(context.Background(), next, descriptor, PullResourceManifest, nil)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	blobResponse, err := local.Fetch(context.Background(), next, layerDesc, PullResourceBlob, nil)
	require.NoError(t, err)
	payload, err := io.ReadAll(blobResponse.Body)
	require.NoError(t, err)
	require.NoError(t, blobResponse.Body.Close())
	require.Equal(t, layer, payload)
}

// SetBeforePublishLockForTest runs fn after staging and before the serving
// write lock. Tests use it to observe that an open body still blocks publish.
func SetBeforePublishLockForTest(s *OCIStore, fn func()) {
	s.beforePublishLock = fn
}

func differentManifest(t *testing.T, source *RegistryStore, payload []byte) ocispec.Descriptor {
	t.Helper()
	var manifest ocispec.Manifest
	require.NoError(t, json.Unmarshal(payload, &manifest))
	manifest.Annotations = map[string]string{"org.opencontainers.image.revision": "2"}
	body, err := json.Marshal(manifest)
	require.NoError(t, err)
	desc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, body)

	opts, err := source.options()
	require.NoError(t, err)
	repo, err := orasremote.NewRepository(normalizeRegistry(opts.Endpoint) + "/team/app")
	require.NoError(t, err)
	repo.PlainHTTP = opts.PlainHTTP
	require.NoError(t, repo.PushReference(context.Background(), desc, bytes.NewReader(body), "other"))
	return desc
}

func testArtifact(t *testing.T) (*RegistryStore, []byte, ocispec.Descriptor, []byte, ocispec.Descriptor) {
	t.Helper()
	server := httptest.NewServer(registry.New())
	t.Cleanup(server.Close)
	address := strings.TrimPrefix(server.URL, "http://")
	repo, err := orasremote.NewRepository(address + "/team/app")
	require.NoError(t, err)
	repo.PlainHTTP = true
	layer := []byte("satellite-streamed-layer")
	layerDesc := content.NewDescriptorFromBytes("application/vnd.example.layer.v1", layer)
	configPayload := []byte(`{"architecture":"amd64","os":"linux"}`)
	configDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageConfig, configPayload)
	manifestPayload, err := json.Marshal(ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest,
		Config: configDesc, Layers: []ocispec.Descriptor{layerDesc},
	})
	require.NoError(t, err)
	manifestDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, manifestPayload)
	require.NoError(t, repo.Push(context.Background(), layerDesc, bytes.NewReader(layer)))
	require.NoError(t, repo.Push(context.Background(), configDesc, bytes.NewReader(configPayload)))
	require.NoError(t, repo.PushReference(context.Background(), manifestDesc, bytes.NewReader(manifestPayload), "latest"))
	storage, err := NewRegistryStore(RegistryOptions{Endpoint: address, PlainHTTP: true})
	require.NoError(t, err)
	return storage, manifestPayload, manifestDesc, layer, layerDesc
}
