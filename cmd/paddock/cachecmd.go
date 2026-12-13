package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/sdougbrown/cli-contract"
	"github.com/sdougbrown/paddock/internal/prepare"
)

func newCacheCmd() *clicontract.Command {
	root := &clicontract.Command{Name: "cache", Short: "manage prepared tools and dependencies"}
	for _, leaf := range []struct{ name, short string }{
		{"inspect", "show local generations, cache keys and lease status"},
		{"gc", "remove unused generations, including unpinned current versions"},
	} {
		root.Subcommands = append(root.Subcommands, &clicontract.Command{
			Name: leaf.name, Short: leaf.short,
			Output: clicontract.Output{Mode: clicontract.OutputRaw, SuccessExitCodes: []int{0}},
			Handle: func(ctx context.Context, _ clicontract.Invocation, _ io.Writer) (any, error) {
				home, err := os.UserHomeDir()
				if err != nil {
					return nil, err
				}
				return cacheSummary(ctx, prepare.Store{Home: home}, leaf.name)
			},
		})
	}
	return root
}

func cacheSummary(ctx context.Context, store prepare.Store, action string) (textResult, error) {
	var out strings.Builder
	out.WriteString("Prepared tools and dependencies only. Engine images and private worker state are excluded.\n")
	if action == "gc" {
		report, err := store.Collect(ctx)
		if err != nil {
			return "", err
		}
		for _, id := range report.Removed {
			fmt.Fprintln(&out, "removed", id)
		}
		for _, reason := range report.Kept {
			fmt.Fprintln(&out, "kept", reason)
		}
		fmt.Fprintf(&out, "%d generations removed.\n", len(report.Removed))
		return textResult(out.String()), nil
	}
	entries, err := store.Inventory(ctx)
	if err != nil {
		return "", err
	}
	if len(entries) == 0 {
		out.WriteString("Cache empty.\n")
	}
	for _, e := range entries {
		fmt.Fprintf(&out, "%s %s %s key=%s: %s", e.Kind, e.ID, e.Target, e.Key, e.Status)
		if e.Current {
			out.WriteString(", current (hit for matching key)")
		} else {
			out.WriteString(", not selected for reuse")
		}
		if e.InUse {
			out.WriteString(", in use")
		}
		if e.Unknown {
			out.WriteString(", teardown unknown")
		}
		out.WriteByte('\n')
	}
	return textResult(out.String()), nil
}
