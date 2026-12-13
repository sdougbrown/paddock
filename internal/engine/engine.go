// Package engine defines the interface between a resolved plan and the runtime that executes it.
package engine

import (
	"context"
	"io"

	"github.com/sdougbrown/paddock/internal/plan"
)

// Options are per-invocation settings that are not part of the plan.
type Options struct {
	// Verify runs the in-guest checks instead of the plan's argv.
	Verify      bool
	Preparation *Preparation
}

// Image identifies the local immutable image and the effective runtime ABI.
type Image struct{ ID, OS, Arch, ABI string }

// Preparation selects a pinned local image and the lifetime of its mounts.
type Preparation struct {
	Image          Image
	Lease          PreparationLease
	Stdout, Stderr io.Writer
}

type PreparationLease interface {
	Runtime() string
	Stage() (string, error)
	// Abort closes an unused worker lease only if no watchdog claimed it.
	Abort() error
}

// RuntimeOwner is the watchdog's authority over one claimed runtime.
type RuntimeOwner interface {
	Activate() error
	Complete() error
}

type ClaimRuntime func(home, runtime, stage, engine, owner string) (RuntimeOwner, error)

// Engine runs one plan to completion.
type Engine interface {
	// Run executes the plan and returns the command's exit code
	// (128+signal when it was killed by a signal). An error means the run
	// could not be started or supervised, not that the command failed.
	Run(ctx context.Context, p *plan.Plan, o Options) (exitCode int, err error)
}
