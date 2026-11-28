package tun

import (
	"context"
	"strings"
	"testing"

	"github.com/sagernet/sing-box/option"
	tun "github.com/sagernet/sing-tun"
)

func TestRejectUnavailableGVisorStacks(t *testing.T) {
	if tun.WithGVisor {
		t.Skip("gVisor stacks are available in this build")
	}
	for _, stack := range []string{"gvisor", "mixed"} {
		t.Run(stack, func(t *testing.T) {
			_, err := NewInbound(context.Background(), nil, nil, "tun", option.TunInboundOptions{Stack: stack})
			if err == nil || !strings.Contains(err.Error(), "requires the `with_gvisor` build tag") {
				t.Fatalf("expected an unavailable-stack error, got %v", err)
			}
		})
	}
}

func TestShouldBindTunForwarderToInterface(t *testing.T) {
	tests := []struct {
		name                 string
		isDarwin             bool
		isAndroid            bool
		hasPlatformInterface bool
		expected             bool
	}{
		{
			name:     "darwin",
			isDarwin: true,
			expected: true,
		},
		{
			name:                 "android libbox",
			isAndroid:            true,
			hasPlatformInterface: true,
			expected:             true,
		},
		{
			name:      "android command line",
			isAndroid: true,
			expected:  false,
		},
		{
			name:                 "other platform interface",
			hasPlatformInterface: true,
			expected:             false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			actual := shouldBindTunForwarderToInterface(
				test.isDarwin,
				test.isAndroid,
				test.hasPlatformInterface,
			)
			if actual != test.expected {
				t.Fatalf("expected %v, got %v", test.expected, actual)
			}
		})
	}
}
