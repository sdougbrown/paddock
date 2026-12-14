package resolve

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/plan"
)

func (r *Resolver) remote(p *plan.Plan, prof *config.Profile, o Options, m *Merged) error {
	if !config.IsRemoteEngine(p.Engine) {
		if o.ExportPatch != "" || len(o.Exports) > 0 {
			return fmt.Errorf("--export-patch and --export apply only to remote engines")
		}
		return nil
	}
	c := prof.Remote
	if c == nil || c.Host == "" {
		return fmt.Errorf("ssh requires [remote] host")
	}
	if len(prof.Workspaces) > 0 || len(prof.Mounts.Readonly)+len(m.ContextRO) > 0 {
		return fmt.Errorf("remote engines cannot use named workspaces, mounts.readonly or context.readonly")
	}
	if prof.Claude != nil {
		return fmt.Errorf("remote engines do not support [claude]; use [botfiles] for portable remote config")
	}
	if p.Phase == plan.PhaseSetup {
		return fmt.Errorf("remote engines do not support setup")
	}
	rp := &plan.RemotePlan{Host: c.Host, Port: c.Port, WorkdirRoot: c.WorkdirRoot, SSHOptions: c.SSHOptions}
	if rp.WorkdirRoot == "" {
		rp.WorkdirRoot = "/tmp/paddock-remote"
	}
	var err error
	if c.IdentityFile != "" {
		if rp.IdentityFile, err = ExpandHome(c.IdentityFile, r.Home); err != nil {
			return err
		}
	}
	if o.ExportPatch != "" {
		if rp.ExportPatch, err = filepath.Abs(o.ExportPatch); err != nil {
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
		rp.Exports = append(rp.Exports, plan.ExportSpec{RemoteRel: filepath.Clean(rel), LocalPath: abs})
	}
	p.Remote = rp
	return nil
}
