package readbuf

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAddThenDrainReturnsEveryAddedEvent(t *testing.T) {
	b := New[int]()
	vals := make([]int, 8)
	added := 0
	for i := range vals {
		vals[i] = i
		if b.Add(&vals[i], false) == Added {
			added++
		}
	}
	seen := map[int]bool{}
	b.Drain(func(x *int, _ bool) { seen[*x] = true })
	if len(seen) != added {
		t.Fatalf("drained %d events, added %d", len(seen), added)
	}
}

func TestStripeReportsFullWhenSaturated(t *testing.T) {
	b := New[int]() // starts with a single stripe
	v := 1
	for range ringSize {
		if res := b.Add(&v, false); res != Added {
			t.Fatalf("expected Added before saturation, got %v", res)
		}
	}
	if res := b.Add(&v, false); res != Full {
		t.Fatalf("expected Full once saturated, got %v", res)
	}

	n := 0
	b.Drain(func(*int, bool) { n++ })
	if n != ringSize {
		t.Fatalf("expected %d drained, got %d", ringSize, n)
	}
	if res := b.Add(&v, false); res != Added {
		t.Fatalf("expected Added after drain, got %v", res)
	}
}

func TestDrainOnEmptyBufferIsNoop(t *testing.T) {
	b := New[int]()
	b.Drain(func(*int, bool) { t.Fatal("no events expected") })
}

func TestConcurrentProducersNeverDuplicateOrInventEvents(t *testing.T) {
	b := New[int64]()
	const producers, perProducer = 8, 20_000
	vals := make([]int64, producers*perProducer)
	for i := range vals {
		vals[i] = int64(i)
	}

	var added atomic.Int64
	var drained int64
	seen := make([]bool, len(vals))
	var consumer sync.Mutex
	drain := func() {
		consumer.Lock()
		b.Drain(func(x *int64, _ bool) {
			if seen[*x] {
				t.Errorf("event %d drained twice", *x)
			}
			seen[*x] = true
			drained++
		})
		consumer.Unlock()
	}

	var wg sync.WaitGroup
	for p := range producers {
		wg.Go(func() {
			for i := range perProducer {
				switch b.Add(&vals[p*perProducer+i], false) {
				case Added:
					added.Add(1)
				case Full:
					drain()
				}
			}
		})
	}
	wg.Wait()
	drain()

	if drained != added.Load() {
		t.Fatalf("drained %d events but %d were added", drained, added.Load())
	}
}

func TestDrainTellsReadsFromOverwrites(t *testing.T) {
	b := New[int]()
	vals := make([]int, 100)
	next := 0
	for i := range vals {
		vals[i] = i
		b.Add(&vals[i], i%3 == 0)
		if i%5 != 4 {
			continue
		}
		b.Drain(func(x *int, overwrite bool) {
			if *x != next || overwrite != (*x%3 == 0) {
				t.Fatalf("event %d drained as %d, overwrite %t", next, *x, overwrite)
			}
			next++
		})
	}
	if next != len(vals) {
		t.Fatalf("drained %d events, want %d", next, len(vals))
	}
}

func TestSingleProducerNeverGrows(t *testing.T) {
	b := New[int]()
	v := 1
	for range 100_000 {
		if b.Add(&v, false) == Full {
			b.Drain(func(*int, bool) {})
		}
	}
	if b.Stripes() != 1 {
		t.Fatalf("uncontended buffer grew to %d stripes", b.Stripes())
	}
}

func TestContentionGrowsStripesUpToProcessors(t *testing.T) {
	b := New[int]()
	contend(b)
	// On a busy machine the goroutines of a round may never run at the same time, and so never collide.
	for deadline := time.Now().Add(10 * time.Second); b.Stripes() < min(2, b.maxStripes) && time.Now().Before(deadline); {
		contend(b)
	}
	if runtime.GOMAXPROCS(0) > 1 && b.Stripes() == 1 {
		t.Fatal("contended buffer never grew")
	}
	if b.Stripes() > b.maxStripes {
		t.Fatalf("grew to %d stripes, max %d", b.Stripes(), b.maxStripes)
	}
}

// contend adds to and drains b from more goroutines than there are processors.
func contend(b *Buffer[int]) {
	v := 1
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range 4 * runtime.GOMAXPROCS(0) {
		wg.Go(func() {
			for range 50_000 {
				if b.Add(&v, false) == Full && mu.TryLock() {
					b.Drain(func(*int, bool) {})
					mu.Unlock()
				}
			}
		})
	}
	wg.Wait()
}

func TestNextPow2(t *testing.T) {
	for in, want := range map[uint32]uint32{0: 1, 1: 1, 2: 2, 3: 4, 16: 16, 17: 32} {
		if got := nextPow2(in); got != want {
			t.Errorf("nextPow2(%d) = %d, want %d", in, got, want)
		}
	}
}

func TestAddDoesNotAllocate(t *testing.T) {
	b := New[int]()
	v := 1
	allocs := testing.AllocsPerRun(1000, func() {
		if b.Add(&v, false) == Full {
			b.Drain(func(*int, bool) {})
		}
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs, got %v", allocs)
	}
}

func BenchmarkAddParallel(b *testing.B) {
	buf := New[int]()
	v := 1
	var mu sync.Mutex
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if buf.Add(&v, false) == Full && mu.TryLock() {
				buf.Drain(func(*int, bool) {})
				mu.Unlock()
			}
		}
	})
}

func TestDrainWhileStopsBetweenStripes(t *testing.T) {
	b := New[int]()
	x := 1
	b.Add(&x, false)
	n := 0
	count := func(*int, bool) { n++ }
	if b.DrainWhile(count, func() bool { return false }); n != 0 {
		t.Fatalf("drained %d events after being told to stop", n)
	}
	if b.DrainWhile(count, func() bool { return true }); n != 1 {
		t.Fatalf("drained %d events, want 1", n)
	}
}
