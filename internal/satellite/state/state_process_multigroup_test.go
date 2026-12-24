package state

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/container-registry/harbor-satellite/internal/satellite/store"
	"github.com/container-registry/harbor-satellite/pkg/config"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

// multiGroupRecordingStore is a minimal store.Store that records every
// artifact passed to Delete and Replicate, so a test can see exactly what
// each call told the shared store to do.
type multiGroupRecordingStore struct {
	degradedStubStore
	mu               sync.Mutex
	deletedByCall    [][]store.Artifact
	replicatedByCall [][]store.Artifact
}

func (s *multiGroupRecordingStore) Delete(ctx context.Context, artifacts []store.Artifact) error {
	s.mu.Lock()
	s.deletedByCall = append(s.deletedByCall, append([]store.Artifact(nil), artifacts...))
	s.mu.Unlock()
	return s.degradedStubStore.Delete(ctx, artifacts)
}

func (s *multiGroupRecordingStore) Replicate(ctx context.Context, source store.Store, artifacts []store.Artifact) error {
	s.mu.Lock()
	s.replicatedByCall = append(s.replicatedByCall, append([]store.Artifact(nil), artifacts...))
	s.mu.Unlock()
	return s.degradedStubStore.Replicate(ctx, source, artifacts)
}

func (s *multiGroupRecordingStore) allDeleted() []store.Artifact {
	s.mu.Lock()
	defer s.mu.Unlock()
	var all []store.Artifact
	for _, call := range s.deletedByCall {
		all = append(all, call...)
	}
	return all
}

// TestGroupDeleteKeepsEntityStillListedByAnotherGroup guards against #677:
// each group's diff only knows what that group itself stopped listing, but
// Delete runs against the single store.Store shared by every group. Without
// a cross-group check, group A dropping an entity that group B still lists
// would delete it from the shared store; group B's own diff would see no
// change for that entity (same digest, still listed) and never re-replicate
// it, so the image would stay missing until group B's list happened to
// change. planGroupChanges/wantedEntityKeys/applyGroupPlan fix this by
// computing what every group lists before any group is allowed to delete.
func TestGroupDeleteKeepsEntityStillListedByAnotherGroup(t *testing.T) {
	shared := alpineEntity() // library/alpine:latest@sha256:abc, listed by both groups today

	process := &FetchAndReplicateStateProcess{
		cm: degradedTestManager(t, false, ""),
		stateMap: []StateMap{
			{url: "http://source.example.com/group-a", Entities: []Entity{shared}},
			{url: "http://source.example.com/group-b", Entities: []Entity{shared}},
		},
	}

	// Group A's next poll: alpine is no longer in group A's list.
	// Group B's next poll: alpine is still in group B's list, unchanged.
	process.fetchGroupState = func(_ context.Context, groupURL, _, _ string, _ bool, _ *zerolog.Logger) (*StateReader, error) {
		var sr StateReader
		switch groupURL {
		case "http://source.example.com/group-a":
			sr = &State{Registry: groupURL, Artifacts: nil}
		case "http://source.example.com/group-b":
			sr = &State{Registry: groupURL, Artifacts: []Artifact{
				{Repository: shared.Repository, Name: shared.Name, Tags: []string{shared.Tag}, Digest: shared.Digest},
			}}
		default:
			t.Fatalf("unexpected group URL %q", groupURL)
		}
		return &sr, nil
	}

	replicator := &multiGroupRecordingStore{}
	sourceStore := &multiGroupRecordingStore{}
	log := zerolog.Nop()
	ctx := context.Background()

	// Phase 1: every group plans its diff against only its own old entities.
	planA := process.planGroupChanges(ctx, 0, "user", "pass", true, replicator, sourceStore, &log)
	planB := process.planGroupChanges(ctx, 1, "user", "pass", true, replicator, sourceStore, &log)
	require.NotNil(t, planA.Pending)
	require.Equal(t, []Entity{shared}, planA.Pending.DeleteCandidate,
		"group A's own diff, in isolation, still wants to delete the entity it stopped listing")

	// Barrier: now that both plans are in, group B still lists the entity.
	wanted := process.wantedEntityKeys([]groupPlan{planA, planB})

	// Phase 2: applying group A's plan must not delete an entity group B
	// listed in that same snapshot.
	resultA := process.applyGroupPlan(ctx, planA, wanted, replicator, sourceStore, &log)
	require.NoError(t, resultA.Error)
	resultB := process.applyGroupPlan(ctx, planB, wanted, replicator, sourceStore, &log)
	require.NoError(t, resultB.Error)

	require.Empty(t, replicator.allDeleted(),
		"the shared entity must survive: group B still lists it")

	// Group B's tracked state still says the entity is present, and now the
	// shared store genuinely still has it too.
	require.Contains(t, process.stateMap[1].Entities, shared)
}

// TestGroupDeleteRemovesEntityNoGroupListsAnymore is the companion case:
// once every group has dropped an entity, applyGroupPlan must still delete
// it. The cross-group check must not make deletes impossible.
func TestGroupDeleteRemovesEntityNoGroupListsAnymore(t *testing.T) {
	shared := alpineEntity()

	process := &FetchAndReplicateStateProcess{
		cm: degradedTestManager(t, false, ""),
		stateMap: []StateMap{
			{url: "http://source.example.com/group-a", Entities: []Entity{shared}},
			{url: "http://source.example.com/group-b", Entities: []Entity{shared}},
		},
	}

	process.fetchGroupState = func(_ context.Context, groupURL, _, _ string, _ bool, _ *zerolog.Logger) (*StateReader, error) {
		var sr StateReader = &State{Registry: groupURL, Artifacts: nil}
		return &sr, nil
	}

	replicator := &multiGroupRecordingStore{}
	sourceStore := &multiGroupRecordingStore{}
	log := zerolog.Nop()
	ctx := context.Background()

	planA := process.planGroupChanges(ctx, 0, "user", "pass", true, replicator, sourceStore, &log)
	planB := process.planGroupChanges(ctx, 1, "user", "pass", true, replicator, sourceStore, &log)
	wanted := process.wantedEntityKeys([]groupPlan{planA, planB})

	resultA := process.applyGroupPlan(ctx, planA, wanted, replicator, sourceStore, &log)
	require.NoError(t, resultA.Error)
	resultB := process.applyGroupPlan(ctx, planB, wanted, replicator, sourceStore, &log)
	require.NoError(t, resultB.Error)

	// Both groups independently dropped the entity, so both still schedule
	// its deletion (Delete is idempotent); the cross-group check must not
	// suppress either one once nobody lists it anymore.
	require.Equal(t, []store.Artifact{shared, shared}, replicator.allDeleted(),
		"once no group lists the entity, each group that dropped it must still delete it")
}

// onceFailingStore fails its first Delete call, then behaves normally. It
// stands in for a shared store that's briefly unreachable.
type onceFailingStore struct {
	multiGroupRecordingStore
	failed bool
}

func (s *onceFailingStore) Delete(ctx context.Context, artifacts []store.Artifact) error {
	_ = s.multiGroupRecordingStore.Delete(ctx, artifacts) //nolint:errcheck // degradedStubStore.Delete never errors; recording the attempt is the point
	if !s.failed {
		s.failed = true
		return errors.New("store temporarily unreachable")
	}
	return nil
}

// TestRemovedGroupCleanupSurvivesRestartAfterFailedDelete guards the other
// half of #677: a removed group's entities are orphaned in the shared store
// once no remaining group lists them. If the cleanup Delete call fails, the
// group is still gone from stateMap (and from the state file, which is
// persisted right after the removal is detected) — so without a separate
// pendingCleanup record, nothing would ever retry the delete, even across a
// restart that reloads the persisted state.
func TestRemovedGroupCleanupSurvivesRestartAfterFailedDelete(t *testing.T) {
	// onlyA belongs only to group A, so it's genuinely orphaned once group A
	// is removed. shared stays listed by group B throughout, as a control:
	// it must never be touched by the removed-group cleanup.
	onlyA := Entity{Name: "busybox", Repository: "library", Tag: "latest", Digest: "sha256:aaa"}
	shared := alpineEntity()
	dir := t.TempDir()
	stateFile := filepath.Join(dir, "state.json")
	require.NoError(t, SaveState(stateFile, []StateMap{
		{url: "http://source.example.com/group-a", Entities: []Entity{onlyA}},
		{url: "http://source.example.com/group-b", Entities: []Entity{shared}},
	}, "", nil))

	cm := degradedTestManager(t, false, "")
	log := zerolog.Nop()
	failing := &onceFailingStore{}

	process := NewFetchAndReplicateStateProcess(cm, stateFile, dir, "", &log)
	process.SetStores(failing, &degradedStubStore{})
	process.fetchRootState = func(context.Context, string, string, string, bool, *zerolog.Logger) (*SatelliteState, error) {
		// Group A is gone from the satellite's list; group B is unchanged.
		return &SatelliteState{States: []string{"http://source.example.com/group-b"}}, nil
	}
	process.fetchGroupState = func(_ context.Context, groupURL string, _, _ string, _ bool, _ *zerolog.Logger) (*StateReader, error) {
		var sr StateReader = &State{Registry: groupURL, Artifacts: []Artifact{
			{Repository: shared.Repository, Name: shared.Name, Tags: []string{shared.Tag}, Digest: shared.Digest},
		}}
		return &sr, nil
	}

	// First cycle: group A is detected as removed, and the cleanup delete
	// of its orphaned entity fails. (The config fetcher also errors, since
	// no config URL is set up for this test; that error is irrelevant here.)
	_ = process.Execute(context.Background()) //nolint:errcheck // the config fetcher errors on an unset config URL; irrelevant to this test

	require.Equal(t, []store.Artifact{onlyA}, failing.allDeleted(),
		"only group A's own entity was attempted, and it failed")
	require.Equal(t, []Entity{onlyA}, process.pendingCleanup,
		"the orphaned entity must be remembered, not dropped, when the delete fails")

	onDisk, err := LoadState(stateFile)
	require.NoError(t, err)
	require.Len(t, onDisk.Groups, 1, "group A is already gone from the persisted group list")
	require.Equal(t, []Entity{onlyA}, onDisk.PendingCleanup,
		"pendingCleanup on disk is the only remaining record that group A's entity still needs cleanup")

	// Simulate a restart: a fresh process loads the same state file.
	restarted := NewFetchAndReplicateStateProcess(cm, stateFile, dir, "", &log)
	require.Equal(t, []Entity{onlyA}, restarted.pendingCleanup,
		"a restart must recover the pending cleanup, not just the group list")

	succeeding := &multiGroupRecordingStore{}
	restarted.SetStores(succeeding, &degradedStubStore{})
	restarted.fetchRootState = process.fetchRootState
	restarted.fetchGroupState = process.fetchGroupState

	_ = restarted.Execute(context.Background()) //nolint:errcheck // same irrelevant config fetcher error as above

	require.Equal(t, []store.Artifact{onlyA}, succeeding.allDeleted(),
		"the retried cleanup must delete the entity once the store is reachable again")
	require.Empty(t, restarted.pendingCleanup, "cleared once the delete succeeds")
}

// TestRemovedGroupCleanupRemovesDirectDeliveryTarball guards the direct
// delivery side of the same #677 cleanup path: an orphaned entity's tarball
// must be removed from disk too, not just from the shared store.
func TestRemovedGroupCleanupRemovesDirectDeliveryTarball(t *testing.T) {
	shared := alpineEntity()
	dir := t.TempDir()
	stateFile := filepath.Join(dir, "state.json")
	require.NoError(t, SaveState(stateFile, []StateMap{
		{url: "http://source.example.com/group-a", Entities: []Entity{shared}},
	}, "", nil))

	imageDir := t.TempDir()
	tarball := filepath.Join(imageDir, tarballFilename(shared))
	require.NoError(t, os.WriteFile(tarball, []byte("fake tar"), 0o644))

	cm := degradedTestManager(t, false, "")
	log := zerolog.Nop()
	replicator := &multiGroupRecordingStore{}
	process := NewFetchAndReplicateStateProcess(cm, stateFile, dir, "", &log)
	process.SetStores(replicator, &degradedStubStore{})
	// setupReplication rebuilds directDeliverer from config on every Execute
	// call, so it must be enabled through cm, not assigned directly.
	process.cm.With(config.SetDirectDelivery(config.DirectDeliveryConfig{Enabled: true, ImageDir: imageDir}))
	process.fetchRootState = func(context.Context, string, string, string, bool, *zerolog.Logger) (*SatelliteState, error) {
		// Group A is gone: no groups left at all.
		return &SatelliteState{States: nil}, nil
	}

	_ = process.Execute(context.Background()) //nolint:errcheck // same irrelevant config fetcher error as above

	require.Equal(t, []store.Artifact{shared}, replicator.allDeleted(),
		"the orphaned entity must be deleted from the shared store too")
	_, err := os.Stat(tarball)
	require.True(t, os.IsNotExist(err), "the orphaned entity's tarball must be removed, not just its store entry")
}
