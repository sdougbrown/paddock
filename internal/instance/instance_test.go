package instance

import (
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestConcurrentWorkers(t *testing.T) {
	s := Store{StateRoot: t.TempDir()}
	var starts, stops atomic.Int32
	ops := RuntimeOps{Start: func(_ string, m *Meta) error { starts.Add(1); m.Container = "runtime"; return nil }, Stop: func(Meta) error { stops.Add(1); return nil }}
	var leases [8]*Lease
	var wg sync.WaitGroup
	for i := range leases {
		wg.Go(func() {
			l, err := s.Acquire("demo", Spec{Workspace: "/a"}, "", strconv.Itoa(i), ops)
			if err != nil {
				t.Error(err)
				return
			}
			leases[i] = l
		})
	}
	wg.Wait()
	if t.Failed() || starts.Load() != 1 {
		t.Fatalf("starts %d", starts.Load())
	}
	_, err := s.Acquire("demo", Spec{Workspace: "/b"}, "", "extra", ops)
	var incompatible *IncompatibleError
	if !errors.As(err, &incompatible) || !strings.Contains(err.Error(), `workspace ("/a" vs "/b")`) {
		t.Fatal(err)
	}
	for i, l := range leases {
		if l.Meta.Container != "runtime" || stops.Load() != 0 {
			t.Fatalf("lost runtime before release %d", i)
		}
		if err := l.Release(ops); err != nil {
			t.Fatal(err)
		}
		if err := l.Release(ops); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(leases[0].InstDir); !errors.Is(err, os.ErrNotExist) || stops.Load() != 1 {
		t.Fatalf("teardown: %v, stops %d", err, stops.Load())
	}
}

func TestReap(t *testing.T) {
	now := time.Now()
	s := Store{StateRoot: t.TempDir(), Now: func() time.Time { return now }}
	var gen uint64
	ops := RuntimeOps{OnIdle: func(m Meta) error { gen = m.IdleGen; return nil }}
	join := func() *Lease {
		t.Helper()
		l, err := s.Acquire("demo", Spec{}, "1m", "w", ops)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	check := func(g uint64, want bool) {
		t.Helper()
		stopped := false
		got, err := s.Reap("demo", g, func(Meta) error { stopped = true; return nil })
		if err != nil || got != want || stopped != want {
			t.Fatalf("generation %d: reaped=%v stopped=%v err=%v", g, got, stopped, err)
		}
	}
	if err := join().Release(ops); err != nil {
		t.Fatal(err)
	}
	first := gen
	check(first, false)
	l := join()
	now = now.Add(time.Minute)
	check(first, false)
	if err := l.Release(ops); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	check(first, false)
	failure := errors.New("stop failed")
	if ok, err := s.Reap("demo", gen, func(Meta) error { return failure }); ok || !errors.Is(err, failure) {
		t.Fatalf("failed stop: %v %v", ok, err)
	}
	check(gen, true)
	if _, err := os.Stat(l.InstDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("instance dir: %v", err)
	}
	check(gen, false)
}

func TestIdleWindow(t *testing.T) {
	now := time.Now()
	s := Store{StateRoot: t.TempDir(), Now: func() time.Time { return now }}
	var idle Meta
	var stops int
	ops := RuntimeOps{
		IsAlive: func(Meta) bool { return true },
		Stop:    func(Meta) error { stops++; return nil },
		OnIdle:  func(m Meta) error { idle = m; return nil },
	}
	for i, cold := range []bool{true, false, true} {
		l, err := s.Acquire("demo", Spec{}, "1m", "w", ops)
		if err != nil {
			t.Fatal(err)
		}
		if l.Created != cold || l.Meta.IdleSince != nil {
			t.Fatalf("join %d: %+v", i, l)
		}
		if err := l.Release(ops); err != nil {
			t.Fatal(err)
		}
		if idle.IdleSince == nil || !idle.IdleSince.Equal(now) || idle.IdleGen != l.Meta.IdleGen+1 {
			t.Fatal(idle)
		}
		now = now.Add(time.Duration(i+1) * 30 * time.Second)
	}
	if stops != 1 {
		t.Fatalf("expired idle runtime should be stopped once, got %d", stops)
	}
	if got, err := s.List(); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("after expiry: %v %v", got, err)
	}
}

func TestListStopAndCrash(t *testing.T) {
	s := Store{StateRoot: t.TempDir()}
	ops := RuntimeOps{}
	acquire := func(key, id string) *Lease {
		t.Helper()
		l, err := s.Acquire(key, Spec{}, "", id, ops)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	crashed := acquire("b", "dead")
	if err := crashed.WritePID(99); err != nil {
		t.Fatal(err)
	}
	live := acquire("b", "w")
	if err := live.WritePID(42); err != nil {
		t.Fatal(err)
	}
	crashed.file.Close()
	defer acquire("a", "w").Release(ops)
	got, err := s.List()
	if err != nil || len(got) != 2 || got[0].Key != "a" || got[1].ActiveWorkers != 1 {
		t.Fatalf("%v %v", got, err)
	}
	var pids []int
	if err := s.Stop("b", func(_ Meta, p []int) error { pids = p; return nil }); err != nil || !slices.Equal(pids, []int{42}) {
		t.Fatalf("%v %v", pids, err)
	}
	if err := s.Stop("b", nil); err == nil {
		t.Fatal("missing key stopped")
	}
	defer acquire("b", "w").Release(ops)
	if err := live.Release(ops); err != nil {
		t.Fatal(err)
	}
	keys, err := s.StopAll(nil)
	if err != nil || !slices.Equal(keys, []string{"a", "b"}) {
		t.Fatalf("%v %v", keys, err)
	}
}
