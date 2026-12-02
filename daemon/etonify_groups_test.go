package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/common/urltest"
	N "github.com/sagernet/sing/common/network"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/emptypb"
)

type snapshotTestManager struct {
	selectionTestManager
	ordered []adapter.Outbound
}

func (m snapshotTestManager) Outbounds() []adapter.Outbound { return m.ordered }
func (m snapshotTestManager) Default() adapter.Outbound     { return m.ordered[0] }

type snapshotTestGroup struct {
	selectionTestGroup
}

func (g snapshotTestGroup) Type() string { return "urltest" }

type snapshotTestLeaf struct {
	mockLeafOutbound
}

func (l snapshotTestLeaf) Type() string { return "socks" }

type snapshotTestStream struct {
	grpc.ServerStreamingServer[Groups]
	ctx    context.Context
	cancel context.CancelFunc
	groups *Groups
}

func (s *snapshotTestStream) Context() context.Context { return s.ctx }
func (s *snapshotTestStream) Send(value *Groups) error {
	s.groups = value
	s.cancel()
	return nil
}

func TestGroupSubscriptionsKeepCompactSnapshotsOptIn(t *testing.T) {
	active := snapshotTestLeaf{mockLeafOutbound{tag: "active"}}
	backup := snapshotTestLeaf{mockLeafOutbound{tag: "backup"}}
	provider := &snapshotTestGroup{selectionTestGroup{
		tag: "provider", children: []string{"active", "backup"},
		selected: map[string]adapter.Outbound{N.NetworkTCP: active},
	}}
	selector := &snapshotTestGroup{selectionTestGroup{
		tag: "select", children: []string{"provider", "backup"},
		selected: map[string]adapter.Outbound{N.NetworkTCP: provider},
	}}
	other := &snapshotTestGroup{selectionTestGroup{
		tag: "other", children: []string{"backup"},
		selected: map[string]adapter.Outbound{N.NetworkTCP: backup},
	}}
	manager := snapshotTestManager{
		selectionTestManager: selectionTestManager{outbounds: map[string]adapter.Outbound{
			"select": selector, "provider": provider, "other": other, "active": active, "backup": backup,
		}},
		ordered: []adapter.Outbound{selector, provider, other, active, backup},
	}
	history := urltest.NewHistoryStorage()
	history.StoreURLTestHistory("active", &adapter.URLTestHistory{Time: time.Now(), Delay: 42})
	s := NewStartedService(ServiceOptions{Context: context.Background()})
	t.Cleanup(func() {
		s.instance = nil
		s.Close()
	})
	s.instance = &Instance{outboundManager: manager, urlTestHistoryStorage: history}
	s.serviceStatus = &ServiceStatus{Status: ServiceStatus_STARTED}
	for _, compact := range []bool{false, true, false} {
		ctx, cancel := context.WithCancel(context.Background())
		if compact {
			ctx = metadata.NewIncomingContext(ctx, metadata.Pairs(GroupSnapshotModeHeader, "compact"))
		}
		stream := &snapshotTestStream{ctx: ctx, cancel: cancel}
		require.ErrorIs(t, s.SubscribeGroups(&emptypb.Empty{}, stream), context.Canceled)
		groups := stream.groups.Group
		require.Equal(t, "provider", groups[0].Selected)
		require.Equal(t, "active", groups[1].Selected)
		require.EqualValues(t, 42, groups[1].Items[0].UrlTestDelay)
		if compact {
			require.Len(t, groups, 2)
			require.Empty(t, groups[0].Items)
			require.Len(t, groups[1].Items, 1)
		} else {
			require.Len(t, groups, 3)
			require.Len(t, groups[0].Items, 2)
			require.Same(t, groups[0].Items[1], groups[1].Items[1])
		}
	}
}

func TestManagedGroupStreamCanSubscribeWhileCoreIsReloading(t *testing.T) {
	s := NewStartedService(ServiceOptions{Context: context.Background()})
	t.Cleanup(s.Close)
	s.serviceStatus = &ServiceStatus{Status: ServiceStatus_STOPPING}
	for _, mode := range []string{"full", "compact"} {
		ctx, cancel := context.WithCancel(context.Background())
		ctx = metadata.NewIncomingContext(ctx, metadata.Pairs(GroupSnapshotModeHeader, mode))
		stream := &snapshotTestStream{ctx: ctx, cancel: cancel}
		require.ErrorIs(t, s.SubscribeGroups(&emptypb.Empty{}, stream), context.Canceled)
		require.NotNil(t, stream.groups)
		require.Empty(t, stream.groups.Group)
	}
}
