package policy

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRejectionTrackerCapAndDrain(t *testing.T) {
	tracker := NewRejectionTracker(2)
	now := time.Now().UTC()

	tracker.Record(RejectedPull{Image: "a/img:1", Timestamp: now})
	tracker.Record(RejectedPull{Image: "b/img:2", Timestamp: now})
	tracker.Record(RejectedPull{Image: "c/img:3", Timestamp: now})

	got := tracker.Drain()
	require.Len(t, got, 2)
	require.Equal(t, "b/img:2", got[0].Image)
	require.Equal(t, "c/img:3", got[1].Image)
	require.Nil(t, tracker.Drain())
}
