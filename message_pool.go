package connect

import (
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"hash/maphash"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/exp/maps"

	"google.golang.org/protobuf/proto"
)

var DefaultMessagePoolShardCount = func() int {
	if s := os.Getenv("URNETWORK_MESSAGE_POOL_SHARD_COUNT"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n >= 1 && n <= 256 {
			if n&(n-1) == 0 {
				return n
			}
		}
	}
	return 16
}()

// PoolMetrics tracks performance counters for the message relay pool.
// Counters use atomics so Get/Put on the hot path do not contend.
// SizeDistribution is created lazily so an unknown pool size cannot
// nil-dereference on first use.
type PoolMetrics struct {
	Hits             atomic.Uint64
	Misses           atomic.Uint64
	Returns          atomic.Uint64
	ActiveBuffers    atomic.Uint64
	GCPauses         atomic.Uint64
	SizeDistribution map[int]*atomic.Uint64
	LastResetTime    time.Time
}

var globalPoolMetrics = &PoolMetrics{
	SizeDistribution: map[int]*atomic.Uint64{},
	LastResetTime:    time.Now(),
}

var sizeDistMu sync.RWMutex

var initSizeDistOnce sync.Once

func initSizeDist() {
	sizeDistMu.Lock()
	defer sizeDistMu.Unlock()
	for _, size := range []int{2048, 4096, 16384, 32768, 65536} {
		globalPoolMetrics.SizeDistribution[size] = &atomic.Uint64{}
	}
}

// addSizeDistribution increments the per-size buffer counter for size.
// Lock-free fast path for the 5 known pool sizes (pre-populated by initSizeDist).
// Unknown sizes fall back to a locked lazy-create (cold path, rare in practice).
func addSizeDistribution(size int) {
	initSizeDistOnce.Do(initSizeDist)
	// Fast path (5 known pool sizes): read the pre-populated entry under a
	// read lock. RLock is required — the map is WRITTEN by the cold path and
	// the snapshot iterator, so an unlocked read races a concurrent map write
	// and crashes the process (`fatal: concurrent map read and map write`).
	sizeDistMu.RLock()
	counter, ok := globalPoolMetrics.SizeDistribution[size]
	sizeDistMu.RUnlock()
	if ok {
		counter.Add(1)
		return
	}
	// Cold path: unknown pool size — create entry under write lock.
	sizeDistMu.Lock()
	defer sizeDistMu.Unlock()
	if counter, ok := globalPoolMetrics.SizeDistribution[size]; ok {
		counter.Add(1)
	} else {
		counter = &atomic.Uint64{}
		globalPoolMetrics.SizeDistribution[size] = counter
		counter.Add(1)
	}
}

// new byte allocations in the connect package use pooled message buffers,
// either via `MessagePoolCopy` or `MessagePoolGet`.
// There are three rules for pooled messages:
// - an owner of a message should return the message to the pool with `MessagePoolReturn`
//
//	when no longer used.
//
// - message ownership is handed off on send/channel write.
//
//	If the caller wants to retain the passed message, it should call `MessagePoolShareReadOnly`
//	before calling send/channel write.
//
// - messages are valid only for duration of a receive callback.
//
//	If the receiver wants to keep the message longer, it shoudl call `MessagePoolShareReadOnly`
//	before the callback returns.
//
// Shared messages are returned to the pool the same as normal messages.
// `MessagePoolReturn`/`MessagePoolShareReadOnly` is a noop when using a `[]byte` that is not part of the pool.

// set this to true to tag messages with useful debugging information e.g. the creation site
// debugTags enables per-call-site tag accounting for the message pools:
// each Get/Put stamps the allocation with a maphash tag derived from the
// caller's file:line, and poolStats logs a per-tag return-ratio report every
// 60s. It is ON BY DEFAULT and permanent: the cost is one runtime.Caller
// pair per pool cycle on the packet path (low single-digit % CPU at max
// throughput), which is cheap next to the alternative — an unattributed
// buffer leak keeps growing until the provider restarts (LA7: 4.19M buffers
// taken and never given back before anyone could name the call site).
var debugTags atomic.Bool

func init() { debugTags.Store(true) }

// [8 byte id][1 byte tag][1 byte flags][2 byte ref count][1 byte shard index]
const MessagePoolMetaByteCount = 13
const MessagePoolFlagShared = uint8(0x01)

// MessagePoolRefusedShareCountMask/Shift address bits 1-7 of the flags byte,
// holding a saturating count (0-127) of MessagePoolShareReadOnly calls
// REFUSED on this buffer (refcount at uint16 max). Each refused share marks
// the buffer as one the caller must NOT pass to MessagePoolReturn without
// forgiveness: without tracking it, the refused share's eventual Return
// would over-decrement a legitimate owner's reference (L4 — previously only
// a log warning, undetectable by the caller). MessagePoolReturn treats a
// nonzero count as a signal to skip the decrement and consume ONE unit of
// forgiveness, so each refusal degrades exactly one future Return to a
// no-op — not just the first. A single bit (the original fix) could only
// forgive one refusal even when several stacked up on the same buffer,
// letting later no-op Returns fall through to a real decrement and
// over-release a legitimate owner's reference.
const MessagePoolRefusedShareCountShift = 1
const MessagePoolRefusedShareCountMask = uint8(0xFE)
const MessagePoolMaxRefusedShareCount = uint8(0x7F) // 127, saturating cap

var InitialMessagePoolByteCount = mib(2)

type poolShard struct {
	dropped      uint64
	mutex        sync.Mutex
	pool         [][]byte
	count        int
	nextId       uint64
	takenTags    [256]uint64
	returnedTags [256]uint64
	createdTags  [256]uint64
}

func newPoolShard(maxCount int) *poolShard {
	return &poolShard{
		pool:  make([][]byte, maxCount),
		count: 0,
	}
}

type messagePool struct {
	size       int
	shards     []*poolShard
	shardCount int
	shardMask  uint32
	shardNext  atomic.Uint64
}

func newMessagePool(size int, maxCount int) *messagePool {
	shardCount := DefaultMessagePoolShardCount
	// Per-shard freelist capacity has a floor of 1 buffer. At the shipped
	// defaults this distributes correctly (e.g. lowmem's 1 MiB budget yields
	// 512 pool entries / 16 shards = 32 per shard). If shard count is raised
	// significantly without raising the pool budget, this floor could inflate
	// memory beyond the intended per-class cap.
	maxCountPerShard := maxCount / shardCount
	if maxCountPerShard < 1 {
		maxCountPerShard = 1
	}

	mp := &messagePool{
		size:       size,
		shards:     make([]*poolShard, shardCount),
		shardCount: shardCount,
		shardMask:  uint32(shardCount - 1),
	}
	for i := range shardCount {
		mp.shards[i] = newPoolShard(maxCountPerShard)
	}
	return mp
}

// shard returns the poolShard at index without bounds checking; indexes come
// from nextShardIndex or from the shard-index meta byte of a message buffer.
func (self *messagePool) shard(index int) *poolShard {
	return self.shards[index]
}

// nextShardIndex returns the index of the next shard for Get, rotating
// round-robin across the shards by advancing an atomic counter and masking
// it with shardMask (the shard count must be a power of two).
func (self *messagePool) nextShardIndex() int {
	return int(self.shardNext.Add(1)-1) & int(self.shardMask)
}

// Resize replaces each shard's freelist with a new slice whose per-shard
// capacity is maxCount/shardCount (floor 1), keeping the first count entries
// and discarding the rest. Buffers already handed out are not invalidated —
// the shard count and the shard-index meta byte never change, so such a
// buffer can still be Put back later and will re-enter the freelist when
// there is room.
func (self *messagePool) Resize(maxCount int) {
	maxCountPerShard := maxCount / self.shardCount
	if maxCountPerShard < 1 {
		maxCountPerShard = 1
	}
	for _, shard := range self.shards {
		shard.mutex.Lock()
		newPool := make([][]byte, maxCountPerShard)
		newCount := copy(newPool, shard.pool[:shard.count])
		shard.pool = newPool
		shard.count = newCount
		shard.mutex.Unlock()
	}
}

// Clear empties every shard's freelist (count reset to 0 and entries nil'd)
// so the pooled buffers become garbage. It does not invalidate buffers
// currently held by callers; a later Put returns them to the empty freelist.
func (self *messagePool) Clear() {
	for _, shard := range self.shards {
		shard.mutex.Lock()
		for i := range shard.count {
			shard.pool[i] = nil
		}
		shard.count = 0
		shard.mutex.Unlock()
	}
}

// the returned does not come in an initialized zero state,
// i.e. it can have garbage bytes
func (self *messagePool) Get() []byte {
	shardIndex := self.nextShardIndex()
	shard := self.shard(shardIndex)

	shard.mutex.Lock()
	defer shard.mutex.Unlock()

	if 0 < shard.count {
		poolMessage := shard.pool[shard.count-1]
		shard.pool[shard.count-1] = nil
		shard.count -= 1
		poolMessage[self.size+12] = uint8(shardIndex)
		globalPoolMetrics.Hits.Add(1)
		globalPoolMetrics.ActiveBuffers.Add(1)
		addSizeDistribution(self.size)
		return poolMessage
	}

	// create a new message
	poolMessage := make([]byte, self.size+MessagePoolMetaByteCount)
	shard.nextId += 1
	binary.BigEndian.PutUint64(poolMessage[self.size:], shard.nextId)
	poolMessage[self.size+8] = 255
	poolMessage[self.size+12] = uint8(shardIndex)
	globalPoolMetrics.Misses.Add(1)
	globalPoolMetrics.ActiveBuffers.Add(1)
	addSizeDistribution(self.size)
	return poolMessage
}

// Put returns a message that was handed out by Get back to the pool. The
// owning shard is read from the meta byte at self.size+12, so the message
// must be a full-length buffer (cap self.size+MessagePoolMetaByteCount) that
// this pool produced — Put does not verify size, ownership, or the ref
// count, and does not reset any meta bytes (MessagePoolReturn clears the
// tag/flags/ref count under the shard lock before calling Put). The message
// is pushed onto the shard's freelist when there is capacity and silently
// dropped for GC otherwise. Put works after Clear or Resize: those only
// touch the freelist, never the meta bytes of outstanding buffers.
func (self *messagePool) Put(poolMessage []byte) {
	shardIndex := int(poolMessage[self.size+12])
	if shardIndex < 0 || shardIndex >= self.shardCount {
		return
	}
	shard := self.shard(shardIndex)

	shard.mutex.Lock()
	defer shard.mutex.Unlock()

	// The buffer is no longer active whether it is pooled or discarded, so
	// decrement regardless of the capacity branch (avoids monotonic drift).
	globalPoolMetrics.ActiveBuffers.Add(^uint64(0))
	if shard.count < len(shard.pool) {
		// note we do not need to zero out the message
		shard.pool[shard.count] = poolMessage
		shard.count += 1
		globalPoolMetrics.Returns.Add(1)
	} else {
		shard.dropped++
	}
}

// MessagePoolBucket holds aggregate taken/returned/created counts for one
// pool size class. All 5 pool sizes are returned by MessagePoolSummary.
type MessagePoolBucket struct {
	Dropped  uint64
	Size     int
	Taken    uint64
	Returned uint64
	Created  uint64
}

// MessagePoolSummary returns one MessagePoolBucket per pool size with
// totals summed across every shard and every tag. Each shard is read
// under its mutex so the snapshot is consistent.
func MessagePoolSummary() []MessagePoolBucket {
	buckets := make([]MessagePoolBucket, 0, 5)
	for _, pool := range orderedMessagePools() {
		var taken, returned, created, dropped uint64
		for _, shard := range pool.shards {
			func() {
				shard.mutex.Lock()
				defer shard.mutex.Unlock()
				dropped += shard.dropped
				for tag := range 256 {
					taken += shard.takenTags[tag]
					returned += shard.returnedTags[tag]
					created += shard.createdTags[tag]
				}
			}()
		}
		buckets = append(buckets, MessagePoolBucket{
			Size:     pool.size,
			Dropped:  dropped,
			Taken:    taken,
			Returned: returned,
			Created:  created,
		})
	}
	return buckets
}

// MessagePoolLeakHint returns the per-call-site tags with the worst
// returned/taken ratio, aggregated across all pool sizes and shards. It is
// the operator-facing leak attribution: with URNETWORK_POOL_DEBUG_TAGS=1
// enabled, each buffer Get stamps its caller (file:line) as a tag, so a
// leak shows up as a tag whose returned count stays well below taken over
// time. Returns the worst offenders sorted by (taken-returned) descending,
// each with caller, leak count, and return ratio. When debugTags is off,
// every allocation shares tag 0 and no caller mapping exists — the returned
// list is empty so callers can tell the feature is off.
func MessagePoolLeakHint(limit int) []MessagePoolLeakTag {
	if !debugTags.Load() || limit <= 0 {
		return nil
	}
	type agg struct {
		taken    uint64
		returned uint64
		created  uint64
	}
	byTag := make(map[uint8]*agg, 256)
	for _, pool := range orderedMessagePools() {
		for _, shard := range pool.shards {
			func() {
				shard.mutex.Lock()
				defer shard.mutex.Unlock()
				for tag := range 256 {
					if shard.takenTags[tag] == 0 {
						continue
					}
					a, ok := byTag[uint8(tag)]
					if !ok {
						a = &agg{}
						byTag[uint8(tag)] = a
					}
					a.taken += shard.takenTags[tag]
					a.returned += shard.returnedTags[tag]
					a.created += shard.createdTags[tag]
				}
			}()
		}
	}
	out := []MessagePoolLeakTag{}
	for tag, a := range byTag {
		if a.taken == 0 {
			continue
		}
		callers := func() string {
			debugStateLock.RLock()
			defer debugStateLock.RUnlock()
			return strings.Join(maps.Keys(tagCallers[tag]), "/")
		}()
		// Signed math: if a double-return ever makes returned > taken, or a
		// counter reset races a live goroutine, an unsigned subtraction
		// would underflow to a huge number and sort this tag to the TOP of
		// the report with an astronomically-lying leak count. Clamp below
		// zero and report honestly.
		leaked := int64(a.taken) - int64(a.returned)
		if leaked <= 0 {
			// Balanced (or over-returned) tags have no outstanding buffers;
			// they are not leak offenders and must not pad the report.
			continue
		}
		var returnedPct, reusedPct float64
		if a.taken > 0 {
			returnedPct = float64(a.returned) * 100 / float64(a.taken)
			reusedPct = 100 * float64(a.taken-a.created) / float64(a.taken)
		}
		out = append(out, MessagePoolLeakTag{
			Tag:         tag,
			Caller:      callers,
			Leaked:      uint64(leaked),
			ReturnedPct: returnedPct,
			ReusedPct:   reusedPct,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Leaked > out[j].Leaked })
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// MessagePoolLeakTag is one call site in the leak-hint report.
type MessagePoolLeakTag struct {
	Tag         uint8   `json:"tag"`
	Caller      string  `json:"caller"`
	Leaked      uint64  `json:"leaked"`
	ReturnedPct float64 `json:"returned_pct"`
	ReusedPct   float64 `json:"reused_pct"`
}

var orderedMessagePools = sync.OnceValue(func() []*messagePool {
	pools := []*messagePool{
		newMessagePool(2048, int(InitialMessagePoolByteCount/ByteCount(2048))),
		newMessagePool(4096, int(InitialMessagePoolByteCount/ByteCount(4096))),
		newMessagePool(16384, int(InitialMessagePoolByteCount/ByteCount(16384))),
		newMessagePool(32768, int(InitialMessagePoolByteCount/ByteCount(32768))),
		newMessagePool(65536, int(InitialMessagePoolByteCount/ByteCount(65536))),
	}

	if debugTags.Load() {
		// poolStats' per-tag breakdown is only meaningful when debugTags
		// assigns real caller tags; with it off every allocation is tag 0,
		// so this would otherwise log 5 near-empty Infof lines every 60s in
		// production for no diagnostic value.
		go HandleError(func() {
			poolStats(pools)
		})
	}

	return pools
})

func poolStats(pools []*messagePool) {
	watch := newPoolWatch()
	for {
		var stats []poolTagStat
		for _, pool := range pools {
			for tag := range 256 {
				var taken uint64
				var returned uint64
				var created uint64
				for _, shard := range pool.shards {
					func() {
						shard.mutex.Lock()
						defer shard.mutex.Unlock()
						taken += shard.takenTags[tag]
						returned += shard.returnedTags[tag]
						created += shard.createdTags[tag]
					}()
				}
				if 0 < taken {
					ratio := float32(returned) / float32(taken)
					reuse := float32(taken-created) / float32(taken)
					var caller string
					func() {
						debugStateLock.Lock()
						defer debugStateLock.Unlock()
						caller = poolCallerLabel(tagCallers[uint8(tag)])
					}()
					if !QuietLog() {
						DefaultLogger().Infof("pool[%d] tag=%d [%s] r=%d/t=%d/c=%d = %.2f%% return / %.2f%% reuse\n", pool.size, tag, caller, returned, taken, created, 100*ratio, 100*reuse)
					}
					stats = append(stats, poolTagStat{PoolSize: pool.size, Tag: tag, Caller: caller, Taken: taken, Returned: returned, Created: created})
				}
			}
		}

		// One line at the end of the dump says whether any of the above is a
		// problem, so nobody has to read the wall of counters to find out.
		if summary := watch.observe(stats); summary.Healthy() {
			if !QuietLog() {
				DefaultLogger().Infof("%s\n", summary)
			}
		} else {
			DefaultLogger().Warningf("%s\n", summary)
		}

		select {
		case <-time.After(60 * time.Second):
		}
	}
}

func ResizeMessagePools(maxByteCount ByteCount) {
	pools := orderedMessagePools()
	poolSizeCount := ByteCount(len(pools))
	for _, pool := range pools {
		pool.Resize(int(maxByteCount / poolSizeCount / ByteCount(pool.size)))
	}
}

// ResizeMessagePoolsPerClass applies the given maximum byte count directly as a ceiling
// for each message pool size class, instead of dividing it across the classes.
// This preserves the legacy buffer allocation semantics required by the provider.
func ResizeMessagePoolsPerClass(maxByteCount ByteCount) {
	pools := orderedMessagePools()
	for _, pool := range pools {
		pool.Resize(int(maxByteCount / ByteCount(pool.size)))
	}
}

func ClearMessagePools() {
	for _, pool := range orderedMessagePools() {
		pool.Clear()
	}
}

var seed = maphash.MakeSeed()
var debugStateLock sync.RWMutex
var tagCallers = map[uint8]map[string]bool{}

// pcToTag maps a [2]uintptr (pc pair) to its 8-bit tag. Updated
// Copy-On-Write on cold misses so the hot path is a single atomic load
// with zero allocations. This eliminates the 256-bucket collision
// blindness of the previous debugTagsSeen gate: two distinct call sites
// can share a tag, but each registers its own PC pair and both appear
// in the leak report.
var pcToTag atomic.Pointer[map[[2]uintptr]uint8]

// debugTag returns a stable tag for the caller site, and is allowed to be
// called on every pool Get on the packet path. Hot-path constraints:
//   - ZERO allocations (runtime.Callers into a stack buffer + maphash).
//   - No global caller-registry lock on the common path. The lock was
//     previously held on EVERY call, serializing all shards through one
//     cache line — the exact contention the sharded pool exists to avoid.
//     Instead a COW map keyed by PC pair is used; the common case is a
//     single atomic load + map lookup.
//
// The tag is then stored in each buffer's 13-byte header, so Put reads it
// back from the buffer and never needs to call debugTag() again — that is
// where the old implementation's per-Put lock hurt most.
func debugTag() uint8 {
	var pcs [2]uintptr
	// Frames: 0=runtime.Callers, 1=debugTag, 2=the public pool function that
	// called debugTag (MessagePoolGet, MessagePoolCopy, ProtoMarshal, ...),
	// 3=the external call site we want to attribute. Every debugTag caller
	// must therefore be a public pool function invoked directly by client
	// code, never a wrapper around another public pool function.
	n := runtime.Callers(3, pcs[:])
	if n < 1 {
		return 0
	}
	// Hash both returned PCs: a caller that spans two frames gets the same
	// tag regardless of which frame the micro-optimizer inlined away.
	var b [16]byte
	binary.LittleEndian.PutUint64(b[0:8], uint64(pcs[0]))
	binary.LittleEndian.PutUint64(b[8:16], uint64(pcs[1]))
	tag := uint8(maphash.Bytes(seed, b[:]))

	key := pcs // key is [2]uintptr, comparable

	// Fast path: read the COW map; if key exists, return its tag.
	if m := pcToTag.Load(); m != nil {
		if t, ok := (*m)[key]; ok {
			return t
		}
	}

	// Cold path: first sighting of this call site.
	debugStateLock.Lock()
	defer debugStateLock.Unlock()
	if m := pcToTag.Load(); m != nil {
		if t, ok := (*m)[key]; ok {
			return t
		}
	}
	return registerDebugTagLocked(key, pcs, tag)
}

// registerDebugTagLocked assigns a tag to a newly seen call site and records
// its caller string. Tags are 8-bit, so two call sites can hash to the same
// tag; because the leak report aggregates counters per tag, a shared tag would
// make it impossible to tell which site leaked. A hash collision therefore
// probes for the next unused tag (0 is reserved for "untagged"). Only when
// all 255 tags are taken do call sites share one. Caller holds debugStateLock.
func registerDebugTagLocked(key [2]uintptr, pcs [2]uintptr, hashed uint8) uint8 {
	tag := hashed
	for i := 0; i < 256; i++ {
		candidate := hashed + uint8(i)
		if candidate == 0 {
			continue
		}
		if _, used := tagCallers[candidate]; !used {
			tag = candidate
			break
		}
	}
	if tag == 0 {
		tag = 1
	}

	newM := make(map[[2]uintptr]uint8)
	if m := pcToTag.Load(); m != nil {
		for k, v := range *m {
			newM[k] = v
		}
	}
	newM[key] = tag
	pcToTag.Store(&newM)

	callers, ok := tagCallers[tag]
	if !ok {
		callers = map[string]bool{}
		tagCallers[tag] = callers
	}
	// pcs are return addresses from runtime.Callers; CallersFrames applies the
	// return-address adjustment so the recorded line is the call site, not the
	// instruction after it (FuncForPC(pc).FileLine(pc) can name the next line).
	returnPCs := make([]uintptr, 0, len(pcs))
	for _, pc := range pcs {
		if pc != 0 {
			returnPCs = append(returnPCs, pc)
		}
	}
	if len(returnPCs) > 0 {
		frames := runtime.CallersFrames(returnPCs)
		for {
			frame, more := frames.Next()
			if frame.File != "" {
				callers[fmt.Sprintf("%s:%d", filepath.Base(frame.File), frame.Line)] = true
			}
			if !more {
				break
			}
		}
	}
	return tag
}

func ResetMessagePoolStats() {
	for _, pool := range orderedMessagePools() {
		for _, shard := range pool.shards {
			func() {
				shard.mutex.Lock()
				defer shard.mutex.Unlock()
				shard.dropped = 0
				for tag := range 256 {
					shard.takenTags[tag] = 0
					shard.returnedTags[tag] = 0
					shard.createdTags[tag] = 0
				}
			}()
		}
	}
}

func MessagePoolStats() map[int]map[int]float32 {
	sizeTagRatios := map[int]map[int]float32{}
	for _, pool := range orderedMessagePools() {
		tagRatios := map[int]float32{}
		for tag := range 256 {
			var taken uint64
			var returned uint64
			for _, shard := range pool.shards {
				func() {
					shard.mutex.Lock()
					defer shard.mutex.Unlock()
					taken += shard.takenTags[tag]
					returned += shard.returnedTags[tag]
				}()
			}
			if 0 < taken {
				ratio := float32(returned) / float32(taken)
				tagRatios[tag] = ratio
			}
		}
		sizeTagRatios[pool.size] = tagRatios
	}
	return sizeTagRatios
}

// MessagePoolTotals returns the aggregate taken/returned counts for one pool
// size, summed across every shard and every tag. This is the pool-contract
// view used by leak regression tests: per-tag ratios are a diagnostic, but a
// buffer that is taken and returned through any tag must balance globally.
func MessagePoolTotals(size int) (taken uint64, returned uint64) {
	for _, pool := range orderedMessagePools() {
		if pool.size != size {
			continue
		}
		for _, shard := range pool.shards {
			func() {
				shard.mutex.Lock()
				defer shard.mutex.Unlock()
				for tag := range 256 {
					taken += shard.takenTags[tag]
					returned += shard.returnedTags[tag]
				}
			}()
		}
	}
	return taken, returned
}

func MessagePoolReadAll(r io.Reader) ([]byte, error) {
	return MessagePoolReadAllWithTag(r, 0)
}

func MessagePoolReadAllWithTag(r io.Reader, tag uint8) ([]byte, error) {
	orderedMessagePools := orderedMessagePools()

	b, _ := MessagePoolGetDetailedWithTag(orderedMessagePools[0].size, tag)
	i := 0
	for j := 0; j < len(orderedMessagePools); j += 1 {
		for i < len(b) {
			n, err := r.Read(b[i:])
			if n > 0 {
				i += n
			}
			if err != nil {
				if err == io.EOF {
					return b[:i], nil
				}
				MessagePoolReturn(b)
				return nil, err
			}
			if n == 0 {
				return b[:i], nil
			}
		}

		if len(orderedMessagePools) <= j+1 {
			break
		}

		b2, _ := MessagePoolGetDetailedWithTag(orderedMessagePools[j+1].size, tag)
		copy(b2, b)
		MessagePoolReturn(b)
		b = b2
	}

	out := make([]byte, i, 2*i)
	copy(out, b)
	defer MessagePoolReturn(b)
	for {
		n, err := r.Read(b)
		if n > 0 {
			out = append(out, b[:n]...)
		}
		if err != nil {
			if err == io.EOF {
				return out, nil
			}
			// Preserve the historical contract that (non-EOF) errors yield a nil buffer
			// (callers do not expect to MessagePoolReturn on the error path).
			// We still consumed the bytes (preventing reader desync on streams).
			return nil, err
		}
		if n == 0 {
			return out, nil
		}
	}
}

func MessagePoolCopy(message []byte) []byte {
	// Stamp the tag here, not via MessagePoolCopyDetailed: debugTag attributes
	// the frame that called the public pool function, so an extra wrapper
	// frame would make every MessagePoolCopy caller share one tag.
	var tag uint8
	if debugTags.Load() {
		tag = debugTag()
	}
	b, _ := MessagePoolCopyDetailedWithTag(message, tag)
	return b
}

func MessagePoolCopyDetailed(message []byte) ([]byte, bool) {
	var tag uint8
	if debugTags.Load() {
		tag = debugTag()
	}
	return MessagePoolCopyDetailedWithTag(message, tag)
}

func MessagePoolCopyDetailedWithTag(message []byte, tag uint8) ([]byte, bool) {
	poolMessage, pooled := MessagePoolGetDetailedWithTag(len(message), tag)
	copy(poolMessage, message)
	return poolMessage, pooled
}

func MessagePoolGet(n int) []byte {
	// See MessagePoolCopy: stamp the tag at the public-function depth.
	var tag uint8
	if debugTags.Load() {
		tag = debugTag()
	}
	b, _ := MessagePoolGetDetailedWithTag(n, tag)
	return b
}

func MessagePoolGetDetailed(n int) ([]byte, bool) {
	var tag uint8
	if debugTags.Load() {
		tag = debugTag()
	}
	return MessagePoolGetDetailedWithTag(n, tag)
}

func MessagePoolGetDetailedWithTag(n int, tag uint8) ([]byte, bool) {
	orderedMessagePools := orderedMessagePools()

	for _, pool := range orderedMessagePools {
		if n <= pool.size {
			poolMessage := pool.Get()
			c := poolMessage[pool.size+8] == 255
			poolMessage[pool.size+8] = tag
			id := binary.BigEndian.Uint64(poolMessage[pool.size:])

			shardIndex := int(poolMessage[pool.size+12])
			shard := pool.shard(shardIndex)

			func() {
				shard.mutex.Lock()
				defer shard.mutex.Unlock()

				if c {
					shard.createdTags[tag] += 1
				}
				shard.takenTags[tag] += 1

				count := binary.BigEndian.Uint16(poolMessage[pool.size+10:])

				if count != 0 {
					err := fmt.Errorf("message[%d] already taken", id)
					DefaultLogger().Errorf("[mp]%s", ErrorJson(err, debug.Stack()))
					panic(err)
				} else {
					binary.BigEndian.PutUint16(poolMessage[pool.size+10:], 1)
				}
			}()

			return poolMessage[:n], true
		}
	}
	// allocate a new message
	poolMessage := make([]byte, n+MessagePoolMetaByteCount)
	return poolMessage[:n], false
}

func MessagePoolReturn(message []byte) bool {
	orderedMessagePools := orderedMessagePools()

	c := cap(message)
	for _, pool := range orderedMessagePools {
		if c == pool.size+MessagePoolMetaByteCount {
			poolMessage := message[:c]
			id := binary.BigEndian.Uint64(poolMessage[pool.size:])

			tag := poolMessage[pool.size+8]
			shardIndex := int(poolMessage[pool.size+12])
			if shardIndex < 0 || shardIndex >= pool.shardCount {
				return false
			}
			shard := pool.shard(shardIndex)

			r := false
			func() {
				shard.mutex.Lock()
				defer shard.mutex.Unlock()

				count := binary.BigEndian.Uint16(poolMessage[pool.size+10:])
				refusedCount := (poolMessage[pool.size+9] & MessagePoolRefusedShareCountMask) >> MessagePoolRefusedShareCountShift
				if refusedCount != 0 {
					// L4: this buffer has one or more refused
					// MessagePoolShareReadOnly calls outstanding (refcount
					// overflow). Its refcount does NOT include those failed
					// shares, so consuming a Return for one would
					// over-decrement a legitimate owner's reference.
					// Degrade to a no-op return: consume one unit of
					// forgiveness and skip the decrement entirely. Only
					// once every refused share has been forgiven does a
					// Return resume decrementing for real.
					refusedCount--
					poolMessage[pool.size+9] = (poolMessage[pool.size+9] &^ MessagePoolRefusedShareCountMask) |
						(refusedCount << MessagePoolRefusedShareCountShift)
					DefaultLogger().Warningf("[mp]return message[%d] flagged no-return (refused share); skipping decrement", id)
				} else if count == 0 {
					if debugTags.Load() {
						err := fmt.Errorf("[mp]return message[%d] not taken", id)
						DefaultLogger().Errorf("[mp]%s", ErrorJson(err, debug.Stack()))
					}
				} else if count == 1 {
					// reset metadata under the lock so a concurrent Share sees
					// count==0 and bails before the buffer reaches the freelist
					poolMessage[pool.size+8] = 0
					poolMessage[pool.size+9] = 0
					binary.BigEndian.PutUint16(poolMessage[pool.size+10:], 0)
					r = true
					shard.returnedTags[tag] += 1
				} else {
					binary.BigEndian.PutUint16(poolMessage[pool.size+10:], count-1)
				}
			}()

			if r {
				pool.Put(poolMessage)
				return true
			}
			return false
		}
	}
	// else drop the message, let it gc
	return false
}

func MessagePoolShareReadOnly(message []byte) []byte {
	orderedMessagePools := orderedMessagePools()

	c := cap(message)
	for _, pool := range orderedMessagePools {
		if c == pool.size+MessagePoolMetaByteCount {
			poolMessage := message[:c]
			id := binary.BigEndian.Uint64(poolMessage[pool.size:])

			shardIndex := int(poolMessage[pool.size+12])
			if shardIndex < 0 || shardIndex >= pool.shardCount {
				return message
			}
			shard := pool.shard(shardIndex)

			func() {
				shard.mutex.Lock()
				defer shard.mutex.Unlock()

				count := binary.BigEndian.Uint16(poolMessage[pool.size+10:])
				if count == 0 {
					DefaultLogger().Warningf("[mp]share message[%d] not taken", id)
				} else if count == ^uint16(0) {
					// G-M5 fix: refuse share at uint16 max to prevent
					// overflow wrapping to 0 (which reads as "not taken"
					// everywhere else → cross-flow data corruption).
					//
					// L4 fix: bump the refused-share count so the (contract-
					// violating) caller that returns this buffer anyway is
					// caught by MessagePoolReturn, which skips the decrement
					// for buffers with outstanding refusals — a no-op
					// return, not an over-decrement of a legitimate owner's
					// reference. A saturating counter (not a single bit) so
					// stacked refusals each get their own forgiveness.
					flags := poolMessage[pool.size+9]
					refusedCount := (flags & MessagePoolRefusedShareCountMask) >> MessagePoolRefusedShareCountShift
					if refusedCount < MessagePoolMaxRefusedShareCount {
						refusedCount++
					} else {
						DefaultLogger().Warningf("[mp]share message[%d] refused-share count saturated at %d", id, MessagePoolMaxRefusedShareCount)
					}
					poolMessage[pool.size+9] = (flags &^ MessagePoolRefusedShareCountMask) |
						(refusedCount << MessagePoolRefusedShareCountShift)
					DefaultLogger().Warningf("[mp]share message[%d] refcount overflow, refusing (flagged no-return)", id)
				} else {
					binary.BigEndian.PutUint16(poolMessage[pool.size+10:], count+1)
					poolMessage[pool.size+9] |= MessagePoolFlagShared
				}
			}()

			return message
		}
	}
	// not a pool message
	return message
}

func MessagePoolCheck(message []byte) (pooled bool, shared bool) {
	orderedMessagePools := orderedMessagePools()

	c := cap(message)
	for _, pool := range orderedMessagePools {
		if c == pool.size+MessagePoolMetaByteCount {
			poolMessage := message[:c]

			shardIndex := int(poolMessage[pool.size+12])
			if shardIndex < 0 || shardIndex >= pool.shardCount {
				return
			}
			shard := pool.shard(shardIndex)

			func() {
				shard.mutex.Lock()
				defer shard.mutex.Unlock()

				count := binary.BigEndian.Uint16(poolMessage[pool.size+10:])
				if 0 < count {
					pooled = true
					shared = poolMessage[pool.size+9]&MessagePoolFlagShared != 0
				}
			}()

			return
		}
	}
	// not a pool message
	return
}

func ProtoMarshal(m proto.Message) ([]byte, error) {
	var tag uint8
	if debugTags.Load() {
		tag = debugTag()
	}
	return ProtoMarshalWithTag(m, tag)
}

func ProtoMarshalWithTag(m proto.Message, tag uint8) ([]byte, error) {
	if m == nil {
		return nil, nil
	}

	buf, _ := MessagePoolGetDetailedWithTag(proto.Size(m), tag)

	out, err := proto.MarshalOptions{}.MarshalAppend(buf[:0], m)
	if err != nil {
		MessagePoolReturn(buf)
		return nil, err
	}
	if cap(out) != cap(buf) {
		MessagePoolReturn(buf)
	}
	return out, nil
}

func ProtoUnmarshal(b []byte, m proto.Message) error {
	return proto.Unmarshal(b, m)
}

func EncodeBase64(enc *base64.Encoding, src []byte) string {
	buf := MessagePoolGet(enc.EncodedLen(len(src)))
	defer MessagePoolReturn(buf)
	enc.Encode(buf, src)
	return string(buf)
}

func DecodeBase64(enc *base64.Encoding, s string) ([]byte, error) {
	sbuf := MessagePoolGet(len(s))
	defer MessagePoolReturn(sbuf)
	copy(sbuf, s)
	buf := MessagePoolGet(enc.DecodedLen(len(s)))
	n, err := enc.Decode(buf, sbuf)
	if err != nil {
		MessagePoolReturn(buf)
		return nil, err
	}
	return buf[:n], nil
}

// EnhancedMetrics returns a JSON-friendly snapshot of the message pool
// performance counters: hit/miss/return counts, active buffers, live pooled
// capacity, GC pauses, and the per-size distribution. Exposed by the
// provider at /metrics/pool (loopback-only). It locks each shard briefly to
// sum live capacity, so it is intended for occasional operator pulls, not
// tight polling.
func EnhancedMetrics() map[string]any {
	var totalPooled, dropped uint64
	for _, pool := range orderedMessagePools() {
		for _, shard := range pool.shards {
			func() {
				shard.mutex.Lock()
				defer shard.mutex.Unlock()
				totalPooled += uint64(shard.count)
				dropped += shard.dropped
			}()
		}
	}

	gcPauses := sampleGCPauses()

	sizeDistribution := map[string]uint64{}
	// RLock: the snapshot only reads this map; a read lock still excludes the
	// cold-path writer (which takes Lock), so the iteration never races a map
	// write, while letting concurrent fast-path readers proceed.
	sizeDistMu.RLock()
	for size, count := range globalPoolMetrics.SizeDistribution {
		sizeDistribution[fmt.Sprintf("%d", size)] = count.Load()
	}
	sizeDistMu.RUnlock()

	return map[string]any{
		"dropped":           dropped,
		"hits":              globalPoolMetrics.Hits.Load(),
		"misses":            globalPoolMetrics.Misses.Load(),
		"returns":           globalPoolMetrics.Returns.Load(),
		"active_buffers":    globalPoolMetrics.ActiveBuffers.Load(),
		"pooled_buffers":    totalPooled,
		"gc_pauses":         gcPauses,
		"size_distribution": sizeDistribution,
		"last_reset_time":   globalPoolMetrics.LastResetTime.Format(time.RFC3339),
	}
}

// sampleGCPauses returns the current number of completed GC cycles via
// runtime/metrics (lock-free, no stop-the-world, unlike runtime.ReadMemStats,
// which the fork deliberately avoids). It reads synchronously on each pull,
// so binaries that never query /metrics/pool start no background goroutine.
func sampleGCPauses() uint64 {
	samples := []metrics.Sample{{Name: "/gc/cycles/total"}}
	metrics.Read(samples)
	switch samples[0].Value.Kind() {
	case metrics.KindUint64:
		return samples[0].Value.Uint64()
	case metrics.KindFloat64:
		return uint64(samples[0].Value.Float64())
	}
	return 0
}
