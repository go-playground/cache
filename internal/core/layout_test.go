package core

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"weak"
)

const testShards = 8

// newSharded returns a concurrent engine of testShards shards with capacity 1000 each, whose values are their entries'
// weights.
func newSharded(t testing.TB, p policyCase, opts ...func(*Config[int, int])) *Engine[int, int] {
	t.Helper()
	defer func(mode uint8, n uint64) { modeForTesting, shardsForTesting = mode, n }(modeForTesting, shardsForTesting)
	modeForTesting, shardsForTesting = modeConcurrent, testShards
	cfg := NewConfig(testShards*1000, func(_, v int) uint32 { return uint32(v) }, p.new)
	for _, opt := range opts {
		opt(&cfg)
	}
	return NewEngine(cfg)
}

func shardCount(e *Engine[int, int]) int {
	return len(e.layout.Load().shards)
}

func TestEntriesUpToTheWholeCapacityAreRetained(t *testing.T) {
	for _, p := range policies() {
		t.Run(p.name, func(t *testing.T) {
			for _, c := range []struct{ weight, shards int }{
				{250, 8}, {251, 4}, {500, 4}, {1000, 2}, {1001, 1}, {8000, 1},
			} {
				e := newSharded(t, p)
				e.Set(-1, c.weight)
				if e.Get(-1).IsNone() {
					t.Errorf("entry of weight %d of %d not retained", c.weight, e.capacity)
				}
				if got := shardCount(e); got != c.shards {
					t.Errorf("%d shards after an entry of weight %d, want %d", got, c.weight, c.shards)
				}
				checkInvariants(t, e)
			}
			e := newSharded(t, p)
			e.Set(1, 10)
			e.Set(-1, 8001)
			if e.Get(-1).IsSome() || e.Get(1).IsNone() || shardCount(e) != testShards {
				t.Error("an entry heavier than capacity was retained or disturbed others")
			}
			checkInvariants(t, e)
		})
	}
}

func TestMergedShardsAreFreed(t *testing.T) {
	e := newSharded(t, policies()[0])
	retired := weak.Make(&e.layout.Load().shards[0])
	e.Set(-1, 8000)
	runtime.GC()
	if retired.Value() != nil {
		t.Error("the engine keeps shards in memory after merging them")
	}
	runtime.KeepAlive(e)
}

func TestMergingKeepsEveryEntry(t *testing.T) {
	for _, p := range policies() {
		t.Run(p.name, func(t *testing.T) {
			evicted := 0
			e := newSharded(t, p, func(c *Config[int, int]) { c.onEviction = func(int, int, Cause) { evicted++ } })
			for k := range 300 {
				e.Set(k, 10)
			}
			e.Set(-1, 1000)
			e.Set(-2, 2000)
			for k := range 300 {
				if v := e.Get(k); v.IsNone() || v.Unwrap() != 10 {
					t.Fatalf("key %d lost by merging", k)
				}
			}
			if evicted != 0 || shardCount(e) != 1 {
				t.Fatalf("%d evictions, %d shards", evicted, shardCount(e))
			}
			checkInvariants(t, e)
		})
	}
}

// Whatever the policy, the entries it valued most must not be the first to go after shards were merged.
func TestMergingKeepsPopularEntriesLongest(t *testing.T) {
	for _, p := range policies() {
		t.Run(p.name, func(t *testing.T) {
			e := newSharded(t, p)
			for k := range 600 {
				e.Set(k, 10)
			}
			for range 10 {
				for k := range 40 {
					e.Get(k)
				}
				e.Drain()
			}
			for k := 600; k < 1200; k++ { // makes the policy move popular entries where it keeps them
				e.Set(k, 10)
				e.Get(k % 40)
			}
			e.Drain()
			var popular []int
			for k := range 40 {
				if e.Mapped(e.Hash(k), k) != nil {
					popular = append(popular, k)
				}
			}
			e.fit(2500)
			for k := 2000; k < 2300; k++ { // displaces under half of the cache
				e.Set(k, 10)
			}
			kept := 0
			for _, k := range popular {
				if e.Mapped(e.Hash(k), k) != nil {
					kept++
				}
			}
			if len(popular) < 30 || kept < len(popular)*3/4 { // TinyLFU starts over estimating popularity
				t.Fatalf("kept %d of %d popular entries", kept, len(popular))
			}
			checkInvariants(t, e)
		})
	}
}

func TestStatsSurviveMerging(t *testing.T) {
	e := newSharded(t, policies()[0])
	for k := range 2000 {
		e.Set(k, 10)
	}
	before := e.Stats().Evictions
	if e.fit(8000); shardCount(e) != 1 {
		t.Fatalf("%d shards", shardCount(e))
	}
	if after := e.Stats().Evictions; before == 0 || after != before {
		t.Fatalf("%d evictions before merging, %d after", before, after)
	}
}

func TestEntriesStillExpireAfterMerging(t *testing.T) {
	var now atomic.Int64
	now.Store(1)
	e := newSharded(t, policies()[0], func(c *Config[int, int]) { c.expiryMode, c.ttl = expireAfterWrite, time.Second })
	e.SetClockForTesting(now.Load)
	for k := range 100 {
		e.Set(k, 10)
	}
	e.Set(-1, 1000)
	now.Add(int64(2 * time.Second))
	for k := range 50 {
		if e.Get(k).IsSome() {
			t.Fatalf("key %d outlived its expiry", k)
		}
	}
	if e.Drain(); e.Stats().Len != 0 {
		t.Fatalf("%d expired entries left", e.Stats().Len)
	}
	checkInvariants(t, e)
}

// Overwrites, inserts, removals and reads of keys must stay visible to their own goroutine while shards merge under it.
func TestMergingUnderConcurrentUse(t *testing.T) {
	for _, p := range policies() {
		t.Run(p.name, func(t *testing.T) {
			for round := range 40 {
				e := newSharded(t, p)
				var wg sync.WaitGroup
				for g := range 6 {
					wg.Go(func() {
						for i := range 600 {
							k := g*10 + i%10
							v := 1 + i%3
							e.Set(k, v)
							if got := e.Get(k); got.IsNone() || got.Unwrap() != v {
								t.Errorf("round %d: key %d not %d after Set", round, k, v)
								return
							}
							if i%4 == 0 {
								if e.Remove(k); e.Get(k).IsSome() {
									t.Errorf("round %d: key %d found after Remove", round, k)
									return
								}
							}
						}
					})
				}
				wg.Go(func() {
					for w := 251; w <= 2000; w *= 2 {
						e.fit(uint32(w))
						e.Stats()
					}
				})
				wg.Wait()
				if shardCount(e) != 1 {
					t.Fatalf("%d shards", shardCount(e))
				}
				checkInvariants(t, e)
			}
		})
	}
}

func TestInsertIfRetainsEntriesUpToTheWholeCapacity(t *testing.T) {
	for _, p := range policies() {
		t.Run(p.name, func(t *testing.T) {
			e := newSharded(t, p)
			if _, ok := e.InsertIf(nil, e.NewNode(e.Hash(1), 1, 8000)); !ok || e.Get(1).IsNone() {
				t.Fatal("entry as heavy as the capacity not retained")
			}
			checkInvariants(t, e)
		})
	}
}

// A reader or overwriter may still hold a shard that was merged away, whose nodes another shard's policy tracks by now.
func TestRetiredShardsAreLeftAlone(t *testing.T) {
	for _, p := range policies() {
		t.Run(p.name, func(t *testing.T) {
			e := newSharded(t, p)
			e.Set(1, 10)
			h := e.Hash(1)
			old := e.layout.Load().shard(h)
			n := old.table.Get(h, 1)
			e.fit(8000)
			if old.tryLock() {
				t.Fatal("locked a retired shard")
			}
			for range 1000 {
				old.recordAccess(n, false)
			}
			if e.Get(1).IsNone() {
				t.Fatal("entry lost")
			}
			checkInvariants(t, e)
		})
	}
}
