package resolve

import (
	"cmp"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/plan"
)

func (r *Resolver) remote(p *plan.Plan, prof *config.Profile, o Options, m *Merged) error {
	if !config.IsRemoteEngine(p.Engine) {
		if o.ExportPatch != "" || o.ExportBranch != "" || len(o.Exports) > 0 {
			return fmt.Errorf("--export-branch, --export-patch and --export apply only to remote engines")
		}
		return nil
	}
	if len(prof.Workspaces) > 0 || len(prof.Mounts.Readonly)+len(m.ContextRO) > 0 {
		return fmt.Errorf("remote engines cannot use named workspaces, mounts.readonly or context.readonly")
	}
	if o.ExportBranch != "" && !plan.ValidBranch(o.ExportBranch) {
		return fmt.Errorf("invalid --export-branch name %q", o.ExportBranch)
	}
	if prof.Claude != nil && p.Engine == config.EngineBoxery {
		return fmt.Errorf("boxery does not support [claude]; use [botfiles] for portable remote config")
	}
	if p.Phase == plan.PhaseSetup {
		return fmt.Errorf("remote engines do not support setup")
	}
	const root = "/tmp/paddock-remote"
	if p.Engine == config.EngineBoxery {
		b := prof.Boxery
		if b == nil {
			b = &config.ProfileBoxery{}
		}
		p.Boxery = &plan.BoxeryPlan{Host: b.Host, WorkdirRoot: cmp.Or(b.WorkdirRoot, root), TTLSeconds: seconds(b.TTL, 1800), WaitSeconds: seconds(b.Wait, 60)}
		if prof.Instance.IdleTTL != "" {
			if idle, err := time.ParseDuration(prof.Instance.IdleTTL); err == nil && idle > time.Duration(p.Boxery.TTLSeconds)*time.Second {
				return fmt.Errorf("instance.idle_ttl (%s) cannot exceed boxery.ttl (%ds)", prof.Instance.IdleTTL, p.Boxery.TTLSeconds)
			}
		}
		p.Boxery.ExportBranch = o.ExportBranch
		return resolveExports(o, &p.Boxery.ExportPatch, &p.Boxery.Exports)
	}
	c := prof.Remote
	if c == nil || c.Host == "" {
		return fmt.Errorf("ssh requires [remote] host")
	}
	rp := &plan.RemotePlan{Host: c.Host, Port: c.Port, WorkdirRoot: c.WorkdirRoot, SSHOptions: c.SSHOptions}
	rp.Runtime, rp.ExportBranch = cmp.Or(c.Runtime, "auto"), o.ExportBranch
	if rp.WorkdirRoot == "" {
		rp.WorkdirRoot = root
	}
	var err error
	if c.IdentityFile != "" {
		if rp.IdentityFile, err = ExpandHome(c.IdentityFile, r.Home); err != nil {
			return err
		}
	}
	p.Remote = rp
	return resolveExports(o, &rp.ExportPatch, &rp.Exports)
}

func seconds(raw string, fallback int) int {
	if raw == "" {
		return fallback
	}
	d, _ := time.ParseDuration(raw) // validated by Profile
	return int(d / time.Second)
}

func resolveExports(o Options, patch *string, exports *[]plan.ExportSpec) error {
	var err error
	if o.ExportPatch != "" {
		if *patch, err = filepath.Abs(o.ExportPatch); err != nil {
			return err
		}
	}
	for _, item := range o.Exports {
		rel, dest, _ := strings.Cut(item, ":")
		if !plan.ValidExportPath(rel) || dest == "" {
			return fmt.Errorf("--export requires remote-rel:local-path without remote traversal")
		}
		abs, err := filepath.Abs(dest)
		if err != nil {
			return err
		}
		*exports = append(*exports, plan.ExportSpec{RemoteRel: filepath.Clean(rel), LocalPath: abs})
	}
	return nil
}
