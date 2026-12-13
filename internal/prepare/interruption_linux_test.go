package prepare

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sdougbrown/paddock/internal/runstage"
	"golang.org/x/sys/unix"
)

// All lifecycle operations use real Podman. The shim only gates the named
// run, its first orphan stop and its final query. The fault case fails only
// that query, after the real removal has already run.
const interruptionPodman = `#!/bin/bash
export HOME="$PODMAN_HOME"
d=$INTERRUPTION_DIR
pod() { "$REAL_PODMAN" "$@"; }
gate() { read -r -t 90 reply <>"$d/$1" || exit 124; }
event() { printf '%s\n' "$*" 1<>"$d/events"; }
[[ -n $d ]] || exec "$REAL_PODMAN" "$@"
args=("$@")
while [[ $1 == --* ]]; do shift; done
case $1 in
run)
    [[ $INTERRUPTION_CASE != late_prep || " $* " != *':/paddock/prep/source:ro'* ]] || exec "$REAL_PODMAN" "${args[@]}"
    while [[ $# -gt 0 && $1 != --name ]]; do shift; done
    [[ $# -ge 2 ]] || exit 2
    printf '%s\n' "$2" > "$d/name"
    event "launch $2 $PPID"
    [[ $INTERRUPTION_CASE == late_prep ]] || exec "$REAL_PODMAN" "${args[@]}"
    gate launch
    [[ $reply == go ]] || exit 125
    pod "${args[@]}"
    status=$?
    event "client-return $status"
    gate launch
    exit "$status"
    ;;
stop)
    if [[ $(<"$d/name") == "$4" && ! -e $d/stopped ]]; then
        : > "$d/stopped"
        if [[ $INTERRUPTION_CASE == late_prep ]]; then
            pod --remote=false container exists "$4"
            exists=$?
            pod "${args[@]}"
            status=$?
            event "early-stop $exists $status"
            gate stop
            exit "$status"
        fi
        event stop
        gate stop
    fi
    ;;
container)
    if [[ $2 == exists && -f $d/name && $(<"$d/name") == "$3" ]]; then
        event query
        gate query
        [[ $reply != fail ]] || exit 125
    fi
    ;;
esac
exec "$REAL_PODMAN" "${args[@]}"
`

func TestProjectPodmanInterruption(t *testing.T) {
	cli, dockerfile, _, bin := projectPodmanFixture(t)
	fd, err := unix.PidfdOpen(os.Getpid(), 0)
	if err != nil {
		t.Fatalf("interruption tests require pidfd_open: %v", err)
	}
	unix.Close(fd)
	for _, mode := range []string{"worker", "late_prep", "query_failure"} {
		t.Run(mode, func(t *testing.T) {
			root, home, ws, barriers := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
			if err := os.Mkdir(filepath.Join(root, "layer"), 0700); err != nil {
				t.Fatal(err)
			}
			put(t, filepath.Join(root, "layer", "Dockerfile"), dockerfile, 0600)
			put(t, filepath.Join(root, "layer", "mise"), string(bin), 0700)
			put(t, filepath.Join(ws, "input"), "reviewed\n", 0600)
			r := fixtureReview(t, root, ws, home, "mise.toml", manifest, `[setup]
inputs=['input']
command=['/bin/sh','-ec','fixture > "$PADDOCK_OUTPUT/result"; cat input >> "$PADDOCK_OUTPUT/result"']
`, "[network]\npolicy='none'\n", "dockerfile='layer/Dockerfile'\n")
			store := Store{Home: home}
			real, err := exec.LookPath("podman")
			if err != nil {
				t.Fatal(err)
			}
			put(t, filepath.Join(barriers, "podman"), interruptionPodman, 0700)
			flags := []string{"--profile", "dev", "--workspace", ws}
			command := func(ctx context.Context, lead []string, tail ...string) *exec.Cmd {
				args := append(append(append([]string{}, lead...), flags...), tail...)
				cmd := exec.CommandContext(ctx, cli, args...)
				cmd.Dir = ws
				cmd.Env = append(os.Environ(), "HOME="+home, "PADDOCK_CONFIG_DIR="+root, "PADDOCK_INIT="+cli,
					"PADDOCK_PODMAN_SUDO=", "REAL_PODMAN="+real, "PODMAN_HOME="+os.Getenv("HOME"),
					"PATH="+barriers+":"+os.Getenv("PATH"), "INTERRUPTION_DIR=")
				return cmd
			}
			setup, finishSetup := context.WithTimeout(t.Context(), 2*time.Minute)
			defer finishSetup()
			for _, cmd := range []*exec.Cmd{command(setup, []string{"trust", "approve"}, "--digest", r.Review.Digest()),
				command(setup, []string{"prepare"}, "--no-prompt")} {
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("%v: %v\n%s", cmd.Args, err, out)
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			current := func() []string {
				entries, err := store.Inventory(ctx)
				if err != nil {
					t.Fatal(err)
				}
				var ids []string
				for _, e := range entries {
					if e.Current {
						ids = append(ids, e.ID)
					}
				}
				return ids
			}
			old := current()
			if len(old) != 2 {
				t.Fatalf("expected prepared tools and dependencies, got %v", old)
			}
			fifo := func(name string) *os.File {
				t.Helper()
				path := filepath.Join(barriers, name)
				if err := unix.Mkfifo(path, 0600); err != nil {
					t.Fatal(err)
				}
				f, err := os.OpenFile(path, os.O_RDWR, 0600)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { f.Close() })
				return f
			}
			events, stdin := fifo("events"), fifo("stdin")
			workerOut, err := os.OpenFile(events.Name(), os.O_WRONLY, 0600)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { workerOut.Close() })
			launch, stop, query := fifo("launch"), fifo("stop"), fifo("query")
			log, err := os.Create(filepath.Join(barriers, "stderr"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				log.Close()
				if t.Failed() {
					body, _ := os.ReadFile(log.Name())
					t.Logf("controller stderr:\n%s", body)
				}
			})
			reader := bufio.NewReader(events)
			deadline := time.Now().Add(time.Minute)
			read := func() string {
				t.Helper()
				if err := events.SetReadDeadline(deadline); err != nil {
					t.Fatal(err)
				}
				line, err := reader.ReadString('\n')
				if err != nil {
					t.Fatalf("waiting for interruption event: %v (partial %q)", err, line)
				}
				t.Log(strings.TrimSpace(line))
				return strings.TrimSpace(line)
			}
			expect := func(want string) {
				t.Helper()
				if got := read(); got != want {
					t.Fatalf("event %q, want %q", got, want)
				}
			}
			send := func(f *os.File, token string) {
				t.Helper()
				if _, err := fmt.Fprintln(f, token); err != nil {
					t.Fatal(err)
				}
			}
			cmd := command(ctx, []string{"run"}, "--no-prompt", "--", "/bin/sh", "-ec",
				`fixture; cat "$PADDOCK_DEPENDENCIES/result"; read -r line`)
			if mode == "late_prep" {
				cmd = command(ctx, []string{"prepare"}, "--no-prompt", "--refresh")
			}
			cmd.Env = append(cmd.Env, "INTERRUPTION_DIR="+barriers, "INTERRUPTION_CASE="+mode)
			cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, workerOut, log
			since := time.Now().Format(time.RFC3339Nano)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Logf("controller pid=%d", cmd.Process.Pid)
			var name string
			var pid int
			watchdogFD := -1
			waitWatchdog := func() error {
				until := time.Now().Add(35 * time.Second)
				if watchdogFD < 0 {
					// Only failure cleanup can reach this fallback. Never signal a
					// numeric PID or use its disappearance to certify a test pass.
					for time.Now().Before(until) {
						if errors.Is(unix.Kill(pid, 0), unix.ESRCH) {
							return nil
						}
						time.Sleep(50 * time.Millisecond)
					}
					return errors.New("watchdog still present after pidfd failure")
				}
				p := []unix.PollFd{{Fd: int32(watchdogFD), Events: unix.POLLIN}}
				for remaining := time.Until(until); remaining > 0; remaining = time.Until(until) {
					n, err := unix.Poll(p, int(remaining.Milliseconds()))
					if err != unix.EINTR {
						if err == nil && n == 1 && p[0].Revents&unix.POLLIN != 0 {
							return nil
						}
						break
					}
				}
				return errors.New("watchdog did not exit")
			}
			t.Cleanup(func() {
				if cmd.ProcessState == nil {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				}
				if watchdogFD >= 0 {
					defer unix.Close(watchdogFD)
				}
				if !t.Failed() {
					return
				}
				fmt.Fprintln(launch, "abort")
				fmt.Fprintln(stop, "go")
				fmt.Fprintln(query, "go")
				if pid > 1 {
					if err := waitWatchdog(); err != nil {
						t.Error(err)
					}
				}
				if name != "" {
					if out, err := fixturePodman("rm", "--force", "--ignore", name).CombinedOutput(); err != nil {
						t.Errorf("remove exact fixture %s: %v: %s", name, err, out)
					}
				}
			})
			if _, err := fmt.Sscanf(read(), "launch %s %d", &name, &pid); err != nil || pid <= 1 {
				t.Fatalf("invalid launch event: %q %d: %v", name, pid, err)
			}
			watchdogFD, err = unix.PidfdOpen(pid, 0)
			if err != nil {
				t.Fatal(err)
			}
			lease, err := store.OpenLease(name)
			if err != nil {
				t.Fatal(err)
			}
			if mode != "late_prep" {
				expect("fixture-1.2.3") // Guest executable lookup through prepared PATH.
				expect("fixture-1.2.3") // Result from the prepared dependency mount.
				expect("reviewed")
			}
			deadline = time.Now().Add(runstage.LeasedCancelTimeout)
			if err := cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			err = cmd.Wait()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
				t.Fatalf("controller exit: %v", err)
			}
			stage := filepath.Join(store.path(), "staging", lease.id)
			retained := func() {
				t.Helper()
				report, err := store.Collect(ctx)
				if err != nil || len(report.Removed) != 0 || !strings.Contains(strings.Join(report.Kept, "\n"), name+":") || !slices.Equal(current(), old) {
					t.Fatalf("GC changed publication or lost runtime retention: %+v, %v", report, err)
				}
				if _, err := os.Stat(runstage.RunDirectories(stage, name).State); err != nil {
					t.Fatalf("GC removed live runtime state: %v", err)
				}
				if mode == "late_prep" {
					if body, err := os.ReadFile(filepath.Join(stage, "input", "input")); err != nil || string(body) != "reviewed\n" {
						t.Fatalf("staged build input: %q, %v", body, err)
					}
				}
			}
			if mode == "late_prep" {
				line := read()
				if !strings.HasPrefix(line, "early-stop 1 ") || line == "early-stop 1 0" {
					t.Fatalf("expected actual early Podman not-found and missed stop, got %q", line)
				}
				retained()
				send(launch, "go")
				expect("client-return 0")
				retained()
				send(launch, "go")
			} else {
				expect("stop")
				if out, err := fixturePodman("inspect", "--format", "{{.State.Running}}", name).CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "true" {
					t.Fatalf("worker not live after controller death: %q, %v", out, err)
				}
				retained()
			}
			send(stop, "go")
			expect("query") // The watchdog has reaped its client and attempted removal.
			retained()
			answer := "go"
			if mode == "query_failure" {
				answer = "fail"
			}
			send(query, answer)
			if err := waitWatchdog(); err != nil {
				t.Fatal(err)
			}
			if mode == "late_prep" {
				out, err := fixturePodman("events", "--stream=false", "--since", since, "--filter", "container="+name,
					"--filter", "event=start", "--format", "{{.Name}}").CombinedOutput()
				if err != nil || strings.TrimSpace(string(out)) != name {
					t.Fatalf("missing real late runtime start: %q, %v", out, err)
				}
				t.Logf("real late start: %s", name)
			}
			out, err := fixturePodman("container", "exists", name).CombinedOutput()
			if !errors.As(err, &exit) || exit.ExitCode() != 1 || len(out) != 0 {
				t.Fatalf("runtime absence not confirmed: %q, %v", out, err)
			}
			if mode == "query_failure" {
				retained() // An independent check cannot retroactively certify the watchdog's failed query.
				return
			}
			if !slices.Equal(current(), old) {
				t.Fatal("interruption published a new generation")
			}
			report, err := store.Collect(ctx)
			want := 2
			if mode == "late_prep" {
				want = 4 // Old pair plus the aborted setup and its uncommitted tool candidate.
			}
			if err != nil || len(report.Removed) != want || len(report.Kept) != 0 {
				t.Fatalf("GC did not reclaim unused generations: %+v, %v", report, err)
			}
			entries, inventoryErr := store.Inventory(ctx)
			if _, err := os.Stat(stage); !errors.Is(err, os.ErrNotExist) || inventoryErr != nil || len(entries) != 0 {
				t.Fatalf("GC left staging or catalog entries: %v, %v %v", err, entries, inventoryErr)
			}
		})
	}
}
