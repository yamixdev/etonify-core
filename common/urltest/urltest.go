package urltest

import (
	"context"
	"crypto/tls"
	"math"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/sagernet/sing-anytls"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/common/probe"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-mux"
	"github.com/sagernet/sing-snell"
	"github.com/sagernet/sing/common"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/common/ntp"
	"github.com/sagernet/sing/common/observable"
)

type HistoryStorage struct {
	probeAccess          sync.Mutex
	inFlight             map[ProbeKey]*inFlightProbe
	access               sync.RWMutex
	generation           uint64
	historyRevision      uint64
	historyChanges       []string
	historyChangeStart   uint64
	delayHistory         map[string]networkHistoryEntry
	updateHooks          []*observable.Subscriber[struct{}]
	selectionUpdateHooks []*observable.Subscriber[struct{}]
	externallyManaged    bool
	excludedTags         map[string]struct{}
	eligibilityRevision  uint64
	eligibilityContext   context.Context
	eligibilityCancel    context.CancelFunc
}

const defaultProbeURL = "https://www.gstatic.com/generate_204"
const historyChangeCapacity = 1024

type networkHistoryEntry struct {
	generation uint64
	revision   uint64
	history    adapter.URLTestHistory
}

func NewHistoryStorage() *HistoryStorage {
	return &HistoryStorage{
		delayHistory: make(map[string]networkHistoryEntry),
	}
}

func (s *HistoryStorage) AddUpdateHook(hook *observable.Subscriber[struct{}]) {
	s.access.Lock()
	defer s.access.Unlock()
	s.updateHooks = append(s.updateHooks, hook)
}

// AddSelectionUpdateHook subscribes only to changes that may alter a URLTest
// group's selected outbound. Unlike AddUpdateHook, it is not notified for
// every individual latency result. UI clients can therefore refresh group
// topology and selection without rebuilding a full snapshot for every probe.
func (s *HistoryStorage) AddSelectionUpdateHook(hook *observable.Subscriber[struct{}]) {
	s.access.Lock()
	defer s.access.Unlock()
	s.selectionUpdateHooks = append(s.selectionUpdateHooks, hook)
}

// SetExternallyManaged hands probe scheduling to a graphical client's
// session manager. URLTest groups continue to consume history for routing,
// but do not start their own overlapping startup or periodic probes.
func (s *HistoryStorage) SetExternallyManaged(externallyManaged bool) {
	s.access.Lock()
	s.externallyManaged = externallyManaged
	s.access.Unlock()
}

func (s *HistoryStorage) ExternallyManaged() bool {
	if s == nil {
		return false
	}
	s.access.RLock()
	defer s.access.RUnlock()
	return s.externallyManaged
}

func (s *HistoryStorage) NotifyUpdated() {
	s.access.RLock()
	updateHooks := append([]*observable.Subscriber[struct{}](nil), s.updateHooks...)
	selectionUpdateHooks := append(
		[]*observable.Subscriber[struct{}](nil),
		s.selectionUpdateHooks...,
	)
	s.access.RUnlock()
	notifyUpdated(updateHooks)
	notifyUpdated(selectionUpdateHooks)
}

func (s *HistoryStorage) LoadURLTestHistory(tag string) *adapter.URLTestHistory {
	return s.LoadCurrentURLTestHistory(tag)
}

// LoadFallbackURLTestHistory may return a successful measurement from the
// previous network generation. It is only for temporary routing continuity;
// telemetry and freshness decisions must use LoadCurrentURLTestHistory.
func (s *HistoryStorage) LoadFallbackURLTestHistory(tag string) *adapter.URLTestHistory {
	return s.loadURLTestHistory(tag, nil)
}

// LoadCurrentURLTestHistory returns only measurements made on the current
// network generation. Callers that present telemetry must use this method so
// a Wi-Fi result is never reported as a cellular result after a handover.
func (s *HistoryStorage) LoadCurrentURLTestHistory(tag string) *adapter.URLTestHistory {
	history := s.LoadCurrentURLTestSnapshot(tag)
	if history != nil && history.Status == adapter.URLTestStatusCleared {
		return nil
	}
	return history
}

// LoadCurrentURLTestSnapshot includes invalidation markers so a subscriber
// rejoining the stream can clear measurements it saw before detaching.
func (s *HistoryStorage) LoadCurrentURLTestSnapshot(tag string) *adapter.URLTestHistory {
	if s == nil {
		return nil
	}
	s.access.RLock()
	defer s.access.RUnlock()
	entry, loaded := s.delayHistory[tag]
	if !loaded || entry.generation != s.generation {
		return nil
	}
	historyCopy := entry.history
	return &historyCopy
}

// LoadURLTestHistoryForGeneration reads one entry from a caller-owned
// generation snapshot. It lets selection code make one coherent decision even
// if another network callback arrives while the group is being inspected.
func (s *HistoryStorage) LoadURLTestHistoryForGeneration(tag string, generation uint64) *adapter.URLTestHistory {
	return s.loadURLTestHistory(tag, &generation)
}

func (s *HistoryStorage) loadURLTestHistory(tag string, generation *uint64) *adapter.URLTestHistory {
	if s == nil {
		return nil
	}
	s.access.RLock()
	defer s.access.RUnlock()
	entry, loaded := s.delayHistory[tag]
	if !loaded || entry.history.Status == adapter.URLTestStatusCleared ||
		(generation != nil && (*generation != s.generation || entry.generation != *generation)) {
		return nil
	}
	historyCopy := entry.history
	return &historyCopy
}

func (s *HistoryStorage) DeleteURLTestHistory(tag string) {
	s.access.Lock()
	entry, found := s.delayHistory[tag]
	if !found || entry.history.Status == adapter.URLTestStatusCleared {
		s.access.Unlock()
		return
	}
	if entry.generation == s.generation {
		s.storeLocked(tag, adapter.URLTestHistory{
			Time: entry.history.Time, Status: adapter.URLTestStatusCleared,
		})
	} else {
		delete(s.delayHistory, tag)
	}
	updateHooks := append([]*observable.Subscriber[struct{}](nil), s.updateHooks...)
	s.access.Unlock()
	notifyUpdated(updateHooks)
}

func (s *HistoryStorage) StoreURLTestHistory(tag string, history *adapter.URLTestHistory) {
	if history == nil {
		s.DeleteURLTestHistory(tag)
		return
	}
	historyCopy := *history
	s.access.Lock()
	s.storeLocked(tag, historyCopy)
	updateHooks := append([]*observable.Subscriber[struct{}](nil), s.updateHooks...)
	s.access.Unlock()
	notifyUpdated(updateHooks)
}

// Generation scopes measurements to one network. A probe captures it before
// dialing; results from an earlier network cannot overwrite current history.
func (s *HistoryStorage) Generation() uint64 {
	if s == nil {
		return 0
	}
	s.access.RLock()
	defer s.access.RUnlock()
	return s.generation
}

func (s *HistoryStorage) ResetNetwork() {
	if s == nil {
		return
	}
	s.access.Lock()
	s.generation++
	s.historyChangeStart = s.historyRevision
	for tag, entry := range s.delayHistory {
		if entry.history.Status == adapter.URLTestStatusCleared {
			delete(s.delayHistory, tag)
		}
	}
	hooks := append([]*observable.Subscriber[struct{}](nil), s.updateHooks...)
	s.access.Unlock()
	notifyUpdated(hooks)
}

func (s *HistoryStorage) StoreForGeneration(generation uint64, tag string, history *adapter.URLTestHistory) bool {
	if s == nil || history == nil {
		return false
	}
	s.access.Lock()
	if generation != s.generation || s.excludedLocked(tag) {
		s.access.Unlock()
		return false
	}
	historyCopy := *history
	s.storeLocked(tag, historyCopy)
	hooks := append([]*observable.Subscriber[struct{}](nil), s.updateHooks...)
	s.access.Unlock()
	notifyUpdated(hooks)
	return true
}

func (s *HistoryStorage) storeLocked(tag string, measurement adapter.URLTestHistory) {
	entry, found := s.delayHistory[tag]
	if found && entry.generation == s.generation && entry.history == measurement {
		return
	}
	s.historyRevision++
	s.delayHistory[tag] = networkHistoryEntry{
		generation: s.generation, revision: s.historyRevision, history: measurement,
	}
	slot := (s.historyRevision - 1) % historyChangeCapacity
	if slot == uint64(len(s.historyChanges)) {
		s.historyChanges = append(s.historyChanges, tag)
	} else {
		s.historyChanges[slot] = tag
	}
	if s.historyRevision-s.historyChangeStart > historyChangeCapacity {
		s.historyChangeStart = s.historyRevision - historyChangeCapacity
	}
}

func (s *HistoryStorage) HistoryVersion() (generation, revision uint64) {
	s.access.RLock()
	defer s.access.RUnlock()
	return s.generation, s.historyRevision
}

// VisitHistoryChanges reports current measurements and invalidations recorded
// after a snapshot.
// The callback runs under the read lock and must not call back into storage.
func (s *HistoryStorage) VisitHistoryChanges(generation, revision uint64, visit func(string, adapter.URLTestHistory)) uint64 {
	s.access.RLock()
	defer s.access.RUnlock()
	if s.generation != generation || revision >= s.historyRevision {
		return revision
	}
	if revision < s.historyChangeStart {
		// A slow consumer may have missed more updates than the journal holds.
		for tag, entry := range s.delayHistory {
			if entry.generation == generation && entry.revision > revision {
				visit(tag, entry.history)
			}
		}
		return s.historyRevision
	}
	for change := revision + 1; change <= s.historyRevision; change++ {
		tag := s.historyChanges[(change-1)%historyChangeCapacity]
		if entry, found := s.delayHistory[tag]; found && entry.revision == change {
			visit(tag, entry.history)
		}
	}
	return s.historyRevision
}

func notifyUpdated(updateHooks []*observable.Subscriber[struct{}]) {
	for _, updateHook := range updateHooks {
		updateHook.Emit(struct{}{})
	}
}

func (s *HistoryStorage) Close() error {
	s.access.Lock()
	defer s.access.Unlock()
	if s.eligibilityCancel != nil {
		s.eligibilityCancel()
	}
	s.updateHooks = nil
	s.selectionUpdateHooks = nil
	return nil
}

func URLTest(ctx context.Context, link string, detour N.Dialer) (uint16, error) {
	probeSession := probe.NewURLTestSession()
	ctx = probe.WithURLTest(ctx, probeSession)
	for {
		delay, err := urlTestAttempt(ctx, link, detour)
		if err == nil {
			probeSession.Success()
			return delay, nil
		}
		if probeSession.Next(err) {
			continue
		}
		probeSession.Failure(err)
		return 0, err
	}
}

func urlTestAttempt(ctx context.Context, link string, detour N.Dialer) (uint16, error) {
	multiplexOutbound, isMultiplexOutbound := common.Cast[adapter.OutboundWithMultiplex](detour)
	if isMultiplexOutbound && multiplexOutbound.MultiplexEnabled() {
		warmContext := adapter.ContextWithKeepSession(ctx)
		warmContext = mux.ContextWithKeepSession(warmContext)
		warmContext = anytls.ContextWithKeepSession(warmContext)
		warmContext = contextWithQUICKeepSession(warmContext)
		warmContext = snell.ContextWithKeepSession(warmContext)
		_, err := urlTest(warmContext, link, detour)
		if err != nil {
			return 0, err
		}
	}
	return urlTest(ctx, link, detour)
}

func urlTest(ctx context.Context, link string, detour N.Dialer) (t uint16, err error) {
	if link == "" {
		link = defaultProbeURL
	}
	linkURL, err := url.Parse(link)
	if err != nil {
		return
	}
	hostname := linkURL.Hostname()
	port := linkURL.Port()
	if port == "" {
		switch linkURL.Scheme {
		case "http":
			port = "80"
		case "https":
			port = "443"
		}
	}

	start := time.Now()
	instance, err := detour.DialContext(ctx, "tcp", M.ParseSocksaddrHostPortStr(hostname, port))
	if err != nil {
		return
	}
	defer instance.Close()
	if N.NeedHandshakeForWrite(instance) {
		start = time.Now()
	}
	req, err := http.NewRequest(http.MethodHead, link, nil)
	if err != nil {
		return
	}
	client := http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return instance, nil
			},
			TLSClientConfig: &tls.Config{
				Time:    ntp.TimeFuncFromContext(ctx),
				RootCAs: adapter.RootPoolFromContext(ctx),
			},
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Timeout: C.TCPTimeout,
	}
	defer client.CloseIdleConnections()
	resp, err := client.Do(req.WithContext(ctx))
	if err != nil {
		return
	}
	resp.Body.Close()
	t = measuredDelay(time.Since(start))
	return
}

func measuredDelay(elapsed time.Duration) uint16 {
	// Zero is reserved for an unsuccessful test or a missing measurement.
	return uint16(min(max(elapsed.Milliseconds(), 1), math.MaxUint16))
}
