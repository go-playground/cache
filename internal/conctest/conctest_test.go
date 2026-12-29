package conctest

import (
	"sync/atomic"
	"testing"
)

type event struct {
	write bool
	v     int
}

var register = Model[int, event]{
	Step: func(s int, e event) (int, bool) {
		if e.write {
			return e.v, true
		}
		return s, s == e.v
	},
	Pure: func(e event) bool { return !e.write },
}

func write(call, ret int64, v int) Op[event] {
	return Op[event]{Call: call, Return: ret, Event: event{true, v}}
}
func read(call, ret int64, v int) Op[event] {
	return Op[event]{Call: call, Return: ret, Event: event{false, v}}
}

func maybe(op Op[event]) Op[event] {
	op.Optional = true
	return op
}

func TestLinearizable(t *testing.T) {
	for name, tc := range map[string]struct {
		ops  []Op[event]
		want bool
	}{
		"empty":                               {nil, true},
		"sequential":                          {[]Op[event]{write(1, 2, 1), read(3, 4, 1)}, true},
		"stale read after write returned":     {[]Op[event]{write(1, 2, 1), read(3, 4, 0)}, false},
		"read overlapping write sees old":     {[]Op[event]{write(1, 4, 1), read(2, 3, 0)}, true},
		"read overlapping write sees new":     {[]Op[event]{write(1, 4, 1), read(2, 3, 1)}, true},
		"new then old while write is running": {[]Op[event]{write(1, 9, 1), read(2, 3, 1), read(4, 5, 0)}, false},
		"old then new while write is running": {[]Op[event]{write(1, 9, 1), read(2, 3, 0), read(4, 5, 1)}, true},
		"value never written":                 {[]Op[event]{write(1, 2, 1), read(1, 2, 7)}, false},
		"equal timestamps are concurrent":     {[]Op[event]{write(1, 2, 1), read(2, 3, 0)}, true},
		"concurrent writes, readers disagree": {[]Op[event]{write(1, 9, 1), write(1, 9, 2), read(10, 11, 1), read(12, 13, 2)}, false},
		"write of the current value is kept":  {[]Op[event]{write(1, 9, 0), write(2, 3, 1), read(4, 5, 0)}, true},
		"optional write took effect":          {[]Op[event]{maybe(write(1, 2, 1)), read(3, 4, 1)}, true},
		"optional write did not":              {[]Op[event]{maybe(write(1, 2, 1)), read(3, 4, 0)}, true},
		"optional write after its return":     {[]Op[event]{maybe(write(1, 2, 1)), read(3, 4, 0), read(5, 6, 1)}, false},
		"history order does not matter":       {[]Op[event]{read(3, 4, 1), write(1, 2, 1)}, true},
		"final observation is last":           {[]Op[event]{Final(event{false, 0}), write(1, 2, 1)}, false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := Linearizable(0, tc.ops, register); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestLinearizableUsesEveryOpUpToMaxOps(t *testing.T) {
	ops := make([]Op[event], 0, MaxOps)
	for i := range int64(MaxOps - 1) {
		ops = append(ops, write(2*i, 2*i+1, int(i)))
	}
	last := int64(2 * MaxOps)
	if !Linearizable(0, append(ops, read(last, last, MaxOps-2)), register) {
		t.Fatal("last write must be readable")
	}
	if Linearizable(0, append(ops, read(last, last, MaxOps-3)), register) {
		t.Fatal("overwritten value must not be readable")
	}
}

// A history whose reads all overlap must not take time exponential in their number, even when it is invalid.
func TestLinearizableIsFastForManyConcurrentReads(t *testing.T) {
	ops := []Op[event]{write(0, 1, 1), write(2, 100, 2), read(101, 102, 1)}
	for i := range MaxOps - len(ops) {
		ops = append(ops, read(2, 100, 1+i%2))
	}
	if Linearizable(0, ops, register) {
		t.Fatal("overwritten value must not be readable")
	}
}

func TestRaceRunsEveryWorkerOnce(t *testing.T) {
	var ran [8]atomic.Int64
	Race(t, len(ran), func(w int) { ran[w].Add(1) })
	for w := range ran {
		if n := ran[w].Load(); n != 1 {
			t.Fatalf("worker %d ran %d times", w, n)
		}
	}
}
