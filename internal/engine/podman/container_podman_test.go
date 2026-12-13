package podman

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/sdougbrown/paddock/internal/engine"
	"github.com/sdougbrown/paddock/internal/plan"
)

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
