package events

import (
	"context"
	"errors"
	"sync"

	"github.com/container-registry/harbor-satellite/internal/satellite/scheduler"
	"github.com/rs/zerolog"
)

type EventScheduler struct {
	mu  sync.Mutex
	log *zerolog.Logger

	eventMap map[string]*scheduler.Scheduler
}

func NewEventScheduler(log *zerolog.Logger) *EventScheduler {
	return &EventScheduler{
		log:      log,
		eventMap: make(map[string]*scheduler.Scheduler),
	}
}

func (s *EventScheduler) Register(ctx context.Context, sched *scheduler.Scheduler) {
	if sched == nil {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.log.Info().Msgf("registered event: %s", sched.Name())
	s.eventMap[sched.Name()] = sched

	sched.Start(ctx)
}

func (s *EventScheduler) SendEvent(event string) {
	s.mu.Lock()
	sched, ok := s.eventMap[event]
	s.mu.Unlock()
	if !ok {
		return
	}

	sched.Trigger()
}

// Stop gracefully stops all registered event schedulers.
func (s *EventScheduler) Stop(ctx context.Context) error {
	s.mu.Lock()
	schedulers := make([]*scheduler.Scheduler, 0, len(s.eventMap))
	for _, sched := range s.eventMap {
		schedulers = append(schedulers, sched)
	}
	s.mu.Unlock()

	var errs []error
	for _, sched := range schedulers {
		if err := sched.Stop(ctx); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}
