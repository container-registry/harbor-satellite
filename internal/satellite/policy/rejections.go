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

type RejectionTracker struct {
	mu      sync.Mutex
	maxSize int
	entries []RejectedPull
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

	if len(t.entries) >= t.maxSize {
		copy(t.entries, t.entries[1:])
		t.entries[len(t.entries)-1] = entry
		return
	}
	t.entries = append(t.entries, entry)
}

func (t *RejectionTracker) Drain() []RejectedPull {
	t.mu.Lock()
	defer t.mu.Unlock()

	if len(t.entries) == 0 {
		return nil
	}
	out := t.entries
	t.entries = nil
	return out
}
