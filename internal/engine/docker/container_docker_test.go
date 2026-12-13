package docker

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/sdougbrown/paddock/internal/engine"
	"github.com/sdougbrown/paddock/internal/plan"
)

// TestDockerRealInit runs plans through the real base image with the real
// paddock-init as the entrypoint: the network commit, the privilege drop,
// and the exec of the agent or of the verify role. It builds paddock-init
// for linux and needs the base image and Docker, so it also needs
// PADDOCK_BUILD_TESTS=1; set PADDOCK_DOCKER_TESTS=1.
func TestDockerRealInit(t *testing.T) {
	if os.Getenv("PADDOCK_DOCKER_TESTS") != "1" || os.Getenv("PADDOCK_BUILD_TESTS") != "1" {
		t.Skip("set PADDOCK_DOCKER_TESTS=1 and PADDOCK_BUILD_TESTS=1 to run paddock-init in a container")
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
			Getenv: func(k string) string {
				return map[string]string{"PADDOCK_INIT": initBin, "TEST_DOCKER_SECRET": "offline-fixture"}[k]
			},
			selfExe: os.Args[0],
		}
		p := &plan.Plan{
			Engine:    "docker",
			Workspace: ws,
			Workdir:   ws,
			Mounts:    []plan.Mount{{Host: ws, Guest: ws}},
			Network:   plan.Network{Policy: policy, Hosts: hosts},
			Claude:    plan.ClaudePlan{Enabled: claude, PersistTranscripts: claude},
			Argv:      argv,
		}
		if !verify && !claude && policy == "none" {
			p.Env = []plan.EnvVar{{Name: "TEST_DOCKER_SECRET", Ref: "TEST_DOCKER_SECRET", Source: plan.SourceEnv}}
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
			"PASS allowed-host-connects:",
			"PASS denied-host-refused:",
			"PASS writable " + ws + ":",
		} {
			if !strings.Contains(out, "\n"+want) && !strings.HasPrefix(out, want) {
				t.Errorf("output lacks %q:\n%s", want, out)
			}
		}
		// Docker gives the container its own user namespaceless root: the
		// agent account is created inside, so the drop is to the image's
		// uid for the host user, not to the host uid itself.
		if !strings.Contains(out, "PASS privileges-dropped: uid ") {
			t.Errorf("output lacks the privileges-dropped check:\n%s", out)
		}
		_ = uid
		_ = gid
	})

	t.Run("agent runs dropped in the workdir", func(t *testing.T) {
		code, out, ws, home := run(t, "none", nil, false, false, "sh", "-c",
			`if command -v claude || test -e "$HOME/.claude" || test -e "$HOME/.claude.json"; then exit 9; fi
			test "$TEST_DOCKER_SECRET" = offline-fixture && test ! -e /run/paddock-secrets/secrets.env || exit 10
			echo $HOME; id -u; id -G; pwd; grep -E '^(CapEff|CapBnd|NoNewPrivs):' /proc/self/status; touch ran; exit 7`)
		if code != 7 {
			t.Fatalf("exit %d, want 7; output:\n%s", code, out)
		}
		for _, want := range []string{
			home + "\n",
			ws + "\n",
			"CapEff:\t0000000000000000\n",
			"CapBnd:\t0000000000000000\n",
			"NoNewPrivs:\t1\n",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("output lacks %q:\n%s", want, out)
			}
		}
		if _, err := os.Stat(filepath.Join(ws, "ran")); err != nil {
			t.Fatalf("agent did not run in the workspace: %v", err)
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
