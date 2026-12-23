package core

import (
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-playground/cache/v2/internal/node"
	"github.com/go-playground/cache/v2/internal/policy"
	"github.com/go-playground/cache/v2/internal/readbuf"
	"github.com/go-playground/cache/v2/internal/table"
	"github.com/go-playground/cache/v2/internal/xruntime"
)

const (
	// shardsPerProc is how many shards an engine gets per processor, so writers to different keys rarely meet.
	shardsPerProc = 8
	// minShardEntries is the fewest entries a shard may hold. Keys spread unevenly over shards, which matters more the
	// smaller they are.
	minShardEntries = 128
	// minShardWeight is minShardEntries for weighted caches, whose entries must each fit within one shard.
	minShardWeight = 1 << 20
)

// maxReservedEntries bounds how much of the index is reserved at build. Capacities up to it, which covers nearly all
// caches, get their whole index up front and never resize. Larger ones start at this size and grow towards their
// exact bound in a few doublings, so an enormous capacity used to mean "practically unbounded" does not reserve
// gigabytes (2^30 entries would be 18 GB) for entries that may never arrive.
const maxReservedEntries = 1 << 20

// Sweep pacing: at most one sweep of a shard per sweepInterval, each scanning sweepBuckets root buckets per round for
// up to sweepMaxRounds rounds.
const (
	sweepInterval  = int64(time.Millisecond)
	sweepBuckets   = 32
	sweepMaxRounds = 8
)

// shard is an independent slice of the key space with its own share of the capacity.
type shard[K comparable, V any] struct {
	e      *Engine[K, V]
	table  *table.Table[K, V]
	policy policy.Policy[K, V]
	inline policy.InlineAccessor[K, V]
	reads  *readbuf.Buffer[node.Node[K, V]]

	onEvictFn policy.EvictFunc[K, V]
	onSweepFn func(*node.Node[K, V])
	onReadFn  func(*node.Node[K, V])
	// unwantedFn reports whether no writer waits for mu.
	unwantedFn func() bool

	// Everything above is read-only once built and read by every operation; everything below is written under mu. The
	// padding keeps them on separate cache lines so writers do not invalidate readers' cached copies.
	_ [xruntime.CacheLine]byte

	// mu guards every write to the table, the policy and each node's policy links, slot and in-policy flag, and makes
	// its holder the single consumer of reads. In the direct mode it also guards reads and overwrites.
	mu sync.Mutex
	// waiting counts the writers blocked on mu, which readers must not compete with.
	waiting   atomic.Int32
	pending   Evictions[K, V]
	evictions uint64

	now          int64
	sweepCursor  uint64
	nextSweep    atomic.Int64
	sweepSeen    int
	sweepExpired int

	_ [xruntime.CacheLine]byte
}

// shardsFor returns how many shards, a power of two, suit capacity and the processors available.
func shardsFor(capacity uint64, weighted bool) uint64 {
	if shardsForTesting != 0 {
		return shardsForTesting
	}
	least := uint64(minShardEntries)
	if weighted {
		least = minShardWeight
	}
	want := uint64(runtime.GOMAXPROCS(0) * shardsPerProc)
	n := uint64(1)
	for n < want && capacity/(2*n) >= least {
		n *= 2
	}
	return n
}

// shardCapacity returns shard i's share of capacity over n shards; the shares sum to exactly capacity.
func shardCapacity(capacity, n, i uint64) uint64 {
	if i < capacity%n {
		return capacity/n + 1
	}
	return capacity / n
}

func (s *shard[K, V]) init(e *Engine[K, V], cfg Config[K, V], capacity uint64) {
	s.e = e
	s.policy = cfg.newPolicy(capacity)
	s.table = newTable(cfg, capacity, len(e.shards))
	if e.direct {
		// Reads hold mu and apply to the policy immediately.
	} else if inline, ok := s.policy.(policy.InlineAccessor[K, V]); ok {
		s.inline = inline
	} else {
		s.reads = readbuf.New[node.Node[K, V]]()
	}
	s.onEvictFn = s.onEvict
	s.onSweepFn = s.onSweep
	s.onReadFn = s.onRead
	s.unwantedFn = func() bool { return s.waiting.Load() == 0 }
}

// newTable sizes the table for unweighted caches, whose capacity is an entry count, for capacity up front (see
// maxReservedEntries) and bounds its growth to exactly what capacity needs. Weighted caches cannot know their entry
// count, so their table starts small and grows on demand. Writers hold the shard's mutex, so the table needs no locks.
func newTable[K comparable, V any](cfg Config[K, V], capacity uint64, shards int) *table.Table[K, V] {
	if cfg.weigher != nil {
		return table.NewUnsynchronized[K, V](0, 0)
	}
	bound := int(min(capacity, math.MaxInt32))
	return table.NewUnsynchronized[K, V](min(bound, maxReservedEntries/shards), bound)
}

// lookup returns the node mapped to k and its item, or nil and nil. Only when the node was sealed after being found does
// it lock, to see what replaced it.
func (s *shard[K, V]) lookup(h uint64, k K) (*node.Node[K, V], *node.Item[V]) {
	n := s.table.Get(h, k)
	if n == nil {
		return nil, nil
	}
	if it := n.Item(); it != nil {
		return n, it
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if n = s.table.Get(h, k); n == nil {
		return nil, nil
	}
	return n, n.Item()
}

// recordAccess records a read or overwrite of n without waiting for any lock.
func (s *shard[K, V]) recordAccess(n *node.Node[K, V]) Evictions[K, V] {
	if s.inline != nil {
		s.inline.InlineAccess(n)
		return nil
	}
	if s.reads.Add(n) != readbuf.Full {
		return nil
	}
	evs := s.tryDrainReads()
	s.reads.Add(n)
	return evs
}

// trySweep sweeps if one is due and mu is free, so that a shard which is only ever overwritten still reclaims expired
// entries.
func (s *shard[K, V]) trySweep(now int64) Evictions[K, V] {
	if s.e.expiryMode == expireNever || now < s.nextSweep.Load() || !s.mu.TryLock() {
		return nil
	}
	return s.unlockAt(now)
}

// tryDrainReads applies buffered reads unless mu is taken or wanted by a writer, or another reader is already doing so
// for any shard, in which case further reads are dropped until a buffer has room. Letting every core drain at once made pure reads up to
// 3x slower, as cores kept taking policy state from each other. Readers of a hot key fill the buffer faster than it
// drains, so without giving way they would hold mu almost constantly and writers would wait for microseconds.
func (s *shard[K, V]) tryDrainReads() Evictions[K, V] {
	if s.waiting.Load() > 0 || s.e.draining.Load() || !s.e.draining.CompareAndSwap(false, true) {
		return nil
	}
	defer s.e.draining.Store(false)
	if !s.mu.TryLock() {
		return nil
	}
	s.reads.DrainWhile(s.onReadFn, s.unwantedFn)
	return s.unlock()
}

// lock acquires mu for a write.
//
// While reads of the shard do not collide its buffer has a single stripe, which is applied first so that evictions see every earlier access. Once they do collide, writes leave the stripes to the
// readers that fill them: visiting every core's stripe under mu made mixed workloads up to 2.7x slower.
func (s *shard[K, V]) lock() {
	if !s.mu.TryLock() {
		s.waiting.Add(1)
		s.wait()
		s.waiting.Add(-1)
	}
	if s.reads != nil && s.reads.Stripes() == 1 {
		s.drainReads()
	}
}

// lockSpins is how often a writer retries mu before blocking. It is rarely held for even a microsecond, a fraction of
// what parking and waking a goroutine costs.
const lockSpins = 1000

// wait acquires mu, spinning first unless there is a single processor, on which its holder could not proceed.
func (s *shard[K, V]) wait() {
	for spins := 0; spins < lockSpins && !s.e.direct; spins++ {
		if s.mu.TryLock() {
			return
		}
	}
	s.mu.Lock()
}

// drainReads applies every buffered read. Requires mu.
func (s *shard[K, V]) drainReads() {
	if s.reads != nil {
		s.reads.Drain(s.onReadFn)
	}
}

// unlock sweeps expired entries if a sweep is due, then releases mu, returning pending notifications.
func (s *shard[K, V]) unlock() Evictions[K, V] {
	var now int64
	if s.e.expiryMode != expireNever {
		now = s.e.now()
	}
	return s.unlockAt(now)
}

// unlockAt is unlock reusing the caller's clock reading. One taken before waiting for mu only delays a sweep.
func (s *shard[K, V]) unlockAt(now int64) Evictions[K, V] {
	if s.e.expiryMode != expireNever {
		s.now = now
		s.sweep()
	}
	evs := s.pending
	s.pending = nil
	s.mu.Unlock()
	return evs
}

// put maps n's key to n, replacing any existing entry. Requires mu.
func (s *shard[K, V]) put(n *node.Node[K, V]) {
	old := s.table.Store(n)
	n.SetInPolicy(true)
	if old == nil {
		s.policy.Add(n, s.onEvictFn)
		return
	}
	// Sealed only now that n is mapped, so a reader finding old sealed finds n next.
	s.seal(old)
	old.SetInPolicy(false)
	s.policy.Update(old, n, s.onEvictFn)
}

// drop stops tracking and unmaps n, which must be mapped and just sealed. Requires mu.
func (s *shard[K, V]) drop(n *node.Node[K, V]) {
	s.policy.Remove(n)
	s.unmap(n)
}

func (s *shard[K, V]) unmap(n *node.Node[K, V]) {
	n.SetInPolicy(false)
	s.table.DeleteNode(n)
}

// seal ends lock-free overwrites of n, which is about to be or was just unmapped, and returns its final item. The direct
// mode has none to end. Requires mu.
func (s *shard[K, V]) seal(n *node.Node[K, V]) *node.Item[V] {
	if s.e.direct {
		return n.Inline()
	}
	return n.Seal()
}

// sealExpired is seal only if n, which must be mapped, has expired by now, else it returns nil. Requires mu.
func (s *shard[K, V]) sealExpired(n *node.Node[K, V], now int64) *node.Item[V] {
	if !s.e.direct {
		return n.SealExpired(now)
	}
	if it := n.Inline(); it.IsExpired(now) {
		return it
	}
	return nil
}

// expire reclaims n, which a reader found expired, unless a writer unmapped or overwrote it first. Hot expired keys are
// thus freed immediately rather than by the sweep, and later reads of them miss without locking.
func (s *shard[K, V]) expire(n *node.Node[K, V]) Evictions[K, V] {
	s.lock()
	s.reclaim(n, s.e.now())
	return s.unlock()
}

// reclaim evicts n if it is mapped and has expired by now, reporting whether it did. Requires mu.
func (s *shard[K, V]) reclaim(n *node.Node[K, V], now int64) bool {
	if !n.InPolicy() {
		return false
	}
	it := s.sealExpired(n, now)
	if it == nil {
		return false
	}
	s.drop(n)
	s.recordEviction(n, it, CauseExpired)
	return true
}

func (s *shard[K, V]) recordEviction(n *node.Node[K, V], it *node.Item[V], cause Cause) {
	s.evictions++
	if s.e.onEviction != nil {
		s.pending = append(s.pending, Evicted[K, V]{Key: n.Key, Value: it.Value, Cause: cause})
	}
}

// onEvict handles a node the policy has already unlinked.
func (s *shard[K, V]) onEvict(n *node.Node[K, V]) {
	it := s.seal(n)
	s.unmap(n)
	s.recordEviction(n, it, CauseSize)
}

// onRead applies a buffered read, unless n was removed or replaced since.
func (s *shard[K, V]) onRead(n *node.Node[K, V]) {
	if n.InPolicy() {
		s.policy.Access(n)
	}
}

// clear removes every entry. Requires mu.
func (s *shard[K, V]) clear() {
	s.policy.Clear(func(n *node.Node[K, V]) {
		s.seal(n)
		s.unmap(n)
	})
}

// sweep reclaims expired entries incrementally, Redis style. Expired entries are never returned regardless; sweeping
// only frees their capacity sooner. Checking an entry is a likely cache miss, so sweeps run at most once per
// sweepInterval and scan a bounded run of buckets from a persistent cursor, continuing for more rounds only while a
// round finds at least a quarter of its entries expired.
func (s *shard[K, V]) sweep() {
	if s.now < s.nextSweep.Load() {
		return
	}
	s.nextSweep.Store(s.now + sweepInterval)
	for range sweepMaxRounds {
		s.sweepSeen, s.sweepExpired = 0, 0
		s.sweepCursor = s.table.Scan(s.sweepCursor, sweepBuckets, s.onSweepFn)
		if s.sweepSeen > 0 && s.sweepExpired*4 < s.sweepSeen {
			return
		}
	}
}

// sweepAll reclaims every expired entry. Requires mu.
func (s *shard[K, V]) sweepAll() {
	if s.e.expiryMode == expireNever {
		return
	}
	s.now = s.e.now()
	s.table.Range(func(n *node.Node[K, V]) bool {
		s.onSweep(n)
		return true
	})
}

// onSweep reclaims n if it has expired.
func (s *shard[K, V]) onSweep(n *node.Node[K, V]) {
	s.sweepSeen++
	if s.reclaim(n, s.now) {
		s.sweepExpired++
	}
}
