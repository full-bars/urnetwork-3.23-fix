package connect

import (
	"context"
	"errors"
	"fmt"
	mathrand "math/rand"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	// "runtime/debug"

	"golang.org/x/exp/maps"
)

// manage multiple routes to a destination, allowing weighted reads and writes to the routes
// this assumes the source is a single client

// routes are expected to have flow control and error detection and rejection
type Route = chan []byte

const TransportMaxPriority = 0
const TransportMinPriority = 100
const TransportMaxWeight = float32(1)
const TransportMinWeight = float32(0)

// each transport must have a unique local id
// This solves an issue where some transports can be implemented with zero state.
// Zero state transports makes it ambiguous whether the transport pointer can be used as a key.
// see https://github.com/golang/go/issues/65878
type Transport interface {
	TransportId() Id

	// lower priority takes precedence
	Priority() int

	// the intrinsic weight of the transport, [0, 1]
	// if the transport has no preference, use 0
	Weight() float32

	CanEvalRouteWeight(stats *RouteStats, remainingStats map[Transport]*RouteStats) bool
	// returns the fraction of route weight that should be allocated to this transport
	// the remaining are the lower priority transports
	// call `rematchTransport` to re-evaluate the weights. this is used for a control loop where the weight is adjusted to match the actual distribution
	RouteWeight(stats *RouteStats, remainingStats map[Transport]*RouteStats) float32

	MatchesSend(destination TransferPath) bool
	MatchesReceive(destination TransferPath) bool

	// request that p2p and direct connections be re-established that include the source
	// connections will be denied for sources that have bad audits
	Downgrade(source TransferPath)
}

type MultiRouteWriter interface {
	Write(ctx context.Context, transferFrameBytes []byte, timeout time.Duration) error
	WriteDetailed(ctx context.Context, transferFrameBytes []byte, timeout time.Duration) (bool, error)
	GetActiveRoutes() []Route
	GetInactiveRoutes() []Route
}

type MultiRouteReader interface {
	Read(ctx context.Context, timeout time.Duration) ([]byte, error)
	GetActiveRoutes() []Route
	GetInactiveRoutes() []Route
}

// CarrierReliability describes delivery semantics of a transport/route.
type CarrierReliability uint8

const (
	CarrierReliabilityUnknown CarrierReliability = iota
	CarrierReliabilityReliable
	CarrierReliabilityUnreliable
)

type TransferCarrierProperties struct {
	boundSourceId                 Id
	Unreliable                    bool
	ReceiveReliability            CarrierReliability
	UnreliableMaxMessageByteCount int
	unreliableFlightMessageLimit  int
	unreliableFlightByteLimit     ByteCount
	// Hybrid-carrier fields written by the ported platform transport. This
	// tree's route manager does not read them (stage 3, upstream 20b29f79).
	UnreliableFlowIsolation       bool
	UnreliableFlowReserve         bool
	unreliableForMessageByteCount func(transferFrameByteCount int) bool
}

type TransportType string

const (
	TransportTypeUnknown   TransportType = "unknown"
	TransportTypeH3        TransportType = "h3"
	TransportTypeH1        TransportType = "h1"
	TransportTypeH3Dns     TransportType = "h3dns"
	TransportTypeH3DnsPump TransportType = "h3dnspump"
	TransportTypeP2p       TransportType = "p2p"
)

type transferWriteDisposition struct {
	transportType       TransportType
	unreliable          bool
	reliable            bool
	hybridReliable      bool
	route               Route
	initiallyBlocked    bool
	initialWaitDuration time.Duration
}

type transferFlightPolicySnapshot struct {
	generation             uint64
	limited                bool
	byteLimit              ByteCount
	messageLimit           int
	flowIsolation          bool
	flowReserve            bool
	h1Only                 bool
	reliableRouteAvailable bool
	notify                 <-chan struct{}
}

type transferCarrierMultiRouteWriter interface {
	writeDetailedWithCarrier(
		ctx context.Context,
		transferFrameBytes []byte,
		timeout time.Duration,
	) (bool, transferWriteDisposition, error)
}

type transferReliableOnlyMultiRouteWriter interface {
	writeDetailedReliableOnly(
		ctx context.Context,
		transferFrameBytes []byte,
		timeout time.Duration,
	) (bool, transferWriteDisposition, error)
}

type TransportMultiRouteWriter interface {
	WriteDetailedWithTransport(
		ctx context.Context,
		transferFrameBytes []byte,
		timeout time.Duration,
	) (bool, TransportType, error)
}

type transferFlightPolicyProvider interface {
	transferFlightPolicy() transferFlightPolicySnapshot
}

type RouteManager struct {
	ctx context.Context

	clientTag string
	log       Logger

	mutex            sync.Mutex
	writerMatchState *MatchState
	readerMatchState *MatchState

	// whether a send transport is registered, and the monitor of its changes,
	// both guarded by mutex
	activeTransport        bool
	activeTransportMonitor *Monitor
}

func NewRouteManager(ctx context.Context, clientTag string) *RouteManager {
	return NewRouteManagerWithLogger(ctx, clientTag, nil)
}

func NewRouteManagerWithLogger(ctx context.Context, clientTag string, log Logger) *RouteManager {
	log = loggerOrDefault(log)
	return &RouteManager{
		ctx:                    ctx,
		clientTag:              clientTag,
		log:                    log,
		activeTransportMonitor: NewMonitor(),
		writerMatchState:       NewMatchState(ctx, clientTag, log, true, Transport.MatchesSend),
		// `weightedRoutes=false` because unless there is a cpu limit this is not needed
		readerMatchState: NewMatchState(ctx, clientTag, log, false, Transport.MatchesReceive),
	}
}

func (self *RouteManager) DowngradeReceiverConnection(source TransferPath) {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	self.readerMatchState.Downgrade(source)
}

// OpenMultiRouteWriter opens a multi-route writer to a destination; pair
// every opened writer with CloseMultiRouteWriter.
func (self *RouteManager) OpenMultiRouteWriter(destination TransferPath) MultiRouteWriter {
	if !destination.IsDestinationMask() {
		panic(fmt.Errorf("Destination required for writer: %s", destination))
	}

	self.mutex.Lock()
	defer self.mutex.Unlock()

	return MultiRouteWriter(self.writerMatchState.openMultiRouteSelector(destination))
}

// CloseMultiRouteWriter unregisters the writer's selector from the writer
// match state. The route channels belong to the transports and are not
// closed here, and the selector's context is not cancelled: a frame in
// flight to a route channel is unaffected.
func (self *RouteManager) CloseMultiRouteWriter(w MultiRouteWriter) {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	selector := w.(*MultiRouteSelector)
	self.writerMatchState.closeMultiRouteSelector(selector)
	selector.release()
}

// OpenMultiRouteReader opens a multi-route reader to a destination; pair
// every opened reader with CloseMultiRouteReader.
func (self *RouteManager) OpenMultiRouteReader(destination TransferPath) MultiRouteReader {
	if !destination.IsDestinationMask() {
		panic(fmt.Errorf("Destination required for reader: %s", destination))
	}

	self.mutex.Lock()
	defer self.mutex.Unlock()

	return MultiRouteReader(self.readerMatchState.openMultiRouteSelector(destination))
}

// CloseMultiRouteReader unregisters the reader's selector from the reader
// match state. Unread frames remain in the transport-owned route channels;
// the channels are not closed here and the selector's context is not
// cancelled.
func (self *RouteManager) CloseMultiRouteReader(r MultiRouteReader) {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	selector := r.(*MultiRouteSelector)
	self.readerMatchState.closeMultiRouteSelector(selector)
	selector.release()
}

func (self *RouteManager) UpdateTransport(transport Transport, routes []Route) {
	self.UpdateTransportWithProperties(transport, routes, TransferCarrierProperties{})
}

func (self *RouteManager) UpdateTransportWithProperties(
	transport Transport,
	routes []Route,
	properties TransferCarrierProperties,
) {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	self.writerMatchState.updateTransportWithProperties(transport, routes, properties)
	self.readerMatchState.updateTransportWithProperties(transport, routes, properties)

	active := false
	for _, routes := range self.writerMatchState.transportRoutes {
		if 0 < len(routes) {
			active = true
			break
		}
	}
	if active != self.activeTransport {
		self.activeTransport = active
		self.activeTransportMonitor.NotifyAll()
	}
}

// ActiveTransportNotify reports whether a send transport is registered, with a
// channel that closes at the next change, taken in one step.
func (self *RouteManager) ActiveTransportNotify() (bool, <-chan struct{}) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.activeTransport, self.activeTransportMonitor.NotifyChannel()
}

func (self *RouteManager) RemoveTransport(transport Transport) {
	self.UpdateTransportWithProperties(transport, nil, TransferCarrierProperties{})
}

// getTransportStats returns the transport's counters across both match
// states; a nil value for a side means the transport is not registered on
// that side.
func (self *RouteManager) getTransportStats(transport Transport) (writerStats *RouteStats, readerStats *RouteStats) {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	writerStats = self.writerMatchState.getTransportStats(transport)
	readerStats = self.readerMatchState.getTransportStats(transport)
	return
}

type MatchState struct {
	ctx       context.Context
	clientTag string
	log       Logger

	weightedRoutes bool
	matches        func(Transport, TransferPath) bool

	transportRoutes     map[Transport][]Route
	transportProperties map[Transport]TransferCarrierProperties

	// destination -> multi route selectors
	destinationMultiRouteSelectors map[TransferPath]map[*MultiRouteSelector]bool

	// transport -> destinations
	transportMatchedDestinations map[Transport]map[TransferPath]bool
}

// note weighted routes typically are used by the sender not receiver
func NewMatchState(ctx context.Context, clientTag string, log Logger, weightedRoutes bool, matches func(Transport, TransferPath) bool) *MatchState {
	return &MatchState{
		ctx:                            ctx,
		clientTag:                      clientTag,
		log:                            log,
		weightedRoutes:                 weightedRoutes,
		matches:                        matches,
		transportRoutes:                map[Transport][]Route{},
		transportProperties:            map[Transport]TransferCarrierProperties{},
		destinationMultiRouteSelectors: map[TransferPath]map[*MultiRouteSelector]bool{},
		transportMatchedDestinations:   map[Transport]map[TransferPath]bool{},
	}
}

// getTransportStats is called from RouteManager.getTransportStats, which
// holds the RouteManager mutex.
func (self *MatchState) getTransportStats(transport Transport) *RouteStats {
	destinations, ok := self.transportMatchedDestinations[transport]
	if !ok {
		return nil
	}
	netStats := NewRouteStats()
	for destination, _ := range destinations {
		if multiRouteSelectors, ok := self.destinationMultiRouteSelectors[destination]; ok {
			for multiRouteSelector, _ := range multiRouteSelectors {
				if stats := multiRouteSelector.getTransportStats(transport); stats != nil {
					netStats.sendCount += stats.sendCount
					netStats.sendByteCount += stats.sendByteCount
					netStats.receiveCount += stats.receiveCount
					netStats.receiveByteCount += stats.receiveByteCount
				}
			}
		}
	}
	return netStats
}

// openMultiRouteSelector is called by OpenMultiRouteWriter and
// OpenMultiRouteReader under the RouteManager mutex.
func (self *MatchState) openMultiRouteSelector(destination TransferPath) *MultiRouteSelector {
	multiRouteSelector := NewMultiRouteSelector(self.ctx, self.clientTag, self.log, destination, self.weightedRoutes)

	multiRouteSelectors, ok := self.destinationMultiRouteSelectors[destination]
	if !ok {
		multiRouteSelectors = map[*MultiRouteSelector]bool{}
		self.destinationMultiRouteSelectors[destination] = multiRouteSelectors
	}
	multiRouteSelectors[multiRouteSelector] = true

	for transport, routes := range self.transportRoutes {
		matchedDestinations, ok := self.transportMatchedDestinations[transport]
		if !ok {
			// Assign, never redeclare: a ":=" here shadows the outer
			// matchedDestinations and leaves it the nil map returned by the
			// failed lookup, which panics on the assignment below. This was
			// unreachable while transport entries were never deleted;
			// closeMultiRouteSelector now removes a transport's entry once it
			// empties, so the miss is reachable.
			matchedDestinations = map[TransferPath]bool{}
			self.transportMatchedDestinations[transport] = matchedDestinations
		}

		// use the latest matches state
		if self.matches(transport, destination) {
			matchedDestinations[destination] = true
			multiRouteSelector.updateTransportWithProperties(transport, routes, self.transportProperties[transport])
		}
	}

	return multiRouteSelector
}

// closeMultiRouteSelector unregisters the selector from its destination's
// selector set. The selector's own state and the transport-owned route
// channels are not modified.
func (self *MatchState) closeMultiRouteSelector(multiRouteSelector *MultiRouteSelector) {
	destination := multiRouteSelector.destination

	multiRouteSelectors, ok := self.destinationMultiRouteSelectors[destination]
	if !ok {
		return
	}

	delete(multiRouteSelectors, multiRouteSelector)

	if len(multiRouteSelectors) == 0 {
		delete(self.destinationMultiRouteSelectors, destination)
		for transport, matchedDestinations := range self.transportMatchedDestinations {
			delete(matchedDestinations, destination)
			if len(matchedDestinations) == 0 {
				delete(self.transportMatchedDestinations, transport)
			}
		}
	}
}

func (self *MatchState) updateTransport(transport Transport, routes []Route) {
	self.updateTransportWithProperties(transport, routes, TransferCarrierProperties{})
}

func (self *MatchState) updateTransportWithProperties(
	transport Transport,
	routes []Route,
	properties TransferCarrierProperties,
) {
	if len(routes) == 0 {
		if currentMatchedDestinations, ok := self.transportMatchedDestinations[transport]; ok {
			for destination, _ := range currentMatchedDestinations {
				if multiRouteSelectors, ok := self.destinationMultiRouteSelectors[destination]; ok {
					for multiRouteSelector, _ := range multiRouteSelectors {
						multiRouteSelector.updateTransportWithProperties(transport, nil, TransferCarrierProperties{})
					}
				}
			}
		}

		delete(self.transportMatchedDestinations, transport)
		delete(self.transportRoutes, transport)
		delete(self.transportProperties, transport)
	} else {
		self.transportProperties[transport] = properties
		matchedDestinations := map[TransferPath]bool{}

		currentMatchedDestinations, ok := self.transportMatchedDestinations[transport]
		if !ok {
			currentMatchedDestinations = map[TransferPath]bool{}
		}

		for destination, multiRouteSelectors := range self.destinationMultiRouteSelectors {
			if self.matches(transport, destination) {
				matchedDestinations[destination] = true
				for multiRouteSelector, _ := range multiRouteSelectors {
					multiRouteSelector.updateTransportWithProperties(transport, routes, properties)
				}
			} else if _, ok := currentMatchedDestinations[destination]; ok {
				// no longer matches
				for multiRouteSelector, _ := range multiRouteSelectors {
					multiRouteSelector.updateTransportWithProperties(transport, nil, TransferCarrierProperties{})
				}
			}
		}

		self.transportMatchedDestinations[transport] = matchedDestinations
		self.transportRoutes[transport] = routes
	}
}

// Downgrade is called from RouteManager.DowngradeReceiverConnection, which
// holds the RouteManager mutex.
func (self *MatchState) Downgrade(source TransferPath) {
	for transport, _ := range self.transportRoutes {
		transport.Downgrade(source)
	}
}

type MultiRouteSelector struct {
	// ctx ends on Close, or when the owner's context ends. It is not a child of
	// the owner's context: a child stays referenced by its parent until it is
	// cancelled, and CloseMultiRouteWriter and CloseMultiRouteReader do not
	// cancel. detach removes the link to the owner, once the selector is closed
	// and no call is in flight.
	ctx    context.Context
	cancel context.CancelFunc
	detach func() bool
	owner  context.Context
	// calls counts the calls in flight, plus releasedSelector once released.
	// One word, so no call can end the link while another is counted.
	calls     atomic.Int64
	clientTag string
	log       Logger

	destination    TransferPath
	weightedRoutes bool

	transportUpdate *Monitor

	mutex                  sync.Mutex
	generation             uint64
	transportRoutes        map[Transport][]Route
	transportProperties    map[Transport]TransferCarrierProperties
	routeCarrierProperties map[Route]TransferCarrierProperties
	routeTransportTypes    map[Route]TransportType
	routeStats             map[Route]*RouteStats
	routeActive            map[Route]bool
	routeWeight            map[Route]float32

	// Nil outside tests. Installed observers receive immutable route-state
	// generations through atomic links, so publication never calls or waits on
	// test code while holding the selector lock.
	//
	// Port note (v2026 engine -> 3.23 generation): the pinned engine publishes
	// from updateActiveRoutesWithLock, which also rebuilds the immutable
	// routeSnapshot the packet hot path reads. This generation builds no
	// snapshots, so publishRouteStateLocked is the seam and it is called from
	// the two places the active set can change here: updateTransportWithProperties
	// and setActive. TestingPauseMultiRouteWriterSnapshot (a snapshot-writer
	// seam) has no counterpart and is deliberately not ported.
	testingRouteStateObservers map[*TestingMultiRouteWriterRouteStateObserver]bool
}

func NewMultiRouteSelector(ctx context.Context, clientTag string, log Logger, destination TransferPath, weightedRoutes bool) *MultiRouteSelector {
	cancelCtx, cancel := context.WithCancel(context.Background())
	return &MultiRouteSelector{
		owner:                  ctx,
		detach:                 context.AfterFunc(ctx, cancel),
		ctx:                    cancelCtx,
		cancel:                 cancel,
		clientTag:              clientTag,
		log:                    loggerOrDefault(log),
		destination:            destination,
		weightedRoutes:         weightedRoutes,
		transportUpdate:        NewMonitor(),
		transportRoutes:        map[Transport][]Route{},
		transportProperties:    map[Transport]TransferCarrierProperties{},
		routeCarrierProperties: map[Route]TransferCarrierProperties{},
		routeTransportTypes:    map[Route]TransportType{},
		routeStats:             map[Route]*RouteStats{},
		routeActive:            map[Route]bool{},
		routeWeight:            map[Route]float32{},
	}
}

// --- exact route-state observation (test seam, ported) ----------------------
//
// Port note (v2026 engine -> 3.23 generation): the observer machinery below is
// the pinned engine's, byte-compatible in behavior: an opt-in, exact
// generation stream that lets integration tests prove fast topology withdrawal
// and promotion without ticker polling. The pinned engine's only other public
// seam next to it, TestingPauseMultiRouteWriterSnapshot, pauses a snapshot
// writer and has no counterpart in a generation without route snapshots, so it
// is not ported.

// TestingMultiRouteWriterRouteState identifies one exactly published selector
// generation. Tests use the generation as a barrier so a stale matching count
// from before a requested transition cannot satisfy a later readiness proof.
type TestingMultiRouteWriterRouteState struct {
	Generation         uint64
	ActiveRouteCount   int
	InactiveRouteCount int
}

// A node retains every test-observed generation until the observer closes.
// Publication links the next immutable node before waking waiters.
type testingMultiRouteWriterRouteStateNode struct {
	state   TestingMultiRouteWriterRouteState
	next    atomic.Pointer[testingMultiRouteWriterRouteStateNode]
	changed chan struct{}
}

// TestingMultiRouteWriterRouteStateObserver is an opt-in, exact route-state
// event stream. It has no production publisher or allocation when absent.
// Snapshot, WaitAfter, and Close are safe to call concurrently.
type TestingMultiRouteWriterRouteStateObserver struct {
	selector       *MultiRouteSelector
	head           *testingMultiRouteWriterRouteStateNode
	tail           atomic.Pointer[testingMultiRouteWriterRouteStateNode]
	nextGeneration atomic.Uint64
	closed         atomic.Bool
	closeOnce      sync.Once
}

// publishRouteStateLocked publishes one route-state generation to the
// installed testing observers. It is called under the selector mutex at the
// two seams where the active set can change in this generation. Production
// selectors keep the observer map nil, so ordinary route publication performs
// no observer allocation or call.
func (self *MultiRouteSelector) publishRouteStateLocked() {
	if len(self.testingRouteStateObservers) == 0 {
		return
	}
	activeRouteCount := 0
	inactiveRouteCount := 0
	for _, routes := range self.transportRoutes {
		for _, route := range routes {
			if self.routeActive[route] {
				activeRouteCount += 1
			} else {
				inactiveRouteCount += 1
			}
		}
	}
	for observer := range self.testingRouteStateObservers {
		observer.publish(activeRouteCount, inactiveRouteCount)
	}
}

// TestingObserveMultiRouteWriterRouteState installs an exact generation stream
// at the selector publication seam. Production selectors keep the observer map
// nil, so ordinary route publication performs no observer allocation or call.
func TestingObserveMultiRouteWriterRouteState(
	writer MultiRouteWriter,
) *TestingMultiRouteWriterRouteStateObserver {
	selector, ok := writer.(*MultiRouteSelector)
	if !ok {
		panic("unsupported multi-route writer")
	}

	selector.mutex.Lock()
	activeRouteCount := 0
	inactiveRouteCount := 0
	for _, active := range selector.routeActive {
		if active {
			activeRouteCount += 1
		} else {
			inactiveRouteCount += 1
		}
	}
	head := &testingMultiRouteWriterRouteStateNode{
		state: TestingMultiRouteWriterRouteState{
			Generation:         0,
			ActiveRouteCount:   activeRouteCount,
			InactiveRouteCount: inactiveRouteCount,
		},
		changed: make(chan struct{}),
	}
	observer := &TestingMultiRouteWriterRouteStateObserver{
		selector: selector,
		head:     head,
	}
	observer.tail.Store(head)
	if selector.testingRouteStateObservers == nil {
		selector.testingRouteStateObservers = map[*TestingMultiRouteWriterRouteStateObserver]bool{}
	}
	selector.testingRouteStateObservers[observer] = true
	selector.mutex.Unlock()
	return observer
}

// publish appends one immutable generation and wakes waiters after its link is
// visible. The selector serializes publishers; atomics keep this nonblocking.
func (self *TestingMultiRouteWriterRouteStateObserver) publish(
	activeRouteCount int,
	inactiveRouteCount int,
) {
	next := &testingMultiRouteWriterRouteStateNode{
		state: TestingMultiRouteWriterRouteState{
			Generation:         self.nextGeneration.Add(1),
			ActiveRouteCount:   activeRouteCount,
			InactiveRouteCount: inactiveRouteCount,
		},
		changed: make(chan struct{}),
	}
	previous := self.tail.Swap(next)
	previous.next.Store(next)
	close(previous.changed)
}

// Snapshot returns the latest immutable generation without consuming events.
func (self *TestingMultiRouteWriterRouteStateObserver) Snapshot() TestingMultiRouteWriterRouteState {
	return self.tail.Load().state
}

// WaitAfter returns the first generation newer than the supplied barrier.
// Every intervening generation remains linked, so fast transitions cannot be
// coalesced into the final state. Context cancellation bounds only liveness.
func (self *TestingMultiRouteWriterRouteStateObserver) WaitAfter(
	ctx context.Context,
	generation uint64,
) (TestingMultiRouteWriterRouteState, error) {
	node := self.head
	for {
		if generation < node.state.Generation {
			return node.state, nil
		}
		if next := node.next.Load(); next != nil {
			node = next
			continue
		}
		if self.closed.Load() {
			return TestingMultiRouteWriterRouteState{}, errors.New("route-state observer closed")
		}
		select {
		case <-ctx.Done():
			return TestingMultiRouteWriterRouteState{}, ctx.Err()
		case <-node.changed:
		}
	}
}

// WaitForActiveRouteCountAfter returns the first newer generation with the
// requested active count. The barrier excludes an identical stale state.
func (self *TestingMultiRouteWriterRouteStateObserver) WaitForActiveRouteCountAfter(
	ctx context.Context,
	generation uint64,
	activeRouteCount int,
) (TestingMultiRouteWriterRouteState, error) {
	for {
		state, err := self.WaitAfter(ctx, generation)
		if err != nil {
			return TestingMultiRouteWriterRouteState{}, err
		}
		if state.ActiveRouteCount == activeRouteCount {
			return state, nil
		}
		generation = state.Generation
	}
}

// Close removes the test publisher before waking any remaining waiter.
func (self *TestingMultiRouteWriterRouteStateObserver) Close() {
	self.closeOnce.Do(func() {
		self.selector.mutex.Lock()
		delete(self.selector.testingRouteStateObservers, self)
		if len(self.selector.testingRouteStateObservers) == 0 {
			self.selector.testingRouteStateObservers = nil
		}
		self.closed.Store(true)
		tail := self.tail.Load()
		self.selector.mutex.Unlock()
		close(tail.changed)
	})
}

func (self *MultiRouteSelector) unreliableForRoute(route Route) bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.routeCarrierProperties[route].Unreliable
}

func (self *MultiRouteSelector) UnreliableForRoute(route Route) bool {
	return self.unreliableForRoute(route)
}

func (self *MultiRouteSelector) transferFlightPolicy() transferFlightPolicySnapshot {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	hasUnreliable := false
	hasReliable := false
	for _, routes := range self.transportRoutes {
		for _, route := range routes {
			if self.routeActive[route] {
				if self.routeCarrierProperties[route].Unreliable {
					hasUnreliable = true
				} else {
					hasReliable = true
				}
			}
		}
	}
	return transferFlightPolicySnapshot{
		generation:             self.generation,
		limited:                hasUnreliable,
		reliableRouteAvailable: hasReliable,
		notify:                 self.transportUpdate.NotifyChannel(),
	}
}

func (self *MultiRouteSelector) getTransportStats(transport Transport) *RouteStats {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	currentRoutes, ok := self.transportRoutes[transport]
	if !ok {
		return nil
	}
	netStats := NewRouteStats()
	for _, currentRoute := range currentRoutes {
		if stats, ok := self.routeStats[currentRoute]; ok {
			netStats.sendCount += stats.sendCount
			netStats.sendByteCount += stats.sendByteCount
			netStats.receiveCount += stats.receiveCount
			netStats.receiveByteCount += stats.receiveByteCount
		}
	}
	return netStats
}

// if weightedRoutes, this applies new priorities and weights. calling this resets all route stats.
// the reason to reset weightedRoutes is that the weight calculation needs to consider only the stats since the previous weight change
func (self *MultiRouteSelector) updateTransport(transport Transport, routes []Route) {
	self.updateTransportWithProperties(transport, routes, TransferCarrierProperties{})
}

func (self *MultiRouteSelector) updateTransportWithProperties(
	transport Transport,
	routes []Route,
	properties TransferCarrierProperties,
) {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	self.generation++
	tType := TransportTypeUnknown
	if tp, ok := transport.(interface{ TransportType() TransportType }); ok {
		tType = tp.TransportType()
	}

	if len(routes) == 0 {
		if currentRoutes, ok := self.transportRoutes[transport]; ok {
			for _, currentRoute := range currentRoutes {
				delete(self.routeStats, currentRoute)
				delete(self.routeActive, currentRoute)
				delete(self.routeWeight, currentRoute)
				delete(self.routeCarrierProperties, currentRoute)
				delete(self.routeTransportTypes, currentRoute)
			}
			delete(self.transportRoutes, transport)
			delete(self.transportProperties, transport)
		} else {
			// transport is not active. nothing to do
			return
		}
	} else {
		self.transportProperties[transport] = properties
		if currentRoutes, ok := self.transportRoutes[transport]; ok {
			for _, currentRoute := range currentRoutes {
				if slices.Index(routes, currentRoute) < 0 {
					// no longer present
					delete(self.routeStats, currentRoute)
					delete(self.routeActive, currentRoute)
					delete(self.routeWeight, currentRoute)
					delete(self.routeCarrierProperties, currentRoute)
					delete(self.routeTransportTypes, currentRoute)
				}
			}
			for _, route := range routes {
				if slices.Index(currentRoutes, route) < 0 {
					// new route
					self.routeActive[route] = true
				}
				self.routeCarrierProperties[route] = properties
				self.routeTransportTypes[route] = tType
			}
		} else {
			for _, route := range routes {
				// new route
				self.routeActive[route] = true
				self.routeCarrierProperties[route] = properties
				self.routeTransportTypes[route] = tType
			}
		}
		// the following will be updated with the new routes in the weighting below
		// - routeStats
		// - routeActive
		// - routeWeights
		self.transportRoutes[transport] = routes
	}

	if self.weightedRoutes {
		self.updateRouteWeights()
	}

	self.transportUpdate.NotifyAll()
	self.publishRouteStateLocked()
}

// updateRouteWeights is called by updateTransport on weighted selectors
// while holding the selector mutex.
func (self *MultiRouteSelector) updateRouteWeights() {
	updatedRouteWeight := map[Route]float32{}

	transportStats := map[Transport]*RouteStats{}
	for transport, currentRoutes := range self.transportRoutes {
		netStats := NewRouteStats()
		for _, currentRoute := range currentRoutes {
			if stats, ok := self.routeStats[currentRoute]; ok {
				netStats.sendCount += stats.sendCount
				netStats.sendByteCount += stats.sendByteCount
				netStats.receiveCount += stats.receiveCount
				netStats.receiveByteCount += stats.receiveByteCount
			}
		}
		transportStats[transport] = netStats
	}

	orderedTransports := maps.Keys(self.transportRoutes)
	// shuffle the same priority values
	mathrand.Shuffle(len(orderedTransports), func(i int, j int) {
		t := orderedTransports[i]
		orderedTransports[i] = orderedTransports[j]
		orderedTransports[j] = t
	})
	slices.SortStableFunc(orderedTransports, func(a Transport, b Transport) int {
		return a.Priority() - b.Priority()
	})

	n := len(orderedTransports)

	allCanEval := true
	for i := 0; i < n; i += 1 {
		transport := orderedTransports[i]
		routeStats := transportStats[transport]
		remainingStats := map[Transport]*RouteStats{}
		for j := i + 1; j < n; j += 1 {
			remainingStats[orderedTransports[j]] = transportStats[orderedTransports[j]]
		}
		canEval := transport.CanEvalRouteWeight(routeStats, remainingStats)
		allCanEval = allCanEval && canEval
	}

	if allCanEval {
		var allWeight float32
		allWeight = 1.0
		for i := 0; i < n; i += 1 {
			transport := orderedTransports[i]
			routeStats := transportStats[transport]
			remainingStats := map[Transport]*RouteStats{}
			for j := i + 1; j < n; j += 1 {
				remainingStats[orderedTransports[j]] = transportStats[orderedTransports[j]]
			}
			weight := transport.RouteWeight(routeStats, remainingStats)
			for _, route := range self.transportRoutes[transport] {
				updatedRouteWeight[route] = allWeight * weight
			}
			allWeight *= (1.0 - weight)
		}

		self.routeWeight = updatedRouteWeight

		updatedRouteStats := map[Route]*RouteStats{}
		for _, currentRoutes := range self.transportRoutes {
			for _, currentRoute := range currentRoutes {
				// reset the stats
				updatedRouteStats[currentRoute] = NewRouteStats()
			}
		}
		self.routeStats = updatedRouteStats
	}
}

// GetActiveRoutes returns a new slice of the currently active routes,
// shuffled so a caller can pick one; on a weighted selector the shuffle is
// weighted by route weight (not uniform), so higher-weight routes are more
// likely to be picked first. A route is active from the moment it is added
// by updateTransport until a read observes its channel closed.
func (self *MultiRouteSelector) GetActiveRoutes() []Route {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	activeRoutes := []Route{}
	for _, routes := range self.transportRoutes {
		for _, route := range routes {
			if self.routeActive[route] {
				activeRoutes = append(activeRoutes, route)
			}
		}
	}

	if self.weightedRoutes {
		// prioritize the routes (weighted shuffle)
		// if all weights are equal, this is the same as a shuffle
		WeightedShuffle(activeRoutes, self.routeWeight)
	} else {
		mathrand.Shuffle(len(activeRoutes), func(i int, j int) {
			activeRoutes[i], activeRoutes[j] = activeRoutes[j], activeRoutes[i]
		})
	}

	return activeRoutes
}

// GetInactiveRoutes returns a new slice of the registered routes that are
// not currently active — routes whose channel a read observed closed.
func (self *MultiRouteSelector) GetInactiveRoutes() []Route {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	inactiveRoutes := []Route{}
	for _, routes := range self.transportRoutes {
		for _, route := range routes {
			if !self.routeActive[route] {
				inactiveRoutes = append(inactiveRoutes, route)
			}
		}
	}

	return inactiveRoutes
}

// setActive is called by Read, which marks a route inactive when it
// observes the route's channel closed. A change republishes the route-state
// generation so an installed observer sees the withdrawal immediately; the
// hot path that deactivated a closed route reloads on its next loop iteration.
func (self *MultiRouteSelector) setActive(route Route, active bool) {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	if current, ok := self.routeActive[route]; ok && current != active {
		self.routeActive[route] = active
		self.publishRouteStateLocked()
	}
}

// updateSendStats is called once per frame delivered by WriteDetailed. The
// counters feed transport-level stats aggregation (getTransportStats) and,
// on weighted selectors, the next weight recomputation.
func (self *MultiRouteSelector) updateSendStats(route Route, sendCount int, sendByteCount ByteCount) {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	stats, ok := self.routeStats[route]
	if !ok {
		stats = NewRouteStats()
		self.routeStats[route] = stats
	}
	stats.sendCount += sendCount
	stats.sendByteCount += sendByteCount
}

// updateReceiveStats is called once per frame delivered by Read. The
// counters feed transport-level stats aggregation (getTransportStats) and,
// on weighted selectors, the next weight recomputation. A route whose
// transport was removed while the frame was in flight is not counted: creating
// the entry again would leave a stats record for a route nothing tracks
// anymore.
func (self *MultiRouteSelector) updateReceiveStats(route Route, receiveCount int, receiveByteCount ByteCount) {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	stats, ok := self.routeStats[route]
	if !ok {
		if _, known := self.routeActive[route]; !known {
			return
		}
		stats = NewRouteStats()
		self.routeStats[route] = stats
	}
	stats.receiveCount += receiveCount
	stats.receiveByteCount += receiveByteCount
}

// Write delivers transferFrameBytes to one of the active routes, or returns
// an error on failure. On any failure the frame has already been returned
// to the message pool, so the caller must treat it as consumed.
func (self *MultiRouteSelector) Write(ctx context.Context, transferFrameBytes []byte, timeout time.Duration) error {
	success, err := self.WriteDetailed(ctx, transferFrameBytes, timeout)
	if err != nil {
		return err
	}
	if !success {
		return errors.New("Timeout.")
	}
	return nil
}

// MultiRouteWriter
func (self *MultiRouteSelector) WriteDetailed(ctx context.Context, transferFrameBytes []byte, timeout time.Duration) (bool, error) {
	success, _, err := self.writeDetailedWithRoutePolicy(ctx, transferFrameBytes, timeout, false)
	return success, err
}

func (self *MultiRouteSelector) writeDetailedWithCarrier(
	ctx context.Context,
	transferFrameBytes []byte,
	timeout time.Duration,
) (bool, transferWriteDisposition, error) {
	return self.writeDetailedWithRoutePolicy(ctx, transferFrameBytes, timeout, false)
}

func (self *MultiRouteSelector) writeDetailedReliableOnly(
	ctx context.Context,
	transferFrameBytes []byte,
	timeout time.Duration,
) (bool, transferWriteDisposition, error) {
	return self.writeDetailedWithRoutePolicy(ctx, transferFrameBytes, timeout, true)
}

func (self *MultiRouteSelector) writeDetailedReplyWithCarrierPreference(
	ctx context.Context,
	transferFrameBytes []byte,
	timeout time.Duration,
	preferredTransportType TransportType,
) (bool, transferWriteDisposition, error) {
	reliableOnly := false
	if self.transportPotentiallyUnreliable(preferredTransportType) {
		reliableOnly = true
	}
	return self.writeDetailedWithRoutePolicy(ctx, transferFrameBytes, timeout, reliableOnly)
}

func (self *MultiRouteSelector) transportPotentiallyUnreliable(transportType TransportType) bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	hasReliable := false
	hasTransportUnreliable := false
	for transport, routes := range self.transportRoutes {
		props := self.transportProperties[transport]
		tType := TransportTypeUnknown
		if t, ok := transport.(interface{ TransportType() TransportType }); ok {
			tType = t.TransportType()
		}
		for _, route := range routes {
			if self.routeActive[route] {
				if !self.routeCarrierProperties[route].Unreliable && !props.Unreliable {
					hasReliable = true
				}
				if tType == transportType && (self.routeCarrierProperties[route].Unreliable || props.Unreliable) {
					hasTransportUnreliable = true
				}
			}
		}
	}
	return hasReliable && hasTransportUnreliable
}

func (self *MultiRouteSelector) dispositionForRoute(route Route) transferWriteDisposition {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	props := self.routeCarrierProperties[route]
	tType := self.routeTransportTypes[route]
	if tType == "" {
		tType = TransportTypeUnknown
	}
	return transferWriteDisposition{
		transportType: tType,
		unreliable:    props.Unreliable,
		reliable:      !props.Unreliable,
		route:         route,
	}
}

func (self *MultiRouteSelector) writeDetailedWithRoutePolicy(
	ctx context.Context,
	transferFrameBytes []byte,
	timeout time.Duration,
	reliableOnly bool,
) (bool, transferWriteDisposition, error) {
	if self.calls.Add(1)&releasedSelector != 0 {
		// Unregistration may already have detached the shared callback.
		defer context.AfterFunc(self.owner, self.cancel)()
	}
	defer self.endCall()

	// write to the first channel available, in random priority
	enterTime := time.Now()
	for {
		notify := self.transportUpdate.NotifyChannel()
		activeRoutes := self.GetActiveRoutes()

		if reliableOnly {
			reliableRoutes := make([]Route, 0, len(activeRoutes))
			for _, route := range activeRoutes {
				if !self.unreliableForRoute(route) {
					reliableRoutes = append(reliableRoutes, route)
				}
			}
			if len(reliableRoutes) > 0 {
				activeRoutes = reliableRoutes
			}
		}

		self.log.V(2).Infof("[mrw] %s->%s s(%s) routes = %d\n", self.clientTag, self.destination.DestinationId, self.destination.StreamId, len(activeRoutes))

		// non-blocking priority
		for _, route := range activeRoutes {
			select {
			case route <- transferFrameBytes:
				self.log.V(2).Infof("[mrw]nb %s->%s s(%s)\n", self.clientTag, self.destination.DestinationId, self.destination.StreamId)
				self.updateSendStats(route, 1, ByteCount(len(transferFrameBytes)))
				return true, self.dispositionForRoute(route), nil
			default:
			}
		}

		// select cases are in order:
		// - ctx.Done
		// - self.ctx.Done
		// - route writes...
		// - transport update
		// - timeout (may not exist)

		selectCases := make([]reflect.SelectCase, 0, 4+len(activeRoutes))

		// add the context done case
		contextDoneIndex := len(selectCases)
		selectCases = append(selectCases, reflect.SelectCase{
			Dir:  reflect.SelectRecv,
			Chan: reflect.ValueOf(ctx.Done()),
		})

		// add the done case
		doneIndex := len(selectCases)
		selectCases = append(selectCases, reflect.SelectCase{
			Dir:  reflect.SelectRecv,
			Chan: reflect.ValueOf(self.ctx.Done()),
		})

		// add the update case
		transportUpdateIndex := len(selectCases)
		selectCases = append(selectCases, reflect.SelectCase{
			Dir:  reflect.SelectRecv,
			Chan: reflect.ValueOf(notify),
		})

		// add all the route
		routeStartIndex := len(selectCases)
		if 0 < len(activeRoutes) {
			sendValue := reflect.ValueOf(transferFrameBytes)
			for _, route := range activeRoutes {
				selectCases = append(selectCases, reflect.SelectCase{
					Dir:  reflect.SelectSend,
					Chan: reflect.ValueOf(route),
					Send: sendValue,
				})
			}
		}

		timeoutIndex := len(selectCases)
		if 0 <= timeout {
			remainingTimeout := enterTime.Add(timeout).Sub(time.Now())
			if remainingTimeout <= 0 {
				// add a default case
				selectCases = append(selectCases, reflect.SelectCase{
					Dir: reflect.SelectDefault,
				})
			} else {
				// add a timeout case
				selectCases = append(selectCases, reflect.SelectCase{
					Dir:  reflect.SelectRecv,
					Chan: reflect.ValueOf(time.After(remainingTimeout)),
				})
			}
		}

		if chosenIndex, _, _ := reflect.Select(selectCases); 0 <= chosenIndex {
			self.log.V(2).Infof("[mrw]b %s->%s s(%s)\n", self.clientTag, self.destination.DestinationId, self.destination.SourceId)

			switch chosenIndex {
			case contextDoneIndex:
				MessagePoolReturn(transferFrameBytes)
				return false, transferWriteDisposition{}, errors.New("Context done")
			case doneIndex:
				MessagePoolReturn(transferFrameBytes)
				return false, transferWriteDisposition{}, errors.New("Done")
			case transportUpdateIndex:
				// new routes, try again
			case timeoutIndex:
				MessagePoolReturn(transferFrameBytes)
				return false, transferWriteDisposition{}, nil
			default:
				// a route
				routeIndex := chosenIndex - routeStartIndex
				route := activeRoutes[routeIndex]
				self.updateSendStats(route, 1, ByteCount(len(transferFrameBytes)))
				return true, self.dispositionForRoute(route), nil
			}
		}
	}
}

const releasedSelector = int64(1) << 32

// release unlinks an unregistered selector from its owner. A call in flight
// keeps the link, so ending the owner still ends the call.
func (self *MultiRouteSelector) release() {
	if self.calls.Or(releasedSelector)&^releasedSelector == 0 {
		self.detach()
	}
}

func (self *MultiRouteSelector) endCall() {
	if self.calls.Add(-1) == releasedSelector {
		self.detach()
	}
}

// MultiRouteReader
type transferReceiveDisposition struct {
	transportType TransportType
	boundSourceId Id
}

func (self *MultiRouteSelector) Read(ctx context.Context, timeout time.Duration) ([]byte, error) {
	message, _, err := self.readWithDisposition(ctx, timeout)
	return message, err
}

// receiveRoute is one active route and the lane it was read from: the
// transport type and, for a peer-to-peer lane, the source the adjacent peer's
// authenticated signalling bound it to. Both are captured under the same lock
// as the route list and before any frame is read. Resolving the disposition
// after the read instead would lose it: RemoveTransport deletes the transport
// type and the carrier properties, and the zero value it leaves behind is an
// unbound lane of unknown type, which every source policy accepts.
type receiveRoute struct {
	route       Route
	disposition transferReceiveDisposition
}

// activeReceiveRoutes returns the routes the read may take, each paired with
// the disposition it had at this instant, shuffled so the first ready route is
// picked at random.
func (self *MultiRouteSelector) activeReceiveRoutes() []receiveRoute {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	activeRoutes := []receiveRoute{}
	for _, routes := range self.transportRoutes {
		for _, route := range routes {
			if self.routeActive[route] {
				activeRoutes = append(activeRoutes, receiveRoute{
					route: route,
					disposition: transferReceiveDisposition{
						transportType: self.routeTransportTypes[route],
						boundSourceId: self.routeCarrierProperties[route].boundSourceId,
					},
				})
			}
		}
	}

	if self.weightedRoutes {
		// prioritize the routes (weighted shuffle)
		// if all weights are equal, this is the same as a shuffle
		WeightedShuffleFunc(activeRoutes, func(r receiveRoute) float32 {
			return self.routeWeight[r.route]
		})
	} else {
		mathrand.Shuffle(len(activeRoutes), func(i int, j int) {
			activeRoutes[i], activeRoutes[j] = activeRoutes[j], activeRoutes[i]
		})
	}

	return activeRoutes
}

func (self *MultiRouteSelector) readWithDisposition(ctx context.Context, timeout time.Duration) ([]byte, transferReceiveDisposition, error) {
	if self.calls.Add(1)&releasedSelector != 0 {
		// Unregistration may already have detached the shared callback.
		defer context.AfterFunc(self.owner, self.cancel)()
	}
	defer self.endCall()

	// read from the first channel available, in random priority
	enterTime := time.Now()
	for {
		notify := self.transportUpdate.NotifyChannel()
		activeRoutes := self.activeReceiveRoutes()

		if v := self.log.V(2); v.Enabled() {
			v.Infof("[mrr] %s/%s<- s(%s) routes = %d\n", self.clientTag, self.destination.DestinationId, self.destination.StreamId, len(activeRoutes))
		}

		// non-blocking priority
		retry := false
		for _, activeRoute := range activeRoutes {
			select {
			case transferFrameBytes, ok := <-activeRoute.route:
				if ok {
					if v := self.log.V(2); v.Enabled() {
						v.Infof("[mrr]nb %s/%s<- s(%s)\n", self.clientTag, self.destination.DestinationId, self.destination.StreamId)
					}
					self.updateReceiveStats(activeRoute.route, 1, ByteCount(len(transferFrameBytes)))
					return transferFrameBytes, activeRoute.disposition, nil
				} else {
					// mark the route as closed, try again
					self.setActive(activeRoute.route, false)
					retry = true
				}
			default:
			}
		}
		if retry {
			continue
		}

		// select cases are in order:
		// - ctx.Done
		// - self.ctx.Done
		// - route reads...
		// - transport update
		// - timeout (may not exist)

		selectCases := make([]reflect.SelectCase, 0, 4+len(activeRoutes))

		// add the context done case
		contextDoneIndex := len(selectCases)
		selectCases = append(selectCases, reflect.SelectCase{
			Dir:  reflect.SelectRecv,
			Chan: reflect.ValueOf(ctx.Done()),
		})

		// add the done case
		doneIndex := len(selectCases)
		selectCases = append(selectCases, reflect.SelectCase{
			Dir:  reflect.SelectRecv,
			Chan: reflect.ValueOf(self.ctx.Done()),
		})

		// add the update case
		transportUpdateIndex := len(selectCases)
		selectCases = append(selectCases, reflect.SelectCase{
			Dir:  reflect.SelectRecv,
			Chan: reflect.ValueOf(notify),
		})

		// add all the route
		routeStartIndex := len(selectCases)
		if 0 < len(activeRoutes) {
			for _, activeRoute := range activeRoutes {
				selectCases = append(selectCases, reflect.SelectCase{
					Dir:  reflect.SelectRecv,
					Chan: reflect.ValueOf(activeRoute.route),
				})
			}
		}

		timeoutIndex := len(selectCases)
		if 0 <= timeout {
			remainingTimeout := enterTime.Add(timeout).Sub(time.Now())
			if remainingTimeout <= 0 {
				// add a default case
				selectCases = append(selectCases, reflect.SelectCase{
					Dir: reflect.SelectDefault,
				})
			} else {
				// add a timeout case
				selectCases = append(selectCases, reflect.SelectCase{
					Dir:  reflect.SelectRecv,
					Chan: reflect.ValueOf(time.After(remainingTimeout)),
				})
			}
		}

		chosenIndex, value, ok := reflect.Select(selectCases)
		if v := self.log.V(2); v.Enabled() {
			v.Infof("[mrr]b %s/%s<- s(%s)\n", self.clientTag, self.destination.DestinationId, self.destination.StreamId)
		}

		switch chosenIndex {
		case contextDoneIndex:
			return nil, transferReceiveDisposition{}, errors.New("Context done")
		case doneIndex:
			return nil, transferReceiveDisposition{}, errors.New("Done")
		case transportUpdateIndex:
			// new routes, try again
		case timeoutIndex:
			// FIXME return nil, transferReceiveDisposition{}, nil? don't use errors for timeouts
			return nil, transferReceiveDisposition{}, nil
		default:
			// a route
			routeIndex := chosenIndex - routeStartIndex
			activeRoute := activeRoutes[routeIndex]
			if ok {
				transferFrameBytes := value.Bytes()
				self.updateReceiveStats(activeRoute.route, 1, ByteCount(len(transferFrameBytes)))
				return transferFrameBytes, activeRoute.disposition, nil
			} else {
				// mark the route as closed, try again
				self.setActive(activeRoute.route, false)
			}
		}
	}
}

// Close cancels the selector's context, so a blocked Read or Write returns
// immediately with a "Done" error. It does not close the route channels (they
// are owned by the transports) and does not unregister the selector from its
// match state.
func (self *MultiRouteSelector) Close() {
	self.cancel()
	self.detach()
}

type RouteStats struct {
	sendCount        int
	sendByteCount    ByteCount
	receiveCount     int
	receiveByteCount ByteCount
}

func NewRouteStats() *RouteStats {
	return &RouteStats{
		sendCount:        0,
		sendByteCount:    ByteCount(0),
		receiveCount:     0,
		receiveByteCount: ByteCount(0),
	}
}

// conforms to `Transport`
type sendClientTransport struct {
	transportId  Id
	complement   bool
	destinations map[TransferPath]bool
}

func NewSendClientTransport(destinations ...TransferPath) *sendClientTransport {
	return NewSendClientTransportWithComplement(false, destinations...)
}

func NewSendClientTransportWithComplement(complement bool, destinations ...TransferPath) *sendClientTransport {
	destinations_ := map[TransferPath]bool{}
	for _, destination := range destinations {
		destinations_[destination] = true
	}
	return &sendClientTransport{
		transportId:  NewId(),
		complement:   complement,
		destinations: destinations_,
	}
}

func (self *sendClientTransport) TransportId() Id {
	return self.transportId
}

func (self *sendClientTransport) Priority() int {
	return 100
}

func (self *sendClientTransport) Weight() float32 {
	return 0
}

func (self *sendClientTransport) CanEvalRouteWeight(stats *RouteStats, remainingStats map[Transport]*RouteStats) bool {
	return true
}

func (self *sendClientTransport) RouteWeight(stats *RouteStats, remainingStats map[Transport]*RouteStats) float32 {
	// uniform weight
	return 1.0 / float32(1+len(remainingStats))
}

func (self *sendClientTransport) MatchesSend(destination TransferPath) bool {
	return self.complement != self.destinations[destination]
}

func (self *sendClientTransport) MatchesReceive(destination TransferPath) bool {
	return false
}

func (self *sendClientTransport) Downgrade(source TransferPath) {
	// nothing to downgrade
}

// conforms to `Transport`
type sendGatewayTransport struct {
	transportId   Id
	transportType TransportType
}

func NewSendGatewayTransport() *sendGatewayTransport {
	return NewSendGatewayTransportWithType(TransportTypeUnknown)
}

func NewSendGatewayTransportWithType(transportType TransportType) *sendGatewayTransport {
	return &sendGatewayTransport{
		transportId:   NewId(),
		transportType: transportType,
	}
}

func (self *sendGatewayTransport) TransportId() Id {
	return self.transportId
}

func (self *sendGatewayTransport) TransportType() TransportType {
	return self.transportType
}

func (self *sendGatewayTransport) Priority() int {
	return 100
}

func (self *sendGatewayTransport) Weight() float32 {
	return 0
}

func (self *sendGatewayTransport) CanEvalRouteWeight(stats *RouteStats, remainingStats map[Transport]*RouteStats) bool {
	return true
}

func (self *sendGatewayTransport) RouteWeight(stats *RouteStats, remainingStats map[Transport]*RouteStats) float32 {
	// uniform weight
	return 1.0 / float32(1+len(remainingStats))
}

func (self *sendGatewayTransport) MatchesSend(destination TransferPath) bool {
	return true
}

func (self *sendGatewayTransport) MatchesReceive(destination TransferPath) bool {
	return false
}

func (self *sendGatewayTransport) Downgrade(source TransferPath) {
	// nothing to downgrade
}

// conforms to `Transport`
type receiveGatewayTransport struct {
	transportId   Id
	transportType TransportType
}

func NewReceiveGatewayTransport() *receiveGatewayTransport {
	return NewReceiveGatewayTransportWithType(TransportTypeUnknown)
}

func NewReceiveGatewayTransportWithType(transportType TransportType) *receiveGatewayTransport {
	return &receiveGatewayTransport{
		transportId:   NewId(),
		transportType: transportType,
	}
}

func (self *receiveGatewayTransport) TransportId() Id {
	return self.transportId
}

func (self *receiveGatewayTransport) TransportType() TransportType {
	return self.transportType
}

func (self *receiveGatewayTransport) Priority() int {
	return 100
}

func (self *receiveGatewayTransport) Weight() float32 {
	return 0
}

func (self *receiveGatewayTransport) CanEvalRouteWeight(stats *RouteStats, remainingStats map[Transport]*RouteStats) bool {
	return true
}

func (self *receiveGatewayTransport) RouteWeight(stats *RouteStats, remainingStats map[Transport]*RouteStats) float32 {
	// uniform weight
	return 1.0 / float32(1+len(remainingStats))
}

func (self *receiveGatewayTransport) MatchesSend(destination TransferPath) bool {
	return false
}

func (self *receiveGatewayTransport) MatchesReceive(destination TransferPath) bool {
	return true
}

func (self *receiveGatewayTransport) Downgrade(source TransferPath) {
	// nothing to downgrade
}

// conforms to `Transport`
type prioritySendGatewayTransport struct {
	transportId Id
	priority    int
	weight      float32
}

func NewPrioritySendGatewayTransport(priority int, weight float32) *prioritySendGatewayTransport {
	return &prioritySendGatewayTransport{
		transportId: NewId(),
		priority:    priority,
		weight:      weight,
	}
}

func (self *prioritySendGatewayTransport) TransportId() Id {
	return self.transportId
}

func (self *prioritySendGatewayTransport) Priority() int {
	return self.priority
}

func (self *prioritySendGatewayTransport) Weight() float32 {
	return self.weight
}

func (self *prioritySendGatewayTransport) CanEvalRouteWeight(stats *RouteStats, remainingStats map[Transport]*RouteStats) bool {
	return true
}

func (self *prioritySendGatewayTransport) RouteWeight(stats *RouteStats, remainingStats map[Transport]*RouteStats) float32 {
	netWeight := self.weight
	for t, _ := range remainingStats {
		netWeight += t.Weight()
	}
	if 0 < netWeight {
		return self.weight / netWeight
	} else {
		return 1.0 / float32(1+len(remainingStats))
	}
}

func (self *prioritySendGatewayTransport) MatchesSend(destination TransferPath) bool {
	return true
}

func (self *prioritySendGatewayTransport) MatchesReceive(destination TransferPath) bool {
	return false
}

func (self *prioritySendGatewayTransport) Downgrade(source TransferPath) {
	// nothing to downgrade
}

// conforms to `Transport`
type priorityReceiveGatewayTransport struct {
	transportId Id
	priority    int
	weight      float32
}

func NewPriorityReceiveGatewayTransport(priority int, weight float32) *priorityReceiveGatewayTransport {
	return &priorityReceiveGatewayTransport{
		transportId: NewId(),
		priority:    priority,
		weight:      weight,
	}
}

func (self *priorityReceiveGatewayTransport) TransportId() Id {
	return self.transportId
}

func (self *priorityReceiveGatewayTransport) Priority() int {
	return self.priority
}

func (self *priorityReceiveGatewayTransport) Weight() float32 {
	return self.weight
}

func (self *priorityReceiveGatewayTransport) CanEvalRouteWeight(stats *RouteStats, remainingStats map[Transport]*RouteStats) bool {
	return true
}

func (self *priorityReceiveGatewayTransport) RouteWeight(stats *RouteStats, remainingStats map[Transport]*RouteStats) float32 {
	netWeight := self.weight
	for t, _ := range remainingStats {
		netWeight += t.Weight()
	}
	if 0 < netWeight {
		return self.weight / netWeight
	} else {
		return 1.0 / float32(1+len(remainingStats))
	}
}

func (self *priorityReceiveGatewayTransport) MatchesSend(destination TransferPath) bool {
	return false
}

func (self *priorityReceiveGatewayTransport) MatchesReceive(destination TransferPath) bool {
	return true
}

func (self *priorityReceiveGatewayTransport) Downgrade(source TransferPath) {
	// nothing to downgrade
}
