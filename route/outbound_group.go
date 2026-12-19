package route

import (
	"context"
	"io"
	"strings"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing/common"
	E "github.com/sagernet/sing/common/exceptions"
	N "github.com/sagernet/sing/common/network"
)

func resolveOutbound(outbound adapter.Outbound, metadata *adapter.InboundContext) ([]adapter.Outbound, error) {
	network := metadata.Network
	if outbound == nil {
		return nil, E.New("missing outbound")
	}
	chain := []adapter.Outbound{outbound}
	visited := map[adapter.Outbound]bool{outbound: true}
	for {
		group, isGroup := outbound.(adapter.OutboundGroup)
		if !isGroup {
			break
		}
		if _, contextual := group.(adapter.ContextualOutboundGroup); contextual {
			break
		}
		selected := group.Selected(network)
		if selected == nil {
			return nil, E.New(strings.ToUpper(network), " is not supported by outbound: ", group.Tag())
		}
		if visited[selected] {
			return nil, E.New("outbound group cycle at: ", selected.Tag())
		}
		visited[selected] = true
		chain = append(chain, selected)
		outbound = selected
	}
	if !common.Contains(outbound.Network(), network) {
		return nil, E.New(strings.ToUpper(network), " is not supported by outbound: ", outbound.Tag())
	}
	if metadata.DestinationAddressesRouteOnly && !outboundRequiresIP(outbound, metadata) {
		metadata.DestinationAddresses = nil
	}
	return chain, nil
}

func outboundRequiresIP(outbound adapter.Outbound, metadata *adapter.InboundContext) bool {
	switch outbound := outbound.(type) {
	case adapter.FlowOutbound:
		return true
	case adapter.IPOnlyOutbound:
		return outbound.IPOnly(metadata)
	default:
		return false
	}
}

type outboundInterrupt struct {
	io.Closer
	cancel context.CancelFunc
}

func (i outboundInterrupt) Close() error {
	i.cancel()
	return i.Closer.Close()
}

func registerInterrupt(ctx context.Context, chain []adapter.Outbound, network string, closer io.Closer, onClose N.CloseHandlerFunc) (context.Context, N.CloseHandlerFunc, error) {
	if len(chain) < 2 {
		return ctx, onClose, nil
	}
	dialContext, cancel := context.WithCancel(ctx)
	interrupt := outboundInterrupt{Closer: closer, cancel: cancel}
	var removers []func()
	for _, outbound := range chain {
		group, isGroup := outbound.(adapter.OutboundGroup)
		if isGroup {
			removers = append(removers, group.AttachConnection(interrupt))
		}
	}
	if !outboundChainSelected(chain, network) {
		cancel()
		for _, remove := range removers {
			remove()
		}
		return ctx, onClose, E.New("outbound selection changed before dispatch")
	}
	return dialContext, N.AppendClose(onClose, func(error) {
		cancel()
		for _, remove := range removers {
			remove()
		}
	}), nil
}

func outboundChainSelected(chain []adapter.Outbound, network string) bool {
	for i, outbound := range chain[:len(chain)-1] {
		group, isGroup := outbound.(adapter.OutboundGroup)
		if isGroup && group.Selected(network) != chain[i+1] {
			return false
		}
	}
	return true
}

func reportOutboundDialFailure(chain []adapter.Outbound, network string) {
	if len(chain) == 0 {
		return
	}
	leaf := chain[len(chain)-1]
	for _, outbound := range chain[:len(chain)-1] {
		if observer, ok := outbound.(interface {
			SelectedOutboundFailed(network string, selected adapter.Outbound)
		}); ok {
			observer.SelectedOutboundFailed(network, leaf)
		}
	}
}
