package runstage

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/sdougbrown/paddock/internal/engine"
)

type testOwner struct{}

func (testOwner) Activate() error { return nil }
func (testOwner) Complete() error { return nil }

type fullSink struct{}

func (fullSink) Write([]byte) (int, error) { return 0, syscall.ENOSPC }

func TestLeasedHostFailures(t *testing.T) {
	if root := os.Getenv("PADDOCK_TEST_LEASE_ROOT"); root != "" {
		dirs := RunDirectories(root, "worker")
		client := exec.Command("/bin/echo", "output")
		if os.Getenv("PADDOCK_TEST_FAILURE") == "exec" {
			client = exec.Command(filepath.Join(root, "missing-client"))
		}
		client.Stdout = os.Stdout
		os.Exit(ServeLeased(func() (engine.RuntimeOwner, error) { return testOwner{}, nil }, client, func() {}, func() error {
			if os.Getenv("PADDOCK_TEST_FAILURE") == "teardown" {
				return syscall.EIO
			}
			return nil
		}, dirs))
	}
	for _, fault := range []string{"exec", "copy", "teardown"} {
		t.Run(fault, func(t *testing.T) {
			root := t.TempDir()
			dirs, err := CreateRunDirs(root, "worker")
			if err != nil {
				t.Fatal(err)
			}
			if err := WriteSecrets(dirs.Secrets, []byte("KEY=fixture\n")); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestLeasedHostFailures$")
			cmd.Env = append(os.Environ(), "PADDOCK_TEST_LEASE_ROOT="+root, "PADDOCK_TEST_FAILURE="+fault, "GORACE=atexit_sleep_ms=0")
			if fault == "copy" {
				cmd.Stdout = fullSink{}
			}
			_, err = RunLeased(t.Context(), cmd)
			switch fault {
			case "exec":
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("lost client exec error: %v", err)
				}
			case "copy":
				if !errors.Is(err, syscall.ENOSPC) {
					t.Fatalf("lost output error: %v", err)
				}
			case "teardown":
				if _, statErr := os.Stat(dirs.State); err == nil || statErr != nil {
					t.Fatalf("expected retained staging: %v, %v", err, statErr)
				}
				if _, err := os.Stat(filepath.Join(dirs.Secrets, SecretsFile)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("secret remained after failed teardown: %v", err)
				}
			}
		})
	}
}

func TestLeasedUnclaimedBeforeWatchdogSpawn(t *testing.T) {
	t.Run("canceled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		cmd := exec.Command(os.Args[0])
		result, err := RunLeased(ctx, cmd)
		if !errors.Is(err, context.Canceled) || !result.Unclaimed || cmd.Process != nil {
			t.Fatalf("watchdog unexpectedly owned a canceled run: %+v, %v", result, err)
		}
	})
	t.Run("exec failure", func(t *testing.T) {
		cmd := exec.Command(filepath.Join(t.TempDir(), "missing-watchdog"))
		result, err := RunLeased(t.Context(), cmd)
		if !errors.Is(err, os.ErrNotExist) || !result.Unclaimed || cmd.Process != nil {
			t.Fatalf("watchdog unexpectedly owned an unspawned run: %+v, %v", result, err)
		}
	})
}
