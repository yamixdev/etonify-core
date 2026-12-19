package group

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/common/urltest"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/json"
	"github.com/sagernet/sing/common/json/badoption"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"
	"github.com/sagernet/sing/service/pause"
	"github.com/stretchr/testify/require"
)

type profileTestOutbound struct {
	adapter.Outbound
	tag      string
	networks []string
}

func (o *profileTestOutbound) Tag() string       { return o.tag }
func (o *profileTestOutbound) Network() []string { return o.networks }
func (o *profileTestOutbound) DialContext(context.Context, string, M.Socksaddr) (net.Conn, error) {
	return nil, errors.New(o.tag)
}
func (o *profileTestOutbound) ListenPacket(context.Context, M.Socksaddr) (net.PacketConn, error) {
	return nil, errors.New(o.tag)
}

type profileTestManager struct {
	adapter.OutboundManager
	nodes map[string]adapter.Outbound
}

func (m *profileTestManager) Outbound(tag string) (adapter.Outbound, bool) {
	node, ok := m.nodes[tag]
	return node, ok
}

func profileTestContext(nodes ...adapter.Outbound) (context.Context, *urltest.HistoryStorage) {
	manager := &profileTestManager{nodes: make(map[string]adapter.Outbound)}
	for _, node := range nodes {
		manager.nodes[node.Tag()] = node
	}
	ctx := service.ContextWith[adapter.OutboundManager](pause.WithDefaultManager(context.Background()), manager)
	history := urltest.NewHistoryStorage()
	history.SetExternallyManaged(true)
	return service.ContextWithPtr(ctx, history), history
}

func recordProfileProbe(t *testing.T, balancer *ProfileBalancer, tag string, result adapter.URLTestHistory) {
	t.Helper()
	history := balancer.history
	revision, _ := history.Eligibility()
	require.True(t, balancer.probe.StoreForEligibility(history.Generation(), revision, tag, &result))
}

func TestProfileDispatchesOrderedRulesWithFlowMetadata(t *testing.T) {
	fallback := &profileTestOutbound{tag: "default", networks: []string{N.NetworkTCP, N.NetworkUDP}}
	tcp := &profileTestOutbound{tag: "tcp", networks: []string{N.NetworkTCP}}
	udp := &profileTestOutbound{tag: "udp", networks: []string{N.NetworkUDP}}
	ctx, _ := profileTestContext(fallback, tcp, udp)
	var options option.ProfileOutboundOptions
	require.NoError(t, json.UnmarshalContext(ctx, []byte(`{
		"default": "default",
		"rules": [
			{"network":"tcp","domain_suffix":"test.example","outbound":"tcp"},
			{"network":"udp","port":443,"outbound":"udp"}
		]
	}`), &options))
	node, err := NewProfile(ctx, nil, log.NewNOPFactory().Logger(), "provider", options)
	require.NoError(t, err)
	profile := node.(*Profile)
	require.NoError(t, profile.Start(adapter.StartStateStart, nil))
	require.ElementsMatch(t, []string{"default", "tcp", "udp"}, profile.All())
	_, err = profile.DialContext(ctx, N.NetworkTCP, M.ParseSocksaddr("a.test.example:443"))
	require.EqualError(t, err, "tcp")
	_, err = profile.ListenPacket(ctx, M.ParseSocksaddr("a.test.example:443"))
	require.EqualError(t, err, "udp")
	_, err = profile.ListenPacket(ctx, M.ParseSocksaddr("a.test.example:53"))
	require.EqualError(t, err, "default")
	resolvedContext := adapter.WithContext(ctx, &adapter.InboundContext{
		Destination: M.ParseSocksaddr("a.test.example:443"),
	})
	_, err = profile.DialContext(resolvedContext, N.NetworkTCP, M.ParseSocksaddr("192.0.2.1:443"))
	require.EqualError(t, err, "tcp")
}

func TestProfileBalancerWaitsForFailuresAndRecoversAcrossHandover(t *testing.T) {
	tcp := &profileTestOutbound{tag: "a", networks: []string{N.NetworkTCP}}
	both := &profileTestOutbound{tag: "b", networks: []string{N.NetworkTCP, N.NetworkUDP}}
	fallback := &profileTestOutbound{tag: "fallback", networks: []string{N.NetworkTCP, N.NetworkUDP}}
	ctx, history := profileTestContext(tcp, both, fallback)
	node, err := NewProfileBalancer(ctx, nil, log.NewNOPFactory().Logger(), "provider", option.ProfileBalancerOutboundOptions{
		Outbounds: []string{"a", "b"}, Fallback: "fallback", Strategy: "leastping",
	})
	require.NoError(t, err)
	balancer := node.(*ProfileBalancer)
	require.NoError(t, balancer.Start(adapter.StartStateStart, nil))
	t.Cleanup(func() { require.NoError(t, balancer.Close()) })
	require.Equal(t, tcp, balancer.Selected(N.NetworkTCP))
	require.Equal(t, both, balancer.Selected(N.NetworkUDP))
	recordProfileProbe(t, balancer, "a", adapter.URLTestHistory{Status: adapter.URLTestStatusUnavailable})
	require.Equal(t, both, balancer.Selected(N.NetworkTCP))
	recordProfileProbe(t, balancer, "b", adapter.URLTestHistory{Status: adapter.URLTestStatusUnavailable})
	require.Equal(t, fallback, balancer.Selected(N.NetworkTCP))
	require.Equal(t, fallback, balancer.Selected(N.NetworkUDP))
	recordProfileProbe(t, balancer, "a", adapter.URLTestHistory{Delay: 90})
	recordProfileProbe(t, balancer, "b", adapter.URLTestHistory{Delay: 20})
	require.Equal(t, both, balancer.Selected(N.NetworkTCP))
	history.SetExcludedTags([]string{"a", "b"})
	require.Nil(t, balancer.Selected(N.NetworkTCP))
	history.SetExcludedTags(nil)
	history.ResetNetwork()
	require.Equal(t, tcp, balancer.Selected(N.NetworkTCP))
}

func TestProfileBalancerUsesFallbackForAnUnsupportedTransport(t *testing.T) {
	primary := &profileTestOutbound{tag: "primary", networks: []string{N.NetworkTCP}}
	fallback := &profileTestOutbound{tag: "fallback", networks: []string{N.NetworkTCP, N.NetworkUDP}}
	ctx, history := profileTestContext(primary, fallback)
	node, err := NewProfileBalancer(ctx, nil, log.NewNOPFactory().Logger(), "provider", option.ProfileBalancerOutboundOptions{
		Outbounds: []string{"primary"}, Fallback: "fallback", Strategy: "leastping",
	})
	require.NoError(t, err)
	balancer := node.(*ProfileBalancer)
	require.NoError(t, balancer.Start(adapter.StartStateStart, nil))
	t.Cleanup(func() { require.NoError(t, balancer.Close()) })

	require.Equal(t, primary, balancer.Selected(N.NetworkTCP))
	require.Equal(t, fallback, balancer.Selected(N.NetworkUDP))

	history.SetExcludedTags([]string{"fallback"})
	require.Equal(t, primary, balancer.Selected(N.NetworkTCP))
	require.Nil(t, balancer.Selected(N.NetworkUDP))

	history.SetExcludedTags([]string{"primary"})
	require.Nil(t, balancer.Selected(N.NetworkTCP))
	require.Nil(t, balancer.Selected(N.NetworkUDP))
}

func TestProfileBalancerRoundRobinOnlyAdvancesOnDial(t *testing.T) {
	a := &profileTestOutbound{tag: "a", networks: []string{N.NetworkTCP}}
	b := &profileTestOutbound{tag: "b", networks: []string{N.NetworkTCP}}
	ctx, _ := profileTestContext(a, b)
	node, err := NewProfileBalancer(ctx, nil, log.NewNOPFactory().Logger(), "provider", option.ProfileBalancerOutboundOptions{
		Outbounds: []string{"a", "b"}, Strategy: "roundrobin",
	})
	require.NoError(t, err)
	balancer := node.(*ProfileBalancer)
	require.NoError(t, balancer.Start(adapter.StartStateStart, nil))
	balancer.scheduler.autonomous = false
	t.Cleanup(func() { require.NoError(t, balancer.Close()) })
	require.Equal(t, a, balancer.Selected(N.NetworkTCP))
	require.Equal(t, a, balancer.Selected(N.NetworkTCP))
	_, err = balancer.DialContext(ctx, N.NetworkTCP, M.Socksaddr{})
	require.EqualError(t, err, "a")
	require.Equal(t, a, balancer.Selected(N.NetworkTCP))
	_, err = balancer.DialContext(ctx, N.NetworkTCP, M.Socksaddr{})
	require.EqualError(t, err, "b")
	require.Equal(t, b, balancer.Selected(N.NetworkTCP))
}

func TestProfileBalancerLeastLoadFavorsStableNode(t *testing.T) {
	a := &profileTestOutbound{tag: "a", networks: []string{N.NetworkTCP}}
	b := &profileTestOutbound{tag: "b", networks: []string{N.NetworkTCP}}
	ctx, _ := profileTestContext(a, b)
	node, err := NewProfileBalancer(ctx, nil, log.NewNOPFactory().Logger(), "provider", option.ProfileBalancerOutboundOptions{
		Outbounds: []string{"a", "b"}, Strategy: "leastload", Sampling: 2,
	})
	require.NoError(t, err)
	balancer := node.(*ProfileBalancer)
	require.NoError(t, balancer.Start(adapter.StartStateStart, nil))
	t.Cleanup(func() { require.NoError(t, balancer.Close()) })
	at := time.Now()
	recordProfileProbe(t, balancer, "a", adapter.URLTestHistory{Time: at, Delay: 15})
	recordProfileProbe(t, balancer, "b", adapter.URLTestHistory{Time: at, Delay: 59})
	require.Equal(t, a, balancer.Selected(N.NetworkTCP))
	recordProfileProbe(t, balancer, "a", adapter.URLTestHistory{Time: at.Add(time.Second), Delay: 45})
	recordProfileProbe(t, balancer, "b", adapter.URLTestHistory{Time: at.Add(time.Second), Delay: 61})
	require.Equal(t, b, balancer.Selected(N.NetworkTCP))
}

func TestProfileBalancerLeastLoadRecordsProbesBetweenSelections(t *testing.T) {
	fast := &profileTestOutbound{tag: "fast", networks: []string{N.NetworkTCP, N.NetworkUDP}}
	stable := &profileTestOutbound{tag: "stable", networks: []string{N.NetworkTCP, N.NetworkUDP}}
	ctx, history := profileTestContext(fast, stable)
	node, err := NewProfileBalancer(ctx, nil, log.NewNOPFactory().Logger(), "provider", option.ProfileBalancerOutboundOptions{
		Outbounds: []string{"fast", "stable"}, Strategy: "leastload", Sampling: 2, Tolerance: 0.1,
	})
	require.NoError(t, err)
	balancer := node.(*ProfileBalancer)
	require.NoError(t, balancer.Start(adapter.StartStateStart, nil))
	t.Cleanup(func() { require.NoError(t, balancer.Close()) })

	at := time.Now()
	timeout := adapter.URLTestHistory{Time: at, Status: adapter.URLTestStatusUnavailable}
	success := adapter.URLTestHistory{Time: at.Add(time.Second), Delay: 30}
	recordProfileProbe(t, balancer, "fast", timeout)
	recordProfileProbe(t, balancer, "fast", success)
	eligibility := history.SelectionEligibility()
	balancer.RecordURLTestProfileProbe(eligibility.Generation, eligibility.Revision, "fast", &success)
	balancer.RecordURLTestProfileProbe(eligibility.Generation, eligibility.Revision, "fast", &timeout)
	recordProfileProbe(t, balancer, "stable", adapter.URLTestHistory{Time: at, Delay: 80})
	require.Same(t, stable, balancer.Selected(N.NetworkTCP))
	require.Same(t, stable, balancer.Selected(N.NetworkUDP))

	success.Time = at.Add(2 * time.Second)
	recordProfileProbe(t, balancer, "fast", success)
	require.Same(t, fast, balancer.Selected(N.NetworkTCP))

	recordProfileProbe(t, balancer, "fast", adapter.URLTestHistory{
		Time: at.Add(3 * time.Second), Status: adapter.URLTestStatusUnavailable,
	})
	require.Same(t, stable, balancer.Selected(N.NetworkTCP))
	history.ResetNetwork()
	success.Time = at.Add(4 * time.Second)
	recordProfileProbe(t, balancer, "fast", success)
	require.Same(t, fast, balancer.Selected(N.NetworkTCP))
}

func TestProfileBalancerLeastLoadUsesProviderCosts(t *testing.T) {
	fast := &profileTestOutbound{tag: "vless-1", networks: []string{N.NetworkTCP}}
	preferred := &profileTestOutbound{tag: "vless-2", networks: []string{N.NetworkTCP}}
	fallback := &profileTestOutbound{tag: "vless-3", networks: []string{N.NetworkTCP}}
	ctx, _ := profileTestContext(fast, preferred, fallback)
	runtime, err := NewProfileBalancer(ctx, nil, log.NewNOPFactory().Logger(), "provider", option.ProfileBalancerOutboundOptions{
		Outbounds: []string{fast.tag, preferred.tag},
		Strategy:  "leastload",
		Sampling:  1,
		Expected:  1,
		Fallback:  fallback.tag,
		SourceTags: map[string]string{
			fast.tag:      "cand-02-fast",
			preferred.tag: "cand-01-preferred",
		},
		Costs: []option.ProfileBalancerCost{
			{Match: "cand-02", Value: 100},
			{Match: `cand-01`, Regexp: true},
			{Match: "cand", Value: 400},
		},
	})
	require.NoError(t, err)
	balancer := runtime.(*ProfileBalancer)
	require.NoError(t, balancer.Start(adapter.StartStateStart, nil))
	t.Cleanup(func() { require.NoError(t, balancer.Close()) })
	require.Equal(t, fallback, balancer.Selected(N.NetworkTCP))
	at := time.Now()
	recordProfileProbe(t, balancer, fast.tag, adapter.URLTestHistory{Time: at, Delay: 10})
	recordProfileProbe(t, balancer, preferred.tag, adapter.URLTestHistory{Time: at, Delay: 45})
	require.Equal(t, preferred, balancer.Selected(N.NetworkTCP))
}

type profileTestCountedOutbound struct {
	*profileTestOutbound
	networkCalls int
}

func (o *profileTestCountedOutbound) Network() []string {
	o.networkCalls++
	return o.profileTestOutbound.Network()
}

func TestProfileBalancerLeastLoadCachedRanking(t *testing.T) {
	a := &profileTestCountedOutbound{profileTestOutbound: &profileTestOutbound{tag: "a", networks: []string{N.NetworkTCP}}}
	b := &profileTestOutbound{tag: "b", networks: []string{N.NetworkTCP, N.NetworkUDP}}
	c := &profileTestOutbound{tag: "c", networks: []string{N.NetworkTCP, N.NetworkUDP}}
	fallback := &profileTestOutbound{tag: "fallback", networks: []string{N.NetworkTCP, N.NetworkUDP}}
	ctx, history := profileTestContext(a, b, c, fallback)
	node, err := NewProfileBalancer(ctx, nil, log.NewNOPFactory().Logger(), "provider", option.ProfileBalancerOutboundOptions{
		Outbounds: []string{"a", "b", "c"}, Fallback: "fallback", Strategy: "leastload", Sampling: 1,
		Expected: 2, MaxRTT: badoption.Duration(80 * time.Millisecond),
	})
	require.NoError(t, err)
	balancer := node.(*ProfileBalancer)
	require.NoError(t, balancer.Start(adapter.StartStateStart, nil))
	balancer.scheduler.autonomous = false
	t.Cleanup(func() { require.NoError(t, balancer.Close()) })

	at := time.Now()
	recordProfileProbe(t, balancer, "a", adapter.URLTestHistory{Time: at, Delay: 10})
	recordProfileProbe(t, balancer, "b", adapter.URLTestHistory{Time: at, Delay: 20})
	recordProfileProbe(t, balancer, "c", adapter.URLTestHistory{Time: at, Delay: 80})
	require.Same(t, a, balancer.Selected(N.NetworkTCP))
	require.Same(t, b, balancer.Selected(N.NetworkUDP))
	require.Equal(t, []adapter.Outbound{a, b}, balancer.selectionTCP.pool)
	require.Equal(t, []adapter.Outbound{b}, balancer.selectionUDP.pool)

	checks := a.networkCalls
	history.StoreURLTestHistory("a", &adapter.URLTestHistory{Time: at.Add(time.Second), Delay: 100})
	recordProfileProbe(t, balancer, "a", adapter.URLTestHistory{Time: at, Delay: 10, Error: "irrelevant diagnostic"})
	for i := 0; i < 10; i++ {
		_, err := balancer.DialContext(ctx, N.NetworkTCP, M.Socksaddr{})
		require.Error(t, err)
		require.Contains(t, []string{"a", "b"}, err.Error())
		require.Same(t, a, balancer.Selected(N.NetworkTCP))
	}
	require.Equal(t, checks, a.networkCalls)

	previous := history.SelectionEligibility()
	balancer.RecordURLTestProfileProbe(previous.Generation, previous.Revision, "a", &adapter.URLTestHistory{
		Time: at.Add(time.Second), Status: adapter.URLTestStatusUnavailable,
	})
	require.Same(t, b, balancer.Selected(N.NetworkTCP))
	recordProfileProbe(t, balancer, "b", adapter.URLTestHistory{Time: at.Add(time.Second), Delay: 100})
	require.Same(t, fallback, balancer.Selected(N.NetworkTCP))
	require.Same(t, fallback, balancer.Selected(N.NetworkUDP))
	recordProfileProbe(t, balancer, "b", adapter.URLTestHistory{Time: at.Add(2 * time.Second), Delay: 30})
	require.Same(t, b, balancer.Selected(N.NetworkUDP))

	history.SetExcludedTags([]string{"a", "b", "c"})
	require.Nil(t, balancer.Selected(N.NetworkTCP))
	history.SetExcludedTags(nil)
	balancer.RecordURLTestProfileProbe(previous.Generation, previous.Revision, "a", &adapter.URLTestHistory{
		Time: at.Add(3 * time.Second), Delay: 1,
	})
	require.Same(t, b, balancer.Selected(N.NetworkTCP))
	history.ResetNetwork()
	require.Same(t, a, balancer.Selected(N.NetworkTCP))
	require.Nil(t, balancer.probe.LoadURLTestHistoryForGeneration("b", history.Generation()))
}

func TestProfileBalancerCachedSelectionTracksSelectorTransport(t *testing.T) {
	tcp := &profileTestOutbound{tag: "tcp", networks: []string{N.NetworkTCP}}
	udp := &profileTestOutbound{tag: "udp", networks: []string{N.NetworkUDP}}
	selectorCtx, _ := profileTestContext(tcp, udp)
	node, err := NewSelector(selectorCtx, nil, log.NewNOPFactory().Logger(), "selector", option.SelectorOutboundOptions{
		Outbounds: []string{"tcp", "udp"},
	})
	require.NoError(t, err)
	selector := node.(*Selector)
	require.NoError(t, selector.Start(adapter.StartStateStart, nil))
	fallback := &profileTestOutbound{tag: "fallback", networks: []string{N.NetworkTCP, N.NetworkUDP}}
	ctx, _ := profileTestContext(selector, fallback)
	node, err = NewProfileBalancer(ctx, nil, log.NewNOPFactory().Logger(), "provider", option.ProfileBalancerOutboundOptions{
		Outbounds: []string{"selector"}, Fallback: "fallback", Strategy: "leastload",
	})
	require.NoError(t, err)
	balancer := node.(*ProfileBalancer)
	require.NoError(t, balancer.Start(adapter.StartStateStart, nil))
	t.Cleanup(func() { require.NoError(t, balancer.Close()) })
	recordProfileProbe(t, balancer, "selector", adapter.URLTestHistory{Time: time.Now(), Delay: 10})
	require.Same(t, selector, balancer.Selected(N.NetworkTCP))
	require.Same(t, fallback, balancer.Selected(N.NetworkUDP))
	require.True(t, selector.SelectOutbound("udp"))
	require.Same(t, fallback, balancer.Selected(N.NetworkTCP))
	require.Same(t, selector, balancer.Selected(N.NetworkUDP))
}

func TestProfileBalancerProbeHistoryIsIndependentOfDiagnosticsAndOtherBalancers(t *testing.T) {
	a := &profileTestOutbound{tag: "a", networks: []string{N.NetworkTCP}}
	b := &profileTestOutbound{tag: "b", networks: []string{N.NetworkTCP}}
	ctx, history := profileTestContext(a, b)
	start := func(tag, link string) *ProfileBalancer {
		node, err := NewProfileBalancer(ctx, nil, log.NewNOPFactory().Logger(), tag, option.ProfileBalancerOutboundOptions{
			Outbounds: []string{"a", "b"}, Strategy: "leastping", URL: link,
		})
		require.NoError(t, err)
		balancer := node.(*ProfileBalancer)
		require.NoError(t, balancer.Start(adapter.StartStateStart, nil))
		t.Cleanup(func() { require.NoError(t, balancer.Close()) })
		return balancer
	}
	first := start("first", "https://first.example/")
	second := start("second", "https://second.example/")
	recordProfileProbe(t, first, "a", adapter.URLTestHistory{Delay: 20})
	recordProfileProbe(t, first, "b", adapter.URLTestHistory{Delay: 150})
	recordProfileProbe(t, second, "a", adapter.URLTestHistory{Delay: 150})
	recordProfileProbe(t, second, "b", adapter.URLTestHistory{Delay: 20})
	require.Equal(t, uint16(20), history.LoadCurrentURLTestHistory("b").Delay)
	history.StoreURLTestHistory("a", &adapter.URLTestHistory{Status: adapter.URLTestStatusUnavailable})
	history.StoreURLTestHistory("b", &adapter.URLTestHistory{Status: adapter.URLTestStatusUnavailable})
	require.Equal(t, a, first.Selected(N.NetworkTCP))
	require.Equal(t, b, second.Selected(N.NetworkTCP))
}

type profileTestProbeOutbound struct {
	*profileTestOutbound
	healthy atomic.Bool
}

func (o *profileTestProbeOutbound) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	if destination.Fqdn != "profile-probe.example" || !o.healthy.Load() {
		return o.profileTestOutbound.DialContext(ctx, network, destination)
	}
	client, server := net.Pipe()
	go func() {
		defer server.Close()
		if _, err := http.ReadRequest(bufio.NewReader(server)); err != nil {
			return
		}
		// A local pipe can otherwise report zero milliseconds.
		time.Sleep(2 * time.Millisecond)
		_, _ = io.WriteString(server, "HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n")
	}()
	return client, nil
}

func TestProfileBalancerProbesActiveFlowsWithOnlyAppManagedDiagnostics(t *testing.T) {
	active := &profileTestProbeOutbound{profileTestOutbound: &profileTestOutbound{tag: "active", networks: []string{N.NetworkTCP}}}
	fallback := &profileTestOutbound{tag: "fallback", networks: []string{N.NetworkTCP}}
	ctx, history := profileTestContext(active, fallback)
	node, err := NewProfileBalancer(ctx, nil, log.NewNOPFactory().Logger(), "provider", option.ProfileBalancerOutboundOptions{
		Outbounds: []string{"active"}, Fallback: "fallback", Strategy: "leastping", URL: "http://profile-probe.example/",
		Interval: badoption.Duration(20 * time.Millisecond),
	})
	require.NoError(t, err)
	balancer := node.(*ProfileBalancer)
	require.NoError(t, balancer.Start(adapter.StartStateStart, nil))
	t.Cleanup(func() { require.NoError(t, balancer.Close()) })
	require.Equal(t, active, balancer.Selected(N.NetworkTCP))
	require.Nil(t, history.LoadCurrentURLTestHistory("active"))
	_, _ = balancer.DialContext(ctx, N.NetworkTCP, M.ParseSocksaddr("destination.example:443"))
	require.Eventually(t, func() bool {
		return balancer.Selected(N.NetworkTCP) == fallback
	}, time.Second, 5*time.Millisecond)
	active.healthy.Store(true)
	require.Eventually(t, func() bool {
		return balancer.Selected(N.NetworkTCP) == active
	}, time.Second, 5*time.Millisecond)
	require.True(t, adapter.URLTestHistoryIsAvailable(history.LoadCurrentURLTestHistory("active")))
}

func TestProfileBalancerRestartsProbesAfterIdle(t *testing.T) {
	active := &profileTestProbeOutbound{profileTestOutbound: &profileTestOutbound{tag: "active", networks: []string{N.NetworkTCP}}}
	active.healthy.Store(true)
	fallback := &profileTestOutbound{tag: "fallback", networks: []string{N.NetworkTCP}}
	ctx, history := profileTestContext(active, fallback)
	node, err := NewProfileBalancer(ctx, nil, log.NewNOPFactory().Logger(), "provider", option.ProfileBalancerOutboundOptions{
		Outbounds: []string{"active"}, Fallback: "fallback", Strategy: "leastping", URL: "http://profile-probe.example/",
		Interval: badoption.Duration(20 * time.Millisecond),
	})
	require.NoError(t, err)
	balancer := node.(*ProfileBalancer)
	require.NoError(t, balancer.Start(adapter.StartStateStart, nil))
	t.Cleanup(func() { require.NoError(t, balancer.Close()) })
	scheduler := balancer.scheduler
	scheduler.idleTimeout = 60 * time.Millisecond
	destination := M.ParseSocksaddr("destination.example:443")
	_, _ = balancer.DialContext(ctx, N.NetworkTCP, destination)
	require.Eventually(t, func() bool {
		scheduler.access.Lock()
		defer scheduler.access.Unlock()
		return scheduler.ticker == nil && adapter.URLTestHistoryIsAvailable(history.LoadCurrentURLTestHistory("active"))
	}, time.Second, 5*time.Millisecond)

	active.healthy.Store(false)
	require.Equal(t, active, balancer.Selected(N.NetworkTCP))
	_, _ = balancer.DialContext(ctx, N.NetworkTCP, destination)
	require.Eventually(t, func() bool {
		return balancer.Selected(N.NetworkTCP) == fallback
	}, time.Second, 5*time.Millisecond)
}

func TestProfileProbeCadenceAndScreenSleep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		active := &profileTestOutbound{tag: "active", networks: []string{N.NetworkTCP}}
		ctx, history := profileTestContext(active)
		node, err := NewProfileBalancer(ctx, nil, log.NewNOPFactory().Logger(), "provider", option.ProfileBalancerOutboundOptions{
			Outbounds: []string{"active"}, Strategy: "leastping", Interval: badoption.Duration(45 * time.Second),
		})
		require.NoError(t, err)
		b := node.(*ProfileBalancer)
		require.NoError(t, b.Start(adapter.StartStateStart, nil))
		defer b.Close()
		last := func() time.Time {
			synctest.Wait()
			entry := history.LoadCurrentURLTestHistory("active")
			require.NotNil(t, entry)
			return entry.Time
		}
		b.targetFor(N.NetworkTCP)
		initial := last()
		// A result completed one second into the first 45-second interval.
		time.Sleep(time.Second)
		recordProfileProbe(t, b, "active", adapter.URLTestHistory{Time: time.Now(), Delay: 15})
		time.Sleep(44 * time.Second)
		second := last()
		require.True(t, second.After(initial.Add(time.Second)))
		b.SetScreenInteractive(false)
		for range 4 {
			time.Sleep(45 * time.Second)
			b.targetFor(N.NetworkTCP)
			require.Equal(t, second, last())
		}
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		b.checkAfterFailure(cancelled, errors.New("cancelled dial"))
		require.Equal(t, second, last())
		_, err = b.DialContext(ctx, N.NetworkTCP, M.Socksaddr{})
		require.Error(t, err)
		failure := last()
		require.True(t, failure.After(second))
		time.Sleep(time.Second)
		_, _ = b.DialContext(ctx, N.NetworkTCP, M.Socksaddr{})
		require.Equal(t, failure, last())
		time.Sleep(45 * time.Second)
		b.SetScreenInteractive(true)
		awake := last()
		require.True(t, awake.After(failure))
		b.SetScreenInteractive(false)
		time.Sleep(7 * time.Minute)
		b.SetScreenInteractive(true)
		require.Equal(t, awake, last())
		b.targetFor(N.NetworkTCP)
		require.True(t, last().After(awake))
	})
}
