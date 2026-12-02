package urltest

import (
	"context"
	"time"
)

// ProbeKey identifies interchangeable tests in one running core instance.
type ProbeKey struct {
	Tag, URL                       string
	Timeout                        time.Duration
	NetworkGeneration, Eligibility uint64
}

type ProbeMeasurement struct {
	Delay uint16
	Time  time.Time
	Err   error
}

type inFlightProbe struct {
	waiters     int
	context     context.Context
	cancel      context.CancelFunc
	stopTimeout func() bool
	done        chan struct{}
	measurement ProbeMeasurement
}

// Measure shares a running probe only. Each caller can leave independently;
// the last departing caller cancels a probe that no longer has a consumer.
func (s *HistoryStorage) Measure(ctx context.Context, key ProbeKey, probe func(context.Context) (uint16, error)) ProbeMeasurement {
	if err := ctx.Err(); err != nil {
		return ProbeMeasurement{Err: err}
	}
	if key.URL == "" {
		key.URL = defaultProbeURL
	}
	s.probeAccess.Lock()
	call := s.inFlight[key]
	if call == nil || call.context.Err() != nil {
		probeContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), key.Timeout)
		call = &inFlightProbe{context: probeContext, cancel: cancel, done: make(chan struct{})}
		if s.inFlight == nil {
			s.inFlight = make(map[ProbeKey]*inFlightProbe)
		}
		s.inFlight[key] = call
		call.stopTimeout = context.AfterFunc(probeContext, func() {
			s.finishProbe(key, call, 0, probeContext.Err())
		})
		go func() {
			delay, err := probe(probeContext)
			if err == nil {
				err = probeContext.Err()
			}
			s.finishProbe(key, call, delay, err)
		}()
	}
	call.waiters++
	s.probeAccess.Unlock()

	defer func() {
		s.probeAccess.Lock()
		call.waiters--
		if call.waiters == 0 && s.inFlight[key] == call {
			delete(s.inFlight, key)
			call.stopTimeout()
			call.cancel()
		}
		s.probeAccess.Unlock()
	}()
	select {
	case <-ctx.Done():
		return ProbeMeasurement{Err: ctx.Err()}
	case <-call.done:
		return call.measurement
	}
}

func (s *HistoryStorage) finishProbe(key ProbeKey, call *inFlightProbe, delay uint16, err error) {
	s.probeAccess.Lock()
	defer s.probeAccess.Unlock()
	select {
	case <-call.done:
		return
	default:
	}
	if s.inFlight[key] == call {
		delete(s.inFlight, key)
	}
	call.measurement = ProbeMeasurement{Delay: delay, Time: time.Now(), Err: err}
	close(call.done)
	call.stopTimeout()
	call.cancel()
}
