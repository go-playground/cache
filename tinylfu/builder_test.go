package tinylfu

import "testing"

// TestBuilderMayChangeWhileItsCacheIsUsed relies on the race detector.
func TestBuilderMayChangeWhileItsCacheIsUsed(t *testing.T) {
	const capacity = 64 << 20
	b := NewWeighted[int](capacity, func(_ int, weight uint32) uint32 { return weight })
	c := b.Build()
	started, stop, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		b.Adaptive(false)
		close(started)
		for {
			select {
			case <-stop:
				return
			default:
				b.Adaptive(true)
			}
		}
	}()
	<-started
	// Ever heavier entries make a sharded cache merge its shards, creating new policies.
	for w := uint32(1); w <= capacity; w *= 2 {
		c.Set(1, w)
	}
	close(stop)
	<-done
}
