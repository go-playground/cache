package core

import (
	"runtime"

	"github.com/go-playground/cache/v2/internal/node"
	"github.com/go-playground/cache/v2/internal/table"
)

const (
	// shardsPerProc is how many shards an engine gets per processor, so writers to different keys rarely meet.
	shardsPerProc = 8
	// minShardEntries is the fewest entries a shard may hold. Keys spread unevenly over shards, which matters more the
	// smaller they are.
	minShardEntries = 128
	// minShardWeight is minShardEntries for weighted caches, whose shards have to be merged if entries turn out heavy.
	minShardWeight = 1 << 20
	// minHeaviest is how many of the heaviest entries a shard must have room for. With fewer, one entry displaces most of
	// what shares its shard, whatever the policy would rather keep.
	minHeaviest = 4
)

// layout is the shards of an engine at some time. It never changes: merging shards replaces the whole layout.
type layout[K comparable, V any] struct {
	shards []shard[K, V]
	mask   uint64
	// heaviest is the greatest weight an entry may have before the shards must be merged.
	heaviest uint64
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

func newLayout[K comparable, V any](e *Engine[K, V], n uint64) *layout[K, V] {
	l := &layout[K, V]{shards: make([]shard[K, V], n), mask: n - 1, heaviest: e.capacity}
	if n > 1 {
		l.heaviest = e.capacity / n / minHeaviest
	}
	for i := range l.shards {
		l.shards[i].init(e, shardCapacity(e.capacity, n, uint64(i)), len(l.shards))
	}
	return l
}

// shard returns the shard of h, chosen by bits that neither the table's index nor its tags use.
func (l *layout[K, V]) shard(h uint64) *shard[K, V] {
	return &l.shards[h>>32&l.mask]
}

// lockShard locks and returns the current shard of h.
func (e *Engine[K, V]) lockShard(h uint64) *shard[K, V] {
	for {
		s := e.layout.Load().shard(h)
		s.lock()
		if !s.retired {
			return s
		}
		// Merging holds mu until the next layout is published.
		s.mu.Unlock()
	}
}

// lookupTries is how often a reader looks again, without locking, after finding a node sealed.
const lookupTries = 4

// lookup returns the node mapped to k, its shard and its item, or a nil item. A node sealed after being found was
// replaced, which looking again shows as its successor is mapped first, or is about to be unmapped. Only if that takes
// unusually long does it lock: readers of a hot key queueing for the mutex at once would stall its writers.
//
// A reader may look in a layout that was since replaced. That one still maps every key as it did when its successor was
// published, before the first write to it, and shares its nodes, so any overwrite or removal since is seen.
func (e *Engine[K, V]) lookup(h uint64, k K) (*shard[K, V], *node.Node[K, V], *node.Item[V]) {
	for range lookupTries {
		s := e.layout.Load().shard(h)
		n := s.table.Get(h, k)
		if n == nil {
			return s, nil, nil
		}
		if it := n.Item(); it != nil {
			return s, n, it
		}
	}
	s := e.lockShard(h)
	defer s.mu.Unlock()
	n := s.table.Get(h, k)
	if n == nil {
		return s, nil, nil
	}
	return s, n, n.Item()
}

// fit merges shards until each has room for several entries of weight w, so that an entry of any weight up to the whole
// capacity is retained and the policy, not the choice of shard, decides what it displaces. Shards are never split again:
// a cache which held such an entry likely will once more, and it moves every entry while all writers wait.
func (e *Engine[K, V]) fit(w uint32) {
	if l := e.layout.Load(); uint64(w) <= l.heaviest || uint64(w) > e.capacity {
		return
	}
	e.merging.Lock()
	defer e.merging.Unlock()
	old := e.layout.Load()
	n := uint64(len(old.shards))
	for n > 1 && e.capacity/n/minHeaviest < uint64(w) {
		n /= 2
	}
	if n == uint64(len(old.shards)) {
		return
	}
	next := newLayout(e, n)
	for i := range old.shards {
		s := &old.shards[i]
		s.mu.Lock()
		defer s.mu.Unlock()
		s.drainReads()
		s.retired = true
	}
	for i := range next.shards {
		next.shards[i].adopt(old, i, len(next.shards))
	}
	e.layout.Store(next)
}

// adopt takes over every entry of the shards of old from first on, every step apart, whose mutexes are held, into s, which
// nobody else can reach yet. Their tables are left as they are for readers still using them. Frequencies are not carried
// over, only the order of entries.
func (s *shard[K, V]) adopt(old *layout[K, V], first, step int) {
	var ranked [][]*node.Node[K, V]
	longest, total := 0, 0
	for i := first; i < len(old.shards); i += step {
		from := &old.shards[i]
		nodes := make([]*node.Node[K, V], 0, from.table.Len())
		from.policy.Clear(func(n *node.Node[K, V]) { nodes = append(nodes, n) })
		ranked = append(ranked, nodes)
		longest, total = max(longest, len(nodes)), total+len(nodes)
		s.evictions += from.evictions
	}
	s.table = table.NewUnsynchronized[K, V](total, 0) // sized up front to shorten the pause
	// Clear visits the entries to be kept longest first. They are added last, as the most recent, alternating between
	// shards so that none has all of its entries evicted before the others'.
	for r := longest - 1; r >= 0; r-- {
		for _, nodes := range ranked {
			if r < len(nodes) {
				s.table.Store(nodes[r])
				s.policy.Add(nodes[r], s.onEvictFn)
			}
		}
	}
}
