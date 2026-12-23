package table

import (
	"math/rand/v2"
	"testing"

	"github.com/go-playground/cache/v2/internal/conctest"
	"github.com/go-playground/cache/v2/internal/node"
)

const (
	copStore = iota
	copStoreIf
	copDelete
	copDeleteNode
	copGet
	copRange
	numCops
)

const (
	// maxRanges bounds Range calls per run, each of which may add one observation to every key's history.
	maxRanges = 8
	// maxKeyOps leaves room in a key's history for every Range and the final Get.
	maxKeyOps     = conctest.MaxOps - maxRanges - 1
	maxConcurrent = 2048
)

type tableEvent struct {
	kind    int
	n, seen *node.Node[int, int]
	ok      bool
}

// tableStep is the sequential specification of one key, whose state is the node it maps to.
func tableStep(cur *node.Node[int, int], e tableEvent) (*node.Node[int, int], bool) {
	switch e.kind {
	case copStore:
		return e.n, e.seen == cur
	case copStoreIf:
		if e.ok {
			return e.n, e.seen == cur
		}
		return cur, e.seen != cur
	case copDelete:
		return nil, e.seen == cur
	case copDeleteNode:
		if e.ok {
			return nil, e.n == cur
		}
		return cur, e.n != cur
	default: // copGet, and copRange for a key it visited
		return cur, e.seen == cur
	}
}

var tableModel = conctest.Model[*node.Node[int, int], tableEvent]{
	Step: tableStep,
	Pure: func(e tableEvent) bool { return e.kind == copGet || e.kind == copRange },
}

type tableOp struct {
	kind, key int
}

type tableLog [fuzzKeys][]conctest.Op[tableEvent]

type tableWorker struct {
	tbl  *Table[int, int]
	hash func(int) uint64
	id   int
	log  tableLog
	// last is the newest node this worker saw each key map to, making StoreIf and DeleteNode plausible.
	last [fuzzKeys]*node.Node[int, int]
}

func (w *tableWorker) do(op tableOp, seq int) {
	if op.kind == copRange {
		w.observeRange()
		return
	}
	k, h := op.key, w.hash(op.key)
	e := tableEvent{kind: op.kind}
	if op.kind == copStore || op.kind == copStoreIf {
		e.n = node.New(k, w.id<<16|seq, h, 1)
	}
	call := conctest.Now()
	switch op.kind {
	case copStore:
		e.seen = w.tbl.Store(e.n)
	case copStoreIf:
		e.seen = w.last[k]
		e.ok = w.tbl.StoreIf(e.seen, e.n)
	case copDelete:
		e.seen = w.tbl.Delete(h, k)
	case copDeleteNode:
		if e.n = w.last[k]; e.n == nil {
			return
		}
		e.ok = w.tbl.DeleteNode(e.n)
	case copGet:
		e.seen = w.tbl.Get(h, k)
	}
	w.log[k] = append(w.log[k], conctest.Op[tableEvent]{Call: call, Return: conctest.Now(), Event: e})
	w.remember(k, e)
}

func (w *tableWorker) remember(k int, e tableEvent) {
	switch {
	case e.kind == copStore, e.kind == copStoreIf && e.ok:
		w.last[k] = e.n
	case e.kind == copGet:
		w.last[k] = e.seen
	case e.kind == copDelete:
		w.last[k] = nil
	}
}

// observeRange records the first node Range visits per key: it must have been mapped at some instant of the Range.
func (w *tableWorker) observeRange() {
	var seen [fuzzKeys]*node.Node[int, int]
	call := conctest.Now()
	w.tbl.Range(func(n *node.Node[int, int]) bool {
		if seen[n.Key] == nil {
			seen[n.Key] = n
		}
		return true
	})
	ret := conctest.Now()
	for k, n := range seen {
		if n != nil {
			ev := tableEvent{kind: copRange, seen: n}
			w.log[k] = append(w.log[k], conctest.Op[tableEvent]{Call: call, Return: ret, Event: ev})
		}
	}
}

// planTable decodes byte pairs (op, key) into one schedule per worker, dropping ops beyond a key's history limit.
func planTable(data []byte, workers int) [][]tableOp {
	plan := make([][]tableOp, workers)
	var perKey [fuzzKeys]int
	ranges := 0
	data = data[:min(len(data), 2*maxConcurrent)]
	for i := 0; i+1 < len(data); i += 2 {
		op := tableOp{kind: int(data[i]) % numCops, key: skewedKey(data[i+1])}
		if op.kind == copRange {
			if ranges++; ranges > maxRanges {
				continue
			}
		} else if perKey[op.key]++; perKey[op.key] > maxKeyOps {
			continue
		}
		w := i / 2 % workers
		plan[w] = append(plan[w], op)
	}
	return plan
}

// skewedKey sends half of all ops to four hot keys, for conflicts, and spreads the rest out, for growth.
func skewedKey(b byte) int {
	if b&0x80 != 0 {
		return int(b & 3)
	}
	return int(b) % fuzzKeys
}

// runConcurrentTable races schedules decoded from data on one table and checks every key's history. data[0] selects
// the hash mode (bits 0-1), whether growth is bounded (bit 2) and 2, 3, 4 or 8 workers (bits 3-4). Tables start at
// their minimum size so that growth races with everything else.
func runConcurrentTable(t testing.TB, data []byte) {
	if len(data) == 0 {
		return
	}
	hash := hashModes[data[0]&3]
	bound := int(data[0]>>2&1) * fuzzKeys / 2
	workers := []int{2, 3, 4, 8}[data[0]>>3&3]
	tbl := NewBounded[int, int](0, bound)
	plan := planTable(data[1:], workers)
	logs := make([]*tableWorker, workers)
	conctest.Race(t, workers, func(id int) {
		w := &tableWorker{tbl: tbl, hash: hash, id: id}
		for seq, op := range plan[id] {
			w.do(op, seq)
		}
		logs[id] = w
	})

	mapped := 0
	for k := range fuzzKeys {
		n := tbl.Get(hash(k), k)
		if n != nil {
			mapped++
		}
		history := []conctest.Op[tableEvent]{conctest.Final(tableEvent{kind: copGet, seen: n})}
		for _, w := range logs {
			history = append(history, w.log[k]...)
		}
		if !conctest.Linearizable(nil, history, tableModel) {
			t.Fatalf("key %d is not linearizable: %+v", k, history)
		}
	}
	if tbl.Len() != mapped {
		t.Fatalf("Len = %d, %d keys are mapped", tbl.Len(), mapped)
	}
}

func FuzzTableConcurrent(f *testing.F) {
	for header := range byte(32) {
		f.Add(randomSchedule(header, 1024))
	}
	f.Add(chainChurn())
	f.Fuzz(func(t *testing.T, data []byte) { runConcurrentTable(t, data) })
}

func TestTableConcurrentSchedules(t *testing.T) {
	seeds := 50
	if testing.Short() {
		seeds = 5
	}
	for seed := range seeds {
		for header := range byte(32) {
			data := randomSchedule(header, 2048+seed)
			runConcurrentTable(t, data)
		}
	}
}

// TestReadersSurviveChainChurn repeats chainChurn, whose window, a reader standing on a bucket as it is unlinked, is a
// few instructions wide.
func TestReadersSurviveChainChurn(t *testing.T) {
	rounds := 5000
	if testing.Short() {
		rounds = 500
	}
	data := chainChurn()
	for range rounds {
		runConcurrentTable(t, data)
	}
}

// chainChurn puts every key in one chain, then has one worker empty the chain's middle buckets while the other keeps
// reading the key at its end.
func chainChurn() []byte {
	const last = fuzzKeys - 1
	data := []byte{2} // constant hash, unbounded, 2 workers
	for k := range fuzzKeys {
		data = append(data, copStore, byte(k), copGet, 0)
	}
	for k := slotsPerBucket; k < last; k++ {
		data = append(data, copDelete, byte(k), copGet, last)
	}
	return data
}

func randomSchedule(header byte, n int) []byte {
	r := rand.New(rand.NewPCG(uint64(header), uint64(n)))
	data := make([]byte, n)
	for i := range data {
		data[i] = byte(r.Uint32())
	}
	data[0] = header
	return data
}
