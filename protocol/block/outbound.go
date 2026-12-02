package block

import (
	"context"
	"net"
	"syscall"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/outbound"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	R "github.com/sagernet/sing-box/route/rule"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

func RegisterOutbound(registry *outbound.Registry) {
	outbound.Register[option.StubOptions](registry, C.TypeBlock, New)
}

type Outbound struct {
	outbound.Adapter
	logger logger.ContextLogger
}

func New(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag string, _ option.StubOptions) (adapter.Outbound, error) {
	return &Outbound{
		Adapter: outbound.NewAdapter(C.TypeBlock, tag, []string{N.NetworkTCP, N.NetworkUDP}, nil),
		logger:  logger,
	}, nil
}

func (h *Outbound) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	return nil, h.reject(ctx, N.NetworkName(network))
}

func (h *Outbound) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	return nil, h.reject(ctx, N.NetworkUDP)
}

func (h *Outbound) reject(ctx context.Context, network string) error {
	if metadata := adapter.ContextFrom(ctx); metadata != nil && len(metadata.OutboundChain) > 0 {
		outbound := metadata.OutboundChain[len(metadata.OutboundChain)-1]
		if outbound != nil && outbound.Tag() != h.Tag() {
			h.logger.DebugContext(ctx, "routing policy blocked ", network, " via outbound/",
				outbound.Type(), "[", outbound.Tag(), "], rule target block[", h.Tag(), "]")
			return &R.RejectedError{Cause: syscall.EPERM}
		}
	}
	h.logger.DebugContext(ctx, "routing policy blocked ", network, " via outbound/block[", h.Tag(), "]")
	return &R.RejectedError{Cause: syscall.EPERM}
}
