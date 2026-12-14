package ssh

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/paddock/internal/engine"
	"github.com/sdougbrown/paddock/internal/instance"
	"github.com/sdougbrown/paddock/internal/plan"
)

func fixture(t *testing.T) (Engine, plan.Plan) {
	t.Helper()
	bin := t.TempDir() + "/ssh"
	for _, name := range []string{"docker", "podman"} {
		file := filepath.Join(filepath.Dir(bin), name)
		if err := os.WriteFile(file, []byte(fakeRuntime), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, tool := range []string{"sh", "mkdir", "uname"} {
		full, err := exec.LookPath(tool)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(full, filepath.Join(filepath.Dir(bin), tool)); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range map[string]string{"id": "echo 1000", "stat": "echo 1000:700"} {
		if err := os.WriteFile(filepath.Join(filepath.Dir(bin), name), []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	put(t, bin+".init", "linux-init")
	t.Setenv("PADDOCK_INIT", bin+".init")
	// Like OpenSSH, execute the final argument in the login shell.
	if err := os.WriteFile(bin, []byte(`#!/bin/sh
while [ "$1" != -- ]; do shift; done
[ "$2" = builder ] || exit 255
export FAKE=$0 PATH="${0%/*}:$PATH"
echo "$3" >> "$0.commands"
case "$3" in *'mkdir _sync'*) echo sync >> "$0.log";; esac
case "$3" in *'uname -m;'*) PATH="${0%/*}";; esac
exec sh -c "$3"
`), 0700); err != nil {
		t.Fatal(err)
	}
	ws := t.TempDir()
	bot := t.TempDir()
	if err := os.Mkdir(bot+"/shared", 0700); err != nil {
		t.Fatal(err)
	}
	put(t, bot+"/shared/.bot", "ok")
	p := plan.Plan{Engine: "ssh", Workspace: ws, Workdir: ws, Remote: &plan.RemotePlan{Host: "builder", WorkdirRoot: t.TempDir() + "/root's"}, Mounts: []plan.Mount{{Host: ws, Guest: ws, ReadOnly: true}}, Botfiles: &plan.BotfilesPlan{Source: bot}, Argv: []string{"true"}}
	put(t, ws+"/file", "initial")
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=test", "-c", "user.email=t@example.org", "commit", "-qm", "initial"}} {
		if err := exec.Command("git", append([]string{"-C", ws}, args...)...).Run(); err != nil {
			t.Fatal(err)
		}
	}
	put(t, ws+"/file", "dirty")
	return Engine{SSHBin: bin, StateRoot: t.TempDir(), ReaperExe: "/usr/bin/true", cancelGrace: time.Second, stopGrace: time.Second}, p
}
func put(t *testing.T, file, value string) {
	t.Helper()
	if err := os.WriteFile(file, []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
}
func read(t *testing.T, file string) string {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
func empty(t *testing.T, root string) {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 || entries[0].Name() != "bin" {
		t.Fatal(entries, err)
	}
}
func TestFresh(t *testing.T) {
	e, p := fixture(t)
	p.Mounts[0].ReadOnly = false
	p.Argv = []string{"sh", "-ec", `test "$(cat file)" = dirty; echo edited > file; mkdir out; printf %s "$1" > out/report`, "test", `a'b; $HOME`}
	dest := t.TempDir()
	p.Remote.ExportPatch = dest + "/patch"
	p.Remote.Exports = []plan.ExportSpec{{RemoteRel: "out", LocalPath: dest}}
	if code, err := e.Run(t.Context(), &p, engine.Options{}); code != 0 || err != nil {
		t.Fatal(code, err)
	}
	if !strings.Contains(read(t, dest+"/patch"), "+edited") || read(t, dest+"/out/report") != p.Argv[4] || read(t, p.Workspace+"/file") != "dirty" {
		t.Fatal("wrong export or local mutation")
	}
	empty(t, p.Remote.WorkdirRoot)
}

type lines struct {
	buf   bytes.Buffer
	ready chan string
}

func (l *lines) Write(b []byte) (int, error) {
	l.buf.Write(b)
	if bytes.Contains(l.buf.Bytes(), []byte("\n")) {
		l.ready <- strings.TrimSpace(l.buf.String())
		l.buf.Reset()
	}
	return len(b), nil
}
func TestSharedWorkers(t *testing.T) {
	e, p := fixture(t)
	p.Instance = &plan.InstancePlan{Key: "team", AllowSharedWrite: true}
	ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
	defer stop()
	var cancels [4]context.CancelFunc
	var results [4]chan error
	homes := map[string]bool{}
	for i := range 4 {
		worker, cancel := context.WithCancel(ctx)
		cancels[i] = cancel
		ready := make(chan string, 1)
		results[i] = make(chan error, 1)
		go func() {
			eng := e
			eng.Stdout = &lines{ready: ready}
			q := p
			q.Argv = []string{"sh", "-ec", `test "$(cat "$HOME/.bot")" = ok; echo "$HOME"; exec sleep 120`}
			code, err := eng.Run(worker, &q, engine.Options{})
			if err == nil {
				err = fmt.Errorf("unexpected exit %d", code)
			}
			results[i] <- err
		}()
		select {
		case home := <-ready:
			homes[home] = true
		case err := <-results[i]:
			t.Fatal(err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if len(homes) != 4 {
		t.Fatal(homes)
	}
	cancelWorker := func(i int) {
		t.Helper()
		cancels[i]()
		select {
		case err := <-results[i]:
			if !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	cancelWorker(0)
	live, err := (instance.Store{StateRoot: e.StateRoot}).List()
	if err != nil || len(live) != 1 || live[0].ActiveWorkers != 3 {
		t.Fatal(live, err)
	}
	reject := func(q plan.Plan, want string) {
		t.Helper()
		_, err := e.Run(ctx, &q, engine.Options{})
		var conflict *instance.IncompatibleError
		if !errors.As(err, &conflict) || !strings.Contains(err.Error(), want) {
			t.Fatalf("want %s, got %v", want, err)
		}
	}
	q := p
	q.Workspace = t.TempDir()
	q.Mounts = []plan.Mount{{Host: q.Workspace, Guest: q.Workspace, ReadOnly: true}}
	reject(q, "workspace")
	q = p
	q.Mounts = []plan.Mount{{Host: p.Workspace, Guest: p.Workspace}}
	reject(q, "writable")
	q = p
	r := *p.Remote
	r.Port = 2222
	q.Remote = &r
	reject(q, "remote")
	put(t, p.Workspace+"/file", "changed")
	reject(p, "snapshot changed")
	if read(t, e.SSHBin+".log") != "sync\n" {
		t.Fatal("resynced active workspace")
	}
	for i := 1; i < 4; i++ {
		cancelWorker(i)
	}
	empty(t, p.Remote.WorkdirRoot)
}
func TestIdleReuse(t *testing.T) {
	e, p := fixture(t)
	p.Instance = &plan.InstancePlan{Key: "team", IdleTTL: "5m"}
	for range 2 {
		if code, err := e.Run(t.Context(), &p, engine.Options{}); code != 0 || err != nil {
			t.Fatal(code, err)
		}
	}
	if log := read(t, e.SSHBin+".runtime"); strings.Count(log, "__hold") != 1 || strings.Count(log, "__exec") != 2 {
		t.Fatal(log)
	}
	if read(t, e.SSHBin+".log") != "sync\n" {
		t.Fatal("idle instance not reused")
	}
	store := instance.Store{StateRoot: e.StateRoot}
	if err := store.Stop("team", func(m instance.Meta, _ []int) error { return e.stop(m) }); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(read(t, e.SSHBin+".runtime"), "rm -f") {
		t.Fatal("holder not removed")
	}
	empty(t, p.Remote.WorkdirRoot)
}

// Run real Git and tar through the SSH shim. Replace only the daemon and guest.
const fakeRuntime = `#!/usr/bin/env python3
import json, os, signal, sys, tarfile
from pathlib import Path
base = os.environ['FAKE']
a = [s for s in sys.argv[1:] if s != '--remote=false']
with open(base+'.runtime','a') as log:
    print(Path(sys.argv[0]).name, *a, file=log)
def opt(key): return a[a.index(key)+1]
def state(name): return Path(base+'.'+name)
if a[0]=='build':
    with tarfile.open(fileobj=sys.stdin.buffer, mode='r|') as t:
        assert opt('-f') in t.getnames()
    state(opt('-t').replace('/','_')).touch()
    sys.exit(0)
if a[0]=='image': sys.exit(not state(a[-1].replace('/','_')).exists())
if a[0]=='rm':
    state(a[-1]).unlink(missing_ok=True)
    sys.exit(0)
if a[0]=='kill':
    os.kill(int(state(a[-1]).read_text()), signal.SIGTERM)
    sys.exit(0)
if a[0]=='exec':
    i=a.index('/run/paddock/paddock-init')
    ws,workers=json.loads(state(a[i-1]).read_text())
    d=Path(workers)/a[i+2]
    if a[i+1]=='__signal':
        os.kill(int((d/'pid').read_text()),getattr(signal,'SIG'+a[-1]))
        sys.exit(0)
    assert a[i+1]=='__exec'
    (d/'pid').write_text(str(os.getpid()))
    secrets=d/'secrets.env'
else:
    assert a[0]=='run'
    mounts=dict((a[i+1].split(':')[1],a[i+1].split(':')[0]) for i,v in enumerate(a) if v=='-v')
    ws=opt('-v').split(':')[0]
    if opt('--entrypoint')=='sh':
        assert '--network=none' in a and opt('-v').endswith(':/ws:ro')
        os.execvp('sh',['sh']+[ws if v=='/ws' else v for v in a[a.index('-c'):]])
    assert opt('--entrypoint')=='/run/paddock/paddock-init' and os.access(mounts[opt('--entrypoint')],os.X_OK)
    d=Path(mounts['/run/paddock'])
    secrets=Path(mounts['/run/paddock-secrets'])/'secrets.env'
    if '-d' in a:
        assert a[-1]=='__hold'
        workers=mounts['/run/paddock-workers']
        state(opt('--name')).write_text(json.dumps([ws,workers]))
        (Path(workers)/'.ready').touch()
        sys.exit(0)
    state(opt('--name')).write_text(str(os.getpid()))
cfg=json.loads((d/'init.json').read_text())
assert d.stat().st_mode & 0o777 == 0o700
if cfg.get('secrets'):
    assert secrets.stat().st_mode & 0o777 == 0o600
    for line in secrets.read_text().splitlines():
        k,v=line.split('=',1); os.environ[k]=v
    secrets.unlink()
if cfg['verify']:
    print(cfg['network']['policy']); sys.exit(0)
if cfg['workdir']=='/var/cache/paddock/tools-build':
    assert 'go' in (Path(ws)/'config/mise.toml').read_text()
    (Path(ws)/'bin-paths.txt').write_text('installs/go/bin\n'); sys.exit(0)
if '/var/cache/paddock/tools' in locals().get('mounts',{}):
    assert cfg['extra_path']==['/var/cache/paddock/tools/installs/go/bin']
os.environ['HOME']=str(d/'home-overlay')
os.chdir(ws)
os.execvp(cfg['argv'][0],cfg['argv'])
`

func TestRuntimeCacheAndSecrets(t *testing.T) {
	for _, rt := range []string{"docker", "podman", "none"} {
		t.Run(rt, func(t *testing.T) {
			e, p := fixture(t)
			if rt != "docker" {
				if err := os.Remove(filepath.Join(filepath.Dir(e.SSHBin), "docker")); err != nil {
					t.Fatal(err)
				}
			}
			if rt == "none" {
				if err := os.Remove(filepath.Join(filepath.Dir(e.SSHBin), "podman")); err != nil {
					t.Fatal(err)
				}
				if _, err := e.Run(t.Context(), &p, engine.Options{}); err == nil || !strings.Contains(err.Error(), "docker or podman") {
					t.Fatal(err)
				}
				return
			}
			const secret = "sensitive $value"
			t.Setenv("TEST_KEY", secret)
			p.Env = []plan.EnvVar{{Name: "TOKEN", Source: plan.SourceEnv, Ref: "TEST_KEY"}}
			p.Argv = []string{"sh", "-c", `printf %s "$TOKEN"`}
			p.Limits = plan.Limits{CPUs: 2, Memory: "2G"}
			p.Network.Policy = "none"
			var out, debug bytes.Buffer
			e.Stdout = &out
			e.Stderr = &debug
			e.Debug = true
			for range 2 {
				if code, err := e.Run(t.Context(), &p, engine.Options{}); err != nil || code != 0 {
					t.Fatal(code, err)
				}
			}
			log := read(t, e.SSHBin+".runtime")
			sum := sha256.Sum256([]byte("linux-init"))
			bin := fmt.Sprintf("%s/bin/paddock-init-%x", p.Remote.WorkdirRoot, sum[:16])
			if read(t, bin) != "linux-init" || out.String() != secret+secret || strings.Contains(debug.String(), secret) || strings.Count(debug.String(), "mktemp") != 1 || strings.Count(log, " build ") != 1 {
				t.Fatal("bad cache or secret transport")
			}
			for _, want := range []string{rt + " run --rm", "--cpus 2", "-m 2G", "--network=none", ":" + p.Workspace + ":ro", bin + ":/run/paddock/paddock-init:ro"} {
				if !strings.Contains(log, want) {
					t.Fatal(want, log)
				}
			}
			for _, flag := range []string{"--userns=keep-id", "--user=0:0", "--passwd=false", "--security-opt label=disable"} {
				if strings.Contains(log, flag) != (rt == "podman") {
					t.Fatal(flag, log)
				}
			}
		})
	}
}

func TestSSHVerifyToolsAndExport(t *testing.T) {
	e, p := fixture(t)
	p.Mounts[0].ReadOnly = false
	var out bytes.Buffer
	e.Stdout = &out
	p.Tools = &plan.ToolsPlan{MiseTOML: []byte("[tools]\ngo='1.26'"), CacheGuest: "/var/cache/paddock/tools", Network: plan.Network{Policy: "host"}}
	p.Network = plan.Network{Policy: "allowlist", Hosts: []string{"example.org"}}
	if code, err := e.Run(t.Context(), &p, engine.Options{Verify: true}); err != nil || code != 0 || out.String() != "allowlist\n" {
		t.Fatal(code, err, out.String())
	}
	p.Remote.ExportBranch = "review/ssh"
	p.Argv = []string{"git", "-c", "user.name=T", "-c", "user.email=t@test", "commit", "-qam", "remote"}
	if code, err := e.Run(t.Context(), &p, engine.Options{}); err != nil || code != 0 {
		t.Fatal(code, err)
	}
	if b, err := exec.Command("git", "-C", p.Workspace, "show", "review/ssh:file").Output(); err != nil || string(b) != "dirty" {
		t.Fatal(string(b), err)
	}
	if log := read(t, e.SSHBin+".runtime"); strings.Count(log, "--entrypoint /run/paddock/paddock-init") != 3 || !strings.Contains(log, "/data:/var/cache/paddock/tools:ro") {
		t.Fatal(log)
	}
}

func TestSSHAgentToolsCacheAndPath(t *testing.T) {
	e, p := fixture(t)
	var out bytes.Buffer
	e.Stdout = &out
	p.AgentTools = &plan.ToolsPlan{
		MiseTOML:   []byte("[tools]\ngo = \"1.26\"\n\"github:sdougbrown/poo\" = \"0.27.5\"\n"),
		CacheGuest: "/var/cache/paddock/agent-tools",
		Network:    plan.Network{Policy: "host"},
	}
	p.Argv = []string{"sh", "-c", "true"}
	if code, err := e.Run(t.Context(), &p, engine.Options{}); err != nil || code != 0 {
		t.Fatal(code, err, out.String())
	}
	if log := read(t, e.SSHBin+".runtime"); !strings.Contains(log, "cache/agent-tools/") || !strings.Contains(log, "/data:/var/cache/paddock/agent-tools:ro") {
		t.Fatalf("runtime log missing agent-tools mount:\n%s", log)
	}
}

func TestCancelFresh(t *testing.T) {
	e, p := fixture(t)
	ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
	defer stop()
	p.Argv = []string{"sh", "-c", "echo running; exec sleep 120"}
	ready := make(chan string, 1)
	e.Stdout = &lines{ready: ready}
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	result := make(chan error, 1)
	go func() { _, err := e.Run(child, &p, engine.Options{}); result <- err }()
	select {
	case <-ready:
		cancel()
	case err := <-result:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if log := read(t, e.SSHBin+".runtime"); !strings.Contains(log, "kill --signal TERM") || !strings.Contains(log, "rm -f") {
		t.Fatal(log)
	}
	empty(t, p.Remote.WorkdirRoot)
}

func TestRunGuards(t *testing.T) {
	e, p := fixture(t)
	e.SSHBin = filepath.Join(t.TempDir(), "missing")
	for _, tc := range []struct {
		change func(*plan.Plan)
		want   string
	}{{func(p *plan.Plan) { p.Engine = "docker" }, "ssh plan"}, {func(p *plan.Plan) { p.Remote = nil }, "[remote]"}, {func(p *plan.Plan) { p.Instance = &plan.InstancePlan{Key: "team"}; p.Mounts = []plan.Mount{{}} }, "allow_shared_write"}} {
		q := p
		tc.change(&q)
		if _, err := e.Run(t.Context(), &q, engine.Options{}); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatal(tc.want, err)
		}
	}
	p.Instance = &plan.InstancePlan{Key: "team"}
	if _, err := e.Run(t.Context(), &p, engine.Options{Verify: true}); err == nil || !strings.Contains(err.Error(), "verify") {
		t.Fatal(err)
	}
}
