package resolve

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/paddock/internal/instance"
	"github.com/sdougbrown/paddock/internal/plan"
)

func TestResolveInstance(t *testing.T) {
	r, ws := testResolver(t, "", errors.New("no remote"))
	o := Options{Profile: "rowsro", Instance: "demo"}
	p, err := r.Resolve(o)
	if err != nil {
		t.Fatal(err)
	}
	if p.Instance == nil || p.Instance.Key != "demo" || p.Instance.Writable || p.Instance.Fingerprint != instance.SpecFromPlan(p).Fingerprint() {
		t.Fatalf("instance: %+v", p.Instance)
	}
	reject := func(want string) {
		t.Helper()
		if _, err := r.Resolve(o); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("want %q, got %v", want, err)
		}
	}
	o.Phase = plan.PhaseSetup
	reject("--instance is not supported for setup")
	o.Phase = ""
	o.Instance = "a..b"
	reject("invalid instance key")
	o.Instance = "demo"
	o.Profile = "rows"
	reject("allow_shared_write")
	if err := os.WriteFile(filepath.Join(ws, "yarn.lock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(r.Home, "api"), 0700); err != nil {
		t.Fatal(err)
	}
	const named = `[workspace]
mode="ro"
[workspaces.api]
path="~/api"
mode="rw"
`
	o.Profile = "p"
	o.Spec = "afresh/scanner"
	useProfile(t, r, named)
	reject("allow_shared_write")
	useProfile(t, r, named+`[instance]
allow_shared_write=true
idle_ttl="1m"`)
	p, err = r.Resolve(o)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Instance.Writable || !p.Instance.AllowSharedWrite || p.Instance.IdleTTL != "1m" {
		t.Fatal(p.Instance)
	}
}

func TestInstanceFingerprint(t *testing.T) {
	p := plan.Plan{Mounts: []plan.Mount{{Guest: "/b", ReadOnly: true}, {Guest: "/a", ReadOnly: true}}, Network: plan.Network{Hosts: []string{"b", "a"}}}
	s := instance.SpecFromPlan(&p)
	p.Workdir = "/sub"
	p.Argv = []string{"ls"}
	p.Botfiles = &plan.BotfilesPlan{Adapter: "other"}
	p.Env = []plan.EnvVar{{Name: "SECRET"}}
	p.Claude.SeedFiles = []string{"personal"}
	p.Mounts[0], p.Mounts[1] = p.Mounts[1], p.Mounts[0]
	p.Network.Hosts = []string{"a", "b"}
	if len(s.Fingerprint()) != 64 || instance.SpecFromPlan(&p).Fingerprint() != s.Fingerprint() {
		t.Fatal("worker inputs or ordering changed fingerprint")
	}
	for name, change := range map[string]func(*plan.Plan){
		"workspace": func(p *plan.Plan) { p.Workspace = "/other" }, "engine": func(p *plan.Plan) { p.Engine = "bwrap" },
		"mounts": func(p *plan.Plan) { p.Mounts[0].Host = "/other" }, "writable": func(p *plan.Plan) { p.Mounts[0].ReadOnly = false },
		"network": func(p *plan.Plan) { p.Network.Policy = "none" }, "limits": func(p *plan.Plan) { p.Limits.CPUs = 2 },
		"tools": func(p *plan.Plan) { p.Tools = &plan.ToolsPlan{Hash: "new"} }, "agent tools": func(p *plan.Plan) { p.AgentTools = &plan.ToolsPlan{Hash: "new"} }, "claude": func(p *plan.Plan) { p.Claude.ManagedSettings = []byte(`{}`) },
		"image": func(p *plan.Plan) { p.Image.Layers = []plan.ImageLayer{{Spec: "x"}} }, "profile": func(p *plan.Plan) { p.Profile = "new" },
	} {
		q := p
		q.Mounts = append([]plan.Mount(nil), p.Mounts...)
		change(&q)
		other := instance.SpecFromPlan(&q)
		if s.Fingerprint() == other.Fingerprint() || !strings.Contains(strings.Join(s.Diff(other), ","), name) {
			t.Errorf("missed %s", name)
		}
	}
}
