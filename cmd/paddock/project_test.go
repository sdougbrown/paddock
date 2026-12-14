package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/sdougbrown/paddock/internal/engine"
	"github.com/sdougbrown/paddock/internal/initcfg"
	"github.com/sdougbrown/paddock/internal/plan"
	"github.com/sdougbrown/paddock/internal/resolve"
	"github.com/sdougbrown/paddock/internal/runstage"
)

func put(t *testing.T, name, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
}

func TestProjectTrust(t *testing.T) {
	home, ws := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PADDOCK_CONFIG_DIR", home)
	profile := filepath.Join(home, "profiles", "test.toml")
	const base = "engine='bwrap'\nworkspace.mode='rw'\n"
	put(t, profile, base)
	const manifest = "version=1\nsetup.command=['true']\nenv.KEY='hidden'\n"
	put(t, filepath.Join(ws, "paddock.toml"), manifest)
	alias := filepath.Join(home, "link")
	if err := os.Symlink(ws, alias); err != nil {
		t.Fatal(err)
	}
	orig := newEngine
	t.Cleanup(func() { newEngine = orig })
	newEngine = func(string) (engine.Engine, error) { return exitStub{code: 7}, nil }
	check := func(code int, want, cmd string, args ...string) string {
		t.Helper()
		var out bytes.Buffer
		argv := []string{cmd, "--workspace", ws}
		if cmd == "trust" {
			argv[2] = alias
		} else {
			argv = append(argv, "--profile", "test")
		}
		if got := run(append(argv, args...), &out, &out); got != code || !strings.Contains(out.String(), want) {
			t.Fatalf("%v: got %d %s, want %d %q", argv, got, out.String(), code, want)
		}
		return out.String()
	}
	check(0, `"trusted": false`, "plan")
	check(1, "run: paddock trust --workspace", "setup")
	check(1, "is not approved", "run", "true")
	store := filepath.Join(resolve.StateRoot(home), "trust.json")
	if _, err := os.Stat(store); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected trust state: %v", err)
	}
	if output := check(0, "Approved", "trust"); !strings.Contains(output, "KEY") || strings.Contains(output, "hidden") {
		t.Fatal(output)
	}
	if st, err := os.Stat(store); err != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("private trust file: %v %v", st, err)
	}
	check(0, `"trusted": true`, "plan")
	check(7, "", "run", "true")
	check(7, "", "setup")
	put(t, filepath.Join(ws, "paddock.toml"), manifest+"# change\n")
	check(1, "not approved", "run", "true")
	put(t, filepath.Join(ws, "paddock.toml"), manifest)
	put(t, profile, "project_trust='deny'\n"+base)
	check(1, `profile "test" denies paddock.toml`, "run", "true")
	put(t, profile, base)
	check(0, "", "trust", "--revoke")
	check(1, "is not approved", "setup")
	put(t, profile, "project_trust='invalid'\n"+base)
	check(1, "project_trust", "plan")
	put(t, profile, "project_trust='auto'\n"+base)
	put(t, store, "broken")
	check(7, "", "setup")
	put(t, profile, base)
	check(1, "trust.json", "run", "true")
}

func TestConfirmProject(t *testing.T) {
	for line, want := range map[string]bool{"y\n": true, "YES\n": true, "no\n": false, "\n": false, "": false, "yes please\n": false} {
		var out bytes.Buffer
		if confirmProject(strings.NewReader(line), &out, "repo", "paddock.toml", "tools") != want || out.String() != "tools\nApprove paddock.toml for repo? [y/N] " {
			t.Errorf("%q: %q", line, out.String())
		}
	}
}

func TestProjectMerge(t *testing.T) {
	root, ws := t.TempDir(), t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("PADDOCK_CONFIG_DIR", root)
	put(t, filepath.Join(root, "profiles", "test.toml"), "engine='apple-container'\nenv.P='x'\nworkspace.readonly=['sub']\n")
	put(t, filepath.Join(root, "projects", "base.toml"), "env.S='x'\nsetup.command=['x']")
	put(t, filepath.Join(ws, "sub", "file"), "")
	put(t, filepath.Join(ws, "other", "file"), "")
	name := filepath.Join(ws, "paddock.toml")
	opts := resolve.Options{Profile: "test", Workspace: ws}
	put(t, name, `version=1
workspace.readonly=['other','sub']
env.A='added'
tools.node='22'
tools.'aqua:org/tool'='2'`)
	p, err := resolvePlan(opts)
	if err != nil {
		t.Fatal(err)
	}
	data := "[tools]\n\"aqua:org/tool\" = \"2\"\n\"node\" = \"22\"\n"
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%d\n%s%d\n%s0\n", len("linux-arm64"), "linux-arm64", len(data), data))))[:16]
	if len(p.SpecChain) != 0 || len(p.Mounts) != 3 || !p.Mounts[2].ReadOnly || len(p.Env) != 2 || p.Env[0].Value != "added" || string(p.Tools.MiseTOML) != data || p.Tools.Hash != key || p.Tools.CacheGuest != "/var/cache/paddock/tools" {
		t.Fatalf("%+v %+v", p, p.Tools)
	}
	opts.Spec = "base"
	for field, want := range map[string]string{"env.P='y'": "env.P", "env.S='y'": "env.S", "setup.command=['y']": "setup.command", "workspace.readonly=['../bad']": "workspace.readonly"} {
		put(t, name, "version=1\n"+field)
		if _, err := resolvePlan(opts); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", field, err)
		}
	}
	const manifest = "version=1\nmise='.mise.toml'\n"
	put(t, name, manifest)
	if _, err := resolvePlan(opts); err == nil {
		t.Fatal("accepted missing mise file")
	}
	put(t, filepath.Join(ws, ".mise.toml"), "tools.node='22'")
	put(t, filepath.Join(ws, "mise.lock"), "lock")
	p, err = resolvePlan(opts)
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(fmt.Sprintf("%d\n%s%d\n%s%d\n%s", len(manifest), manifest, len("tools.node='22'"), "tools.node='22'", len("lock"), "lock")))); p.Project.Digest != want {
		t.Fatal(p.Project.Digest)
	}
	put(t, filepath.Join(ws, "mise.lock"), "changed")
	q, err := resolvePlan(opts)
	if err != nil || q.Tools.Hash == p.Tools.Hash || q.Project.Digest == p.Project.Digest {
		t.Fatalf("lock change ignored: %v", err)
	}
	put(t, filepath.Join(root, "profiles", "test.toml"), "engine='podman'\nworkspace.mode='rw'\n")
	opts.Spec = ""
	opts.Phase = plan.PhaseSetup
	put(t, name, "version=1\ntools.node='22'\nsetup.command=['true']\nsetup.cache_dir='/var/cache/paddock/tools'\nsetup.cache_key='mise.lock'")
	if _, err := resolvePlan(opts); err == nil || !strings.Contains(err.Error(), "overlaps") {
		t.Errorf("conflicting tools mount: %v", err)
	}
}

type toolEngine struct{ calls atomic.Int32 }

func (e *toolEngine) Run(ctx context.Context, p *plan.Plan, _ engine.Options) (int, error) {
	e.calls.Add(1)
	if len(p.Mounts) != 1 || p.Mounts[0].ReadOnly || len(p.Env) > 0 || p.Phase != plan.PhaseSetup || !slices.Equal(p.Network.Hosts, []string{"setup.test"}) {
		return 1, fmt.Errorf("unexpected install plan: %+v", p)
	}
	cmd := exec.CommandContext(ctx, p.Argv[0], p.Argv[1:]...)
	cmd.Dir = p.Workdir
	b, err := cmd.CombinedOutput()
	if err != nil {
		return 1, fmt.Errorf("%w: %s", err, b)
	}
	return 0, nil
}

func TestToolCache(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "cache space", "key")
	put(t, filepath.Join(dir, "mise"), `#!/bin/sh
set -eu
test "$1" = -C && test "$2" = "$MISE_TRUSTED_CONFIG_PATHS" || exit 2
case "$3" in
install)
 test "$4" = --locked
 test "$(cat "$2/mise.toml")" = tool
 test "$(cat "$2/mise.lock")" = lock
 mkdir -p "$MISE_DATA_DIR/bin"
 echo yes > "$MISE_DATA_DIR/tool"
 ln -s ../tool "$MISE_DATA_DIR/bin/tool"
 ln "$MISE_DATA_DIR/tool" "$MISE_DATA_DIR/bin/hard";;
bin-paths) echo "$MISE_DATA_DIR/bin";;
*) exit 3;;
esac`)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	makePlan := func() *plan.Plan {
		return &plan.Plan{Engine: "bwrap", Workdir: dir, Argv: []string{"true"},
			Network: plan.Network{Policy: "allowlist", Hosts: []string{"run.test"}}, Env: []plan.EnvVar{{Name: "PRIVATE"}},
			Tools: &plan.ToolsPlan{CacheHost: root, CacheGuest: root, MiseTOML: []byte("tool"), MiseLock: []byte("lock"),
				Network: plan.Network{Policy: "allowlist", Hosts: []string{"setup.test"}}}}
	}
	e := new(toolEngine)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			p := makePlan()
			if err := EnsureTools(t.Context(), e, p, io.Discard); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if e.calls.Load() != 1 {
		t.Fatalf("install count: %d", e.calls.Load())
	}
	if _, err := os.Stat(filepath.Join(root, ".complete")); err != nil {
		t.Fatal(err)
	}
	p := makePlan()
	p.Tools.Network.Policy = "none"
	if err := EnsureTools(t.Context(), e, p, io.Discard); err != nil || e.calls.Load() != 1 {
		t.Fatalf("warm cache: %v", err)
	}
	if len(p.Mounts) != 1 || !p.Mounts[0].ReadOnly || p.Mounts[0].Guest != root {
		t.Fatal(p.Mounts)
	}
	for _, name := range []string{"tool", "hard"} {
		if b, err := os.ReadFile(filepath.Join(p.Mounts[0].Host, "bin", name)); err != nil || string(b) != "yes\n" {
			t.Errorf("%s: %s %v", name, b, err)
		}
	}
	cfg, err := runstage.BuildInitConfig(p, runstage.InitInput{User: initcfg.User{Name: "user", UID: 501, GID: 20, Home: "/home/user"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, base := range []string{"", "/host"} {
		var inherited []string
		if base != "" {
			inherited = []string{"PATH=" + base}
		} else {
			base = initcfg.DefaultPath
		}
		env, err := initcfg.AgentEnv(inherited, cfg.User, nil, nil, cfg.ExtraPath...)
		if err != nil || !slices.Contains(env, "PATH="+root+"/bin:"+base) {
			t.Fatalf("%v %v", env, err)
		}
	}
}

func TestToolCacheFailures(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tools")
	p := &plan.Plan{Network: plan.Network{Policy: "host"}, Tools: &plan.ToolsPlan{CacheHost: root, CacheGuest: "/tools"}}
	for _, tc := range []struct {
		policy string
		code   int
		want   string
	}{
		{"none", 0, "setup network"}, {"host", 4, "exited 4"}, {"host", 0, "bin-paths.txt"},
	} {
		p.Tools.Network.Policy = tc.policy
		p.Network.Policy = tc.policy
		err := EnsureTools(t.Context(), exitStub{code: tc.code}, p, io.Discard)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: %v", tc, err)
		}
		if _, err := os.Stat(filepath.Join(root, ".complete")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("failed install published: %v", err)
		}
	}
	put(t, filepath.Join(root, ".complete"), "")
	p.Network.Policy = "none"
	p.Tools.Network.Policy = "none"
	for _, bad := range []string{"", "../escape", "/outside", "bin:/outside"} {
		put(t, filepath.Join(root, "bin-paths.txt"), bad)
		if err := EnsureTools(t.Context(), exitStub{}, p, io.Discard); err == nil {
			t.Errorf("accepted bin path %q", bad)
		}
	}
}

// TestAgentAndProjectToolCaches pins the split: one plan carrying both an
// operator agent toolchain and a project toolchain installs each into its own
// cache, mounts each read-only at its own guest path, and warms independently.
func TestAgentAndProjectToolCaches(t *testing.T) {
	dir := t.TempDir()
	put(t, filepath.Join(dir, "mise"), `#!/bin/sh
set -eu
case "$3" in
install)
 mkdir -p "$MISE_DATA_DIR/bin"
 name=$(sed -n 's/^name = "\(.*\)"/\1/p' "$MISE_TRUSTED_CONFIG_PATHS/mise.toml")
 printf '%s\n' "$name" > "$MISE_DATA_DIR/installed"
 ln -sf "$MISE_DATA_DIR/installed" "$MISE_DATA_DIR/bin/$name";;
bin-paths) echo "$MISE_DATA_DIR/bin";;
*) exit 3;;
esac`)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	agentRoot := filepath.Join(dir, "agent-tools", "linux-arm64", "a")
	projectRoot := filepath.Join(dir, "tools", "linux-arm64", "p")
	makePlan := func() *plan.Plan {
		return &plan.Plan{Engine: "bwrap", Workdir: dir, Argv: []string{"true"},
			Network:    plan.Network{Policy: "allowlist", Hosts: []string{"run.test"}},
			AgentTools: &plan.ToolsPlan{Hash: "a", Target: "linux-arm64", CacheHost: agentRoot, CacheGuest: agentRoot, MiseTOML: []byte("name = \"poo\"\n"), Network: plan.Network{Policy: "allowlist", Hosts: []string{"setup.test"}}},
			Tools:      &plan.ToolsPlan{Hash: "p", Target: "linux-arm64", CacheHost: projectRoot, CacheGuest: projectRoot, MiseTOML: []byte("name = \"node\"\n"), Network: plan.Network{Policy: "allowlist", Hosts: []string{"setup.test"}}}}
	}
	e := new(toolEngine)
	p := makePlan()
	if err := EnsureTools(t.Context(), e, p, io.Discard); err != nil {
		t.Fatal(err)
	}
	if e.calls.Load() != 2 {
		t.Fatalf("install count = %d, want 2", e.calls.Load())
	}
	if len(p.AgentTools.BinPaths) != 1 || p.AgentTools.BinPaths[0] != agentRoot+"/bin" {
		t.Errorf("agent bin paths = %v", p.AgentTools.BinPaths)
	}
	if len(p.Tools.BinPaths) != 1 || p.Tools.BinPaths[0] != projectRoot+"/bin" {
		t.Errorf("project bin paths = %v", p.Tools.BinPaths)
	}
	mounted := map[string]bool{}
	for _, m := range p.Mounts {
		if !m.ReadOnly {
			t.Errorf("mount %+v is writable", m)
		}
		mounted[m.Guest] = true
	}
	if !mounted[agentRoot] || !mounted[projectRoot] {
		t.Fatalf("mounts = %+v", p.Mounts)
	}
	cfg, err := runstage.BuildInitConfig(p, runstage.InitInput{User: initcfg.User{Name: "user", UID: 501, GID: 20, Home: "/home/user"}})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfg.ExtraPath, []string{agentRoot + "/bin", projectRoot + "/bin"}) {
		t.Fatalf("extra path = %v", cfg.ExtraPath)
	}
	// Each cache holds only the tool its own mise document named.
	for root, name := range map[string]string{agentRoot: "poo", projectRoot: "node"} {
		got, err := os.ReadFile(filepath.Join(root, "data", "installed"))
		if err != nil || string(got) != name+"\n" {
			t.Errorf("%s installed %q, %v; want %q", root, got, err, name)
		}
	}

	// A warm agent cache with a cold project cache installs only the project
	// toolchain, and the reverse holds too.
	if err := os.RemoveAll(projectRoot); err != nil {
		t.Fatal(err)
	}
	q := makePlan()
	if err := EnsureTools(t.Context(), e, q, io.Discard); err != nil {
		t.Fatal(err)
	}
	if e.calls.Load() != 3 {
		t.Fatalf("warm agent cache reinstalled: %d installs", e.calls.Load())
	}
	if len(q.AgentTools.BinPaths) != 1 || len(q.Tools.BinPaths) != 1 {
		t.Fatalf("warm/cold bins: %v %v", q.AgentTools.BinPaths, q.Tools.BinPaths)
	}
}

// binEngine answers a tool install by writing the bin-paths file the installer
// would have produced, so launchEngine's wiring can be observed without mise.
type binEngine struct{ installs atomic.Int32 }

func (e *binEngine) Run(_ context.Context, p *plan.Plan, _ engine.Options) (int, error) {
	if p.Phase != plan.PhaseSetup || len(p.Mounts) != 1 {
		return 1, fmt.Errorf("not an install plan: %+v", p)
	}
	e.installs.Add(1)
	return 0, os.WriteFile(filepath.Join(p.Mounts[0].Host, "bin-paths.txt"), []byte("bin\n"), 0o600)
}

// TestLaunchEngineInstallsAgentTools covers the plan that carries only the
// operator's botfiles toolchain: launchEngine still installs it, mounts it
// read-only, and puts its bin path on PATH.
func TestLaunchEngineInstallsAgentTools(t *testing.T) {
	root := filepath.Join(t.TempDir(), "agent-tools", "linux-arm64", "k")
	p := &plan.Plan{
		Profile: "dev", Engine: "bwrap", Workspace: t.TempDir(), Workdir: t.TempDir(), Argv: []string{"poo"},
		Network:    plan.Network{Policy: "host"},
		AgentTools: &plan.ToolsPlan{Hash: "k", Target: "linux-arm64", CacheHost: root, CacheGuest: root, MiseTOML: []byte("[tools]\npoo = \"1\"\n"), Network: plan.Network{Policy: "host"}},
	}
	orig := newEngine
	t.Cleanup(func() { newEngine = orig })
	e := new(binEngine)
	newEngine = func(string) (engine.Engine, error) { return e, nil }
	if _, err := launchEngine(t.Context(), p, io.Discard); err != nil {
		t.Fatal(err)
	}
	if e.installs.Load() != 1 {
		t.Fatalf("install count = %d, want 1", e.installs.Load())
	}
	if !slices.Equal(p.AgentTools.BinPaths, []string{root + "/bin"}) {
		t.Fatalf("agent bin paths = %v", p.AgentTools.BinPaths)
	}
	if len(p.Mounts) != 1 || !p.Mounts[0].ReadOnly || p.Mounts[0].Guest != root {
		t.Fatalf("mounts = %+v", p.Mounts)
	}
	cfg, err := runstage.BuildInitConfig(p, runstage.InitInput{User: initcfg.User{Name: "user", UID: 501, GID: 20, Home: "/home/user"}})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfg.ExtraPath, []string{root + "/bin"}) {
		t.Fatalf("extra path = %v", cfg.ExtraPath)
	}
}
