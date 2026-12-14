// Package plan defines the resolved description of one sandboxed command. It
// carries references to secrets, never their values.
package plan

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sdougbrown/paddock/internal/initcfg"
)

// Phases a command runs in.
const (
	PhaseRun   = "run"
	PhaseSetup = "setup"
)

// Plan is the output of resolve and the input of engines.
type Plan struct {
	Boxery   *BoxeryPlan   `json:"boxery,omitempty"`
	Remote   *RemotePlan   `json:"remote,omitempty"`
	Instance *InstancePlan `json:"instance,omitempty"`
	Project  *ProjectPlan  `json:"project,omitempty"`
	Tools    *ToolsPlan    `json:"tools,omitempty"`
	// AgentTools is the operator's botfiles mise toolchain. It caches apart
	// from Tools, so a project's tool change never invalidates it.
	AgentTools *ToolsPlan    `json:"agent_tools,omitempty"`
	Profile    string        `json:"profile"`
	Spec       string        `json:"spec"`
	SpecChain  []string      `json:"spec_chain"`
	Engine     string        `json:"engine"`
	Phase      string        `json:"phase"` // PhaseRun or PhaseSetup
	Workspace  string        `json:"workspace"`
	Workdir    string        `json:"workdir"`
	Image      ImagePlan     `json:"image"`
	Mounts     []Mount       `json:"mounts"`
	Env        []EnvVar      `json:"env"`
	Network    Network       `json:"network"`
	Limits     Limits        `json:"limits"`
	Claude     ClaudePlan    `json:"claude"`
	Botfiles   *BotfilesPlan `json:"botfiles,omitempty"`
	Setup      *SetupPlan    `json:"setup,omitempty"`
	Argv       []string      `json:"argv"`
}

type ExportSpec struct {
	RemoteRel string `json:"remote_rel"`
	LocalPath string `json:"local_path"`
}

func ValidBranch(s string) bool {
	if s == "HEAD" || strings.HasPrefix(s, "-") || strings.Contains(s, "..") || strings.HasSuffix(s, ".") {
		return false
	}
	for part := range strings.SplitSeq(s, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
		for _, r := range part {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._-", r)) {
				return false
			}
		}
	}
	return true
}

func ValidExportPath(s string) bool {
	return filepath.IsLocal(s) && filepath.Clean(s) != "." && !slices.Contains(strings.Split(s, "/"), "..") && !strings.ContainsRune(s, 0)
}

type BoxeryPlan struct {
	ExportBranch string       `json:"export_branch,omitempty"`
	Host         string       `json:"host,omitempty"`
	TTLSeconds   int          `json:"ttl_seconds"`
	WaitSeconds  int          `json:"wait_seconds"`
	WorkdirRoot  string       `json:"workdir_root"`
	ExportPatch  string       `json:"export_patch,omitempty"`
	Exports      []ExportSpec `json:"exports,omitempty"`
}

type RemotePlan struct {
	Runtime      string       `json:"runtime"`
	ExportBranch string       `json:"export_branch,omitempty"`
	Host         string       `json:"host"`
	Port         int          `json:"port,omitempty"`
	IdentityFile string       `json:"identity_file,omitempty"`
	WorkdirRoot  string       `json:"workdir_root"`
	SSHOptions   []string     `json:"ssh_options,omitempty"`
	ExportPatch  string       `json:"export_patch,omitempty"`
	Exports      []ExportSpec `json:"exports,omitempty"`
}
type InstancePlan struct {
	Key              string `json:"key"`
	AllowSharedWrite bool   `json:"allow_shared_write,omitempty"`
	IdleTTL          string `json:"idle_ttl,omitempty"`
	Writable         bool   `json:"writable,omitempty"`
	Fingerprint      string `json:"fingerprint"`
}

// BotfilesPlan names the botfiles source and selection. Manifest is true when
// the source resolved through botfiles.toml; Adapter is then the single
// harness the plan names, kept so a one-harness plan reads the same as a
// legacy one.
type BotfilesPlan struct {
	Source    string   `json:"source"`
	Adapter   string   `json:"adapter,omitempty"`
	Harnesses []string `json:"harnesses,omitempty"`
	Variant   string   `json:"variant,omitempty"`
	Variants  []string `json:"variants,omitempty"`
	SkillSets []string `json:"skill_sets,omitempty"`
	Manifest  bool     `json:"manifest,omitempty"`
}

type ProjectPlan struct {
	Manifest string `json:"manifest"`
	// Source is the manifest path relative to the workspace: paddock.toml or
	// a devcontainer.json path.
	Source  string `json:"source"`
	Digest  string `json:"digest"`
	Trusted bool   `json:"trusted"`
	Policy  string `json:"-"`
	Summary string `json:"-"`
}

type ToolsPlan struct {
	Hash               string   `json:"hash"`
	Target             string   `json:"target"`
	MiseTOML, MiseLock []byte   `json:"-"`
	CacheHost          string   `json:"cache_host"`
	CacheGuest         string   `json:"cache_guest"`
	BinPaths           []string `json:"bin_paths,omitempty"`
	Network            Network  `json:"-"`
	NetworkError       error    `json:"-"`
}

// ImagePlan lists spec image layers, root first. Layer 0 is the embedded
// paddock/base image, built on Base or on an image built from BaseBuild.
type ImagePlan struct {
	Base      string       `json:"base,omitempty"`
	BaseBuild *BaseBuild   `json:"base_build,omitempty"`
	Layers    []ImageLayer `json:"layers"`
}

// BaseBuild is a project Dockerfile and its absolute build context. paddock
// builds it to a content-addressed tag and uses that tag as the base of the
// embedded paddock/base image.
type BaseBuild struct {
	Dockerfile string `json:"dockerfile"`
	Context    string `json:"context"`
}

// ImageLayer holds absolute paths.
type ImageLayer struct {
	Spec       string `json:"spec"`
	Dockerfile string `json:"dockerfile"`
	Context    string `json:"context"`
}

// Mount is a bind mount. Guest equals Host for same-path mounts.
type Mount struct {
	Host      string `json:"host"`
	Guest     string `json:"guest"`
	ReadOnly  bool   `json:"read_only"`
	Workspace string `json:"workspace,omitempty"` // name on an additional workspace root
}

// Check reports a mount that a bind-mount flag cannot express (a ':' in
// either path) or whose guest path is paddock-managed. Resolve applies it to
// every plan mount, and engines apply it again to the plans they are given.
func (m Mount) Check() error {
	for _, p := range []string{m.Host, m.Guest} {
		if strings.Contains(p, ":") {
			return fmt.Errorf("%q must not contain ':'", p)
		}
	}
	if initcfg.Reserved(m.Guest) {
		return fmt.Errorf("%q is a paddock-managed guest path", m.Guest)
	}
	return nil
}

// Environment value sources.
const (
	SourceLiteral = "literal"
	SourceFile    = "file"
	SourceEnv     = "env"
)

// EnvVar names one environment variable. Value is set only for literals; Ref
// is the file path or variable name for file and env sources.
type EnvVar struct {
	Name   string `json:"name"`
	Source string `json:"source"`
	Ref    string `json:"ref,omitempty"`
	Value  string `json:"value,omitempty"`
}

// Network is the resolved egress policy. Policy is one of
// initcfg.Policies(). Hosts is deduplicated and sorted.
type Network struct {
	Policy string   `json:"policy"`
	Sets   []string `json:"sets"`
	Hosts  []string `json:"hosts"`
}

// Limits are VM resource limits; zero values mean the engine default.
type Limits struct {
	CPUs   int    `json:"cpus"`
	Memory string `json:"memory"`
}

// ClaudePlan configures the paddock-local ~/.claude in the guest.
type ClaudePlan struct {
	Enabled            bool            `json:"enabled"`
	PersistTranscripts bool            `json:"persist_transcripts"`
	ManagedSettings    json.RawMessage `json:"managed_settings,omitempty"`
	SeedFiles          []string        `json:"seed_files"`
	Skills             string          `json:"skills,omitempty"`
	Agents             string          `json:"agents,omitempty"`
}

// SetupPlan describes the setup command and its dependency cache.
type SetupPlan struct {
	Command      []string `json:"command"`
	CacheKeyFile string   `json:"cache_key_file,omitempty"`
	CacheDir     string   `json:"cache_dir,omitempty"`
	// CacheHost is the host directory mounted read-write at CacheDir; set
	// only in the setup phase.
	CacheHost string `json:"cache_host,omitempty"`
}
