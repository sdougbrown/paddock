package trust

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/sdougbrown/paddock/internal/resolve"
)

// Review is the single human-readable rendering for inspection and consent.
func Review(r *resolve.Review, grant *Grant) string {
	p := r.Summary()
	var b strings.Builder
	fmt.Fprintf(&b, "Review %q for %s\n", p.Manifest, p.Prepare.Target)
	if req := p.Requirements.Tools; req != nil {
		fmt.Fprintf(&b, "  tools: %q and %q\n", req.Manifest, req.Lock)
		for _, v := range req.Versions {
			fmt.Fprintf(&b, "    %q requested %q; locked %q; target-resolved %s\n", v.Tool, v.Requested, v.Locked, v.TargetResolved)
		}
	}
	if req := p.Requirements.Setup; req != nil {
		program, count := r.SetupCommand()
		fmt.Fprintf(&b, "  setup: requests program %q (%d arguments including program), checkout inputs %q\n", program, count, req.Inputs)
	}
	if req := p.Requirements.Botfiles; req != nil {
		fmt.Fprintf(&b, "  botfiles: operator bundle %q", req.Bundle)
		if req.Adapter == "" {
			fmt.Fprintln(&b, " (shared only)")
		} else {
			fmt.Fprintf(&b, ", adapter %q\n", req.Adapter)
		}
	}
	if len(p.Requirements.Protect) > 0 {
		fmt.Fprintf(&b, "  protect (read-only): %q\n", p.Requirements.Protect)
	}
	if r.NeedsConsent() {
		fmt.Fprintf(&b, "  prep network: %s; authorized hosts %q; no credentials or writable host mounts\n", p.Prepare.Network, p.Prepare.AllowedHosts)
		fmt.Fprintf(&b, "  trust: %s\n", grant.Status(r))
	} else {
		fmt.Fprintln(&b, "  No project provisioning requested; no consent required.")
	}
	if grant != nil && !grant.Revoked && grant.Digest != r.Digest() {
		now := r.Facets()
		keys := map[string]bool{}
		for name := range grant.Facets {
			keys[name] = true
		}
		for name := range now {
			keys[name] = true
		}
		for _, name := range slices.Sorted(maps.Keys(keys)) {
			old, had := grant.Facets[name]
			current, has := now[name]
			if old == current {
				continue
			}
			change := "changed"
			if !had {
				change = "added"
			}
			if !has {
				change = "removed"
			}
			fmt.Fprintf(&b, "  %s: %q\n", change, name)
		}
		prior := grant.Summary
		if prior.Prepare.Target != p.Prepare.Target {
			fmt.Fprintf(&b, "  previous target: %q\n", prior.Prepare.Target)
		}
		if prior.Prepare.Network != p.Prepare.Network || !slices.Equal(prior.Prepare.AllowedHosts, p.Prepare.AllowedHosts) {
			fmt.Fprintf(&b, "  previous prep network: %q, hosts %q\n", prior.Prepare.Network, prior.Prepare.AllowedHosts)
		}
		if previous := prior.Requirements.Tools; previous != nil && (p.Requirements.Tools == nil || !slices.Equal(previous.Versions, p.Requirements.Tools.Versions)) {
			for _, v := range previous.Versions {
				fmt.Fprintf(&b, "  previous %q: requested %q; locked %q\n", v.Tool, v.Requested, v.Locked)
			}
		}
	}
	if p.Prepare.BlockedReason != "" {
		fmt.Fprintf(&b, "  approval blocked: %s\n", p.Prepare.BlockedReason)
	}
	fmt.Fprintf(&b, "  review digest: %s\n", r.Digest())
	return b.String()
}
