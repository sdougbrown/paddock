//go:build !linux

package podman

import (
	"context"
	"errors"
	"os/exec"

	"github.com/sdougbrown/paddock/internal/engine"
)

func (e *Engine) runLeased(context.Context, string, string, *exec.Cmd) (int, error) {
	return 1, errors.New("leased Podman requires native Linux")
}

func runLeasedWatchdog([]string, engine.ClaimRuntime) int { return 2 }
