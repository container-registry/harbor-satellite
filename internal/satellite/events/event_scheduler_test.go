package events

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/container-registry/harbor-satellite/internal/satellite/scheduler"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

type mockEventProcess struct {
	name      string
	running   atomic.Bool
	execCount atomic.Int32
	executed  chan struct{}
}

func (m *mockEventProcess) Name() string     { return m.name }
func (m *mockEventProcess) IsRunning() bool  { return m.running.Load() }
func (m *mockEventProcess) IsComplete() bool { return false }

func (m *mockEventProcess) Execute(_ context.Context) error {
	m.running.Store(true)
	defer m.running.Store(false)
	m.execCount.Add(1)
	if m.executed != nil {
		select {
		case m.executed <- struct{}{}:
		default:
		}
	}
	return nil
}

func TestNewEventScheduler(t *testing.T) {
	log := zerolog.Nop()

	s := NewEventScheduler(&log)

	if s == nil {
		t.Fatal("expected non-nil EventScheduler")
	}
	if s.log != &log {
		t.Error("expected log to be set to the provided logger")
	}
	if s.eventMap == nil {
		t.Error("expected eventMap to be initialized")
	}
	if len(s.eventMap) != 0 {
		t.Errorf("expected eventMap to start empty, got %d entries", len(s.eventMap))
	}
}

func TestEventScheduler_RegisterSendEventAndStop(t *testing.T) {
	log := zerolog.Nop()
	es := NewEventScheduler(&log)

	proc := &mockEventProcess{
		name:     "refresh_credentials",
		executed: make(chan struct{}, 2),
	}
	sched, err := scheduler.NewScheduler(proc, &log)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	es.Register(ctx, nil)
	es.Register(ctx, sched)

	select {
	case <-proc.executed:
		t.Fatal("event process executed on Register before SendEvent")
	case <-time.After(80 * time.Millisecond):
	}
	require.Equal(t, int32(0), proc.execCount.Load())

	es.SendEvent("unknown_event")
	es.SendEvent("refresh_credentials")

	select {
	case <-proc.executed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SendEvent to trigger execution")
	}
	require.Equal(t, int32(1), proc.execCount.Load())

	cancel()
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer stopCancel()
	require.NoError(t, es.Stop(stopCtx))

	// SendEvent after Stop must not block or execute.
	es.SendEvent("refresh_credentials")
	require.Equal(t, int32(1), proc.execCount.Load())
}

func TestEventScheduler_ConcurrentRegisterAndSendEvent(t *testing.T) {
	log := zerolog.Nop()
	es := NewEventScheduler(&log)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	proc := &mockEventProcess{name: "concurrent_event"}
	sched, err := scheduler.NewScheduler(proc, &log)
	require.NoError(t, err)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		es.Register(ctx, sched)
	}()
	go func() {
		defer wg.Done()
		for range 20 {
			es.SendEvent("concurrent_event")
		}
	}()
	wg.Wait()

	cancel()
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer stopCancel()
	require.NoError(t, es.Stop(stopCtx))
}
