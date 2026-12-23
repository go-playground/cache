// Package node defines the cache entry shared by the table, policies and buffers.
//
// Entries are deliberately compact. In the concurrent mode one is K + 48 bytes for the node and V + 8 for its item, which
// is separate so that writers can replace a value and its expiry together without locking. In the direct mode it is a
// single K + V + 48 bytes, so an int→int entry is exactly one 64-byte allocation.
package node

import (
	"sync/atomic"
	"unsafe"
)

const inPolicyBit = 1 << 31

// Item is a value and when it expires, replaced as one.
type Item[V any] struct {
	// Value is immutable once the item is published, except in the direct mode, whose reads and writes all hold the
	// shard's mutex.
	Value     V
	expiresAt atomic.Int64
}

// NewItem returns an item expiring at the monotonic instant at in nanoseconds, 0 meaning never.
func NewItem[V any](value V, at int64) *Item[V] {
	it := &Item[V]{Value: value}
	it.expiresAt.Store(at)
	return it
}

// Node is a single cache entry, always allocated as the start of a swappable or an inline, which hold its item.
//
// Key, Hash and Weight are immutable once the node is published to the table. A swappable node's item is replaced by
// Overwrite, without the shard's mutex, until the node is sealed, which whoever unmaps it does under that mutex. A mapped
// node is therefore never sealed while the mutex is held, a sealed node never changes again, and no overwrite of one is
// ever lost.
type Node[K comparable, V any] struct {
	Key  K
	Hash uint64

	prev, next *Node[K, V]

	// Weight is the entry's weight towards capacity.
	Weight uint32

	// slot holds the policy owned slot in its low 31 bits and the engine owned in-policy flag in its top bit. Only
	// accessed under the shard's mutex.
	slot uint32

	// Meta is policy owned state that may be accessed concurrently, such as S3-FIFO's inline frequency.
	Meta atomic.Uint32
}

// swappable is a node of the concurrent mode.
type swappable[K comparable, V any] struct {
	Node[K, V]
	item atomic.Pointer[Item[V]]
}

// inline is a node of the direct mode.
type inline[K comparable, V any] struct {
	Node[K, V]
	item Item[V]
}

// New creates a node holding value, which never expires.
func New[K comparable, V any](key K, value V, hash uint64, weight uint32) *Node[K, V] {
	return FromItem(key, NewItem(value, 0), hash, weight)
}

// FromItem creates a node holding it.
func FromItem[K comparable, V any](key K, it *Item[V], hash uint64, weight uint32) *Node[K, V] {
	n := &swappable[K, V]{Node: Node[K, V]{Key: key, Hash: hash, Weight: weight}}
	n.item.Store(it)
	return &n.Node
}

// NewInline creates a node holding its item inline, expiring at the monotonic instant at, 0 meaning never. See Inline.
func NewInline[K comparable, V any](key K, value V, at int64, hash uint64, weight uint32) *Node[K, V] {
	n := &inline[K, V]{Node: Node[K, V]{Key: key, Hash: hash, Weight: weight}, item: Item[V]{Value: value}}
	n.item.expiresAt.Store(at)
	return &n.Node
}

// Inline returns the item of a node made by NewInline, which has no other accessor: calling Inline on any other node,
// or Item, Overwrite, Seal or SealExpired on this one, corrupts memory. Requires the shard's mutex.
func (n *Node[K, V]) Inline() *Item[V] {
	return &(*inline[K, V])(unsafe.Pointer(n)).item
}

func (n *Node[K, V]) cell() *atomic.Pointer[Item[V]] {
	return &(*swappable[K, V])(unsafe.Pointer(n)).item
}

// Item returns the node's current item, or nil once sealed.
func (n *Node[K, V]) Item() *Item[V] {
	return n.cell().Load()
}

// Overwrite replaces the node's item with it, reporting false if the node is sealed.
//
// Losing the race to another Overwrite counts as success: it is as if this one happened just before the winner.
func (n *Node[K, V]) Overwrite(it *Item[V]) bool {
	cur := n.cell().Load()
	return cur != nil && (n.cell().CompareAndSwap(cur, it) || n.cell().Load() != nil)
}

// Seal takes the node's item, after which Overwrite fails. It returns nil if already sealed.
func (n *Node[K, V]) Seal() *Item[V] {
	return n.cell().Swap(nil)
}

// SealExpired is Seal only if the node's item has expired at the given monotonic instant, else it returns nil.
func (n *Node[K, V]) SealExpired(now int64) *Item[V] {
	for {
		it := n.cell().Load()
		if it == nil || !it.IsExpired(now) {
			return nil
		}
		if n.cell().CompareAndSwap(it, nil) {
			return it
		}
	}
}

// Prev returns the previous node in the policy's list.
func (n *Node[K, V]) Prev() *Node[K, V] {
	return n.prev
}

// Next returns the next node in the policy's list.
func (n *Node[K, V]) Next() *Node[K, V] {
	return n.next
}

// SetPrev sets the previous node in the policy's list.
func (n *Node[K, V]) SetPrev(p *Node[K, V]) {
	n.prev = p
}

// SetNext sets the next node in the policy's list.
func (n *Node[K, V]) SetNext(p *Node[K, V]) {
	n.next = p
}

// Slot returns the policy owned slot, a value below 1<<31.
func (n *Node[K, V]) Slot() uint32 {
	return n.slot &^ inPolicyBit
}

// SetSlot sets the policy owned slot, which must be below 1<<31.
func (n *Node[K, V]) SetSlot(s uint32) {
	n.slot = n.slot&inPolicyBit | s
}

// InPolicy reports whether the node is tracked by the policy. Engine owned.
func (n *Node[K, V]) InPolicy() bool {
	return n.slot&inPolicyBit != 0
}

// SetInPolicy records whether the node is tracked by the policy. Engine owned.
func (n *Node[K, V]) SetInPolicy(in bool) {
	if in {
		n.slot |= inPolicyBit
		return
	}
	n.slot &^= inPolicyBit
}

// ExpiresAt returns the monotonic expiry instant in nanoseconds, 0 meaning never.
func (it *Item[V]) ExpiresAt() int64 {
	return it.expiresAt.Load()
}

// SetExpiresAt sets the monotonic expiry instant in nanoseconds, 0 meaning never.
func (it *Item[V]) SetExpiresAt(at int64) {
	it.expiresAt.Store(at)
}

// ExtendExpiresAt moves the expiry instant to at if that is at least granularity later, and never moves it earlier, so
// a reader that was descheduled cannot undo the extension of a more recent one.
func (it *Item[V]) ExtendExpiresAt(at, granularity int64) {
	for {
		cur := it.expiresAt.Load()
		if at <= cur || at-cur < granularity {
			return
		}
		if it.expiresAt.CompareAndSwap(cur, at) {
			return
		}
	}
}

// IsExpired reports whether the item has expired at the given monotonic instant.
func (it *Item[V]) IsExpired(now int64) bool {
	at := it.expiresAt.Load()
	return at != 0 && at <= now
}
