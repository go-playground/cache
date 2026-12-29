package node

import (
	"runtime"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/go-playground/cache/v2/internal/conctest"
)

// TestNodeIsCompact pins the entry size: K + 48 bytes for a node and V + 8 for its item, or K + V + 48 with it inline.
func TestNodeIsCompact(t *testing.T) {
	if unsafe.Sizeof(uintptr(0)) != 8 {
		t.Skip("layout pinned for 64-bit platforms")
	}
	for _, c := range []struct {
		name      string
		got, want uintptr
	}{
		{"int node", unsafe.Sizeof(Node[int, int]{}), 48},
		{"int item", unsafe.Sizeof(Item[int]{}), 16},
		{"int→int inline", unsafe.Sizeof(inline[int, int]{}), 64},
		{"string node", unsafe.Sizeof(Node[string, []byte]{}), 56},
		{"[]byte item", unsafe.Sizeof(Item[[]byte]{}), 32},
		{"string→[]byte inline", unsafe.Sizeof(inline[string, []byte]{}), 88},
	} {
		if c.got != c.want {
			t.Errorf("%s is %d bytes, want %d", c.name, c.got, c.want)
		}
	}
}

func TestInlineNodeHoldsItsItem(t *testing.T) {
	n := NewInline("k", "v", 10, 1, 2)
	it := n.Item()
	if n.Key != "k" || n.Hash != 1 || n.Weight != 2 || it.Value != "v" || it.IsExpired(9) || !it.IsExpired(10) {
		t.Fatalf("unexpected node %+v with item %+v", n, it)
	}
	it.Value = "w"
	if n.Item().Value != "w" {
		t.Fatal("in-place update lost")
	}
}

func TestSealedNodeRejectsOverwrites(t *testing.T) {
	n := New(1, 1, 1, 1)
	if !n.Overwrite(NewItem(2, 0)) || n.Item().Value != 2 {
		t.Fatal("overwrite of a live node must succeed")
	}
	if n.SealExpired(1) != nil || n.Item() == nil {
		t.Fatal("an unexpired node must not be sealed")
	}
	if it := n.Seal(); it == nil || it.Value != 2 {
		t.Fatalf("Seal returned %v, want the last item written", it)
	}
	if n.Overwrite(NewItem(3, 0)) || n.Item() != nil || n.Seal() != nil {
		t.Fatal("a sealed node must stay sealed")
	}
}

// Whatever writers race a seal, the item it takes is the last one a successful Overwrite wrote, so an evicted value is
// always reported and never a replaced one.
func TestSealTakesTheLastOverwrite(t *testing.T) {
	const writers = 4
	for range 5000 {
		n := New(1, 0, 1, 1)
		n.Item().SetExpiresAt(1)
		var ok [writers + 1]bool
		var sealed *Item[int]
		conctest.Race(t, writers+1, func(w int) {
			if w == 0 {
				sealed = n.SealExpired(1)
				return
			}
			ok[w] = n.Overwrite(NewItem(w, 1))
		})
		if sealed == nil || n.Item() != nil {
			t.Fatal("expired node was not sealed")
		}
		if v := sealed.Value; v != 0 && !ok[v] {
			t.Fatalf("sealed value %d, whose Overwrite reported failure", v)
		}
		if anyOK := ok[1] || ok[2] || ok[3] || ok[4]; anyOK && sealed.Value == 0 {
			t.Fatal("a successful Overwrite was lost")
		}
	}
}

func TestSlotAndInPolicyAreIndependent(t *testing.T) {
	n := New(1, 1, 1, 1)
	n.SetSlot(7)
	n.SetInPolicy(true)
	if n.Slot() != 7 || !n.InPolicy() {
		t.Fatalf("slot %d inPolicy %v", n.Slot(), n.InPolicy())
	}
	n.SetSlot(1<<29 - 1)
	if n.Slot() != 1<<29-1 || !n.InPolicy() {
		t.Fatal("setting the slot must not clear the in-policy flag")
	}
	n.SetInPolicy(false)
	if n.Slot() != 1<<29-1 || n.InPolicy() {
		t.Fatal("clearing the in-policy flag must not change the slot")
	}
}

func TestExpiry(t *testing.T) {
	it := NewItem(1, 0)
	if it.IsExpired(1 << 62) {
		t.Fatal("expiry 0 means never")
	}
	it.SetExpiresAt(10)
	if it.IsExpired(9) || !it.IsExpired(10) || it.ExpiresAt() != 10 {
		t.Fatal("unexpected expiry")
	}
}

// Racing readers extend an entry's expiry in any order; the latest instant must wiit.
func TestExtendExpiresAtNeverMovesEarlier(t *testing.T) {
	const readers = 8
	for range 5000 {
		it := NewItem(1, 0)
		it.SetExpiresAt(1)
		conctest.Race(t, readers, func(r int) { it.ExtendExpiresAt(int64(10+r), 1) })
		if at := it.ExpiresAt(); at != 10+readers-1 {
			t.Fatalf("expires at %d, want the latest extension %d", at, 10+readers-1)
		}
	}
}

func TestExtendExpiresAtSkipsExtensionsBelowGranularity(t *testing.T) {
	it := NewItem(1, 0)
	it.SetExpiresAt(100)
	if it.ExtendExpiresAt(109, 10); it.ExpiresAt() != 100 {
		t.Fatalf("extended to %d by less than the granularity", it.ExpiresAt())
	}
	if it.ExtendExpiresAt(110, 10); it.ExpiresAt() != 110 {
		t.Fatalf("expires at %d, want 110", it.ExpiresAt())
	}
}

// Readers raise the frequency without the mutex under which the rest of the word changes: neither may undo the other.
func TestRaisingFrequencyKeepsConcurrentStateChanges(t *testing.T) {
	for round := range 2000 {
		n := New(1, 1, 1, 1)
		var raised atomic.Int32
		for range MaxFreq {
			go func() {
				n.RaiseFreq()
				raised.Add(1)
			}()
		}
		for s := uint32(0); raised.Load() < MaxFreq; s = (s + 1) % 1000 {
			if s%100 == 99 {
				runtime.Gosched() // lets the others run on a single processor
			}
			n.SetSlot(s)
			n.SetInPolicy(s%2 == 0)
			if n.Slot() != s || n.InPolicy() != (s%2 == 0) {
				t.Fatalf("round %d: slot %d in policy %v after setting slot %d", round, n.Slot(), n.InPolicy(), s)
			}
		}
		if n.Freq() != MaxFreq {
			t.Fatalf("round %d: frequency %d after raising it %d times", round, n.Freq(), MaxFreq)
		}
	}
}

func TestInlineNodeIsOneAllocation(t *testing.T) {
	var n *Node[int, int]
	if got := testing.AllocsPerRun(100, func() { n = NewInline(1, 2, 3, 4, 5) }); got != 1 {
		t.Fatalf("%v allocations for %v, want 1", got, n.Key)
	}
}

func TestFrequencySaturatesWithoutTouchingOtherState(t *testing.T) {
	n := New(1, 1, 1, 1)
	n.SetSlot(1<<29 - 1)
	for range MaxFreq + 2 {
		n.RaiseFreq()
	}
	if n.Freq() != MaxFreq || n.Slot() != 1<<29-1 || n.InPolicy() {
		t.Fatalf("frequency %d slot %d in policy %v", n.Freq(), n.Slot(), n.InPolicy())
	}
	if n.SetFreq(1); n.Freq() != 1 || n.Slot() != 1<<29-1 {
		t.Fatalf("frequency %d slot %d", n.Freq(), n.Slot())
	}
}
