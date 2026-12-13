package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/sdougbrown/cli-contract"
	"github.com/sdougbrown/paddock/internal/resolve"
	"github.com/sdougbrown/paddock/internal/trust"
	"golang.org/x/sys/unix"
)

type trustResult string

func adapterFlag(cmd *clicontract.Command) {
	cmd.Flags = append(cmd.Flags, clicontract.Flag{Name: "adapter", Kind: clicontract.String, Usage: "adapter for the requested botfiles bundle (default: shared only)"})
}

func projectOptions(inv clicontract.Invocation) resolve.Options {
	return resolve.Options{Profile: inv.Flags["profile"], Spec: inv.Flags["spec"], Workspace: inv.Flags["workspace"], Adapter: inv.Flags["adapter"], Argv: inv.Args}
}

func newTrustCmd() *clicontract.Command {
	root := &clicontract.Command{Name: "trust", Short: "review or manage consent for checkout requirements"}
	for _, leaf := range []struct{ name, short string }{
		{"review", "show project inputs and their approval digest without changing state"},
		{"approve", "remember consent for the exact reviewed digest"},
		{"revoke", "revoke consent for the checkout and profile"},
	} {
		cmd := &clicontract.Command{Name: leaf.name, Short: leaf.short, Output: clicontract.Output{Mode: clicontract.OutputRaw, SuccessExitCodes: []int{0}}}
		planFlagDecls(cmd)
		if leaf.name != "revoke" {
			adapterFlag(cmd)
		}
		if leaf.name == "approve" {
			cmd.Flags = append(cmd.Flags, clicontract.Flag{Name: "digest", Kind: clicontract.String, Required: true, Usage: "full sha256 digest printed by trust review"})
		}
		cmd.Handle = func(ctx context.Context, inv clicontract.Invocation, _ io.Writer) (any, error) {
			return manageTrust(ctx, inv, leaf.name)
		}
		root.Subcommands = append(root.Subcommands, cmd)
	}
	return root
}

func manageTrust(ctx context.Context, inv clicontract.Invocation, action string) (any, error) {
	o := projectOptions(inv)
	if o.Profile == "" {
		return nil, errors.New("--profile is required")
	}
	o.ScopeOnly = action == "revoke"
	p, err := resolvePlan(o)
	if err != nil {
		return nil, err
	}
	store := trust.Store{Root: p.TrustRoot}
	if action == "revoke" {
		if err := store.Revoke(ctx, p.TrustKey); err != nil {
			return nil, err
		}
		return trustResult("Revoked project consent for this checkout and profile.\n"), nil
	}
	if p.Review == nil {
		return nil, errors.New("no project manifest in the selected checkout")
	}
	var availability string
	if reason := projectUnavailable(p.Review.Provisioning()); reason != "" {
		availability = reason + "; approval does not make these features runnable.\n"
	}
	if action == "approve" {
		if err := store.Approve(ctx, p.Review, inv.Flags["digest"], freshReview(o, p.TrustRoot)); err != nil {
			return nil, err
		}
		if !p.Review.NeedsConsent() {
			availability = "No project provisioning requested; no consent required.\n"
		}
		return trustResult("Consent stored for " + p.Review.Digest() + " for this checkout and profile.\n" + availability), nil
	}
	grant, err := store.Inspect(p.TrustKey)
	if err != nil {
		return nil, err
	}
	return trustResult(trust.Review(p.Review, grant) + availability), nil
}

func freshReview(o resolve.Options, root string) func() (*resolve.Review, error) {
	return func() (*resolve.Review, error) {
		p, err := resolvePlan(o)
		if err != nil {
			return nil, err
		}
		if p.TrustRoot != root {
			return nil, errors.New("project trust scope changed during review")
		}
		return p.Review, nil
	}
}

// consent authorizes only the original owned review. On current grants it
// writes no output and never consults stdin.
func consent(ctx context.Context, p *resolve.Resolution, o resolve.Options, noPrompt bool, in, out *os.File, stderr io.Writer, accept func() error) error {
	store := trust.Store{Root: p.TrustRoot}
	grant, err := store.Inspect(p.TrustKey)
	if err != nil {
		return err
	}
	fresh := freshReview(o, p.TrustRoot)
	if grant.Status(p.Review) == "current" {
		return store.Authorize(ctx, p.Review, fresh, accept)
	}
	if reason := p.Review.BlockedReason(); reason != "" {
		return fmt.Errorf("project approval blocked: %s", reason)
	}
	errFile, ok := stderr.(*os.File)
	if noPrompt || !ok || !foregroundTerminal(in, out, errFile) {
		return fmt.Errorf("project consent is %s; run paddock trust review and trust approve --digest with the full digest", grant.Status(p.Review))
	}
	if _, err := fmt.Fprint(stderr, trust.Review(p.Review, grant), "Approve these inputs for future launches? [y/N] "); err != nil {
		return err
	}
	if err := readApproval(ctx, in); err != nil {
		return err
	}
	if err := store.Approve(ctx, p.Review, p.Review.Digest(), fresh); err != nil {
		return err
	}
	return store.Authorize(ctx, p.Review, fresh, accept)
}

func foregroundTerminal(in, out, stderr *os.File) bool {
	tty, err := unix.Open("/dev/tty", unix.O_RDONLY|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	defer unix.Close(tty)
	group := unix.Getpgrp()
	fg, err := unix.IoctlGetInt(tty, unix.TIOCGPGRP)
	if err != nil || fg != group {
		return false
	}
	var input unix.Stat_t
	if unix.Fstat(int(in.Fd()), &input) != nil {
		return false
	}
	for _, s := range []*os.File{in, out, stderr} {
		fd := int(s.Fd())
		var st unix.Stat_t
		if unix.Fstat(fd, &st) != nil || st.Dev != input.Dev || st.Ino != input.Ino || st.Rdev != input.Rdev {
			return false
		}
		fg, err = unix.IoctlGetInt(fd, unix.TIOCGPGRP)
		if err != nil || fg != group {
			return false
		}
	}
	term, err := terminalSettings(int(in.Fd()))
	return err == nil && term.Lflag&(unix.ICANON|unix.ISIG) == (unix.ICANON|unix.ISIG)
}

func readApproval(ctx context.Context, in *os.File) error {
	var answer []byte
	fd := int(in.Fd())
	for len(answer) < 64 {
		if err := ctx.Err(); err != nil {
			return err
		}
		ready, err := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, 100)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if ready == 0 {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		var one [1]byte
		n, err := unix.Read(fd, one[:])
		if errors.Is(err, unix.EINTR) || errors.Is(err, unix.EAGAIN) {
			continue
		}
		if err != nil {
			return err
		}
		if n == 0 {
			break
		}
		if one[0] == '\n' {
			text := strings.TrimSpace(string(answer))
			if strings.EqualFold(text, "y") || strings.EqualFold(text, "yes") {
				return ctx.Err()
			}
			break
		}
		answer = append(answer, one[0])
	}
	return errors.New("project consent declined; no approval recorded")
}
