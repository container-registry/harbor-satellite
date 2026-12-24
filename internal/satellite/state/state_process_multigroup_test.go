package state

import (
	"context"
	"sync"
	"testing"

	"github.com/container-registry/harbor-satellite/internal/satellite/store"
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
