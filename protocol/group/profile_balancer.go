package group

import (
	"context"
	"math"
	"math/rand/v2"
	"net"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/common/urltest"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	E "github.com/sagernet/sing/common/exceptions"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"
)

func RegisterProfileBalancer(registry *outbound.Registry) {
	outbound.Register[option.ProfileBalancerOutboundOptions](registry, C.TypeProfileBalancer, NewProfileBalancer)
}

var (
	_ adapter.ContextualOutboundGroup   = (*ProfileBalancer)(nil)
	_ adapter.InterfaceUpdateListener   = (*ProfileBalancer)(nil)
	_ adapter.Referrer                  = (*ProfileBalancer)(nil)
	_ adapter.URLTestSelectionRefresher = (*ProfileBalancer)(nil)
	_ adapter.URLTestProfileObserver    = (*ProfileBalancer)(nil)
)

type ProfileBalancer struct {
	outbound.Adapter
	contextualGroup
	ctx         context.Context
	manager     adapter.OutboundManager
	logger      log.ContextLogger
	history     *urltest.HistoryStorage
	probe       *profileProbeHistory
	options     option.ProfileBalancerOutboundOptions
	costFactors map[string]float64
	primary     []adapter.Outbound
	fallback    adapter.Outbound
	scheduler   *URLTestGroup
	selectors   []*Selector

	mu           sync.Mutex
	next         uint64
	generation   uint64
	dialedTCP    adapter.Outbound
	dialedUDP    adapter.Outbound
	lastTCP      adapter.Outbound
	lastUDP      adapter.Outbound
	selectionTCP profileSelection
	selectionUDP profileSelection
}

type profileObservations struct {
	delays      []uint16
	next        int
	delay       float64
	jitter      float64
	failureRate float64
}

type profileProbeHistory struct {
	published *urltest.HistoryStorage
	sampling  int
	mu        sync.RWMutex
	items     map[string]profileProbeMeasurement
	revision  uint64
}

type profileProbeMeasurement struct {
	generation uint64
	result     adapter.URLTestHistory
	window     *profileObservations
}

func (p *profileProbeHistory) LoadURLTestHistoryForGeneration(tag string, generation uint64) *adapter.URLTestHistory {
	p.mu.RLock()
	defer p.mu.RUnlock()
	item, ok := p.items[tag]
	if !ok || item.generation != generation {
		return nil
	}
	return &item.result
}

func (p *profileProbeHistory) StoreForEligibility(generation, revision uint64, tag string, history *adapter.URLTestHistory) bool {
	// Publish the leaf measurement for the client. Only copies in this
	// balancer's own history can influence its routing strategy.
	if !p.published.StoreForEligibility(generation, revision, tag, history) {
		return false
	}
	p.storeMeasurement(generation, revision, tag, history)
	return true
}

func (p *profileProbeHistory) storeMeasurement(generation, revision uint64, tag string, history *adapter.URLTestHistory) {
	p.mu.Lock()
	defer p.mu.Unlock()
	eligibility := p.published.SelectionEligibility()
	if history == nil || generation != eligibility.Generation || revision != eligibility.Revision || eligibility.IsExcluded(tag) {
		return
	}
	item, exists := p.items[tag]
	sameGeneration := exists && item.generation == generation
	if sameGeneration && item.result.Time.After(history.Time) {
		return
	}
	if !sameGeneration && item.window != nil {
		*item.window = profileObservations{delays: item.window.delays[:0]}
	}
	status := adapter.URLTestHistoryStatus(history)
	if !sameGeneration || !item.result.Time.Equal(history.Time) ||
		item.result.Delay != history.Delay || adapter.URLTestHistoryStatus(&item.result) != status {
		// Record distinct probes as they arrive. A failure followed by a
		// success still contributes to the same rolling window.
		if p.sampling > 0 && (status == adapter.URLTestStatusAvailable || status == adapter.URLTestStatusUnavailable) {
			if item.window == nil {
				item.window = &profileObservations{}
			}
			item.window.record(history.Delay, p.sampling)
		}
		p.revision++
	}
	item.generation, item.result = generation, *history
	p.items[tag] = item
}

func NewProfileBalancer(ctx context.Context, _ adapter.Router, logger log.ContextLogger, tag string, options option.ProfileBalancerOutboundOptions) (adapter.Outbound, error) {
	if options.Strategy == "" {
		options.Strategy = "random"
	}
	switch options.Strategy {
	case "random", "roundrobin", "leastping", "leastload":
	default:
		return nil, E.New("unsupported profile balance strategy: ", options.Strategy)
	}
	if len(options.Outbounds) == 0 {
		return nil, E.New("profile balancer requires primary outbounds")
	}
	for _, candidate := range options.Outbounds {
		if candidate == "" {
			return nil, E.New("empty profile balancer outbound")
		}
	}
	if options.Interval < 0 || options.Timeout < 0 || options.MaxRTT < 0 || options.Expected < 0 ||
		options.Sampling < 0 || options.Sampling > 64 ||
		math.IsNaN(options.Tolerance) || options.Tolerance < 0 || options.Tolerance > 1 {
		return nil, E.New("invalid profile balancer observations")
	}
	if options.URL != "" {
		link, err := url.Parse(options.URL)
		if err != nil || (link.Scheme != "http" && link.Scheme != "https") || link.Hostname() == "" {
			return nil, E.New("invalid profile balancer probe URL")
		}
	}
	for i, baseline := range options.Baselines {
		if baseline <= 0 || (i > 0 && baseline < options.Baselines[i-1]) {
			return nil, E.New("profile balancer baselines must be positive and ordered")
		}
	}
	if options.Sampling == 0 {
		options.Sampling = 10
	}
	seen := make(map[string]bool, len(options.Outbounds))
	primary := make([]string, 0, len(options.Outbounds))
	for _, candidate := range options.Outbounds {
		if !seen[candidate] {
			seen[candidate] = true
			primary = append(primary, candidate)
		}
	}
	dependencies := slices.Clone(primary)
	if options.Fallback != "" && !seen[options.Fallback] {
		dependencies = append(dependencies, options.Fallback)
	}
	options.Outbounds = primary
	history := service.PtrFromContext[urltest.HistoryStorage](ctx)
	probeHistory := &profileProbeHistory{published: history, items: make(map[string]profileProbeMeasurement)}
	if options.Strategy == "leastload" {
		probeHistory.sampling = options.Sampling
	}
	return &ProfileBalancer{
		Adapter:     outbound.NewAdapter(C.TypeProfileBalancer, tag, []string{N.NetworkTCP, N.NetworkUDP}, dependencies),
		ctx:         ctx,
		manager:     service.FromContext[adapter.OutboundManager](ctx),
		logger:      logger,
		history:     history,
		probe:       probeHistory,
		options:     options,
		costFactors: profileCostFactors(options),
	}, nil
}

var profileCostNumber = regexp.MustCompile(`\d+(\.\d+)?`)

// Xray evaluates costs against the provider tags, before Etonify renames them.
// Resolve the first matching cost once, before serving any connections.
func profileCostFactors(options option.ProfileBalancerOutboundOptions) map[string]float64 {
	if len(options.Costs) == 0 {
		return nil
	}
	patterns := make([]*regexp.Regexp, len(options.Costs))
	for index, cost := range options.Costs {
		if cost.Regexp {
			patterns[index], _ = regexp.Compile(cost.Match)
		}
	}
	factors := make(map[string]float64, len(options.Outbounds))
	for _, tag := range options.Outbounds {
		source := options.SourceTags[tag]
		if source == "" {
			source = tag
		}
		factor := 1.0
		for index, cost := range options.Costs {
			matched := ""
			if pattern := patterns[index]; pattern != nil {
				matched = pattern.FindString(source)
			} else if !cost.Regexp && strings.Contains(source, cost.Match) {
				matched = cost.Match
			}
			if matched == "" {
				continue
			}
			if cost.Value > 0 {
				factor = math.Sqrt(float64(cost.Value))
			} else if weight, err := strconv.ParseFloat(profileCostNumber.FindString(matched), 64); err == nil {
				factor = math.Sqrt(weight)
			}
			break
		}
		factors[tag] = factor
	}
	return factors
}

func (b *ProfileBalancer) Start(stage adapter.StartStage, _ *adapter.Scope) error {
	if stage != adapter.StartStateStart {
		return nil
	}
	for _, tag := range b.options.Outbounds {
		node, found := b.manager.Outbound(tag)
		if !found {
			return E.New("profile balancer outbound not found: ", tag)
		}
		b.primary = append(b.primary, node)
		if selector, ok := node.(*Selector); ok {
			b.selectors = append(b.selectors, selector)
		}
	}
	if b.options.Fallback != "" {
		node, found := b.manager.Outbound(b.options.Fallback)
		if !found {
			return E.New("profile balancer fallback not found: ", b.options.Fallback)
		}
		b.fallback = node
		if selector, ok := node.(*Selector); ok {
			b.selectors = append(b.selectors, selector)
		}
	}
	interval := time.Duration(b.options.Interval)
	scheduler, err := NewURLTestGroup(b.ctx, b.manager, b.logger, b.primary, b.options.URL, interval, 0,
		max(2*C.DefaultURLTestInterval, interval), false)
	if err != nil {
		return err
	}
	// The selected provider must recover even when the app's optional
	// diagnostic checks are disabled or the UI is not running.
	scheduler.autonomous = true
	scheduler.afterTest = b.RefreshURLTestSelection
	scheduler.probeTimeout = time.Duration(b.options.Timeout)
	scheduler.probeHistory = b.probe
	b.scheduler = scheduler
	b.selectionTCP, b.selectionUDP = profileSelection{}, profileSelection{}
	return nil
}

func (b *ProfileBalancer) Close() error {
	if b.scheduler != nil {
		return b.scheduler.Close()
	}
	return nil
}

func (b *ProfileBalancer) All() []string                    { return b.Dependencies() }
func (b *ProfileBalancer) References() ([]string, []string) { return b.Dependencies(), nil }

func (b *ProfileBalancer) Selected(network string) adapter.Outbound {
	return b.pick(network, false)
}

func (b *ProfileBalancer) URLTestProfileProbe() (tags []string, link string, timeout time.Duration) {
	timeout = time.Duration(b.options.Timeout)
	if timeout == 0 {
		timeout = C.TCPTimeout
	}
	return b.options.Outbounds, b.options.URL, timeout
}

func (b *ProfileBalancer) RecordURLTestProfileProbe(generation, revision uint64, tag string, history *adapter.URLTestHistory) {
	b.probe.storeMeasurement(generation, revision, tag, history)
}

func (b *ProfileBalancer) RefreshURLTestSelection() {
	tcp := b.Selected(N.NetworkTCP)
	udp := b.Selected(N.NetworkUDP)
	b.mu.Lock()
	changed := tcp != b.lastTCP || udp != b.lastUDP
	b.lastTCP, b.lastUDP = tcp, udp
	b.mu.Unlock()
	if changed {
		b.history.NotifyUpdated()
	}
}

// SetScreenInteractive only suspends periodic probes, never the VPN or manual tests.
func (b *ProfileBalancer) SetScreenInteractive(on bool) {
	g := b.scheduler
	if g == nil {
		return
	}
	g.access.Lock()
	defer g.access.Unlock()
	screenOff := !on
	if g.closed || g.screenOff == screenOff {
		return
	}
	g.screenOff = screenOff
	if screenOff {
		g.stopTickerLocked()
	} else if time.Since(g.lastActive.Load()) <= g.idleTimeout {
		g.startTickerLocked(true)
	}
}

// A failed connection may need a new route even with the screen off.
// Coalesce bursts and let the probe confirm failure before switching.
func (b *ProfileBalancer) checkAfterFailure(ctx context.Context, err error) {
	g := b.scheduler
	if g == nil || !g.autonomous || ctx.Err() != nil || E.IsClosedOrCanceled(err) ||
		g.pause.IsDevicePaused() || g.pause.IsNetworkPaused() {
		return
	}
	g.access.Lock()
	defer g.access.Unlock()
	if !g.started || g.checking.Load() || time.Since(g.lastFailureCheck) < 30*time.Second {
		return
	}
	g.lastFailureCheck = time.Now()
	go g.CheckOutbounds(g.ctx, true)
}

func (b *ProfileBalancer) InterfaceUpdated(ctx context.Context) {
	scheduler := b.scheduler
	if scheduler == nil || time.Since(scheduler.lastActive.Load()) > scheduler.idleTimeout ||
		scheduler.pause.IsDevicePaused() || scheduler.pause.IsNetworkPaused() {
		return
	}
	b.RefreshURLTestSelection()
	go scheduler.CheckOutbounds(ctx, false)
}

func (b *ProfileBalancer) targetFor(network string) adapter.Outbound {
	if b.scheduler != nil {
		b.scheduler.PostStart()
		b.scheduler.Touch()
	}
	return b.pick(network, true)
}

func (b *ProfileBalancer) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	target := b.targetFor(network)
	if target == nil {
		err := E.New("profile balancer has no available ", network, " outbound: ", b.Tag())
		b.checkAfterFailure(ctx, err)
		return nil, err
	}
	conn, err := target.DialContext(ctx, network, destination)
	if err != nil {
		b.checkAfterFailure(ctx, err)
	}
	return conn, err
}

func (b *ProfileBalancer) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	target := b.targetFor(N.NetworkUDP)
	if target == nil {
		err := E.New("profile balancer has no available UDP outbound: ", b.Tag())
		b.checkAfterFailure(ctx, err)
		return nil, err
	}
	conn, err := target.ListenPacket(ctx, destination)
	if err != nil {
		b.checkAfterFailure(ctx, err)
	}
	return conn, err
}

type profileCandidate struct {
	outbound adapter.Outbound
	delay    float64
	jitter   float64
}

type profileSelectionKey struct {
	generation  uint64
	eligibility uint64
	probes      uint64
}

type profileSelection struct {
	valid           bool
	key             profileSelectionKey
	selectorSupport map[*Selector]bool
	pool            []adapter.Outbound
	fixed           adapter.Outbound
}

func (s *profileSelection) matches(key profileSelectionKey, network string) bool {
	if !s.valid || s.key != key {
		return false
	}
	for selector, supported := range s.selectorSupport {
		if slices.Contains(selector.Network(), network) != supported {
			return false
		}
	}
	return true
}

func (s *profileSelection) supports(node adapter.Outbound, network string) bool {
	if selector, ok := node.(*Selector); ok {
		return s.selectorSupport[selector]
	}
	return slices.Contains(node.Network(), network)
}

func (b *ProfileBalancer) pick(network string, advance bool) adapter.Outbound {
	b.mu.Lock()
	defer b.mu.Unlock()

	var uncached profileSelection
	selection := &uncached
	dialed := &b.dialedTCP
	switch network {
	case N.NetworkTCP:
		selection = &b.selectionTCP
	case N.NetworkUDP:
		selection = &b.selectionUDP
		dialed = &b.dialedUDP
	}
	b.updateSelection(selection, network)
	if len(selection.pool) == 0 {
		return selection.fixed
	}
	if b.options.Strategy == "leastload" {
		if advance {
			return selection.pool[rand.IntN(len(selection.pool))]
		}
		return selection.pool[0]
	}
	if !advance {
		if slices.Contains(selection.pool, *dialed) {
			return *dialed
		}
		return selection.pool[b.next%uint64(len(selection.pool))]
	}
	if b.options.Strategy == "random" {
		*dialed = selection.pool[rand.IntN(len(selection.pool))]
	} else {
		*dialed = selection.pool[b.next%uint64(len(selection.pool))]
		b.next++
	}
	return *dialed
}

func (b *ProfileBalancer) updateSelection(selection *profileSelection, network string) {
	b.probe.mu.RLock()
	defer b.probe.mu.RUnlock()
	eligibility := b.history.SelectionEligibility()
	if eligibility.Generation != b.generation {
		b.dialedTCP, b.dialedUDP = nil, nil
		b.generation = eligibility.Generation
	}
	key := profileSelectionKey{eligibility.Generation, eligibility.Revision, b.probe.revision}
	if selection.matches(key, network) {
		return
	}
	*selection = profileSelection{valid: true, key: key}
	if len(b.selectors) != 0 {
		selection.selectorSupport = make(map[*Selector]bool, len(b.selectors))
		for _, selector := range b.selectors {
			selection.selectorSupport[selector] = slices.Contains(selector.Network(), network)
		}
	}
	b.buildSelection(selection, network, eligibility)
}

// The probe read lock keeps the measurements in one revision while rebuilding.
func (b *ProfileBalancer) buildSelection(selection *profileSelection, network string, eligibility urltest.SelectionEligibility) {
	strategy := b.options.Strategy
	usePool := strategy == "random" || strategy == "roundrobin"
	hasAllowedPrimary := false
	var firstUnseen adapter.Outbound
	var observed []profileCandidate
	var fastest profileCandidate
	for _, candidate := range b.primary {
		tag := candidate.Tag()
		if eligibility.IsExcluded(tag) {
			continue
		}
		hasAllowedPrimary = true
		if !selection.supports(candidate, network) {
			continue
		}
		var history *adapter.URLTestHistory
		item, ok := b.probe.items[tag]
		if ok && item.generation == eligibility.Generation {
			history = &item.result
		}
		switch adapter.URLTestHistoryStatus(history) {
		case "":
			if usePool {
				selection.pool = append(selection.pool, candidate)
			} else if firstUnseen == nil {
				firstUnseen = candidate
			}
		case adapter.URLTestStatusAvailable:
			if usePool {
				selection.pool = append(selection.pool, candidate)
				continue
			}
			result := profileCandidate{outbound: candidate, delay: float64(history.Delay)}
			if strategy == "leastping" {
				if fastest.outbound == nil || result.delay < fastest.delay {
					fastest = result
				}
				continue
			}
			if strategy == "leastload" {
				result.delay, result.jitter = item.window.delay, item.window.jitter
				if b.options.MaxRTT > 0 && time.Duration(history.Delay)*time.Millisecond >= time.Duration(b.options.MaxRTT) ||
					b.options.Tolerance > 0 && item.window.failureRate > b.options.Tolerance {
					continue
				}
				if factor, loaded := b.costFactors[tag]; loaded {
					result.jitter *= factor
				}
			}
			observed = append(observed, result)
		}
	}
	if len(observed) > 0 {
		selection.pool = b.rankLeastLoad(observed)
	}
	if len(selection.pool) > 0 {
		return
	}
	if fastest.outbound != nil {
		selection.fixed = fastest.outbound
		return
	}
	hasFallback := hasAllowedPrimary && b.fallback != nil && !eligibility.IsExcluded(b.fallback.Tag()) &&
		selection.supports(b.fallback, network)
	// Xray falls back until the observatory has a qualified weighted candidate.
	if firstUnseen != nil && (!hasFallback || len(b.costFactors) == 0) {
		selection.fixed = firstUnseen
	} else if hasFallback {
		selection.fixed = b.fallback
	}
}

func (window *profileObservations) record(delayMillis uint16, capacity int) {
	if len(window.delays) < capacity {
		window.delays = append(window.delays, delayMillis)
	} else {
		window.delays[window.next] = delayMillis
		window.next = (window.next + 1) % len(window.delays)
	}
	var samples, failed int
	var delay, jitter, variance float64
	for _, value := range window.delays {
		if value == 0 {
			failed++
			continue
		}
		samples++
		delta := float64(value) - delay
		delay += delta / float64(samples)
		variance += delta * (float64(value) - delay)
	}
	if samples == 1 {
		jitter = delay
	} else if samples > 1 {
		jitter = math.Sqrt(max(0, variance) / float64(samples))
	}
	window.delay, window.jitter = delay, jitter
	window.failureRate = float64(failed) / float64(len(window.delays))
}

func (b *ProfileBalancer) rankLeastLoad(observed []profileCandidate) []adapter.Outbound {
	sort.SliceStable(observed, func(i, j int) bool {
		left, right := observed[i], observed[j]
		if left.jitter != right.jitter {
			return left.jitter < right.jitter
		}
		return left.delay < right.delay
	})
	expected := min(max(b.options.Expected, 1), len(observed))
	count := expected
	if len(b.options.Baselines) > 0 {
		count = 0
		for _, baseline := range b.options.Baselines {
			for count < len(observed) && observed[count].jitter < float64(time.Duration(baseline))/float64(time.Millisecond) {
				count++
			}
			if count >= expected {
				break
			}
		}
		if b.options.Expected > 0 {
			count = max(count, expected)
		}
	}
	pool := make([]adapter.Outbound, count)
	for i, candidate := range observed[:count] {
		pool[i] = candidate.outbound
	}
	return pool
}
