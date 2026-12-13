package podman

import (
	"strings"
	"testing"

	"github.com/sdougbrown/paddock/internal/engine"
	"github.com/sdougbrown/paddock/internal/plan"
)

func TestPreparationRefusesSudo(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	_, err := (Engine{Sudo: true}).PinnedImage(t.Context(), "local-image")
	if err == nil || !strings.Contains(err.Error(), "requires direct rootless Podman") {
		t.Fatalf("privileged preparation was not refused before lookup: %v", err)
	}
}

func TestPreparedWorkerRefusesSudo(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	e := &Engine{Sudo: true}
	p := &plan.Plan{Engine: "podman", Phase: plan.PhaseRun, Workdir: "/"}
	w := &engine.Worker{Image: engine.Image{ID: "sha256:" + strings.Repeat("1", 64), OS: "linux", Arch: "amd64"}, Lease: noStartLease{}}
	_, err := e.Run(t.Context(), p, engine.Options{Worker: w})
	if err == nil || !strings.Contains(err.Error(), "requires direct rootless Podman") {
		t.Fatalf("privileged worker not refused before lookup or staging: %v", err)
	}
}

type noStartLease struct{}

func (noStartLease) Runtime() string        { panic("unexpected runtime request") }
func (noStartLease) Stage() (string, error) { panic("unexpected staging") }
func (noStartLease) Abort() error           { return nil }
