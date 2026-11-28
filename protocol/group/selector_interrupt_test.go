package group

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/common/interrupt"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"
)

type selectorInterruptOutbound struct {
	adapter.Outbound
	tag  string
	held net.Conn
	dial func() (net.Conn, error)
}

func (o *selectorInterruptOutbound) Type() string           { return C.TypeDirect }
func (o *selectorInterruptOutbound) Tag() string            { return o.tag }
func (o *selectorInterruptOutbound) Network() []string      { return []string{N.NetworkTCP, N.NetworkUDP} }
func (o *selectorInterruptOutbound) Dependencies() []string { return nil }
func (o *selectorInterruptOutbound) DialContext(context.Context, string, M.Socksaddr) (net.Conn, error) {
	return o.dial()
}
func (o *selectorInterruptOutbound) NewConnection(_ context.Context, conn net.Conn, _ adapter.InboundContext, _ N.CloseHandlerFunc) {
	o.held = conn
}

type selectorInterruptManager struct {
	adapter.OutboundManager
	items map[string]adapter.Outbound
}

func (m *selectorInterruptManager) Outbound(tag string) (adapter.Outbound, bool) {
	item, loaded := m.items[tag]
	return item, loaded
}

func (m *selectorInterruptManager) Outbounds() []adapter.Outbound {
	result := make([]adapter.Outbound, 0, len(m.items))
	for _, item := range m.items {
		result = append(result, item)
	}
	return result
}

func (m *selectorInterruptManager) Default() adapter.Outbound { return nil }

func newInterruptTestSelector(t *testing.T, ctx context.Context, first, second *selectorInterruptOutbound) *Selector {
	t.Helper()
	manager := &selectorInterruptManager{items: map[string]adapter.Outbound{
		"first":  first,
		"second": second,
	}}
	ctx = service.ContextWith[adapter.OutboundManager](ctx, manager)
	selector := &Selector{
		Adapter:                      outbound.NewAdapter(C.TypeSelector, "selector", nil, []string{"first", "second"}),
		ctx:                          ctx,
		outbound:                     manager,
		logger:                       logger.NOP(),
		tags:                         []string{"first", "second"},
		defaultTag:                   "first",
		outbounds:                    manager.items,
		interruptGroup:               interrupt.NewGroup(),
		interruptExternalConnections: true,
	}
	scope := adapter.NewScope(ctx, log.NewNOPFactory().Logger())
	t.Cleanup(func() { _ = scope.Close() })
	if err := selector.Start(adapter.StartStateStart, scope); err != nil {
		t.Fatal(err)
	}
	return selector
}

func TestSelectorInterruptsInboundHandlerConnection(t *testing.T) {
	first := &selectorInterruptOutbound{tag: "first"}
	second := &selectorInterruptOutbound{tag: "second"}
	selector := newInterruptTestSelector(t, context.Background(), first, second)

	client, server := net.Pipe()
	defer client.Close()
	// Router registers the inbound connection with every group in the chain
	// before dispatching directly to the selected leaf handler in alpha.10.
	detach := selector.AttachConnection(server)
	defer detach()
	selector.Selected(N.NetworkTCP).(adapter.ConnectionHandler).NewConnection(context.Background(), server, adapter.InboundContext{
		Network:     N.NetworkTCP,
		Destination: M.ParseSocksaddr("example.com:443"),
	}, func(error) {})
	if first.held == nil {
		t.Fatal("selected handler did not receive the inbound connection")
	}
	if !selector.SelectOutbound("second") {
		t.Fatal("failed to select the second outbound")
	}

	_ = client.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := client.Read(make([]byte, 1)); err == nil {
		t.Fatal("inbound connection remained open after selector switch")
	} else if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
		t.Fatal("selector switch did not interrupt the inbound connection")
	}
}

type selectorTestCache struct {
	adapter.CacheFile
	onStore func()
}

func (*selectorTestCache) LoadSelected(string) string { return "" }

func (c *selectorTestCache) StoreSelected(string, string) error {
	c.onStore()
	return nil
}

func TestSelectorClosesOldConnectionsBeforeSavingAndKeepsNewOnes(t *testing.T) {
	cache := &selectorTestCache{}
	ctx := service.ContextWith[adapter.CacheFile](context.Background(), cache)
	first := &selectorInterruptOutbound{tag: "first"}
	second := &selectorInterruptOutbound{tag: "second"}
	selector := newInterruptTestSelector(t, ctx, first, second)
	oldClient, oldServer := net.Pipe()
	defer oldClient.Close()
	defer oldServer.Close()
	detachOld := selector.AttachConnection(oldServer)
	defer detachOld()
	newClient, newServer := net.Pipe()
	defer newClient.Close()
	defer newServer.Close()
	var detachNew func()
	cache.onStore = func() {
		if err := oldServer.SetReadDeadline(time.Time{}); err == nil {
			t.Fatalf("old connection still open when saving: %v", err)
		}
		if selector.Selected(N.NetworkTCP) != second {
			t.Fatal("new selection not published before saving")
		}
		detachNew = selector.AttachConnection(newServer)
	}
	if !selector.SelectOutbound("second") {
		t.Fatal("failed to select the second outbound")
	}
	defer detachNew()
	if err := newServer.SetReadDeadline(time.Time{}); err != nil {
		t.Fatalf("new connection closed by switch: %v", err)
	}
}

func TestSelectorClosesLateDialAcrossTwoSwitches(t *testing.T) {
	first := &selectorInterruptOutbound{tag: "first"}
	second := &selectorInterruptOutbound{tag: "second"}
	selector := newInterruptTestSelector(t, context.Background(), first, second)
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	first.dial = func() (net.Conn, error) {
		if !selector.SelectOutbound("second") || !selector.SelectOutbound("first") {
			t.Fatal("failed to switch outbounds")
		}
		return server, nil
	}
	conn, err := selector.DialContext(context.Background(), N.NetworkTCP, M.Socksaddr{})
	if conn != nil || !errors.Is(err, net.ErrClosed) {
		t.Fatalf("late dial returned connection %v and error %v", conn, err)
	}
	if err = server.SetReadDeadline(time.Time{}); err == nil {
		t.Fatal("late dial was not closed")
	}
}
