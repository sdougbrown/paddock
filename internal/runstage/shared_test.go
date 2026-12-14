package runstage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sdougbrown/paddock/internal/initcfg"
	"github.com/sdougbrown/paddock/internal/instance"
	"github.com/sdougbrown/paddock/internal/plan"
)

func TestSharedWorkers(t *testing.T) {
	t.Run("immediate", func(t *testing.T) { testSharedWorkers(t, "") })
	t.Run("idle", func(t *testing.T) { testSharedWorkers(t, "1m") })
}

func testSharedWorkers(t *testing.T, ttl string) {
	state := t.TempDir()
	workers := filepath.Join(state, "instances", "demo", "workers")
	var starts, stops atomic.Int32
	launched := make(chan string, 4)
	ops := ContainerOps{EngineName: "fake", StateRoot: state, Home: t.TempDir(), CancelGrace: time.Second,
		Getenv: func(string) string { return "" }, Lookup: func(string) (string, bool) { return "fixture", true },
		EnsureImages: func(context.Context, *plan.Plan) (string, string, string, error) {
			return "image", "", initcfg.InitPath, nil
		},
		Argv: func(s ContainerArgv) []string {
			starts.Add(1)
			if !s.Detach || s.Args[0] != initcfg.HoldRole {
				t.Error("expected detached holder")
			}
			return []string{"touch", filepath.Join(workers, ".ready")}
		},
		IsRunning: func(string) bool { return starts.Load() > stops.Load() }, StopContainer: func(string, int) error { stops.Add(1); return nil },
		ExecArgv: func(_ string, _ bool, _ []string, args []string) []string {
			dir := filepath.Join(workers, args[2])
			if args[1] == initcfg.SignalRole {
				return []string{"touch", filepath.Join(dir, args[3])}
			}
			launched <- dir
			return []string{"sh", "-ec", `cd "$1"; test -s secrets.env; echo $$ > pid; while [ ! -f TERM ];do sleep .02;done;exit 143`, "sh", dir}
		}}
	p := plan.Plan{Engine: "fake", Instance: &plan.InstancePlan{Key: "demo"}, Workdir: "/ws", Network: plan.Network{Policy: "none"}, Argv: []string{"cmd"}, Env: []plan.EnvVar{{Name: "TOKEN", Ref: "TOKEN", Source: plan.SourceEnv}}}
	var idle atomic.Int32
	ops.OnIdle = func(m instance.Meta) error {
		idle.Add(1)
		if m.IdleSince == nil || m.IdleTTL != ttl {
			t.Errorf("idle: %+v", m)
		}
		return nil
	}
	p.Instance.IdleTTL = ttl
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	first, stopFirst := context.WithCancel(ctx)
	defer stopFirst()
	done := make(chan int, 4)
	for i := range 4 {
		wg.Go(func() {
			c := ctx
			if i == 0 {
				c = first
			}
			code, err := ContainerRun(c, &p, false, ops)
			if err != nil || code != 143 {
				t.Errorf("worker %d: %d %v", i, code, err)
			}
			done <- i
		})
	}
	for range 4 {
		select {
		case dir := <-launched:
			if _, err := os.Stat(filepath.Join(dir, SecretsFile)); err != nil {
				t.Fatal(err)
			}
		case <-done:
			t.Fatal("early worker exit")
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	bad := p
	bad.Workspace = "/other"
	_, err := ContainerRun(ctx, &bad, false, ops)
	var incompatible *instance.IncompatibleError
	if !errors.As(err, &incompatible) {
		t.Fatalf("incompatible: %v", err)
	}
	stopFirst()
	if i := <-done; i != 0 || starts.Load() != 1 || stops.Load() != 0 {
		t.Fatalf("worker %d, starts %d stops %d", i, starts.Load(), stops.Load())
	}
	if idle.Load() != 0 {
		t.Fatal("idle with siblings")
	}
	left, err := filepath.Glob(filepath.Join(workers, "*", SecretsFile))
	if err != nil || len(left) != 3 {
		t.Fatalf("remaining secret files: %d, %v", len(left), err)
	}
	cancel()
	wg.Wait()
	if ttl != "" {
		if idle.Load() != 1 || stops.Load() != 0 {
			t.Fatalf("idle=%d stops=%d", idle.Load(), stops.Load())
		}
		return
	}
	if idle.Load() != 0 {
		t.Fatal("idle without TTL")
	}
	if _, err := os.Stat(workers); !errors.Is(err, os.ErrNotExist) || stops.Load() != 1 {
		t.Fatalf("last release: %v stops=%d", err, stops.Load())
	}
}

func TestWaitHolderRetriesTransientInspectError(t *testing.T) {
	workers := t.TempDir()
	var calls int
	ops := ContainerOps{IsRunning: func(string) bool {
		calls++
		if calls == 2 {
			_ = os.WriteFile(filepath.Join(workers, initcfg.WorkersReadyName), nil, 0600)
		}
		return false
	}}
	if err := waitHolder(t.Context(), workers, "holder", ops); err != nil {
		t.Fatalf("transient inspect failure should not abort waitHolder: %v", err)
	}
	if calls != 2 {
		t.Fatalf("IsRunning calls = %d, want 2", calls)
	}

	deadDir := t.TempDir()
	calls = 0
	ops.IsRunning = func(string) bool { calls++; return false }
	if err := waitHolder(t.Context(), deadDir, "holder", ops); err == nil || !strings.Contains(err.Error(), "exited before readiness") {
		t.Fatalf("want dead holder error, got %v", err)
	}
	if calls != holderDownRetries {
		t.Fatalf("IsRunning calls = %d, want %d", calls, holderDownRetries)
	}
}

func TestStopIfRunning(t *testing.T) {
	var gotName string
	var gotGrace int
	stop := func(name string, grace int) error { gotName, gotGrace = name, grace; return nil }
	if err := StopIfRunning("", func(string) bool { return true }, stop); err != nil || gotName != "" {
		t.Fatalf("empty name stopped: %q %v", gotName, err)
	}
	if err := StopIfRunning("c1", func(string) bool { return false }, stop); err != nil || gotName != "" {
		t.Fatalf("stopped container stopped again: %q %v", gotName, err)
	}
	if err := StopIfRunning("c1", func(string) bool { return true }, stop); err != nil || gotName != "c1" || gotGrace != OrphanStopGrace {
		t.Fatalf("running container stop = %q grace=%d err=%v", gotName, gotGrace, err)
	}
}

func TestSharedWorkerStopGraceAndDebugf(t *testing.T) {
	state := t.TempDir()
	workers := filepath.Join(state, "instances", "grace", "workers")
	var mu sync.Mutex
	var logs []string
	var termAt, killAt time.Time
	var running atomic.Bool
	ops := ContainerOps{
		EngineName:  "fake",
		StateRoot:   state,
		Home:        t.TempDir(),
		CancelGrace: 50 * time.Millisecond,
		StopGrace:   1,
		Getenv:      func(string) string { return "" },
		Lookup:      func(string) (string, bool) { return "", false },
		Debugf: func(format string, args ...any) {
			mu.Lock()
			logs = append(logs, fmt.Sprintf(format, args...))
			mu.Unlock()
		},
		EnsureImages: func(context.Context, *plan.Plan) (string, string, string, error) {
			return "image", "", initcfg.InitPath, nil
		},
		Argv: func(s ContainerArgv) []string {
			running.Store(true)
			return []string{"touch", filepath.Join(workers, ".ready")}
		},
		IsRunning:     func(string) bool { return running.Load() },
		StopContainer: func(string, int) error { running.Store(false); return nil },
		ExecArgv: func(_ string, _ bool, _ []string, args []string) []string {
			dir := filepath.Join(workers, args[2])
			if args[1] == initcfg.SignalRole {
				mu.Lock()
				switch args[3] {
				case "TERM":
					if termAt.IsZero() {
						termAt = time.Now()
					}
				case "KILL":
					if killAt.IsZero() {
						killAt = time.Now()
					}
				}
				mu.Unlock()
				return []string{"touch", filepath.Join(dir, args[3])}
			}
			return []string{"sh", "-ec", `cd "$1"; echo $$ > pid; while [ ! -f KILL ]; do sleep .02; done; exit 137`, "sh", dir}
		},
	}
	p := plan.Plan{Engine: "fake", Instance: &plan.InstancePlan{Key: "grace"}, Workdir: "/ws", Network: plan.Network{Policy: "none"}, Argv: []string{"cmd"}}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	go func() {
		for {
			if matches, _ := filepath.Glob(filepath.Join(workers, "*", "pid")); len(matches) == 1 {
				cancel()
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	code, err := ContainerRun(ctx, &p, false, ops)
	if err != nil || code != 137 {
		t.Fatalf("got code=%d err=%v, want 137 nil", code, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if termAt.IsZero() || killAt.IsZero() {
		t.Fatalf("expected TERM and KILL signals: term=%v kill=%v", termAt, killAt)
	}
	if gap := killAt.Sub(termAt); gap < 800*time.Millisecond {
		t.Fatalf("KILL arrived %v after TERM; expected ~1s StopGrace", gap)
	}
	joined := strings.Join(logs, "\n")
	for _, want := range []string{".ready", "stopping ", "KILL"} {
		if !strings.Contains(joined, want) {
			t.Errorf("debug logs missing %q:\n%s", want, joined)
		}
	}
}
