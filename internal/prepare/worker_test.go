package prepare

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/paddock/internal/engine"
	"github.com/sdougbrown/paddock/internal/plan"
	"github.com/sdougbrown/paddock/internal/resolve"
)

func TestPreparedWorkerRefusesBeforeProvisioning(t *testing.T) {
	home := t.TempDir()
	// A symlink is not an alternate path to either protected root.
	prepared, err := resolve.ReservePreparedRoot(home)
	if err != nil {
		t.Fatal(err)
	}
	trust := resolve.TrustRoot(home)
	if err = os.MkdirAll(trust, 0700); err != nil {
		t.Fatal(err)
	}
	alias := func(target string) string {
		p := filepath.Join(t.TempDir(), "alias")
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	mount := func(host, guest string) func(*plan.Plan) {
		return func(p *plan.Plan) { p.Mounts = []plan.Mount{{Host: host, Guest: guest, ReadOnly: true}} }
	}
	for _, tc := range []struct {
		name, want string
		change     func(*plan.Plan)
	}{
		{"engine", "direct rootless Podman", func(p *plan.Plan) { p.Engine = "bwrap" }},
		{"claude image", "Claude image variant", func(p *plan.Plan) { p.Claude.Enabled = true }},
		{"bundle", "botfiles bundle", func(p *plan.Plan) {
			p.Project = &plan.Project{Requirements: plan.ProjectRequirements{Botfiles: &plan.ProjectBotfiles{}}}
		}},
		{"secret collision", "PADDOCK_DEPENDENCIES is reserved", func(p *plan.Plan) {
			p.Env = []plan.EnvVar{{Name: "PADDOCK_DEPENDENCIES", Source: plan.SourceEnv, Ref: "MUST_NOT_READ"}}
		}},
		{"guest ancestor", "reserved prepared guest", mount(t.TempDir(), "/paddock")},
		{"guest descendant", "reserved prepared guest", mount(t.TempDir(), "/paddock/prepared/other")},
		{"artifact alias", "reserved prepared storage", mount(alias(prepared), "/alias")},
		{"trust alias", "reserved trust storage", mount(alias(trust), "/alias")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &plan.Plan{Engine: "podman", Phase: plan.PhaseRun, Workdir: "/"}
			tc.change(p)
			// There is intentionally no runtime or review. The authority check
			// must refuse with the remedy before either is needed.
			_, err := (Builder{Store: Store{Home: home}}).Run(t.Context(), &resolve.Resolution{Plan: p})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

func TestWorkerPinKeepsSelectedGenerationsAcrossRefresh(t *testing.T) {
	s := Store{Home: t.TempDir()}
	key := toolKey("image")
	tools := func(refresh bool) (Generation, *Lease) {
		g, l, err := s.Ensure(t.Context(), key, refresh, "podman", func(g Generation, l *Lease) ([]string, error) {
			if _, err := produce("fixture")(g, l); err != nil {
				return nil, err
			}
			if err := os.Mkdir(filepath.Join(g.Host, "bin"), 0700); err != nil {
				return nil, err
			}
			return []string{g.Guest + "/bin"}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Abort() })
		return g, l
	}
	g, l := tools(false)
	d, dl, err := s.Ensure(t.Context(), DependencyKey(key, "scope", "snapshot", "argv", g.ID), false, "podman", produce("deps"))
	if err != nil {
		t.Fatal(err)
	}
	defer dl.Abort()
	latest, latestPin := tools(true)
	built := Prepared{Tools: g, ToolsLease: l, Dependencies: d, DependenciesLease: dl, image: engine.Image{ID: "image", OS: "linux", Arch: "amd64", ABI: "test"}}
	if _, err := s.pinWorker(t.Context(), Prepared{Tools: latest, ToolsLease: latestPin, Dependencies: d, DependenciesLease: dl, image: built.image}); err == nil || !strings.Contains(err.Error(), "do not match") {
		t.Fatalf("combined unrelated tools and dependencies: %v", err)
	}
	worker, err := s.pinWorker(t.Context(), built)
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Lease.Abort()
	if err = built.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Collect(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(worker.Mounts) != 2 || worker.Mounts[0].Guest != g.Guest || worker.Mounts[1].Guest != d.Guest || worker.Dependencies != d.Guest || worker.Mounts[0].Host == latest.Host {
		t.Fatalf("worker did not pin the selected pair: %+v", worker)
	}
	for _, m := range worker.Mounts {
		if _, err := os.Stat(m.Host); err != nil || !m.ReadOnly {
			t.Fatalf("lost or writable generation: %+v (%v)", m, err)
		}
	}
}
