package cache

// SetClockForTesting replaces c's monotonic clock; call before using c.
func SetClockForTesting[K comparable, V any](c *Cache[K, V], now func() int64) {
	c.e.SetClockForTesting(now)
}

// Drain synchronously applies c's pending maintenance.
func Drain[K comparable, V any](c *Cache[K, V]) {
	c.e.Drain()
}

// Loading returns how many GetOrLoad calls c still has registered.
func Loading[K comparable, V any](c *Cache[K, V]) int {
	f := c.loads.Load()
	if f == nil {
		return 0
	}
	n := 0
	for i := range f.shards {
		s := &f.shards[i]
		s.mu.Lock()
		n += len(s.calls)
		s.mu.Unlock()
	}
	return max(n, int(f.active.Load()))
}
