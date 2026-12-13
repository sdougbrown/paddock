//go:build !linux

package podman

import (
	"context"
	"errors"
	"os/exec"

	"github.com/sdougbrown/paddock/internal/engine"
	"github.com/sdougbrown/paddock/internal/runstage"
)

func (e *Engine) runLeased(context.Context, string, string, *exec.Cmd, func() error) (runstage.LeasedResult, error) {
	return runstage.LeasedResult{Code: 1, Unclaimed: true}, errors.New("leased Podman requires native Linux")
}

func runLeasedWatchdog([]string, engine.ClaimRuntime) int { return 2 }
