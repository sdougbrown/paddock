package docker

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/paddock/internal/runstage"
)

func TestSharedArgv(t *testing.T) {
	e := &Engine{}
	a := e.runArgv(runSpec{Detach: true, TTY: true})
	if !slices.Contains(a, "-d") || slices.Contains(a, "-i") || slices.Contains(a, "-t") {
		t.Fatal(a)
	}
	for _, tty := range []bool{false, true} {
		want := append([]string{e.bin()}, "exec", "-i")
		if tty {
			want = append(want, "-t")
		}
		want = append(want, "-e", "X=y", "holder", "cmd")
		if got := e.execArgv("holder", tty, []string{"X=y"}, []string{"cmd"}); !slices.Equal(got, want) {
			t.Fatal(got)
		}
	}
}

func TestRunArgvGolden(t *testing.T) {
	tests := []struct {
		name string
		spec runSpec
		want []string
	}{
		{
			"plain",
			runSpec{Name: "paddock-abc", Image: "paddock/base:1234", Entrypoint: "/paddock-init", Workdir: "/ws"},
			[]string{"docker", "run", "--rm", "-i", "--init", "--name", "paddock-abc",
				"--cap-add", "NET_ADMIN", "--cap-add", "NET_RAW", "--sig-proxy=false",
				"-w", "/ws", "--entrypoint", "/paddock-init", "paddock/base:1234"},
		},
		{
			"network none",
			runSpec{Name: "paddock-abc", NetworkNone: true, Image: "paddock/base:1234", Entrypoint: "/paddock-init", Workdir: "/ws"},
			[]string{"docker", "run", "--rm", "-i", "--init", "--name", "paddock-abc",
				"--cap-add", "NET_ADMIN", "--cap-add", "NET_RAW", "--sig-proxy=false", "--network=none",
				"-w", "/ws", "--entrypoint", "/paddock-init", "paddock/base:1234"},
		},
		{
			"tty limits mounts env args",
			runSpec{Name: "paddock-abc", TTY: true, CPUs: 4, Memory: "4G",
				Mounts:     []runstage.GuestMount{{Host: "/h/ws", Guest: "/h/ws", ReadOnly: true}},
				Workdir:    "/h/ws",
				Env:        []string{"TERM=xterm"},
				Entrypoint: "/paddock-init", Image: "paddock/base:1234",
				Args: []string{"claude", "-p"}},
			[]string{"docker", "run", "--rm", "-i", "-t", "--init", "--name", "paddock-abc",
				"--cap-add", "NET_ADMIN", "--cap-add", "NET_RAW", "--sig-proxy=false",
				"--cpus", "4", "-m", "4G",
				"-v", "/h/ws:/h/ws:ro", "-w", "/h/ws", "-e", "TERM=xterm",
				"--entrypoint", "/paddock-init", "paddock/base:1234", "claude", "-p"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := &Engine{}
			got := e.runArgv(tt.spec)
			if len(got) != len(tt.want) {
				t.Fatalf("runArgv = %q; want %q", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("runArgv[%d] = %q, want %q (full: %q)", i, got[i], tt.want[i], got)
				}
			}
		})
	}
}

// TestRunArgvOmitsPodmanOnlyFlags pins that the docker argv carries none of
// the Podman-specific flags the podman engine passes: Docker has no
// --remote base flag, no user-namespace mode to select, and no SELinux
// label opt-out, and passing any of them fails the run.
func TestRunArgvOmitsPodmanOnlyFlags(t *testing.T) {
	e := &Engine{}
	got := strings.Join(e.runArgv(runSpec{Name: "paddock-abc", NetworkNone: true, Image: "paddock/base:1234", Entrypoint: "/paddock-init", Workdir: "/ws"}), " ")
	for _, flag := range []string{"--remote", "--userns", "--user=", "--passwd", "label=disable", "sudo"} {
		if strings.Contains(got, flag) {
			t.Errorf("runArgv contains %q: %s", flag, got)
		}
	}
}

func TestStopArgsAndTimeout(t *testing.T) {
	got := stopArgs("paddock-abc", 2)
	want := []string{"stop", "-t", "2", "paddock-abc"}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("stopArgs[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

// TestStopContainerBoundedByTimeout pins the stop's observable behavior: a
// docker stop that never completes errors when the stop timeout expires —
// stopTimeout(grace), cliTimeout plus the grace — rather than hanging.
func TestStopContainerBoundedByTimeout(t *testing.T) {
	bin, _ := fakeDocker(t)
	if err := os.WriteFile(filepath.Join(filepath.Dir(bin), "slow-stop"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	e := &Engine{Bin: bin}
	start := time.Now()
	if err := e.stopContainer("paddock-x", 2); err == nil {
		t.Fatal("a docker stop that never completes must error at the timeout")
	}
	if d := time.Since(start); d < stopTimeout(2)-time.Second {
		t.Errorf("stopContainer returned after %s; want ~%s", d, stopTimeout(2))
	}
}
