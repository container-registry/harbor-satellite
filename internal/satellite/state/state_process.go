package state

import (
	"context"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/container-registry/harbor-satellite/internal/satellite/peers"
	"github.com/container-registry/harbor-satellite/internal/satellite/store"
	"github.com/container-registry/harbor-satellite/internal/shared/logger"
	"github.com/container-registry/harbor-satellite/internal/shared/utils"
	"github.com/container-registry/harbor-satellite/pkg/config"
	"github.com/rs/zerolog"
)

type FetchAndReplicateStateProcess struct {
	name      string
	isRunning bool
	stateMap  []StateMap
	// pendingCleanup lists entities left behind by a removed group that
	// could not be deleted yet, either because another group still listed
	// them or because the delete itself failed. Guarded by mu, like stateMap.
	pendingCleanup      []Entity
	currentConfigDigest string
	cm                  *config.ConfigManager
	mu                  sync.Mutex
	stateFilePath       string
	desiredStateFile    string
	storeRoot           string
	directDeliverer     *DirectDeliverer
	localStore          store.Store
	remoteStore         store.Store
	fetchRootState      func(ctx context.Context, satelliteStateURL, srcUsername, srcPassword string, useUnsecure bool, log *zerolog.Logger) (*SatelliteState, error)
	fetchGroupState     func(ctx context.Context, groupURL, srcUsername, srcPassword string, useUnsecure bool, log *zerolog.Logger) (*StateReader, error)
}

// SetStores shares the proxy's local destination and Harbor source with state replication.
func (f *FetchAndReplicateStateProcess) SetStores(localStore, remoteStore store.Store) {
	f.localStore = localStore
	f.remoteStore = remoteStore
}

// Define result types for channels
type StateFetcherResult struct {
	Index     int
	URL       string
	Error     error
	Cancelled bool
}

type ConfigFetcherResult struct {
	ConfigDigest string
	Error        error
	Cancelled    bool
}

func NewFetchAndReplicateStateProcess(cm *config.ConfigManager, stateFilePath, storeRoot, desiredStateFile string, log *zerolog.Logger) *FetchAndReplicateStateProcess {
	if log == nil {
		nop := zerolog.Nop()
		log = &nop
	}
	p := &FetchAndReplicateStateProcess{
		name:             config.ReplicateStateJobName,
		cm:               cm,
		stateFilePath:    stateFilePath,
		desiredStateFile: desiredStateFile,
		storeRoot:        storeRoot,
	}
	if p.desiredStateFile == "" && stateFilePath != "" {
		p.desiredStateFile = filepath.Join(filepath.Dir(stateFilePath), config.DefaultDesiredStateFile)
	}

	if stateFilePath != "" {
		persisted, err := LoadState(stateFilePath)
		if err != nil {
			log.Warn().Err(err).Str("path", stateFilePath).Msg("Corrupted state file, starting fresh")
		} else if persisted != nil {
			p.applyPersistedState(persisted)
		}
	}
	if len(p.stateMap) == 0 && p.desiredStateFile != "" {
		bootstrap, err := LoadState(p.desiredStateFile)
		if err != nil {
			log.Warn().Err(err).Str("path", p.desiredStateFile).Msg("Corrupted bootstrap desired-state file, ignoring")
		} else if bootstrap != nil {
			log.Info().Str("path", p.desiredStateFile).Msg("Loaded bootstrap desired-state file")
			p.applyBootstrapState(bootstrap)
		}
	}

	return p
}

func (f *FetchAndReplicateStateProcess) applyPersistedState(persisted *PersistedState) {
	if persisted == nil {
		return
	}
	f.currentConfigDigest = persisted.ConfigDigest
	f.stateMap = f.stateMap[:0]
	for _, g := range persisted.Groups {
		f.stateMap = append(f.stateMap, StateMap{
			url:      g.URL,
			Entities: g.Entities,
		})
	}
	f.pendingCleanup = append([]Entity(nil), persisted.PendingCleanup...)
}

// applyBootstrapState keeps the wish list out of the applied entity list and
// ignores its config digest. GetChanges and config reconcile treat those as
// already done, so a bootstrap file must not set them.
func (f *FetchAndReplicateStateProcess) applyBootstrapState(bootstrap *PersistedState) {
	if bootstrap == nil {
		return
	}
	f.stateMap = f.stateMap[:0]
	for _, g := range bootstrap.Groups {
		if len(g.Entities) == 0 {
			continue
		}
		f.stateMap = append(f.stateMap, StateMap{
			url:     g.URL,
			desired: append([]Entity(nil), g.Entities...),
		})
	}
}

type StateMap struct {
	url      string
	State    StateReader
	Entities []Entity
	// desired is the bootstrap wish list. It is not applied state and is not written to state.json.
	desired []Entity
}

func NewStateMap(url []string) []StateMap {
	var stateMap []StateMap
	for _, u := range url {
		stateMap = append(stateMap, StateMap{url: u, State: nil, Entities: nil})
	}
	return stateMap
}

func (f *FetchAndReplicateStateProcess) Execute(ctx context.Context) error {
	f.start()
	defer f.stop()

	// Top level logger with process name
	log := logger.FromContext(ctx).With().Str("process", f.name).Logger()

	// Check for early cancellation
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	replicator, sourceStore, sourceURL, srcUsername, srcPassword, destination, useUnsecure, satelliteStateURL, err := f.setupReplication()
	if err != nil {
		return fmt.Errorf("set up content store: %w", err)
	}

	canExecute, reason := f.CanExecute(satelliteStateURL, destination, sourceURL, srcUsername, srcPassword)
	if !canExecute {
		log.Warn().Msgf("Process %s cannot execute: %s", f.name, reason)
		return nil
	}
	log.Info().Msg(reason)

	satelliteState, err := f.fetchSatelliteRootStateTimed(ctx, satelliteStateURL, srcUsername, srcPassword, useUnsecure, &log)
	if err != nil {
		if f.canDegrade() {
			log.Warn().Err(err).Msg("degraded replication from last-known state")
			return f.replicateDegraded(ctx, replicator, sourceStore, &log)
		}
		return err
	}

	// Override host in fetched state URLs if --harbor-registry-url is set
	if override := f.cm.GetHarborRegistryURL(); override != "" {
		satelliteState, err = applyHarborOverrideToSatelliteState(satelliteState, override)
		if err != nil {
			log.Error().Err(err).Msg("Failed to apply harbor registry URL override to satellite state")
			return err
		}
	}

	changed, removedGroupEntities := f.updateStateMap(satelliteState.States)

	// Persist state if groups were added, removed, or swapped
	if f.stateFilePath != "" && changed {
		if err := SaveState(f.stateFilePath, f.stateMap, f.currentConfigDigest, f.pendingCleanup); err != nil {
			log.Warn().Err(err).Msg("Failed to persist state after group changes")
		}
	}

	// Phase 1: fetch and diff every group's state against its own last-known
	// entities. This only decides what each group would delete or replicate;
	// nothing is deleted yet, because that depends on every other group too.
	planResults := make(chan groupPlan, len(f.stateMap))
	for i := range f.stateMap {
		go func(index int) {
			planResults <- f.planGroupChanges(ctx, index, srcUsername, srcPassword, useUnsecure, replicator, sourceStore, &log)
		}(i)
	}
	plans := make([]groupPlan, len(f.stateMap))
	for range f.stateMap {
		plan := <-planResults
		plans[plan.Index] = plan
	}

	// Barrier: every group's plan is in, so wantedEntityKeys reflects one
	// consistent snapshot of what every group currently lists.
	wanted := f.wantedEntityKeys(plans)

	// Entities a removed group left behind, plus any carried over from a
	// cycle where deleting them failed. Tracked in pendingCleanup, not just
	// derived from stateMap, so a crash or restart before the delete
	// succeeds still retries it: the group that listed them is already gone
	// from stateMap by the time this runs.
	orphaned := safeToDelete(append(append([]Entity(nil), f.pendingCleanup...), removedGroupEntities...), wanted)
	if len(orphaned) > 0 {
		if err := replicator.Delete(ctx, orphaned); err != nil {
			log.Warn().Err(err).Msg("Failed to delete entities left behind by a removed group; will retry next cycle")
			f.mu.Lock()
			f.pendingCleanup = orphaned
			f.mu.Unlock()
		} else {
			if f.directDeliverer != nil {
				if err := f.directDeliverer.Delete(ctx, orphaned); err != nil {
					log.Warn().Err(err).Msg("Direct delivery: failed to remove entities left behind by a removed group")
				}
			}
			f.mu.Lock()
			f.pendingCleanup = nil
			f.mu.Unlock()
		}
	} else {
		f.mu.Lock()
		f.pendingCleanup = nil
		f.mu.Unlock()
	}

	// Phase 2: apply each group's plan now that it is known which of its
	// delete candidates, if any, are still listed by another group.
	stateFetcherResults := make(chan StateFetcherResult, len(f.stateMap))
	configFetcherResult := make(chan ConfigFetcherResult, 1)

	for i := range f.stateMap {
		go func(plan groupPlan) {
			stateFetcherResults <- f.applyGroupPlan(ctx, plan, wanted, replicator, sourceStore, &log)
		}(plans[i])
	}

	// Launch config fetcher goroutine
	go func() {
		result := f.reconcileRemoteConfig(ctx, satelliteState.Config, srcUsername, srcPassword, useUnsecure, &log)
		configFetcherResult <- result
	}()

	return f.collectResults(ctx, stateFetcherResults, configFetcherResult, len(f.stateMap), &log)
}

// updateStateMap reconciles the satellite's group list against the incoming
// list of states. It reports whether anything changed, and the entities that
// belonged only to groups being dropped (desired takes over when a group was
// never fetched). The caller still needs to check those entities against
// every remaining group before deleting them: a dropped group's images may
// still be listed by a group that stays.
func (f *FetchAndReplicateStateProcess) updateStateMap(states []string) (bool, []Entity) {
	// Create map for O(1) lookup of incoming states
	statesMap := make(map[string]struct{}, len(states))
	for _, s := range states {
		statesMap[s] = struct{}{}
	}

	// Create map for O(1) lookup of existing states
	existingMap := make(map[string]struct{}, len(f.stateMap))
	for _, sm := range f.stateMap {
		existingMap[sm.url] = struct{}{}
	}

	var newStates []string
	for _, state := range states {
		if _, found := existingMap[state]; !found {
			newStates = append(newStates, state)
		}
	}

	// Remove states that are no longer needed
	var updatedStateMap []StateMap
	var removedEntities []Entity
	removed := 0
	for _, stateMap := range f.stateMap {
		if _, needed := statesMap[stateMap.url]; needed {
			updatedStateMap = append(updatedStateMap, stateMap)
		} else {
			removed++
			entities := stateMap.Entities
			if len(entities) == 0 {
				entities = stateMap.desired
			}
			removedEntities = append(removedEntities, entities...)
		}
	}

	// Add new states
	updatedStateMap = append(updatedStateMap, NewStateMap(newStates)...)
	f.stateMap = updatedStateMap

	return len(newStates) > 0 || removed > 0, removedEntities
}

// changeKey identifies an entity for diffing and for the cross-group
// "is anyone still listing this" check, independent of its digest. Repository
// is part of the identity: two different repositories can share a Name and
// Tag, and conflating them would let one group's entity protect an unrelated
// entity another group actually dropped, or vice versa.
func changeKey(e Entity) string {
	return e.Repository + "|" + e.Name + "|" + e.Tag
}

func (f *FetchAndReplicateStateProcess) GetChanges(newState StateReader, log *zerolog.Logger, oldEntites []Entity) ([]Entity, []Entity, StateReader) {
	log.Info().Msg("Getting changes")
	newState = f.RemoveNullTagArtifacts(newState)
	newEntites := FetchEntitiesFromState(newState)

	var entityToDelete []Entity
	var entityToReplicate []Entity

	if oldEntites == nil {
		log.Warn().Msg("Old state has zero entities, replicating the complete state")
		return entityToDelete, newEntites, newState
	}

	oldEntityMap := make(map[string]Entity)
	for _, oldEntity := range oldEntites {
		key := changeKey(oldEntity)
		oldEntityMap[key] = oldEntity
		log.Debug().Str("entity", key).Str("digest", oldEntity.Digest).Msg("Added old entity to lookup map")
	}

	for _, newEntity := range newEntites {
		key := changeKey(newEntity)
		oldEntity, exists := oldEntityMap[key]

		switch {
		case !exists:
			log.Debug().Str("entity", key).Msg("New entity not found in old state, scheduling for replication")
			entityToReplicate = append(entityToReplicate, newEntity)
		case newEntity.Digest != oldEntity.Digest:
			log.Debug().Str("entity", key).
				Str("old_digest", oldEntity.Digest).
				Str("new_digest", newEntity.Digest).
				Msg("Entity digest changed, scheduling old for delete and new for replicate")
			entityToReplicate = append(entityToReplicate, newEntity)
			entityToDelete = append(entityToDelete, oldEntity)
		default:
			log.Debug().Str("entity", key).Msg("Entity unchanged, skipping")
		}
		delete(oldEntityMap, key)
	}

	for _, oldEntity := range oldEntityMap {
		key := changeKey(oldEntity)
		log.Debug().Str("entity", key).Msg("Old entity no longer present, scheduling for deletion")
		entityToDelete = append(entityToDelete, oldEntity)
	}

	return entityToDelete, entityToReplicate, newState
}

func (f *FetchAndReplicateStateProcess) IsRunning() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.isRunning
}

func (f *FetchAndReplicateStateProcess) Name() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.name
}

// The state fetch process is prepetual, the only criteria for completion is
// if the statellite is shut down.
func (f *FetchAndReplicateStateProcess) IsComplete() bool {
	return false
}

func (f *FetchAndReplicateStateProcess) CanExecute(satelliteStateURL, destination, srcURL, srcUsername, srcPassword string) (bool, string) {
	if destination == "" {
		return false, "missing store destination is empty"
	}
	if f.canDegrade() {
		return true, fmt.Sprintf("Process %s can execute: degraded list available", f.name)
	}

	checks := []struct {
		condition bool
		message   string
	}{
		{satelliteStateURL == "", "satelliteState is empty"},
		{srcUsername == "", "username is empty"},
		{srcURL == "", "source registry is empty"},
		{srcPassword == "", "password is empty"},
	}

	var missingFields []string
	for _, check := range checks {
		if check.condition {
			missingFields = append(missingFields, check.message)
		}
	}

	if len(missingFields) > 0 {
		return false, fmt.Sprintf("missing %s", strings.Join(missingFields, ", "))
	}

	return true, fmt.Sprintf("Process %s can execute: all conditions fulfilled", f.name)
}

func (f *FetchAndReplicateStateProcess) peersEnabled() bool {
	if f.cm == nil {
		return false
	}
	return f.cm.GetPeerDistributionConfig().Enabled
}

func (f *FetchAndReplicateStateProcess) hasDegradedList() bool {
	for _, group := range f.stateMap {
		if len(group.Entities) > 0 || len(group.desired) > 0 {
			return true
		}
	}
	return false
}

func (f *FetchAndReplicateStateProcess) groupEntities(index int) []Entity {
	if len(f.stateMap[index].Entities) > 0 {
		return f.stateMap[index].Entities
	}
	return f.stateMap[index].desired
}

func (f *FetchAndReplicateStateProcess) markDesiredApplied(index int, applied []Entity) {
	if len(f.stateMap[index].desired) == 0 {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.stateMap[index].desired) == 0 {
		return
	}
	f.stateMap[index].Entities = append([]Entity(nil), applied...)
	f.stateMap[index].desired = nil
}

func (f *FetchAndReplicateStateProcess) canDegrade() bool {
	return f.peersEnabled() && f.hasDegradedList()
}

// listFetchContext bounds a Harbor list fetch only while peer distribution is on,
// so a dead registry can fall through to the last-known list. Peers off keeps the
// caller context, which is how replication behaved before that fallback existed.
func (f *FetchAndReplicateStateProcess) listFetchContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if !f.peersEnabled() {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, f.listFetchTimeout())
}

func (f *FetchAndReplicateStateProcess) listFetchTimeout() time.Duration {
	timeout := 30 * time.Second
	if parsed, err := time.ParseDuration(config.DefaultPeerTimeout); err == nil && parsed > 0 {
		timeout = parsed
	}
	if f.cm == nil {
		return timeout
	}
	if parsed, err := time.ParseDuration(f.cm.GetPeerDistributionConfig().Timeout); err == nil && parsed > 0 {
		return parsed
	}
	return timeout
}

// copyContext marks a degraded replication. The peer store skips Harbor blob
// copy for that tick, so a miss stays untagged.
func (f *FetchAndReplicateStateProcess) copyContext(ctx context.Context) context.Context {
	return store.WithHarborTimeout(ctx, f.listFetchTimeout())
}

func (f *FetchAndReplicateStateProcess) replicateDegraded(
	ctx context.Context,
	replicator, sourceStore store.Store,
	log *zerolog.Logger,
) error {
	stateFetcherResults := make(chan StateFetcherResult, len(f.stateMap))
	for i := range f.stateMap {
		go func(index int) {
			if result := f.replicatePersistedGroup(ctx, index, replicator, sourceStore, log); result != nil {
				stateFetcherResults <- *result
				return
			}
			stateFetcherResults <- StateFetcherResult{Index: index, URL: f.stateMap[index].url}
		}(i)
	}
	configFetcherResult := make(chan ConfigFetcherResult, 1)
	configFetcherResult <- ConfigFetcherResult{ConfigDigest: f.currentConfigDigest}
	if err := f.collectResults(ctx, stateFetcherResults, configFetcherResult, len(f.stateMap), log); err != nil {
		return err
	}
	if err := f.PersistState(); err != nil {
		log.Warn().Err(err).Msg("Failed to persist state after degraded replication")
	}
	return nil
}

func (f *FetchAndReplicateStateProcess) replicatePersistedGroup(
	ctx context.Context,
	index int,
	replicator, sourceStore store.Store,
	log *zerolog.Logger,
) *StateFetcherResult {
	entities := f.groupEntities(index)
	if !f.peersEnabled() || len(entities) == 0 {
		return nil
	}

	result := &StateFetcherResult{Index: index, URL: f.stateMap[index].url}
	groupLog := log.With().
		Str("sub-process", "state-fetcher").
		Str("group", f.stateMap[index].url).
		Int("goroutine-id", index).
		Logger()
	groupLog.Warn().Msg("using persisted group state; skipping deletes")

	missing, err := missingLocally(ctx, replicator, entities)
	if err != nil {
		result.Error = err
		return result
	}
	f.LogChanges(nil, missing, &groupLog)

	if len(missing) > 0 {
		if err := replicator.Replicate(f.copyContext(ctx), sourceStore, missing); err != nil {
			groupLog.Error().Err(err).Msg("Error replicating persisted state")
			result.Error = fmt.Errorf("failed to replicate persisted entities for %s: %w", f.stateMap[index].url, err)
			return result
		}
		if f.directDeliverer != nil {
			deliveryCtx, cancel := context.WithTimeout(ctx, f.listFetchTimeout())
			defer cancel()
			if err := f.directDeliverer.Deliver(deliveryCtx, missing); err != nil {
				groupLog.Warn().Err(err).Msg("Direct delivery: failed to write tarballs")
			}
		}
	}
	f.markDesiredApplied(index, entities)
	return result
}

func missingLocally(ctx context.Context, local store.Store, entities []Entity) ([]Entity, error) {
	if local == nil {
		return append([]Entity(nil), entities...), nil
	}
	var missing []Entity
	for _, entity := range entities {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// A registry resolves a digest before the tag. Ask by tag when one is
		// set, and keep the original digest for the comparison and the copy.
		lookup := entity
		if lookup.Tag != "" {
			lookup.Digest = ""
		}
		descriptor, err := local.Pull(ctx, lookup, store.PullResourceManifest)
		if err != nil || (entity.Digest != "" && descriptor.Digest.String() != entity.Digest) {
			missing = append(missing, entity)
		}
	}
	return missing, nil
}

func (f *FetchAndReplicateStateProcess) collectResults(
	ctx context.Context,
	stateFetcherResults <-chan StateFetcherResult,
	configFetcherResult <-chan ConfigFetcherResult,
	expectedCount int,
	log *zerolog.Logger,
) error {
	var allErrors []string
	receivedStateFetchers := 0
	receivedConfigFetcher := false

	for {
		select {
		case <-ctx.Done():
			log.Warn().Err(ctx.Err()).Msg("Operation cancelled")
			return ctx.Err()

		case stateResult := <-stateFetcherResults:
			receivedStateFetchers++

			switch {
			case stateResult.Cancelled:
				log.Debug().Int("goroutine-id", stateResult.Index).Str("group", stateResult.URL).Msg("State fetcher cancelled")
			case stateResult.Error != nil:
				allErrors = append(allErrors, stateResult.Error.Error())
				log.Error().Err(stateResult.Error).Int("goroutine-id", stateResult.Index).Str("group", stateResult.URL).Msg("State fetcher failed")
			default:
				log.Info().Int("goroutine-id", stateResult.Index).Str("group", stateResult.URL).Msgf("State fetcher completed successfully for %s", stateResult.URL)
			}

		case configResult := <-configFetcherResult:
			receivedConfigFetcher = true

			switch {
			case configResult.Cancelled:
				log.Debug().Msg("Config fetcher cancelled")
			case configResult.Error != nil:
				allErrors = append(allErrors, configResult.Error.Error())
				log.Error().Err(configResult.Error).Msg("Config fetcher failed")
			default:
				log.Info().Str("digest", configResult.ConfigDigest).Msg("Config fetcher completed successfully")
			}
		}

		if receivedStateFetchers == expectedCount && receivedConfigFetcher {
			break
		}
	}

	if len(allErrors) > 0 {
		return fmt.Errorf("the following errors occurred while reconciling satellite state: %s", strings.Join(allErrors, "; "))
	}

	return nil
}

func (f *FetchAndReplicateStateProcess) reconcileRemoteConfig(
	ctx context.Context,
	configURL, srcUsername, srcPassword string,
	useUnsecure bool,
	log *zerolog.Logger,
) ConfigFetcherResult {
	configFetcherLog := log.With().
		Str("sub-process", "config-fetcher").
		Logger()

	result := ConfigFetcherResult{}

	if override := f.cm.GetHarborRegistryURL(); override != "" {
		if replaced, err := config.ReplaceURLHost(configURL, override); err == nil {
			configURL = replaced
		}
	}

	configStateFetcher, err := getStateFetcherForInput(configURL, srcUsername, srcPassword, useUnsecure, &configFetcherLog)
	if err != nil {
		configFetcherLog.Error().Err(err).Msg("Error processing satellite state")
		result.Error = fmt.Errorf("failed to create config state fetcher: %w", err)
		return result
	}

	configDigest, err := configStateFetcher.FetchDigest(ctx, &configFetcherLog)
	if err != nil {
		configFetcherLog.Error().Err(err).Msgf("Error fetching state artifact digest from url: %s", configURL)
		result.Error = fmt.Errorf("failed to fetch config digest from %s: %w", configURL, err)
		return result
	}

	if configDigest != f.currentConfigDigest {
		configFetcherLog.Info().Str("Current Digest", f.currentConfigDigest).Str("Remote Digest", configDigest).Msgf("The upstream config has changes, reconciling the satellite accordingly")

		remoteConfig := config.Config{}
		if err := configStateFetcher.FetchStateArtifact(ctx, &remoteConfig, &configFetcherLog); err != nil {
			configFetcherLog.Error().Err(err).
				Msgf("Error fetching new config's state artifact from url: %s, continuing execution with the previous config with digest %s", configURL, f.currentConfigDigest)
			result.Error = fmt.Errorf("failed to fetch config artifact from %s: %w", configURL, err)
			return result
		}

		remoteConfig.StateConfig = f.cm.GetStateConfig()
		remoteConfig.AppConfig.HarborRegistryURL = f.cm.GetHarborRegistryURL()
		localPeers := f.cm.GetPeerDistributionConfig()
		config.ApplyRetainedPeerTransport(&remoteConfig, localPeers, useUnsecure)
		validatedRemoteConfig, warnings, err := config.ValidateAndEnforceDefaults(&remoteConfig, f.cm.DefaultGroundControlURL)
		if err != nil {
			configFetcherLog.Error().Err(err).
				Msgf("Error validating config state artifact digest from url: %s, continuing execution with the previous config with digest %s", configURL, f.currentConfigDigest)
			result.Error = fmt.Errorf("failed to validate config from %s: %w", configURL, err)
			return result
		}
		if len(warnings) != 0 {
			utils.HandleNewConfigWarnings(&configFetcherLog, warnings)
		}

		if err := f.cm.WritePrevConfigToDisk(f.cm.GetConfig()); err != nil {
			configFetcherLog.Error().Err(err).
				Msgf("Error writing the prev config to disk while reconciling remote config, continuing execution with the same previous config with digest %s", f.currentConfigDigest)
			result.Error = fmt.Errorf("failed to write previous config to disk: %w", err)
			return result
		}

		configFetcherLog.Debug().Str("Current Digest", f.currentConfigDigest).Str("Remote Digest", configDigest).Msgf("Writing new config to disk")
		if err := f.cm.WriteConfigToDisk(validatedRemoteConfig); err != nil {
			configFetcherLog.Error().Err(err).
				Msgf("Error writing the newly fetched remote config from %s to disk, continuing execution with the previous config with digest %s", configURL, f.currentConfigDigest)
			result.Error = fmt.Errorf("failed to write new config to disk: %w", err)
			return result
		}
		f.mu.Lock()
		f.currentConfigDigest = configDigest
		if f.stateFilePath != "" {
			if err := SaveState(f.stateFilePath, f.stateMap, f.currentConfigDigest, f.pendingCleanup); err != nil {
				configFetcherLog.Warn().Err(err).Msg("Failed to persist state to disk")
			}
		}
		f.mu.Unlock()
	}

	result.ConfigDigest = configDigest
	return result
}

// groupPlan is a group's diff against its own last-known entities, computed
// before any group's delete is allowed to run. Done is set once a group's
// processing is already finished (error, or a fallback that only replicates
// and never deletes); otherwise Pending carries the diff for applyGroupPlan
// to act on once every group's plan is in.
type groupPlan struct {
	Index   int
	URL     string
	Done    *StateFetcherResult
	Pending *pendingGroupChanges
}

type pendingGroupChanges struct {
	NewState        StateReader
	DeleteCandidate []Entity
	ReplicateEntity []Entity
}

// planGroupChanges fetches one group's state and computes its diff against
// that group's own last-known entities. It does not delete or replicate yet:
// a group's diff only knows what that group stopped listing, not whether
// another group still lists the same entity in the shared store, so the
// actual delete waits for applyGroupPlan and the cross-group check in
// wantedEntityKeys.
func (f *FetchAndReplicateStateProcess) planGroupChanges(
	ctx context.Context,
	index int,
	srcUsername, srcPassword string,
	useUnsecure bool,
	replicator store.Store,
	sourceStore store.Store,
	log *zerolog.Logger,
) groupPlan {
	url := f.stateMap[index].url
	stateFetcherLog := log.With().
		Str("sub-process", "state-fetcher").
		Str("group", url).
		Int("goroutine-id", index).
		Logger()

	plan := groupPlan{Index: index, URL: url}

	groupURL := url
	if override := f.cm.GetHarborRegistryURL(); override != "" {
		if replaced, err := config.ReplaceURLHost(groupURL, override); err == nil {
			groupURL = replaced
		}
	}

	stateFetcherLog.Info().Msgf("Processing state for %s", groupURL)

	fetchCtx, cancel := f.listFetchContext(ctx)
	defer cancel()

	newStateFetched, err := f.fetchGroupStateForPlan(fetchCtx, groupURL, srcUsername, srcPassword, useUnsecure, &stateFetcherLog)
	if err != nil {
		return f.planFetchFailure(ctx, index, replicator, sourceStore, &stateFetcherLog, plan, err)
	}
	stateFetcherLog.Info().Msgf("State fetched successfully for %s", url)

	deleteEntity, replicateEntity, newState := f.GetChanges(*newStateFetched, &stateFetcherLog, f.stateMap[index].Entities)
	f.LogChanges(deleteEntity, replicateEntity, &stateFetcherLog)

	plan.Pending = &pendingGroupChanges{
		NewState:        newState,
		DeleteCandidate: deleteEntity,
		ReplicateEntity: replicateEntity,
	}
	return plan
}

// fetchGroupStateForPlan fetches a group's state: through the injected
// fetchGroupState hook when set (used by tests), otherwise through a real
// StateFetcher built for groupURL.
func (f *FetchAndReplicateStateProcess) fetchGroupStateForPlan(
	ctx context.Context,
	groupURL, srcUsername, srcPassword string,
	useUnsecure bool,
	log *zerolog.Logger,
) (*StateReader, error) {
	if f.fetchGroupState != nil {
		return f.fetchGroupState(ctx, groupURL, srcUsername, srcPassword, useUnsecure, log)
	}
	groupStateFetcher, err := getStateFetcherForInput(groupURL, srcUsername, srcPassword, useUnsecure, log)
	if err != nil {
		return nil, err
	}
	return f.FetchAndProcessState(ctx, groupStateFetcher, log)
}

// planFetchFailure builds a group's terminal plan when fetching its state
// fails: fall back to replicating the last persisted state if there is
// anything left to replicate from it, otherwise record the fetch error.
func (f *FetchAndReplicateStateProcess) planFetchFailure(
	ctx context.Context,
	index int,
	replicator, sourceStore store.Store,
	log *zerolog.Logger,
	plan groupPlan,
	err error,
) groupPlan {
	log.Error().Err(err).Msg("Error fetching state")
	if fallback := f.replicatePersistedGroup(ctx, index, replicator, sourceStore, log); fallback != nil {
		plan.Done = fallback
		return plan
	}
	plan.Done = &StateFetcherResult{
		Index: plan.Index,
		URL:   plan.URL,
		Error: fmt.Errorf("failed to fetch state for %s: %w", plan.URL, err),
	}
	return plan
}

// wantedEntityKeys collects every entity any group still lists: the freshly
// fetched entities for a group with a pending plan, and the last-known
// entities for a group whose plan already finished (fallback or error, so it
// did not refetch this cycle). Computed once every plan is in, so it reflects
// one consistent snapshot instead of other groups' state mid-update.
func (f *FetchAndReplicateStateProcess) wantedEntityKeys(plans []groupPlan) map[string]struct{} {
	wanted := make(map[string]struct{})
	for _, plan := range plans {
		var entities []Entity
		if plan.Pending != nil {
			entities = FetchEntitiesFromState(plan.Pending.NewState)
		} else {
			entities = f.groupEntities(plan.Index)
		}
		for _, entity := range entities {
			wanted[changeKey(entity)] = struct{}{}
		}
	}
	return wanted
}

// safeToDelete keeps only the entities no group in wanted still lists.
func safeToDelete(candidates []Entity, wanted map[string]struct{}) []Entity {
	var safe []Entity
	for _, entity := range candidates {
		if _, stillWanted := wanted[changeKey(entity)]; !stillWanted {
			safe = append(safe, entity)
		}
	}
	return safe
}

// applyGroupPlan runs the delete and replicate for one group's plan. A
// group's delete candidates are filtered against wanted first, so an entity
// another group still lists is never removed from the store they share.
func (f *FetchAndReplicateStateProcess) applyGroupPlan(
	ctx context.Context,
	plan groupPlan,
	wanted map[string]struct{},
	replicator store.Store,
	sourceStore store.Store,
	log *zerolog.Logger,
) StateFetcherResult {
	if plan.Done != nil {
		return *plan.Done
	}

	stateFetcherLog := log.With().
		Str("sub-process", "state-fetcher").
		Str("group", plan.URL).
		Int("goroutine-id", plan.Index).
		Logger()

	result := StateFetcherResult{Index: plan.Index, URL: plan.URL}
	pending := plan.Pending
	deleteEntity := safeToDelete(pending.DeleteCandidate, wanted)
	if len(deleteEntity) != len(pending.DeleteCandidate) {
		stateFetcherLog.Info().
			Int("requested", len(pending.DeleteCandidate)).
			Int("kept_for_other_groups", len(pending.DeleteCandidate)-len(deleteEntity)).
			Msg("Skipped deleting entities another group still lists")
	}

	if err := replicator.Delete(ctx, deleteEntity); err != nil {
		stateFetcherLog.Error().Err(err).Msg("Error deleting entities")
		result.Error = fmt.Errorf("failed to delete entities for %s: %w", plan.URL, err)
		return result
	}

	if err := replicator.Replicate(ctx, sourceStore, pending.ReplicateEntity); err != nil {
		stateFetcherLog.Error().Err(err).Msg("Error replicating state")
		result.Error = fmt.Errorf("failed to replicate entities for %s: %w", plan.URL, err)
		return result
	}

	f.applyDirectDelivery(ctx, deleteEntity, pending.ReplicateEntity, &stateFetcherLog)
	f.commitGroupState(plan.Index, pending.NewState, &stateFetcherLog)

	return result
}

// applyDirectDelivery writes direct-delivery tarballs to the k3s/RKE2 image
// dir after store replication, when direct delivery is configured.
func (f *FetchAndReplicateStateProcess) applyDirectDelivery(ctx context.Context, deleteEntity, replicateEntity []Entity, log *zerolog.Logger) {
	if f.directDeliverer == nil {
		return
	}
	if err := f.directDeliverer.Delete(ctx, deleteEntity); err != nil {
		log.Warn().Err(err).Msg("Direct delivery: failed to remove old tarballs")
	}
	if err := f.directDeliverer.Deliver(ctx, replicateEntity); err != nil {
		log.Warn().Err(err).Msg("Direct delivery: failed to write tarballs")
	}
}

// commitGroupState records a group's new state in memory and, if a state
// file is configured, persists it to disk.
func (f *FetchAndReplicateStateProcess) commitGroupState(index int, newState StateReader, log *zerolog.Logger) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stateMap[index].State = newState
	f.stateMap[index].Entities = FetchEntitiesFromState(newState)
	f.stateMap[index].desired = nil
	if f.stateFilePath != "" {
		if err := SaveState(f.stateFilePath, f.stateMap, f.currentConfigDigest, f.pendingCleanup); err != nil {
			log.Warn().Err(err).Msg("Failed to persist state to disk")
		}
	}
}

func (f *FetchAndReplicateStateProcess) fetchSatelliteRootStateTimed(
	ctx context.Context,
	satelliteStateURL, srcUsername, srcPassword string,
	useUnsecure bool,
	log *zerolog.Logger,
) (*SatelliteState, error) {
	if satelliteStateURL == "" || srcUsername == "" || srcPassword == "" {
		return nil, fmt.Errorf("harbor state credentials are missing")
	}
	fetchCtx, cancel := f.listFetchContext(ctx)
	defer cancel()
	if f.fetchRootState != nil {
		return f.fetchRootState(fetchCtx, satelliteStateURL, srcUsername, srcPassword, useUnsecure, log)
	}
	return f.fetchSatelliteRootState(fetchCtx, satelliteStateURL, srcUsername, srcPassword, useUnsecure, log)
}

func (f *FetchAndReplicateStateProcess) fetchSatelliteRootState(
	ctx context.Context,
	satelliteStateURL, srcUsername, srcPassword string,
	useUnsecure bool,
	log *zerolog.Logger,
) (*SatelliteState, error) {
	satelliteStateFetcher, err := getStateFetcherForInput(satelliteStateURL, srcUsername, srcPassword, useUnsecure, log)
	if err != nil {
		log.Error().Err(err).Msg("Error processing satellite state")
		return nil, err
	}
	satelliteState := &SatelliteState{}
	if err := satelliteStateFetcher.FetchStateArtifact(ctx, satelliteState, log); err != nil {
		log.Error().Err(err).Msgf("Error fetching state artifact from url: %s", satelliteStateURL)
		return nil, err
	}
	return satelliteState, nil
}

func (f *FetchAndReplicateStateProcess) setupReplication() (
	replicator store.Store,
	sourceStore store.Store,
	sourceURL string,
	sourceUsername string,
	sourcePassword string,
	destination string,
	useUnsecure bool,
	satelliteStateURL string,
	err error,
) {
	source, err := store.ResolveSourceRegistry(f.cm)
	if err != nil {
		return nil, nil, "", "", "", "", false, "", err
	}
	sourceURL = source.Endpoint
	sourceUsername = source.Username
	sourcePassword = source.Password
	remoteCredentials := f.cm.GetRemoteRegistryCredentials()
	useUnsecure = source.PlainHTTP
	satelliteStateURL = f.cm.GetStateURL()

	// State URLs use the same Harbor override as the image source.
	if override := f.cm.GetHarborRegistryURL(); override != "" {
		if replaced, err := config.ReplaceURLHost(satelliteStateURL, override); err == nil {
			satelliteStateURL = replaced
		}
	}

	if f.remoteStore != nil {
		sourceStore = f.remoteStore
	} else {
		sourceStore, err = store.NewRegistryStore(source)
		if err != nil {
			return nil, nil, "", "", "", "", false, "", err
		}
	}

	if f.cm.GetOwnRegistry() {
		destinationURL := string(remoteCredentials.URL)
		destination = utils.FormatRegistryURL(destinationURL)
		if f.localStore != nil {
			replicator = f.localStore
		} else {
			replicator, err = store.NewRegistryStore(store.RegistryOptions{
				Endpoint:  destination,
				Username:  remoteCredentials.Username,
				Password:  remoteCredentials.Password,
				PlainHTTP: f.cm.UseUnsecure() || strings.HasPrefix(strings.ToLower(destinationURL), "http://"),
				TLS:       f.cm.GetTLSConfig(),
			})
			if err != nil {
				return nil, nil, "", "", "", "", false, "", err
			}
		}
	} else {
		destination = f.storeRoot
		if f.localStore != nil {
			replicator = f.localStore
		} else {
			ociStore, err := store.NewOCIStore(f.storeRoot)
			if err != nil {
				return nil, nil, "", "", "", "", false, "", err
			}
			// The store holds a layout lock for its lifetime, so keep it and
			// reuse it on the next replication tick instead of opening it again.
			f.localStore = ociStore
			replicator = ociStore
		}
	}

	replicator, err = f.wrapWithPeerFill(replicator)
	if err != nil {
		return nil, nil, "", "", "", "", false, "", err
	}

	// Set up direct delivery if enabled, clear if disabled
	dd := f.cm.GetDirectDeliveryConfig()
	if dd.Enabled && dd.ImageDir != "" {
		f.directDeliverer = NewDirectDeliverer(dd.ImageDir, sourceUsername, sourcePassword, sourceURL, useUnsecure)
	} else {
		f.directDeliverer = nil
	}

	return replicator, sourceStore, sourceURL, sourceUsername, sourcePassword, destination, useUnsecure, satelliteStateURL, nil
}

// wrapWithPeerFill tries eligible peers before Harbor when peer distribution
// is enabled. A disabled block returns the local store unchanged.
func (f *FetchAndReplicateStateProcess) wrapWithPeerFill(local store.Store) (store.Store, error) {
	cfg := f.cm.GetPeerDistributionConfig()
	if !cfg.Enabled {
		return local, nil
	}

	timeout, err := time.ParseDuration(cfg.Timeout)
	if err != nil || timeout <= 0 {
		timeout = 30 * time.Second
	}
	retries := config.DefaultPeerRetries
	if cfg.Retries != nil {
		retries = *cfg.Retries
	}

	return store.NewPeerFillingStore(local, f.peerStores, store.PeerFillOptions{
		Timeout:     timeout,
		Retries:     retries,
		Concurrency: cfg.Concurrency,
	})
}

func (f *FetchAndReplicateStateProcess) peerStores() []store.Store {
	eligible := peers.EligiblePeers(f.cm.GetPeerDistributionConfig())
	out := make([]store.Store, 0, len(eligible))
	for _, peer := range eligible {
		plainHTTP, err := peerPlainHTTP(string(peer.URL))
		if err != nil {
			continue
		}
		peerStore, err := store.NewRegistryStore(store.RegistryOptions{
			Endpoint:  utils.FormatRegistryURL(string(peer.URL)),
			Username:  peer.Username,
			Password:  peer.Password,
			PlainHTTP: plainHTTP,
			TLS:       peer.TLS,
		})
		if err != nil {
			continue
		}
		out = append(out, store.LabelStore(peerStore, string(peer.URL)))
	}
	return out
}

// peerPlainHTTP is true only for an http peer URL. use_unsecure permits those
// peers, but it must not turn an https peer into a plain HTTP client.
func peerPlainHTTP(rawURL string) (bool, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false, err
	}
	return strings.EqualFold(parsed.Scheme, "http"), nil
}

func (f *FetchAndReplicateStateProcess) start() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.isRunning = true
}

func (f *FetchAndReplicateStateProcess) stop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.isRunning = false
}

// PersistState writes the current in-memory state to disk.
// This is safe to call concurrently and is used during graceful shutdown
// to ensure no state is lost between the last sync and process exit.
func (f *FetchAndReplicateStateProcess) PersistState() error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.stateFilePath == "" {
		return nil
	}
	return SaveState(f.stateFilePath, f.stateMap, f.currentConfigDigest, f.pendingCleanup)
}

func (f *FetchAndReplicateStateProcess) RemoveNullTagArtifacts(state StateReader) StateReader {
	var artifactsWithoutNullTags []ArtifactReader
	for _, artifact := range state.GetArtifacts() {
		if artifact.GetTags() != nil && len(artifact.GetTags()) != 0 {
			artifactsWithoutNullTags = append(artifactsWithoutNullTags, artifact)
		}
	}
	state.SetArtifacts(artifactsWithoutNullTags)
	return state
}

func ProcessState(state *StateReader) (*StateReader, error) {
	for _, artifact := range (*state).GetArtifacts() {
		repo, image, err := utils.GetRepositoryAndImageNameFromArtifact(artifact.GetRepository())
		if err != nil {
			fmt.Printf("Error in getting repository and image name: %v", err)
			return nil, err
		}
		artifact.SetRepository(repo)
		artifact.SetName(image)
	}
	return state, nil
}

func (f *FetchAndReplicateStateProcess) FetchAndProcessState(ctx context.Context, fetcher StateFetcher, log *zerolog.Logger) (*StateReader, error) {
	state := NewState()
	err := fetcher.FetchStateArtifact(ctx, state, log)
	if err != nil {
		log.Error().Err(err).Msg("Error fetching state artifact")
		return nil, err
	}
	// update this function to now fetch the list of states from earlier
	return ProcessState(&state)
}

func (f *FetchAndReplicateStateProcess) LogChanges(deleteEntity, replicateEntity []Entity, log *zerolog.Logger) {
	log.Info().Msgf("Total artifacts to delete: %d", len(deleteEntity))
	log.Info().Msgf("Total artifacts to replicate: %d", len(replicateEntity))
}

func FetchEntitiesFromState(state StateReader) []Entity {
	var entities []Entity
	for _, artifact := range state.GetArtifacts() {
		for _, tag := range artifact.GetTags() {
			entities = append(entities, Entity{
				Name:       artifact.GetName(),
				Repository: artifact.GetRepository(),
				Tag:        tag,
				Digest:     artifact.GetDigest(),
			})
		}
	}
	return entities
}

func applyHarborOverrideToSatelliteState(state *SatelliteState, override string) (*SatelliteState, error) {
	for i, s := range state.States {
		replaced, err := config.ReplaceURLHost(s, override)
		if err != nil {
			return nil, fmt.Errorf("override state URL %q: %w", s, err)
		}
		state.States[i] = replaced
	}
	if state.Config != "" {
		replaced, err := config.ReplaceURLHost(state.Config, override)
		if err != nil {
			return nil, fmt.Errorf("override config URL %q: %w", state.Config, err)
		}
		state.Config = replaced
	}
	return state, nil
}
