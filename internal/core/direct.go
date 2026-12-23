package core

import (
	"runtime"

	optionext "github.com/go-playground/pkg/v5/values/option"

	"github.com/go-playground/cache/v2/internal/node"
)

// Engine modes. The mode is chosen once, when the cache is built, from the number of processors available.
//
// With one processor goroutines never run in parallel, so lock-free reads gain nothing yet force an allocation per
// overwrite. The direct mode instead uses a single shard whose reads take the mutex too, so existing entries are updated
// in place. Both modes are safe for any number of goroutines and behave identically.
const (
	modeAuto uint8 = iota
	modeDirect
	modeConcurrent
)

// directMaxProcs is the most processors for which the direct mode is chosen automatically.
const directMaxProcs = 1

// modeForTesting forces a mode for engines built afterwards when not modeAuto. Only for tests and benchmarks.
var modeForTesting = modeAuto

// shardsForTesting forces the shard count, a power of two, of concurrent engines built afterwards when not 0. Only for
// tests and benchmarks.
var shardsForTesting uint64

// SetModeForTesting forces every engine built afterwards into the direct (true) or concurrent (false) mode, returning
// a func restoring automatic selection. Only for tests and benchmarks, never concurrently with building caches.
func SetModeForTesting(direct bool) (restore func()) {
	modeForTesting = modeConcurrent
	if direct {
		modeForTesting = modeDirect
	}
	return func() { modeForTesting = modeAuto }
}

func chooseDirect() bool {
	switch modeForTesting {
	case modeDirect:
		return true
	case modeConcurrent:
		return false
	}
	return runtime.GOMAXPROCS(0) <= directMaxProcs
}

// Direct reports whether the engine runs in the direct mode.
func (e *Engine[K, V]) Direct() bool {
	return e.direct
}

func (e *Engine[K, V]) getDirect(h uint64, k K) optionext.Option[V] {
	s := e.layout.Load().shard(h)
	s.mu.Lock()
	n := s.table.Get(h, k)
	if n == nil {
		s.mu.Unlock()
		e.recordMiss()
		return optionext.None[V]()
	}
	it := n.Inline()
	if e.expiryMode != expireNever && !e.touch(it) {
		s.mu.Unlock()
		e.Notify(e.expire(n))
		e.recordMiss()
		return optionext.None[V]()
	}
	s.policy.Access(n)
	v := it.Value
	s.mu.Unlock()
	e.recordHit()
	return optionext.Some(v)
}

func (e *Engine[K, V]) peekDirect(h uint64, k K) optionext.Option[V] {
	s := e.layout.Load().shard(h)
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.table.Get(h, k)
	if n == nil || n.Inline().IsExpired(e.now()) {
		return optionext.None[V]()
	}
	return optionext.Some(n.Inline().Value)
}

// setDirect maps k to v, updating an existing entry of the same weight in place so no allocation is needed. The
// user's weigher and expiry function run before taking the lock.
func (e *Engine[K, V]) setDirect(h uint64, k K, v V) Evictions[K, V] {
	w := e.weigh(k, v)
	now, at := e.expiry(k, v)
	s := e.layout.Load().shard(h)
	s.mu.Lock()
	n := s.table.Get(h, k)
	if n != nil && n.Weight == w {
		it := n.Inline()
		it.Value = v
		it.SetExpiresAt(at)
		s.policy.Update(n, n, s.onEvictFn)
		return s.unlockAt(now)
	}
	s.put(node.NewInline(k, v, at, h, w))
	return s.unlockAt(now)
}
