package daemon

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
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
