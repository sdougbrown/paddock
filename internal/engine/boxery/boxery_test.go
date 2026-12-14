package boxery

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
	bin := t.TempDir() + "/boxery"
	t.Setenv("PATH", filepath.Dir(bin)+":"+os.Getenv("PATH"))
	if err := os.WriteFile(bin, []byte(`#!/bin/sh
set -e
[ "$1" = --host ] && [ "$2" = pool ] || exit 2
shift 2
if [ "$1" = lease ]; then echo "$2" >> "$0.log"; fi
case "$*" in
 'lease acquire --ttl 120 --wait 3')
 [ ! -f "$0.busy" ] || exit 4
 mkdir "$0.vm"
 echo 'vm1 lease1';;
 'lease renew vm1 --ttl 120') touch "$0.vm/renewed";;
 'lease release vm1') chmod -R u+w "$0.vm"; rm -rf "$0.vm";;
 'ssh vm1 '*)
 test -d "$0.vm"
 case "$3" in *'mkdir _sync'*) echo sync >> "$0.log";; esac
 exec sh -c "$3";;
 *) exit 2;;
esac
`), 0700); err != nil {
		t.Fatal(err)
	}
	ws := t.TempDir()
	bot := t.TempDir()
	if err := os.Mkdir(bot+"/shared", 0700); err != nil {
		t.Fatal(err)
	}
	put(t, bot+"/shared/.bot", "ok")
	p := plan.Plan{Engine: "boxery", Workspace: ws, Workdir: ws, Boxery: &plan.BoxeryPlan{Host: "pool", TTLSeconds: 120, WaitSeconds: 3, WorkdirRoot: bin + ".vm"}, Mounts: []plan.Mount{{Host: ws, Guest: ws, ReadOnly: true}}, Botfiles: &plan.BotfilesPlan{Source: bot}, Argv: []string{"true"}}
	put(t, ws+"/file", "initial")
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=test", "-c", "user.email=t@example.org", "commit", "-qm", "initial"}} {
		if err := exec.Command("git", append([]string{"-C", ws}, args...)...).Run(); err != nil {
			t.Fatal(err)
		}
	}
	put(t, ws+"/file", "dirty")
	return Engine{Bin: bin, StateRoot: t.TempDir(), ReaperExe: "/usr/bin/true", cancelGrace: time.Second, stopGrace: time.Second}, p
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
func released(t *testing.T, bin string) {
	t.Helper()
	log := read(t, bin+".log")
	if strings.Count(log, "acquire") != 1 || strings.Count(log, "release") != 1 || !strings.HasSuffix(log, "release\n") {
		t.Fatal(log)
	}
	if _, err := os.Stat(bin + ".vm"); !os.IsNotExist(err) {
		t.Fatal("VM not reset", err)
	}
}
func TestBoxeryNoFreeVM(t *testing.T) {
	e, p := fixture(t)
	put(t, e.Bin+".busy", "")
	if _, err := e.Run(t.Context(), &p, engine.Options{}); err == nil || !strings.Contains(err.Error(), "no free boxery VM") {
		t.Fatal(err)
	}
}
func TestBoxeryExportBranchBeforeRelease(t *testing.T) {
	e, p := fixture(t)
	p.Mounts[0].ReadOnly = false
	p.Boxery.ExportBranch = "review/boxery"
	p.Argv = []string{"git", "-c", "user.name=T", "-c", "user.email=t@test", "commit", "-qam", "result"}
	if code, err := e.Run(t.Context(), &p, engine.Options{}); err != nil || code != 0 {
		t.Fatal(code, err)
	}
	released(t, e.Bin)
	if b, err := exec.Command("git", "-C", p.Workspace, "log", "-1", "--format=%s", "review/boxery").Output(); err != nil || string(b) != "result\n" {
		t.Fatal(string(b), err)
	}
}
func TestBoxeryFreshAndExport(t *testing.T) {
	e, p := fixture(t)
	e.renewInterval = 10 * time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	p.Mounts[0].ReadOnly = false
	p.Argv = []string{"sh", "-ec", `while ! test -f "$2/renewed"; do sleep 0.05; done; test "$(cat file)" = dirty; echo edited > file; mkdir out; printf %s "$1" > out/report`, "test", `a'b; $HOME`, p.Boxery.WorkdirRoot}
	dest := t.TempDir()
	p.Boxery.ExportPatch = dest + "/patch"
	p.Boxery.Exports = []plan.ExportSpec{{RemoteRel: "out", LocalPath: dest}}
	if code, err := e.Run(ctx, &p, engine.Options{}); code != 0 || err != nil {
		t.Fatal(code, err)
	}
	if !strings.Contains(read(t, dest+"/patch"), "+edited") || read(t, dest+"/out/report") != p.Argv[4] || read(t, p.Workspace+"/file") != "dirty" {
		t.Fatal("wrong export or local mutation")
	}
	if !strings.Contains(read(t, e.Bin+".log"), "renew\n") {
		t.Fatal("no renewal")
	}
	released(t, e.Bin)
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
func TestBoxerySharedInstance(t *testing.T) {
	e, p := fixture(t)
	p.Instance = &plan.InstancePlan{Key: "team", AllowSharedWrite: true}
	ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
	defer stop()
	var cancels [4]context.CancelFunc
	var results [4]chan error
	homes := map[string]bool{}
	var ready [4]chan string
	for i := range 4 {
		worker, cancel := context.WithCancel(ctx)
		cancels[i] = cancel
		ready[i] = make(chan string, 1)
		results[i] = make(chan error, 1)
		go func() {
			eng := e
			eng.Stdout = &lines{ready: ready[i]}
			q := p
			q.Argv = []string{"sh", "-ec", `test "$(cat "$HOME/.bot")" = ok; echo "$HOME"; exec sleep 120`}
			code, err := eng.Run(worker, &q, engine.Options{})
			if err == nil {
				err = fmt.Errorf("unexpected exit %d", code)
			}
			results[i] <- err
		}()
	}
	for i := range 4 {
		select {
		case home := <-ready[i]:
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
	r := *p.Boxery
	r.Host = "other"
	q.Boxery = &r
	reject(q, "boxery")
	put(t, p.Workspace+"/file", "changed")
	reject(p, "snapshot changed")
	if read(t, e.Bin+".log") != "acquire\nsync\n" {
		t.Fatal("resynced active workspace")
	}
	for i := 1; i < 4; i++ {
		cancelWorker(i)
	}
	released(t, e.Bin)
}
func TestBoxeryIdleReuse(t *testing.T) {
	e, p := fixture(t)
	p.Instance = &plan.InstancePlan{Key: "team", IdleTTL: "5m"}
	for range 2 {
		if code, err := e.Run(t.Context(), &p, engine.Options{}); code != 0 || err != nil {
			t.Fatal(code, err)
		}
	}
	if read(t, e.Bin+".log") != "acquire\nsync\n" {
		t.Fatal("idle instance not reused")
	}
	store := instance.Store{StateRoot: e.StateRoot}
	if err := store.Stop("team", func(m instance.Meta, _ []int) error { return StopBoxeryInstance(m) }); err != nil {
		t.Fatal(err)
	}
	released(t, e.Bin)
}
func TestBoxerySSHTransportFailure255(t *testing.T) {
	e, p := fixture(t)
	dest := t.TempDir()
	p.Boxery.ExportPatch = dest + "/patch"
	p.Argv = []string{"sh", "-c", "exit 255"}
	code, err := e.Run(t.Context(), &p, engine.Options{})
	if code != 255 || err == nil || !strings.Contains(err.Error(), "255") {
		t.Fatalf("want transport error on exit 255, got code=%d err=%v", code, err)
	}
	if _, statErr := os.Stat(p.Boxery.ExportPatch); !os.IsNotExist(statErr) {
		t.Fatalf("export ran after transport failure 255: %v", statErr)
	}
}
