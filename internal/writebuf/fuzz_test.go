package writebuf

import (
	"runtime"
	"sync"
	"testing"

	"github.com/go-playground/cache/v2/internal/conctest"
)

type item struct {
	producer, seq int
	check         int
}

func newItem(producer, seq int) item {
	return item{producer: producer, seq: seq, check: producer*31 + seq}
}

type consumer struct {
	mu   sync.Mutex
	got  [][]int
	torn []item
}

func (c *consumer) take(it item) {
	if it != newItem(it.producer, it.seq) || it.producer >= len(c.got) {
		c.torn = append(c.torn, it)
		return
	}
	c.got[it.producer] = append(c.got[it.producer], it.seq)
}

// FuzzConcurrentDelivery races producers that drain the way the engine does, blocking when a queue is full and
// opportunistically otherwise. Every item must arrive exactly once and untorn, and a plain Queue must keep each
// producer's order. With few slots, wraparound and full queues dominate.
func FuzzConcurrentDelivery(f *testing.F) {
	f.Add(uint8(0), uint8(1), uint16(200), uint8(0), false)
	f.Add(uint8(2), uint8(4), uint16(1000), uint8(3), false)
	f.Add(uint8(2), uint8(8), uint16(1000), uint8(1), true)
	f.Add(uint8(128), uint8(8), uint16(2000), uint8(7), true)
	f.Fuzz(func(t *testing.T, capacity, producers uint8, items uint16, drainEvery uint8, striped bool) {
		workers, n := int(producers%8)+1, int(items%4096)
		c := &consumer{got: make([][]int, workers)}
		enqueue, drain := queueOps(int(capacity), striped, c)
		conctest.Race(t, workers, func(p int) {
			for seq := range n {
				for !enqueue(newItem(p, seq)) {
					c.mu.Lock()
					drain()
					c.mu.Unlock()
					runtime.Gosched()
				}
				if seq%(int(drainEvery)+1) == 0 && c.mu.TryLock() {
					drain()
					c.mu.Unlock()
				}
			}
		})
		drain()
		checkDelivery(t, c, n, !striped)
	})
}

func queueOps(capacity int, striped bool, c *consumer) (enqueue func(item) bool, drain func()) {
	if striped {
		s := NewStriped[item](capacity)
		return s.Enqueue, func() { s.Drain(c.take) }
	}
	q := New[item](capacity)
	return q.Enqueue, func() {
		for v, ok := q.Dequeue(); ok; v, ok = q.Dequeue() {
			c.take(v)
		}
	}
}

func checkDelivery(t *testing.T, c *consumer, n int, ordered bool) {
	t.Helper()
	if len(c.torn) > 0 {
		t.Fatalf("torn items: %v", c.torn)
	}
	for p, seqs := range c.got {
		if len(seqs) != n {
			t.Fatalf("producer %d: %d items delivered, want %d", p, len(seqs), n)
		}
		seen := make([]bool, n)
		for i, seq := range seqs {
			if seen[seq] {
				t.Fatalf("producer %d: item %d delivered twice", p, seq)
			}
			seen[seq] = true
			if ordered && seq != i {
				t.Fatalf("producer %d: item %d delivered at position %d", p, seq, i)
			}
		}
	}
}
