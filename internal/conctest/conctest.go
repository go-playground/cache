// Package conctest runs racing goroutines in tests and checks that what they observed is linearizable.
package conctest

import (
	"cmp"
	"math"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// MaxOps is the most operations one history passed to Linearizable may hold.
const MaxOps = 128

// hangTimeout is below the 10s after which the fuzzer kills an input's process without saying where it was stuck.
const hangTimeout = 8 * time.Second

var stamps atomic.Int64

// Now returns a timestamp for Op, later than every timestamp taken before it on any goroutine.
//
// It is a counter because a clock is not ordered with the memory operations around it: a CPU may read the clock before
// an earlier load completes, which makes correct lock-free reads look stale. The race detector is kept from seeing the
// counter, which would otherwise order every operation of every goroutine and hide the races under test.
func Now() int64 {
	raceDisable()
	defer raceEnable()
	return stamps.Add(1)
}

// Op is one completed operation: it took effect at some instant in [Call, Return].
type Op[E any] struct {
	Call, Return int64
	Event        E
	// Optional marks an operation that may have had no effect at all.
	Optional bool
}

// Final wraps an observation made after every goroutine finished.
func Final[E any](ev E) Op[E] {
	return Op[E]{Call: math.MaxInt64, Return: math.MaxInt64, Event: ev}
}

// Race runs fn once per worker, released together so that they overlap, and waits for all of them. It fails with every
// goroutine's stack if they do not finish, which reports a deadlock or livelock.
func Race(t testing.TB, workers int, fn func(worker int)) {
	t.Helper()
	var ready atomic.Int64
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			ready.Add(1)
			for ready.Load() < int64(workers) {
				runtime.Gosched()
			}
			fn(w)
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	timer := time.NewTimer(hangTimeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		buf := make([]byte, 1<<20)
		t.Fatalf("workers still running after %v:\n%s", hangTimeout, buf[:runtime.Stack(buf, true)])
	}
}

type opSet [MaxOps / 64]uint64

func (s opSet) has(i int) bool { return s[i/64]&(1<<(i%64)) != 0 }

func (s opSet) with(i int) opSet {
	s[i/64] |= 1 << (i % 64)
	return s
}

type config[S comparable] struct {
	done  opSet
	state S
}

// Model is the sequential specification of one key.
type Model[S comparable, E any] struct {
	// Step returns the state after an event, or false if the event could not have happened in the given state.
	Step func(S, E) (S, bool)
	// Pure reports whether an event never changes the state, whatever the state is. A removal is not pure even though
	// it changes nothing when the key is already absent.
	Pure func(E) bool
}

type search[S comparable, E any] struct {
	Model[S, E]
	ops  []Op[E]
	seen map[config[S]]struct{}
}

// Linearizable reports whether ops can be put in a sequential order that respects real time (an operation that
// returned before another was called comes first) and that m accepts from the initial state.
//
// It is the Wing & Gong search with Lowe's memoisation of visited configurations. Check independent keys separately.
func Linearizable[S comparable, E any](initial S, ops []Op[E], m Model[S, E]) bool {
	if len(ops) > MaxOps {
		panic("conctest: history longer than MaxOps")
	}
	sorted := slices.Clone(ops)
	slices.SortStableFunc(sorted, func(a, b Op[E]) int { return cmp.Compare(a.Call, b.Call) })
	s := search[S, E]{Model: m, ops: sorted, seen: make(map[config[S]]struct{})}
	return s.from(config[S]{state: initial}, len(sorted))
}

func (s *search[S, E]) from(c config[S], left int) bool {
	if left == 0 {
		return true
	}
	if _, ok := s.seen[c]; ok {
		return false
	}
	s.seen[c] = struct{}{}
	for _, n := range s.successors(c) {
		if s.from(n, left-1) {
			return true
		}
	}
	return false
}

// successors returns the configurations reachable by one pending operation. A pure operation the state accepts is
// returned alone: every order that has it later is just as valid with it here, and trying them all would take time
// exponential in the number of concurrent reads.
func (s *search[S, E]) successors(c config[S]) []config[S] {
	var next []config[S]
	deadline := s.firstReturn(c.done)
	for i, op := range s.ops {
		if op.Call > deadline {
			break
		}
		if c.done.has(i) {
			continue
		}
		if op.Optional {
			next = append(next, config[S]{done: c.done.with(i), state: c.state})
		}
		state, ok := s.Step(c.state, op.Event)
		if !ok {
			continue
		}
		n := config[S]{done: c.done.with(i), state: state}
		if s.Pure(op.Event) && !op.Optional {
			return []config[S]{n}
		}
		next = append(next, n)
	}
	return next
}

// firstReturn is the earliest return among pending operations: nothing called after it can be next.
func (s *search[S, E]) firstReturn(done opSet) int64 {
	first := int64(math.MaxInt64)
	for i, op := range s.ops {
		if !done.has(i) {
			first = min(first, op.Return)
		}
	}
	return first
}
