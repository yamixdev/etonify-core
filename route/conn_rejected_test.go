package route

import (
	"context"
	"fmt"
	"net"
	"syscall"
	"testing"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing-box/protocol/block"
	R "github.com/sagernet/sing-box/route/rule"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/stretchr/testify/require"
)

type rejectTestPacketConn struct {
	N.PacketConn
	routeTestCloser
}

func (c *rejectTestPacketConn) Close() error { return c.routeTestCloser.Close() }

type rejectTestLogger struct {
	logger.ContextLogger
	errors int
	debug  []string
}

func (l *rejectTestLogger) ErrorContext(context.Context, ...any) { l.errors++ }

func (l *rejectTestLogger) DebugContext(_ context.Context, args ...any) {
	l.debug = append(l.debug, fmt.Sprint(args...))
}

type rejectTestProfile struct{ routeTestOutbound }

func (*rejectTestProfile) Type() string { return "profile" }

type rejectedSocketDialer struct{ N.Dialer }

func (rejectedSocketDialer) ListenPacket(context.Context, M.Socksaddr) (net.PacketConn, error) {
	return nil, syscall.EPERM
}

func TestPacketConnectionDistinguishesOutboundBlockFromSocketFailure(t *testing.T) {
	ctx := t.Context()
	nopLogger := log.NewNOPFactory().NewLogger("test")
	for _, test := range []struct {
		name     string
		rejected bool
	}{
		{name: "routing policy", rejected: true},
		{name: "socket permission failure"},
	} {
		t.Run(test.name, func(t *testing.T) {
			leaf := &rejectTestProfile{routeTestOutbound{tag: "provider"}}
			group := &routeTestGroup{routeTestOutbound: &routeTestOutbound{tag: "auto"}, udp: leaf}
			capture := &rejectTestLogger{ContextLogger: nopLogger}
			var dialer N.Dialer = rejectedSocketDialer{}
			if test.rejected {
				blocked, err := block.New(ctx, nil, capture, "policy", option.StubOptions{})
				require.NoError(t, err)
				dialer = blocked
			}
			conn := &rejectTestPacketConn{}
			var closedWith error
			NewConnectionManager(ctx, capture).NewPacketConnection(ctx, dialer, conn, adapter.InboundContext{
				Destination:   M.ParseSocksaddr("example.test:443"),
				OutboundChain: []adapter.Outbound{group, leaf},
			}, func(err error) {
				closedWith = err
			})
			require.Equal(t, 1, conn.closed)
			require.ErrorIs(t, closedWith, syscall.EPERM)
			require.Equal(t, test.rejected, R.IsRejected(closedWith))
			if test.rejected {
				require.Zero(t, capture.errors)
				require.Empty(t, group.failed)
				require.Equal(t, []string{"routing policy blocked udp via outbound/profile[provider], rule target block[policy]"}, capture.debug)
			} else {
				require.Equal(t, 1, capture.errors)
				require.Equal(t, []string{"udp:provider"}, group.failed)
				require.Empty(t, capture.debug)
			}
		})
	}
}
