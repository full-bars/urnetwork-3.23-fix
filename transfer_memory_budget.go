package connect

import (
	"math/bits"
	"sync"
	"sync/atomic"
)

// A byte budget shared by transfer queues across sequences — typically all
// clients of one device (the control client plus every window client) — so
// the aggregate queue memory stays flat as the number of peers grows, while
// a single fast peer can still borrow a deep queue.
//
// Legacy queues reserve the bytes they hold above their guaranteed floor
// (`ResendQueueMinByteCount`/`ReceiveQueueMinByteCount`) and release them as
// items leave (see `transferQueue`). Admission gates on `Available` before a
// queue grows above its floor, so `Reserve` may transiently overdraft the
// total by up to one message per sequence past an admission that saw
// headroom. The floor keeps every sequence progressing when the pool is
// empty, which makes cross-sequence deadlock impossible.
//
// Retained-byte owners instead use TryReserve. A parented budget composes
// every admitted byte through its ancestors, with one admission/resize lock
// for the whole tree. Child ceilings may overlap (idle shares can be lent),
// but their live owners can never collectively overdraw the root.
//
// All methods are safe for concurrent use. Parent relationships are immutable.
type TransferMemoryBudget struct {
	// Exact admission and role-driven resize share one linearization boundary.
	// A child uses its root's lock, never a second lock in the hierarchy. A
	// standalone pool (no parent and no children) has no hierarchy to
	// linearize: its unconditional Reserve/Release are plain atomic adds and
	// never take this lock, so unrelated queues do not serialize on it.
	admissionLock  sync.Mutex
	parent         *TransferMemoryBudget
	root           *TransferMemoryBudget
	hasChildren    atomic.Bool
	totalByteCount atomic.Int64
	// The total at construction, immutable. A root's live total below it is
	// a limit its children's promises follow.
	nominalByteCount ByteCount
	usedByteCount    atomic.Int64
	// The sum of the guaranteed floors of every queue attached to this pool.
	// A queue below its floor is admitted whatever the pool says, so those
	// bytes are spoken for and are not lendable to anyone else.
	floorByteCount atomic.Int64
	// cumulative counters, so tests can assert reserve/release balance after
	// a build/load/teardown cycle (the message pool counts pattern)
	reservedByteCount atomic.Int64
	releasedByteCount atomic.Int64

	notify atomic.Pointer[transferMemoryBudgetNotify]
	// Closed by a change of any total in the tree, and only by that. Only the
	// admission root keeps it. Releases never close it, so an owner that
	// follows the tree's limits waits on it without a wake per packet.
	totalNotify atomic.Pointer[transferMemoryBudgetNotify]

	// Admission waiters are intrusive and own reusable one-item channels.
	// Releasing one receive-window reservation wakes only the number of
	// eligible setup attempts that the resulting capacity can satisfy.
	capacityWaitStateLock sync.Mutex
	capacityWaitHead      *transferMemoryBudgetWaiter
	capacityWaitTail      *transferMemoryBudgetWaiter
	capacityWaiterCount   atomic.Int64
	// capacityWaitScratch is reused across notification passes so a release
	// does not allocate while waiters are registered. It is always empty
	// between passes and guarded by capacityWaitStateLock.
	capacityWaitScratch map[*TransferMemoryBudget]transferMemoryBudgetWaitScratch

	// ADAPTATION (v2026-engine port, transfer layer, stage 1): the pinned file
	// also ends this struct with
	//
	//	peerConnectionAdmissionState atomic.Pointer[peerConnectionAdmissionState]
	//
	// the lazily allocated ownership half of a peer-connection lifetime
	// reservation. It exists so every WebRtcManager sharing one budget sees a
	// teardown already in progress and reclaims an obsolete owner across
	// manager generations. The type, the owner it points at and the
	// accessor that creates it live in the pinned transport_p2p_webrtc.go,
	// whose peer-connection admission generation (4740 lines against 1255 in
	// this tree) has no counterpart here yet: the field would be a pointer
	// with no writer and no reader. It is restored by the stage that ports
	// peer-connection lifetime reservations. The rest of the file carries the
	// pinned logic plus the local review fixes documented at each method.
}

// transferMemoryBudgetNotify is one capacity-notification generation. An
// atomic swap gives one releaser exclusive ownership of closing the channel,
// while subscribers either join this generation or publish the next one.
type transferMemoryBudgetNotify struct {
	channel chan struct{}
}

// transferMemoryBudgetWaiter is one reusable admission subscription. The
// owning P2P transport calls subscribe and reset from its one lifecycle
// goroutine; list fields are protected by the budget's capacityWaitStateLock.
type transferMemoryBudgetWaiter struct {
	notify                 chan struct{}
	budget                 *TransferMemoryBudget
	requiredByteCount      ByteCount
	previousCapacityWaiter *transferMemoryBudgetWaiter
	nextCapacityWaiter     *transferMemoryBudgetWaiter
	registered             bool
}

// transferMemoryBudgetWaitScratch is one budget's state within a notification
// pass. The pass reuses a map of these on the root instead of allocating per
// release. blocked records that an earlier waiter in the pass is waiting on
// this budget, so a later waiter may not take its capacity.
type transferMemoryBudgetWaitScratch struct {
	grantedByteCount ByteCount
	blocked          bool
}

func newTransferMemoryBudgetWaiter() *transferMemoryBudgetWaiter {
	return &transferMemoryBudgetWaiter{
		notify: make(chan struct{}, 1),
	}
}

// subscribe arms the waiter before its owner attempts admission, preventing a
// release between the failed reservation and the wait from being lost.
func (self *transferMemoryBudgetWaiter) subscribe(
	budget *TransferMemoryBudget,
	requiredByteCount ByteCount,
) <-chan struct{} {
	self.reset()
	if budget == nil {
		return nil
	}
	select {
	case <-self.notify:
	default:
	}
	self.budget = budget
	self.requiredByteCount = max(0, requiredByteCount)
	budget.addCapacityWaiter(self)
	return self.notify
}

// reset removes an armed subscription. A wake already assigned to this
// waiter is drained; the owner either consumed capacity or is about to
// re-subscribe immediately against current state.
func (self *transferMemoryBudgetWaiter) reset() {
	if self.budget != nil {
		self.budget.removeCapacityWaiter(self)
		self.budget = nil
	}
	select {
	case <-self.notify:
	default:
	}
}

func NewTransferMemoryBudget(totalByteCount ByteCount) *TransferMemoryBudget {
	budget := &TransferMemoryBudget{nominalByteCount: totalByteCount}
	budget.totalByteCount.Store(totalByteCount)
	return budget
}

// NewTransferMemoryBudgetWithParent creates an exact-admission child. Its
// capacity is a ceiling, not an eager reservation: only live ownership is
// charged to the child and every ancestor. Never reparent an existing pool,
// because old generations may still own its reservations. Attach children
// before a pool is used concurrently: a root that has not yet gained a child
// keeps its plain atomic Reserve/Release path.
func NewTransferMemoryBudgetWithParent(totalByteCount ByteCount, parent *TransferMemoryBudget) *TransferMemoryBudget {
	budget := NewTransferMemoryBudget(totalByteCount)
	if parent != nil {
		budget.parent = parent
		budget.root = parent.admissionRoot()
		budget.root.admissionLock.Lock()
		budget.root.hasChildren.Store(true)
		budget.root.admissionLock.Unlock()
	}
	return budget
}

// Parent returns the immutable admission parent, or nil for a root/legacy pool.
func (self *TransferMemoryBudget) Parent() *TransferMemoryBudget {
	return self.parent
}

func (self *TransferMemoryBudget) admissionRoot() *TransferMemoryBudget {
	if self.root != nil {
		return self.root
	}
	return self
}

func (self *TransferMemoryBudget) TotalByteCount() ByteCount {
	return self.totalByteCount.Load()
}

// SetTotalByteCount retunes the budget capacity live (e.g. reallocating the
// provider share to the client pair while providing is off). Shrinking does
// not evict reserved bytes; the pool admits nothing new above the new total
// until enough releases drain it. On a root it sets the live limit that the
// children's promises follow (rootShareByteCount); a change of any total
// closes the tree's TotalNotify.
func (self *TransferMemoryBudget) SetTotalByteCount(totalByteCount ByteCount) {
	root := self.admissionRoot()
	root.admissionLock.Lock()
	previousByteCount := self.totalByteCount.Swap(totalByteCount)
	root.admissionLock.Unlock()
	self.notifyCapacityChanged()
	if previousByteCount != totalByteCount {
		if notify := root.totalNotify.Swap(nil); notify != nil {
			close(notify.channel)
		}
	}
}

// TotalNotify returns a channel closed the next time any budget in this tree
// changes its total. Take it immediately before reading the totals it guards,
// so a change between the two is not lost. Releases and reservations never
// close it.
func (self *TransferMemoryBudget) TotalNotify() <-chan struct{} {
	self = self.admissionRoot()
	var candidate *transferMemoryBudgetNotify
	for {
		if notify := self.totalNotify.Load(); notify != nil {
			return notify.channel
		}
		if candidate == nil {
			candidate = &transferMemoryBudgetNotify{
				channel: make(chan struct{}),
			}
		}
		if self.totalNotify.CompareAndSwap(nil, candidate) {
			return candidate.channel
		}
	}
}

// The share of byteCount that the admission root's live limit leaves this
// budget: byteCount scaled by the root's total over its nominal total, at most
// byteCount. A root and its own capacity are unscaled, and so is a root whose
// limit is at or above its nominal total or that was constructed empty.
// Intermediate parents are not consulted: their totals move with roles and
// already overlap under the root, which alone bounds the tree's memory.
func (self *TransferMemoryBudget) rootShareByteCount(byteCount ByteCount) ByteCount {
	root := self.admissionRoot()
	if root == self || byteCount <= 0 {
		return byteCount
	}
	nominal := root.nominalByteCount
	limit := max(0, root.totalByteCount.Load())
	if nominal <= 0 || nominal <= limit {
		return byteCount
	}
	// limit < nominal, so the 128-bit product's high word is below the
	// divisor and the quotient fits; it is at most byteCount.
	hi, lo := bits.Mul64(uint64(byteCount), uint64(limit))
	quotient, _ := bits.Div64(hi, lo, uint64(nominal))
	return ByteCount(quotient)
}

// addFloor and removeFloor track the guaranteed floors of attached queues, so
// the pool can say what it would lend one of them at full demand.
func (self *TransferMemoryBudget) addFloor(byteCount ByteCount) {
	self.floorByteCount.Add(int64(max(0, byteCount)))
}

func (self *TransferMemoryBudget) removeFloor(byteCount ByteCount) {
	self.floorByteCount.Add(-int64(max(0, byteCount)))
}

// LendableByteCount is the static permission ceiling for a queue with the
// given guaranteed floor: the pool less the floors guaranteed to the other
// attached queues (upstream connect THROUGHPUTFIX §37.24).
//
// This is what the window rule's share means, and it is deliberately not
// `Available`. Available is a transient — it is zero whenever the pool happens
// to be reserved elsewhere at that instant — and reading a transient as a
// limit pins the window at its floor for reasons that have nothing to do with
// the path. Admission still consults Available; the ceiling does not.
func (self *TransferMemoryBudget) LendableByteCount(ownFloorByteCount ByteCount) ByteCount {
	otherFloors := max(0, ByteCount(self.floorByteCount.Load())-max(0, ownFloorByteCount))
	return max(0, self.totalByteCount.Load()-otherFloors)
}

// Available is the unreserved remainder of the budget
func (self *TransferMemoryBudget) Available() ByteCount {
	available := max(0, self.totalByteCount.Load()-self.usedByteCount.Load())
	for parent := self.parent; parent != nil; parent = parent.parent {
		available = min(available, max(0, parent.totalByteCount.Load()-parent.usedByteCount.Load()))
	}
	return available
}

func (self *TransferMemoryBudget) UsedByteCount() ByteCount {
	return self.usedByteCount.Load()
}

// requiresAdmissionLock reports whether this pool belongs to an exact
// hierarchy. A root with no parent and no children is the standalone legacy
// pool: Reserve and Release are unconditional atomic adds, so forcing them
// through the root lock would only add a shared serialization point.
func (self *TransferMemoryBudget) requiresAdmissionLock() bool {
	return self.parent != nil || self.root != nil || self.hasChildren.Load()
}

// Reserve preserves legacy queue overdraft semantics. Exact hierarchies use
// TryReserve for retained admission; a legacy queue still attached to one
// cannot handle refusal, so a claim that does not fit is charged to every
// ancestor as an overdraft instead of panicking. The excess stays bounded by
// the caller's own growth step and remains visible in UsedByteCount.
func (self *TransferMemoryBudget) Reserve(byteCount ByteCount) {
	if !self.requiresAdmissionLock() {
		self.usedByteCount.Add(byteCount)
		self.reservedByteCount.Add(byteCount)
		return
	}
	root := self.admissionRoot()
	root.admissionLock.Lock()
	defer root.admissionLock.Unlock()
	if self.tryReserveWithLock(byteCount) {
		return
	}
	for budget := self; budget != nil; budget = budget.parent {
		budget.usedByteCount.Add(byteCount)
		budget.reservedByteCount.Add(byteCount)
	}
}

// TryReserve atomically reserves byteCount only when it fits within the
// current total. Mobile transfer owners and fixed-size lifetime owners use
// this exact admission ceiling. Legacy transfer queues retain Reserve's
// bounded-overdraft semantics until explicitly opting into retained accounting.
func (self *TransferMemoryBudget) TryReserve(byteCount ByteCount) bool {
	root := self.admissionRoot()
	root.admissionLock.Lock()
	defer root.admissionLock.Unlock()
	return self.tryReserveWithLock(byteCount)
}

func (self *TransferMemoryBudget) tryReserveWithLock(byteCount ByteCount) bool {
	if byteCount < 0 {
		return false
	}
	for budget := self; budget != nil; budget = budget.parent {
		total := budget.totalByteCount.Load()
		used := budget.usedByteCount.Load()
		if total < byteCount || total-byteCount < used {
			return false
		}
	}
	for budget := self; budget != nil; budget = budget.parent {
		budget.usedByteCount.Add(byteCount)
		budget.reservedByteCount.Add(byteCount)
	}
	return true
}

// Release returns bytes to the budget
func (self *TransferMemoryBudget) Release(byteCount ByteCount) {
	if !self.requiresAdmissionLock() {
		self.releaseByteCount(byteCount)
		self.notifyCapacityChanged()
		return
	}
	root := self.admissionRoot()
	root.admissionLock.Lock()
	for budget := self; budget != nil; budget = budget.parent {
		budget.releaseByteCount(byteCount)
	}
	root.admissionLock.Unlock()
	self.notifyCapacityChanged()
}

// releaseByteCount removes one claim's bytes from one level of the budget.
func (self *TransferMemoryBudget) releaseByteCount(byteCount ByteCount) {
	used := self.usedByteCount.Add(-byteCount)
	self.releasedByteCount.Add(byteCount)
	if used < 0 {
		// Keep the accounting error observable rather than masking it.
		DefaultLogger().Errorf("[tmb]release below zero (%d)", used)
	}
}

// tryMoveReservation transfers an already-owned claim inside one immutable
// budget tree. Common ancestors keep the same charge throughout the move:
// neither a transient double reservation nor a release/reacquire gap is safe
// when a receiver hands retained bytes to a downstream owner at a full root.
// The caller must exclusively own byteCount of self's existing reservation.
// Cross-root moves are deliberately unsupported; there is no shared atomic
// admission boundary for them.
func (self *TransferMemoryBudget) tryMoveReservation(target *TransferMemoryBudget, byteCount ByteCount) bool {
	if self == nil || target == nil || byteCount < 0 || self.admissionRoot() != target.admissionRoot() {
		return false
	}
	root := self.admissionRoot()
	root.admissionLock.Lock()
	contains := func(chain, member *TransferMemoryBudget) bool {
		for budget := chain; budget != nil; budget = budget.parent {
			if budget == member {
				return true
			}
		}
		return false
	}
	// Validate the complete move before changing any counter. A shrunken
	// common ancestor can retain its existing owner without admitting growth.
	for budget := self; budget != nil; budget = budget.parent {
		if budget.usedByteCount.Load() < byteCount {
			root.admissionLock.Unlock()
			return false
		}
	}
	for budget := target; budget != nil; budget = budget.parent {
		if !contains(self, budget) && budget.totalByteCount.Load()-budget.usedByteCount.Load() < byteCount {
			root.admissionLock.Unlock()
			return false
		}
	}
	for budget := self; budget != nil; budget = budget.parent {
		if !contains(target, budget) {
			budget.usedByteCount.Add(-byteCount)
			budget.releasedByteCount.Add(byteCount)
		}
	}
	for budget := target; budget != nil; budget = budget.parent {
		if !contains(self, budget) {
			budget.usedByteCount.Add(byteCount)
			budget.reservedByteCount.Add(byteCount)
		}
	}
	root.admissionLock.Unlock()
	if self != target && byteCount != 0 {
		self.notifyCapacityChanged()
	}
	return true
}

// CapacityNotify returns a channel closed the next time a release or resize
// may make admission possible. Capture it before TryReserve to avoid a lost
// wakeup.
func (self *TransferMemoryBudget) CapacityNotify() <-chan struct{} {
	self = self.admissionRoot()
	var candidate *transferMemoryBudgetNotify
	for {
		if notify := self.notify.Load(); notify != nil {
			return notify.channel
		}
		if candidate == nil {
			candidate = &transferMemoryBudgetNotify{
				channel: make(chan struct{}),
			}
		}
		if self.notify.CompareAndSwap(nil, candidate) {
			return candidate.channel
		}
	}
}

func (self *TransferMemoryBudget) notifyCapacityChanged() {
	// Sibling admission can be blocked only by a shared ancestor. Publishing
	// and waking on the root prevents a release in one child being lost to a
	// waiting owner in another, including across role/manager generations.
	self = self.admissionRoot()
	// Releases are on the packet path and normally have no waiter. Avoid a
	// read-modify-write on the shared notification cache line in that case.
	// A subscriber that publishes just after this load performs TryReserve
	// afterward, so it observes this release as available capacity; if another
	// reserver wins first, that reserver's eventual release closes the channel.
	if self.notify.Load() != nil {
		if notify := self.notify.Swap(nil); notify != nil {
			close(notify.channel)
		}
	}
	self.notifyEligibleCapacityWaiters()
}

func (self *TransferMemoryBudget) addCapacityWaiter(
	waiter *transferMemoryBudgetWaiter,
) {
	self = self.admissionRoot()
	self.capacityWaitStateLock.Lock()
	defer self.capacityWaitStateLock.Unlock()
	if waiter.registered {
		return
	}
	waiter.previousCapacityWaiter = self.capacityWaitTail
	waiter.nextCapacityWaiter = nil
	if self.capacityWaitTail == nil {
		self.capacityWaitHead = waiter
	} else {
		self.capacityWaitTail.nextCapacityWaiter = waiter
	}
	self.capacityWaitTail = waiter
	waiter.registered = true
	self.capacityWaiterCount.Add(1)
}

func (self *TransferMemoryBudget) removeCapacityWaiter(
	waiter *transferMemoryBudgetWaiter,
) {
	self = self.admissionRoot()
	self.capacityWaitStateLock.Lock()
	defer self.capacityWaitStateLock.Unlock()
	self.removeCapacityWaiterWithLock(waiter)
}

func (self *TransferMemoryBudget) removeCapacityWaiterWithLock(
	waiter *transferMemoryBudgetWaiter,
) {
	if !waiter.registered {
		return
	}
	if waiter.previousCapacityWaiter == nil {
		self.capacityWaitHead = waiter.nextCapacityWaiter
	} else {
		waiter.previousCapacityWaiter.nextCapacityWaiter =
			waiter.nextCapacityWaiter
	}
	if waiter.nextCapacityWaiter == nil {
		self.capacityWaitTail = waiter.previousCapacityWaiter
	} else {
		waiter.nextCapacityWaiter.previousCapacityWaiter =
			waiter.previousCapacityWaiter
	}
	waiter.previousCapacityWaiter = nil
	waiter.nextCapacityWaiter = nil
	waiter.registered = false
	self.capacityWaiterCount.Add(-1)
}

// notifyEligibleCapacityWaiters grants capacity in FIFO order. A later waiter
// may not consume capacity at a budget where an earlier waiter is already
// waiting: otherwise a stream of small requests can take every incremental
// release and starve a large one indefinitely. Blocking is tracked per budget,
// so a waiter held up by one child ceiling does not stop a sibling child's
// waiter. Each grant is subtracted from a per-budget capacity snapshot, so a
// release does not wake every speculative P2P setup.
func (self *TransferMemoryBudget) notifyEligibleCapacityWaiters() {
	self = self.admissionRoot()
	if self.capacityWaiterCount.Load() == 0 {
		return
	}
	if self.Available() <= 0 {
		return
	}

	self.capacityWaitStateLock.Lock()
	defer self.capacityWaitStateLock.Unlock()
	// Only the uncommon intrusive-waiter path needs this scratch map. Track
	// grants per ancestor as well as at the root so a broad root does not wake
	// every setup behind a single newly freed child receive window. The map is
	// retained and cleared between passes so a release does not allocate.
	scratch := self.capacityWaitScratch
	if scratch == nil {
		scratch = make(map[*TransferMemoryBudget]transferMemoryBudgetWaitScratch)
		self.capacityWaitScratch = scratch
	} else {
		clear(scratch)
	}
	// Do not let the root's scratch map keep a retired child budget alive.
	defer clear(scratch)
	for waiter := self.capacityWaitHead; waiter != nil; {
		nextWaiter := waiter.nextCapacityWaiter
		requiredByteCount := max(0, waiter.requiredByteCount)
		eligible := true
		blocked := false
		impossible := false
		for budget := waiter.budget; budget != nil; budget = budget.parent {
			state := scratch[budget]
			if state.blocked {
				blocked = true
			}
			totalByteCount := budget.totalByteCount.Load()
			if totalByteCount < requiredByteCount {
				// A request larger than an empty budget can never be admitted;
				// it must not hold back waiters that can proceed.
				impossible = true
			}
			if eligible && requiredByteCount > max(0, totalByteCount-budget.usedByteCount.Load()-state.grantedByteCount) {
				eligible = false
			}
		}
		switch {
		case eligible && (!blocked || requiredByteCount == 0):
			self.removeCapacityWaiterWithLock(waiter)
			select {
			case waiter.notify <- struct{}{}:
				for budget := waiter.budget; budget != nil; budget = budget.parent {
					state := scratch[budget]
					state.grantedByteCount += requiredByteCount
					scratch[budget] = state
				}
			default:
				// A pending token means this waiter already has a grant. Do
				// not charge it twice; continue looking for another waiter.
			}
		case !eligible && !blocked && !impossible:
			// Hold later waiters at every level this request is waiting on.
			for budget := waiter.budget; budget != nil; budget = budget.parent {
				if requiredByteCount > max(0, budget.totalByteCount.Load()-budget.usedByteCount.Load()-scratch[budget].grantedByteCount) {
					state := scratch[budget]
					state.blocked = true
					scratch[budget] = state
				}
			}
		}
		waiter = nextWaiter
	}
}

// Counts returns the cumulative reserved/released byte counts.
// reserved-released equals the currently used bytes: it returns to zero when
// every borrowing queue is drained or cleared, so growth across a
// build/load/teardown cycle attributes a lost release.
func (self *TransferMemoryBudget) Counts() (reservedByteCount ByteCount, releasedByteCount ByteCount) {
	return self.reservedByteCount.Load(), self.releasedByteCount.Load()
}

// TransferMemoryBudgetStats is one coherent exact-admission sample. Root
// counters already include descendants; never sum them with child counters.
type TransferMemoryBudgetStats struct {
	TotalByteCount    ByteCount
	UsedByteCount     ByteCount
	ReservedByteCount ByteCount
	ReleasedByteCount ByteCount
}

func (self *TransferMemoryBudget) Stats() TransferMemoryBudgetStats {
	root := self.admissionRoot()
	root.admissionLock.Lock()
	defer root.admissionLock.Unlock()
	return self.statsWithLock()
}

// StatsWithDescendants samples this budget followed by the requested
// descendants under one admission lock. The fixed-size SDK diagnostic call
// uses this to compare role groups without inventing overlap between samples.
// Every requested budget must belong to this admission tree.
func (self *TransferMemoryBudget) StatsWithDescendants(descendants ...*TransferMemoryBudget) []TransferMemoryBudgetStats {
	root := self.admissionRoot()
	for _, budget := range descendants {
		if budget == nil || budget.admissionRoot() != root {
			panic("TransferMemoryBudget.StatsWithDescendants: unrelated budget")
		}
	}
	stats := make([]TransferMemoryBudgetStats, 1+len(descendants))
	root.admissionLock.Lock()
	defer root.admissionLock.Unlock()
	stats[0] = self.statsWithLock()
	for i, budget := range descendants {
		stats[i+1] = budget.statsWithLock()
	}
	return stats
}

func (self *TransferMemoryBudget) statsWithLock() TransferMemoryBudgetStats {
	return TransferMemoryBudgetStats{
		TotalByteCount:    self.totalByteCount.Load(),
		UsedByteCount:     self.usedByteCount.Load(),
		ReservedByteCount: self.reservedByteCount.Load(),
		ReleasedByteCount: self.releasedByteCount.Load(),
	}
}
