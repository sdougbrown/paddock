package ssh

import (
	"bytes"
	"context"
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
	// Like OpenSSH, execute the final argument in the login shell.
	if err := os.WriteFile(bin, []byte(`#!/bin/sh
while [ "$1" != -- ]; do shift; done
[ "$2" = builder ] || exit 255
case "$3" in *'mkdir _sync'*) echo sync >> "$0.log";; esac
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
	if err != nil || len(entries) != 0 {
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
	reject(q, "workspace")
	q = p
	q.Mounts = []plan.Mount{{Host: p.Workspace, Guest: p.Workspace}}
	reject(q, "writable")
	q = p
	r := *p.Remote
	r.Host = "other"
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
	if read(t, e.SSHBin+".log") != "sync\n" {
		t.Fatal("idle instance not reused")
	}
	store := instance.Store{StateRoot: e.StateRoot}
	if err := store.Stop("team", func(m instance.Meta, _ []int) error { return e.stop(m) }); err != nil {
		t.Fatal(err)
	}
	empty(t, p.Remote.WorkdirRoot)
}
func TestRunGuards(t *testing.T) {
	e, p := fixture(t)
	e.SSHBin = filepath.Join(t.TempDir(), "missing")
	for _, tc := range []struct {
		change func(*plan.Plan)
		want   string
	}{{func(p *plan.Plan) { p.Engine = "docker" }, "ssh plan"}, {func(p *plan.Plan) { p.Remote = nil }, "[remote]"}, {func(p *plan.Plan) { p.Network.Policy = "none" }, "network.policy"}, {func(p *plan.Plan) { p.Limits.CPUs = 1 }, "limits"}, {func(p *plan.Plan) { p.Instance = &plan.InstancePlan{Key: "team"}; p.Mounts = []plan.Mount{{}} }, "allow_shared_write"}} {
		q := p
		tc.change(&q)
		if _, err := e.Run(t.Context(), &q, engine.Options{}); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatal(tc.want, err)
		}
	}
	if _, err := e.Run(t.Context(), &p, engine.Options{Verify: true}); err == nil || !strings.Contains(err.Error(), "verify") {
		t.Fatal(err)
	}
}
