package core

import (
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/go-playground/cache/v2/internal/conctest"
)

const (
	opSet = iota
	opGet
	opRemove
	opInsertIf
	opClear
	opAdvance
	opStats
	numOps

	// evEvict is not an op but the eviction callback reporting that a value left the cache.
	evEvict
)

const (
	fuzzKeys = 64
	fuzzTTL  = 5 * time.Millisecond
	// maxClears bounds Clear calls per run, each of which is part of every key's history.
	maxClears = 6
	// clearRepeats is how many more times one Clear may remove a key that is Set again while it runs: its Range visits
	// the key again if the new entry lands in a slot it has not reached yet.
	clearRepeats = 2
	// maxKeyEvents leaves room in a key's history for every Clear and the final Get.
	maxKeyEvents = conctest.MaxOps - maxClears*(1+clearRepeats) - 1
	maxFuzzOps   = 2048
)

// engineEvent is an operation on one key. v is the value written, read or evicted, 0 meaning absent.
type engineEvent struct {
	kind, v int
	// before and after are the engine clock around the operation, bounding when it computed or checked an expiry.
	before, after int64
}

func (e engineEvent) writes() bool { return e.kind == opSet || e.kind == opInsertIf }

// lifetimes knows when each value written to one key was written, and so when it may and when it must have expired.
type lifetimes struct {
	cfg     fuzzConfig
	written map[int]engineEvent
}

func newLifetimes(cfg fuzzConfig, history []conctest.Op[engineEvent]) lifetimes {
	l := lifetimes{cfg: cfg, written: make(map[int]engineEvent)}
	for _, op := range history {
		if op.Event.writes() {
			l.written[op.Event.v] = op.Event
		}
	}
	return l
}

// mayBeExpired reports whether v could have expired by the instant now. Reads may have extended it further.
func (l lifetimes) mayBeExpired(v int, now int64) bool {
	ttl := l.cfg.ttl(v)
	return ttl > 0 && now >= l.written[v].before+int64(ttl)
}

// mustBeExpired reports whether v had certainly expired by the instant now.
func (l lifetimes) mustBeExpired(v int, now int64) bool {
	ttl := l.cfg.ttl(v)
	return l.cfg.expiry != expireAfterAccess && ttl > 0 && now >= l.written[v].after+int64(ttl)
}

// step is the sequential specification of one key, whose state is its value. A value may only disappear by being
// removed or replaced, by an eviction the callback reported, or once it may have expired.
func (l lifetimes) step(cur int, e engineEvent) (int, bool) {
	gone := cur == 0 || l.mayBeExpired(cur, e.after)
	switch e.kind {
	case opSet:
		return e.v, true
	case opInsertIf:
		return e.v, gone
	case opRemove, opClear:
		return 0, true
	case evEvict:
		// A Get may already have found the value expired before it was reclaimed and reported.
		return 0, cur == e.v || cur == 0 && l.cfg.ttl(e.v) > 0
	}
	if e.v == 0 {
		return 0, gone
	}
	return cur, cur == e.v
}

func (l lifetimes) model() conctest.Model[int, engineEvent] {
	return conctest.Model[int, engineEvent]{
		Step: l.step,
		Pure: func(e engineEvent) bool { return e.kind == opGet && e.v != 0 },
	}
}

type engineFuzz struct {
	cfg     fuzzConfig
	e       *Engine[int, int]
	clk     *fakeClock
	mu      sync.Mutex
	evicted []conctest.Op[engineEvent]
}

type fuzzConfig struct {
	policy   policyCase
	direct   bool
	weighted bool
	expiry   expiryMode
	capacity uint64
	workers  int
}

// decodeConfig reads the engine configuration from the two header bytes.
func decodeConfig(a, b byte) fuzzConfig {
	return fuzzConfig{
		policy:   policies()[a&3],
		direct:   a&4 != 0,
		weighted: a&8 != 0,
		expiry:   expiryMode(a >> 4 & 3),
		workers:  []int{2, 3, 4, 8}[a>>6],
		capacity: []uint64{0, 1, 2, 5, 16, 40, 100, 1 << 12}[b&7],
	}
}

// ttl is how long v lives after it is written or, when expiring after access, last read. 0 means forever.
func (c fuzzConfig) ttl(v int) time.Duration {
	if c.expiry == expireNever || c.expiry == expireCustom && v%3 == 0 {
		return 0
	}
	return fuzzTTL
}

func (c fuzzConfig) build() Config[int, int] {
	var weigher func(int, int) uint32
	if c.weighted {
		weigher = func(_, v int) uint32 { return uint32(v % 4) }
	}
	cfg := NewConfig(c.capacity, weigher, c.policy.new)
	switch c.expiry {
	case expireAfterWrite:
		cfg.ExpireAfterWrite(fuzzTTL)
	case expireAfterAccess:
		cfg.ExpireAfterAccess(fuzzTTL)
	case expireCustom:
		cfg.ExpireAfter(func(_, v int) time.Duration { return c.ttl(v) })
	}
	cfg.RecordStats()
	return cfg
}

func newEngineFuzz(c fuzzConfig) *engineFuzz {
	f := &engineFuzz{cfg: c, clk: &fakeClock{}}
	f.clk.now.Store(1)
	cfg := c.build()
	cfg.OnEviction(f.onEviction)
	defer func(mode uint8) { modeForTesting = mode }(modeForTesting)
	modeForTesting = modeConcurrent
	if c.direct {
		modeForTesting = modeDirect
	}
	f.e = NewEngine(cfg)
	f.e.SetClockForTesting(f.clk.Now)
	return f
}

func (f *engineFuzz) onEviction(_, v int, _ Cause) {
	now := conctest.Now()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.evicted = append(f.evicted, conctest.Op[engineEvent]{Return: now, Event: engineEvent{kind: evEvict, v: v}})
}

type engineOp struct {
	kind, key, arg int
}

type engineLog [fuzzKeys][]conctest.Op[engineEvent]

// valueOf makes every written value unique and recoverable to its key.
func valueOf(worker, seq, key int) int {
	return (worker<<16|seq+1)*fuzzKeys + key
}

func (f *engineFuzz) run(worker int, ops []engineOp) *engineLog {
	log := &engineLog{}
	for seq, op := range ops {
		switch op.kind {
		case opAdvance:
			f.clk.Advance(time.Duration(op.arg) * time.Millisecond / 8)
		case opStats:
			f.e.Stats()
		case opClear:
			call := conctest.Now()
			f.e.Clear()
			o := conctest.Op[engineEvent]{Call: call, Return: conctest.Now(), Event: engineEvent{kind: opClear}}
			again := o
			again.Optional = true
			for k := range log {
				log[k] = append(log[k], o)
				for range clearRepeats {
					log[k] = append(log[k], again)
				}
			}
		default:
			f.keyed(log, op, valueOf(worker, seq, op.key))
		}
	}
	return log
}

// keyed performs a single-key op and records it, except for an InsertIf that declined, which has no effect to check.
func (f *engineFuzz) keyed(log *engineLog, op engineOp, v int) {
	ev := engineEvent{kind: op.kind, v: v, before: f.clk.Now()}
	call := conctest.Now()
	switch op.kind {
	case opSet:
		f.e.Set(op.key, v)
	case opGet:
		ev.v = f.e.Get(op.key).UnwrapOr(0)
	case opRemove:
		f.e.Remove(op.key)
	case opInsertIf:
		h := f.e.Hash(op.key)
		evs, ok := f.e.InsertIf(f.e.Mapped(h, op.key), f.e.NewNode(h, op.key, v))
		f.e.Notify(evs)
		if !ok {
			return
		}
	}
	ev.after = f.clk.Now()
	log[op.key] = append(log[op.key], conctest.Op[engineEvent]{Call: call, Return: conctest.Now(), Event: ev})
}

// planEngine decodes byte pairs (op, key) into one schedule per worker, dropping ops beyond a key's history limit.
func planEngine(data []byte, workers int) [][]engineOp {
	plan := make([][]engineOp, workers)
	var perKey [fuzzKeys]int
	clears := 0
	data = data[:min(len(data), 2*maxFuzzOps)]
	for i := 0; i+1 < len(data); i += 2 {
		op := decodeOp(data[i], data[i+1])
		switch op.kind {
		case opClear:
			if clears++; clears > maxClears {
				continue
			}
		case opSet, opInsertIf:
			perKey[op.key] += 2 // the write and its possible eviction
		case opGet, opRemove:
			perKey[op.key]++
		}
		if perKey[op.key] > maxKeyEvents {
			continue
		}
		w := i / 2 % workers
		plan[w] = append(plan[w], op)
	}
	return plan
}

// decodeOp weights ops towards reads and writes, and sends half of them to four hot keys.
func decodeOp(a, b byte) engineOp {
	kinds := [16]int{
		opSet, opSet, opSet, opSet, opSet, opGet, opGet, opGet, opGet, opGet,
		opRemove, opRemove, opInsertIf, opAdvance, opStats, opClear,
	}
	op := engineOp{kind: kinds[a&15], key: int(b) % fuzzKeys, arg: int(a >> 4)}
	if b&0x80 != 0 {
		op.key = int(b & 3)
	}
	return op
}

// runConcurrentEngine races schedules decoded from data on one engine, then checks that every key's history is
// linearizable, that evictions were reported exactly once, that expired values were never returned nor live ones lost,
// and that the table and policy agree once drained.
func runConcurrentEngine(t testing.TB, data []byte) {
	if len(data) < 2 {
		return
	}
	cfg := decodeConfig(data[0], data[1])
	f := newEngineFuzz(cfg)
	plan := planEngine(data[2:], cfg.workers)
	logs := make([]*engineLog, cfg.workers)
	conctest.Race(t, cfg.workers, func(w int) { logs[w] = f.run(w, plan[w]) })
	checkInvariants(t, f.e)

	if s := f.e.Stats(); s.Evictions != uint64(len(f.evicted)) {
		t.Fatalf("%+v: Stats.Evictions = %d, callback ran %d times", cfg, s.Evictions, len(f.evicted))
	}
	evictions := f.evictionsByKey(t, logs)
	for k := range fuzzKeys {
		f.checkKey(t, k, logs, evictions[k])
	}
}

// evictionsByKey groups evictions by key, each starting no earlier than the write of its value.
func (f *engineFuzz) evictionsByKey(t testing.TB, logs []*engineLog) (byKey engineLog) {
	written := make(map[int]int64)
	for _, log := range logs {
		for _, ops := range log {
			for _, op := range ops {
				if op.Event.writes() {
					written[op.Event.v] = op.Call
				}
			}
		}
	}
	for _, op := range f.evicted {
		call, ok := written[op.Event.v]
		if !ok {
			t.Fatalf("%+v: value %d evicted twice or never written", f.cfg, op.Event.v)
		}
		delete(written, op.Event.v)
		op.Call = call
		k := op.Event.v % fuzzKeys
		byKey[k] = append(byKey[k], op)
	}
	return byKey
}

func (f *engineFuzz) checkKey(t testing.TB, k int, logs []*engineLog, evictions []conctest.Op[engineEvent]) {
	now := f.clk.Now()
	final := engineEvent{kind: opGet, v: f.e.Get(k).UnwrapOr(0), before: now, after: now}
	history := append(evictions, conctest.Final(final))
	for _, log := range logs {
		history = append(history, log[k]...)
	}
	l := newLifetimes(f.cfg, history)
	for _, op := range history {
		if e := op.Event; e.kind == opGet && e.v != 0 && l.mustBeExpired(e.v, e.before) {
			t.Fatalf("%+v: key %d returned %d at %d, expired since its write %+v", f.cfg, k, e.v, e.before, l.written[e.v])
		}
	}
	if !conctest.Linearizable(0, history, l.model()) {
		t.Fatalf("%+v: key %d is not linearizable: %+v", f.cfg, k, history)
	}
}

func FuzzEngineConcurrent(f *testing.F) {
	for header := range 256 {
		f.Add(randomSchedule(byte(header), byte(header>>2+header), 1024))
	}
	f.Fuzz(func(t *testing.T, data []byte) { runConcurrentEngine(t, data) })
}

func TestEngineConcurrentSchedules(t *testing.T) {
	capacities := 8
	if testing.Short() {
		capacities = 1
	}
	for capacity := range capacities {
		for header := range 256 {
			runConcurrentEngine(t, randomSchedule(byte(header), byte(capacity), 4096))
		}
	}
}

func randomSchedule(a, b byte, n int) []byte {
	r := rand.New(rand.NewPCG(uint64(a), uint64(b)))
	data := make([]byte, n)
	for i := range data {
		data[i] = byte(r.Uint32())
	}
	data[0], data[1] = a, b
	return data
}
