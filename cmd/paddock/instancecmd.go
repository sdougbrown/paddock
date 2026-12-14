package main

import (
	"context"
	"errors"
	"io"
	"os"
	"syscall"

	"github.com/sdougbrown/cli-contract"
	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/engine/boxery"
	"github.com/sdougbrown/paddock/internal/engine/ssh"
	"github.com/sdougbrown/paddock/internal/instance"
	"github.com/sdougbrown/paddock/internal/resolve"
)

var instanceFlag = clicontract.Flag{Name: "instance", Kind: clicontract.String, Usage: "shared instance key"}

func newInstanceCmd() *clicontract.Command {
	return &clicontract.Command{Name: "instance", Short: "manage shared instances", Subcommands: []*clicontract.Command{
		{Name: "ls", Short: "list shared instances as JSON", Handle: func(_ context.Context, _ clicontract.Invocation, _ io.Writer) (any, error) {
			home, err := os.UserHomeDir()
			if err != nil {
				return nil, err
			}
			return (instance.Store{StateRoot: resolve.StateRoot(home)}).List()
		}},
		{Name: "stop", Short: "stop one or all shared instances", Positionals: []clicontract.Positional{{Name: "key"}}, Flags: []clicontract.Flag{{Name: "all", Kind: clicontract.Bool, Usage: "stop every instance"}}, Handle: func(_ context.Context, inv clicontract.Invocation, _ io.Writer) (any, error) {
			all := inv.Bools["all"]
			if all == (len(inv.Args) > 0) || len(inv.Args) > 1 {
				return nil, errors.New("provide exactly one instance key or --all")
			}
			home, err := os.UserHomeDir()
			if err != nil {
				return nil, err
			}
			store := instance.Store{StateRoot: resolve.StateRoot(home)}
			if all {
				_, err := store.StopAll(stopWorkers)
				return nil, err
			}
			return nil, store.Stop(inv.Args[0], stopWorkers)
		}},
	}}
}

func stopReapedInstance(m instance.Meta) error { return stopWorkers(m, nil) }

func stopWorkers(m instance.Meta, pids []int) error {
	if m.Engine == config.EngineBoxery {
		return boxery.StopBoxeryInstance(m)
	}
	if m.Engine == config.EngineSSH {
		return ssh.StopRemoteInstance(m)
	}
	if m.Container != "" && m.Engine != config.EngineBwrap {
		e, err := newEngine(m.Engine)
		if err != nil {
			return err
		}
		stopper, ok := e.(interface{ StopContainer(string) error })
		if !ok {
			return errors.New("engine cannot stop containers")
		}
		return stopper.StopContainer(m.Container)
	}
	if m.Engine != config.EngineBwrap {
		return nil
	}
	var errs []error
	for _, pid := range pids {
		if err := syscall.Kill(pid, syscall.SIGTERM); err != nil && err != syscall.ESRCH {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
