package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/sdougbrown/cli-contract"

	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/engine"
	"github.com/sdougbrown/paddock/internal/plan"
	"github.com/sdougbrown/paddock/internal/resolve"
	"github.com/sdougbrown/paddock/internal/runstage"
	"github.com/sdougbrown/paddock/internal/trust"
)

func newTrustCmd() *clicontract.Command {
	return &clicontract.Command{Name: "trust", Short: "approve or revoke a workspace's paddock.toml",
		Flags: []clicontract.Flag{
			{Name: "workspace", Kind: clicontract.String, Usage: "workspace directory (default: current directory)"},
			{Name: "revoke", Kind: clicontract.Bool, Usage: "remove approval"},
		},
		Handle: func(_ context.Context, inv clicontract.Invocation, stderr io.Writer) (any, error) {
			home, err := os.UserHomeDir()
			if err != nil {
				return nil, err
			}
			ws, err := filepath.Abs(inv.Flags["workspace"])
			if err != nil {
				return nil, err
			}
			store := trust.Store{StateRoot: resolve.StateRoot(home)}
			if inv.Bools["revoke"] {
				return nil, store.Revoke(ws)
			}
			c, err := config.LoadProject(ws)
			if err != nil {
				return nil, err
			}
			if c == nil {
				return nil, fmt.Errorf("no paddock.toml or %s in %s", config.DevcontainerFile, ws)
			}
			digest, err := trust.Hash(c)
			if err != nil {
				return nil, err
			}
			fmt.Fprintln(stderr, trust.Summary(c))
			if err := store.Approve(ws, digest); err != nil {
				return nil, err
			}
			fmt.Fprintf(stderr, "Approved %s for %s\n", c.Source(), ws)
			return nil, nil
		}}
}

func launchEngine(ctx context.Context, p *plan.Plan, stderr io.Writer) (engine.Engine, error) {
	if pr := p.Project; pr != nil && !pr.Trusted {
		ws := p.Workspace
		if pr.Policy == "deny" {
			return nil, fmt.Errorf("profile %q denies %s in %s", p.Profile, pr.Source, ws)
		}
		out, ok := stderr.(*os.File)
		if !ok || !runstage.IsTTY(os.Stdin) || !runstage.IsTTY(out) || !confirmProject(os.Stdin, stderr, ws, pr.Source, pr.Summary) {
			return nil, fmt.Errorf("%s in %s is not approved; run: paddock trust --workspace %s", pr.Source, ws, ws)
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		store := trust.Store{StateRoot: resolve.StateRoot(home)}
		if err := store.Approve(ws, pr.Digest); err != nil {
			return nil, err
		}
		pr.Trusted = true
	}
	eng, err := newEngine(p.Engine)
	if err != nil {
		return nil, err
	}
	if (p.Tools != nil || p.AgentTools != nil) && !config.IsRemoteEngine(p.Engine) {
		if err := EnsureTools(ctx, eng, p, stderr); err != nil {
			return nil, err
		}
	}
	return eng, nil
}

func confirmProject(in io.Reader, out io.Writer, ws, source, summary string) bool {
	fmt.Fprintf(out, "%s\nApprove %s for %s? [y/N] ", summary, source, ws)
	line, err := bufio.NewReader(in).ReadString('\n')
	s := strings.ToLower(strings.TrimSpace(line))
	return err == nil && (s == "y" || s == "yes")
}
