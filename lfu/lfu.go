// Package lfu builds caches that evict the least frequently used entry, breaking ties by least recent use.
//
// Frequencies never decay unless Aging is enabled, so entries popular in the past can outlive their usefulness; for
// most workloads tinylfu has a higher hit ratio. Under concurrency frequency counting is approximate: reads are
// recorded through a lossy buffer, so a small fraction of reads may not be counted.
package lfu

import (
	"time"

	cache "github.com/go-playground/cache/v2"
	"github.com/go-playground/cache/v2/internal/builder"
	"github.com/go-playground/cache/v2/internal/core"
	"github.com/go-playground/cache/v2/internal/policy"
	plfu "github.com/go-playground/cache/v2/internal/policy/lfu"
)

// Builder configures an LFU cache. Every setting except capacity is optional.
type Builder[K comparable, V any] struct {
	cfg core.Config[K, V]
}

// New returns a builder for an LFU cache holding at most capacity entries.
// A capacity of 0 creates a cache that retains nothing, and a capacity above cache.MaxEntries (about 1.07 billion) is
// treated as cache.MaxEntries.
//
// Building the cache reserves its index up front, about 17 bytes per entry of capacity (e.g. 1.7MB for 100k entries,
// 17MB for 1M), so it never resizes; capacities above 1M entries reserve 1M and grow towards their bound as they
// fill. Entries themselves are allocated as they are stored, costing their key and value plus 48 bytes each.
func New[K comparable, V any](capacity uint64) *Builder[K, V] {
	return NewWeighted[K, V](capacity, nil)
}

// NewWeighted returns a builder for an LFU cache whose entries' total weight, as reported by weigher, is at
// most capacity. Use a built-in weigher such as cache.WeighByLen or cache.WeighBySize, or any func(K, V) uint32.
// A nil weigher weighs every entry as 1. An entry heavier than capacity is never retained.
//
// The number of entries a weighted cache holds is unknown up front, so its index starts small and grows as entries
// are stored. With a nil weigher it reserves its index up front like New.
func NewWeighted[K comparable, V any](capacity uint64, weigher cache.Weigher[K, V]) *Builder[K, V] {
	b := &Builder[K, V]{}
	b.cfg = core.NewConfig(capacity, weigher, newPolicy[K, V](0, capacity))
	return b
}

// ExpireAfterWrite expires entries d after they were last written. d <= 0 disables expiry.
// Replaces any previously configured expiry.
func (b *Builder[K, V]) ExpireAfterWrite(d time.Duration) *Builder[K, V] {
	b.cfg.ExpireAfterWrite(d)
	return b
}

// ExpireAfterAccess expires entries d after they were last read or written. d <= 0 disables expiry.
// Replaces any previously configured expiry.
func (b *Builder[K, V]) ExpireAfterAccess(d time.Duration) *Builder[K, V] {
	b.cfg.ExpireAfterAccess(d)
	return b
}

// ExpireAfter expires each entry after the duration fn returns when the entry is written; a result <= 0 means the
// entry never expires. A nil fn disables expiry. Replaces any previously configured expiry.
func (b *Builder[K, V]) ExpireAfter(fn func(key K, value V) time.Duration) *Builder[K, V] {
	b.cfg.ExpireAfter(fn)
	return b
}

// OnEviction sets a callback invoked for every entry evicted due to capacity or expiry, but not for Remove, Clear or
// replacement by Set (including of an expired entry not yet reclaimed). It is called outside of any cache lock, on
// whichever goroutine performed the maintenance, possibly concurrently and in no particular order across keys, and
// may safely call back into the cache. It should not block for long. A nil fn disables it.
func (b *Builder[K, V]) OnEviction(fn func(key K, value V, cause cache.Cause)) *Builder[K, V] {
	builder.OnEviction(&b.cfg, fn)
	return b
}

// RecordStats enables recording of hits, misses, sets and loads, reported by Cache.Stats. Disabled by default because
// counting every read adds a shared write to the read path.
func (b *Builder[K, V]) RecordStats() *Builder[K, V] {
	b.cfg.RecordStats()
	return b
}

// Aging makes old popularity fade. LFU evicts the entry read the fewest times, and without aging those read counts only
// ever grow: an entry read a million times last week outranks one read a thousand times today and is never evicted.
// With aging, every entry's read count is halved after each `every` reads, so entries popular in the past gradually
// lose their advantage to entries popular now. 0 disables aging, which is the default.
func (b *Builder[K, V]) Aging(every uint64) *Builder[K, V] {
	b.cfg.SetPolicy(newPolicy[K, V](every, b.cfg.Capacity()))
	return b
}

// Build creates the cache. It never fails; the builder may be reused to build further independent caches.
func (b *Builder[K, V]) Build() *cache.Cache[K, V] {
	return cache.New(b.cfg)
}

// newPolicy returns a constructor of policies which each manage part of a cache of capacity whole, aging it every so many
// reads of the whole cache.
func newPolicy[K comparable, V any](every, whole uint64) func(capacity uint64) policy.Policy[K, V] {
	return func(capacity uint64) policy.Policy[K, V] {
		return plfu.New[K, V](capacity, agingShare(every, capacity, whole))
	}
}

// agingShare scales every, a number of reads of the whole cache, to a policy that manages only part of its capacity and
// so sees only that part of its reads.
func agingShare(every, part, whole uint64) uint64 {
	if every == 0 || part == 0 {
		return every
	}
	return max(1, every/max(1, whole/part))
}
