package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/common/probe"
	"github.com/sagernet/sing-box/common/urltest"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing-box/protocol/group"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"
	"github.com/sagernet/sing/service/pause"
	"github.com/stretchr/testify/require"
)

func TestNormalizeURLTestOptions(t *testing.T) {
	options := normalizeURLTestOptions(&URLTestRequest{
		UrlTestUrl:     " https://example.com/ping ",
		TimeoutMillis:  1,
		Concurrency:    100,
		DeadlineMillis: 100,
	})
	require.Equal(t, "https://example.com/ping", options.link)
	require.Equal(t, minimumURLTestTimeout, options.timeout)
	require.Equal(t, minimumURLTestTimeout, options.deadline)
	require.Equal(t, maximumURLTestConcurrency, options.concurrency)
}

func TestNormalizeURLTestSessionModes(t *testing.T) {
	manual := normalizeURLTestOptions(&URLTestRequest{Mode: urlTestModeManual})
	require.Equal(t, urlTestModeManual, manual.mode)
	require.Zero(t, manual.deadline)
	require.Equal(t, defaultURLTestConcurrency, manual.concurrency)

	background := normalizeURLTestOptions(&URLTestRequest{})
	require.Equal(t, urlTestModeBackground, background.mode)
	require.Equal(t, defaultURLTestDeadline, background.deadline)
	require.Equal(t, backgroundURLTestConcurrency, background.concurrency)

	targeted := normalizeURLTestOptions(&URLTestRequest{
		Mode:              urlTestModeManual,
		TargetOutboundTag: "proxy-1",
		Concurrency:       12,
	})
	require.Equal(t, urlTestModeTargeted, targeted.mode)
	require.Equal(t, 1, targeted.concurrency)
	require.Equal(t, defaultURLTestDeadline, targeted.deadline)
}

func TestValidateURLTestLink(t *testing.T) {
	require.NoError(t, validateURLTestLink(""))
	require.NoError(t, validateURLTestLink("https://example.com/generate_204"))
	require.Error(t, validateURLTestLink("file:///tmp/probe"))
	require.Error(t, validateURLTestLink("https:///missing-host"))
}

func TestRunURLTestTargetsBoundsConcurrency(t *testing.T) {
	targets := make([]urlTestTarget, 12)
	var active atomic.Int32
	var maximum atomic.Int32
	var completed atomic.Int32
	runURLTestTargets(context.Background(), targets, urlTestSessionOptions{
		timeout:     time.Second,
		concurrency: 3,
	}, func(context.Context, string, adapter.Outbound) (uint16, error) {
		current := active.Add(1)
		for {
			observed := maximum.Load()
			if current <= observed || maximum.CompareAndSwap(observed, current) {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
		active.Add(-1)
		return 20, nil
	}, func(urlTestTarget, uint16, error) {
		completed.Add(1)
	})
	require.Equal(t, int32(len(targets)), completed.Load())
	require.LessOrEqual(t, maximum.Load(), int32(3))
	require.Greater(t, maximum.Load(), int32(1))
}

func TestRunURLTestTargetsStopsAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	targets := make([]urlTestTarget, 20)
	var calls atomic.Int32
	var results atomic.Int32
	var once sync.Once
	runURLTestTargets(ctx, targets, urlTestSessionOptions{
		timeout:     time.Second,
		concurrency: 1,
	}, func(context.Context, string, adapter.Outbound) (uint16, error) {
		calls.Add(1)
		once.Do(cancel)
		return 20, nil
	}, func(urlTestTarget, uint16, error) {
		results.Add(1)
	})
	require.Equal(t, int32(1), calls.Load())
	require.Equal(t, int32(1), results.Load())
}

func TestClassifyURLTestError(t *testing.T) {
	code, _ := classifyURLTestError(context.DeadlineExceeded)
	require.Equal(t, "timeout", code)
	code, _ = classifyURLTestError(errors.New("remote error: tls: bad certificate"))
	require.Equal(t, "tls", code)
	code, message := classifyURLTestError(classifiedURLTestError{})
	require.Equal(t, "xhttp_response_closed", code)
	require.Equal(t, "XHTTP response stream failed", message)
}

type classifiedURLTestError struct{}

func (classifiedURLTestError) Error() string               { return "raw private transport detail" }
func (classifiedURLTestError) URLTestErrorCode() string    { return "xhttp_response_closed" }
func (classifiedURLTestError) URLTestErrorMessage() string { return "XHTTP response stream failed" }

var _ probe.ClassifiedError = classifiedURLTestError{}

func TestPrioritizeURLTestTargetsMakesProgressAcrossLargeProfiles(t *testing.T) {
	history := urltest.NewHistoryStorage()
	now := time.Now()
	history.StoreURLTestHistory("fresh", &adapter.URLTestHistory{Time: now})
	history.StoreURLTestHistory("old", &adapter.URLTestHistory{Time: now.Add(-time.Hour)})
	targets := []urlTestTarget{
		{tag: "fresh"},
		{tag: "missing"},
		{tag: "old"},
	}

	prioritizeURLTestTargets(targets, history)

	require.Equal(t, []string{"missing", "old", "fresh"}, []string{
		targets[0].tag,
		targets[1].tag,
		targets[2].tag,
	})
}

func TestResolveURLTestTargetsForRequestOnlyIncludesPendingConcreteLeaves(t *testing.T) {
	manager := selectionTestManager{outbounds: map[string]adapter.Outbound{
		"a":        mockLeafOutbound{tag: "a"},
		"b":        mockLeafOutbound{tag: "b"},
		"c":        mockLeafOutbound{tag: "c"},
		"provider": selectionTestGroup{tag: "provider", children: []string{"a", "b"}},
		"select":   selectionTestGroup{tag: "select", children: []string{"provider", "c", "b"}},
	}}
	boxService := &Instance{outboundManager: manager, urlTestHistoryStorage: urltest.NewHistoryStorage()}
	request := &URLTestRequest{
		OutboundTag:          "select",
		IncludeOutboundTags:  []string{"b", "b", "a"},
		PriorityOutboundTag:  "b",
		LogicalSessionId:     "manual-7",
		PhysicalNetworkEpoch: 8,
		Mode:                 urlTestModeManual,
	}
	targets, err := resolveURLTestTargetsForRequest(boxService, request)
	require.NoError(t, err)
	require.Equal(t, []string{"b", "a"}, []string{targets[0].tag, targets[1].tag})

	request.IncludeOutboundTags = nil
	all, err := resolveURLTestTargetsForRequest(boxService, request)
	require.NoError(t, err)
	require.Len(t, all, 3)

	request.IncludeOutboundTags = []string{"missing"}
	_, err = resolveURLTestTargetsForRequest(boxService, request)
	require.ErrorContains(t, err, "missing")

	request.IncludeOutboundTags = []string{"provider"}
	_, err = resolveURLTestTargetsForRequest(boxService, request)
	require.ErrorContains(t, err, "provider")
}

func TestResolveURLTestTargetsForRequestLargeGroupDeduplicatesLeaves(t *testing.T) {
	const count = 5000
	manager := selectionTestManager{outbounds: make(map[string]adapter.Outbound, count+2)}
	tags := make([]string, 0, count+1)
	for index := range count {
		tag := fmt.Sprintf("leaf-%04d", index)
		manager.outbounds[tag] = mockLeafOutbound{tag: tag}
		tags = append(tags, tag)
	}
	tags = append(tags, "leaf-0000")
	manager.outbounds["select"] = selectionTestGroup{tag: "select", children: tags}
	boxService := &Instance{outboundManager: manager, urlTestHistoryStorage: urltest.NewHistoryStorage()}
	targets, err := resolveURLTestTargetsForRequest(boxService, &URLTestRequest{
		OutboundTag:         "select",
		IncludeOutboundTags: []string{"leaf-4999", "leaf-4999", "leaf-0000"},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"leaf-0000", "leaf-4999"}, []string{targets[0].tag, targets[1].tag})
}

func TestURLTestSessionMessagesPreserveLogicalIdentity(t *testing.T) {
	session := &urlTestSession{
		id:                   2,
		logicalSessionID:     "manual-7",
		physicalNetworkEpoch: 8,
		networkGeneration:    3,
		groupTag:             "select",
		total:                2,
	}
	history := &adapter.URLTestHistory{Time: time.UnixMilli(1234), Delay: 51, Status: adapter.URLTestStatusAvailable}
	result := urlTestResultMessage(session, "b", history, 9)
	require.Equal(t, "manual-7", result.LogicalSessionId)
	require.Equal(t, uint64(8), result.PhysicalNetworkEpoch)
	require.Equal(t, uint64(3), result.NetworkGeneration)
	require.Equal(t, int32(51), result.Delay)

	status := urlTestSessionStatusMessage(session, "running", "")
	require.Equal(t, "manual-7", status.LogicalSessionId)
	require.Equal(t, uint64(8), status.PhysicalNetworkEpoch)
	require.Equal(t, uint64(3), status.NetworkGeneration)
}

type selectionTestManager struct {
	adapter.OutboundManager
	outbounds map[string]adapter.Outbound
}

func (m selectionTestManager) Outbound(tag string) (adapter.Outbound, bool) {
	outbound, ok := m.outbounds[tag]
	return outbound, ok
}

type selectionTestGroup struct {
	adapter.Outbound
	tag      string
	children []string
	refresh  func()
	selected map[string]adapter.Outbound
}

func (g selectionTestGroup) Tag() string                              { return g.tag }
func (g selectionTestGroup) All() []string                            { return g.children }
func (g selectionTestGroup) Selected(network string) adapter.Outbound { return g.selected[network] }
func (g selectionTestGroup) AttachConnection(io.Closer) func()        { return func() {} }
func (g selectionTestGroup) RefreshURLTestSelection() {
	if g.refresh != nil {
		g.refresh()
	}
}

func TestRefreshURLTestSelectionsChildrenBeforeParents(t *testing.T) {
	var order []string
	childSelected := false
	manager := selectionTestManager{outbounds: map[string]adapter.Outbound{}}
	manager.outbounds["provider"] = selectionTestGroup{
		tag: "provider", children: []string{"missing"},
		refresh: func() { childSelected = true; order = append(order, "provider") },
	}
	manager.outbounds["lowest"] = selectionTestGroup{
		tag: "lowest", children: []string{"provider", "provider"},
		refresh: func() {
			require.True(t, childSelected, "parent must compare the new child selection")
			order = append(order, "lowest")
		},
	}
	manager.outbounds["select"] = selectionTestGroup{
		tag: "select", children: []string{"lowest", "provider", "select"},
		refresh: func() { order = append(order, "select") },
	}
	refreshURLTestGroupSelections(manager, "select")
	require.Equal(t, []string{"provider", "lowest", "select"}, order)
}

func TestResolveSelectedURLTestOutboundUsesTCPSelection(t *testing.T) {
	tcpLeaf := mockLeafOutbound{tag: "tcp-leaf"}
	udpLeaf := mockLeafOutbound{tag: "udp-leaf"}
	nested := selectionTestGroup{tag: "nested", selected: map[string]adapter.Outbound{
		N.NetworkTCP: tcpLeaf,
		N.NetworkUDP: udpLeaf,
	}}
	root := selectionTestGroup{tag: "root", selected: map[string]adapter.Outbound{
		N.NetworkTCP: nested,
		N.NetworkUDP: udpLeaf,
	}}
	manager := selectionTestManager{outbounds: map[string]adapter.Outbound{
		"root": root, "nested": nested, "tcp-leaf": tcpLeaf, "udp-leaf": udpLeaf,
	}}
	selected, err := resolveSelectedURLTestOutbound(manager, "root")
	require.NoError(t, err)
	require.Equal(t, "tcp-leaf", selected.Tag())

	manager.outbounds["root"] = selectionTestGroup{tag: "root"}
	_, err = resolveSelectedURLTestOutbound(manager, "root")
	require.ErrorContains(t, err, "no selected member")

	manager.outbounds["root"] = selectionTestGroup{tag: "root", selected: map[string]adapter.Outbound{
		N.NetworkTCP: mockLeafOutbound{tag: "root"},
	}}
	_, err = resolveSelectedURLTestOutbound(manager, "root")
	require.ErrorContains(t, err, "cyclic outbound group selection")
}

func TestURLTestSelectionUpdaterRefreshesFirstResultAndCoalescesRest(t *testing.T) {
	var refreshCount atomic.Int32
	updater := newURLTestSelectionUpdater(40*time.Millisecond, func() {
		refreshCount.Add(1)
	})
	updater.onResult(true)
	require.Equal(t, int32(1), refreshCount.Load(), "first completed probe must update routing immediately")
	for range 20 {
		updater.onResult(true)
	}
	require.Equal(t, int32(1), refreshCount.Load(), "rapid results must not each rescan the group")
	require.Eventually(t, func() bool { return refreshCount.Load() == 2 }, time.Second, 5*time.Millisecond)
	updater.finish()
	require.Equal(t, int32(3), refreshCount.Load(), "final selection must see the entire queue")
}

func TestURLTestFirstSuccessUpdatesImmediatelyAfterFailure(t *testing.T) {
	var refreshCount int
	updater := newURLTestSelectionUpdater(time.Minute, func() { refreshCount++ })
	updater.onResult(false)
	updater.onResult(true)
	require.Equal(t, 2, refreshCount)
	updater.onResult(true)
	require.Equal(t, 2, refreshCount)
	updater.finish()
}

func TestURLTestSessionRefreshesSelectionBeforeQueueDrains(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	history := urltest.NewHistoryStorage()
	firstSelection := make(chan struct{}, 1)
	manager := selectionTestManager{outbounds: map[string]adapter.Outbound{
		"fast": mockLeafOutbound{tag: "fast"},
		"slow": mockLeafOutbound{tag: "slow"},
	}}
	manager.outbounds["select"] = selectionTestGroup{
		tag: "select", children: []string{"fast", "slow"},
		refresh: func() {
			if result := history.LoadCurrentURLTestHistory("fast"); result != nil && result.Delay == 25 {
				select {
				case firstSelection <- struct{}{}:
				default:
				}
			}
		},
	}
	instance := &Instance{ctx: ctx, outboundManager: manager, urlTestHistoryStorage: history}
	targets := []urlTestTarget{
		{tag: "fast", outbound: manager.outbounds["fast"]},
		{tag: "slow", outbound: manager.outbounds["slow"]},
	}
	session := &urlTestSession{
		instance: instance, cancel: cancel, queue: newURLTestQueue(targets),
		networkGeneration: history.Generation(), ctx: ctx, groupTag: "select", full: true, total: len(targets),
	}
	service := &StartedService{urlTestSessions: map[string]*urlTestSession{"select": session}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		service.runURLTestSessionWithProbe(ctx, "select", "select", session, targets, urlTestSessionOptions{timeout: time.Second, concurrency: 2}, func(probeContext context.Context, _ string, outbound adapter.Outbound) (uint16, error) {
			if outbound.Tag() == "fast" {
				return 25, nil
			}
			<-probeContext.Done()
			return 0, probeContext.Err()
		})
	}()
	select {
	case <-firstSelection:
		// The slow probe is still blocked, so the queue has not drained.
	case <-time.After(time.Second):
		t.Fatal("first usable result did not update selection before queue completion")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("canceled URLTest session did not stop")
	}
}

func TestURLTestProfileSelection(t *testing.T) {
	for _, testCase := range []struct {
		name        string
		mode        string
		groupTag    string
		useProvider bool
	}{
		{name: "manual", mode: urlTestModeManual, groupTag: "select", useProvider: true},
		{name: "background", mode: urlTestModeBackground, groupTag: "select"},
		{name: "background-profile-group", mode: urlTestModeBackground, groupTag: "active", useProvider: true},
		{name: "targeted", mode: urlTestModeTargeted, groupTag: "select"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			const providerURL = "https://provider.example/check"
			const diagnosticURL = "https://diagnostic.example/check"
			base, cancel := context.WithCancel(context.Background())
			defer cancel()
			history := urltest.NewHistoryStorage()
			manager := selectionTestManager{outbounds: map[string]adapter.Outbound{
				"slow": mockLeafOutbound{tag: "slow"},
				"fast": mockLeafOutbound{tag: "fast"},
			}}
			ctx := service.ContextWith[adapter.OutboundManager](pause.WithDefaultManager(base), manager)
			ctx = service.ContextWithPtr(ctx, history)
			balancer, err := group.NewProfileBalancer(ctx, nil, log.NewNOPFactory().Logger(), "active", option.ProfileBalancerOutboundOptions{
				Outbounds: []string{"slow", "fast"}, Strategy: "leastping", URL: providerURL,
			})
			require.NoError(t, err)
			profile := balancer.(*group.ProfileBalancer)
			require.NoError(t, profile.Start(adapter.StartStateStart, nil))
			t.Cleanup(func() { require.NoError(t, profile.Close()) })
			manager.outbounds[balancer.Tag()] = balancer
			provider, err := group.NewProfile(ctx, nil, log.NewNOPFactory().Logger(), "provider", option.ProfileOutboundOptions{
				Default: balancer.Tag(),
			})
			require.NoError(t, err)
			require.NoError(t, provider.(adapter.Lifecycle).Start(adapter.StartStateStart, nil))
			manager.outbounds[provider.Tag()] = provider
			manager.outbounds["select"] = selectionTestGroup{
				tag: "select", children: []string{provider.Tag()},
				selected: map[string]adapter.Outbound{N.NetworkTCP: provider},
			}
			revision, _ := history.Eligibility()
			profile.RecordURLTestProfileProbe(history.Generation(), revision, "slow", &adapter.URLTestHistory{Delay: 20})
			profile.RecordURLTestProfileProbe(history.Generation(), revision, "fast", &adapter.URLTestHistory{Delay: 150})
			require.Equal(t, "slow", profile.Selected(N.NetworkTCP).Tag())

			targets, err := collectConcreteURLTestTargets(manager, []string{testCase.groupTag})
			require.NoError(t, err)
			session := &urlTestSession{
				instance: &Instance{ctx: ctx, outboundManager: manager, urlTestHistoryStorage: history},
				cancel:   cancel, queue: newURLTestQueue(targets), networkGeneration: history.Generation(),
				ctx: ctx, groupTag: testCase.groupTag, full: testCase.mode != urlTestModeTargeted, total: len(targets),
			}
			started := &StartedService{urlTestSessions: map[string]*urlTestSession{testCase.groupTag: session}}
			var links []string
			started.runURLTestSessionWithProbe(ctx, testCase.groupTag, testCase.groupTag, session, targets,
				urlTestSessionOptions{link: diagnosticURL, timeout: time.Second, concurrency: 1, mode: testCase.mode},
				func(_ context.Context, link string, outbound adapter.Outbound) (uint16, error) {
					links = append(links, link)
					if outbound.Tag() == "fast" {
						return 59, nil
					}
					return 294, nil
				},
			)
			require.Equal(t, uint16(59), history.LoadCurrentURLTestHistory("fast").Delay)
			if testCase.useProvider {
				require.Equal(t, []string{providerURL, providerURL}, links)
				require.Equal(t, "fast", profile.Selected(N.NetworkTCP).Tag())
			} else {
				require.Equal(t, []string{diagnosticURL, diagnosticURL}, links)
				require.Equal(t, "slow", profile.Selected(N.NetworkTCP).Tag())
			}
		})
	}
}

type mockLeafOutbound struct {
	adapter.Outbound
	tag string
}

func (m mockLeafOutbound) Tag() string       { return m.tag }
func (m mockLeafOutbound) Network() []string { return []string{N.NetworkTCP} }

func (m mockLeafOutbound) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	return nil, errors.New("mock dial error")
}

func (m mockLeafOutbound) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	return nil, errors.New("mock packet error")
}

type pendingProbeOutbound struct {
	mockLeafOutbound
	release <-chan struct{}
}

func (p pendingProbeOutbound) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	select {
	case <-p.release:
		return nil, errors.New("test probe released")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestStartURLTestForceDoesNotJoinFullSession(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Keep both sessions live while checking ownership. A fast dial error
	// otherwise lets finishURLTestSession remove the targeted session first.
	release := make(chan struct{})
	defer close(release)
	leaf1 := pendingProbeOutbound{mockLeafOutbound{tag: "leaf-1"}, release}
	leaf2 := pendingProbeOutbound{mockLeafOutbound{tag: "leaf-2"}, release}
	manager := selectionTestManager{outbounds: map[string]adapter.Outbound{
		"leaf-1": leaf1,
		"leaf-2": leaf2,
		"select": selectionTestGroup{
			tag:      "select",
			children: []string{"leaf-1", "leaf-2"},
		},
	}}

	history := urltest.NewHistoryStorage()
	boxService := &Instance{
		ctx:                   ctx,
		outboundManager:       manager,
		urlTestHistoryStorage: history,
	}

	s := &StartedService{
		serviceStatus:   &ServiceStatus{Status: ServiceStatus_STARTED},
		instance:        boxService,
		urlTestSessions: make(map[string]*urlTestSession),
	}
	defer s.cancelURLTestSessions()

	// 1. Start full session
	_, err := s.startURLTest(&URLTestRequest{
		OutboundTag: "select",
		Mode:        urlTestModeManual,
	})
	require.NoError(t, err)

	s.urlTestSessionAccess.Lock()
	fullSession := s.urlTestSessions["select"]
	s.urlTestSessionAccess.Unlock()
	require.NotNil(t, fullSession)
	require.True(t, fullSession.full)

	// 2. Targeted request without Force should join existing full session
	_, err = s.startURLTest(&URLTestRequest{
		OutboundTag:       "select",
		TargetOutboundTag: "leaf-1",
		Force:             false,
	})
	require.NoError(t, err)

	s.urlTestSessionAccess.Lock()
	joined := s.urlTestSessions["select\x00target\x00leaf-1"]
	s.urlTestSessionAccess.Unlock()
	require.Nil(t, joined)

	// 3. Targeted request WITH Force=true must NOT join full session; creates distinct targeted session
	_, err = s.startURLTest(&URLTestRequest{
		OutboundTag:       "select",
		TargetOutboundTag: "leaf-1",
		Force:             true,
	})
	require.NoError(t, err)

	s.urlTestSessionAccess.Lock()
	targetSession := s.urlTestSessions["select\x00target\x00leaf-1"]
	s.urlTestSessionAccess.Unlock()
	require.NotNil(t, targetSession)
	require.False(t, targetSession.full)
	require.Equal(t, "leaf-1", targetSession.targetTag)
	require.True(t, fullSession.isSuppressed("leaf-1"))
	require.False(t, fullSession.queue.remove("leaf-1"))
}
