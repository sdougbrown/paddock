package podman

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sdougbrown/paddock/internal/engine"
	"github.com/sdougbrown/paddock/internal/instance"
	"github.com/sdougbrown/paddock/internal/plan"
)

func sharedFixture(t *testing.T) (func() *Engine, plan.Plan) {
	t.Helper()
	if os.Getenv("PADDOCK_PODMAN_TESTS") != "1" || os.Getenv("PADDOCK_BUILD_TESTS") != "1" || os.Getenv("PADDOCK_PODMAN_SUDO") == "1" {
		t.Skip("requires rootless podman and build tests")
	}
	home := t.TempDir()
	state := filepath.Join(home, "state")
	ws := t.TempDir()
	bin := filepath.Join(home, "paddock")
	build := exec.Command("go", "build", "-o", bin, "../../../cmd/paddock")
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+runtime.GOARCH, "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	makeEngine := func() *Engine {
		return &Engine{Home: home, StateRoot: state, selfExe: bin, Getenv: func(k string) string {
			if k == "PADDOCK_INIT" {
				return bin
			}
			return ""
		}}
	}
	p := plan.Plan{Engine: "podman", Workspace: ws, Workdir: ws, Mounts: []plan.Mount{{Host: ws, Guest: ws, ReadOnly: true}}, Network: plan.Network{Policy: "none"}, Instance: &plan.InstancePlan{Key: "cold", AllowSharedWrite: true}, Botfiles: &plan.BotfilesPlan{Source: "../../../examples/botfiles", Adapter: "poo"}}
	return makeEngine, p
}

func TestPodmanRealSharedInstanceIdleTTL(t *testing.T) {
	makeEngine, p := sharedFixture(t)
	if os.Geteuid() == 0 {
		t.Skip("requires rootless podman")
	}
	p.Instance.IdleTTL = "2s"
	e := makeEngine()
	store := instance.Store{StateRoot: e.StateRoot}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	run := func(script string) string {
		t.Helper()
		p.Argv = []string{"sh", "-ec", script}
		if code, err := e.Run(ctx, &p, engine.Options{}); err != nil || code != 0 {
			t.Fatalf("worker: %d %v", code, err)
		}
		list, err := store.List()
		if err != nil || len(list) != 1 || list[0].ActiveWorkers != 0 || list[0].IdleSince == nil || !e.isRunning(list[0].Container) {
			t.Fatalf("expected idle running holder: %+v %v", list, err)
		}
		name := list[0].Container
		t.Cleanup(func() {
			if e.isRunning(name) {
				_ = e.StopContainer(name)
			}
		})
		return name
	}
	name := run(`touch "$HOME/first"`)
	if got := run(`test ! -e "$HOME/first"; sleep 3; test -s "$HOME/.config/poo/AGENTS.md"`); got != name {
		t.Fatalf("holder changed: %s -> %s", name, got)
	}
	dir := filepath.Join(e.StateRoot, "instances", p.Instance.Key)
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, err := os.Stat(dir)
		var exit *exec.ExitError
		exists := exec.CommandContext(ctx, "podman", "container", "exists", name).Run()
		if errors.Is(err, os.ErrNotExist) && errors.As(exists, &exit) && exit.ExitCode() == 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("expiry timeout: stat=%v container exists=%v", err, exists)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestPodmanRealSharedInstance(t *testing.T) {
	makeEngine, p := sharedFixture(t)
	state, ws := makeEngine().StateRoot, p.Workspace
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	type result struct {
		i, code int
		err     error
	}
	done := make(chan result, 4)
	first, stopFirst := context.WithCancel(ctx)
	defer stopFirst()
	for i := range 4 {
		wg.Go(func() {
			worker := p
			worker.Argv = []string{"sh", "-ec", `test -s "$HOME/.config/poo/AGENTS.md"
 echo "$1 $HOME" > "$HOME/started"
 while [ ! -f live ];do sleep .05;done
 test "$(cat live)" = changed
 test "$(cat "$HOME/started")" = "$1 $HOME"
 echo "$1" > "$HOME/marker"; mv "$HOME/marker" "$HOME/seen"
 while [ ! -f finish ];do sleep .05;done`, "sh", strconv.Itoa(i)}
			c := ctx
			if i == 0 {
				c = first
			}
			code, err := makeEngine().Run(c, &worker, engine.Options{})
			done <- result{i, code, err}
		})
	}
	dir := filepath.Join(state, "instances", "cold")
	store := instance.Store{StateRoot: state}
	wait := func(file string) []string {
		t.Helper()
		for {
			paths, err := filepath.Glob(filepath.Join(dir, "workers", "*", "home", file))
			if err != nil {
				t.Fatal(err)
			}
			if len(paths) == 4 {
				return paths
			}
			select {
			case r := <-done:
				t.Fatalf("early worker exit: %+v", r)
			case <-ctx.Done():
				t.Fatalf("timeout waiting for %s", file)
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
	wait("started")
	list, err := store.List()
	if err != nil || len(list) != 1 || list[0].ActiveWorkers != 4 {
		t.Fatalf("instances: %+v %v", list, err)
	}
	name := list[0].Container
	e := makeEngine()
	if err := e.defaults(); err != nil || !e.isRunning(name) {
		t.Fatalf("holder %q: %v", name, err)
	}
	for _, rw := range []bool{false, true} {
		bad := p
		bad.Argv = []string{"true"}
		if rw {
			bad.Mounts = []plan.Mount{{Host: ws, Guest: ws}}
		} else {
			bad.Workspace = t.TempDir()
		}
		_, err := makeEngine().Run(ctx, &bad, engine.Options{})
		var incompatible *instance.IncompatibleError
		if !errors.As(err, &incompatible) {
			t.Fatalf("rw=%v: %v", rw, err)
		}
	}
	edit := func(file string) {
		if err := os.WriteFile(filepath.Join(ws, "temp"), []byte("changed"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(ws, "temp"), filepath.Join(ws, file)); err != nil {
			t.Fatal(err)
		}
	}
	edit("live")
	seen := map[string]bool{}
	for _, path := range wait("seen") {
		data, err := os.ReadFile(path)
		if err != nil || seen[string(data)] || len(data) == 0 {
			t.Fatalf("worker marker %q: %v", data, err)
		}
		seen[string(data)] = true
	}
	stopFirst()
	select {
	case r := <-done:
		if r.i != 0 || r.err != nil || r.code == 0 {
			t.Fatalf("cancel: %+v", r)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	list, err = store.List()
	if err != nil || len(list) != 1 || list[0].ActiveWorkers != 3 || list[0].Container != name || !e.isRunning(name) {
		t.Fatalf("after cancel: %+v %v", list, err)
	}
	edit("finish")
	for range 3 {
		r := <-done
		if r.err != nil || r.code != 0 {
			t.Fatalf("finish: %+v", r)
		}
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) || e.isRunning(name) {
		t.Fatalf("holder not cleaned up: %v", err)
	}
	for {
		err := exec.CommandContext(ctx, "podman", "--remote=false", "container", "exists", name).Run()
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			break
		}
		if err != nil {
			t.Fatalf("check holder removal: %v", err)
		}
		select {
		case <-ctx.Done():
			t.Fatal("holder not removed")
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// TestPodmanRealInit runs plans through the real base image with the real
// paddock-init as the entrypoint: the network commit, the privilege drop,
// and the exec of the agent or of the verify role. It builds paddock-init
// for linux and needs the base image and Podman, so it also needs
// PADDOCK_BUILD_TESTS=1; set PADDOCK_PODMAN_TESTS=1 and, when podman is
// reached through sudo, PADDOCK_PODMAN_SUDO=1.
func TestPodmanRealInit(t *testing.T) {
	if os.Getenv("PADDOCK_PODMAN_TESTS") != "1" || os.Getenv("PADDOCK_BUILD_TESTS") != "1" {
		t.Skip("set PADDOCK_PODMAN_TESTS=1 and PADDOCK_BUILD_TESTS=1 to run paddock-init in a container")
	}
	initBin := filepath.Join(t.TempDir(), "paddock-init")
	build := exec.Command("go", "build", "-o", initBin, "../../../cmd/paddock")
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+runtime.GOARCH, "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build paddock-init: %v\n%s", err, out)
	}

	run := func(t *testing.T, policy string, hosts []string, verify, claude bool, argv ...string) (int, string, string, string) {
		t.Helper()
		home, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		ws := filepath.Join(home, "ws")
		if err := os.Mkdir(ws, 0o755); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		e := &Engine{
			Home:   home,
			Stdout: &out,
			Stderr: &out,
			Sudo:   os.Getenv("PADDOCK_PODMAN_SUDO") == "1",
			Getenv: func(k string) string {
				return map[string]string{"PADDOCK_INIT": initBin, "TEST_ROOTLESS_SECRET": "offline-fixture"}[k]
			},
			selfExe: os.Args[0],
		}
		p := &plan.Plan{
			Engine:    "podman",
			Workspace: ws,
			Workdir:   ws,
			Mounts:    []plan.Mount{{Host: ws, Guest: ws}},
			Network:   plan.Network{Policy: policy, Hosts: hosts},
			Claude:    plan.ClaudePlan{Enabled: claude, PersistTranscripts: claude},
			Argv:      argv,
		}
		if !verify && !claude && policy == "none" {
			p.Env = []plan.EnvVar{{Name: "TEST_ROOTLESS_SECRET", Ref: "TEST_ROOTLESS_SECRET", Source: plan.SourceEnv}}
		}
		code, err := e.Run(context.Background(), p, engine.Options{Verify: verify})
		if err != nil {
			t.Fatalf("Run: %v\n%s", err, out.String())
		}
		return code, out.String(), ws, home
	}

	t.Run("verify allowlist", func(t *testing.T) {
		code, out, ws, _ := run(t, "allowlist", []string{"api.anthropic.com"}, true, false)
		if code != 0 {
			t.Fatalf("exit %d, want 0; output:\n%s", code, out)
		}
		uid, gid := strconv.Itoa(os.Getuid()), strconv.Itoa(os.Getgid())
		for _, want := range []string{
			"PASS privileges-dropped: uid " + uid + ", gid " + gid + ",",
			"PASS allowed-host-connects:",
			"PASS denied-host-refused:",
			"PASS writable " + ws + ":",
		} {
			if !strings.Contains(out, "\n"+want) && !strings.HasPrefix(out, want) {
				t.Errorf("output lacks %q:\n%s", want, out)
			}
		}
	})

	t.Run("agent runs dropped in the workdir", func(t *testing.T) {
		code, out, ws, home := run(t, "none", nil, false, false, "sh", "-c",
			`if command -v claude || test -e "$HOME/.claude" || test -e "$HOME/.claude.json"; then exit 9; fi
			test "$TEST_ROOTLESS_SECRET" = offline-fixture && test ! -e /run/paddock-secrets/secrets.env || exit 10
			echo $HOME; id -u; id -G; pwd; grep -E '^(CapEff|CapBnd|NoNewPrivs):' /proc/self/status; touch ran; exit 7`)
		if code != 7 {
			t.Fatalf("exit %d, want 7; output:\n%s", code, out)
		}
		for _, want := range []string{
			home + "\n",
			strconv.Itoa(os.Getuid()) + "\n" + strconv.Itoa(os.Getgid()) + "\n" + ws + "\n",
			"CapEff:\t0000000000000000\n",
			"CapBnd:\t0000000000000000\n",
			"NoNewPrivs:\t1\n",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("output lacks %q:\n%s", want, out)
			}
		}
		info, err := os.Stat(filepath.Join(ws, "ran"))
		if err != nil {
			t.Fatalf("agent did not run in the workspace: %v", err)
		}
		if int(info.Sys().(*syscall.Stat_t).Uid) != os.Getuid() {
			t.Error("agent output is not owned by the invoking user")
		}
	})

	t.Run("Claude compatibility", func(t *testing.T) {
		code, out, _, home := run(t, "none", nil, false, true, "sh", "-ec",
			`command -v claude; test -s "$HOME/.claude.json"; test -d "$HOME/.claude/projects"`)
		if code != 0 {
			t.Fatalf("exit %d, want 0; output:\n%s", code, out)
		}
		if _, err := os.Stat(filepath.Join(home, ".claude", "projects")); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("Botfiles overlay", func(t *testing.T) {
		source, err := filepath.Abs("../../../examples/botfiles")
		if err != nil {
			t.Fatal(err)
		}
		home, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		ws := filepath.Join(home, "ws")
		if err := os.Mkdir(ws, 0o755); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		e := &Engine{
			Home:    home,
			Stdout:  &out,
			Stderr:  &out,
			Sudo:    os.Getenv("PADDOCK_PODMAN_SUDO") == "1",
			Getenv:  func(k string) string { return map[string]string{"PADDOCK_INIT": initBin}[k] },
			selfExe: os.Args[0],
		}
		p := &plan.Plan{
			Engine:    "podman",
			Workspace: ws,
			Workdir:   ws,
			Mounts:    []plan.Mount{{Host: ws, Guest: ws}},
			Network:   plan.Network{Policy: "none"},
			Botfiles:  &plan.BotfilesPlan{Source: source, Adapter: "poo"},
			Argv: []string{"sh", "-ec", `
				grep -Fx 'name: check-change' "$HOME/.agents/skills/check-change/SKILL.md"
				grep -Fx 'user_prompt = true' "$HOME/.config/poo/settings.toml"
				test ! -e "$HOME/.claude"
				test ! -e "$HOME/.config/opencode"
			`},
		}
		code, err := e.Run(context.Background(), p, engine.Options{})
		if err != nil || code != 0 {
			t.Fatalf("Run = %d, %v\n%s", code, err, out.String())
		}
	})

	// The proxy cannot resolve the only allowlisted name, so the lifeline
	// fails, the commit fails, and paddock-init must exit 125 without
	// starting the agent.
	t.Run("failed commit never starts the agent", func(t *testing.T) {
		code, out, ws, _ := run(t, "allowlist", []string{"paddock-lifeline-test.example.com"}, false, false, "touch", "ran")
		if code != 125 {
			t.Fatalf("exit %d, want 125; output:\n%s", code, out)
		}
		if !strings.Contains(out, "paddock-init: netpolicy: lifeline:") {
			t.Errorf("output lacks the lifeline failure:\n%s", out)
		}
		if _, err := os.Stat(filepath.Join(ws, "ran")); !os.IsNotExist(err) {
			t.Errorf("agent ran after a failed commit (stat: %v)", err)
		}
	})
}
