// Package instance coordinates compatible workers using filesystem leases.
package instance

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/sdougbrown/paddock/internal/plan"
)

type MountSpec struct {
	Host     string `json:"host"`
	Guest    string `json:"guest"`
	ReadOnly bool   `json:"read_only"`
}

// Spec is the persisted compatibility boundary. Worker inputs, including
// environment sources and seed files, stay out of it.
type Spec struct {
	BoxeryHost          string            `json:"boxery_host,omitempty"`
	BoxeryWorkdirRoot   string            `json:"boxery_workdir_root,omitempty"`
	RemoteHost          string            `json:"remote_host,omitempty"`
	RemoteRuntime       string            `json:"remote_runtime,omitempty"`
	RemoteWorkdirRoot   string            `json:"remote_workdir_root,omitempty"`
	RemotePort          int               `json:"remote_port,omitempty"`
	RemoteIdentityFile  string            `json:"remote_identity_file,omitempty"`
	RemoteSSHOptions    []string          `json:"remote_ssh_options,omitempty"`
	Profile             string            `json:"profile"`
	Engine              string            `json:"engine"`
	Workspace           string            `json:"workspace"`
	Writable            bool              `json:"writable"`
	Mounts              []MountSpec       `json:"mounts"`
	ImageLayers         []plan.ImageLayer `json:"image_layers"`
	ClaudeEnabled       bool              `json:"claude_enabled"`
	ManagedSettingsHash string            `json:"managed_settings_hash"`
	NetworkPolicy       string            `json:"network_policy"`
	NetworkHosts        []string          `json:"network_hosts"`
	CPUs                int               `json:"cpus"`
	Memory              string            `json:"memory"`
	ToolsHash           string            `json:"tools_hash"`
	AgentToolsHash      string            `json:"agent_tools_hash"`
}

func SpecFromPlan(p *plan.Plan) Spec {
	s := Spec{Profile: p.Profile, Engine: p.Engine, Workspace: p.Workspace,
		ImageLayers: append([]plan.ImageLayer(nil), p.Image.Layers...), ClaudeEnabled: p.Claude.Enabled,
		NetworkPolicy: p.Network.Policy, NetworkHosts: append([]string(nil), p.Network.Hosts...),
		CPUs: p.Limits.CPUs, Memory: p.Limits.Memory}
	for _, m := range p.Mounts {
		s.Writable = s.Writable || !m.ReadOnly
		s.Mounts = append(s.Mounts, MountSpec{m.Host, m.Guest, m.ReadOnly})
	}
	slices.SortFunc(s.Mounts, func(a, b MountSpec) int {
		if c := cmp.Or(cmp.Compare(a.Guest, b.Guest), cmp.Compare(a.Host, b.Host)); c != 0 {
			return c
		}
		if a.ReadOnly == b.ReadOnly {
			return 0
		}
		if a.ReadOnly {
			return 1
		}
		return -1
	})
	slices.Sort(s.NetworkHosts)
	if b := p.Boxery; b != nil {
		s.BoxeryHost, s.BoxeryWorkdirRoot = b.Host, b.WorkdirRoot
	}
	if r := p.Remote; r != nil {
		s.RemoteHost = r.Host
		s.RemoteRuntime = r.Runtime
		s.RemoteWorkdirRoot = r.WorkdirRoot
		s.RemotePort = r.Port
		s.RemoteIdentityFile = r.IdentityFile
		s.RemoteSSHOptions = slices.Clone(r.SSHOptions)
	}
	if len(p.Claude.ManagedSettings) > 0 {
		s.ManagedSettingsHash = fmt.Sprintf("%x", sha256.Sum256(p.Claude.ManagedSettings))
	}
	if p.Tools != nil {
		s.ToolsHash = p.Tools.Hash
	}
	if p.AgentTools != nil {
		s.AgentToolsHash = p.AgentTools.Hash
	}
	return s
}

func (s Spec) Fingerprint() string {
	b, _ := json.Marshal(s)
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

func (s Spec) Diff(o Spec) []string {
	var d []string
	if s.BoxeryHost != o.BoxeryHost || s.BoxeryWorkdirRoot != o.BoxeryWorkdirRoot {
		d = append(d, "boxery")
	}
	if s.RemoteRuntime != o.RemoteRuntime || s.RemoteHost != o.RemoteHost || s.RemoteWorkdirRoot != o.RemoteWorkdirRoot || s.RemotePort != o.RemotePort || s.RemoteIdentityFile != o.RemoteIdentityFile || !slices.Equal(s.RemoteSSHOptions, o.RemoteSSHOptions) {
		d = append(d, "remote")
	}
	if s.Engine != o.Engine {
		d = append(d, fmt.Sprintf("engine (%q vs %q)", s.Engine, o.Engine))
	}
	if s.Profile != o.Profile {
		d = append(d, "profile")
	}
	if s.Workspace != o.Workspace {
		d = append(d, fmt.Sprintf("workspace (%q vs %q)", s.Workspace, o.Workspace))
	}
	if s.Writable != o.Writable {
		d = append(d, fmt.Sprintf("writable (%t vs %t)", s.Writable, o.Writable))
	}
	if !slices.Equal(s.Mounts, o.Mounts) {
		d = append(d, "mounts")
	}
	if !slices.Equal(s.ImageLayers, o.ImageLayers) {
		d = append(d, "image")
	}
	if s.ClaudeEnabled != o.ClaudeEnabled || s.ManagedSettingsHash != o.ManagedSettingsHash {
		d = append(d, "claude")
	}
	if s.NetworkPolicy != o.NetworkPolicy || !slices.Equal(s.NetworkHosts, o.NetworkHosts) {
		d = append(d, "network")
	}
	if s.CPUs != o.CPUs || s.Memory != o.Memory {
		d = append(d, "limits")
	}
	if s.ToolsHash != o.ToolsHash {
		d = append(d, "tools")
	}
	if s.AgentToolsHash != o.AgentToolsHash {
		d = append(d, "agent tools")
	}
	return d
}

type IncompatibleError struct {
	Key   string
	Diffs []string
}

func (e *IncompatibleError) Error() string {
	return fmt.Sprintf("instance %q is incompatible: %s", e.Key, strings.Join(e.Diffs, ", "))
}
