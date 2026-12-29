// Package core is the policy-agnostic concurrent cache engine.
//
// An engine is split into shards by key hash, each a table and a policy guarded by one mutex. Inserting and removing
// take the shard's mutex and update both together, so a node is mapped exactly when the policy tracks it. Reads, and
// overwrites that keep an entry's weight, are lock-free: a table lookup, an expiry check, an atomic load or swap of the
// node's item, and either an inline atomic access (S3-FIFO) or a lossy buffered event, which a later insert into the
// shard, or an operation finding the buffer full, applies to the policy. No background goroutine is needed.
//
// Shards are merged when an entry turns out too heavy for them, see fit. Otherwise at most one is locked at a time. No
// user code (weighers, expiry functions, eviction callbacks) ever runs under a shard's mutex.
package core

import (
	"math"
	"sync"
	"sync/atomic"
	"time"

	timeext "github.com/go-playground/pkg/v5/time"
	optionext "github.com/go-playground/pkg/v5/values/option"

	"github.com/go-playground/cache/v2/internal/counter"
	"github.com/go-playground/cache/v2/internal/node"
	"github.com/go-playground/cache/v2/internal/xhash"
	"github.com/go-playground/cache/v2/internal/xruntime"
)

// accessGranularity bounds how often expire-after-access readers write a node's expiry, avoiding a shared write on
// every read of a hot key at the cost of up to this much expiry precision.
const accessGranularity = int64(time.Millisecond)

// Evicted is an eviction pending notification.
type Evicted[K comparable, V any] struct {
	Key   K
	Value V
	Cause Cause
}

// Evictions are notifications collected under a shard's mutex, delivered after it is released.
type Evictions[K comparable, V any] []Evicted[K, V]

// join appends more, reusing more itself when evs is empty so the common single-batch case allocates nothing extra.
func (evs Evictions[K, V]) join(more Evictions[K, V]) Evictions[K, V] {
	if len(evs) == 0 {
		return more
	}
	return append(evs, more...)
}

// Node is a cache entry prepared by NewNode for InsertIf.
type Node[K comparable, V any] = node.Node[K, V]

// Engine is the concurrent cache engine. All of its fields but layout, draining and merging are read-only once built.
type Engine[K comparable, V any] struct {
	hasher   xhash.Hasher[K]
	layout   atomic.Pointer[layout[K, V]]
	cfg      Config[K, V]
	capacity uint64
	weigher  func(K, V) uint32
	direct   bool
	// only is the direct mode's single shard. It is nil otherwise, as it would keep shards alive once merged away.
	only *shard[K, V]

	expiryMode        expiryMode
	ttl               int64
	accessGranularity int64
	expireFn          func(K, V) time.Duration
	now               func() int64

	onEviction func(K, V, Cause)
	stats      *counter.Set

	// Padded as readers read everything above.
	_ [xruntime.CacheLine]byte
	// draining is set while a reader applies a full read buffer, of any shard.
	draining atomic.Bool
	// merging serialises replacing the layout with operations on all shards. It is locked before any shard's mu.
	merging sync.Mutex
	_       [xruntime.CacheLine]byte
}

// Statistic indexes within the engine's counter.Set.
const (
	statHits = iota
	statMisses
	statSets
	statLoads
	statLoadErrors
)

// NewEngine builds an engine from cfg.
func NewEngine[K comparable, V any](cfg Config[K, V]) *Engine[K, V] {
	if cfg.newPolicy == nil {
		panic("cache: builder must be created via its package's New or NewWeighted")
	}
	e := &Engine[K, V]{
		hasher:     xhash.New[K](),
		cfg:        cfg,
		capacity:   cfg.capacity,
		weigher:    cfg.weigher,
		direct:     chooseDirect(),
		expiryMode: cfg.expiryMode,
		ttl:        int64(cfg.ttl),
		// Readers skip rewriting an expiry that would move by less than this; bounded by the TTL so short TTLs stay
		// exact instead of expiring early.
		accessGranularity: min(accessGranularity, int64(cfg.ttl)/8),
		expireFn:          cfg.expireFn,
		now:               clock,
		onEviction:        cfg.onEviction,
	}
	if cfg.recordStats {
		e.stats = counter.NewSet()
	}
	n := uint64(1)
	if !e.direct {
		n = shardsFor(cfg.capacity, cfg.weigher != nil)
	}
	l := newLayout(e, n)
	e.layout.Store(l)
	if e.direct {
		e.only = &l.shards[0]
	}
	return e
}

func clock() int64 {
	return int64(timeext.NewInstant())
}

// SetClockForTesting replaces the monotonic clock. Only for tests, before any use of the engine.
func (e *Engine[K, V]) SetClockForTesting(now func() int64) {
	e.now = now
}

// Hash returns the hash of k used by every hashed method.
func (e *Engine[K, V]) Hash(k K) uint64 {
	return e.hasher.Hash(k)
}

// Get returns the live value for k.
func (e *Engine[K, V]) Get(k K) optionext.Option[V] {
	h := e.hasher.Hash(k)
	if e.direct {
		return e.getDirect(h, k)
	}
	return e.GetHashed(h, k)
}

// GetHashed is Get with a precomputed hash.
func (e *Engine[K, V]) GetHashed(h uint64, k K) optionext.Option[V] {
	if e.direct {
		return e.getDirect(h, k)
	}
	s, n, it := e.lookup(h, k)
	if it == nil {
		e.recordMiss()
		return optionext.None[V]()
	}
	if e.expiryMode != expireNever && !e.touch(it) {
		e.Notify(e.expire(n))
		e.recordMiss()
		return optionext.None[V]()
	}
	e.Notify(s.recordAccess(n, false))
	e.recordHit()
	return optionext.Some(it.Value)
}

// PeekHashed returns the live value for k without recording an access or statistics.
func (e *Engine[K, V]) PeekHashed(h uint64, k K) optionext.Option[V] {
	if e.direct {
		return e.peekDirect(h, k)
	}
	_, _, it := e.lookup(h, k)
	if it == nil || it.IsExpired(e.now()) {
		return optionext.None[V]()
	}
	return optionext.Some(it.Value)
}

// touch reports whether it is unexpired, extending its expiry when expiring after access.
func (e *Engine[K, V]) touch(it *node.Item[V]) bool {
	now := e.now()
	if it.IsExpired(now) {
		return false
	}
	if e.expiryMode == expireAfterAccess {
		it.ExtendExpiresAt(addSaturating(now, e.ttl), e.accessGranularity)
	}
	return true
}

// Set maps k to v, replacing any existing value.
func (e *Engine[K, V]) Set(k K, v V) {
	e.Notify(e.SetHashed(e.hasher.Hash(k), k, v))
}

// SetHashed is Set with a precomputed hash, returning rather than delivering eviction notifications.
func (e *Engine[K, V]) SetHashed(h uint64, k K, v V) Evictions[K, V] {
	e.recordSet()
	if e.direct {
		return e.setDirect(h, k, v)
	}
	w := e.weigh(k, v)
	now, at := e.expiry(k, v)
	it := node.NewItem(v, at)
	s := e.layout.Load().shard(h)
	if n := s.table.Get(h, k); n != nil && n.Weight == w && n.Overwrite(it) {
		return s.recordAccess(n, true).join(s.trySweep(now))
	}
	n := node.FromItem(k, it, h, w)
	e.fit(w)
	s = e.lockShard(h)
	s.put(n)
	return s.unlockAt(now)
}

// NewNode prepares an entry, running the user's weigher and expiry function. Kept separate from InsertIf so callers
// holding their own locks can run user code before acquiring them.
func (e *Engine[K, V]) NewNode(h uint64, k K, v V) *Node[K, V] {
	w := e.weigh(k, v)
	_, at := e.expiry(k, v)
	if e.direct {
		return node.NewInline(k, v, at, h, w)
	}
	return node.FromItem(k, node.NewItem(v, at), h, w)
}

// Mapped returns the node k currently maps to, expired or not, or nil. For use with InsertIf.
func (e *Engine[K, V]) Mapped(h uint64, k K) *Node[K, V] {
	return e.layout.Load().shard(h).table.Get(h, k)
}

// InsertIf publishes n only if its key still maps to exactly expected (nil meaning absent), as returned by Mapped, and
// that mapping is absent or expired, reporting whether it did. A value computed after a miss therefore never
// overwrites a live entry: neither a newer write nor an expired entry overwritten since. It
// returns rather than delivers eviction notifications so callers can deliver them after releasing their own locks.
func (e *Engine[K, V]) InsertIf(expected, n *Node[K, V]) (Evictions[K, V], bool) {
	now := e.now()
	e.fit(n.Weight)
	s := e.lockShard(n.Hash)
	// Sealing the expired entry first stops a racing Set from reviving it unseen.
	ok := s.table.Get(n.Hash, n.Key) == expected && (expected == nil || s.sealExpired(expected, now) != nil)
	if ok {
		e.recordSet()
		s.put(n)
	}
	return s.unlockAt(now), ok
}

func (e *Engine[K, V]) weigh(k K, v V) uint32 {
	if e.weigher == nil {
		return 1
	}
	return max(e.weigher(k, v), 1)
}

// expiry returns the current instant and when an entry written now expires, 0 meaning never. Both are 0 if the cache has
// no expiry, sparing it the clock.
func (e *Engine[K, V]) expiry(k K, v V) (now, at int64) {
	if e.expiryMode == expireNever {
		return 0, 0
	}
	now = e.now()
	if e.expiryMode != expireCustom {
		return now, addSaturating(now, e.ttl)
	}
	d := e.expireFn(k, v)
	if d <= 0 {
		return now, 0
	}
	return now, addSaturating(now, int64(d))
}

// addSaturating adds a non-negative duration to a monotonic instant, saturating rather than wrapping to a negative
// (already expired) instant.
func addSaturating(now, d int64) int64 {
	if d > math.MaxInt64-now {
		return math.MaxInt64
	}
	return now + d
}

// Remove removes k if present.
func (e *Engine[K, V]) Remove(k K) {
	e.RemoveHashed(e.hasher.Hash(k), k)
}

// RemoveHashed is Remove with a precomputed hash.
func (e *Engine[K, V]) RemoveHashed(h uint64, k K) {
	s := e.lockShard(h)
	if n := s.table.Get(h, k); n != nil {
		s.seal(n)
		s.drop(n)
	}
	e.Notify(s.unlock())
}

// Clear removes every entry present when Clear starts, one shard at a time.
func (e *Engine[K, V]) Clear() {
	e.eachShard((*shard[K, V]).clear)
}

// eachShard calls fn for every shard in turn with its mutex held and all of its buffered reads applied.
func (e *Engine[K, V]) eachShard(fn func(*shard[K, V])) {
	var evs Evictions[K, V]
	func() {
		e.merging.Lock()
		defer e.merging.Unlock()
		l := e.layout.Load()
		for i := range l.shards {
			s := &l.shards[i]
			s.mu.Lock()
			s.drainReads()
			fn(s)
			evs = evs.join(s.unlock())
		}
	}()
	e.Notify(evs)
}

// expire reclaims n, which a reader found expired, unless a writer unmapped or overwrote it first. Hot expired keys are
// thus freed immediately rather than by the sweep, and later reads of them miss without locking.
func (e *Engine[K, V]) expire(n *node.Node[K, V]) Evictions[K, V] {
	s := e.lockShard(n.Hash)
	s.reclaim(n, e.now())
	return s.unlock()
}

// Stats is a snapshot of the engine's statistics.
type Stats struct {
	Capacity   uint64
	Len        int
	Weight     uint64
	Hits       uint64
	Misses     uint64
	Sets       uint64
	Evictions  uint64
	Loads      uint64
	LoadErrors uint64
}

// Stats returns cumulative statistics. Each shard is read at a slightly different instant.
func (e *Engine[K, V]) Stats() Stats {
	st := Stats{Capacity: e.capacity}
	e.eachShard(func(s *shard[K, V]) {
		st.Len += s.table.Len()
		st.Weight += s.policy.Weight()
		st.Evictions += s.evictions
	})
	if e.stats != nil {
		st.Hits, st.Misses, st.Sets = e.stats.Value(statHits), e.stats.Value(statMisses), e.stats.Value(statSets)
		st.Loads, st.LoadErrors = e.stats.Value(statLoads), e.stats.Value(statLoadErrors)
	}
	return st
}

// RecordLoad records a load and whether it failed.
func (e *Engine[K, V]) RecordLoad(failed bool) {
	if e.stats == nil {
		return
	}
	e.stats.Add(statLoads, 1)
	if failed {
		e.stats.Add(statLoadErrors, 1)
	}
}

func (e *Engine[K, V]) recordHit() {
	if e.stats != nil {
		e.stats.Add(statHits, 1)
	}
}

func (e *Engine[K, V]) recordMiss() {
	if e.stats != nil {
		e.stats.Add(statMisses, 1)
	}
}

func (e *Engine[K, V]) recordSet() {
	if e.stats != nil {
		e.stats.Add(statSets, 1)
	}
}

// Drain applies all buffered reads and reclaims every expired entry. Used by tests for determinism.
func (e *Engine[K, V]) Drain() {
	e.eachShard((*shard[K, V]).sweepAll)
}

// Notify delivers eviction notifications. Must be called without holding any cache lock.
func (e *Engine[K, V]) Notify(evs Evictions[K, V]) {
	for _, ev := range evs {
		e.onEviction(ev.Key, ev.Value, ev.Cause)
	}
}
