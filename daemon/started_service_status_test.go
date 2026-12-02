package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

func TestStatusSamplingSlowsAtIdleAndResumesOnTraffic(t *testing.T) {
	idleSamples := 0
	require.Equal(t, time.Second, statusSampleInterval(&idleSamples, false))
	require.Equal(t, time.Second, statusSampleInterval(&idleSamples, false))
	require.Equal(t, idleStatusInterval, statusSampleInterval(&idleSamples, false))
	require.Equal(t, idleStatusInterval, statusSampleInterval(&idleSamples, false))
	require.Equal(t, time.Second, statusSampleInterval(&idleSamples, true))
	require.Equal(t, time.Second, statusSampleInterval(&idleSamples, false))
	require.Equal(t, time.Second, statusSampleInterval(&idleSamples, true))
	require.Zero(t, idleSamples)
}

func TestAdaptiveStatusRateUsesElapsedTimeAndIgnoresCounterReset(t *testing.T) {
	require.EqualValues(t, 1000, statusBytesPerSecond(5000, 5*time.Second))
	require.EqualValues(t, 1000, statusBytesPerSecond(1500, 1500*time.Millisecond))
	require.Zero(t, statusBytesPerSecond(-1, time.Second))
	require.Zero(t, statusBytesPerSecond(1, 0))
}

func TestAdaptiveStatusPausesAndImmediatelyRebaselines(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	service := &StartedService{ctx: ctx}
	service.SetStatusSamplingPaused(true)
	adaptive := &statusTestStream{ctx: ctx, samples: make(chan *Status, 1)}
	legacy := &statusTestStream{ctx: ctx, samples: make(chan *Status, 1)}
	adaptiveResult := make(chan error, 1)
	go func() {
		adaptiveResult <- service.SubscribeStatus(&SubscribeStatusRequest{Interval: adaptiveStatusInterval}, adaptive)
	}()
	go func() {
		_ = service.SubscribeStatus(&SubscribeStatusRequest{}, legacy)
	}()

	// An ordinary client can still sample while Android's adaptive stream waits.
	select {
	case <-legacy.samples:
	case <-time.After(time.Second):
		t.Fatal("regular status stream blocked by adaptive pause")
	}
	select {
	case sample := <-adaptive.samples:
		t.Fatalf("adaptive stream sampled while paused: %v", sample)
	case <-time.After(25 * time.Millisecond):
	}

	service.SetStatusSamplingPaused(false)
	select {
	case baseline := <-adaptive.samples:
		require.Zero(t, baseline.Uplink)
		require.Zero(t, baseline.Downlink)
	case <-time.After(750 * time.Millisecond):
		t.Fatal("resuming adaptive status waited for a sampling tick")
	}
	service.SetStatusSamplingPaused(true)
	select {
	case sample := <-adaptive.samples:
		t.Fatalf("adaptive stream kept sampling after pause: %v", sample)
	case <-time.After(1100 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-adaptiveResult:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("cancelled adaptive status stream did not exit")
	}
}

type statusTestStream struct {
	grpc.ServerStreamingServer[Status]
	ctx     context.Context
	samples chan *Status
}

func (s *statusTestStream) Context() context.Context { return s.ctx }

func (s *statusTestStream) Send(sample *Status) error {
	select {
	case s.samples <- sample:
		return nil
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}
