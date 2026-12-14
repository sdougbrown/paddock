package resolve

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"runtime"

	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/plan"
	"github.com/sdougbrown/paddock/internal/trust"
)

type projectMerge struct {
	readonly []string
	env      map[string]string
	setup    Setup
}

// mergeProject folds a workspace manifest into the plan. source names the
// manifest in messages: paddock.toml, or the devcontainer path.
func (r *Resolver) mergeProject(p *plan.Plan, prof *config.Profile, m *Merged, c *config.Project) (projectMerge, error) {
	source := c.Source()
	out := projectMerge{
		readonly: append([]string(nil), c.Workspace.Readonly...),
		env:      map[string]string{},
		setup:    m.Setup,
	}
	for _, name := range sortedKeys(c.Env) {
		_, profile := prof.Env[name]
		_, spec := m.Env[name]
		if profile || spec {
			return out, fmt.Errorf("%s: env.%s already defined by profile or spec", source, name)
		}
		out.env[name] = c.Env[name]
	}
	if err := mergeSetup(&out.setup, c.Setup, source); err != nil {
		return out, err
	}
	digest, err := trust.Hash(c)
	if err != nil {
		return out, err
	}
	pr := &plan.ProjectPlan{Manifest: filepath.Join(p.Workspace, source), Source: source, Digest: digest, Policy: prof.ProjectTrust, Summary: trust.Summary(c)}
	p.Project = pr
	switch pr.Policy {
	case "auto":
		pr.Trusted = true
	case "prompt":
		pr.Trusted, err = (trust.Store{StateRoot: StateRoot(r.Home)}).Approved(p.Workspace, digest)
		if err != nil {
			return out, err
		}
	}
	p.Image.Base = c.BaseImage
	if b := c.Build; b != nil {
		p.Image.BaseBuild = &plan.BaseBuild{Dockerfile: b.Dockerfile, Context: b.Context}
	}
	if p.Engine == config.EngineBoxery || c.Mise == "" && len(c.Tools) == 0 {
		return out, nil
	}
	data := c.MiseTOML
	if c.Mise == "" {
		var b bytes.Buffer
		b.WriteString("[tools]\n")
		for _, name := range sortedKeys(c.Tools) {
			fmt.Fprintf(&b, "%q = %q\n", name, c.Tools[name])
		}
		data = b.Bytes()
	}
	target := "linux-" + runtime.GOARCH
	switch p.Engine {
	case config.EngineSSH:
		target = "linux-remote"
	case "apple-container":
		target = "linux-arm64"
	case "bwrap":
		target = runtime.GOOS + "-" + runtime.GOARCH
	}
	key := ToolsHash(target, data, c.MiseLock)
	var host string
	if p.Engine != config.EngineSSH {
		host = filepath.Join(CacheRoot(r.Home), "tools", target, key)
	}
	guest := "/var/cache/paddock/tools"
	if p.Engine == "bwrap" {
		guest = host
	}
	t := &plan.ToolsPlan{Hash: key, Target: target, MiseTOML: data, MiseLock: c.MiseLock, CacheHost: host, CacheGuest: guest}
	// An already installed toolchain doesn't need setup egress.
	t.Network, t.NetworkError = network(prof, m, plan.PhaseSetup)
	p.Tools = t
	return out, nil
}

func ToolsHash(target string, data, lock []byte) string {
	h := sha256.New()
	for _, part := range [][]byte{[]byte(target), data, lock} {
		fmt.Fprintf(h, "%d\n", len(part))
		h.Write(part)
	}
	return fmt.Sprintf("%x", h.Sum(nil)[:8])
}
