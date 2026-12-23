package cache_test

import (
	"context"
	"errors"
	"math/rand/v2"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	resultext "github.com/go-playground/pkg/v5/values/result"

	cache "github.com/go-playground/cache/v2"
	"github.com/go-playground/cache/v2/internal/conctest"
	"github.com/go-playground/cache/v2/lfu"
	"github.com/go-playground/cache/v2/lru"
	"github.com/go-playground/cache/v2/s3fifo"
	"github.com/go-playground/cache/v2/tinylfu"
)

const (
	srcKeys    = 8
	srcTTL     = time.Millisecond
	maxLoadOps = 1024
)

// loadOutcome is how a fuzzed loader ends.
type loadOutcome int

const (
	loadOK loadOutcome = iota
	loadFails
	loadPanics
	loadCanceled
)

// source is the system of record behind a cache. Each key has a single writer, and versions only increase.
type source struct {
	version [srcKeys]atomic.Int64
	// settled is the newest version whose cache update has returned: no later read may return anything older.
	settled [srcKeys]atomic.Int64
}

type loadFuzz struct {
	t   testing.TB
	c   *cache.Cache[int, int64]
	now atomic.Int64
	src source
}

func newLoadFuzz(t testing.TB, header byte) *loadFuzz {
	f := &loadFuzz{t: t}
	f.now.Store(1)
	capacity := []uint64{1, 3, srcKeys, 100}[header>>2&3]
	var ttl time.Duration
	if header&16 != 0 {
		ttl = srcTTL
	}
	// The callback reads the cache, which must be safe whichever goroutine and call it runs on.
	onEviction := func(k int, _ int64, _ cache.Cause) { f.c.Get(k) }
	switch header & 3 {
	case 0:
		f.c = lru.New[int, int64](capacity).ExpireAfterWrite(ttl).OnEviction(onEviction).Build()
	case 1:
		f.c = lfu.New[int, int64](capacity).ExpireAfterWrite(ttl).OnEviction(onEviction).Build()
	case 2:
		f.c = tinylfu.New[int, int64](capacity).ExpireAfterWrite(ttl).OnEviction(onEviction).Build()
	default:
		f.c = s3fifo.New[int, int64](capacity).ExpireAfterWrite(ttl).OnEviction(onEviction).Build()
	}
	cache.SetClockForTesting(f.c, f.now.Load)
	for k := range srcKeys {
		f.src.version[k].Store(1)
		f.src.settled[k].Store(1)
	}
	return f
}

func (f *loadFuzz) do(worker, workers int, a, b byte) {
	k, yields := int(b)%srcKeys, int(b>>3&7)
	switch a & 15 {
	case 0, 1:
		f.write(worker, workers, k, func(k int, v int64) { f.c.Set(k, v) })
	case 2, 3:
		f.write(worker, workers, k, func(k int, _ int64) { f.c.Remove(k) })
	case 4:
		f.write(worker, workers, k, func(int, int64) { f.c.Clear() })
	case 5, 6:
		f.get(k)
	case 7:
		f.now.Add(int64(srcTTL) / 4)
	case 8, 9:
		f.load(k, yields, loadOutcome(1+a>>4%3))
	default:
		f.load(k, yields, loadOK)
	}
}

// write updates the source and then the cache, as an application would, for the key near k that worker owns.
func (f *loadFuzz) write(worker, workers, k int, update func(k int, v int64)) {
	k = k/workers*workers + worker
	v := f.src.version[k].Add(1)
	update(k, v)
	f.src.settled[k].Store(v)
}

func (f *loadFuzz) get(k int) {
	oldest := f.src.settled[k].Load()
	if v := f.c.Get(k); v.IsSome() {
		f.checkFresh("Get", k, v.Unwrap(), oldest)
	}
}

func (f *loadFuzz) checkFresh(op string, k int, v, oldest int64) {
	if newest := f.src.version[k].Load(); v < oldest || v > newest {
		f.t.Errorf("%s(%d) = version %d, want one in [%d, %d]", op, k, v, oldest, newest)
	}
}

var errLoaderPanic = errors.New("loader panic")

func (f *loadFuzz) load(k, yields int, outcome loadOutcome) {
	defer func() {
		if r := recover(); r != nil && (outcome != loadPanics || r != errLoaderPanic) {
			panic(r)
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	oldest := f.src.settled[k].Load()
	res := f.c.GetOrLoad(ctx, k, func(ctx context.Context, k int) resultext.Result[int64, error] {
		v := f.src.version[k].Load()
		for range yields {
			runtime.Gosched()
		}
		switch outcome {
		case loadFails:
			return resultext.Err[int64](errBoom)
		case loadPanics:
			panic(errLoaderPanic)
		case loadCanceled:
			cancel()
			return resultext.Err[int64](ctx.Err())
		}
		return resultext.Ok[int64, error](v)
	})
	if res.IsOk() {
		f.checkFresh("GetOrLoad", k, res.Unwrap(), oldest)
		return
	}
	f.checkErr(k, res.Err(), outcome)
}

// checkErr allows errors shared by another caller's load, except its cancellation, which waiters must not inherit.
func (f *loadFuzz) checkErr(k int, err error, outcome loadOutcome) {
	var pe *cache.LoadPanicError
	switch {
	case errors.Is(err, errBoom), errors.As(err, &pe):
	case errors.Is(err, context.Canceled) && outcome == loadCanceled:
	default:
		f.t.Errorf("GetOrLoad(%d) with outcome %d failed with %v", k, outcome, err)
	}
}

// runLoads races source writes, each followed by a Set, Remove or Clear, against GetOrLoad. data[0] selects the policy
// (bits 0-1), capacity (bits 2-3), expiry (bit 4) and 2, 4 or 8 workers (bits 5-6); each following byte pair is an op.
//
// The cache must never serve a version older than one whose update had returned, during the race or after it, and no
// load may stay registered.
func runLoads(t testing.TB, data []byte) {
	if len(data) == 0 {
		return
	}
	f := newLoadFuzz(t, data[0])
	workers := []int{2, 4, 8, 8}[data[0]>>5&3]
	ops := data[1:min(len(data), 1+2*maxLoadOps)]
	conctest.Race(t, workers, func(w int) {
		for i := 2 * w; i+1 < len(ops); i += 2 * workers {
			f.do(w, workers, ops[i], ops[i+1])
		}
	})
	if n := cache.Loading(f.c); n != 0 {
		t.Fatalf("%d loads still registered", n)
	}
	for k := range srcKeys {
		if v := f.c.Get(k); v.IsSome() && v.Unwrap() != f.src.version[k].Load() {
			t.Fatalf("key %d settled on version %d, source has %d", k, v.Unwrap(), f.src.version[k].Load())
		}
	}
}

func FuzzGetOrLoadCoherence(f *testing.F) {
	for header := range byte(128) {
		f.Add(randomLoads(header, 512))
	}
	f.Fuzz(func(t *testing.T, data []byte) { runLoads(t, data) })
}

func TestGetOrLoadCoherenceSchedules(t *testing.T) {
	seeds := 10
	if testing.Short() {
		seeds = 2
	}
	for seed := range seeds {
		for header := range byte(128) {
			runLoads(t, randomLoads(header, 2048+seed))
		}
	}
}

func randomLoads(header byte, n int) []byte {
	r := rand.New(rand.NewPCG(uint64(header), uint64(n)))
	data := make([]byte, n)
	for i := range data {
		data[i] = byte(r.Uint32())
	}
	data[0] = header
	return data
}
