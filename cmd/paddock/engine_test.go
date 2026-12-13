package main

import (
	"testing"

	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/engine/bwrap"
	"github.com/sdougbrown/paddock/internal/engine/docker"
	"github.com/sdougbrown/paddock/internal/engine/podman"
)

// TestNewEnginePodman checks the profile-to-engine wiring: the podman name
// resolves, and PADDOCK_PODMAN_SUDO reaches Engine.Sudo.
func TestNewEnginePodman(t *testing.T) {
	// Hermetic against the operator's shell: the container-test workflow
	// exports PADDOCK_PODMAN_SUDO=1, and the negative assertion below must
	// not see it.
	t.Setenv("PADDOCK_PODMAN_SUDO", "")
	t.Setenv("PADDOCK_DEBUG", "1")
	e, err := newEngine(config.EnginePodman)
	if err != nil {
		t.Fatalf("newEngine(podman): %v", err)
	}
	pe, ok := e.(*podman.Engine)
	if !ok {
		t.Fatalf("newEngine(podman) returned %T; want *podman.Engine", e)
	}
	if !pe.Debug {
		t.Error("Debug not set with PADDOCK_DEBUG=1")
	}
	if pe.Sudo {
		t.Error("Sudo set without PADDOCK_PODMAN_SUDO")
	}
	t.Setenv("PADDOCK_PODMAN_SUDO", "1")
	e, err = newEngine(config.EnginePodman)
	if err != nil {
		t.Fatalf("newEngine(podman): %v", err)
	}
	if pe, ok := e.(*podman.Engine); !ok || !pe.Sudo {
		t.Errorf("newEngine(podman) = %T with Sudo %v; want *podman.Engine with Sudo true", e, pe.Sudo)
	}
	if _, err := newEngine("nope"); err == nil {
		t.Error("newEngine(nope) succeeded; want an unsupported-engine error")
	}
}

// TestNewEngineDocker checks the profile-to-engine wiring: the docker name
// resolves to a *docker.Engine with the debug flag, so a docker profile
// launches instead of failing with an unsupported-engine error.
func TestNewEngineDocker(t *testing.T) {
	t.Setenv("PADDOCK_DEBUG", "1")
	e, err := newEngine(config.EngineDocker)
	if err != nil {
		t.Fatalf("newEngine(docker): %v", err)
	}
	de, ok := e.(*docker.Engine)
	if !ok {
		t.Fatalf("newEngine(docker) returned %T; want *docker.Engine", e)
	}
	if !de.Debug {
		t.Error("Debug not set with PADDOCK_DEBUG=1")
	}
}

// TestNewEngineBwrap checks the bwrap wiring: the engine name resolves to a
// *bwrap.Engine with the debug flag, so a bwrap profile launches instead of
// failing with an unsupported-engine error.
func TestNewEngineBwrap(t *testing.T) {
	t.Setenv("PADDOCK_DEBUG", "1")
	e, err := newEngine(config.EngineBwrap)
	if err != nil {
		t.Fatalf("newEngine(bwrap): %v", err)
	}
	be, ok := e.(*bwrap.Engine)
	if !ok {
		t.Fatalf("newEngine(bwrap) returned %T; want *bwrap.Engine", e)
	}
	if !be.Debug {
		t.Error("Debug not set with PADDOCK_DEBUG=1")
	}
}
