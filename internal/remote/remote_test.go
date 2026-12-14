package remote

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sdougbrown/paddock/internal/plan"
	"github.com/sdougbrown/paddock/internal/runstage"
)

type local struct{}

func (local) Target() string { return "local" }
func (local) Run(ctx context.Context, c Command) (int, error) {
	if strings.Contains(c.Script+strings.Join(c.Args, " "), "secret=42") {
		return 1, errors.New("secret in argv")
	}
	cmd := exec.CommandContext(ctx, "sh", append([]string{"-c", c.Script, "paddock"}, c.Args...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = c.Stdin, c.Stdout, os.Stderr
	return runstage.ExitCode(cmd.Run())
}
func write(t *testing.T, file, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(s), 0600); err != nil {
		t.Fatal(err)
	}
}
func check(t *testing.T, file, want string) {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil || string(b) != want {
		t.Fatalf("%s=%q: %v", file, b, err)
	}
}
func TestGitSyncAndExport(t *testing.T) {
	ws := t.TempDir()
	base := t.TempDir() + "/remote"
	ctx := t.Context()
	tr := local{}
	run := func(args ...string) {
		t.Helper()
		if _, err := git(ctx, ws, args...); err != nil {
			t.Fatal(args, err)
		}
	}
	run("init", "-q")
	write(t, ws+"/a", "old")
	write(t, ws+"/b", "old")
	write(t, ws+"/.gitignore", "ignored/\n")
	run("add", ".")
	run("-c", "user.name=T", "-c", "user.email=t@test", "commit", "-qm", "initial")
	write(t, ws+"/a", "staged")
	run("add", "a")
	write(t, ws+"/b", "dirty\x00")
	write(t, ws+"/out/file", "new")
	write(t, ws+"/ignored/file", "ignore")
	s, err := SyncCheckout(ctx, tr, ws, base, true)
	if err != nil || !s.Git {
		t.Fatal(s, err)
	}
	remote := base + "/ws"
	check(t, remote+"/a", "staged")
	check(t, remote+"/b", "dirty\x00")
	check(t, remote+"/out/file", "new")
	if _, err = os.Stat(remote + "/ignored"); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	write(t, ws+"/ignored/file", "other")
	s2, err := ComputeSnapshot(ws)
	if err != nil || s2.Info.Digest != s.Digest {
		t.Fatal("ignored file changed digest", err)
	}
	dest := t.TempDir()
	if err = ExportPatch(ctx, tr, remote, dest+"/sub/patch"); err != nil {
		t.Fatal(err)
	}
	patch, err := os.ReadFile(dest + "/sub/patch")
	if err != nil || !bytes.Contains(patch, []byte("+staged")) {
		t.Fatal(err, string(patch))
	}
	if err = ExportPath(ctx, tr, remote, "out", dest); err != nil {
		t.Fatal(err)
	}
	check(t, dest+"/out/file", "new")
	if err = os.Symlink("../../escape", remote+"/bad"); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"bad", ".", "../file", "/abs", "x/../out"} {
		if ExportPath(ctx, tr, remote, rel, dest) == nil {
			t.Errorf("exported %s", rel)
		}
	}
}
func TestExportBranch(t *testing.T) {
	ctx := t.Context()
	ws, base := t.TempDir(), t.TempDir()+"/remote"
	run := func(dir string, args ...string) string {
		t.Helper()
		b, err := git(ctx, dir, args...)
		if err != nil {
			t.Fatal(args, err)
		}
		return string(b)
	}
	commit := func(dir, msg string) {
		run(dir, "-c", "user.name=T", "-c", "user.email=t@test", "commit", "--allow-empty", "-qm", msg)
	}
	run(ws, "init", "-q")
	commit(ws, "base")
	run(ws, "branch", "existing")
	write(t, ws+"/tracked", "staged")
	run(ws, "add", "tracked")
	write(t, ws+"/tracked", "dirty")
	s, err := SyncCheckout(ctx, local{}, ws, base, true)
	if err != nil {
		t.Fatal(err)
	}
	remote := base + "/ws"
	export := func(name string) error { return ExportBranch(ctx, local{}, remote, ws, s.HeadSHA, name) }
	if err = export("result"); err == nil || !strings.Contains(err.Error(), "no new commits") {
		t.Fatal(err)
	}
	commit(remote, "first")
	commit(remote, "second")
	for _, name := range []string{"", "-bad", "existing"} {
		if err = export(name); err == nil {
			t.Fatal("accepted", name)
		}
	}
	if err = export("review/work"); err != nil {
		t.Fatal(err)
	}
	if run(ws, "rev-parse", "review/work") != run(remote, "rev-parse", "HEAD") || run(ws, "rev-parse", "existing") != s.HeadSHA+"\n" || run(ws, "rev-parse", "HEAD") != s.HeadSHA+"\n" || run(ws, "show", ":tracked") != "staged" {
		t.Fatal("unexpected local refs or index")
	}
	check(t, ws+"/tracked", "dirty")
}
func TestReadOnlyWorker(t *testing.T) {
	ws, base, bot := t.TempDir(), t.TempDir()+"/base", t.TempDir()
	tr := local{}
	ctx := t.Context()
	write(t, ws+"/sub/file", "contents")
	write(t, bot+"/shared/.bot", "bot")
	s, err := SyncCheckout(ctx, tr, ws, base, false)
	if err != nil || s.Git {
		t.Fatal(s, err)
	}
	defer CleanupRemoteDir(ctx, tr, base)
	info, err := os.Stat(base + "/ws/sub/file")
	if err != nil || info.Mode()&0222 != 0 {
		t.Fatal(info, err)
	}
	p := &plan.Plan{Workspace: ws, Workdir: ws + "/sub", Network: plan.Network{Policy: "host"}, Botfiles: &plan.BotfilesPlan{Source: bot}, Env: []plan.EnvVar{{Name: "TOKEN", Source: plan.SourceEnv, Ref: "KEY"}}, Argv: []string{"sh", "-ec", `test ! -e "$HOME/../secrets.env"; cat file "$HOME/.bot"; printf %s "$TOKEN"`}}
	var out bytes.Buffer
	o := WorkerOptions{Stdout: &out, Getenv: func(k string) string {
		if k == "KEY" {
			return "secret=42 $()"
		}
		return ""
	}}
	code, err := RunWorker(ctx, tr, p, base, "one", o)
	if err != nil || code != 0 || out.String() != "contentsbotsecret=42 $()" {
		t.Fatal(code, err, out.String())
	}
	if _, err = os.Stat(base + "/workers/one"); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	p.Argv = []string{"sh", "-c", "trap '' TERM; echo ready; exec sleep 60"}
	o.Stdout = onReady(cancel)
	o.CancelGrace = 50 * time.Millisecond
	o.StopGrace = time.Second
	if _, err = RunWorker(cancelCtx, tr, p, base, "two", o); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	// SIGINT keeps its own signal name instead of collapsing into SIGTERM.
	sigs := make(chan os.Signal, 1)
	o.Signals = sigs
	p.Argv = []string{"sh", "-c", "trap 'exit 130' INT; trap 'exit 143' TERM; echo ready; while true; do sleep .05; done"}
	o.Stdout = onReady(func() {
		select {
		case sigs <- syscall.SIGINT:
		default:
		}
	})
	if code, err := RunWorker(ctx, tr, p, base, "three", o); err != nil || code != 130 {
		t.Fatalf("SIGINT worker = code %d err %v; want 130 nil", code, err)
	}
}

func TestRemoteWorkerBotfilesExpandHomeUsesRemoteHome(t *testing.T) {
	ctx := t.Context()
	tr := local{}
	ws := t.TempDir()
	bot := t.TempDir()
	base := filepath.Join(t.TempDir(), "remote")
	write(t, ws+"/file", "ok")
	write(t, bot+"/botfiles.toml", "version = 1\n\n[[shared.compose]]\ndest = \".config/app.json\"\nsources = [\"app.json\"]\nexpand_home = true\n")
	write(t, bot+"/app.json", `{"prompt": "{HOME}/.agents/AGENTS.md"}`)
	if _, err := SyncCheckout(ctx, tr, ws, base, false); err != nil {
		t.Fatal(err)
	}
	defer CleanupRemoteDir(ctx, tr, base)
	p := &plan.Plan{
		Workspace: ws, Workdir: ws,
		Network:  plan.Network{Policy: "host"},
		Botfiles: &plan.BotfilesPlan{Source: bot, Manifest: true},
		Argv:     []string{"sh", "-ec", `cat "$HOME/.config/app.json"`},
	}
	var out bytes.Buffer
	code, err := RunWorker(ctx, tr, p, base, "w1", WorkerOptions{Stdout: &out})
	if err != nil || code != 0 {
		t.Fatalf("RunWorker = code %d err %v", code, err)
	}
	wantHome := base + "/workers/w1/home/.agents/AGENTS.md"
	if !strings.Contains(out.String(), wantHome) || strings.Contains(out.String(), "paddock-home-") {
		t.Fatalf("remote app.json = %s, want %q without local staging temp dir", out.String(), wantHome)
	}
}

type onReady func()

func (f onReady) Write(b []byte) (int, error) { f(); return len(b), nil }
