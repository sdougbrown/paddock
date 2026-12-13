package runstage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sdougbrown/paddock/internal/initcfg"
	"github.com/sdougbrown/paddock/internal/instance"
	"github.com/sdougbrown/paddock/internal/plan"
)

func TestSharedWorkers(t *testing.T) {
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
	left, err := filepath.Glob(filepath.Join(workers, "*", SecretsFile))
	if err != nil || len(left) != 3 {
		t.Fatalf("remaining secret files: %d, %v", len(left), err)
	}
	cancel()
	wg.Wait()
	if _, err := os.Stat(workers); !errors.Is(err, os.ErrNotExist) || stops.Load() != 1 {
		t.Fatalf("last release: %v stops=%d", err, stops.Load())
	}
}
