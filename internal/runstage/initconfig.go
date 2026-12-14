package runstage

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"

	"github.com/sdougbrown/paddock/images"
	"github.com/sdougbrown/paddock/internal/initcfg"
	"github.com/sdougbrown/paddock/internal/plan"
)

const (
	proxyID   = 970
	proxyPort = 15443
)

// InitInput carries the host-derived values the init config needs.
type InitInput struct {
	User          initcfg.User
	Verify        bool
	TranscriptDir string
	// Mounts is the full guest mount list, as the runtime receives it.
	Mounts []GuestMount
	// Passthrough lists the invoking environment's PassthroughEnv variables
	// as NAME=VALUE.
	Passthrough []string
}

// UserSettingsFile is the name of the merged settings file in the run's settings dir.
const UserSettingsFile = "user-settings.json"

// UserSettingsPath is where the merged settings file is mounted read-only in
// the guest: Claude Code's user scope, which merges with project and local
// scopes and is not shadowed by server-managed settings.
func UserSettingsPath(home string) string { return path.Join(home, ".claude", "settings.json") }

// SplitEnv separates plan env into literals, which go into the init config,
// and secret refs (file or env sources), whose values are resolved on the host
// and delivered only through secrets.env.
func SplitEnv(env []plan.EnvVar) (literals, secretRefs []plan.EnvVar) {
	for _, e := range env {
		if e.Source == plan.SourceLiteral {
			literals = append(literals, e)
		} else {
			secretRefs = append(secretRefs, e)
		}
	}
	return literals, secretRefs
}

// appendUniquePaths appends the paths in add that dst does not already hold,
// keeping dst's order.
func appendUniquePaths(dst, add []string) []string {
	seen := make(map[string]bool, len(dst)+len(add))
	for _, p := range dst {
		seen[p] = true
	}
	for _, p := range add {
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		dst = append(dst, p)
	}
	return dst
}

// BuildInitConfig assembles the init config for p. Literal env values go into
// Env, with the passthrough variables added only where the plan does not set
// the same name; any file or env source makes Secrets point at secrets.env.
// An empty Plan.Workdir is an error, and so is a seed file named like the
// read-only user settings file when the plan has managed settings.
func BuildInitConfig(p *plan.Plan, in InitInput) (*initcfg.Config, error) {
	if p.Workdir == "" {
		return nil, errors.New("plan has no workdir")
	}
	cfg := &initcfg.Config{
		Version:     initcfg.Version,
		User:        in.User,
		ProxyUID:    proxyID,
		ProxyGID:    proxyID,
		Workdir:     p.Workdir,
		Argv:        p.Argv,
		Verify:      in.Verify,
		HomeOverlay: p.Botfiles != nil && p.Phase != plan.PhaseSetup,
		Network: initcfg.Network{
			Policy:    p.Network.Policy,
			Hosts:     p.Network.Hosts,
			ProxyPort: proxyPort,
			DenyLog:   initcfg.LogDir + "/" + initcfg.DenyLogName,
			ErrorLog:  initcfg.LogDir + "/" + initcfg.ErrorLogName,
		},
	}
	// The agent toolchain goes first so an operator's harness binaries win over
	// a project toolchain of the same name, and both stay on PATH.
	for _, t := range []*plan.ToolsPlan{p.AgentTools, p.Tools} {
		if t != nil {
			cfg.ExtraPath = appendUniquePaths(cfg.ExtraPath, t.BinPaths)
		}
	}
	literals, secretRefs := SplitEnv(p.Env)
	if len(secretRefs) > 0 {
		cfg.Secrets = initcfg.SecretsPath
	}
	planned := map[string]bool{}
	for _, e := range literals {
		planned[e.Name] = true
		cfg.Env = append(cfg.Env, e.Name+"="+e.Value)
	}
	for _, kv := range in.Passthrough {
		if name, _, _ := strings.Cut(kv, "="); !planned[name] {
			cfg.Env = append(cfg.Env, kv)
		}
	}

	var claudeJSON json.RawMessage
	if p.Claude.Enabled && p.Phase != plan.PhaseSetup {
		data, err := json.Marshal(map[string]any{
			"hasCompletedOnboarding": true,
			"lastOnboardingVersion":  images.ClaudeCodeVersion,
			"projects": map[string]any{
				p.Workdir: map[string]any{"hasTrustDialogAccepted": true},
			},
		})
		if err != nil {
			return nil, err
		}
		claudeJSON = data
	}
	if len(p.Claude.ManagedSettings) > 0 && !json.Valid(p.Claude.ManagedSettings) {
		return nil, errors.New("claude.managed_settings are not valid JSON")
	}
	cfg.Claude = initcfg.ClaudeHome{
		ManagedSettings: p.Claude.ManagedSettings,
		ClaudeJSON:      claudeJSON,
		Skills:          p.Claude.Skills,
		Agents:          p.Claude.Agents,
		TranscriptDir:   in.TranscriptDir,
	}
	for _, f := range p.Claude.SeedFiles {
		base := filepath.Base(f)
		if len(p.Claude.ManagedSettings) > 0 && base == path.Base(UserSettingsPath(in.User.Home)) {
			return nil, fmt.Errorf("claude.seed_files: %s would replace the read-only settings file that holds the managed settings", f)
		}
		cfg.Claude.SeedFiles = append(cfg.Claude.SeedFiles, base)
	}
	for _, m := range in.Mounts {
		cfg.Mounts = append(cfg.Mounts, initcfg.Mount{Path: m.Guest, ReadOnly: m.ReadOnly})
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("init config: %w", err)
	}
	return cfg, nil
}
