package bwrap

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/engine"
	"github.com/sdougbrown/paddock/internal/instance"
	"github.com/sdougbrown/paddock/internal/plan"
	"github.com/sdougbrown/paddock/internal/resolve"
)

func TestBwrapRealSharedInstance(t *testing.T) {
	if os.Getenv("PADDOCK_BWRAP_TESTS") != "1" {
		t.Skip("set PADDOCK_BWRAP_TESTS=1")
	}
	home, ws, state := t.TempDir(), t.TempDir(), t.TempDir()
	store := instance.Store{StateRoot: state}
	p := plan.Plan{Engine: "bwrap", Workspace: ws, Workdir: ws, Mounts: []plan.Mount{{Host: ws, Guest: ws, ReadOnly: true}}, Network: plan.Network{Policy: "none"}, Instance: &plan.InstancePlan{Key: "demo"}, Argv: []string{"sh", "-ec", `touch "$HOME/ready"; until grep -qs changed edit; do sleep .02; done; touch "$HOME/seen"; exec sleep 60`}}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	newEngine := func() *Engine { return &Engine{Home: home, StateRoot: state, cancelGrace: time.Second} }
	var stop [4]context.CancelFunc
	var done [4]chan struct{}
	for i := range stop {
		child, c := context.WithCancel(ctx)
		stop[i] = c
		done[i] = make(chan struct{})
		go func() {
			defer close(done[i])
			code, err := newEngine().Run(child, &p, engine.Options{})
			if err != nil || child.Err() == nil {
				t.Errorf("worker %d exited: %d, %v", i, code, err)
			}
		}()
	}
	defer func() {
		cancel()
		for _, ch := range done {
			<-ch
		}
	}()
	waitHomes := func(marker string, n int) {
		t.Helper()
		for {
			paths, err := filepath.Glob(filepath.Join(state, "runs", "*", "home", marker))
			if err != nil {
				t.Fatal(err)
			}
			if len(paths) == n {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatalf("waiting for %d homes with %s: %v", n, marker, paths)
			case <-time.After(20 * time.Millisecond):
			}
		}
		statuses, err := store.List()
		if err != nil || len(statuses) != 1 || statuses[0].ActiveWorkers != n {
			t.Fatalf("want %d live: %v, %v", n, statuses, err)
		}
	}
	waitHomes("ready", 4)
	if err := os.WriteFile(filepath.Join(ws, "edit"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	waitHomes("seen", 4)
	stop[0]()
	<-done[0]
	waitHomes("seen", 3)
	for _, field := range []string{"workspace", "writable"} {
		q := p
		q.Argv = []string{"true"}
		if field == "workspace" {
			q.Workspace = t.TempDir()
		} else {
			q.Mounts = []plan.Mount{{Host: ws, Guest: ws}}
			q.Instance = &plan.InstancePlan{Key: "demo", AllowSharedWrite: true}
		}
		_, err := newEngine().Run(ctx, &q, engine.Options{})
		var incompatible *instance.IncompatibleError
		if !errors.As(err, &incompatible) || !strings.Contains(err.Error(), field) {
			t.Fatalf("%s: %v", field, err)
		}
	}
	for i := 1; i < len(stop); i++ {
		stop[i]()
		<-done[i]
	}
	if _, err := os.Stat(filepath.Join(state, "instances", "demo")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("last exit: %v", err)
	}
}

// TestBwrapReal runs a plan through real bubblewrap: workspace writes, the
// seeded throwaway home, secrets in the child env, and no network under the
// none policy. It needs bwrap on PATH; set PADDOCK_BWRAP_TESTS=1.
func TestBwrapReal(t *testing.T) {
	if os.Getenv("PADDOCK_BWRAP_TESTS") != "1" {
		t.Skip("set PADDOCK_BWRAP_TESTS=1 to run plans through real bubblewrap")
	}
	home := t.TempDir()
	ws := filepath.Join(home, "ws")
	if err := os.Mkdir(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	seedFile := filepath.Join(home, "CLAUDE.md")
	if err := os.WriteFile(seedFile, []byte("context"), 0o644); err != nil {
		t.Fatal(err)
	}
	e := &Engine{Home: home, StateRoot: filepath.Join(home, "state")}
	p := &plan.Plan{
		Engine:    "bwrap",
		Workspace: ws,
		Workdir:   ws,
		Mounts:    []plan.Mount{{Host: ws, Guest: ws}},
		Network:   plan.Network{Policy: "none"},
		Env:       []plan.EnvVar{{Name: "TOKEN", Source: plan.SourceEnv, Ref: "BWRAP_REAL_TOKEN"}},
		Claude: plan.ClaudePlan{
			Enabled:            true,
			PersistTranscripts: true,
			ManagedSettings:    []byte(`{"deny":true}`),
			SeedFiles:          []string{seedFile},
		},
		Argv: []string{"bash", "-c",
			`cp "$HOME/.claude.json" home-proof.txt; cp "$HOME/.claude/CLAUDE.md" seed-proof.txt; cp "$HOME/.claude/settings.json" settings-proof.txt; echo ok > wrote.txt; [ -n "$TOKEN" ] && printf '%s' "$TOKEN" > token.txt; timeout 2 bash -c 'exec 3<>/dev/tcp/example.com/443' 2>/dev/null && echo network-up > net.txt || echo no-network > net.txt`},
	}
	t.Setenv("BWRAP_REAL_TOKEN", "real-secret")
	code, err := e.Run(t.Context(), p, engine.Options{})
	if err != nil || code != 0 {
		t.Fatalf("Run = %d, %v", code, err)
	}
	if b, err := os.ReadFile(filepath.Join(ws, "wrote.txt")); err != nil || string(b) != "ok\n" {
		t.Errorf("wrote.txt = %q, %v; the agent could not write the workspace", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(ws, "token.txt")); err != nil || string(b) != "real-secret" {
		t.Errorf("token.txt = %q, %v; the secret value never reached the child env", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(ws, "net.txt")); err != nil || string(b) != "no-network\n" {
		t.Errorf("net.txt = %q, %v; policy none must refuse egress", b, err)
	}
	// The throwaway home is seeded; the run copied the marker into the
	// workspace before cleanup removed the home.
	if b, err := os.ReadFile(filepath.Join(ws, "home-proof.txt")); err != nil || !strings.Contains(string(b), "hasCompletedOnboarding") {
		t.Errorf("seeded .claude.json = %q, %v", b, err)
	}
	tdir := filepath.Join(home, ".claude", "projects")
	if _, err := os.Stat(tdir); err != nil {
		t.Errorf("transcript dir missing at the host path: %v", err)
	}
	// The seeded file and the pinned settings reach the home; the managed
	// settings never touch the host's /etc.
	if b, err := os.ReadFile(filepath.Join(ws, "seed-proof.txt")); err != nil || string(b) != "context" {
		t.Errorf("seed-proof.txt = %q, %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(ws, "settings-proof.txt")); err != nil || string(b) != `{"deny":true}` {
		t.Errorf("settings-proof.txt = %q, %v", b, err)
	}
	if _, err := os.Stat("/etc/claude-code"); !os.IsNotExist(err) {
		t.Errorf("/etc/claude-code exists; the guest's managed path leaked to the host: %v", err)
	}
	// The secrets artifact does not survive the run.
	secrets, _ := filepath.Glob(filepath.Join(home, "state", "runs", "paddock-*", "secrets", "*"))
	if len(secrets) != 0 {
		t.Errorf("secrets artifact left behind: %v", secrets)
	}
}

func TestBwrapRealBotfiles(t *testing.T) {
	if os.Getenv("PADDOCK_BWRAP_TESTS") != "1" {
		t.Skip("set PADDOCK_BWRAP_TESTS=1 to run plans through real bubblewrap")
	}
	source, err := filepath.Abs("../../../examples/botfiles")
	if err != nil {
		t.Fatal(err)
	}
	home, ws := t.TempDir(), t.TempDir()
	e := &Engine{Home: home, StateRoot: filepath.Join(home, "state")}
	p := &plan.Plan{
		Engine: "bwrap", Workspace: ws, Workdir: ws,
		Mounts: []plan.Mount{{Host: ws, Guest: ws}}, Network: plan.Network{Policy: "none"},
		Botfiles: &plan.BotfilesPlan{Source: source, Adapter: "poo"},
		Argv: []string{"sh", "-ec", `
			skill="$HOME/.agents/skills/check-change/SKILL.md"
			config="$HOME/.config/poo/settings.toml"
			test "$(stat -c '%a:%u:%g' "$skill")" = "600:$(id -u):$(id -g)"
			test "$(stat -c '%a:%u:%g' "$config")" = "600:$(id -u):$(id -g)"
			test "$(stat -c '%a' "$HOME/.config/poo")" = 700
			grep -Fx 'name: check-change' "$skill"
			grep -Fx 'user_prompt = true' "$config"
			test ! -e "$HOME/.claude"
			test ! -e "$HOME/.claude.json"
			test ! -e "$HOME/.config/opencode"
		`},
	}
	if code, err := e.Run(t.Context(), p, engine.Options{}); err != nil || code != 0 {
		t.Fatalf("Run = %d, %v", code, err)
	}
}

func TestBwrapRealNamedWorkspaces(t *testing.T) {
	if os.Getenv("PADDOCK_BWRAP_TESTS") != "1" {
		t.Skip("set PADDOCK_BWRAP_TESTS=1 to run plans through real bubblewrap")
	}
	home := t.TempDir()
	root := config.Root{Dir: filepath.Join(home, "config")}
	for _, dir := range []string{"primary", "extra/locked", "library", "config/profiles", "config/projects"} {
		if err := os.MkdirAll(filepath.Join(home, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	profile := `engine = "bwrap"
default_spec = "dev"
[workspaces.extra]
path = "~/extra"
mode = "rw"
readonly = ["locked"]
[workspaces.library]
path = "~/library"
`
	if err := os.WriteFile(filepath.Join(root.Dir, "profiles", "p.toml"), []byte(profile), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(root.SpecPath("dev"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "library", "fixture"), []byte("readable"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := resolve.New(root, home)
	argv := []string{"sh", "-c", `[ "$(cat "$2/fixture")" = readable ] && echo ok > "$1/wrote" && ! touch "$1/locked/wrote" && ! touch "$2/wrote"`,
		"sh", filepath.Join(home, "extra"), filepath.Join(home, "library")}
	p, err := r.Resolve(resolve.Options{Profile: "p", Workspace: filepath.Join(home, "primary"), Argv: argv})
	if err != nil {
		t.Fatal(err)
	}
	e := &Engine{Home: home}
	if code, err := e.Run(t.Context(), p, engine.Options{}); err != nil || code != 0 {
		t.Fatalf("Run = %d, %v", code, err)
	}
	if got, err := os.ReadFile(filepath.Join(home, "extra", "wrote")); err != nil || string(got) != "ok\n" {
		t.Fatalf("named output = %q, %v; want ok", got, err)
	}
	for _, dir := range []string{"extra/locked", "library"} {
		if _, err := os.Stat(filepath.Join(home, dir, "wrote")); !os.IsNotExist(err) {
			t.Errorf("%s unexpectedly allowed a write: %v", dir, err)
		}
	}
}

// TestBwrapRealTerm forwards a TERM to a real bwrap run: the exit code is
// 128+SIGTERM, settling empirically that the forwarding path works against
// real bubblewrap.
func TestBwrapRealTerm(t *testing.T) {
	if os.Getenv("PADDOCK_BWRAP_TESTS") != "1" {
		t.Skip("set PADDOCK_BWRAP_TESTS=1 to run plans through real bubblewrap")
	}
	home := t.TempDir()
	ws := filepath.Join(home, "ws")
	if err := os.Mkdir(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	e := &Engine{Home: home, StateRoot: filepath.Join(home, "state")}
	p := &plan.Plan{
		Engine:    "bwrap",
		Workspace: ws,
		Workdir:   ws,
		Mounts:    []plan.Mount{{Host: ws, Guest: ws}},
		Network:   plan.Network{Policy: "none"},
		Argv:      []string{"sh", "-c", `echo ready > ready.txt; sleep 30 >/dev/null 2>&1 </dev/null`},
	}
	ctx, cancel := context.WithCancel(t.Context())
	codeCh := make(chan int, 1)
	go func() {
		code, err := e.Run(ctx, p, engine.Options{})
		if err != nil {
			t.Errorf("Run: %v", err)
		}
		codeCh <- code
	}()
	// The agent signals ready from inside the namespace; the TERM goes to
	// the paddock process, whose forwarder delivers it to bwrap.
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(ws, "ready.txt")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the agent never signalled ready")
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	select {
	case code := <-codeCh:
		if code != 143 {
			t.Errorf("exit code = %d; want 143 (128+SIGTERM)", code)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Run never returned after cancellation")
	}
}
