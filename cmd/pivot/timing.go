package main

import (
	"sync"
	"time"

	"go.uber.org/zap"
)

// stopwatch times the phases of pivot run, so a slow one shows in the log
// and the summary at the end says where the time went.
type stopwatch struct {
	log   *zap.SugaredLogger
	now   func() time.Time
	start time.Time

	mu     sync.Mutex
	phases []phase
}

// phase is one timed step of pivot run.
type phase struct {
	name string
	took time.Duration
}

func newStopwatch(log *zap.SugaredLogger) *stopwatch {
	return &stopwatch{log: log, now: time.Now, start: time.Now()}
}

// time runs fn as the phase name, logging how long it took if it
// succeeds. Phases may run at once, from several goroutines.
func (s *stopwatch) time(name string, fn func() error) error {
	began := s.now()
	err := fn()
	if err == nil {
		s.since(name, began)
	}
	return err
}

// since records the phase name as having taken from began until now, and
// logs it.
func (s *stopwatch) since(name string, began time.Time) {
	took := s.now().Sub(began).Round(time.Millisecond)
	s.mu.Lock()
	s.phases = append(s.phases, phase{name: name, took: took})
	s.mu.Unlock()
	s.log.Infow("done", "phase", name, "took", took.String(), "elapsed", s.elapsed().String())
}

// elapsed is the time since pivot run started, to a tenth of a second.
func (s *stopwatch) elapsed() time.Duration {
	return s.now().Sub(s.start).Round(100 * time.Millisecond)
}

// summary logs every phase, in the order they finished, and the total.
func (s *stopwatch) summary() {
	s.mu.Lock()
	defer s.mu.Unlock()
	kv := make([]interface{}, 0, 2*len(s.phases)+2)
	for _, p := range s.phases {
		kv = append(kv, p.name, p.took.Round(100*time.Millisecond).String())
	}
	kv = append(kv, "total", s.elapsed().String())
	s.log.Infow("pivot run's phases", kv...)
}
