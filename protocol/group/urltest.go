package group

import (
	"context"
	"io"
	"maps"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/common/interrupt"
	"github.com/sagernet/sing-box/common/urltest"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	R "github.com/sagernet/sing-box/route/rule"
	"github.com/sagernet/sing/common"
	"github.com/sagernet/sing/common/batch"
	E "github.com/sagernet/sing/common/exceptions"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/common/x/list"
	"github.com/sagernet/sing/service"
	"github.com/sagernet/sing/service/pause"
)

func RegisterURLTest(registry *outbound.Registry) {
	outbound.Register[option.URLTestOutboundOptions](registry, C.TypeURLTest, NewURLTest)
}

var (
	_ adapter.OutboundGroup             = (*URLTest)(nil)
	_ adapter.InterfaceUpdateListener   = (*URLTest)(nil)
	_ adapter.URLTestSelectionRefresher = (*URLTest)(nil)
	_ adapter.Referrer                  = (*URLTest)(nil)
)

type URLTest struct {
	outbound.Adapter
	ctx                          context.Context
	outbound                     adapter.OutboundManager
	logger                       log.ContextLogger
	tags                         []string
	link                         string
	interval                     time.Duration
	tolerance                    uint16
	idleTimeout                  time.Duration
	group                        *URLTestGroup
	checkAccess                  sync.Mutex
	interruptExternalConnections bool
}

func NewURLTest(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag string, options option.URLTestOutboundOptions) (adapter.Outbound, error) {
	outbound := &URLTest{
		Adapter:                      outbound.NewAdapter(C.TypeURLTest, tag, []string{N.NetworkTCP, N.NetworkUDP}, options.Outbounds),
		ctx:                          ctx,
		outbound:                     service.FromContext[adapter.OutboundManager](ctx),
		logger:                       logger,
		tags:                         options.Outbounds,
		link:                         options.URL,
		interval:                     time.Duration(options.Interval),
		tolerance:                    options.Tolerance,
		idleTimeout:                  time.Duration(options.IdleTimeout),
		interruptExternalConnections: options.InterruptExistConnections,
	}
	if len(outbound.tags) == 0 {
		return nil, E.New("missing tags")
	}
	return outbound, nil
}

func (s *URLTest) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	switch stage {
	case adapter.StartStateStart:
		outbounds := make([]adapter.Outbound, 0, len(s.tags))
		for i, tag := range s.tags {
			detour, loaded := s.outbound.Outbound(tag)
			if !loaded {
				return E.New("outbound ", i, " not found: ", tag)
			}
			outbounds = append(outbounds, detour)
		}
		group, err := NewURLTestGroup(scope.Context(), s.outbound, s.logger, outbounds, s.link, s.interval, s.tolerance, s.idleTimeout, s.interruptExternalConnections)
		if err != nil {
			return err
		}
		s.group = group
		scope.Add(group.Close)
	case adapter.StartStateStarted:
		s.group.PostStart()
	}
	return nil
}

func (s *URLTest) All() []string {
	return s.tags
}

func (s *URLTest) Selected(network string) adapter.Outbound {
	if s.group == nil {
		return nil
	}
	selected := s.group.selectedOutbound(network)
	if selected == nil {
		selected, _ = s.group.Select(network)
	}
	return selected
}

func (s *URLTest) AttachConnection(closer io.Closer) func() {
	s.group.Touch()
	return s.group.interruptGroup.Add(closer, true)
}

func (s *URLTest) SelectedOutboundFailed(network string, selected adapter.Outbound) {
	if s.group != nil && selected != nil {
		s.group.invalidateOutbound(selected, network)
	}
}

func (s *URLTest) References() ([]string, []string) {
	group := s.group
	if group == nil {
		return nil, nil
	}
	selectedTCP, selectedUDP := group.selectedOutbounds()
	var references []string
	if selectedTCP != nil {
		references = append(references, selectedTCP.Tag())
	}
	if selectedUDP != nil && selectedUDP != selectedTCP {
		references = append(references, selectedUDP.Tag())
	}
	return references, nil
}

func (s *URLTest) URLTest(ctx context.Context) (map[string]uint16, error) {
	return s.group.URLTest(ctx)
}

func (s *URLTest) CheckOutbounds() {
	s.group.CheckOutbounds(s.group.ctx, true)
}

func (s *URLTest) PerformUpdateCheck() {
	s.group.performUpdateCheck()
}

func (s *URLTest) RefreshURLTestSelection() {
	if s.group != nil {
		s.group.performUpdateCheck()
	}
}

func (s *URLTest) InterfaceUpdated(ctx context.Context) {
	group := s.group
	if group == nil {
		return
	}
	if group.pause.IsDevicePaused() || group.pause.IsNetworkPaused() {
		return
	}
	if group.history.ExternallyManaged() {
		// The client owns the network-handover probe policy. Re-evaluate the
		// selected route using retained fallback history, but do not start an
		// overlapping full sweep of every group member.
		group.performUpdateCheck()
		return
	}
	go func() {
		s.checkAccess.Lock()
		defer s.checkAccess.Unlock()
		if ctx.Err() != nil {
			return
		}
		group.CheckOutbounds(ctx, true)
	}()
}

func (s *URLTest) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	s.group.Touch()
	var outbound adapter.Outbound
	switch N.NetworkName(network) {
	case N.NetworkTCP:
		outbound = s.group.selectedOutbound(N.NetworkTCP)
	case N.NetworkUDP:
		outbound = s.group.selectedOutbound(N.NetworkUDP)
	default:
		return nil, E.Extend(N.ErrUnknownNetwork, network)
	}
	if outbound == nil {
		outbound, _ = s.group.Select(network)
	}
	if outbound == nil {
		return nil, E.New("missing supported outbound")
	}
	conn, err := outbound.DialContext(ctx, network, destination)
	if err == nil {
		return s.group.interruptGroup.NewConn(conn, interrupt.IsExternalConnectionFromContext(ctx)), nil
	}
	if !R.IsRejected(err) {
		s.logger.ErrorContext(ctx, err)
		s.group.invalidateOutbound(outbound, N.NetworkName(network))
	}
	return nil, err
}

func (s *URLTest) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	s.group.Touch()
	outbound := s.group.selectedOutbound(N.NetworkUDP)
	if outbound == nil {
		outbound, _ = s.group.Select(N.NetworkUDP)
	}
	if outbound == nil {
		return nil, E.New("missing supported outbound")
	}
	conn, err := outbound.ListenPacket(ctx, destination)
	if err == nil {
		return s.group.interruptGroup.NewPacketConn(conn, interrupt.IsExternalConnectionFromContext(ctx)), nil
	}
	if !R.IsRejected(err) {
		s.logger.ErrorContext(ctx, err)
		s.group.invalidateOutbound(outbound, N.NetworkUDP)
	}
	return nil, err
}

type URLTestGroup struct {
	ctx                          context.Context
	cancel                       context.CancelFunc
	outbound                     adapter.OutboundManager
	pause                        pause.Manager
	pauseCallback                *list.Element[pause.Callback]
	logger                       log.Logger
	outbounds                    []adapter.Outbound
	link                         string
	interval                     time.Duration
	tolerance                    uint16
	idleTimeout                  time.Duration
	history                      *urltest.HistoryStorage
	checking                     atomic.Bool
	selectionAccess              sync.RWMutex
	selectedOutboundTCP          adapter.Outbound
	selectedOutboundUDP          adapter.Outbound
	eligibilityRevision          uint64
	interruptGroup               *interrupt.Group
	interruptExternalConnections bool
	autonomous                   bool
	afterTest                    func()
	probeTimeout                 time.Duration
	probeHistory                 urlTestProbeHistory
	access                       sync.Mutex
	updateAccess                 sync.Mutex
	ticker                       *time.Ticker
	tickerDone                   chan struct{}
	screenOff                    bool
	lastFailureCheck             time.Time
	close                        chan struct{}
	started                      bool
	closed                       bool
	lastActive                   common.TypedValue[time.Time]
}

func NewURLTestGroup(ctx context.Context, outboundManager adapter.OutboundManager, logger log.Logger, outbounds []adapter.Outbound, link string, interval time.Duration, tolerance uint16, idleTimeout time.Duration, interruptExternalConnections bool) (*URLTestGroup, error) {
	if interval == 0 {
		interval = C.DefaultURLTestInterval
	}
	if tolerance == 0 {
		tolerance = 50
	}
	if idleTimeout == 0 {
		idleTimeout = C.DefaultURLTestIdleTimeout
	}
	if interval > idleTimeout {
		return nil, E.New("interval must be less or equal than idle_timeout")
	}
	history := service.PtrFromContext[urltest.HistoryStorage](ctx)
	if history == nil {
		return nil, E.New("missing URL test history storage")
	}
	ctx, cancel := context.WithCancel(ctx)
	return &URLTestGroup{
		ctx:                          ctx,
		cancel:                       cancel,
		outbound:                     outboundManager,
		logger:                       logger,
		outbounds:                    outbounds,
		link:                         link,
		interval:                     interval,
		tolerance:                    tolerance,
		idleTimeout:                  idleTimeout,
		history:                      history,
		close:                        make(chan struct{}),
		pause:                        service.FromContext[pause.Manager](ctx),
		interruptGroup:               interrupt.NewGroup(),
		interruptExternalConnections: interruptExternalConnections,
	}, nil
}

func (g *URLTestGroup) PostStart() {
	g.access.Lock()
	defer g.access.Unlock()
	if g.closed || g.started {
		return
	}
	g.started = true
	g.lastActive.Store(time.Now())
	if g.autonomous || !g.history.ExternallyManaged() {
		go g.CheckOutbounds(g.ctx, false)
	}
}

func (g *URLTestGroup) Touch() {
	g.access.Lock()
	defer g.access.Unlock()
	if !g.started {
		return
	}
	now := time.Now()
	needsProbe := now.Sub(g.lastActive.Load()) > g.interval
	g.lastActive.Store(now)
	if !g.autonomous && g.history.ExternallyManaged() {
		return
	}
	g.startTickerLocked(needsProbe)
}

func (g *URLTestGroup) startTickerLocked(needsProbe bool) {
	if g.screenOff || g.ticker != nil || !g.started {
		return
	}
	ticker := time.NewTicker(g.interval)
	g.ticker = ticker
	g.pauseCallback = pause.RegisterTicker(g.pause, ticker, g.interval, nil)
	g.tickerDone = make(chan struct{})
	go g.loopCheck(ticker, g.tickerDone, needsProbe)
}

func (g *URLTestGroup) stopTickerLocked() {
	if g.ticker == nil {
		return
	}
	g.ticker.Stop()
	g.ticker = nil
	close(g.tickerDone)
	g.tickerDone = nil
	g.pause.UnregisterCallback(g.pauseCallback)
	g.pauseCallback = nil
}

func (g *URLTestGroup) Close() error {
	g.access.Lock()
	defer g.access.Unlock()
	if g.closed {
		return nil
	}
	g.closed = true
	g.started = false
	if g.cancel != nil {
		g.cancel()
	}
	g.stopTickerLocked()
	if g.close != nil {
		close(g.close)
	}
	return nil
}

func (g *URLTestGroup) Select(network string) (adapter.Outbound, bool) {
	selectedTCP, selectedUDP := g.selectedOutbounds()
	var selected adapter.Outbound
	switch network {
	case N.NetworkTCP:
		selected = selectedTCP
	case N.NetworkUDP:
		selected = selectedUDP
	}

	// Prefer measurements from the current physical network as soon as one is
	// available. Until then, retain the previous generation as a bounded
	// routing fallback instead of selecting the first configured outbound.
	// Presentation code reads only current-generation history, so these stale
	// values can never be shown as a valid latency for the new network.
	generation := g.history.Generation()
	if outbound := g.selectByHistory(network, selected, func(tag string) *adapter.URLTestHistory {
		return g.history.LoadURLTestHistoryForGeneration(tag, generation)
	}); outbound != nil {
		return outbound, true
	}
	if outbound := g.selectByHistory(network, selected, g.history.LoadFallbackURLTestHistory); outbound != nil {
		return outbound, true
	}

	// Probe URLs can fail independently of ordinary traffic. If there is no
	// usable measurement or untested candidate, retain the current route.
	var fallback adapter.Outbound
	if selected != nil && common.Contains(selected.Network(), network) && g.eligible(selected, network) {
		fallback = selected
	}
	for _, detour := range g.outbounds {
		if !common.Contains(detour.Network(), network) || !g.eligible(detour, network) {
			continue
		}
		if g.history.LoadURLTestHistoryForGeneration(RealTag(detour, network), generation) == nil {
			return detour, false
		}
		if fallback == nil {
			fallback = detour
		}
	}
	return fallback, false
}

func (g *URLTestGroup) selectByHistory(
	network string,
	selected adapter.Outbound,
	loadHistory func(string) *adapter.URLTestHistory,
) adapter.Outbound {
	var selectedDelay uint16
	var minDelay uint16
	var minOutbound adapter.Outbound
	if selected != nil && g.eligible(selected, network) {
		if history := loadHistory(RealTag(selected, network)); adapter.URLTestHistoryIsAvailable(history) {
			selectedDelay = history.Delay
		}
	}
	for _, detour := range g.outbounds {
		if !common.Contains(detour.Network(), network) || !g.eligible(detour, network) {
			continue
		}
		history := loadHistory(RealTag(detour, network))
		if !adapter.URLTestHistoryIsAvailable(history) {
			continue
		}
		if minDelay == 0 || minDelay > history.Delay {
			minDelay = history.Delay
			minOutbound = detour
		}
	}
	if selectedDelay != 0 && uint32(selectedDelay) <= uint32(minDelay)+uint32(g.tolerance) {
		return selected
	}
	return minOutbound
}

func (g *URLTestGroup) loopCheck(ticker *time.Ticker, closeChan <-chan struct{}, needsProbe bool) {
	if needsProbe {
		g.CheckOutbounds(g.ctx, false)
	}
	for {
		select {
		case <-g.ctx.Done():
			return
		case <-closeChan:
			return
		case <-ticker.C:
		}
		g.access.Lock()
		if g.ticker != ticker {
			g.access.Unlock()
			return
		}
		if time.Since(g.lastActive.Load()) > g.idleTimeout {
			g.stopTickerLocked()
			g.access.Unlock()
			return
		}
		g.access.Unlock()
		// Profile ticks run from probe start, history is dated at completion.
		// Applying the same interval again can skip every second tick.
		g.CheckOutbounds(g.ctx, g.autonomous)
	}
}

func (g *URLTestGroup) CheckOutbounds(ctx context.Context, force bool) {
	_, _ = g.urlTest(ctx, force)
}

func (g *URLTestGroup) URLTest(ctx context.Context) (map[string]uint16, error) {
	return g.urlTest(ctx, true)
}

func (g *URLTestGroup) urlTest(ctx context.Context, force bool) (map[string]uint16, error) {
	// Manual tests and interface updates may carry a context outside this
	// group's scope. Cancel those probes when the group is torn down too.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if g.ctx != nil {
		stop := context.AfterFunc(g.ctx, cancel)
		defer stop()
		if g.ctx.Err() != nil {
			return make(map[string]uint16), g.ctx.Err()
		}
	}
	if ctx.Err() != nil {
		return make(map[string]uint16), ctx.Err()
	}
	if g.checking.Swap(true) {
		return make(map[string]uint16), nil
	}
	defer g.checking.Store(false)
	result := urlTestOutbounds(ctx, g.outbound, g.history, g.probeHistory, g.logger, g.outbounds, g.link, g.interval, g.probeTimeout, force)
	if g.afterTest != nil {
		g.afterTest()
	} else {
		g.performUpdateCheck()
	}
	return result, nil
}

type urlTestProbeHistory interface {
	LoadURLTestHistoryForGeneration(tag string, generation uint64) *adapter.URLTestHistory
	StoreForEligibility(generation, revision uint64, tag string, history *adapter.URLTestHistory) bool
}

type urlTestBatch struct {
	ctx                 context.Context
	networkGeneration   uint64
	eligibilityRevision uint64
	outbound            adapter.OutboundManager
	history             *urltest.HistoryStorage
	probeHistory        urlTestProbeHistory
	logger              log.Logger
	timeout             time.Duration
	batch               *batch.Batch[any]
	checked             map[string]bool
	groups              []adapter.OutboundGroup
	access              sync.Mutex
	result              map[string]uint16
}

func URLTestOutbounds(ctx context.Context, outboundManager adapter.OutboundManager, history *urltest.HistoryStorage, logger log.Logger, outbounds []adapter.Outbound, link string, interval time.Duration, force bool) map[string]uint16 {
	return urlTestOutbounds(ctx, outboundManager, history, nil, logger, outbounds, link, interval, 0, force)
}

func urlTestOutbounds(ctx context.Context, outboundManager adapter.OutboundManager, history *urltest.HistoryStorage, probeHistory urlTestProbeHistory, logger log.Logger, outbounds []adapter.Outbound, link string, interval time.Duration, timeout time.Duration, force bool) map[string]uint16 {
	if timeout == 0 {
		timeout = C.TCPTimeout
	}
	if probeHistory == nil {
		probeHistory = history
	}
	revision, eligibilityContext := history.Eligibility()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(eligibilityContext, cancel)
	defer stop()
	b, _ := batch.New(ctx, batch.WithConcurrencyNum[any](10))
	testBatch := &urlTestBatch{
		ctx:                 ctx,
		networkGeneration:   history.Generation(),
		eligibilityRevision: revision,
		outbound:            outboundManager,
		history:             history,
		probeHistory:        probeHistory,
		logger:              logger,
		timeout:             timeout,
		batch:               b,
		checked:             make(map[string]bool),
		result:              make(map[string]uint16),
	}
	testBatch.test(outbounds, link, interval, force)
	b.Wait()
	for _, outboundGroup := range testBatch.groups {
		groupHistory := history.LoadCurrentURLTestHistory(RealTag(outboundGroup, N.NetworkTCP))
		if groupHistory != nil {
			testBatch.result[outboundGroup.Tag()] = groupHistory.Delay
		}
	}
	return testBatch.result
}

func (b *urlTestBatch) test(outbounds []adapter.Outbound, link string, interval time.Duration, force bool) {
	for _, detour := range outbounds {
		tag := detour.Tag()
		if b.checked[tag] {
			continue
		}
		switch nested := detour.(type) {
		case *URLTest:
			b.checked[tag] = true
			b.groups = append(b.groups, nested)
			b.batch.Go(tag, func() (any, error) {
				nestedResult, _ := nested.group.urlTest(b.ctx, force)
				b.access.Lock()
				maps.Copy(b.result, nestedResult)
				b.access.Unlock()
				return nil, nil
			})
		case adapter.OutboundGroup:
			b.checked[tag] = true
			b.groups = append(b.groups, nested)
			b.test(common.FilterNotNil(common.Map(nested.All(), func(it string) adapter.Outbound {
				member, _ := b.outbound.Outbound(it)
				return member
			})), link, interval, force)
		default:
			if b.history.IsExcluded(tag) {
				continue
			}
			history := b.probeHistory.LoadURLTestHistoryForGeneration(tag, b.networkGeneration)
			if !force && history != nil && time.Since(history.Time) < interval {
				continue
			}
			b.checked[tag] = true
			b.batch.Go(tag, func() (any, error) {
				if b.ctx.Err() != nil || b.history.IsExcluded(tag) || b.history.Generation() != b.networkGeneration {
					return nil, nil
				}
				testResult := b.history.Measure(b.ctx, urltest.ProbeKey{
					Tag: tag, URL: link, Timeout: b.timeout,
					NetworkGeneration: b.networkGeneration, Eligibility: b.eligibilityRevision,
				}, func(ctx context.Context) (uint16, error) {
					return urltest.URLTest(ctx, link, detour)
				})
				if b.ctx.Err() != nil {
					return nil, nil
				}
				if testResult.Err != nil {
					b.logger.Debug("outbound ", tag, " unavailable: ", testResult.Err)
					b.probeHistory.StoreForEligibility(b.networkGeneration, b.eligibilityRevision, tag, &adapter.URLTestHistory{
						Time: testResult.Time, Status: adapter.URLTestStatusUnavailable,
						Error: "URL test failed", ErrorCode: "network",
					})
				} else {
					b.logger.Debug("outbound ", tag, " available: ", testResult.Delay, "ms")
					stored := b.probeHistory.StoreForEligibility(b.networkGeneration, b.eligibilityRevision, tag, &adapter.URLTestHistory{
						Time:  testResult.Time,
						Delay: testResult.Delay,
					})
					if !stored {
						return nil, nil
					}
					b.access.Lock()
					b.result[tag] = testResult.Delay
					b.access.Unlock()
				}
				return nil, nil
			})
		}
	}
}

func (g *URLTestGroup) performUpdateCheck() {
	g.performUpdateCheckWithInterrupt(true)
}

func (g *URLTestGroup) performUpdateCheckWithInterrupt(interruptConnections bool) {
	g.updateAccess.Lock()
	defer g.updateAccess.Unlock()
	revision, _ := g.history.Eligibility()
	if revision != g.eligibilityRevision {
		interruptConnections = false
		g.eligibilityRevision = revision
	}
	nextTCP, tcpExists := g.Select(N.NetworkTCP)
	nextUDP, udpExists := g.Select(N.NetworkUDP)
	var (
		updated  bool
		selected bool
	)
	g.selectionAccess.Lock()
	if nextTCP != g.selectedOutboundTCP && (nextTCP == nil || g.selectedOutboundTCP == nil || tcpExists || !g.eligible(g.selectedOutboundTCP, N.NetworkTCP)) {
		updated = g.selectedOutboundTCP != nil
		g.selectedOutboundTCP = nextTCP
		selected = true
	}
	if nextUDP != g.selectedOutboundUDP && (nextUDP == nil || g.selectedOutboundUDP == nil || udpExists || !g.eligible(g.selectedOutboundUDP, N.NetworkUDP)) {
		updated = updated || g.selectedOutboundUDP != nil
		g.selectedOutboundUDP = nextUDP
		selected = true
	}
	g.selectionAccess.Unlock()
	if updated && interruptConnections {
		g.interruptGroup.Interrupt(g.interruptExternalConnections)
	}
	if selected {
		g.history.NotifyUpdated()
	}
}

func (g *URLTestGroup) selectedOutbound(network string) adapter.Outbound {
	g.selectionAccess.RLock()
	var selected adapter.Outbound
	if network == N.NetworkUDP {
		selected = g.selectedOutboundUDP
	} else {
		selected = g.selectedOutboundTCP
	}
	g.selectionAccess.RUnlock()
	if !g.eligible(selected, network) {
		return nil
	}
	return selected
}

func (g *URLTestGroup) selectedOutbounds() (adapter.Outbound, adapter.Outbound) {
	g.selectionAccess.RLock()
	defer g.selectionAccess.RUnlock()
	return g.selectedOutboundTCP, g.selectedOutboundUDP
}

func (g *URLTestGroup) invalidateOutbound(outbound adapter.Outbound, network string) {
	g.history.DeleteURLTestHistory(RealTag(outbound, network))
	g.performUpdateCheck()
}
