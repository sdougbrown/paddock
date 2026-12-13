package resolve

import (
	"errors"
	"strings"
	"testing"

	"github.com/sdougbrown/paddock/internal/config"
)

// TestResolveEngine pins the engine precedence: --engine over the profile's
// concrete engine over PADDOCK_ENGINE over the OS default.
func TestResolveEngine(t *testing.T) {
	tests := []struct {
		name       string
		profile    string
		flag       string
		env        string
		goos       string
		wantEngine string
		wantErr    string
	}{
		{"flag beats concrete profile engine", "fixer", "podman", "", "linux", "podman", ""},
		{"flag beats PADDOCK_ENGINE", "auto", "bwrap", "podman", "darwin", "bwrap", ""},
		{"concrete profile engine beats PADDOCK_ENGINE", "fixer", "", "podman", "darwin", "apple-container", ""},
		{"env beats OS default", "auto", "", "podman", "darwin", "podman", ""},
		{"auto on darwin", "auto", "", "", "darwin", config.EngineAppleContainer, ""},
		{"auto on linux", "auto", "", "", "linux", config.EnginePodman, ""},
		{"empty profile falls back to OS default", "noengine", "", "", "linux", config.EnginePodman, ""},
		{"flag rejects auto", "fixer", "auto", "", "darwin", "", `--engine: "auto" is not a sandbox engine`},
		{"flag selects docker", "auto", "docker", "", "linux", config.EngineDocker, ""},
		{"flag rejects unknown", "fixer", "containerd", "", "darwin", "", `--engine: "containerd" is not a sandbox engine`},
		{"env rejects unknown", "auto", "", "vmware", "linux", "", `PADDOCK_ENGINE: "vmware" is not a sandbox engine`},
		{"env rejects auto", "auto", "", "auto", "linux", "", `PADDOCK_ENGINE: "auto" is not a sandbox engine`},
		{"unsupported OS asks for an engine", "auto", "", "", "windows", "", "no sandbox engine for windows"},
		{"flag bwrap fails closed on allowlist", "fixer", "bwrap", "", "darwin", "", "cannot enforce an egress allowlist"},
		{"resolved bwrap fails closed on limits", "noengine", "", "bwrap", "darwin", "", "cannot enforce cpu or memory limits"},
		{"resolved podman allows limits", "noengine", "", "podman", "darwin", "podman", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, ws := testResolver(t, "", errors.New("no remote"))
			env := tc.env
			r.Getenv = func(string) string { return env }
			r.GOOS = tc.goos
			p, err := r.Resolve(Options{Profile: tc.profile, Spec: "afresh", Engine: tc.flag, Workspace: ws})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("got %v", err)
			}
			if p.Engine != tc.wantEngine {
				t.Errorf("engine = %q, want %q", p.Engine, tc.wantEngine)
			}
		})
	}
}

// TestResolverFieldDefaults checks a struct-literal Resolver with nil Getenv
// and empty GOOS still resolves, falling back to os.Getenv and runtime.GOOS.
func TestResolverFieldDefaults(t *testing.T) {
	r, ws := testResolver(t, "", errors.New("no remote"))
	r.Getenv = nil
	r.GOOS = ""
	p, err := r.Resolve(Options{Profile: "fixer", Spec: "afresh", Workspace: ws})
	if err != nil {
		t.Fatalf("got %v", err)
	}
	if p.Engine != "apple-container" {
		t.Errorf("engine = %q, want the profile's concrete engine", p.Engine)
	}
}
