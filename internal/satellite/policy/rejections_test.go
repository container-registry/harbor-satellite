package policy

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRejectionTrackerCapAndAck(t *testing.T) {
	tracker := NewRejectionTracker(2)
	now := time.Now().UTC()

	tracker.Record(RejectedPull{Image: "a/img:1", Timestamp: now})
	tracker.Record(RejectedPull{Image: "b/img:2", Timestamp: now})
	tracker.Record(RejectedPull{Image: "c/img:3", Timestamp: now})

	got, upTo := tracker.Snapshot()
	require.Len(t, got, 2)
	require.Equal(t, "b/img:2", got[0].Image)
	require.Equal(t, "c/img:3", got[1].Image)

	// New arrival before Ack must survive when Ack clears upTo.
	tracker.Record(RejectedPull{Image: "d/img:4", Timestamp: now})
	tracker.Ack(upTo)

	remaining, nextUpTo := tracker.Snapshot()
	require.Len(t, remaining, 1)
	require.Equal(t, "d/img:4", remaining[0].Image)

	tracker.Ack(nextUpTo)
	empty, _ := tracker.Snapshot()
	require.Nil(t, empty)
}

func TestRejectionTrackerAckReleasesBackingArray(t *testing.T) {
	tracker := NewRejectionTracker(4)
	tracker.Record(RejectedPull{Image: "a/img:1", UserAgent: "agent-1"})
	tracker.Record(RejectedPull{Image: "b/img:2", UserAgent: "agent-2"})
	_, firstUpTo := tracker.Snapshot()

	tracker.Record(RejectedPull{Image: "c/img:3", UserAgent: "agent-3"})
	tracker.Ack(firstUpTo)

	// Tail slots beyond len must be zeroed so GC can reclaim strings.
	full := tracker.entries[:cap(tracker.entries)]
	for i := len(tracker.entries); i < len(full); i++ {
		require.Zero(t, full[i])
	}

	// Full ack must release the backing array entirely.
	_, allUpTo := tracker.Snapshot()
	tracker.Ack(allUpTo)
	require.Nil(t, tracker.entries)
}
