package daemon

import (
	"context"
	"errors"
	"io"
	"net"
	neturl "net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/common/probe"
	"github.com/sagernet/sing-box/common/urltest"
	E "github.com/sagernet/sing/common/exceptions"
	N "github.com/sagernet/sing/common/network"

	"google.golang.org/protobuf/types/known/emptypb"
)

const (
	defaultURLTestTimeout        = 5 * time.Second
	minimumURLTestTimeout        = 500 * time.Millisecond
	maximumURLTestTimeout        = 30 * time.Second
	defaultURLTestDeadline       = 30 * time.Second
	maximumURLTestDeadline       = 2 * time.Minute
	defaultURLTestConcurrency    = 10
	backgroundURLTestConcurrency = 4
	maximumURLTestConcurrency    = 16
)

const (
	urlTestModeBackground = "background"
	urlTestModeManual     = "manual"
	urlTestModeTargeted   = "targeted"
)

type urlTestSession struct {
	access               sync.Mutex
	id                   uint64
	instance             *Instance
	cancel               context.CancelFunc
	queue                *urlTestQueue
	networkGeneration    uint64
	logicalSessionID     string
	physicalNetworkEpoch uint64
	full                 bool
	ctx                  context.Context
	completed            bool // guarded by urlTestSessionAccess
	groupTag             string
	targetTag            string
	mode                 string
	total                int
	completedCount       int
	availableCount       int
	unavailableCount     int
	cancelReason         string
	suppressedTags       map[string]struct{}
}

type urlTestSessionOptions struct {
	link        string
	timeout     time.Duration
	deadline    time.Duration
	concurrency int
	mode        string
}

type urlTestTarget struct {
	tag      string
	outbound adapter.Outbound
}

type urlTestProbe func(context.Context, string, adapter.Outbound) (uint16, error)
type urlTestTargetProbe func(context.Context, urlTestTarget) (uint16, error)
type urlTestResultHandler func(urlTestTarget, uint16, error)

func (s *StartedService) startURLTest(request *URLTestRequest) (*emptypb.Empty, error) {
	if request == nil {
		return nil, E.New("missing URL test request")
	}
	groupTag := strings.TrimSpace(request.OutboundTag)
	if groupTag == "" {
		return nil, E.New("missing outbound group tag")
	}
	options := normalizeURLTestOptions(request)
	if err := validateURLTestLink(options.link); err != nil {
		return nil, err
	}

	s.serviceAccess.RLock()
	if s.serviceStatus.Status != ServiceStatus_STARTED || s.instance == nil {
		s.serviceAccess.RUnlock()
		return nil, os.ErrInvalid
	}
	boxService := s.instance
	targets, err := resolveURLTestTargetsForRequest(boxService, request)
	if err != nil {
		s.serviceAccess.RUnlock()
		return nil, err
	}
	var sessionContext context.Context
	var cancel context.CancelFunc
	if options.deadline > 0 {
		sessionContext, cancel = context.WithTimeout(boxService.ctx, options.deadline)
	} else {
		sessionContext, cancel = context.WithCancel(boxService.ctx)
	}

	sessionKey := groupTag
	targetTag := strings.TrimSpace(request.TargetOutboundTag)
	isTargeted := targetTag != "" && len(targets) == 1
	if isTargeted {
		sessionKey = groupTag + "\x00target\x00" + targets[0].tag
	}

	s.urlTestSessionAccess.Lock()
	if isTargeted {
		if existingFull := s.urlTestSessions[groupTag]; existingFull != nil &&
			existingFull.instance == boxService && existingFull.full &&
			existingFull.ctx.Err() == nil && existingFull.networkGeneration == boxService.urlTestHistoryStorage.Generation() {

			if !request.Force && existingFull.queue != nil && existingFull.queue.prioritize(targets[0].tag) {
				// The full session owns this leaf. A tap only promotes a queued
				// target; claimed/completed targets join the existing work.
				s.urlTestSessionAccess.Unlock()
				s.serviceAccess.RUnlock()
				cancel()
				return &emptypb.Empty{}, nil
			}
			if request.Force {
				if existingFull.queue != nil {
					existingFull.queue.remove(targets[0].tag)
				}
				existingFull.suppress(targets[0].tag)
			}
		}
	}
	if existing := s.urlTestSessions[sessionKey]; existing != nil {
		if existing.instance == boxService && !request.Force &&
			(existing.ctx.Err() == nil || (existing.completed && isTargeted)) &&
			existing.networkGeneration == boxService.urlTestHistoryStorage.Generation() {
			s.urlTestSessionAccess.Unlock()
			s.serviceAccess.RUnlock()
			cancel()
			return &emptypb.Empty{}, nil
		}
		existing.cancel()
	}
	s.urlTestSessionSequence++
	session := &urlTestSession{
		id:                   s.urlTestSessionSequence,
		instance:             boxService,
		cancel:               cancel,
		queue:                newURLTestQueue(targets),
		networkGeneration:    boxService.urlTestHistoryStorage.Generation(),
		logicalSessionID:     strings.TrimSpace(request.LogicalSessionId),
		physicalNetworkEpoch: request.PhysicalNetworkEpoch,
		full:                 !isTargeted,
		ctx:                  sessionContext,
		groupTag:             groupTag,
		targetTag:            targetTag,
		mode:                 options.mode,
		total:                len(targets),
	}
	s.urlTestSessions[sessionKey] = session
	s.urlTestSessionAccess.Unlock()
	s.serviceAccess.RUnlock()

	s.emitURLTestSession(session, "running", "")
	go s.runURLTestSession(sessionContext, sessionKey, groupTag, session, targets, options)
	return &emptypb.Empty{}, nil
}

func normalizeURLTestOptions(request *URLTestRequest) urlTestSessionOptions {
	mode := strings.ToLower(strings.TrimSpace(request.Mode))
	if strings.TrimSpace(request.TargetOutboundTag) != "" {
		mode = urlTestModeTargeted
	} else if mode != urlTestModeManual && mode != urlTestModeBackground {
		mode = urlTestModeBackground
	}
	timeout := clampDuration(
		durationFromMilliseconds(request.TimeoutMillis, defaultURLTestTimeout),
		minimumURLTestTimeout,
		maximumURLTestTimeout,
	)
	var deadline time.Duration
	if mode != urlTestModeManual {
		deadline = clampDuration(
			durationFromMilliseconds(request.DeadlineMillis, defaultURLTestDeadline),
			timeout,
			maximumURLTestDeadline,
		)
	}
	concurrency := int(request.Concurrency)
	if concurrency <= 0 {
		if mode == urlTestModeBackground {
			concurrency = backgroundURLTestConcurrency
		} else {
			concurrency = defaultURLTestConcurrency
		}
	} else if concurrency > maximumURLTestConcurrency {
		concurrency = maximumURLTestConcurrency
	}
	if mode == urlTestModeTargeted {
		concurrency = 1
	}
	return urlTestSessionOptions{
		link:        strings.TrimSpace(request.UrlTestUrl),
		timeout:     timeout,
		deadline:    deadline,
		concurrency: concurrency,
		mode:        mode,
	}
}

func durationFromMilliseconds(value int32, fallback time.Duration) time.Duration {
	if value <= 0 {
		return fallback
	}
	return time.Duration(value) * time.Millisecond
}

func clampDuration(value time.Duration, minimum time.Duration, maximum time.Duration) time.Duration {
	if value < minimum {
		return minimum
	}
	if value > maximum {
		return maximum
	}
	return value
}

func validateURLTestLink(link string) error {
	if link == "" {
		return nil
	}
	parsed, err := neturl.Parse(link)
	if err != nil {
		return E.Cause(err, "invalid URL test URL")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return E.New("URL test URL must use http or https")
	}
	if parsed.Hostname() == "" {
		return E.New("URL test URL must contain a host")
	}
	return nil
}

func resolveURLTestTargets(boxService *Instance, groupTag string, targetTag string, priorityTag string, excludeTag string) ([]urlTestTarget, error) {
	outboundManager := boxService.outboundManager
	rootOutbound, loaded := outboundManager.Outbound(groupTag)
	if !loaded {
		return nil, E.New("outbound group not found: ", groupTag)
	}
	rootGroup, isGroup := rootOutbound.(adapter.OutboundGroup)
	if !isGroup {
		return nil, E.New("outbound is not a group: ", groupTag)
	}

	targets, err := collectConcreteURLTestTargets(outboundManager, rootGroup.All())
	if err != nil {
		return nil, err
	}
	eligibleTargets := targets[:0]
	for _, target := range targets {
		if !boxService.urlTestHistoryStorage.IsExcluded(target.tag) {
			eligibleTargets = append(eligibleTargets, target)
		}
	}
	targets = eligibleTargets

	if excludeTag != "" {
		excluded := make(map[string]bool)
		if excludeOutbound, found := outboundManager.Outbound(excludeTag); found {
			if excludeGroup, groupFound := excludeOutbound.(adapter.OutboundGroup); groupFound {
				excludeTargets, collectErr := collectConcreteURLTestTargets(outboundManager, excludeGroup.All())
				if collectErr != nil {
					return nil, collectErr
				}
				for _, excludeTarget := range excludeTargets {
					excluded[excludeTarget.tag] = true
				}
			} else {
				excluded[excludeOutbound.Tag()] = true
			}
		}
		if len(excluded) > 0 {
			filtered := targets[:0]
			for _, candidate := range targets {
				if !excluded[candidate.tag] {
					filtered = append(filtered, candidate)
				}
			}
			targets = filtered
		}
	}

	// A bounded session may not reach every member of a very large profile.
	// Put never-tested and oldest-tested leaves first so repeated runs make
	// forward progress instead of starving the same tail forever.
	prioritizeURLTestTargets(targets, boxService.urlTestHistoryStorage)
	memberIndex := indexURLTestTargets(targets)

	if targetTag != "" {
		targetOutbound, resolveErr := resolveSelectedURLTestOutbound(outboundManager, targetTag)
		if resolveErr != nil {
			return nil, resolveErr
		}
		index, isMember := memberIndex[targetOutbound.Tag()]
		if !isMember {
			return nil, E.New("target outbound is not a member of group ", groupTag, ": ", targetTag)
		}
		return []urlTestTarget{targets[index]}, nil
	}

	if priorityTag != "" {
		if priorityOutbound, resolveErr := resolveSelectedURLTestOutbound(outboundManager, priorityTag); resolveErr == nil {
			if index, isMember := memberIndex[priorityOutbound.Tag()]; isMember && index > 0 {
				priorityTarget := targets[index]
				copy(targets[1:index+1], targets[:index])
				targets[0] = priorityTarget
			}
		}
	}
	if len(targets) == 0 {
		return nil, E.New("outbound group has no testable members: ", groupTag)
	}
	return targets, nil
}

// resolveURLTestTargetsForRequest keeps the existing group and priority rules,
// then limits a resumed run to concrete leaves still pending in the caller's
// logical session. An empty include list intentionally means the legacy full
// group test, so callers with no pending tags must finish locally.
func resolveURLTestTargetsForRequest(boxService *Instance, request *URLTestRequest) ([]urlTestTarget, error) {
	targets, err := resolveURLTestTargets(
		boxService,
		strings.TrimSpace(request.OutboundTag),
		strings.TrimSpace(request.TargetOutboundTag),
		strings.TrimSpace(request.PriorityOutboundTag),
		strings.TrimSpace(request.ExcludeOutboundTag),
	)
	if err != nil || len(request.IncludeOutboundTags) == 0 {
		return targets, err
	}
	wanted := make(map[string]struct{}, len(request.IncludeOutboundTags))
	for _, rawTag := range request.IncludeOutboundTags {
		tag := strings.TrimSpace(rawTag)
		if tag == "" {
			return nil, E.New("empty included outbound tag")
		}
		wanted[tag] = struct{}{}
	}
	filtered := make([]urlTestTarget, 0, len(wanted))
	for _, target := range targets {
		if _, ok := wanted[target.tag]; ok {
			filtered = append(filtered, target)
			delete(wanted, target.tag)
		}
	}
	if len(wanted) != 0 {
		for tag := range wanted {
			return nil, E.New("included outbound is not a concrete member of group ", request.OutboundTag, ": ", tag)
		}
	}
	return filtered, nil
}

func prioritizeURLTestTargets(targets []urlTestTarget, history *urltest.HistoryStorage) {
	if len(targets) < 2 || history == nil {
		return
	}
	historyTimes := make(map[string]time.Time, len(targets))
	for _, target := range targets {
		entry := history.LoadCurrentURLTestHistory(target.tag)
		if entry != nil {
			historyTimes[target.tag] = entry.Time
		}
	}
	sort.SliceStable(targets, func(leftIndex, rightIndex int) bool {
		leftTime := historyTimes[targets[leftIndex].tag]
		rightTime := historyTimes[targets[rightIndex].tag]
		leftMissing := leftTime.IsZero()
		rightMissing := rightTime.IsZero()
		if leftMissing != rightMissing {
			return leftMissing
		}
		if leftMissing {
			return false
		}
		return leftTime.Before(rightTime)
	})
}

func indexURLTestTargets(targets []urlTestTarget) map[string]int {
	index := make(map[string]int, len(targets))
	for targetIndex, target := range targets {
		index[target.tag] = targetIndex
	}
	return index
}

func collectConcreteURLTestTargets(outboundManager adapter.OutboundManager, tags []string) ([]urlTestTarget, error) {
	seen := make(map[string]bool)
	visiting := make(map[string]bool)
	var targets []urlTestTarget
	var visit func(string) error
	visit = func(tag string) error {
		outbound, loaded := outboundManager.Outbound(tag)
		if !loaded {
			return E.New("outbound not found: ", tag)
		}
		if outboundGroup, isGroup := outbound.(adapter.OutboundGroup); isGroup {
			if visiting[tag] {
				return E.New("cyclic outbound group reference: ", tag)
			}
			visiting[tag] = true
			for _, childTag := range outboundGroup.All() {
				if err := visit(childTag); err != nil {
					return err
				}
			}
			delete(visiting, tag)
			return nil
		}
		realTag := outbound.Tag()
		if seen[realTag] {
			return nil
		}
		seen[realTag] = true
		targets = append(targets, urlTestTarget{tag: realTag, outbound: outbound})
		return nil
	}
	for _, tag := range tags {
		if err := visit(tag); err != nil {
			return nil, err
		}
	}
	return targets, nil
}

func resolveSelectedURLTestOutbound(outboundManager adapter.OutboundManager, tag string) (adapter.Outbound, error) {
	visited := make(map[string]bool)
	for {
		outbound, loaded := outboundManager.Outbound(tag)
		if !loaded {
			return nil, E.New("outbound not found: ", tag)
		}
		outboundGroup, isGroup := outbound.(adapter.OutboundGroup)
		if !isGroup {
			return outbound, nil
		}
		if visited[tag] {
			return nil, E.New("cyclic outbound group selection: ", tag)
		}
		visited[tag] = true
		selected := outboundGroup.Selected(N.NetworkTCP)
		if selected == nil {
			return nil, E.New("outbound group has no selected member: ", outboundGroup.Tag())
		}
		tag = strings.TrimSpace(selected.Tag())
		if tag == "" {
			return nil, E.New("outbound group has no selected member: ", outboundGroup.Tag())
		}
	}
}

func (s *StartedService) runURLTestSession(ctx context.Context, sessionKey string, groupTag string, session *urlTestSession, targets []urlTestTarget, options urlTestSessionOptions) {
	s.runURLTestSessionWithProbe(ctx, sessionKey, groupTag, session, targets, options,
		func(probeContext context.Context, link string, outbound adapter.Outbound) (uint16, error) {
			return urltest.URLTest(probeContext, link, outbound)
		})
}

type urlTestProfileProbe struct {
	link      string
	timeout   time.Duration
	observers []adapter.URLTestProfileObserver
}

func activeURLTestProfileProbes(manager adapter.OutboundManager, rootTag string) map[string][]urlTestProfileProbe {
	probes := make(map[string][]urlTestProfileProbe)
	seen := make(map[string]bool)
	var visit func(adapter.Outbound)
	visit = func(outbound adapter.Outbound) {
		if outbound == nil || seen[outbound.Tag()] {
			return
		}
		seen[outbound.Tag()] = true
		if observer, ok := outbound.(adapter.URLTestProfileObserver); ok {
			tags, link, timeout := observer.URLTestProfileProbe()
			leaves, err := collectConcreteURLTestTargets(manager, tags)
			if err != nil {
				return
			}
			for _, leaf := range leaves {
				checks := probes[leaf.tag]
				shared := false
				for i := range checks {
					if checks[i].link == link && checks[i].timeout == timeout {
						checks[i].observers = append(checks[i].observers, observer)
						shared = true
						break
					}
				}
				if !shared {
					probes[leaf.tag] = append(checks, urlTestProfileProbe{
						link: link, timeout: timeout, observers: []adapter.URLTestProfileObserver{observer},
					})
				}
			}
			return
		}
		if profile, ok := outbound.(adapter.ContextualOutboundGroup); ok {
			// Different rules inside a profile may use different balancers.
			for _, tag := range profile.All() {
				child, _ := manager.Outbound(tag)
				visit(child)
			}
		} else if group, ok := outbound.(adapter.OutboundGroup); ok {
			visit(group.Selected(N.NetworkTCP))
			visit(group.Selected(N.NetworkUDP))
		}
	}
	root, _ := manager.Outbound(rootTag)
	visit(root)
	return probes
}

func (s *StartedService) runURLTestSessionWithProbe(ctx context.Context, sessionKey string, groupTag string, session *urlTestSession, targets []urlTestTarget, options urlTestSessionOptions, runProbe urlTestProbe) {
	revision, eligibilityContext := session.instance.urlTestHistoryStorage.Eligibility()
	ctx, cancelEligibility := context.WithCancel(ctx)
	defer cancelEligibility()
	stopEligibility := context.AfterFunc(eligibilityContext, func() { session.requestCancel("eligibility_changed"); cancelEligibility() })
	defer stopEligibility()
	defer session.cancel()
	defer s.finishURLTestSession(sessionKey, session)
	refreshInterval := 350 * time.Millisecond
	if groupTag == "select" {
		refreshInterval = 1500 * time.Millisecond
	}
	selectionUpdater := newURLTestSelectionUpdater(refreshInterval, func() {
		if eligibilityContext.Err() == nil && !errors.Is(ctx.Err(), context.Canceled) &&
			session.networkGeneration == session.instance.urlTestHistoryStorage.Generation() &&
			s.isCurrentURLTestSession(sessionKey, session) {
			refreshURLTestGroupSelections(session.instance.outboundManager, groupTag)
		}
	})

	var profileProbes map[string][]urlTestProfileProbe
	if session.full {
		root, _ := session.instance.outboundManager.Outbound(groupTag)
		_, isProfileBalancer := root.(adapter.URLTestProfileObserver)
		// A scan of the selected balancer uses the provider probe so its results
		// can update routing. Global background scans use the diagnostic URL.
		if options.mode == urlTestModeManual || isProfileBalancer {
			profileProbes = activeURLTestProfileProbes(session.instance.outboundManager, groupTag)
		}
	}
	probe := func(probeContext context.Context, target urlTestTarget) (uint16, error) {
		if ctx.Err() != nil || session.instance.urlTestHistoryStorage.IsExcluded(target.tag) || session.networkGeneration != session.instance.urlTestHistoryStorage.Generation() {
			session.requestCancel("network_changed")
			return 0, context.Canceled
		}
		profileChecks := profileProbes[target.tag]
		if len(profileChecks) == 0 {
			return probeURLTestTarget(probeContext, target, options.link, options.timeout, runProbe)
		}
		var delay uint16
		var err error
		for i, check := range profileChecks {
			if probeContext.Err() != nil || session.isSuppressed(target.tag) {
				break
			}
			measurement := session.instance.urlTestHistoryStorage.Measure(probeContext, urltest.ProbeKey{
				Tag: target.tag, URL: check.link, Timeout: check.timeout,
				NetworkGeneration: session.networkGeneration, Eligibility: revision,
			}, func(ctx context.Context) (uint16, error) {
				return runProbe(ctx, check.link, target.outbound)
			})
			if i == 0 {
				delay, err = measurement.Delay, measurement.Err
			}
			if probeContext.Err() != nil || session.isSuppressed(target.tag) || !s.isCurrentURLTestSession(sessionKey, session) {
				break
			}
			result := urlTestProbeHistory(measurement.Delay, measurement.Err)
			result.Time = measurement.Time
			for _, observer := range check.observers {
				observer.RecordURLTestProfileProbe(session.networkGeneration, revision, target.tag, result)
			}
		}
		return delay, err
	}
	runURLTestQueue(ctx, session.queue, len(targets), options.concurrency, probe, func(target urlTestTarget, delay uint16, err error) {
		if !s.isCurrentURLTestSession(sessionKey, session) {
			return
		}
		// A session deadline or cancellation means this probe did not finish on
		// its own terms. Leave it pending instead of fabricating an unavailable
		// result. A per-probe timeout still arrives while the session is active
		// and is recorded normally.
		if ctx.Err() != nil {
			return
		}
		if session.isSuppressed(target.tag) {
			return
		}
		history := urlTestProbeHistory(delay, err)
		if session.instance.urlTestHistoryStorage.StoreForEligibility(session.networkGeneration, revision, target.tag, history) {
			s.emitURLTestResult(session, target.tag, history)
			session.recordResult(err == nil)
			s.emitURLTestSession(session, "running", "")
			selectionUpdater.onResult(err == nil)
		}
	})
	selectionUpdater.finish()
}

func urlTestProbeHistory(delay uint16, err error) *adapter.URLTestHistory {
	history := &adapter.URLTestHistory{Time: time.Now()}
	if err != nil {
		history.Status = adapter.URLTestStatusUnavailable
		history.ErrorCode, history.Error = classifyURLTestError(err)
	} else {
		history.Status = adapter.URLTestStatusAvailable
		history.Delay = max(1, delay)
	}
	return history
}

func (s *StartedService) emitURLTestResult(session *urlTestSession, tag string, history *adapter.URLTestHistory) {
	if session == nil || history == nil || s.urlTestUpdateSubscriber == nil {
		return
	}
	s.urlTestSessionAccess.Lock()
	s.urlTestResultSequence++
	revision := s.urlTestResultSequence
	s.urlTestSessionAccess.Unlock()
	s.urlTestUpdateSubscriber.Emit(&URLTestUpdate{Result: urlTestResultMessage(session, tag, history, revision)})
}

func urlTestResultMessage(session *urlTestSession, tag string, history *adapter.URLTestHistory, revision uint64) *URLTestResult {
	return &URLTestResult{
		Tag:                  tag,
		MeasuredAtMillis:     history.Time.UnixMilli(),
		Delay:                int32(history.Delay),
		Status:               adapter.URLTestHistoryStatus(history),
		Error:                history.Error,
		ErrorCode:            history.ErrorCode,
		Revision:             revision,
		NetworkGeneration:    session.networkGeneration,
		SessionId:            session.id,
		LogicalSessionId:     session.logicalSessionID,
		PhysicalNetworkEpoch: session.physicalNetworkEpoch,
	}
}

func (s *StartedService) emitURLTestSession(session *urlTestSession, state string, terminalReason string) {
	if session == nil || s.urlTestUpdateSubscriber == nil {
		return
	}
	s.urlTestUpdateSubscriber.Emit(&URLTestUpdate{Session: urlTestSessionStatusMessage(session, state, terminalReason)})
}

func urlTestSessionStatusMessage(session *urlTestSession, state string, terminalReason string) *URLTestSessionStatus {
	session.access.Lock()
	defer session.access.Unlock()
	return &URLTestSessionStatus{
		SessionId:            session.id,
		OutboundTag:          session.groupTag,
		TargetOutboundTag:    session.targetTag,
		Mode:                 session.mode,
		State:                state,
		TerminalReason:       terminalReason,
		Total:                int32(session.total),
		Completed:            int32(session.completedCount),
		Available:            int32(session.availableCount),
		Unavailable:          int32(session.unavailableCount),
		NetworkGeneration:    session.networkGeneration,
		LogicalSessionId:     session.logicalSessionID,
		PhysicalNetworkEpoch: session.physicalNetworkEpoch,
	}
}

func (s *StartedService) emitURLTestTerminalSession(session *urlTestSession) {
	reason := session.terminalReason()
	state := "completed"
	if reason != "completed" {
		state = "cancelled"
	}
	s.emitURLTestSession(session, state, reason)
}

func (s *urlTestSession) recordResult(available bool) {
	s.access.Lock()
	s.completedCount++
	if available {
		s.availableCount++
	} else {
		s.unavailableCount++
	}
	s.access.Unlock()
}

func (s *urlTestSession) suppress(tag string) {
	s.access.Lock()
	defer s.access.Unlock()
	if s.suppressedTags == nil {
		s.suppressedTags = make(map[string]struct{})
	}
	s.suppressedTags[tag] = struct{}{}
}

func (s *urlTestSession) isSuppressed(tag string) bool {
	s.access.Lock()
	defer s.access.Unlock()
	if len(s.suppressedTags) == 0 {
		return false
	}
	_, ok := s.suppressedTags[tag]
	return ok
}

func (s *urlTestSession) requestCancel(reason string) {
	s.access.Lock()
	if s.cancelReason == "" {
		s.cancelReason = reason
	}
	s.access.Unlock()
	s.cancel()
}

func (s *urlTestSession) terminalReason() string {
	s.access.Lock()
	defer s.access.Unlock()
	if s.cancelReason != "" {
		return s.cancelReason
	}
	if errors.Is(s.ctx.Err(), context.DeadlineExceeded) {
		return "deadline"
	}
	if errors.Is(s.ctx.Err(), context.Canceled) {
		return "cancelled"
	}
	return "completed"
}

func refreshURLTestGroupSelections(outboundManager adapter.OutboundManager, rootTag string) {
	visited := make(map[string]bool)
	var visit func(string)
	visit = func(tag string) {
		if visited[tag] {
			return
		}
		visited[tag] = true
		outbound, loaded := outboundManager.Outbound(tag)
		if !loaded {
			return
		}
		if group, isGroup := outbound.(adapter.OutboundGroup); isGroup {
			for _, childTag := range group.All() {
				visit(childTag)
			}
		}
		// A parent resolves each nested group's current child when comparing
		// histories. Refresh children first so it does not use the old choice.
		if refresher, isRefresher := outbound.(adapter.URLTestSelectionRefresher); isRefresher {
			refresher.RefreshURLTestSelection()
		}
	}
	visit(rootTag)
}

func runURLTestTargets(ctx context.Context, targets []urlTestTarget, options urlTestSessionOptions, probe urlTestProbe, handleResult urlTestResultHandler) {
	if probe == nil {
		return
	}
	runURLTestQueue(ctx, newURLTestQueue(targets), len(targets), options.concurrency, func(ctx context.Context, target urlTestTarget) (uint16, error) {
		return probeURLTestTarget(ctx, target, options.link, options.timeout, probe)
	}, handleResult)
}

func probeURLTestTarget(ctx context.Context, target urlTestTarget, link string, timeout time.Duration, probe urlTestProbe) (uint16, error) {
	probeContext, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	delay, err := probe(probeContext, link, target.outbound)
	if err == nil {
		err = probeContext.Err()
	}
	return delay, err
}

func runURLTestQueue(ctx context.Context, queue *urlTestQueue, count, concurrency int, probe urlTestTargetProbe, handleResult urlTestResultHandler) {
	if count == 0 || probe == nil || handleResult == nil {
		return
	}
	workerCount := min(count, max(1, concurrency))

	var workers sync.WaitGroup
	workers.Add(workerCount)
	for range workerCount {
		go func() {
			defer workers.Done()
			for {
				select {
				case <-ctx.Done():
					return
				default:
					target, loaded := queue.take()
					if !loaded || ctx.Err() != nil {
						return
					}
					delay, err := probe(ctx, target)
					handleResult(target, delay, err)
				}
			}
		}()
	}
	workers.Wait()
}

func (s *StartedService) isCurrentURLTestSession(sessionKey string, session *urlTestSession) bool {
	s.urlTestSessionAccess.Lock()
	defer s.urlTestSessionAccess.Unlock()
	return s.urlTestSessions[sessionKey] == session
}

func (s *StartedService) finishURLTestSession(sessionKey string, session *urlTestSession) {
	s.emitURLTestTerminalSession(session)
	s.urlTestSessionAccess.Lock()
	// Briefly retain a successfully drained full queue. A
	// priority tap can race the final stream delivery; it must not start a
	// duplicate targeted probe after the last full-session worker has exited.
	if s.urlTestSessions[sessionKey] == session {
		if session.full && session.ctx.Err() == nil {
			session.completed = true
			time.AfterFunc(3*time.Second, func() {
				s.urlTestSessionAccess.Lock()
				if s.urlTestSessions[sessionKey] == session {
					delete(s.urlTestSessions, sessionKey)
				}
				s.urlTestSessionAccess.Unlock()
			})
		} else {
			delete(s.urlTestSessions, sessionKey)
		}
	}
	s.urlTestSessionAccess.Unlock()
}

// Called while holding serviceAccess, matching startURLTest's lock order.
func (s *StartedService) cancelURLTestSessions() {
	s.urlTestSessionAccess.Lock()
	defer s.urlTestSessionAccess.Unlock()
	for tag, session := range s.urlTestSessions {
		session.requestCancel("service_stopped")
		delete(s.urlTestSessions, tag)
	}
}

func (s *StartedService) cancelURLTest(request *URLTestCancelRequest) (*emptypb.Empty, error) {
	if request == nil {
		return nil, E.New("missing URL test cancellation request")
	}
	groupTag := strings.TrimSpace(request.OutboundTag)
	if groupTag == "" {
		return nil, E.New("missing outbound group tag")
	}
	targetTag := strings.TrimSpace(request.TargetOutboundTag)
	s.urlTestSessionAccess.Lock()
	defer s.urlTestSessionAccess.Unlock()
	for key, session := range s.urlTestSessions {
		if session.groupTag != groupTag {
			continue
		}
		if targetTag != "" && session.targetTag != targetTag {
			continue
		}
		session.requestCancel("user_cancelled")
		delete(s.urlTestSessions, key)
	}
	return &emptypb.Empty{}, nil
}

func classifyURLTestError(err error) (string, string) {
	if err == nil {
		return "", ""
	}
	if code, message, loaded := probe.ClassifyError(err); loaded {
		return code, message
	}
	for {
		urlError, isURLError := err.(*neturl.Error)
		if !isURLError || urlError.Err == nil {
			break
		}
		err = urlError.Err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout", "request timed out"
	}
	if errors.Is(err, context.Canceled) {
		return "cancelled", "request cancelled"
	}
	var dnsError *net.DNSError
	if errors.As(err, &dnsError) {
		return "dns", safeProbeError(err)
	}
	var networkError net.Error
	if errors.As(err, &networkError) && networkError.Timeout() {
		return "timeout", "request timed out"
	}
	if errors.Is(err, io.EOF) || strings.Contains(strings.ToLower(err.Error()), "unexpected eof") {
		return "eof", "connection closed before a response was received"
	}
	lowerMessage := strings.ToLower(err.Error())
	if strings.Contains(lowerMessage, "tls") || strings.Contains(lowerMessage, "certificate") || strings.Contains(lowerMessage, "x509") {
		return "tls", safeProbeError(err)
	}
	return "network", safeProbeError(err)
}

func safeProbeError(err error) string {
	message := strings.Join(strings.Fields(err.Error()), " ")
	const maximumRunes = 240
	runes := []rune(message)
	if len(runes) > maximumRunes {
		message = string(runes[:maximumRunes]) + "…"
	}
	if message == "" {
		return "network request failed"
	}
	return message
}
