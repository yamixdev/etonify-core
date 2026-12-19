package group

import (
	"context"
	"io"
	"net"
	"sync"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/common/interrupt"
	"github.com/sagernet/sing-box/common/urltest"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"
)

func RegisterSelector(registry *outbound.Registry) {
	outbound.Register[option.SelectorOutboundOptions](registry, C.TypeSelector, NewSelector)
}

var (
	_ adapter.OutboundGroup = (*Selector)(nil)
	_ adapter.Referrer      = (*Selector)(nil)
)

type Selector struct {
	outbound.Adapter
	ctx                          context.Context
	outbound                     adapter.OutboundManager
	logger                       logger.ContextLogger
	tags                         []string
	defaultTag                   string
	outbounds                    map[string]adapter.Outbound
	selected                     common.TypedValue[adapter.Outbound]
	selectionCommandAccess       sync.Mutex
	selectionAccess              sync.Mutex
	selectionGeneration          uint64
	history                      *urltest.HistoryStorage
	interruptGroup               *interrupt.Group
	interruptExternalConnections bool
}

func NewSelector(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag string, options option.SelectorOutboundOptions) (adapter.Outbound, error) {
	outbound := &Selector{
		Adapter:                      outbound.NewAdapter(C.TypeSelector, tag, nil, options.Outbounds),
		ctx:                          ctx,
		outbound:                     service.FromContext[adapter.OutboundManager](ctx),
		logger:                       logger,
		tags:                         options.Outbounds,
		defaultTag:                   options.Default,
		outbounds:                    make(map[string]adapter.Outbound),
		history:                      service.PtrFromContext[urltest.HistoryStorage](ctx),
		interruptGroup:               interrupt.NewGroup(),
		interruptExternalConnections: options.InterruptExistConnections,
	}
	if len(outbound.tags) == 0 {
		return nil, E.New("missing tags")
	}
	tagSet := make(map[string]struct{}, len(outbound.tags))
	for _, tag := range outbound.tags {
		_, loaded := tagSet[tag]
		if loaded {
			return nil, E.New("duplicate tag: ", tag)
		}
		tagSet[tag] = struct{}{}
	}
	return outbound, nil
}

func (s *Selector) Network() []string {
	selected := s.selected.Load()
	if selected == nil {
		return []string{N.NetworkTCP, N.NetworkUDP}
	}
	return selected.Network()
}

func (s *Selector) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	if stage != adapter.StartStateStart {
		return nil
	}
	for i, tag := range s.tags {
		detour, loaded := s.outbound.Outbound(tag)
		if !loaded {
			return E.New("outbound ", i, " not found: ", tag)
		}
		s.outbounds[tag] = detour
	}

	if s.Tag() != "" {
		cacheFile := service.FromContext[adapter.CacheFile](s.ctx)
		if cacheFile != nil {
			selected := cacheFile.LoadSelected(s.Tag())
			if selected != "" {
				detour, loaded := s.outbounds[selected]
				if loaded {
					s.selected.Store(detour)
					return nil
				}
			}
		}
	}

	if s.defaultTag != "" {
		detour, loaded := s.outbounds[s.defaultTag]
		if !loaded {
			return E.New("default outbound not found: ", s.defaultTag)
		}
		s.selected.Store(detour)
		return nil
	}

	s.selected.Store(s.outbounds[s.tags[0]])
	return nil
}

func (s *Selector) All() []string {
	return s.tags
}

func (s *Selector) Selected(network string) adapter.Outbound {
	return s.selected.Load()
}

func (s *Selector) AttachConnection(closer io.Closer) func() {
	s.selectionAccess.Lock()
	defer s.selectionAccess.Unlock()
	return s.interruptGroup.Add(closer, true)
}

func (s *Selector) References() ([]string, []string) {
	selected := s.selected.Load()
	if selected == nil {
		return s.tags[:1], nil
	}
	return []string{selected.Tag()}, nil
}

func (s *Selector) SelectOutbound(tag string) bool {
	detour, loaded := s.outbounds[tag]
	if !loaded {
		return false
	}
	s.selectionCommandAccess.Lock()
	defer s.selectionCommandAccess.Unlock()
	// Keep attachment and selection atomic, then allow new traffic while old
	// connections close and the choice is saved.
	s.selectionAccess.Lock()
	if s.selected.Load() == detour {
		s.selectionAccess.Unlock()
		return true
	}
	closers := s.interruptGroup.Detach(s.interruptExternalConnections)
	s.selected.Store(detour)
	s.selectionGeneration++
	s.selectionAccess.Unlock()
	for _, closer := range closers {
		_ = closer.Close()
	}
	if s.Tag() != "" {
		cacheFile := service.FromContext[adapter.CacheFile](s.ctx)
		if cacheFile != nil {
			err := cacheFile.StoreSelected(s.Tag(), tag)
			if err != nil {
				s.logger.Error("store selected: ", err)
			}
		}
	}
	if s.history != nil {
		s.history.NotifyUpdated()
	}
	return true
}

func (s *Selector) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	outbound, generation := s.dialSelection()
	conn, err := outbound.DialContext(ctx, network, destination)
	if err != nil {
		return nil, err
	}
	external := interrupt.IsExternalConnectionFromContext(ctx)
	s.selectionAccess.Lock()
	if generation == s.selectionGeneration || (external && !s.interruptExternalConnections) {
		tracked := s.interruptGroup.NewConn(conn, external)
		s.selectionAccess.Unlock()
		return tracked, nil
	}
	s.selectionAccess.Unlock()
	_ = conn.Close()
	return nil, net.ErrClosed
}

func (s *Selector) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	outbound, generation := s.dialSelection()
	conn, err := outbound.ListenPacket(ctx, destination)
	if err != nil {
		return nil, err
	}
	external := interrupt.IsExternalConnectionFromContext(ctx)
	s.selectionAccess.Lock()
	if generation == s.selectionGeneration || (external && !s.interruptExternalConnections) {
		tracked := s.interruptGroup.NewPacketConn(conn, external)
		s.selectionAccess.Unlock()
		return tracked, nil
	}
	s.selectionAccess.Unlock()
	_ = conn.Close()
	return nil, net.ErrClosed
}

func (s *Selector) dialSelection() (adapter.Outbound, uint64) {
	s.selectionAccess.Lock()
	defer s.selectionAccess.Unlock()
	return s.selected.Load(), s.selectionGeneration
}

func RealTag(detour adapter.Outbound, network string) string {
	visited := make(map[adapter.Outbound]bool)
	for detour != nil {
		if visited[detour] {
			return ""
		}
		visited[detour] = true
		group, isGroup := detour.(adapter.OutboundGroup)
		if !isGroup {
			return detour.Tag()
		}
		detour = group.Selected(network)
	}
	return ""
}
