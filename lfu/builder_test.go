package lfu

import "testing"

func TestBuiltCacheIgnoresLaterBuilderChanges(t *testing.T) {
	const capacity = 64 << 20
	b := NewWeighted[string](capacity, func(_ string, weight uint32) uint32 { return weight })
	c := b.Build()
	b.Aging(1)

	// An entry this heavy merges a sharded cache into one shard, whose policy is created now.
	c.Set("popular", capacity/4)
	c.Set("b", capacity/4)
	c.Set("c", capacity/4)
	c.Set("d", capacity/4)
	for range 10 {
		c.Get("popular")
	}
	for _, k := range []string{"b", "c", "d"} {
		c.Get(k)
		c.Get(k)
	}
	c.Set("e", capacity/4)
	if c.Get("popular").IsNone() {
		t.Fatal("aging configured after Build applies to the cache built before")
	}
}
