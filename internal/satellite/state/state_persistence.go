package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// PersistedGroupState is the serializable form of a group's replicated entities.
type PersistedGroupState struct {
	URL      string   `json:"url"`
	Entities []Entity `json:"entities"`
}

// PersistedState is the top-level struct written to state.json.
type PersistedState struct {
	ConfigDigest string                `json:"config_digest,omitempty"`
	Groups       []PersistedGroupState `json:"groups"`
	// PendingCleanup lists entities a removed group left behind that were
	// still wanted by another group, or whose delete from the shared store
	// failed, the last time cleanup ran. Kept outside Groups so a restart
	// before cleanup succeeds still retries it: the group that listed them
	// is gone from Groups by the same cycle that populates this.
	PendingCleanup []Entity `json:"pending_cleanup,omitempty"`
}

// SaveState writes the current stateMap, configDigest and pendingCleanup to disk.
func SaveState(path string, stateMap []StateMap, configDigest string, pendingCleanup []Entity) error {
	persisted := PersistedState{
		ConfigDigest:   configDigest,
		Groups:         make([]PersistedGroupState, 0, len(stateMap)),
		PendingCleanup: pendingCleanup,
	}
	for _, sm := range stateMap {
		persisted.Groups = append(persisted.Groups, PersistedGroupState{
			URL:      sm.url,
			Entities: sm.Entities,
		})
	}

	data, err := json.MarshalIndent(persisted, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}

	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "state-*.json.tmp")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpName := tmp.Name()

	fileClosed := false
	cleanup := func() {
		if !fileClosed {
			if closeErr := tmp.Close(); closeErr != nil && err == nil {
				err = fmt.Errorf("close temp file: %w", closeErr)
			}
		}
		if err != nil {
			if removeErr := os.Remove(tmpName); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				err = fmt.Errorf("%w (cleanup failed: %w)", err, removeErr)
			}
		}
	}
	defer cleanup()

	if _, err = tmp.Write(data); err != nil {
		return fmt.Errorf("write temp file: %w", err)
	}
	if err = tmp.Sync(); err != nil {
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err = tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	fileClosed = true
	if err = os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("rename temp to state file: %w", err)
	}

	return nil
}

// LoadState reads the persisted state from disk.
// Returns nil, nil if the file does not exist.
func LoadState(path string) (*PersistedState, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read state file: %w", err)
	}

	var persisted PersistedState
	if err := json.Unmarshal(data, &persisted); err != nil {
		return nil, fmt.Errorf("unmarshal state file: %w", err)
	}

	return &persisted, nil
}
