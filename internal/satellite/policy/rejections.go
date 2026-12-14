package policy

import (
	"sync"
	"time"
)

const defaultMaxRejectedPulls = 256

type RejectedPull struct {
	Image          string    `json:"image"`
	Reason         string    `json:"reason"`
	MatchedPattern string    `json:"matched_pattern,omitempty"`
	ClientIP       string    `json:"client_ip,omitempty"`
	UserAgent      string    `json:"user_agent,omitempty"`
	Timestamp      time.Time `json:"timestamp"`
}

type trackedRejection struct {
	id    uint64
	entry RejectedPull
}

type RejectionTracker struct {
	mu      sync.Mutex
	maxSize int
	nextID  uint64
	entries []trackedRejection
}

func NewRejectionTracker(maxSize int) *RejectionTracker {
	if maxSize <= 0 {
		maxSize = defaultMaxRejectedPulls
	}
	return &RejectionTracker{maxSize: maxSize}
}

func (t *RejectionTracker) Record(entry RejectedPull) {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.nextID++
	item := trackedRejection{id: t.nextID, entry: entry}
	if len(t.entries) >= t.maxSize {
		copy(t.entries, t.entries[1:])
		t.entries[len(t.entries)-1] = item
		return
	}
	t.entries = append(t.entries, item)
}

func (t *RejectionTracker) Snapshot() ([]RejectedPull, uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if len(t.entries) == 0 {
		return nil, 0
	}
	out := make([]RejectedPull, len(t.entries))
	for i, item := range t.entries {
		out[i] = item.entry
	}
	return out, t.entries[len(t.entries)-1].id
}

func (t *RejectionTracker) Ack(upToID uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()

	idx := 0
	for idx < len(t.entries) && t.entries[idx].id <= upToID {
		idx++
	}
	if idx == 0 {
		return
	}
	if idx == len(t.entries) {
		clear(t.entries)
		t.entries = nil
		return
	}

	remaining := copy(t.entries, t.entries[idx:])
	clear(t.entries[remaining:])
	t.entries = t.entries[:remaining]
}
