package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/container-registry/harbor-satellite/internal/shared/logger"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/errdef"
)

type recordingStore struct {
	mu           sync.Mutex
	replicate    func(source Store, artifacts []Artifact) error
	replicateCtx func(ctx context.Context, source Store, artifacts []Artifact) error
	calls        int
	sources      []Store
	batches      [][]Artifact
}

func (r *recordingStore) Pull(context.Context, Artifact, PullResource) (ocispec.Descriptor, error) {
	return ocispec.Descriptor{}, errors.New("unexpected pull")
}

func (r *recordingStore) Fetch(context.Context, Artifact, ocispec.Descriptor, PullResource, http.Header) (*http.Response, error) {
	return nil, errors.New("unexpected fetch")
}

func (r *recordingStore) Delete(context.Context, []Artifact) error {
	return errors.New("unexpected delete")
}

func (r *recordingStore) Replicate(ctx context.Context, source Store, artifacts []Artifact) error {
	batch := append([]Artifact(nil), artifacts...)
	r.mu.Lock()
	r.calls++
	r.sources = append(r.sources, source)
	r.batches = append(r.batches, batch)
	replicate := r.replicate
	replicateCtx := r.replicateCtx
	r.mu.Unlock()
	if replicateCtx != nil {
		return replicateCtx(ctx, source, artifacts)
	}
	if replicate == nil {
		return nil
	}
	return replicate(source, artifacts)
}

func (r *recordingStore) snapshot() (int, []Store, [][]Artifact) {
	r.mu.Lock()
	defer r.mu.Unlock()
	sources := append([]Store(nil), r.sources...)
	batches := make([][]Artifact, len(r.batches))
	for i, batch := range r.batches {
		batches[i] = append([]Artifact(nil), batch...)
	}
	return r.calls, sources, batches
}

func TestPeerFillingStoreCopiesFromFirstCompletePeer(t *testing.T) {
	peer := &recordingStore{}
	harbor := &recordingStore{}
	local := &recordingStore{}
	filling, err := NewPeerFillingStore(local, func() []Store { return []Store{peer} }, PeerFillOptions{Timeout: time.Second})
	require.NoError(t, err)

	err = filling.Replicate(context.Background(), harbor, []Artifact{{Name: "demo/app", Tag: "latest"}})

	require.NoError(t, err)
	require.Equal(t, 1, local.calls)
	require.Equal(t, peer, local.sources[0])
	require.Equal(t, 0, harbor.calls)
}

func TestPeerFillingStoreRetriesUnreachablePeerOnceThenUsesHarbor(t *testing.T) {
	peerErr := errors.New("connection refused")
	peer := &recordingStore{}
	harbor := &recordingStore{}
	local := &recordingStore{replicate: func(source Store, _ []Artifact) error {
		if source == peer {
			return peerErr
		}
		return nil
	}}
	filling, err := NewPeerFillingStore(local, func() []Store { return []Store{peer} }, PeerFillOptions{Timeout: time.Second, Retries: 1})
	require.NoError(t, err)

	err = filling.Replicate(context.Background(), harbor, []Artifact{{Name: "demo/app", Tag: "latest"}})

	require.NoError(t, err)
	require.Equal(t, 3, local.calls)
	require.Equal(t, []Store{peer, peer, harbor}, local.sources)
}

func TestPeerFillingStoreCopiesEachImageFromThePeerThatHasIt(t *testing.T) {
	appA := Artifact{Name: "demo/app-a", Tag: "latest"}
	appB := Artifact{Name: "demo/app-b", Tag: "latest"}
	peerA := &recordingStore{}
	peerB := &recordingStore{}
	harbor := &recordingStore{}
	local := &recordingStore{replicate: func(source Store, artifacts []Artifact) error {
		if len(artifacts) != 1 {
			return errors.New("expected one artifact")
		}
		if source == peerA && artifacts[0].Name == appB.Name {
			return errors.New("peer A does not have app-b")
		}
		if source == peerB && artifacts[0].Name == appA.Name {
			return errors.New("peer B does not have app-a")
		}
		return nil
	}}
	filling, err := NewPeerFillingStore(local, func() []Store { return []Store{peerA, peerB} }, PeerFillOptions{Timeout: time.Second})
	require.NoError(t, err)

	err = filling.Replicate(context.Background(), harbor, []Artifact{appA, appB})

	require.NoError(t, err)
	harborCalls, _, _ := harbor.snapshot()
	require.Equal(t, 0, harborCalls)
	_, sources, batches := local.snapshot()
	require.True(t, copiedFrom(sources, batches, peerA, appA.Name))
	require.True(t, copiedFrom(sources, batches, peerB, appB.Name))
}

func TestPeerFillingStoreUsesHarborOnlyForTheImagePeersLack(t *testing.T) {
	appA := Artifact{Name: "demo/app-a", Tag: "latest"}
	appB := Artifact{Name: "demo/app-b", Tag: "latest"}
	peer := &recordingStore{}
	harbor := &recordingStore{}
	local := &recordingStore{replicate: func(source Store, artifacts []Artifact) error {
		if source == peer && len(artifacts) == 1 && artifacts[0].Name == appB.Name {
			return errors.New("peer does not have app-b")
		}
		return nil
	}}
	filling, err := NewPeerFillingStore(local, func() []Store { return []Store{peer} }, PeerFillOptions{Timeout: time.Second})
	require.NoError(t, err)

	err = filling.Replicate(context.Background(), harbor, []Artifact{appA, appB})

	require.NoError(t, err)
	require.Equal(t, []Store{peer, peer, harbor}, local.sources)
	require.Equal(t, [][]Artifact{{appA}, {appB}, {appB}}, local.batches)
}

func TestPeerFillingStoreSkipsPeersWhenNoneAreEligible(t *testing.T) {
	harbor := &recordingStore{}
	local := &recordingStore{}
	filling, err := NewPeerFillingStore(local, func() []Store { return nil }, PeerFillOptions{Timeout: time.Second, Retries: 1})
	require.NoError(t, err)

	err = filling.Replicate(context.Background(), harbor, []Artifact{{Name: "demo/app", Tag: "latest"}})

	require.NoError(t, err)
	require.Equal(t, []Store{harbor}, local.sources)
}

func TestPeerFillingStoreKeepsRacingAfterAPeerMiss(t *testing.T) {
	failFast := &recordingStore{}
	slow := &recordingStore{}
	harbor := &recordingStore{}
	local := &recordingStore{
		replicateCtx: func(ctx context.Context, source Store, _ []Artifact) error {
			if source == failFast {
				return errors.New("peer miss")
			}
			timer := time.NewTimer(40 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
				return nil
			}
		},
	}
	filling, err := NewPeerFillingStore(local, func() []Store { return []Store{failFast, slow} }, PeerFillOptions{Timeout: time.Second})
	require.NoError(t, err)

	err = filling.Replicate(context.Background(), harbor, []Artifact{{Name: "demo/app", Tag: "latest"}})

	require.NoError(t, err)
	harborCalls, _, _ := harbor.snapshot()
	require.Equal(t, 0, harborCalls)
}

func TestPeerFillingStoreCancelsSlowerPeersAfterCompleteGraph(t *testing.T) {
	blocker := &recordingStore{}
	fast := &recordingStore{}
	harbor := &recordingStore{}
	local := &recordingStore{
		replicateCtx: func(ctx context.Context, source Store, _ []Artifact) error {
			if source != blocker {
				return nil
			}
			<-ctx.Done()
			return ctx.Err()
		},
	}
	filling, err := NewPeerFillingStore(local, func() []Store { return []Store{blocker, fast} }, PeerFillOptions{Timeout: 5 * time.Second})
	require.NoError(t, err)

	start := time.Now()
	err = filling.Replicate(context.Background(), harbor, []Artifact{{Name: "demo/app", Tag: "latest"}})

	require.NoError(t, err)
	require.Less(t, time.Since(start), time.Second)
	harborCalls, _, _ := harbor.snapshot()
	require.Equal(t, 0, harborCalls)
}

func TestPeerFillingStoreLimitsInFlightPeers(t *testing.T) {
	peerA := &recordingStore{}
	peerB := &recordingStore{}
	harbor := &recordingStore{}
	var inflight atomic.Int32
	var maxInflight atomic.Int32
	var attempts atomic.Int32
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	local := &recordingStore{
		replicateCtx: func(_ context.Context, _ Store, _ []Artifact) error {
			current := inflight.Add(1)
			for {
				seen := maxInflight.Load()
				if current <= seen || maxInflight.CompareAndSwap(seen, current) {
					break
				}
			}
			entered <- struct{}{}
			<-release
			inflight.Add(-1)
			if attempts.Add(1) == 1 {
				return errors.New("first peer missed")
			}
			return nil
		},
	}
	filling, err := NewPeerFillingStore(local, func() []Store { return []Store{peerA, peerB} }, PeerFillOptions{Timeout: time.Second, Retries: 0, Concurrency: 1})
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() {
		done <- filling.Replicate(context.Background(), harbor, []Artifact{{Name: "demo/app", Tag: "latest"}})
	}()

	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("first peer did not start")
	}
	select {
	case <-entered:
		t.Fatal("second peer started before the first finished")
	case <-time.After(50 * time.Millisecond):
	}
	release <- struct{}{}

	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("second peer did not start after the first finished")
	}
	require.Equal(t, int32(1), maxInflight.Load())
	release <- struct{}{}

	require.NoError(t, <-done)
	harborCalls, _, _ := harbor.snapshot()
	require.Equal(t, 0, harborCalls)
	require.Equal(t, int32(1), maxInflight.Load())
}

type tagCommitRecordingStore struct {
	recordingStore
}

func (*tagCommitRecordingStore) commitsTagsInReplicate() {}

func TestPeerFillingStoreSerializesRegistryPublishesOfOneReference(t *testing.T) {
	newFilling := func(local Store) *PeerFillingStore {
		t.Helper()
		filling, err := NewPeerFillingStore(local, func() []Store { return []Store{&recordingStore{}} }, PeerFillOptions{Timeout: time.Second, Retries: 0, Concurrency: 4})
		require.NoError(t, err)
		return filling
	}
	runPair := func(t *testing.T, filling *PeerFillingStore, local *tagCommitRecordingStore, first, second Artifact, parallel bool) int32 {
		t.Helper()
		var inflight, maxInflight atomic.Int32
		entered := make(chan struct{}, 2)
		release := make(chan struct{})
		local.replicateCtx = func(context.Context, Store, []Artifact) error {
			current := inflight.Add(1)
			for {
				seen := maxInflight.Load()
				if current <= seen || maxInflight.CompareAndSwap(seen, current) {
					break
				}
			}
			entered <- struct{}{}
			<-release
			inflight.Add(-1)
			return nil
		}
		errCh := make(chan error, 2)
		go func() {
			errCh <- filling.Replicate(context.Background(), &recordingStore{}, []Artifact{first})
		}()
		go func() {
			errCh <- filling.Replicate(context.Background(), &recordingStore{}, []Artifact{second})
		}()
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("first publish did not start")
		}
		if parallel {
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("second publish did not start")
			}
			release <- struct{}{}
			release <- struct{}{}
		} else {
			select {
			case <-entered:
				t.Fatal("second publish of the same reference started in parallel")
			case <-time.After(50 * time.Millisecond):
			}
			release <- struct{}{}
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("second publish did not start after the first finished")
			}
			release <- struct{}{}
		}
		require.NoError(t, <-errCh)
		require.NoError(t, <-errCh)
		return maxInflight.Load()
	}

	t.Run("same reference", func(t *testing.T) {
		local := &tagCommitRecordingStore{}
		filling := newFilling(local)
		got := runPair(t, filling, local, Artifact{Name: "demo/app", Tag: "latest"}, Artifact{Name: "demo/app", Tag: "latest"}, false)
		require.Equal(t, int32(1), got)
	})
	t.Run("different references", func(t *testing.T) {
		local := &tagCommitRecordingStore{}
		filling := newFilling(local)
		got := runPair(t, filling, local, Artifact{Name: "demo/app", Tag: "latest"}, Artifact{Name: "demo/other", Tag: "latest"}, true)
		require.Equal(t, int32(2), got)
	})
}

func TestPeerFillingStoreDropsRegistryWaitWhenContextEnds(t *testing.T) {
	local := &tagCommitRecordingStore{}
	entered := make(chan struct{})
	release := make(chan struct{})
	local.replicateCtx = func(context.Context, Store, []Artifact) error {
		entered <- struct{}{}
		<-release
		return nil
	}
	filling, err := NewPeerFillingStore(local, func() []Store { return []Store{&recordingStore{}} }, PeerFillOptions{Timeout: time.Second, Retries: 0})
	require.NoError(t, err)
	artifact := []Artifact{{Name: "demo/app", Tag: "latest"}}
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- filling.Replicate(context.Background(), &recordingStore{}, artifact)
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("holder did not start")
	}

	ctx, cancel := context.WithCancel(context.Background())
	waiterDone := make(chan error, 1)
	go func() {
		waiterDone <- filling.Replicate(ctx, &recordingStore{}, artifact)
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case err := <-waiterDone:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("cancelled publish waited for the holder")
	}
	close(release)
	select {
	case err := <-holderDone:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("holder did not finish")
	}
}

func TestPeerFillingStoreCopiesRegistryDestinationOnePeerAtATime(t *testing.T) {
	registry, err := NewRegistryStore(RegistryOptions{Endpoint: "127.0.0.1:9", PlainHTTP: true})
	require.NoError(t, err)
	filling, err := NewPeerFillingStore(registry, func() []Store { return nil }, PeerFillOptions{Concurrency: 4})
	require.NoError(t, err)
	require.Equal(t, 1, filling.peerConcurrency())

	filling, err = NewPeerFillingStore(&recordingStore{}, func() []Store { return nil }, PeerFillOptions{Concurrency: 4})
	require.NoError(t, err)
	require.Equal(t, 4, filling.peerConcurrency())
}

func copiedFrom(sources []Store, batches [][]Artifact, peer Store, name string) bool {
	for i, source := range sources {
		if source == peer && len(batches[i]) == 1 && batches[i][0].Name == name {
			return true
		}
	}
	return false
}

func TestPeerFillingStoreRequiresLocalStore(t *testing.T) {
	_, err := NewPeerFillingStore(nil, nil, PeerFillOptions{})
	require.ErrorContains(t, err, "local store")
}

func TestPeerFillingStoreSkipsHarborWhenUnreachable(t *testing.T) {
	harbor := &recordingStore{}
	peer := &recordingStore{}
	local := &recordingStore{replicate: func(source Store, _ []Artifact) error {
		if source == peer {
			return errors.New("peer miss")
		}
		return nil
	}}
	filling, err := NewPeerFillingStore(local, func() []Store { return []Store{peer} }, PeerFillOptions{Timeout: time.Second})
	require.NoError(t, err)

	err = filling.Replicate(WithHarborTimeout(context.Background(), time.Second), harbor, []Artifact{{Name: "demo/app", Tag: "latest"}})

	require.ErrorContains(t, err, "Harbor is unreachable")
	harborCalls, _, _ := harbor.snapshot()
	require.Equal(t, 0, harborCalls)
	_, sources, _ := local.snapshot()
	require.Equal(t, []Store{peer}, sources)
	for _, source := range sources {
		if source == harbor {
			t.Fatal("degraded miss copied from Harbor")
		}
	}
}

func TestHarborTimeoutFromEmptyContext(t *testing.T) {
	require.Equal(t, time.Duration(0), HarborTimeoutFrom(context.Background()))
	require.Equal(t, 30*time.Second, HarborTimeoutFrom(WithHarborTimeout(context.Background(), 30*time.Second)))
	require.Equal(t, context.Background(), WithHarborTimeout(context.Background(), 0))
}

func TestPeerCopyLogsAttemptDurationAndBytes(t *testing.T) {
	peer := &recordingStore{}
	local := &recordingStore{replicateCtx: func(ctx context.Context, _ Store, _ []Artifact) error {
		noteCopiedBytes(ctx, 128)
		return nil
	}}
	filling, err := NewPeerFillingStore(local, func() []Store {
		return []Store{LabelStore(peer, "http://peer:5000")}
	}, PeerFillOptions{Timeout: time.Second, Retries: 0})
	require.NoError(t, err)
	var buf bytes.Buffer

	err = filling.Replicate(logContext(&buf), &recordingStore{}, []Artifact{{Name: "demo/app", Tag: "latest"}})

	require.NoError(t, err)
	events := logEvents(t, &buf)
	require.Len(t, events, 1)
	require.Equal(t, "artifact replicated from peer", events[0]["message"])
	require.Equal(t, "demo/app:latest", events[0]["reference"])
	require.Equal(t, "http://peer:5000", events[0]["peer"])
	require.EqualValues(t, 1, events[0]["attempt"])
	require.EqualValues(t, 128, events[0]["bytes"])
	_, ok := events[0]["duration"].(float64)
	require.True(t, ok)
}

func TestPeerCopyLogsRetryBeforeTheExtraAttempt(t *testing.T) {
	peerErr := errors.New("connection refused")
	peer := &recordingStore{}
	var calls atomic.Int32
	local := &recordingStore{replicateCtx: func(_ context.Context, _ Store, _ []Artifact) error {
		if calls.Add(1) == 1 {
			return peerErr
		}
		return nil
	}}
	filling, err := NewPeerFillingStore(local, func() []Store {
		return []Store{LabelStore(peer, "http://peer:5000")}
	}, PeerFillOptions{Timeout: time.Second, Retries: 1})
	require.NoError(t, err)
	var buf bytes.Buffer

	err = filling.Replicate(logContext(&buf), &recordingStore{}, []Artifact{{Name: "demo/app", Tag: "latest"}})

	require.NoError(t, err)
	events := logEvents(t, &buf)
	require.Len(t, events, 3)
	require.Equal(t, "peer copy failed", events[0]["message"])
	require.Equal(t, "demo/app:latest", events[0]["reference"])
	require.Equal(t, "http://peer:5000", events[0]["peer"])
	require.EqualValues(t, 1, events[0]["attempt"])
	require.Contains(t, events[0]["error"], peerErr.Error())
	require.Equal(t, "retrying peer copy", events[1]["message"])
	require.Equal(t, "demo/app:latest", events[1]["reference"])
	require.Equal(t, "http://peer:5000", events[1]["peer"])
	require.EqualValues(t, 2, events[1]["attempt"])
	require.Equal(t, "artifact replicated from peer", events[2]["message"])
	require.EqualValues(t, 2, events[2]["attempt"])
}

func TestPeerCopyFailureDoesNotLogARetryWhenRetriesAreOff(t *testing.T) {
	peer := &recordingStore{}
	local := &recordingStore{replicate: func(Store, []Artifact) error {
		return errors.New("connection refused")
	}}
	filling, err := NewPeerFillingStore(local, func() []Store {
		return []Store{LabelStore(peer, "http://peer:5000")}
	}, PeerFillOptions{Timeout: time.Second, Retries: 0})
	require.NoError(t, err)
	var buf bytes.Buffer

	err = filling.Replicate(logContext(&buf), &recordingStore{}, []Artifact{{Name: "demo/app", Tag: "latest"}})

	require.Error(t, err)
	events := logEvents(t, &buf)
	require.Equal(t, "peer copy failed", events[0]["message"])
	require.Equal(t, "demo/app:latest", events[0]["reference"])
	require.Equal(t, "http://peer:5000", events[0]["peer"])
	require.EqualValues(t, 1, events[0]["attempt"])
	require.Contains(t, events[0]["error"], "connection refused")
	for _, event := range events {
		require.NotEqual(t, "retrying peer copy", event["message"])
	}
}

func TestPeerFillingStoreLeavesTagUnsetWhenPeerDigestDiffers(t *testing.T) {
	source, _, manifestDesc, _, _ := testArtifact(t)
	destination := plainRegistry(t)
	peer := &resolvedDigestSource{RegistryStore: source, resolved: manifestDesc}
	filling, err := NewPeerFillingStore(destination, func() []Store {
		return []Store{LabelStore(peer, "http://peer:5000")}
	}, PeerFillOptions{Timeout: time.Second, Retries: 0})
	require.NoError(t, err)
	artifact := Artifact{
		Name:   "team/app",
		Tag:    "latest",
		Digest: "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	}

	err = filling.Replicate(context.Background(), &recordingStore{}, []Artifact{artifact})

	require.Error(t, err)
	_, err = destination.Pull(context.Background(), Artifact{Name: "team/app", Tag: "latest"}, PullResourceManifest)
	require.ErrorIs(t, err, errdef.ErrNotFound)
	_, err = destination.Pull(context.Background(), Artifact{Name: "team/app", Digest: manifestDesc.Digest.String()}, PullResourceManifest)
	require.ErrorIs(t, err, errdef.ErrNotFound)
}

func logContext(buf *bytes.Buffer) context.Context {
	log := zerolog.New(buf)
	return context.WithValue(context.Background(), logger.LoggerKey, &log)
}

func logEvents(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	raw := bytes.TrimSpace(buf.Bytes())
	if len(raw) == 0 {
		return nil
	}
	lines := bytes.Split(raw, []byte("\n"))
	events := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		var event map[string]any
		require.NoError(t, json.Unmarshal(line, &event))
		events = append(events, event)
	}
	return events
}

func TestLabelStoreNamesThePeer(t *testing.T) {
	require.Nil(t, LabelStore(nil, "http://peer"))
	labeled := LabelStore(&recordingStore{}, "http://127.0.0.1:8585")
	require.Equal(t, "http://127.0.0.1:8585", storeLabel(labeled))
}

type graphStore struct {
	*recordingStore
}

func (g *graphStore) targetFor(Artifact) (oras.Target, error) {
	return nil, errors.New("opened graph target")
}

func TestLabelStoreKeepsGraphTransfer(t *testing.T) {
	labeled := LabelStore(&graphStore{recordingStore: &recordingStore{}}, "http://127.0.0.1:8585")
	target, ok := labeled.(storeTarget)
	require.True(t, ok)
	_, err := target.targetFor(Artifact{Name: "demo/test-image", Tag: "latest"})
	require.ErrorContains(t, err, "opened graph target")
}
