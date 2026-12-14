package config

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/sdougbrown/paddock/internal/envname"
	"github.com/sdougbrown/paddock/internal/initcfg"
)

// Profile is a role profile: what a command may access.
type Profile struct {
	Instance     ProfileInstance           `toml:"instance"`
	ProjectTrust string                    `toml:"project_trust"`
	Engine       string                    `toml:"engine"`
	DefaultSpec  string                    `toml:"default_spec"`
	Workspace    ProfileWorkspace          `toml:"workspace"`
	Workspaces   map[string]NamedWorkspace `toml:"workspaces"`
	Network      ProfileNetwork            `toml:"network"`
	Env          map[string]string         `toml:"env"`
	Mounts       ProfileMounts             `toml:"mounts"`
	Limits       Limits                    `toml:"limits"`
	Claude       *ProfileClaude            `toml:"claude"`
	Botfiles     *ProfileBotfiles          `toml:"botfiles"`
	Hooks        *map[string]any           `toml:"hooks"`
}

type ProfileInstance struct {
	AllowSharedWrite bool   `toml:"allow_shared_write"`
	IdleTTL          string `toml:"idle_ttl"`
}

func ValidInstanceKey(key string) bool {
	return len(key) <= 64 && nameRe.MatchString(key) && !strings.Contains(key, "..")
}

type ProfileBotfiles struct {
	Source  string `toml:"source"`
	Adapter string `toml:"adapter"`
}

// ValidAdapter reports whether name is a single Botfiles adapter name.
func ValidAdapter(name string) bool { return nameRe.MatchString(name) }

type ProfileWorkspace struct {
	Mode     string   `toml:"mode"`
	Readonly []string `toml:"readonly"`
}

type NamedWorkspace struct {
	Path string `toml:"path"`
	ProfileWorkspace
}

func (w ProfileWorkspace) validate(key string) error {
	switch w.Mode {
	case "", "ro", "rw":
		return nil
	default:
		return fmt.Errorf("%s.mode: %q must be \"rw\" or \"ro\"", key, w.Mode)
	}
}

type ProfileNetwork struct {
	Policy string   `toml:"policy"`
	Run    []string `toml:"run"`
	Setup  []string `toml:"setup"`
}

type ProfileMounts struct {
	Readonly []string `toml:"readonly"`
}

type Limits struct {
	CPUs   int    `toml:"cpus"`
	Memory string `toml:"memory"`
}

type ProfileClaude struct {
	SeedFiles []string `toml:"seed_files"`
	Skills    string   `toml:"skills"`
	Agents    string   `toml:"agents"`
}

// Engines supported in v1. EngineAuto defers the choice to the node: the
// resolver picks --engine, PADDOCK_ENGINE, or the OS default.
const (
	EngineAppleContainer = "apple-container"
	EnginePodman         = "podman"
	EngineDocker         = "docker"
	EngineBwrap          = "bwrap"
	EngineAuto           = "auto"
)

// engines lists the concrete engine names.
var engines = []string{EngineAppleContainer, EnginePodman, EngineDocker, EngineBwrap}

// Engines returns the concrete engine names, not including EngineAuto.
func Engines() []string { return slices.Clone(engines) }

// engineChoices lists every value a profile's engine may hold.
var engineChoices = append(slices.Clip(slices.Clone(engines)), EngineAuto)

// ValidEngine reports whether name is a supported engine value: a concrete
// engine or EngineAuto.
func ValidEngine(name string) bool {
	return slices.Contains(engineChoices, name)
}

var memoryRe = regexp.MustCompile(`^[0-9]+[KkMmGg]$`)

func (p *Profile) validate() error {
	if ttl := p.Instance.IdleTTL; ttl != "" {
		if d, err := time.ParseDuration(ttl); err != nil || d < 0 {
			return fmt.Errorf("instance.idle_ttl: expected a non-negative duration, got %q", ttl)
		}
	}
	switch p.ProjectTrust {
	case "":
		p.ProjectTrust = "prompt"
	case "prompt", "auto", "deny":
	default:
		return fmt.Errorf("project_trust: expected prompt, auto or deny")
	}
	if p.Hooks != nil {
		return fmt.Errorf("[hooks]: host hooks are not supported in v1")
	}
	if b := p.Botfiles; b != nil {
		if b.Source == "" {
			return fmt.Errorf("botfiles.source: required")
		}
		if b.Adapter != "" && !ValidAdapter(b.Adapter) {
			return fmt.Errorf("botfiles.adapter: invalid adapter name")
		}
	}
	if p.Engine != "" && !ValidEngine(p.Engine) {
		return fmt.Errorf("engine: %q is not supported (want one of %q)", p.Engine, engineChoices)
	}
	// A profile without a concrete engine skips the capability check here; the
	// resolver re-runs it once the node's engine is resolved.
	if p.Engine != "" && p.Engine != EngineAuto {
		if err := CheckEngineCapabilities(p.Engine, p.Network.Policy, p.Limits); err != nil {
			return err
		}
	}
	if err := p.Workspace.validate("workspace"); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(p.Workspaces)) {
		w := p.Workspaces[name]
		if !nameRe.MatchString(name) {
			return fmt.Errorf("workspaces: invalid name %q", name)
		}
		if w.Path == "" {
			return fmt.Errorf("workspaces.%s.path: required", name)
		}
		if err := w.validate("workspaces." + name); err != nil {
			return err
		}
	}
	if p.Network.Policy != "" && !initcfg.ValidPolicy(p.Network.Policy) {
		return fmt.Errorf("network.policy: %q must be one of %q", p.Network.Policy, initcfg.Policies())
	}
	if err := validateSetNames("network.run", p.Network.Run); err != nil {
		return err
	}
	if err := validateSetNames("network.setup", p.Network.Setup); err != nil {
		return err
	}
	if p.DefaultSpec != "" && !ValidRef(p.DefaultSpec) {
		return fmt.Errorf("default_spec: invalid spec ref %q", p.DefaultSpec)
	}
	if err := validateEnvNames(p.Env); err != nil {
		return err
	}
	if p.Limits.CPUs < 0 {
		return fmt.Errorf("limits.cpus: must not be negative")
	}
	if p.Limits.Memory != "" && !memoryRe.MatchString(p.Limits.Memory) {
		return fmt.Errorf("limits.memory: %q must look like 512M or 6G", p.Limits.Memory)
	}
	return nil
}

// validateEnvNames reports the first invalid env name in sorted order.
func validateEnvNames(env map[string]string) error {
	for _, n := range slices.Sorted(maps.Keys(env)) {
		if !envname.Valid(n) {
			return fmt.Errorf("env.%s: invalid variable name", n)
		}
	}
	return nil
}

// validateSetNames checks that every egress set a profile references has a
// name a spec's [egress] table could define.
func validateSetNames(key string, names []string) error {
	for _, n := range names {
		if !nameRe.MatchString(n) {
			return fmt.Errorf("%s: invalid egress set name %q", key, n)
		}
	}
	return nil
}

// CheckEngineCapabilities rejects the plan-level knobs an engine cannot
// enforce: the bwrap engine has tier-0 isolation (namespaces only, no
// CAP_NET_ADMIN and no cgroup enforcement), so it fails closed on an egress
// allowlist and on limits. The config layer and the engine's own Run both
// call it, covering plans built outside resolve.
func CheckEngineCapabilities(engine, policy string, limits Limits) error {
	if engine != EngineBwrap {
		return nil
	}
	if policy == initcfg.PolicyAllowlist {
		return fmt.Errorf("the bwrap engine cannot enforce an egress allowlist; use \"host\" or \"none\"")
	}
	if limits.CPUs != 0 || limits.Memory != "" {
		return fmt.Errorf("the bwrap engine cannot enforce cpu or memory limits; remove them or use a container engine")
	}
	return nil
}
