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
	"github.com/sdougbrown/paddock/internal/plan"
)

type secretsLease struct{ stage string }

func (l secretsLease) Runtime() string        { return "worker" }
func (l secretsLease) Stage() (string, error) { return l.stage, nil }
func (l secretsLease) Abort() error           { return nil }

func TestContainerRunRejectsIncompleteLeaseHandoff(t *testing.T) {
	lease := secretsLease{t.TempDir()}
	worker := &engine.Worker{Lease: lease}
	prep := &engine.Preparation{Lease: lease}
	launch := func(context.Context, string, string, *exec.Cmd, func() error) (LeasedResult, error) {
		t.Fatal("unexpected leased launch")
		return LeasedResult{}, nil
	}
	for name, ops := range map[string]ContainerOps{
		"worker without watchdog":      {Worker: worker},
		"preparation without watchdog": {Preparation: prep},
		"worker without lease":         {Worker: &engine.Worker{}, RunLeased: launch},
		"preparation without lease":    {Preparation: &engine.Preparation{}, RunLeased: launch},
		"two lease owners":             {Worker: worker, Preparation: prep, RunLeased: launch},
		"watchdog without payload":     {RunLeased: launch},
	} {
		t.Run(name, func(t *testing.T) {
			p := &plan.Plan{Workdir: "/", Env: []plan.EnvVar{{Name: "SECRET", Source: plan.SourceEnv, Ref: "SECRET"}}}
			ops.Home, ops.StateRoot = t.TempDir(), t.TempDir()
			ops.Lookup = func(string) (string, bool) {
				t.Fatal("read credentials before validating lease handoff")
				return "", false
			}
			if _, err := ContainerRun(t.Context(), p, false, ops); err == nil {
				t.Fatal("accepted incomplete lease handoff")
			}
		})
	}
}

func TestWorkerSecretsNotWrittenBeforeWatchdogClaim(t *testing.T) {
	home, stage := t.TempDir(), t.TempDir()
	p := &plan.Plan{Engine: "podman", Workdir: "/", Network: plan.Network{Policy: "none"}, Argv: []string{"true"}, Env: []plan.EnvVar{{Name: "SECRET", Source: plan.SourceEnv, Ref: "SECRET"}}}
	called := false
	inspected := make(chan struct{})
	ops := ContainerOps{
		EngineName: "podman", Home: home, StateRoot: stage,
		Worker:    &engine.Worker{Lease: secretsLease{stage}},
		Lookup:    func(string) (string, bool) { return "fixture", true },
		Getenv:    func(string) string { return "" },
		TestImage: "image", TestEntrypoint: "/bin/true",
		Argv:   func(ContainerArgv) []string { return []string{"/bin/true"} },
		Debugf: func(string, ...any) {},
		// Keep the supervisor's zero-duration startup timeout from racing the
		// check of what the watchdog sees immediately before START.
		IsRunning: func(string) bool { <-inspected; return false },
		RunLeased: func(_ context.Context, name, root string, _ *exec.Cmd, writeSecrets func() error) (LeasedResult, error) {
			defer close(inspected)
			called = true
			file := filepath.Join(RunDirectories(root, name).Secrets, SecretsFile)
			if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("secret exists before watchdog claim: %v", err)
			}
			if writeSecrets == nil {
				t.Fatal("missing secret staging callback")
			}
			if err := writeSecrets(); err != nil {
				t.Fatalf("staging secrets after claim: %v", err)
			}
			if data, err := os.ReadFile(file); err != nil || string(data) != "SECRET=fixture\n" {
				t.Fatalf("staged secret = %q, %v", data, err)
			}
			return LeasedResult{Code: 1}, errors.New("watchdog lost after claim")
		},
	}
	_, err := ContainerRun(t.Context(), p, false, ops)
	if !called {
		t.Fatalf("leased launch not reached: %v", err)
	}
	if _, err := os.Stat(filepath.Join(RunDirectories(stage, "worker").Secrets, SecretsFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("secret remained after watchdog loss: %v", err)
	}
}

func TestLeasedSecretHandoff(t *testing.T) {
	if root := os.Getenv("PADDOCK_SECRET_HANDOFF_ROOT"); root != "" {
		dirs := RunDirectories(root, "worker")
		client := exec.Command("/bin/sh", "-c", "test -f \"$1\" && echo started > \"$2\"", "worker", filepath.Join(dirs.Secrets, SecretsFile), filepath.Join(root, "started"))
		os.Exit(ServeLeased(func() (engine.RuntimeOwner, error) {
			if os.Getenv("PADDOCK_SECRET_HANDOFF_FAULT") == "refused" {
				return nil, engine.ErrRuntimeUnclaimed
			}
			return testOwner{}, nil
		}, client, func() {}, func() error {
			if os.Getenv("PADDOCK_SECRET_HANDOFF_FAULT") == "uncertain" {
				return syscall.EIO
			}
			return nil
		}, dirs))
	}
	for _, fault := range []string{"success", "failure", "uncertain", "refused"} {
		t.Run(fault, func(t *testing.T) {
			root := t.TempDir()
			dirs, err := CreateRunDirs(root, "worker")
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestLeasedSecretHandoff$")
			cmd.Env = append(os.Environ(), "PADDOCK_SECRET_HANDOFF_ROOT="+root, "PADDOCK_SECRET_HANDOFF_FAULT="+fault)
			cause := errors.New("secret staging failed")
			called := false
			result, err := RunLeased(t.Context(), cmd, func() error {
				called = true
				if err := WriteSecrets(dirs.Secrets, []byte("SECRET=fixture\n")); err != nil {
					return err
				}
				if fault != "success" {
					return cause
				}
				return nil
			})
			if fault == "refused" {
				if called || !result.Unclaimed || err == nil {
					t.Fatalf("refused claim staged secrets: called=%v result=%+v err=%v", called, result, err)
				}
				if _, err := os.Stat(filepath.Join(dirs.Secrets, SecretsFile)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("secret exists after refused claim: %v", err)
				}
				return
			}
			if !called {
				t.Fatal("callback not invoked after claim")
			}
			if result.Unclaimed {
				t.Fatal("claimed watchdog reported unclaimed")
			}
			if fault == "success" {
				if err != nil || result.Code != 0 {
					t.Fatalf("launch: %+v, %v", result, err)
				}
				if _, err := os.Stat(filepath.Join(root, "started")); err != nil {
					t.Fatalf("client did not see secret: %v", err)
				}
			} else {
				if !errors.Is(err, cause) {
					t.Fatalf("lost callback error: %v", err)
				}
				if _, err := os.Stat(filepath.Join(root, "started")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("client started after callback failure: %v", err)
				}
				if fault == "uncertain" {
					if _, err := os.Stat(dirs.State); err != nil {
						t.Fatalf("uncertain staging not retained: %v", err)
					}
				}
			}
			if _, err := os.Stat(filepath.Join(dirs.Secrets, SecretsFile)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("secret not removed: %v", err)
			}
		})
	}
}
