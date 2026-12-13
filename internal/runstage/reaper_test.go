package runstage

import (
	"errors"
	"os"
	"strconv"
	"testing"

	"github.com/sdougbrown/paddock/internal/instance"
)

func TestDispatchReaper(t *testing.T) {
	root := t.TempDir()
	for _, args := range [][]string{nil, {"run"}} {
		if code, ok := DispatchReaper(args, nil); code != 0 || ok {
			t.Fatal(args, code, ok)
		}
	}
	for _, args := range [][]string{{ReapCommand}, {ReapCommand, root, "../", "1", "1ns"}, {ReapCommand, root, "demo", "bad", "1ns"}, {ReapCommand, root, "demo", "1", "bad"}, {ReapCommand, root, "demo", "1", "0s"}} {
		if code, ok := DispatchReaper(args, nil); code != 1 || !ok {
			t.Fatal(args, code, ok)
		}
	}
	var gen uint64
	ops := instance.RuntimeOps{OnIdle: func(m instance.Meta) error { gen = m.IdleGen; return nil }}
	l, err := (instance.Store{StateRoot: root}).Acquire("demo", instance.Spec{}, "1ms", "w", ops)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Release(ops); err != nil {
		t.Fatal(err)
	}
	var stopped string
	code, ok := DispatchReaper([]string{ReapCommand, root, "demo", strconv.FormatUint(gen, 10), "1ms"}, func(m instance.Meta) error { stopped = m.Key; return nil })
	if code != 0 || !ok || stopped != "demo" {
		t.Fatal(code, ok, stopped)
	}
	if _, err := os.Stat(l.InstDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}
