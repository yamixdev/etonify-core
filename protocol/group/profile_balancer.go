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

	mu           sync.Mutex
	next         uint64
	generation   uint64
	observations map[string]*profileObservations
	dialedTCP    adapter.Outbound
	dialedUDP    adapter.Outbound
	lastTCP      adapter.Outbound
	lastUDP      adapter.Outbound
}

type profileObservations struct {
	time   time.Time
	delays []uint16
	next   int
}

type profileProbeHistory struct {
	published *urltest.HistoryStorage
	mu        sync.RWMutex
	items     map[string]profileProbeMeasurement
}

type profileProbeMeasurement struct {
	generation uint64
	result     adapter.URLTestHistory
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
	p.storeMeasurement(generation, tag, history)
	return true
}

func (p *profileProbeHistory) storeMeasurement(generation uint64, tag string, history *adapter.URLTestHistory) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if item := p.items[tag]; item.generation > generation ||
		(item.generation == generation && item.result.Time.After(history.Time)) {
		return
	}
	p.items[tag] = profileProbeMeasurement{generation: generation, result: *history}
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
	return &ProfileBalancer{
		Adapter:      outbound.NewAdapter(C.TypeProfileBalancer, tag, []string{N.NetworkTCP, N.NetworkUDP}, dependencies),
		ctx:          ctx,
		manager:      service.FromContext[adapter.OutboundManager](ctx),
		logger:       logger,
		history:      history,
		probe:        &profileProbeHistory{published: history, items: make(map[string]profileProbeMeasurement)},
		options:      options,
		costFactors:  profileCostFactors(options),
		observations: make(map[string]*profileObservations),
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
	}
	if b.options.Fallback != "" {
		node, found := b.manager.Outbound(b.options.Fallback)
		if !found {
			return E.New("profile balancer fallback not found: ", b.options.Fallback)
		}
		b.fallback = node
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
	return nil
}

func (b *ProfileBalancer) Close() error {
	if b.scheduler != nil {
		return b.scheduler.Close()
	}
	return nil
}

func (b *ProfileBalancer) All() []string        { return b.Dependencies() }
func (b *ProfileBalancer) References() []string { return b.Dependencies() }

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
	currentRevision, _ := b.history.Eligibility()
	if currentRevision == revision && b.history.Generation() == generation && !b.history.IsExcluded(tag) {
		b.probe.storeMeasurement(generation, tag, history)
	}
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
		return nil, E.New("profile balancer has no available ", network, " outbound: ", b.Tag())
	}
	return target.DialContext(ctx, network, destination)
}

func (b *ProfileBalancer) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	target := b.targetFor(N.NetworkUDP)
	if target == nil {
		return nil, E.New("profile balancer has no available UDP outbound: ", b.Tag())
	}
	return target.ListenPacket(ctx, destination)
}

type profileCandidate struct {
	outbound adapter.Outbound
	delay    float64
	jitter   float64
}

func (b *ProfileBalancer) pick(network string, advance bool) adapter.Outbound {
	b.mu.Lock()
	defer b.mu.Unlock()
	generation := b.history.Generation()
	if generation != b.generation {
		clear(b.observations)
		b.dialedTCP, b.dialedUDP = nil, nil
		b.generation = generation
	}
	strategy := b.options.Strategy
	hasAllowedPrimary := false
	var pool []adapter.Outbound
	var firstUnseen adapter.Outbound
	var observed []profileCandidate
	var fastest profileCandidate
	for _, candidate := range b.primary {
		if b.history.IsExcluded(candidate.Tag()) {
			continue
		}
		hasAllowedPrimary = true
		if !slices.Contains(candidate.Network(), network) {
			continue
		}
		history := b.probe.LoadURLTestHistoryForGeneration(candidate.Tag(), generation)
		switch adapter.URLTestHistoryStatus(history) {
		case "":
			if strategy == "random" || strategy == "roundrobin" {
				pool = append(pool, candidate)
			} else if firstUnseen == nil {
				firstUnseen = candidate
			}
		case adapter.URLTestStatusUnavailable:
			if strategy == "leastload" {
				b.observe(candidate.Tag(), history)
			}
		case adapter.URLTestStatusAvailable:
			if strategy == "random" || strategy == "roundrobin" {
				pool = append(pool, candidate)
				continue
			}
			result := profileCandidate{outbound: candidate, delay: float64(history.Delay)}
			if strategy == "leastping" {
				if fastest.outbound == nil || compareProfileDelay(result, fastest) < 0 {
					fastest = result
				}
				continue
			}
			if strategy == "leastload" {
				var failureRate float64
				result.delay, result.jitter, failureRate = b.observe(candidate.Tag(), history)
				if b.options.MaxRTT > 0 && time.Duration(history.Delay)*time.Millisecond >= time.Duration(b.options.MaxRTT) ||
					b.options.Tolerance > 0 && failureRate > b.options.Tolerance {
					continue
				}
				if factor, loaded := b.costFactors[candidate.Tag()]; loaded {
					result.jitter *= factor
				}
			}
			observed = append(observed, result)
		}
	}
	switch strategy {
	case "random", "roundrobin":
		if len(pool) != 0 {
			dialed := &b.dialedTCP
			if network == N.NetworkUDP {
				dialed = &b.dialedUDP
			}
			if !advance {
				if slices.Contains(pool, *dialed) {
					return *dialed
				}
				return pool[b.next%uint64(len(pool))]
			}
			if strategy == "random" {
				*dialed = pool[rand.IntN(len(pool))]
			} else {
				*dialed = pool[b.next%uint64(len(pool))]
				b.next++
			}
			return *dialed
		}
	case "leastping":
		if fastest.outbound != nil {
			return fastest.outbound
		}
	case "leastload":
		if selected := b.pickLeastLoad(observed, advance); selected != nil {
			return selected
		}
	}
	hasFallback := hasAllowedPrimary && b.eligible(b.fallback, network)
	// Xray falls back until the observatory has a qualified weighted candidate.
	if firstUnseen != nil && (!hasFallback || len(b.costFactors) == 0) {
		return firstUnseen
	}
	if hasFallback {
		return b.fallback
	}
	return nil
}

func (b *ProfileBalancer) eligible(node adapter.Outbound, network string) bool {
	return node != nil && !b.history.IsExcluded(node.Tag()) && slices.Contains(node.Network(), network)
}

func (b *ProfileBalancer) observe(tag string, result *adapter.URLTestHistory) (delay, jitter, failures float64) {
	window := b.observations[tag]
	if window == nil {
		window = &profileObservations{}
		b.observations[tag] = window
	}
	if len(window.delays) == 0 || !result.Time.Equal(window.time) {
		if len(window.delays) < b.options.Sampling {
			window.delays = append(window.delays, result.Delay)
		} else {
			window.delays[window.next] = result.Delay
			window.next = (window.next + 1) % len(window.delays)
		}
		window.time = result.Time
	}
	var samples, failed int
	var variance float64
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
	return delay, jitter, float64(failed) / float64(len(window.delays))
}

func (b *ProfileBalancer) pickLeastLoad(observed []profileCandidate, advance bool) adapter.Outbound {
	if len(observed) == 0 {
		return nil
	}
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
	if count == 0 {
		return nil
	}
	if advance {
		return observed[rand.IntN(count)].outbound
	}
	return observed[0].outbound
}

func compareProfileDelay(left, right profileCandidate) int {
	if left.delay < right.delay {
		return -1
	}
	if left.delay > right.delay {
		return 1
	}
	return 0
}
