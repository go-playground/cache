package lfu

import (
	"math"
	"testing"

	"github.com/go-playground/cache/v2/internal/core"
)

func TestAgingScalesToTheClampedCapacity(t *testing.T) {
	if got := New[int, int](math.MaxUint64).cfg.Capacity(); got != core.MaxEntries {
		t.Fatalf("aging is scaled to capacity %d, want %d", got, core.MaxEntries)
	}
}

func TestAgingShare(t *testing.T) {
	for _, c := range []struct{ every, part, whole, want uint64 }{
		{0, 10, 100, 0},
		{1000, 100, 100, 1000},
		{1000, 0, 0, 1000},
		{1000, 25, 100, 250},
		{1000, 26, 103, 333},
		{2, 1, 100, 1},
	} {
		if got := agingShare(c.every, c.part, c.whole); got != c.want {
			t.Errorf("agingShare(%d, %d, %d) = %d, want %d", c.every, c.part, c.whole, got, c.want)
		}
	}
}
