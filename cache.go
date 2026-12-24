// Package cache provides fast, concurrent, bounded in-memory caches with pluggable eviction policies.
//
// Caches are created through a policy package's builder, each producing the same *Cache type:
//
//	lru.New[string, User](10_000).Build()     // least recently used
//	lfu.New[string, User](10_000).Build()     // least frequently used
//	tinylfu.New[string, User](10_000).Build() // W-TinyLFU: best general purpose hit ratio
//	s3fifo.New[string, User](10_000).Build()  // S3-FIFO: fastest reads, scan resistant
//
// All methods are safe for concurrent use, and a cache needs no background goroutine and no Close.
//
// A cache is split into shards by key, each with its own lock and an equal share of the capacity. How many is chosen
// once, when the cache is built, from the processors available to the program (GOMAXPROCS) and the capacity:
//   - With one processor there is one shard, and existing entries are updated in place without allocating.
//   - With more, small caches still have one shard and larger ones several, so writers rarely contend. Reads,
//     and overwrites that keep an entry's weight, are lock-free, so under contention recency and frequency are
//     approximate.
//
// As keys spread unevenly, a cache with several shards may evict an entry shortly before it is full. A weighted cache
// merges shards when an entry turns out too heavy for them, so any entry up to the whole capacity fits. Merging briefly
// blocks writers, and a cache whose entries each take a large part of its capacity is left with few shards and so more
// contention between writers.
package cache

import (
	"sync/atomic"

	optionext "github.com/go-playground/pkg/v5/values/option"

	"github.com/go-playground/cache/v2/internal/core"
)

// Cache is a concurrent, bounded, in-memory cache. Create one with a policy package's builder, e.g. lru.New.
type Cache[K comparable, V any] struct {
	e *core.Engine[K, V]

	// loads tracks in-flight GetOrLoad calls. Allocated on first use so caches that never load pay nothing for it.
	loads atomic.Pointer[inflight[K, V]]
}

// New builds a Cache from a policy builder's configuration. It is used by the policy packages; use their builders.
func New[K comparable, V any](cfg core.Config[K, V]) *Cache[K, V] {
	return &Cache[K, V]{e: core.NewEngine(cfg)}
}

func (c *Cache[K, V]) engine() *core.Engine[K, V] {
	if c.e == nil {
		panic("cache: Cache must be created via a policy builder, e.g. lru.New[K, V](capacity).Build()")
	}
	return c.e
}

// Get returns the value for key, or None if it is absent or expired.
func (c *Cache[K, V]) Get(key K) optionext.Option[V] {
	return c.engine().Get(key)
}

// Set maps key to value, replacing any existing value. A GetOrLoad for key that is in flight will not overwrite it.
func (c *Cache[K, V]) Set(key K, value V) {
	e := c.engine()
	h := e.Hash(key)
	if c.loads.Load() != nil {
		c.invalidate(h, key)
	}
	evs := e.SetHashed(h, key, value)
	if c.loads.Load() != nil {
		c.invalidate(h, key)
	}
	if len(evs) > 0 {
		e.Notify(evs)
	}
}

// Remove removes key if present. A GetOrLoad for key that is in flight will not store its result.
func (c *Cache[K, V]) Remove(key K) {
	e := c.engine()
	h := e.Hash(key)
	c.invalidate(h, key)
	e.RemoveHashed(h, key)
	c.invalidate(h, key)
}

// Clear removes every entry present when it is called; one Set while it runs may or may not be removed. GetOrLoad calls
// in flight will not store their results.
func (c *Cache[K, V]) Clear() {
	e := c.engine()
	c.invalidateAll()
	e.Clear()
	c.invalidateAll()
}

// Stats returns cumulative statistics. Hits, Misses, Sets, Loads and LoadErrors are only recorded when the cache
// was built with RecordStats.
func (c *Cache[K, V]) Stats() Stats {
	s := c.engine().Stats()
	return Stats{
		Capacity:   s.Capacity,
		Len:        s.Len,
		Weight:     s.Weight,
		Hits:       s.Hits,
		Misses:     s.Misses,
		Sets:       s.Sets,
		Evictions:  s.Evictions,
		Loads:      s.Loads,
		LoadErrors: s.LoadErrors,
	}
}

// invalidate stops a load of key in flight from storing its result. Every write calls it twice: before changing the
// table, so that no load can store over the write, and again after, for a load that registered in between. See release.
func (c *Cache[K, V]) invalidate(h uint64, key K) {
	if f := c.loads.Load(); f != nil {
		f.invalidate(h, key)
	}
}

// invalidateAll is invalidate for every key.
func (c *Cache[K, V]) invalidateAll() {
	if f := c.loads.Load(); f != nil {
		f.invalidateAll()
	}
}

// inflight returns the in-flight load tracker, creating it on first use.
func (c *Cache[K, V]) inflight() *inflight[K, V] {
	if f := c.loads.Load(); f != nil {
		return f
	}
	c.loads.CompareAndSwap(nil, newInflight[K, V]())
	return c.loads.Load()
}
