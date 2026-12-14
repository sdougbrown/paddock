package resolve

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/sdougbrown/paddock/internal/config"
)

// manifestTree writes a botfiles source with one manifest, shared skills, two
// harnesses, and a work variant.
func manifestTree(t *testing.T) string {
	t.Helper()
	src, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"botfiles.toml": `version = 1

[tools]
rg = "14"

[shared]
skills_dir = ".agents/skills"
skill_sets = ["core"]
files = { "rules/AGENTS.md" = ".agents/AGENTS.md" }

[skill_sets]
core = ["alpha", "beta"]
review = ["alpha"]

[harnesses.poo]
tools = { "github:sdougbrown/poo" = "0.26.1" }
files = { "harnesses/poo/settings.yaml" = ".config/poo/settings.yaml" }

[harnesses.claude]
skills_dir = ".claude/skills"
skill_sets = ["core"]
files = { "rules/AGENTS.md" = ".claude/CLAUDE.md" }

[variants.work]
skill_sets_add = ["review"]
files = { "assignments/work/roster.json" = ".config/avenor/roster.json" }
`,
		"rules/AGENTS.md":              "rules\n",
		"skills/alpha/SKILL.md":        "alpha\n",
		"skills/beta/SKILL.md":         "beta\n",
		"harnesses/poo/settings.yaml":  "poo\n",
		"assignments/work/roster.json": `{"roster":1}`,
	}
	for rel, body := range files {
		p := filepath.Join(src, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return src
}

// agentToolKey reproduces the agent-tool cache key: the target triple, the
// mise document, and the absent lockfile, each length-framed.
func agentToolKey(target string, mise []byte) string {
	h := sha256.New()
	for _, part := range [][]byte{[]byte(target), mise, nil} {
		fmt.Fprintf(h, "%d\n", len(part))
		h.Write(part)
	}
	return fmt.Sprintf("%x", h.Sum(nil)[:8])
}

func TestResolveBotfilesManifest(t *testing.T) {
	r, ws := testResolver(t, "", errors.New("no remote"))
	if err := os.WriteFile(filepath.Join(ws, "yarn.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	src := manifestTree(t)
	useProfile(t, r, "[workspace]\nmode = \"rw\"\n[botfiles]\nsource = \""+src+"\"\nharnesses = [\"poo\", \"claude\"]\nvariant = \"work\"\nskill_sets = [\"review\"]\n")
	p, err := r.Resolve(Options{Profile: "p", Spec: "afresh/scanner"})
	if err != nil {
		t.Fatal(err)
	}
	b := p.Botfiles
	if b == nil || !b.Manifest || b.Source != src {
		t.Fatalf("botfiles = %+v", b)
	}
	if !slices.Equal(b.Harnesses, []string{"poo", "claude"}) || b.Variant != "work" || !slices.Equal(b.SkillSets, []string{"review"}) {
		t.Fatalf("selection = %+v", b)
	}
	if b.Adapter != "" {
		t.Errorf("adapter = %q, want empty for two harnesses", b.Adapter)
	}
	tools := p.AgentTools
	if tools == nil {
		t.Fatal("no agent tools plan")
	}
	mise := "[tools]\n\"github:sdougbrown/poo\" = \"0.26.1\"\nrg = \"14\"\n"
	if string(tools.MiseTOML) != mise {
		t.Fatalf("mise = %q, want %q", tools.MiseTOML, mise)
	}
	if tools.Target != "linux-arm64" {
		t.Errorf("target = %q", tools.Target)
	}
	if want := agentToolKey(tools.Target, []byte(mise)); tools.Hash != want {
		t.Errorf("hash = %q, want %q", tools.Hash, want)
	}
	if tools.CacheGuest != "/var/cache/paddock/agent-tools" {
		t.Errorf("guest = %q", tools.CacheGuest)
	}
	if want := filepath.Join(CacheRoot(r.Home), "agent-tools", "linux-arm64", tools.Hash); tools.CacheHost != want {
		t.Errorf("host = %q, want %q", tools.CacheHost, want)
	}
	if len(tools.BinPaths) != 0 {
		t.Errorf("resolve attached bins: %v", tools.BinPaths)
	}
	for _, mount := range p.Mounts {
		if mount.Guest == tools.CacheGuest {
			t.Errorf("resolve mounted the agent tool cache before install: %+v", mount)
		}
	}
}

func TestResolveBotfilesManifestSingleHarnessKeepsAdapter(t *testing.T) {
	r, ws := testResolver(t, "", errors.New("no remote"))
	if err := os.WriteFile(filepath.Join(ws, "yarn.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	src := manifestTree(t)
	useProfile(t, r, "[workspace]\nmode = \"rw\"\n[botfiles]\nsource = \""+src+"\"\nharnesses = [\"poo\"]\n")
	p, err := r.Resolve(Options{Profile: "p", Spec: "afresh/scanner"})
	if err != nil {
		t.Fatal(err)
	}
	if p.Botfiles == nil || p.Botfiles.Adapter != "poo" || !slices.Equal(p.Botfiles.Harnesses, []string{"poo"}) {
		t.Fatalf("botfiles = %+v", p.Botfiles)
	}
}

func TestResolveBotfilesAdapterFlagOverridesSelection(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"harnesses", "[botfiles]\nsource = \"%s\"\nharnesses = [\"poo\", \"claude\"]\nvariant = \"work\"\n", "claude"},
		{"legacy adapter", "[botfiles]\nsource = \"%s\"\nadapter = \"poo\"\n", "claude"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, ws := testResolver(t, "", errors.New("no remote"))
			if err := os.WriteFile(filepath.Join(ws, "yarn.lock"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			src := manifestTree(t)
			useProfile(t, r, "[workspace]\nmode = \"rw\"\n"+fmt.Sprintf(tc.body, src))
			p, err := r.Resolve(Options{Profile: "p", Spec: "afresh/scanner", Adapter: "claude"})
			if err != nil {
				t.Fatal(err)
			}
			if p.Botfiles == nil || !slices.Equal(p.Botfiles.Harnesses, []string{tc.want}) || p.Botfiles.Adapter != tc.want {
				t.Fatalf("botfiles = %+v", p.Botfiles)
			}
			// The variant is a profile selection, not part of --adapter, so it
			// survives the override.
			if tc.name == "harnesses" && p.Botfiles.Variant != "work" {
				t.Errorf("variant = %q, want it kept", p.Botfiles.Variant)
			}
		})
	}
}

func TestResolveBotfilesManifestFailsClosed(t *testing.T) {
	for _, tc := range []struct{ name, body, wantErr string }{
		{"unknown harness", "harnesses = [\"ghost\"]\n", `unknown harness "ghost"`},
		{"unknown variant", "variant = \"ghost\"\n", `unknown variant "ghost"`},
		{"unknown skill set", "skill_sets = [\"ghost\"]\n", `unknown skill set "ghost"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, ws := testResolver(t, "", errors.New("no remote"))
			if err := os.WriteFile(filepath.Join(ws, "yarn.lock"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			src := manifestTree(t)
			useProfile(t, r, "[workspace]\nmode = \"rw\"\n[botfiles]\nsource = \""+src+"\"\n"+tc.body)
			_, err := r.Resolve(Options{Profile: "p", Spec: "afresh/scanner"})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Resolve = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestResolveBotfilesLegacyRequiresManifestForSelection(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"variant", "harnesses = [\"poo\"]\nvariant = \"work\"\n"},
		{"variants", "harnesses = [\"poo\"]\nvariants = [\"personal\", \"cloud\"]\n"},
		{"skill_sets", "harnesses = [\"poo\"]\nskill_sets = [\"review\"]\n"},
		{"multiple harnesses", "harnesses = [\"poo\", \"opencode\"]\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, ws := testResolver(t, "", errors.New("no remote"))
			if err := os.WriteFile(filepath.Join(ws, "yarn.lock"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			src := t.TempDir()
			for _, dir := range []string{"shared", "harnesses/poo", "harnesses/opencode"} {
				if err := os.MkdirAll(filepath.Join(src, dir), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			useProfile(t, r, "[workspace]\nmode = \"rw\"\n[botfiles]\nsource = \""+src+"\"\n"+tc.body)
			_, err := r.Resolve(Options{Profile: "p", Spec: "afresh/scanner"})
			if err == nil || !strings.Contains(err.Error(), "botfiles.toml is required for variant, variants, skill_sets, or multiple harnesses") {
				t.Fatalf("Resolve = %v, want the botfiles.toml requirement", err)
			}
		})
	}
}

func TestResolveBotfilesAgentToolsOnRemoteEngines(t *testing.T) {
	r, ws := testResolver(t, "", errors.New("no remote"))
	if err := os.WriteFile(filepath.Join(ws, "yarn.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	src := manifestTree(t)
	// SSH runs containers and installs agent tools into its own remote cache.
	useEngineProfile(t, r, "engine = \"ssh\"\n[remote]\nhost = \"builder\"\n[workspace]\nmode = \"ro\"\n[botfiles]\nsource = \""+src+"\"\nharnesses = [\"poo\"]\n")
	p, err := r.Resolve(Options{Profile: "p", Spec: "afresh"})
	if err != nil {
		t.Fatal(err)
	}
	if p.AgentTools == nil || p.AgentTools.CacheHost != "" || p.AgentTools.CacheGuest != agentToolsGuest || len(p.AgentTools.MiseTOML) == 0 {
		t.Fatalf("ssh agent tools = %+v, want remote mise tools with guest %q", p.AgentTools, agentToolsGuest)
	}
	if p.Botfiles == nil || !p.Botfiles.Manifest {
		t.Fatalf("botfiles = %+v", p.Botfiles)
	}
	// Boxery runs directly in a pooled VM and skips container tool caches.
	useEngineProfile(t, r, "engine = \"boxery\"\n[boxery]\nhost = \"builder\"\n[workspace]\nmode = \"ro\"\n[botfiles]\nsource = \""+src+"\"\nharnesses = [\"poo\"]\n")
	q, err := r.Resolve(Options{Profile: "p", Spec: "afresh"})
	if err != nil {
		t.Fatal(err)
	}
	if q.AgentTools != nil {
		t.Fatalf("boxery engine resolved agent tools: %+v", q.AgentTools)
	}
}

func TestResolveBotfilesAgentToolsOverlap(t *testing.T) {
	r, ws := testResolver(t, "", errors.New("no remote"))
	if err := os.WriteFile(filepath.Join(ws, "yarn.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	src := manifestTree(t)
	useProfile(t, r, "[workspace]\nmode = \"rw\"\n[mounts]\nreadonly = [\"/var/cache/paddock/agent-tools\"]\n[botfiles]\nsource = \""+src+"\"\nharnesses = [\"poo\"]\n")
	_, err := r.Resolve(Options{Profile: "p", Spec: "afresh/scanner"})
	if err == nil || !strings.Contains(err.Error(), "overlaps mount") {
		t.Fatalf("Resolve = %v, want an overlap error", err)
	}
}

func TestResolveBotfilesAgentAndProjectToolsStayIndependent(t *testing.T) {
	r, ws := testResolver(t, "", errors.New("no remote"))
	if err := os.WriteFile(filepath.Join(ws, "yarn.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	src := manifestTree(t)
	useProfile(t, r, "[workspace]\nmode = \"rw\"\n[botfiles]\nsource = \""+src+"\"\nharnesses = [\"poo\"]\n")
	manifest := "version=1\ntools.node='22'\n"
	if err := os.WriteFile(filepath.Join(ws, "paddock.toml"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := Options{Profile: "p", Spec: "afresh/scanner", Workspace: ws}
	p, err := r.Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	if p.AgentTools == nil || p.Tools == nil {
		t.Fatalf("tools = %+v agent = %+v", p.Tools, p.AgentTools)
	}
	if p.AgentTools.CacheHost == p.Tools.CacheHost || p.AgentTools.CacheGuest == p.Tools.CacheGuest {
		t.Fatalf("caches are not separate: %+v %+v", p.AgentTools, p.Tools)
	}
	if want := filepath.Join(CacheRoot(r.Home), "agent-tools", p.AgentTools.Target, p.AgentTools.Hash); p.AgentTools.CacheHost != want {
		t.Errorf("agent host = %q, want %q", p.AgentTools.CacheHost, want)
	}
	agentKey := p.AgentTools.Hash

	// A project tool change must leave the agent toolchain untouched.
	if err := os.WriteFile(filepath.Join(ws, "paddock.toml"), []byte("version=1\ntools.node='24'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	q, err := r.Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	if q.AgentTools.Hash != agentKey || q.AgentTools.CacheHost != p.AgentTools.CacheHost {
		t.Errorf("project change invalidated agent tools: %q -> %q", agentKey, q.AgentTools.Hash)
	}
	if q.Tools.Hash == p.Tools.Hash {
		t.Errorf("project tool change left the project cache unchanged")
	}
}

func TestResolveBotfilesAgentToolsFollowBwrapTarget(t *testing.T) {
	r, ws := testResolver(t, "", errors.New("no remote"))
	if err := os.WriteFile(filepath.Join(ws, "yarn.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	src := manifestTree(t)
	useEngineProfile(t, r, "engine = \"bwrap\"\n[workspace]\nmode = \"rw\"\n[botfiles]\nsource = \""+src+"\"\nharnesses = [\"poo\"]\n")
	p, err := r.Resolve(Options{Profile: "p", Spec: "afresh/scanner"})
	if err != nil {
		t.Fatal(err)
	}
	want := runtime.GOOS + "-" + runtime.GOARCH
	if p.AgentTools == nil || p.AgentTools.Target != want {
		t.Fatalf("agent tools = %+v, want target %q", p.AgentTools, want)
	}
	if p.AgentTools.CacheGuest != p.AgentTools.CacheHost {
		t.Errorf("bwrap guest = %q, want the host path %q", p.AgentTools.CacheGuest, p.AgentTools.CacheHost)
	}
}

// useEngineProfile writes a profile whose body supplies its own engine line.
func useEngineProfile(t *testing.T, r *Resolver, body string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "profiles"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "profiles", "p.toml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	r.Root = config.Root{Dir: dir}
}
