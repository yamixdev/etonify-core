package group

import (
	"context"
	"errors"
	"io"
	"net"
	"slices"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/common/urltest"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing-box/route/rule"
	E "github.com/sagernet/sing/common/exceptions"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"
)

func RegisterProfile(registry *outbound.Registry) {
	outbound.Register[option.ProfileOutboundOptions](registry, C.TypeProfile, NewProfile)
}

var (
	_ adapter.ContextualOutboundGroup = (*Profile)(nil)
	_ adapter.Referrer                = (*Profile)(nil)
)

type contextualGroup struct{}

func (contextualGroup) UsesDialContextSelection() {}

func (contextualGroup) AttachConnection(io.Closer) func() {
	// An individual flow retains its outbound. The outer selector owns
	// connection interruption when the user changes profiles.
	return func() {}
}

type profileRule struct {
	matcher adapter.Rule
	target  string
}

type Profile struct {
	outbound.Adapter
	contextualGroup
	manager    adapter.OutboundManager
	history    *urltest.HistoryStorage
	defaultTag string
	rules      []profileRule
	targets    map[string]adapter.Outbound
}

func NewProfile(ctx context.Context, _ adapter.Router, logger log.ContextLogger, tag string, options option.ProfileOutboundOptions) (adapter.Outbound, error) {
	if options.Default == "" {
		return nil, E.New("profile requires a default outbound")
	}
	dependencies := []string{options.Default}
	rules := make([]profileRule, 0, len(options.Rules))
	for i, ruleOptions := range options.Rules {
		action := ruleOptions.DefaultOptions.RuleAction
		if ruleOptions.Type == C.RuleTypeLogical {
			action = ruleOptions.LogicalOptions.RuleAction
		}
		target := action.RouteOptions.Outbound
		if target == "" || (action.Action != "" && action.Action != C.RuleActionTypeRoute) ||
			action.RouteOptions.RawRouteOptionsActionOptions != (option.RawRouteOptionsActionOptions{}) {
			return nil, E.New("profile rule ", i, " requires a plain outbound action")
		}
		matcher, err := rule.NewRule(ctx, logger, ruleOptions, true)
		if err != nil {
			return nil, E.Cause(err, "profile rule ", i)
		}
		rules = append(rules, profileRule{matcher: matcher, target: target})
		if !slices.Contains(dependencies, target) {
			dependencies = append(dependencies, target)
		}
	}
	return &Profile{
		Adapter:    outbound.NewAdapter(C.TypeProfile, tag, []string{N.NetworkTCP, N.NetworkUDP}, dependencies),
		manager:    service.FromContext[adapter.OutboundManager](ctx),
		history:    service.PtrFromContext[urltest.HistoryStorage](ctx),
		defaultTag: options.Default,
		rules:      rules,
	}, nil
}

func (p *Profile) Start(stage adapter.StartStage, _ *adapter.Scope) error {
	if stage != adapter.StartStateStart {
		return nil
	}
	p.targets = make(map[string]adapter.Outbound, len(p.Dependencies()))
	for _, tag := range p.Dependencies() {
		target, loaded := p.manager.Outbound(tag)
		if !loaded {
			return E.New("profile outbound not found: ", tag)
		}
		p.targets[tag] = target
	}
	for i, entry := range p.rules {
		if err := entry.matcher.Start(); err != nil {
			return E.Cause(err, "start profile rule ", i)
		}
	}
	return nil
}

func (p *Profile) Close() error {
	var err error
	for _, entry := range p.rules {
		err = errors.Join(err, entry.matcher.Close())
	}
	return err
}

func (p *Profile) All() []string                    { return p.Dependencies() }
func (p *Profile) References() ([]string, []string) { return p.Dependencies(), nil }

func (p *Profile) Selected(network string) adapter.Outbound {
	return p.match(&adapter.InboundContext{Network: network})
}

func (p *Profile) match(metadata *adapter.InboundContext) adapter.Outbound {
	tag := p.defaultTag
	for _, entry := range p.rules {
		metadata.ResetRuleCache()
		if entry.matcher.Match(metadata) {
			tag = entry.target
			break
		}
	}
	target := p.targets[tag]
	if target == nil || p.history.IsExcluded(tag) || !slices.Contains(target.Network(), metadata.Network) {
		return nil
	}
	return target
}

func (p *Profile) targetFor(ctx context.Context, network string, destination M.Socksaddr) adapter.Outbound {
	var metadata adapter.InboundContext
	if existing := adapter.ContextFrom(ctx); existing != nil {
		metadata = *existing
		if metadata.Domain == "" {
			metadata.Domain = metadata.Destination.Fqdn
		}
	}
	metadata.Network = network
	metadata.Destination = destination
	return p.match(&metadata)
}

func (p *Profile) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	target := p.targetFor(ctx, network, destination)
	if target == nil {
		return nil, E.New("profile has no available ", network, " route: ", p.Tag())
	}
	return target.DialContext(ctx, network, destination)
}

func (p *Profile) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	target := p.targetFor(ctx, N.NetworkUDP, destination)
	if target == nil {
		return nil, E.New("profile has no available UDP route: ", p.Tag())
	}
	return target.ListenPacket(ctx, destination)
}
