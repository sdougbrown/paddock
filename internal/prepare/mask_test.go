package prepare

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/sdougbrown/paddock/internal/engine"
	"github.com/sdougbrown/paddock/internal/engine/bwrap"
	"github.com/sdougbrown/paddock/internal/engine/podman"
	"github.com/sdougbrown/paddock/internal/plan"
	"github.com/sdougbrown/paddock/internal/resolve"
)

func TestPreparedMaskNative(t *testing.T) {
	if os.Getenv("PADDOCK_PREP_TESTS") != "1" {
		t.Skip("set PADDOCK_PREP_TESTS=1 for native prepared masking")
	}
	hostHome, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	initBin := filepath.Join(t.TempDir(), "paddock-init")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", initBin, "../../cmd/paddock")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build init: %v\n%s", err, out)
	}
	for _, name := range []string{"bwrap", "podman"} {
		for _, existing := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/existing=%t", name, existing), func(t *testing.T) {
				home, err := os.MkdirTemp(hostHome, ".paddock-mask-test-")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := os.RemoveAll(home); err != nil {
						t.Error(err)
					}
				})
				root := resolve.PreparedRoot(home)
				if existing {
					if _, err := resolve.ReservePreparedRoot(home); err != nil {
						t.Fatal(err)
					}
					put(t, filepath.Join(root, "before"), "secret", 0600)
				}
				put(t, filepath.Join(home, "sibling"), "sibling", 0600)
				in, send, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				defer in.Close()
				defer send.Close()
				receive, out, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				defer receive.Close()
				defer out.Close()
				var e engine.Engine
				if name == "podman" {
					e = &podman.Engine{Home: home, Sudo: os.Getenv("PADDOCK_PODMAN_SUDO") == "1", Stdin: in, Stdout: out, Getenv: func(k string) string {
						if k == "PADDOCK_INIT" {
							return initBin
						}
						return ""
					}}
				} else {
					e = &bwrap.Engine{Home: home, Stdin: in, Stdout: out}
				}
				cmd := `test "$(cat /tmp/operator-home/sibling)" = sibling; test ! -e "$2/before"; echo ready; read -r event; test "$event" = go; test ! -e "$2/after"`
				if name == "podman" && os.Getenv("PADDOCK_PODMAN_SUDO") != "1" {
					conf := filepath.Join(t.TempDir(), "override.conf")
					put(t, conf, fmt.Sprintf("[containers]\nvolumes=[%q]\n", home+":/ambient:ro"), 0600)
					t.Setenv("CONTAINERS_CONF_OVERRIDE", conf)
					cmd += `; test ! -e "$3/after"; ! grep -q ' /run/secrets ' /proc/self/mountinfo`
				}
				if name == "bwrap" {
					cmd += `; test ! -e "$1/after"`
				}
				alias := filepath.Join(t.TempDir(), "home-alias")
				if err = os.Symlink(home, alias); err != nil {
					t.Fatal(err)
				}
				p := &plan.Plan{Engine: name, Workdir: "/", Network: plan.Network{Policy: "none"}, Mounts: []plan.Mount{{Host: alias, Guest: "/tmp/operator-home", ReadOnly: true}}, Argv: []string{"/bin/sh", "-ec", cmd, "mask-test", root, resolve.PreparedRoot("/tmp/operator-home"), resolve.PreparedRoot("/ambient")}}
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				done := make(chan error, 1)
				go func() {
					rc, err := e.Run(ctx, p, engine.Options{})
					out.Close()
					if err == nil && rc != 0 {
						err = fmt.Errorf("worker exited %d", rc)
					}
					done <- err
				}()
				t.Cleanup(func() { send.Close(); cancel() })
				receive.SetReadDeadline(time.Now().Add(30 * time.Second))
				got, err := bufio.NewReader(receive).ReadString('\n')
				if err != nil || got != "ready\n" {
					send.Close()
					t.Fatalf("worker readiness %q %v; run: %v", got, err, <-done)
				}
				put(t, filepath.Join(root, "after"), "secret", 0600)
				if _, err = fmt.Fprintln(send, "go"); err != nil {
					t.Fatal(err)
				}
				send.Close()
				if err = <-done; err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}
