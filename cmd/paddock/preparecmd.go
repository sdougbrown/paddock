package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/sdougbrown/cli-contract"
	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/prepare"
	"github.com/sdougbrown/paddock/internal/resolve"
	"github.com/sdougbrown/paddock/internal/runstage"
)

func newPrepareCmd() *clicontract.Command {
	cmd := &clicontract.Command{
		Name: "prepare", Short: "prepare project tools and dependencies without starting a worker",
		Output: clicontract.Output{Mode: clicontract.OutputRaw, SuccessExitCodes: []int{0}},
		Flags: []clicontract.Flag{
			{Name: "refresh", Kind: clicontract.Bool, Usage: "rebuild from the same locked inputs"},
			{Name: "no-prompt", Kind: clicontract.Bool, Usage: "never prompt for project consent"},
		},
		Handle: func(ctx context.Context, inv clicontract.Invocation, stderr io.Writer) (any, error) {
			o := projectOptions(inv)
			if o.Profile == "" {
				return nil, errors.New("--profile is required")
			}
			o.CheckProject = checkWiredProject
			p, err := resolvePlan(o)
			if err != nil {
				return nil, err
			}
			if !p.Review.NeedsConsent() {
				return textResult("No project preparation requested.\n"), nil
			}
			b, err := authorizedBuilder(ctx, p, o, inv.Bools["no-prompt"], stderr)
			if err != nil {
				return nil, err
			}
			built, err := b.Prepare(ctx, p.Review, inv.Bools["refresh"])
			if err := errors.Join(err, built.Close()); err != nil {
				return nil, err
			}
			var out strings.Builder
			if built.Tools.ID != "" {
				fmt.Fprintln(&out, "Prepared tools:", built.Tools.ID)
			}
			if built.Dependencies.ID != "" {
				fmt.Fprintln(&out, "Prepared dependencies:", built.Dependencies.ID)
			}
			return textResult(out.String()), nil
		},
	}
	adapterFlag(cmd)
	planFlagDecls(cmd)
	return cmd
}

func authorizedBuilder(ctx context.Context, p *resolve.Resolution, o resolve.Options, noPrompt bool, stderr io.Writer) (prepare.Builder, error) {
	var b prepare.Builder
	home, err := os.UserHomeDir()
	if err != nil {
		return b, err
	}
	if err := runstage.CheckWorkerPlan(home, p.Plan); err != nil {
		return b, err
	}
	if err := consent(ctx, p, o, noPrompt, os.Stdin, os.Stdout, stderr, func() error { return nil }); err != nil {
		return b, err
	}
	eng, err := newEngine(p.Engine)
	if err != nil {
		return b, err
	}
	rt, ok := eng.(prepare.Runtime)
	if !ok {
		return b, errors.New("project preparation requires direct rootless Podman")
	}
	root, err := config.ResolveRoot(os.Getenv, home)
	if err != nil {
		return b, err
	}
	return prepare.Builder{Store: prepare.Store{Home: home}, Config: root, Runtime: rt}, nil
}
