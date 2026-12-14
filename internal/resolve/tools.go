package resolve

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"runtime"

	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/plan"
)

// toolsTarget is the mise platform triple the target engine runs: container
// engines run linux images, apple-container always arm64, and bwrap shares the
// host.
func toolsTarget(engine string) string {
	switch engine {
	case config.EngineSSH:
		return "linux-remote"
	case config.EngineAppleContainer:
		return "linux-arm64"
	case config.EngineBwrap:
		return runtime.GOOS + "-" + runtime.GOARCH
	}
	return "linux-" + runtime.GOARCH
}

// toolsCacheSubdir and toolsGuestName keep the project toolchain and the
// operator's agent toolchain in separate cache trees and guest mounts, so a
// project's tool change never invalidates the other.
const (
	toolsCacheSubdir = "tools"
	toolsGuestName   = "/var/cache/paddock/tools"
	agentToolsSubdir = "agent-tools"
	agentToolsGuest  = "/var/cache/paddock/agent-tools"
)

func ToolsHash(target string, data, lock []byte) string {
	h := sha256.New()
	for _, part := range [][]byte{[]byte(target), data, lock} {
		fmt.Fprintf(h, "%d\n", len(part))
		h.Write(part)
	}
	return fmt.Sprintf("%x", h.Sum(nil)[:8])
}

// newToolsPlan builds one content-addressed tool cache. The key frames the
// target triple and every part, so two plans agree only when they would
// install the same bytes onto the same platform; parts[0] is the mise document
// and parts[1], when present, the lock file. Network is the setup-phase policy:
// whether installing needs egress.
func (r *Resolver) newToolsPlan(prof *config.Profile, m *Merged, engine, subdir, guest string, parts ...[]byte) *plan.ToolsPlan {
	target := toolsTarget(engine)
	var data, lock []byte
	if len(parts) > 0 {
		data = parts[0]
	}
	if len(parts) > 1 {
		lock = parts[1]
	}
	key := ToolsHash(target, data, lock)
	var host string
	if engine != config.EngineSSH {
		host = filepath.Join(CacheRoot(r.Home), subdir, target, key)
	}
	if engine == config.EngineBwrap {
		guest = host
	}
	t := &plan.ToolsPlan{Hash: key, Target: target, MiseTOML: data, MiseLock: lock, CacheHost: host, CacheGuest: guest}
	t.Network, t.NetworkError = network(prof, m, plan.PhaseSetup)
	return t
}
