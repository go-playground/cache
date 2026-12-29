package core

import (
	"fmt"
	"math"
	"math/rand/v2"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-playground/cache/v2/internal/node"
	"github.com/go-playground/cache/v2/internal/policy"
	"github.com/go-playground/cache/v2/internal/policy/lfu"
	"github.com/go-playground/cache/v2/internal/policy/lru"
	"github.com/go-playground/cache/v2/internal/policy/s3fifo"
	"github.com/go-playground/cache/v2/internal/policy/tinylfu"
)

type policyCase struct {
	name string
	new  func(capacity uint64) policy.Policy[int, int]
}

func policies() []policyCase {
	return []policyCase{
		{"lru", func(c uint64) policy.Policy[int, int] { return lru.New[int, int](c) }},
		{"lfu", func(c uint64) policy.Policy[int, int] { return lfu.New[int, int](c, 0) }},
		{"tinylfu", func(c uint64) policy.Policy[int, int] { return tinylfu.New[int, int](c, true) }},
		{"s3fifo", func(c uint64) policy.Policy[int, int] { return s3fifo.New[int, int](c) }},
	}
}

type fakeClock struct{ now atomic.Int64 }

func (c *fakeClock) Now() int64              { return c.now.Load() }
func (c *fakeClock) Advance(d time.Duration) { c.now.Add(int64(d)) }

func newEngine(t testing.TB, p policyCase, capacity uint64, configure func(*Config[int, int])) (*Engine[int, int], *fakeClock) {
	t.Helper()
	cfg := NewConfig[int, int](capacity, nil, p.new)
	if configure != nil {
		configure(&cfg)
	}
	e := NewEngine(cfg)
	clk := &fakeClock{}
	clk.now.Store(1)
	e.SetClockForTesting(clk.Now)
	return e, clk
}

// oneShard makes engines built during the test use a single shard, for tests of behavior within one.
func oneShard(t testing.TB) {
	t.Helper()
	shardsForTesting = 1
	t.Cleanup(func() { shardsForTesting = 0 })
}

// checkInvariants verifies, after quiescence and a drain, that every shard's table and policy agree exactly.
func checkInvariants(t testing.TB, e *Engine[int, int]) {
	t.Helper()
	e.Drain()
	l := e.layout.Load()
	var capacity uint64
	for i := range l.shards {
		share := shardCapacity(e.capacity, uint64(len(l.shards)), uint64(i))
		capacity += share
		checkShard(t, l, i, share)
	}
	if capacity != e.capacity {
		t.Fatalf("shards share capacity %d, want %d", capacity, e.capacity)
	}
}

func checkShard(t testing.TB, l *layout[int, int], i int, share uint64) {
	t.Helper()
	s := &l.shards[i]
	var mapped int
	var weight uint64
	s.table.Range(func(n *node.Node[int, int]) bool {
		mapped++
		weight += uint64(n.Weight)
		if !n.InPolicy() {
			t.Fatalf("mapped node %d is not tracked by the policy", n.Key)
		}
		if l.shard(n.Hash) != s {
			t.Fatalf("node %d is in the wrong shard", n.Key)
		}
		return true
	})
	if mapped != s.table.Len() {
		t.Fatalf("table Len %d but Range visited %d", s.table.Len(), mapped)
	}
	if weight != s.policy.Weight() {
		t.Fatalf("mapped weight %d != policy weight %d", weight, s.policy.Weight())
	}
	if weight > share {
		t.Fatalf("weight %d exceeds the shard's share %d", weight, share)
	}
	if s.retired {
		t.Fatal("current shard is retired")
	}
}

func TestSetGetRemoveClear(t *testing.T) {
	for _, p := range policies() {
		t.Run(p.name, func(t *testing.T) {
			e, _ := newEngine(t, p, 100, nil)
			e.Set(1, 10)
			if v := e.Get(1); v.IsNone() || v.Unwrap() != 10 {
				t.Fatalf("got %v", v)
			}
			e.Set(1, 11)
			if v := e.Get(1); v.Unwrap() != 11 {
				t.Fatalf("update not visible: %v", v)
			}
			e.Remove(1)
			if v := e.Get(1); v.IsSome() {
				t.Fatal("removed key still visible")
			}
			e.Remove(1)
			for i := range 50 {
				e.Set(i, i)
			}
			e.Clear()
			for i := range 50 {
				if e.Get(i).IsSome() {
					t.Fatalf("key %d survived Clear", i)
				}
			}
			checkInvariants(t, e)
			if e.Stats().Len != 0 {
				t.Fatal("expected empty after Clear")
			}
		})
	}
}

func TestCapacityIsEnforcedAfterDrain(t *testing.T) {
	for _, p := range policies() {
		for _, capacity := range []uint64{0, 1, 2, 10, 100} {
			t.Run(fmt.Sprintf("%s/%d", p.name, capacity), func(t *testing.T) {
				e, _ := newEngine(t, p, capacity, nil)
				for i := range 1000 {
					e.Set(i, i)
					if i%7 == 0 {
						e.Get(i / 2)
					}
				}
				checkInvariants(t, e)
				s := e.Stats()
				if uint64(s.Len) > capacity {
					t.Fatalf("len %d exceeds capacity %d", s.Len, capacity)
				}
				if s.Evictions != uint64(1000-s.Len) {
					t.Fatalf("evictions %d, want %d", s.Evictions, 1000-s.Len)
				}
			})
		}
	}
}

func TestWeightedCapacityRejectsHeavyEntries(t *testing.T) {
	for _, p := range policies() {
		t.Run(p.name, func(t *testing.T) {
			cfg := NewConfig[int, int](10, func(_ int, v int) uint32 { return uint32(v) }, p.new)
			e := NewEngine(cfg)
			e.Set(1, 11)
			e.Drain()
			if e.Get(1).IsSome() {
				t.Fatal("entry heavier than capacity must not be retained")
			}
			e.Set(2, 4)
			e.Set(3, 4)
			e.Drain()
			if w := e.Stats().Weight; w != 8 {
				t.Fatalf("weight %d, want 8", w)
			}
			e.Set(4, 4)
			e.Drain()
			if w := e.Stats().Weight; w > 10 {
				t.Fatalf("weight %d exceeds capacity", w)
			}
		})
	}
}

func TestUpdateReplacesWeight(t *testing.T) {
	for _, p := range policies() {
		t.Run(p.name, func(t *testing.T) {
			cfg := NewConfig[int, int](100, func(_ int, v int) uint32 { return uint32(v) }, p.new)
			e := NewEngine(cfg)
			e.Set(1, 10)
			e.Set(1, 30)
			e.Drain()
			if w := e.Stats().Weight; w != 30 {
				t.Fatalf("weight %d, want 30", w)
			}
		})
	}
}

func TestExpireAfterWrite(t *testing.T) {
	for _, p := range policies() {
		t.Run(p.name, func(t *testing.T) {
			var causes []Cause
			e, clk := newEngine(t, p, 100, func(c *Config[int, int]) {
				c.ExpireAfterWrite(time.Second)
				c.OnEviction(func(_, _ int, cause Cause) { causes = append(causes, cause) })
			})
			e.Set(1, 1)
			clk.Advance(900 * time.Millisecond)
			if e.Get(1).IsNone() {
				t.Fatal("expired too early")
			}
			clk.Advance(100 * time.Millisecond)
			if e.Get(1).IsSome() {
				t.Fatal("reads must not extend expire-after-write")
			}
			e.Drain()
			if e.Stats().Len != 0 {
				t.Fatal("expired entry not reclaimed")
			}
			if !slices.Equal(causes, []Cause{CauseExpired}) {
				t.Fatalf("causes %v", causes)
			}
			checkInvariants(t, e)
		})
	}
}

func TestExpireAfterWriteResetsOnUpdate(t *testing.T) {
	e, clk := newEngine(t, policies()[0], 100, func(c *Config[int, int]) { c.ExpireAfterWrite(time.Second) })
	e.Set(1, 1)
	clk.Advance(800 * time.Millisecond)
	e.Set(1, 2)
	clk.Advance(800 * time.Millisecond)
	if v := e.Get(1); v.IsNone() || v.Unwrap() != 2 {
		t.Fatal("update must restart the expiry")
	}
}

func TestExpireAfterAccess(t *testing.T) {
	for _, p := range policies() {
		t.Run(p.name, func(t *testing.T) {
			e, clk := newEngine(t, p, 100, func(c *Config[int, int]) { c.ExpireAfterAccess(time.Second) })
			e.Set(1, 1)
			e.Set(2, 2)
			for range 5 {
				clk.Advance(600 * time.Millisecond)
				if e.Get(1).IsNone() {
					t.Fatal("reads must extend expire-after-access")
				}
			}
			if e.Get(2).IsSome() {
				t.Fatal("unread entry should have expired")
			}
			e.Drain()
			if e.Stats().Len != 1 {
				t.Fatalf("len %d, want 1", e.Stats().Len)
			}
			checkInvariants(t, e)
		})
	}
}

func TestExpireAfterCustom(t *testing.T) {
	for _, p := range policies() {
		t.Run(p.name, func(t *testing.T) {
			e, clk := newEngine(t, p, 100, func(c *Config[int, int]) {
				c.ExpireAfter(func(_, v int) time.Duration { return time.Duration(v) * time.Second })
			})
			e.Set(1, 1)
			e.Set(5, 5)
			e.Set(0, 0) // never expires
			clk.Advance(2 * time.Second)
			if e.Get(1).IsSome() || e.Get(5).IsNone() || e.Get(0).IsNone() {
				t.Fatal("per-entry expiry not honoured")
			}
			clk.Advance(time.Hour)
			if e.Get(5).IsSome() || e.Get(0).IsNone() {
				t.Fatal("per-entry expiry not honoured after an hour")
			}
			e.Drain()
			if e.Stats().Len != 1 {
				t.Fatalf("expired entries not reclaimed, len %d", e.Stats().Len)
			}
			checkInvariants(t, e)
		})
	}
}

func TestExpiryConfigDisabling(t *testing.T) {
	cases := map[string]func(*Config[int, int]){
		"write zero":     func(c *Config[int, int]) { c.ExpireAfterWrite(0) },
		"access neg":     func(c *Config[int, int]) { c.ExpireAfterAccess(-time.Second) },
		"custom nil":     func(c *Config[int, int]) { c.ExpireAfter(nil) },
		"last wins zero": func(c *Config[int, int]) { c.ExpireAfterWrite(time.Second); c.ExpireAfterWrite(0) },
	}
	for name, configure := range cases {
		t.Run(name, func(t *testing.T) {
			e, clk := newEngine(t, policies()[0], 10, configure)
			e.Set(1, 1)
			clk.Advance(1000 * time.Hour)
			if e.Get(1).IsNone() {
				t.Fatal("expiry should be disabled")
			}
		})
	}
}

func TestEvictionCallbackOnlyForSizeAndExpiry(t *testing.T) {
	var got []int
	e, _ := newEngine(t, policies()[0], 2, func(c *Config[int, int]) {
		c.OnEviction(func(k, _ int, cause Cause) {
			if cause != CauseSize {
				t.Errorf("unexpected cause %v", cause)
			}
			got = append(got, k)
		})
	})
	e.Set(1, 1)
	e.Set(2, 2)
	e.Set(3, 3)
	e.Remove(3)
	e.Clear()
	e.Drain()
	if !slices.Equal(got, []int{1}) {
		t.Fatalf("evicted %v, want [1]", got)
	}
}

func TestEvictionCallbackMayCallBackIntoTheCache(t *testing.T) {
	var e *Engine[int, int]
	e, _ = newEngine(t, policies()[0], 1, func(c *Config[int, int]) {
		c.OnEviction(func(k, _ int, _ Cause) {
			e.Get(k)
			e.Remove(k + 1000)
			_ = e.Stats()
		})
	})
	done := make(chan struct{})
	go func() {
		for i := range 100 {
			e.Set(i, i)
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("deadlock: eviction callback re-entering the cache")
	}
}

func TestStatsCounters(t *testing.T) {
	e, _ := newEngine(t, policies()[0], 10, func(c *Config[int, int]) { c.RecordStats() })
	e.Set(1, 1)
	e.Get(1)
	e.Get(2)
	e.RecordLoad(false)
	e.RecordLoad(true)
	s := e.Stats()
	if s.Hits != 1 || s.Misses != 1 || s.Sets != 1 || s.Loads != 2 || s.LoadErrors != 1 {
		t.Fatalf("unexpected stats %+v", s)
	}
}

func TestStatsDisabledByDefault(t *testing.T) {
	e, _ := newEngine(t, policies()[0], 10, nil)
	e.Set(1, 1)
	e.Get(1)
	e.RecordLoad(true)
	if s := e.Stats(); s.Hits != 0 || s.Sets != 0 || s.Loads != 0 || s.Len != 1 || s.Capacity != 10 {
		t.Fatalf("unexpected stats %+v", s)
	}
}

// TestConcurrentStress hammers every policy with mixed operations then verifies table/policy consistency.
func TestConcurrentStress(t *testing.T) {
	for _, p := range policies() {
		for _, withExpiry := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/expiry=%v", p.name, withExpiry), func(t *testing.T) {
				e, clk := newEngine(t, p, 64, func(c *Config[int, int]) {
					c.RecordStats()
					c.OnEviction(func(int, int, Cause) {})
					if withExpiry {
						c.ExpireAfterAccess(50 * time.Millisecond)
					}
				})
				var wg sync.WaitGroup
				for g := range 8 {
					wg.Go(func() {
						rng := rand.New(rand.NewPCG(uint64(g), 0))
						for range 20_000 {
							k := int(rng.Uint32() % 256)
							switch r := rng.IntN(100); {
							case r < 60:
								if v := e.Get(k); v.IsSome() && v.Unwrap() != k {
									t.Errorf("key %d returned value %d", k, v.Unwrap())
								}
							case r < 90:
								e.Set(k, k)
							case r < 98:
								e.Remove(k)
							case r < 99:
								clk.Advance(time.Millisecond)
							default:
								e.Clear()
							}
						}
					})
				}
				wg.Wait()
				checkInvariants(t, e)
				s := e.Stats()
				if s.Hits+s.Misses == 0 || s.Sets == 0 {
					t.Fatalf("stats not recorded: %+v", s)
				}
			})
		}
	}
}

// TestPerKeyLinearizability has each goroutine own a disjoint key range: its own writes and removes must be visible
// to its own subsequent reads despite concurrent maintenance by other goroutines.
func TestPerKeyLinearizability(t *testing.T) {
	for _, p := range policies() {
		t.Run(p.name, func(t *testing.T) {
			e, _ := newEngine(t, p, 1<<20, nil)
			var wg sync.WaitGroup
			for g := range 8 {
				wg.Go(func() {
					for i := range 5000 {
						k := g*1_000_000 + i%100
						e.Set(k, i)
						if v := e.Get(k); v.IsNone() || v.Unwrap() != i {
							t.Errorf("key %d: read %v after writing %d", k, v, i)
							return
						}
						if i%3 == 0 {
							e.Remove(k)
							if e.Get(k).IsSome() {
								t.Errorf("key %d visible after its removal", k)
								return
							}
						}
					}
				})
			}
			wg.Wait()
			checkInvariants(t, e)
		})
	}
}

// TestEngineMatchesExactLRUModelWhenDrainedEachOp drives the engine single-threaded with a drain after every op and
// compares it to an exact LRU model, proving the engine's task/read plumbing applies events faithfully.
func TestEngineMatchesExactLRUModelWhenDrainedEachOp(t *testing.T) {
	const capacity = 8
	e, _ := newEngine(t, policies()[0], capacity, nil)
	var model []int // front = most recent
	touch := func(k int) {
		model = slices.DeleteFunc(model, func(x int) bool { return x == k })
		model = append([]int{k}, model...)
	}
	rng := rand.New(rand.NewPCG(7, 7))
	for range 20_000 {
		k := int(rng.Uint32() % 20)
		switch rng.IntN(3) {
		case 0:
			got := e.Get(k).IsSome()
			want := slices.Contains(model, k)
			if got != want {
				t.Fatalf("get %d: engine %v model %v (model %v)", k, got, want, model)
			}
			if want {
				touch(k)
			}
		case 1:
			e.Set(k, k)
			touch(k)
			if len(model) > capacity {
				model = model[:capacity]
			}
		case 2:
			e.Remove(k)
			model = slices.DeleteFunc(model, func(x int) bool { return x == k })
		}
		e.Drain()
	}
	checkInvariants(t, e)
}

func TestZeroAllocReadPath(t *testing.T) {
	for _, p := range policies() {
		t.Run(p.name, func(t *testing.T) {
			e, _ := newEngine(t, p, 1000, func(c *Config[int, int]) { c.ExpireAfterAccess(time.Hour) })
			e.Set(1, 1)
			e.Drain()
			allocs := testing.AllocsPerRun(10_000, func() { e.Get(1) })
			if allocs != 0 {
				t.Fatalf("Get allocated %v times", allocs)
			}
		})
	}
}

func TestSetAllocatesOnlyTheEntry(t *testing.T) {
	for _, p := range policies() {
		t.Run(p.name, func(t *testing.T) {
			e, _ := newEngine(t, p, 1000, nil)
			for i := range 2000 {
				e.Set(i, i)
			}
			i := 0
			if allocs := testing.AllocsPerRun(10_000, func() { i++; e.Set(i, i) }); allocs > 2 {
				t.Fatalf("inserting allocated %v times, want <= 2: the node and its item", allocs)
			}
			if allocs := testing.AllocsPerRun(10_000, func() { e.Set(i, 1) }); allocs > 1 {
				t.Fatalf("overwriting allocated %v times, want <= 1: the item", allocs)
			}
		})
	}
}

// TestSweepReclaimsExpiredEntriesIncrementally checks that normal maintenance, without a full Drain, reclaims expired
// entries over successive sweeps, at most one sweep per sweepInterval.
func TestSweepReclaimsExpiredEntriesIncrementally(t *testing.T) {
	oneShard(t)
	var expired atomic.Int64
	e, clk := newEngine(t, policies()[0], 1<<16, func(c *Config[int, int]) {
		c.ExpireAfterWrite(time.Second)
		c.OnEviction(func(_, _ int, cause Cause) {
			if cause == CauseExpired {
				expired.Add(1)
			}
		})
	})
	const n = 20_000
	for i := range n {
		e.Set(i, i)
	}
	clk.Advance(2 * time.Second)

	cursor := e.layout.Load().shards[0].sweepCursor
	e.Set(-1, -1)
	e.Set(-2, -2)
	if e.layout.Load().shards[0].sweepCursor == cursor {
		t.Fatal("first maintenance after expiry should sweep")
	}
	cursor = e.layout.Load().shards[0].sweepCursor
	e.Set(-3, -3)
	if e.layout.Load().shards[0].sweepCursor != cursor {
		t.Fatal("a second sweep within sweepInterval must not run")
	}

	maintenances := 0
	for expired.Load() < n {
		clk.Advance(time.Duration(sweepInterval))
		e.Set(-4, -4)
		maintenances++
		if maintenances > e.layout.Load().shards[0].table.Buckets() {
			t.Fatalf("only %d of %d expired entries reclaimed after %d sweeps", expired.Load(), n, maintenances)
		}
	}
	if s := e.Stats(); s.Len > 4 {
		t.Fatalf("len %d, expected only the live entries", s.Len)
	}
	checkInvariants(t, e)
}

// TestSweepRunsExtraRoundsWhenMostlyExpired checks the adaptive rounds: a sweep that keeps finding expired entries
// continues, so a mostly expired cache is reclaimed in a handful of sweeps rather than one bucket run per sweep.
func TestSweepRunsExtraRoundsWhenMostlyExpired(t *testing.T) {
	oneShard(t)
	e, clk := newEngine(t, policies()[0], 1<<14, func(c *Config[int, int]) { c.ExpireAfterWrite(time.Second) })
	for i := range 1 << 14 {
		e.Set(i, i)
	}
	clk.Advance(2 * time.Second)
	before := e.layout.Load().shards[0].sweepCursor
	e.Set(-1, -1)
	if scanned := e.layout.Load().shards[0].sweepCursor - before; scanned != sweepBuckets*sweepMaxRounds {
		t.Fatalf("scanned %d buckets, want %d when every round is mostly expired", scanned, sweepBuckets*sweepMaxRounds)
	}
}

func TestSweepSkipsLiveAndUnexpiredEntries(t *testing.T) {
	e, clk := newEngine(t, policies()[0], 100, func(c *Config[int, int]) { c.ExpireAfterWrite(time.Hour) })
	for i := range 50 {
		e.Set(i, i)
	}
	clk.Advance(time.Minute)
	e.Drain()
	if e.Stats().Len != 50 {
		t.Fatal("unexpired entries must survive sweeps")
	}
}

// TestExpiredEntryIsReclaimedByTheReadThatFindsIt checks a read of an expired key frees it at once, in both engines,
// with a CauseExpired notification, rather than leaving it for the sweep.
func TestExpiredEntryIsReclaimedByTheReadThatFindsIt(t *testing.T) {
	for _, p := range policies() {
		t.Run(p.name, func(t *testing.T) {
			var expired []int
			e, clk := newEngine(t, p, 100, func(c *Config[int, int]) {
				c.ExpireAfterWrite(time.Second)
				c.OnEviction(func(k, _ int, cause Cause) {
					if cause == CauseExpired {
						expired = append(expired, k)
					}
				})
			})
			for k := range 10 {
				e.Set(k, k)
			}
			e.Drain()
			clk.Advance(2 * time.Second)
			if e.Get(3).IsSome() {
				t.Fatal("expired entry returned")
			}
			e.Drain()
			if e.Mapped(e.Hash(3), 3) != nil {
				t.Fatal("expired entry still mapped after the read that found it")
			}
			if !slices.Contains(expired, 3) {
				t.Fatalf("no CauseExpired notification for the read-reclaimed entry, got %v", expired)
			}
			checkInvariants(t, e)
		})
	}
}

// TestInsertIfOnlyReplacesAMissingOrExpiredMapping pins the guard behind GetOrLoad: a load only runs after a miss, so
// its result must never overwrite a live entry, even the one it captured as expected. That covers a Set published
// between the load's miss and its snapshot, and an expired entry the direct engine rewrote in place.
func TestInsertIfOnlyReplacesAMissingOrExpiredMapping(t *testing.T) {
	for _, p := range policies() {
		t.Run(p.name, func(t *testing.T) {
			e, clk := newEngine(t, p, 16, func(c *Config[int, int]) { c.ExpireAfterWrite(time.Minute) })
			h := e.Hash(1)

			e.Set(1, 1)
			if _, ok := e.InsertIf(e.Mapped(h, 1), e.NewNode(h, 1, 0)); ok {
				t.Fatal("InsertIf replaced a live entry")
			}

			clk.Advance(2 * time.Minute)
			expired := e.Mapped(h, 1)
			e.Set(1, 2)
			if _, ok := e.InsertIf(expired, e.NewNode(h, 1, 0)); ok {
				t.Fatal("InsertIf replaced an entry rewritten after its snapshot")
			}
			if v := e.Get(1); v.IsNone() || v.Unwrap() != 2 {
				t.Fatalf("Get = %v, want 2", v)
			}

			clk.Advance(2 * time.Minute)
			if _, ok := e.InsertIf(e.Mapped(h, 1), e.NewNode(h, 1, 3)); !ok {
				t.Fatal("InsertIf refused to replace an expired entry")
			}
		})
	}
}

// TestExpireLeavesAnEntryRevivedInPlace covers a direct mode reader that found an entry expired, then lost the race for
// the mutex to a Set that rewrote that same entry.
func TestExpireLeavesAnEntryRevivedInPlace(t *testing.T) {
	defer func(mode uint8) { modeForTesting = mode }(modeForTesting)
	SetModeForTesting(true)
	e, clk := newEngine(t, policies()[0], 10, func(c *Config[int, int]) { c.ExpireAfterWrite(time.Second) })
	e.Set(1, 1)
	clk.Advance(2 * time.Second)
	n := e.Mapped(e.Hash(1), 1)
	e.Set(1, 2)
	if evs := e.expire(n); len(evs) != 0 {
		t.Fatalf("evicted %v", evs)
	}
	if v := e.Get(1); v.IsNone() || v.Unwrap() != 2 {
		t.Fatalf("Get = %v, want 2", v)
	}
}

func TestShardCountFollowsProcessorsAndCapacity(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(4))
	for _, c := range []struct {
		capacity uint64
		weighted bool
		want     uint64
	}{
		{0, false, 1},
		{2*minShardEntries - 1, false, 1},
		{2 * minShardEntries, false, 2},
		{1 << 20, false, 4 * shardsPerProc},
		{1 << 20, true, 1},
		{2 * minShardWeight, true, 2},
		{math.MaxUint64, true, 4 * shardsPerProc},
	} {
		if got := shardsFor(c.capacity, c.weighted); got != c.want {
			t.Errorf("shardsFor(%d, %v) = %d, want %d", c.capacity, c.weighted, got, c.want)
		}
	}
}

// TestReadsNeverMissAKeyBeingReplaced changes a key's weight on every write, which replaces its node rather than its
// item. A reader that found the old node must go on to find the new one.
func TestReadsNeverMissAKeyBeingReplaced(t *testing.T) {
	for _, p := range policies() {
		t.Run(p.name, func(t *testing.T) {
			e := NewEngine(NewConfig(100, func(_, v int) uint32 { return uint32(v%2 + 1) }, p.new))
			e.Set(1, 1)
			var done atomic.Bool
			var wg sync.WaitGroup
			for range 4 {
				wg.Go(func() {
					for !done.Load() {
						if e.Get(1).IsNone() {
							t.Error("missed a key that was mapped throughout")
							return
						}
					}
				})
			}
			for v := range 200_000 {
				e.Set(1, v)
			}
			done.Store(true)
			wg.Wait()
		})
	}
}

// TestOverwritesAloneReclaimExpiredEntries checks that a cache whose only traffic is overwriting live keys, which takes
// no lock, still frees the entries that expire around them.
func TestOverwritesAloneReclaimExpiredEntries(t *testing.T) {
	oneShard(t)
	for _, p := range policies() {
		t.Run(p.name, func(t *testing.T) {
			e, clk := newEngine(t, p, 1000, func(c *Config[int, int]) {
				c.ExpireAfter(func(k, _ int) time.Duration {
					if k == 0 {
						return 0
					}
					return time.Second
				})
			})
			for k := range 500 {
				e.Set(k, k)
			}
			clk.Advance(2 * time.Second)
			for range 10 {
				e.Set(0, 0)
				clk.Advance(time.Duration(sweepInterval))
			}
			if got := e.layout.Load().shards[0].table.Len(); got != 1 {
				t.Fatalf("%d entries mapped, want only the live one", got)
			}
		})
	}
}

func TestOverwritesDoNotRaiseLFUFrequency(t *testing.T) {
	oneShard(t)
	for _, c := range []struct {
		name  string
		aging uint64
		// reads of 1 and overwrites of 2, which must neither make 2 the more popular nor age 1.
		reads, overwrites int
	}{
		{"frequency", 0, 1, 40},
		{"aging", 10, 3, 40},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := policyCase{"lfu", func(capacity uint64) policy.Policy[int, int] { return lfu.New[int, int](capacity, c.aging) }}
			e, _ := newEngine(t, p, 2, nil)
			e.Set(1, 0)
			e.Set(2, 0)
			for range c.reads {
				e.Get(1)
			}
			for i := range c.overwrites {
				e.Set(2, i)
			}
			e.Set(3, 0)
			e.Drain()
			if e.Get(1).IsNone() || e.Get(2).IsSome() {
				t.Fatal("overwriting a key protected it from eviction like reading it would")
			}
			checkInvariants(t, e)
		})
	}
}

func TestOverwritesRefreshRecency(t *testing.T) {
	oneShard(t)
	for _, p := range policies()[:2] {
		t.Run(p.name, func(t *testing.T) {
			e, _ := newEngine(t, p, 2, nil)
			e.Set(1, 0)
			e.Set(2, 0)
			e.Set(1, 1)
			e.Set(3, 0)
			e.Drain()
			if e.Get(1).IsNone() || e.Get(2).IsSome() {
				t.Fatal("overwriting a key did not make it more recently used")
			}
		})
	}
}
