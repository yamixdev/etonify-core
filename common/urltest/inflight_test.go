package urltest

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestMeasureSharesEquivalentProbeWithIndependentCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		history := NewHistoryStorage()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		key := ProbeKey{Tag: "server", Timeout: time.Second}
		release := make(chan struct{})
		var calls atomic.Int32
		probe := func(ctx context.Context) (uint16, error) {
			calls.Add(1)
			select {
			case <-release:
				return 42, nil
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		}
		first, second, third := make(chan ProbeMeasurement, 1), make(chan ProbeMeasurement, 1), make(chan ProbeMeasurement, 1)
		go func() { first <- history.Measure(ctx, key, probe) }()
		synctest.Wait()
		explicit := key
		explicit.URL = defaultProbeURL
		go func() { second <- history.Measure(t.Context(), explicit, probe) }()
		go func() { third <- history.Measure(t.Context(), key, probe) }()
		synctest.Wait()
		cancel()
		if got := <-first; !errors.Is(got.Err, context.Canceled) {
			t.Fatalf("cancelled caller got %+v", got)
		}
		close(release)
		got, alsoGot := <-second, <-third
		if calls.Load() != 1 || got.Err != nil || got.Delay != 42 || got.Time.IsZero() || got != alsoGot {
			t.Fatalf("shared probe made %d calls and returned %+v and %+v", calls.Load(), got, alsoGot)
		}
	})
}

func TestMeasureKeepsDifferentProbeParametersSeparate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		history := NewHistoryStorage()
		keys := []ProbeKey{
			{Tag: "server", Timeout: time.Second},
			{Tag: "server", Timeout: time.Second, URL: "https://probe.test/"},
			{Tag: "server", Timeout: 2 * time.Second},
			{Tag: "server", Timeout: time.Second, NetworkGeneration: 1},
			{Tag: "server", Timeout: time.Second, Eligibility: 1},
		}
		release := make(chan struct{})
		results := make(chan ProbeMeasurement, len(keys))
		for i, key := range keys {
			go func() {
				results <- history.Measure(t.Context(), key, func(context.Context) (uint16, error) {
					<-release
					return uint16(i + 1), nil
				})
			}()
		}
		synctest.Wait()
		close(release)
		delays := make(map[uint16]bool)
		for range keys {
			result := <-results
			if result.Err != nil || delays[result.Delay] {
				t.Fatalf("got duplicate or failed measurement: %+v", result)
			}
			delays[result.Delay] = true
		}
	})
}

func TestMeasureKeepsTimeoutBoundedAndDoesNotCacheIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		history := NewHistoryStorage()
		key := ProbeKey{Tag: "server", Timeout: time.Second}
		release := make(chan struct{})
		defer close(release)
		probe := func(context.Context) (uint16, error) {
			// A stalled dialer may ignore its context.
			<-release
			return 0, nil
		}
		results := make(chan ProbeMeasurement, 2)
		for range 2 {
			go func() { results <- history.Measure(t.Context(), key, probe) }()
		}
		synctest.Wait()
		first, second := <-results, <-results
		if !errors.Is(first.Err, context.DeadlineExceeded) || first != second {
			t.Fatalf("shared timeout returned %+v and %+v", first, second)
		}
		retry := history.Measure(t.Context(), key, func(context.Context) (uint16, error) {
			return 12, nil
		})
		if retry.Delay != 12 || retry.Err != nil {
			t.Fatalf("retry reused a completed probe: %+v", retry)
		}
	})
}
