package resolve

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/plan"
)

func testResolver(t *testing.T, origin string, originErr error) (*Resolver, string) {
	t.Helper()
	home := t.TempDir()
	ws := t.TempDir()
	if err := os.Mkdir(filepath.Join(ws, "repo"), 0o755); err != nil {
		t.Fatal(err)
	}
	r := New(config.Root{Dir: filepath.Join("testdata", "root")}, home)
	r.Cwd = func() (string, error) { return ws, nil }
	r.Origin = func(string) (string, error) { return origin, originErr }
	return r, ws
}

func TestSpecSelection(t *testing.T) {
	tests := []struct {
		name       string
		spec       string
		origin     string
		originErr  error
		wantSpec   string
		wantErrSub string
	}{
		{"flag wins over origin", "afresh", "git@github.com:afresh/scanner.git", nil, "afresh", ""},
		{"origin match wins over default", "", "https://github.com/afresh/scanner.git", nil, "afresh/scanner", ""},
		{"origin without spec falls back to default", "", "https://github.com/other/repo.git", nil, "afresh", ""},
		{"no origin falls back to default", "", "", errors.New("no remote"), "afresh", ""},
		{"unparseable origin falls back to default", "", "/tmp/x.git", nil, "afresh", ""},
		{"unknown explicit spec", "ghost", "", nil, "", "ghost"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := testResolver(t, tc.origin, tc.originErr)
			p, err := r.Resolve(Options{Profile: "fixer", Spec: tc.spec})
			if tc.wantErrSub != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrSub) {
					t.Fatalf("want error containing %q, got %v", tc.wantErrSub, err)
				}
				return
			}
			if err != nil || p.Spec != tc.wantSpec {
				t.Fatalf("got %v, %v; want spec %q", p, err, tc.wantSpec)
			}
		})
	}
}

func TestSpecSelectionSurfacesBrokenOriginSpec(t *testing.T) {
	r, _ := testResolver(t, "https://github.com/o/r.git", nil)
	r.Source = fakeSource{specs: map[string]fakeSpec{"o/r": op("[env\n")}}
	_, err := r.Resolve(Options{Profile: "fixer"})
	if err == nil || !strings.Contains(err.Error(), `spec "o/r"`) || strings.Contains(err.Error(), "no spec selected") {
		t.Fatalf("want the broken spec's error, got %v", err)
	}
}

func TestSpecSelectionNoDefault(t *testing.T) {
	r, _ := testResolver(t, "", errors.New("no remote"))
	_, err := r.Resolve(Options{Profile: "nodefault"})
	if err == nil || !strings.Contains(err.Error(), "default_spec") || !strings.Contains(err.Error(), "origin") {
		t.Fatalf("want error naming what was tried, got %v", err)
	}
}

func TestResolvePlan(t *testing.T) {
	r, ws := testResolver(t, "", errors.New("no remote"))
	realWS, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	p, err := r.Resolve(Options{Profile: "fixer", Spec: "afresh/scanner", Argv: []string{"claude"}})
	if err != nil {
		t.Fatal(err)
	}
	if p.Workspace != realWS {
		t.Errorf("workspace = %q, want symlink-resolved cwd %q", p.Workspace, realWS)
	}
	if got := strings.Join(p.SpecChain, ","); got != "afresh,afresh/scanner" {
		t.Errorf("chain = %s", got)
	}
	if strings.Join(p.Argv, " ") != "claude" {
		t.Errorf("argv = %q", p.Argv)
	}
	if p.Profile != "fixer" || p.Engine != "apple-container" || p.Limits != (plan.Limits{CPUs: 4, Memory: "6G"}) {
		t.Errorf("profile %q engine %q limits %+v", p.Profile, p.Engine, p.Limits)
	}
	absRoot, err := filepath.Abs(filepath.Join("testdata", "root"))
	if err != nil {
		t.Fatal(err)
	}
	wantDF := filepath.Join(absRoot, "images", "afresh", "Dockerfile")
	wantLayers := []plan.ImageLayer{{Spec: "afresh", Dockerfile: wantDF, Context: filepath.Dir(wantDF)}}
	if len(p.Image.Layers) != 1 || p.Image.Layers[0] != wantLayers[0] {
		t.Errorf("layers = %+v, want %+v", p.Image.Layers, wantLayers)
	}
	wantMounts := []plan.Mount{
		{Host: realWS, Guest: realWS, ReadOnly: false},
		{Host: filepath.Join(realWS, "repo"), Guest: filepath.Join(realWS, "repo"), ReadOnly: true},
		{Host: r.Home + "/.botfiles/skills", Guest: r.Home + "/.botfiles/skills", ReadOnly: true},
		{Host: r.Home + "/.botfiles/agents", Guest: r.Home + "/.botfiles/agents", ReadOnly: true},
		{Host: r.Home + "/Code/_notes/plans", Guest: r.Home + "/Code/_notes/plans", ReadOnly: true},
	}
	if len(p.Mounts) != len(wantMounts) {
		t.Fatalf("mounts = %+v", p.Mounts)
	}
	for i, m := range wantMounts {
		if p.Mounts[i] != m {
			t.Errorf("mount %d = %+v, want %+v", i, p.Mounts[i], m)
		}
	}
	if got := strings.Join(p.Network.Hosts, ","); got != "api.anthropic.com,downloads.claude.ai" {
		t.Errorf("run hosts = %s", got)
	}
	var token *plan.EnvVar
	for i := range p.Env {
		if p.Env[i].Name == "CLAUDE_CODE_OAUTH_TOKEN" {
			token = &p.Env[i]
		}
	}
	if token == nil || token.Source != "file" || token.Ref != r.Home+"/.secrets/claude.token" || token.Value != "" {
		t.Errorf("token env = %+v", token)
	}
	if _, err := json.Marshal(p); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(ws, "yarn.lock"), []byte("lock v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sp, err := r.Resolve(Options{Profile: "fixer", Spec: "afresh/scanner", Phase: "setup"})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(sp.Argv, " "); got != "yarn install --immutable" {
		t.Errorf("setup argv = %q", got)
	}
	if got := strings.Join(sp.Network.Sets, ","); got != "anthropic,registries" {
		t.Errorf("setup sets = %s", got)
	}
	if got := strings.Join(sp.Network.Hosts, ","); got != "api.anthropic.com,downloads.claude.ai,registry.npmjs.org,registry.yarnpkg.com" {
		t.Errorf("setup hosts = %s", got)
	}
	if got := strings.Join(p.Network.Sets, ","); got != "anthropic" {
		t.Errorf("run sets = %s", got)
	}
}

func TestResolveErrors(t *testing.T) {
	tests := []struct {
		name    string
		opts    Options
		profile string
		wantErr string
	}{
		{"unknown egress set", Options{Spec: "afresh"}, "badset", "unknown egress set \"nope\""},
		{"relative mount", Options{Spec: "afresh"}, "relmount", "must be absolute"},
		{"skills not under ro mount", Options{Spec: "afresh"}, "skills", "not under a read-only mount"},
		{"setup phase without setup command", Options{Spec: "afresh", Phase: "setup"}, "fixer", "no [setup] command"},
		{"setup with a read-only workspace", Options{Spec: "afresh/scanner", Phase: "setup"}, "rowsro", "setup needs a read-write workspace; profile \"rowsro\" workspace.mode is ro"},
		{"setup with caller argv", Options{Spec: "afresh/scanner", Phase: "setup", Argv: []string{"sh"}}, "rows", "do not pass a command"},
		{"workspace is a file", Options{Spec: "afresh", Workspace: "FILE"}, "fixer", "is not a directory"},
		{"bad phase", Options{Spec: "afresh", Phase: "build"}, "fixer", "phase"},
		{"profile env collides with spec env", Options{Spec: "afresh"}, "envclash", "both the profile and the spec chain"},
		{"workspace readonly escapes", Options{Spec: "afresh"}, "wsescape", "inside the workspace"},
		{"missing workspace", Options{Spec: "afresh", Workspace: "/nonexistent/dir"}, "fixer", "workspace"},
		{"unknown profile key", Options{Spec: "afresh"}, "unknownkey", "bogus"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := testResolver(t, "", errors.New("none"))
			tc.opts.Profile = tc.profile
			if tc.opts.Workspace == "FILE" {
				f := filepath.Join(t.TempDir(), "f")
				if err := os.WriteFile(f, nil, 0o644); err != nil {
					t.Fatal(err)
				}
				tc.opts.Workspace = f
			}
			_, err := r.Resolve(tc.opts)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestCacheDir(t *testing.T) {
	ws := t.TempDir()
	write := func(c string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(ws, "yarn.lock"), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a")
	d1, err := CacheDir("/h", "afresh/scanner", ws, "yarn.lock")
	if err != nil {
		t.Fatal(err)
	}
	// sha256("a") = ca978112ca1bbdca...
	if want := "/h/.cache/paddock/afresh/scanner/ca978112ca1bbdca"; d1 != want {
		t.Errorf("dir = %s, want %s", d1, want)
	}
	if d2, _ := CacheDir("/h", "afresh/scanner", ws, "yarn.lock"); d2 != d1 {
		t.Errorf("same key gave %s and %s", d1, d2)
	}
	write("b")
	if d3, _ := CacheDir("/h", "afresh/scanner", ws, "yarn.lock"); d3 == d1 {
		t.Error("changed key kept the same dir")
	}
	if _, err := CacheDir("/h", "afresh/scanner", ws, "missing.lock"); err == nil || !strings.Contains(err.Error(), "cache_key") {
		t.Errorf("missing key file: %v", err)
	}
}

func TestSetupPhasePlan(t *testing.T) {
	r, ws := testResolver(t, "", errors.New("no remote"))
	if _, err := r.Resolve(Options{Profile: "rows", Spec: "afresh/scanner", Phase: "setup"}); err == nil || !strings.Contains(err.Error(), "cache_key") {
		t.Fatalf("missing cache key file: err = %v", err)
	}
	if err := os.WriteFile(filepath.Join(ws, "yarn.lock"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	real, _ := filepath.EvalSymlinks(ws)
	setup, err := r.Resolve(Options{Profile: "rows", Spec: "afresh/scanner", Phase: "setup"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := r.Resolve(Options{Profile: "rows", Spec: "afresh/scanner"})
	if err != nil {
		t.Fatal(err)
	}
	want := plan.Mount{Host: real, Guest: real}
	if setup.Mounts[0] != want || run.Mounts[0] != want {
		t.Errorf("workspace mounts: setup %+v, run %+v, want %+v", setup.Mounts[0], run.Mounts[0], want)
	}
	if sub := setup.Mounts[1]; sub.Guest != filepath.Join(real, "repo") || !sub.ReadOnly {
		t.Errorf("readonly subpath mount = %+v", sub)
	}
	wantHost := filepath.Join(r.Home, ".cache", "paddock", "afresh", "scanner", "ca978112ca1bbdca")
	wantCache := plan.Mount{Host: wantHost, Guest: "/var/cache/paddock/setup"}
	if !slices.Contains(setup.Mounts, wantCache) || setup.Setup.CacheHost != wantHost {
		t.Errorf("mounts = %+v, cache host = %s; want cache mount %+v", setup.Mounts, setup.Setup.CacheHost, wantCache)
	}
	for _, m := range run.Mounts {
		if m.Guest == "/var/cache/paddock/setup" {
			t.Error("run phase mounts the setup cache")
		}
	}
}

func TestSchemaAgainstResolver(t *testing.T) {
	stress := jsonschema.NewCompiler()
	// Stress line anchors so $ can match before a final LF. This is not a Python emulation.
	stress.UseRegexpEngine(func(pattern string) (jsonschema.Regexp, error) {
		return regexp.Compile("(?m)" + pattern)
	})
	consumers := map[string]*jsonschema.Compiler{"default": jsonschema.NewCompiler(), "line anchors": stress}
	schemas := make(map[string]map[string]*jsonschema.Schema)
	for _, name := range []string{"profile", "spec", "project-v1"} {
		schemas[name] = make(map[string]*jsonschema.Schema)
		for consumer, compiler := range consumers {
			schema, err := compiler.Compile(filepath.Join("..", "..", "schemas", name+".json"))
			if err != nil {
				t.Fatalf("compile %s (%s): %v", name, consumer, err)
			}
			schemas[name][consumer] = schema
		}
	}
	check := func(t *testing.T, schema, body string, wantReject bool) {
		t.Helper()
		var data map[string]any
		if err := toml.Unmarshal([]byte(body), &data); err != nil {
			t.Fatalf("fixture is not TOML: %v", err)
		}
		for consumer, validator := range schemas[schema] {
			if err := validator.Validate(data); (err != nil) != wantReject {
				t.Errorf("editor %s (%s; want refusal: %t): %v\n%s", schema, consumer, wantReject, err, body)
			}
		}
	}
	resolve := func(t *testing.T, r *Resolver, opts Options, reason string) *Resolution {
		t.Helper()
		p, err := r.Resolve(opts)
		if reason == "" && err != nil || reason != "" && (err == nil || !strings.Contains(err.Error(), reason)) {
			t.Fatalf("resolve: %v, want error containing %q (empty means success)", err, reason)
		}
		return p
	}

	t.Run("operator", func(t *testing.T) {
		r, ws, opts := projectResolver(t)
		const bwrap = "engine='bwrap'\nworkspace.mode='rw'\n"
		const podman = "engine='podman'\nworkspace.mode='rw'\n"
		const cmd = "setup.command=['true']\n"
		const key = "setup.cache_key='tool.lock'\n"
		const cacheDir = "/var/cache/paddock/tools"
		const dir = "setup.cache_dir='" + cacheDir + "'\n"
		const allowlist = "network.policy='allowlist'\nnetwork.setup=['tools']\n"
		const egress = "egress.tools=['example.org']\n"
		const child = "extends='generic'\n"
		const digest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		profile := r.Root.ProfilePath(opts.Profile)
		base := r.Root.SpecPath("generic")
		leaf := r.Root.SpecPath("child")
		lock := filepath.Join(ws, "tool.lock")
		put(t, lock, "fixture")
		opts.Spec = "child"
		for _, tc := range []struct {
			name, profile, base, child, phase string
			rejectedDoc, reason               string
			cache                             bool
		}{
			{"omitted limits", bwrap, cmd, child, "setup", "", "", false},
			{"literal zero and empty", bwrap + "limits.cpus=0\nlimits.memory=''\n", cmd, child, "setup", "", "", false},
			{"nonzero CPU", bwrap + "limits.cpus=2\n", cmd, child, "setup", "profile", "cannot enforce cpu or memory limits", false},
			{"nonempty memory", bwrap + "limits.memory='0G'\n", cmd, child, "setup", "profile", "cannot enforce cpu or memory limits", false},
			{"container limits", podman + "limits.cpus=2\nlimits.memory='1G'\n", cmd, child, "setup", "", "", false},
			{"negative CPU", podman + "limits.cpus=-1\n", cmd, child, "setup", "profile", "must not be negative", false},
			{"fractional CPU", podman + "limits.cpus=1.5\n", cmd, child, "setup", "profile", "cannot decode TOML float", false},
			{"integral TOML float is still a float", podman + "limits.cpus=1.0\n", cmd, child, "setup", "", "cannot decode TOML float", false},
			{"string CPU", bwrap + "limits.cpus='0'\n", cmd, child, "setup", "profile", "cannot decode TOML string", false},
			{"memory needs a unit", podman + "limits.memory='0'\n", cmd, child, "setup", "profile", "must look like", false},
			{"memory with trailing LF", podman + "limits.memory=\"1G\\n\"\n", cmd, child, "setup", "profile", "limits.memory:", false},
			{"bundle digest with trailing LF", podman + "botfiles.starter.path='/bundle'\nbotfiles.starter.digest=\"" + digest + "\\n\"\n", cmd, child, "run", "profile", `botfiles."starter": expected a binding name, path and sha256 digest`, false},
			{"unknown engine", "engine='other'\nworkspace.mode='rw'\n", cmd, child, "setup", "profile", "is not supported", false},
			{"missing engine", "workspace.mode='rw'\n", cmd, child, "setup", "profile", "is not supported", false},
			{"unknown network policy", podman + "network.policy='other'\n", cmd, child, "setup", "profile", "network.policy:", false},
			{"named workspace needs path", bwrap + "workspaces.extra.mode='ro'\n", cmd, child, "setup", "profile", "workspaces.extra.path: required", false},
			{"bwrap allowlist", bwrap + allowlist, cmd + egress, child, "setup", "profile", "cannot enforce an egress allowlist", false},
			{"podman allowlist setup", podman + allowlist, cmd + egress, child, "setup", "", "", false},
			{"podman allowlist run needs run sets", podman + allowlist, cmd + egress, child, "run", "", "network.run: allowlist policy needs at least one egress set", false},
			{"setup needs writable workspace", "engine='bwrap'\nworkspace.mode='ro'\n", cmd, child, "setup", "", "setup needs a read-write workspace", false},
			{"run without command", bwrap, "", child, "run", "", "", false},
			{"setup without command", bwrap, "", child, "setup", "", "defines no [setup] command", false},
			{"both cache values empty", bwrap, "setup.cache_key=''\nsetup.cache_dir=''\n", child, "run", "", "", false},
			{"cache without command", bwrap, key + dir, child, "run", "spec", "set without command", false},
			{"key alone without command", bwrap, key, child, "run", "spec", "setup: cache_key/cache_dir set without command", false},
			{"dir alone without command", bwrap, dir, child, "run", "spec", "setup: cache_key/cache_dir set without command", false},
			{"cache with empty argv", bwrap, "setup.command=[]\n" + key + dir, child, "setup", "spec", "set without command", false},
			{"legacy empty argv0", bwrap, "setup.command=['']\n", child, "setup", "", "", false},
			{"key alone in setup", bwrap, cmd + key, child, "setup", "", "must be set together", false},
			{"dir alone in setup", bwrap, cmd + dir, child, "setup", "", "must be set together", false},
			{"key alone in run", bwrap, cmd + key, child, "run", "", "", false},
			{"dir alone in run", bwrap, cmd + dir, child, "run", "", "", false},
			{"cache pair in run", bwrap, cmd + key + dir, child, "run", "", "", false},
			{"parent command cannot satisfy child", bwrap, cmd, child + key + dir, "setup", "child", "set without command", false},
			{"both documents define a command", bwrap, cmd + key, child + cmd + dir, "setup", "", "setup.command: already defined by a parent spec", false},
			{"unclean cache path even in run", bwrap, cmd + key + "setup.cache_dir='/var/cache/paddock/tools/'\n", child, "run", "", "must be a clean absolute path strictly under", false},
			{"image context without Dockerfile", bwrap, cmd + "image.context='src'\n", child, "setup", "spec", "image.context: set without image.dockerfile", false},
			{"mise pin without Dockerfile", bwrap, "image.mise_sha256='" + digest + "'\n", child, "run", "spec", "image.mise_sha256: expected a sha256 digest and image.dockerfile", false},
			{"mise pin with trailing LF", bwrap, "image.dockerfile='Dockerfile'\nimage.mise_sha256=\"" + digest + "\\n\"\n", child, "run", "spec", "image.mise_sha256: expected a sha256 digest and image.dockerfile", false},
			{"spec credential source", bwrap, "env.TOKEN='file:token'\n", child, "run", "", "specs may only set literal env values", false},
			{"profile hooks refused", bwrap + "[hooks]\n", cmd, child, "setup", "profile", "host hooks are not supported", false},
			{"spec hooks refused", bwrap, cmd + "[hooks]\n", child, "setup", "spec", "host hooks are not supported", false},
			{"cache pair with regular file", bwrap, cmd + key + dir, child, "setup", "", "", true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				check(t, "profile", tc.profile, tc.rejectedDoc == "profile")
				check(t, "spec", tc.base, tc.rejectedDoc == "spec")
				check(t, "spec", tc.child, tc.rejectedDoc == "child")
				put(t, profile, tc.profile)
				put(t, base, tc.base)
				put(t, leaf, tc.child)
				o := opts
				o.Phase = tc.phase
				p := resolve(t, r, o, tc.reason)
				if p == nil {
					return
				}
				cacheHost := ""
				if p.Setup != nil {
					cacheHost = p.Setup.CacheHost
				}
				mount, mounted := plan.Mount{}, false
				for _, m := range p.Mounts {
					if m.Guest == cacheDir {
						mount, mounted = m, true
					}
				}
				if mounted != tc.cache || (cacheHost != "") != tc.cache || tc.cache && (mount.ReadOnly || mount.Host != cacheHost) {
					t.Fatalf("cache host %q, mount %+v, want cache mounted rw: %t", cacheHost, mount, tc.cache)
				}
				switch tc.name {
				case "literal zero and empty":
					put(t, profile, bwrap)
					if !reflect.DeepEqual(p.Plan, resolve(t, r, o, "").Plan) {
						t.Fatal("literal zero/empty limits changed the plan")
					}
				case "cache pair with regular file":
					if err := os.Remove(lock); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(base, lock); err != nil {
						t.Fatal(err)
					}
					resolve(t, r, o, "resolves outside the workdir")
				}
			})
		}
	})

	t.Run("project", func(t *testing.T) {
		r, ws, opts := projectResolver(t)
		for _, tc := range []struct {
			name, body, reason string
			editorReject       bool
		}{
			{"version only", "version=1\n", "", false},
			{"case variant of version", "Version=1\n", "", true},
			{"setup without checkout inputs", "version=1\n[setup]\ncommand=['true','']\ninputs=[]\n", "", false},
			{"argv with CR and LF", "version=1\nsetup.command=[\"first\\n\",\"second\\r\\n\"]\nsetup.inputs=[]\n", "", false},
			{"missing version", "", "version: expected 1", true},
			{"unsupported version", "version=2\n", "version: expected 1", true},
			{"string version", "version='1'\n", "invalid TOML syntax or field type", true},
			{"inputs without command", "version=1\nsetup.inputs=[]\n", "setup.command: nonempty argv", true},
			{"command without inputs", "version=1\nsetup.command=['true']\n", "setup.inputs: required", true},
			{"empty argv", "version=1\nsetup.command=[]\nsetup.inputs=[]\n", "setup.command: nonempty argv", true},
			{"empty argv0", "version=1\nsetup.command=['']\nsetup.inputs=[]\n", "setup.command: nonempty argv", true},
			{"NUL in argv", "version=1\nsetup.command=['true',\"\\u0000\"]\nsetup.inputs=[]\n", "setup.command: NUL is not allowed", true},
			{"NUL after newline in argv", "version=1\nsetup.command=['true',\"ok\\n\\u0000\"]\nsetup.inputs=[]\n", "setup.command: NUL is not allowed", true},
			{"wrong input element type", "version=1\nsetup.command=['true']\nsetup.inputs=[1]\n", "invalid TOML syntax or field type", true},
			{"unknown tools manifest", "version=1\ntools.manifest='other.toml'\n", "tools.manifest: expected", true},
			{"invalid bundle name", "version=1\nbotfiles.bundle='bad name'\n", "botfiles.bundle: expected", true},
			{"bundle name with trailing LF", "version=1\nbotfiles.bundle=\"starter\\n\"\n", "botfiles.bundle: expected an operator binding name", true},
			{"project engine refused", "version=1\nengine='podman'\n", "unknown key", true},
			{"unknown nested key", "version=1\nsetup.command=['true']\nsetup.inputs=[]\nsetup.cache_dir='elsewhere'\n", "unknown key", true},
			{"missing protection directory", "version=1\nprotect=['missing']\n", `protect "missing"`, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				check(t, "project-v1", tc.body, tc.editorReject)
				put(t, filepath.Join(ws, config.ProjectFile), tc.body)
				if p := resolve(t, r, opts, tc.reason); p != nil && (p.Project == nil || p.Project.Trust != "missing") {
					t.Fatalf("expected a project plan without consent, got %+v", p.Project)
				}
			})
		}
	})
}

func TestWorkdir(t *testing.T) {
	r, ws := testResolver(t, "", errors.New("no remote"))
	real, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(real, "review")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(sub, link); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, cwd string
		want      string
	}{
		{"equal", real, real},
		{"below", sub, sub},
		{"outside", outside, real},
		{"symlinked cwd resolves", link, sub},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r.Cwd = func() (string, error) { return tc.cwd, nil }
			p, err := r.Resolve(Options{Profile: "fixer", Spec: "afresh", Workspace: real})
			if err != nil {
				t.Fatal(err)
			}
			if p.Workspace != real || p.Workdir != tc.want {
				t.Errorf("workspace %q workdir %q, want workdir %q", p.Workspace, p.Workdir, tc.want)
			}
		})
	}
	r.Cwd = func() (string, error) { return "", errors.New("gone") }
	p, err := r.Resolve(Options{Profile: "fixer", Spec: "afresh", Workspace: real})
	if err != nil || p.Workdir != real {
		t.Errorf("unreadable cwd: workdir %q, err %v", p.Workdir, err)
	}
}

func TestSetupCacheKeyFromWorkdir(t *testing.T) {
	r, ws := testResolver(t, "", errors.New("no remote"))
	real, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(real, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	lock := []byte("nested lock")
	if err := os.WriteFile(filepath.Join(sub, "yarn.lock"), lock, 0o644); err != nil {
		t.Fatal(err)
	}
	opts := Options{Profile: "rows", Spec: "afresh/scanner", Workspace: real, Phase: "setup"}

	r.Cwd = func() (string, error) { return sub, nil }
	p, err := r.Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(lock)
	wantHost := filepath.Join(r.Home, ".cache", "paddock", "afresh", "scanner", hex.EncodeToString(sum[:])[:16])
	if p.Setup.CacheHost != wantHost {
		t.Errorf("cache host = %s, want %s", p.Setup.CacheHost, wantHost)
	}

	r.Cwd = func() (string, error) { return real, nil }
	if _, err := r.Resolve(opts); err == nil || !strings.Contains(err.Error(), "setup.cache_key") {
		t.Errorf("cwd at workspace root: err = %v, want setup.cache_key error", err)
	}
}

func TestSetupPhaseDropsCredentials(t *testing.T) {
	r, ws := testResolver(t, "", errors.New("no remote"))
	if err := os.WriteFile(filepath.Join(ws, "yarn.lock"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	names := func(p *Resolution) string {
		var n []string
		for _, e := range p.Env {
			n = append(n, e.Name)
		}
		return strings.Join(n, ",")
	}
	run, err := r.Resolve(Options{Profile: "fixer", Spec: "afresh/scanner"})
	if err != nil {
		t.Fatal(err)
	}
	if got := names(run); !strings.Contains(got, "CLAUDE_CODE_OAUTH_TOKEN") || !strings.Contains(got, "HOST_NAME") {
		t.Fatalf("run env = %s", got)
	}
	setup, err := r.Resolve(Options{Profile: "fixer", Spec: "afresh/scanner", Phase: "setup"})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range setup.Env {
		if e.Source != plan.SourceLiteral {
			t.Errorf("setup env keeps credential %+v", e)
		}
	}
	if !strings.Contains(names(setup), "MODE") {
		t.Errorf("setup env lost literals: %s", names(setup))
	}
	if !slices.Contains(setup.Env, plan.EnvVar{Name: "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", Source: plan.SourceLiteral, Value: "1"}) {
		t.Errorf("setup env lost the spec env: %+v", setup.Env)
	}
}

func TestWorkspaceReadonlySymlinks(t *testing.T) {
	r, ws := testResolver(t, "", errors.New("no remote"))
	real, _ := filepath.EvalSymlinks(ws)
	repoDir := filepath.Join(real, "repo")
	resolve := func() (*Resolution, error) {
		return r.Resolve(Options{Profile: "fixer", Spec: "afresh"})
	}

	if err := os.Remove(repoDir); err != nil {
		t.Fatal(err)
	}
	if _, err := resolve(); err == nil || !strings.Contains(err.Error(), "workspace.readonly") {
		t.Errorf("missing subpath: err = %v", err)
	}

	if err := os.WriteFile(repoDir, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := resolve(); err == nil || !strings.Contains(err.Error(), "workspace.readonly") {
		t.Errorf("file subpath: err = %v", err)
	}
	os.Remove(repoDir)

	if err := os.Symlink(t.TempDir(), repoDir); err != nil {
		t.Fatal(err)
	}
	if _, err := resolve(); err == nil || !strings.Contains(err.Error(), "workspace.readonly") || !strings.Contains(err.Error(), "outside the workspace") {
		t.Errorf("escaping symlink: err = %v", err)
	}
	os.Remove(repoDir)

	target := filepath.Join(real, "elsewhere")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, repoDir); err != nil {
		t.Fatal(err)
	}
	p, err := resolve()
	if err != nil {
		t.Fatalf("inside symlink: %v", err)
	}
	if m := p.Mounts[1]; m != (plan.Mount{Host: target, Guest: target, ReadOnly: true}) {
		t.Errorf("mount = %+v, want the resolved path", m)
	}
}

// useProfile points r at a config root holding one profile, "p", with the
// given TOML body.
func useProfile(t *testing.T, r *Resolver, body string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "profiles"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "profiles", "p.toml"), []byte("engine = \"apple-container\"\n"+body), 0o644); err != nil {
		t.Fatal(err)
	}
	r.Root = config.Root{Dir: dir}
}

func TestNamedWorkspaces(t *testing.T) {
	r, ws := testResolver(t, "", errors.New("no remote"))
	if err := os.WriteFile(filepath.Join(ws, "yarn.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"api/locked", "lib"} {
		if err := os.MkdirAll(filepath.Join(r.Home, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	useProfile(t, r, `[workspace]
mode = "rw"
[workspaces.lib]
path = "~/lib"
[workspaces.api]
path = "~/api"
mode = "rw"
readonly = ["locked", "./locked"]`)
	opts := Options{Profile: "p", Spec: "afresh/scanner"}
	p, err := r.Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	main, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	if p.Workdir != main || p.Workspace != main {
		t.Fatalf("primary workspace changed: %s %s", p.Workspace, p.Workdir)
	}
	opts.Phase = plan.PhaseSetup
	setup, err := r.Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	for dir, ro := range map[string]bool{"api": false, "api/locked": true, "lib": true} {
		name := dir
		if dir == "api/locked" {
			name = ""
		}
		path, err := filepath.EvalSymlinks(filepath.Join(r.Home, dir))
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, m := range p.Mounts {
			if m.Guest == path {
				count++
			}
		}
		if count != 1 || !slices.ContainsFunc(p.Mounts, func(m plan.Mount) bool {
			return m.Host == path && m.Guest == path && m.ReadOnly == ro && m.Workspace == name
		}) || hasMount(setup.Mounts, path) {
			t.Errorf("%s: run mounts %v, setup mounts %v", dir, p.Mounts, setup.Mounts)
		}
	}
}

func TestNamedWorkspaceGuards(t *testing.T) {
	r, ws := testResolver(t, "", errors.New("no remote"))
	api := filepath.Join(r.Home, "api")
	if err := os.Mkdir(api, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"self": ".", "outside": ws} {
		if err := os.Symlink(target, filepath.Join(api, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(api, filepath.Join(ws, "redirect")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(ws, filepath.Join(r.Home, "alias")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ body, want string }{
		{`mode = "rw"`, "workspaces.api.path"},
		{`path = "~"
read_only = true`, "unknown key"},
		{`path = "~/alias/repo"`, "overlap"},
		{`path = "~/alias"`, "overlap"},
		{`path = "relative"`, "absolute"},
		{`path = "~/missing"`, "missing"},
		{`path = "~"
mode = "write"`, "workspaces.api.mode"},
		{`path = "~"`, "home"},
		{`path = "~/alias/redirect"`, "symlink"},
		{`path = "~/alias/../api"`, "parent traversal"},
		{`path = "~/api"
readonly = ["."]`, "root"},
		{`path = "~/api"
readonly = ["self"]`, "root"},
		{`path = "~/api"
readonly = ["outside"]`, "outside"},
		{`path = "~/api"
[workspaces.second]
path = "~/api"`, "overlap"},
		{`path = "~/api"
[mounts]
readonly = ["~"]`, "mounts.readonly"},
	} {
		useProfile(t, r, "[workspaces.api]\n"+tc.body)
		_, err := r.Resolve(Options{Profile: "p", Spec: "afresh"})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want %q, got %v", tc.body, tc.want, err)
		}
	}
}

func TestNamedWorkspacesRejectOperatorPaths(t *testing.T) {
	for _, tc := range []struct {
		name, mount, want string
		configDir         string
		links             [][2]string
		symlinkHome       bool
		extraDirs         []string
		files             []string
	}{
		{name: "default config parent", mount: ".config", want: "config root"},
		{name: "default config descendant", mount: ".config/paddock/profiles", want: "config root"},
		{name: "custom config parent", mount: "operator", configDir: "operator/paddock", want: "config root"},
		{name: "symlinked custom config target", mount: "operator", configDir: "config-link", links: [][2]string{{"config-link", "operator/paddock"}}, extraDirs: []string{"operator/paddock"}, want: "config root"},
		{name: "config chain", mount: "checkout", configDir: "config-link", links: [][2]string{{"config-link", "checkout/hop"}, {"checkout/hop", "../operator/paddock"}}, extraDirs: []string{"operator/paddock"}, want: "config root"},
		{name: "config traversal dependency", mount: "checkout", configDir: "config-link",
			links: [][2]string{{"config-link", "checkout/subdir/../../operator/paddock"}}, extraDirs: []string{"checkout/subdir", "operator/paddock"}, want: "config root"},
		{name: "config profiles target", mount: "profiles", links: [][2]string{{".config/paddock/profiles", "../../profiles"}}, want: "config profiles"},
		{name: "config projects target", mount: "specs", links: [][2]string{{".config/paddock/projects", "../../specs"}}, want: "config projects"},
		{name: "uncreated cache", mount: ".cache", want: "cache root"},
		{name: "cache descendant", mount: ".cache/paddock/bin", want: "cache root"},
		{name: "cache binaries target", mount: "binaries", links: [][2]string{{".cache/paddock/bin", "../../binaries"}}, want: "cache binaries"},
		{name: "symlinked cache with uncreated suffix", mount: "cache-target", links: [][2]string{{".cache", "cache-target"}}, want: "cache root"},
		{name: "symlinked cache path", mount: ".cache", links: [][2]string{{".cache/paddock", "../cache-target"}}, symlinkHome: true, extraDirs: []string{"cache-target"}, want: "cache root"},
		{name: "uncreated run state", mount: ".local/state", want: "state root"},
		{name: "run state descendant", mount: ".local/state/paddock/runs", want: "state root"},
		{name: "run state target", mount: "runs", links: [][2]string{{".local/state/paddock/runs", "../../../runs"}}, want: "run state"},
		{name: "symlinked run state", mount: "state-target", links: [][2]string{{".local/state", "../state-target"}}, want: "state root"},
		{name: "symlinked Claude state", mount: "claude-target", links: [][2]string{{".claude", "claude-target"}}, want: "managed home state"},
		{name: "symlinked Claude state file", mount: "claude-target", links: [][2]string{{".claude.json", "claude-target/state.json"}}, files: []string{"claude-target/state.json"}, want: "managed home state"},
		{name: "dangling Claude state allowed when disjoint", mount: "checkout", links: [][2]string{{".claude.json", "missing/state.json"}}},
		{name: "dangling Claude state overlap", mount: "checkout", links: [][2]string{{".claude.json", "checkout/state.json"}}, want: "overlaps managed home state"},
		{name: "dangling Claude state traversal dependency", mount: "checkout",
			links: [][2]string{{".claude.json", "checkout/missing/../../elsewhere/state.json"}}, want: "overlaps managed home state"},
		{name: "separately symlinked transcripts", mount: "transcripts", links: [][2]string{{".claude/projects", "../transcripts"}}, want: "transcript root"},
		{name: "dangling cache symlink", mount: "checkout", links: [][2]string{{".cache", "checkout/missing"}}, want: "resolve cache root"},
		{name: "config sibling allowed", mount: "operator/checkout", configDir: "operator/paddock"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := testResolver(t, "", errors.New("no remote"))
			if tc.symlinkHome {
				home := r.Home
				r.Home = filepath.Join(t.TempDir(), "home-link")
				if err := os.Symlink(home, r.Home); err != nil {
					t.Fatal(err)
				}
			}
			for _, dir := range append([]string{tc.mount}, tc.extraDirs...) {
				if err := os.MkdirAll(filepath.Join(r.Home, dir), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			for _, file := range tc.files {
				if err := os.WriteFile(filepath.Join(r.Home, file), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			configDir := filepath.Join(r.Home, ".config", "paddock")
			if tc.configDir != "" {
				configDir = filepath.Join(r.Home, tc.configDir)
			}
			for _, pair := range tc.links {
				link := filepath.Join(r.Home, pair[0])
				if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(pair[1], link); err != nil {
					t.Fatal(err)
				}
			}
			profiles := filepath.Join(configDir, "profiles")
			if err := os.MkdirAll(profiles, 0o700); err != nil {
				t.Fatal(err)
			}
			body := fmt.Sprintf("engine = \"apple-container\"\n[workspaces.extra]\npath = %q\nmode = \"rw\"\n", "~/"+tc.mount)
			if err := os.WriteFile(filepath.Join(profiles, "p.toml"), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			r.Root = config.Root{Dir: configDir}
			p, err := r.Resolve(Options{Profile: "p", Spec: "afresh"})
			if tc.want == "" {
				if err != nil || !slices.ContainsFunc(p.Mounts, func(m plan.Mount) bool {
					return m.Workspace == "extra" && !m.ReadOnly
				}) {
					t.Fatalf("expected writable named mount, got plan %v, error %v", p, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestNamedWorkspacesRejectActiveConfigTargets(t *testing.T) {
	for _, file := range []string{"profiles/p.toml", "projects/dev.toml"} {
		t.Run(file, func(t *testing.T) {
			r, _ := testResolver(t, "", errors.New("no remote"))
			r.Root.Dir = filepath.Join(r.Home, "config")
			r.Source = RootSource{Root: r.Root}
			checkout := filepath.Join(r.Home, "checkout")
			for _, dir := range []string{checkout, filepath.Join(r.Root.Dir, "profiles"), filepath.Join(r.Root.Dir, "projects")} {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			for name, data := range map[string]string{
				"profiles/p.toml":   "engine = \"bwrap\"\n[workspaces.extra]\npath = \"~/checkout\"\nmode = \"rw\"\n",
				"projects/dev.toml": "",
			} {
				path := filepath.Join(r.Root.Dir, name)
				if name == file {
					target := filepath.Join(checkout, filepath.Base(name))
					if err := os.Symlink(target, path); err != nil {
						t.Fatal(err)
					}
					path = target
				}
				if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := r.Resolve(Options{Profile: "p", Spec: "dev"}); err == nil || !strings.Contains(err.Error(), "overlaps config file") {
				t.Fatalf("expected active config overlap for %s, got %v", file, err)
			}
		})
	}
}

func TestNamedWorkspacesRejectCaseAliases(t *testing.T) {
	r, _ := testResolver(t, "", errors.New("no remote"))
	if err := os.MkdirAll(filepath.Join(r.Home, ".cache"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(r.Home, ".CACHE")); errors.Is(err, os.ErrNotExist) {
		t.Skip("test filesystem is case-sensitive")
	} else if err != nil {
		t.Fatal(err)
	}
	useProfile(t, r, "[workspaces.extra]\npath = \"~/.CACHE\"\nmode = \"rw\"\n")
	_, err := r.Resolve(Options{Profile: "p", Spec: "afresh"})
	if err == nil || !strings.Contains(err.Error(), "cache root") {
		t.Fatalf("expected overlap with the not-yet-created cache, got %v", err)
	}
	if err := os.MkdirAll(filepath.Join(r.Home, "extra", "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	useProfile(t, r, `[workspaces.parent]
path = "~/extra"
[workspaces.child]
path = "~/EXTRA/nested"`)
	_, err = r.Resolve(Options{Profile: "p", Spec: "afresh"})
	if err == nil || !strings.Contains(err.Error(), "overlaps workspace") {
		t.Fatalf("expected overlap between named workspaces, got %v", err)
	}

	mount := filepath.Join(r.Home, "EXTRA")
	profile := "[workspaces.extra]\npath = \"~/extra\"\nmode = \"rw\"\n"
	for _, source := range []string{"mounts", "context"} {
		t.Run(source, func(t *testing.T) {
			readonly := fmt.Sprintf("[%s]\nreadonly = [%q]\n", source, mount)
			spec := ""
			if source == "context" {
				spec = readonly
				readonly = ""
			}
			useProfile(t, r, profile+readonly)
			r.Source = fakeSource{specs: map[string]fakeSpec{"s": op(spec)}}
			_, err := r.Resolve(Options{Profile: "p", Spec: "s"})
			if err == nil || !strings.Contains(err.Error(), source+".readonly:") ||
				!strings.Contains(err.Error(), "equals or contains the workspace") {
				t.Fatalf("expected rejection of read-only alias from %s, got %v", source, err)
			}
		})
	}
}

func TestPrimaryReadOnlyWorkspaceAllowsRedundantRoot(t *testing.T) {
	r, _ := testResolver(t, "", errors.New("no remote"))
	useProfile(t, r, "[workspace]\nreadonly = [\".\"]\n")
	p, err := r.Resolve(Options{Profile: "p", Spec: "afresh"})
	if err != nil || len(p.Mounts) == 0 || !p.Mounts[0].ReadOnly {
		t.Fatalf("expected a read-only workspace, got plan %v, error %v", p, err)
	}
}

func TestSetupIgnoresUnavailableNamedWorkspace(t *testing.T) {
	r, ws := testResolver(t, "", errors.New("no remote"))
	if err := os.WriteFile(filepath.Join(ws, "yarn.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	useProfile(t, r, "[workspace]\nmode = \"rw\"\n[workspaces.extra]\npath = \"~/missing\"\n")
	opts := Options{Profile: "p", Spec: "afresh/scanner", Phase: plan.PhaseSetup}
	if _, err := r.Resolve(opts); err != nil {
		t.Fatalf("setup should ignore a missing named workspace: %v", err)
	}
	opts.Phase = plan.PhaseRun
	if _, err := r.Resolve(opts); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("run should reject a missing named workspace, got %v", err)
	}
}

func TestMountPathRules(t *testing.T) {
	real := func(ws string) string {
		r, err := filepath.EvalSymlinks(ws)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	tests := []struct {
		name    string
		path    func(ws string) string
		spec    bool // path comes from the spec's context.readonly
		wantErr string
	}{
		{"profile equals workspace", func(ws string) string { return real(ws) }, false, "mounts.readonly"},
		{"profile contains workspace", func(ws string) string { return filepath.Dir(real(ws)) }, false, "mounts.readonly"},
		{"profile root", func(string) string { return "/" }, false, "mounts.readonly"},
		{"spec equals workspace", func(ws string) string { return real(ws) }, true, "context.readonly"},
		{"spec contains workspace", func(ws string) string { return filepath.Dir(real(ws)) }, true, "context.readonly"},
		{"profile colon", func(string) string { return "/opt/a:b" }, false, "mounts.readonly"},
		{"spec colon", func(string) string { return "/opt/a:b" }, true, "context.readonly"},
		{"profile paddock state", func(string) string { return "/run/paddock" }, false, "mounts.readonly"},
		{"profile below paddock secrets", func(string) string { return "/run/paddock-secrets/x" }, false, "mounts.readonly"},
		{"spec paddock log", func(string) string { return "/run/paddock-log" }, true, "context.readonly"},
		{"spec below paddock bin", func(string) string { return "/opt/paddock/bin" }, true, "context.readonly"},
		{"profile sibling of paddock bin", func(string) string { return "/opt/paddock2" }, false, ""},
		{"profile below workspace", func(ws string) string { return filepath.Join(real(ws), "repo") }, false, ""},
		{"spec below workspace", func(ws string) string { return filepath.Join(real(ws), "repo") }, true, ""},
		{"profile unresolvable source", func(ws string) string { return filepath.Join(real(ws), "file", "child") }, false, ""},
		{"spec unresolvable source", func(ws string) string { return filepath.Join(real(ws), "file", "child") }, true, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			src := fakeSource{specs: map[string]fakeSpec{"s": op("")}}
			r, ws := testResolver(t, "", errors.New("no remote"))
			r.Source = src
			if err := os.WriteFile(filepath.Join(ws, "file"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			path := tc.path(ws)
			if tc.spec {
				src.specs["s"] = op("[context]\nreadonly = [" + strconv.Quote(path) + "]\n")
				useProfile(t, r, "")
			} else {
				useProfile(t, r, "[mounts]\nreadonly = ["+strconv.Quote(path)+"]\n")
			}
			_, err := r.Resolve(Options{Profile: "p", Spec: "s", Workspace: ws})
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestAllowlistPhaseNeedsEgressSets(t *testing.T) {
	tests := []struct {
		name, body string
		phase      string
		wantErr    string
	}{
		{"run empty", "[network]\npolicy = \"allowlist\"\nsetup = [\"anthropic\"]\n", "", "network.run"},
		{"setup empty", "[network]\npolicy = \"allowlist\"\nrun = [\"anthropic\"]\n", plan.PhaseSetup, "network.setup"},
		{"setup empty is fine in run phase", "[network]\npolicy = \"allowlist\"\nrun = [\"anthropic\"]\n", "", ""},
		{"sets with no hosts", "[network]\npolicy = \"allowlist\"\nrun = [\"empty\"]\n", "", "define no hosts"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, ws := testResolver(t, "", errors.New("no remote"))
			useProfile(t, r, "[workspace]\nmode = \"rw\"\n"+tc.body)
			if err := os.WriteFile(filepath.Join(ws, "yarn.lock"), []byte("a"), 0o644); err != nil {
				t.Fatal(err)
			}
			r.Source = fakeSource{specs: map[string]fakeSpec{
				"s": op("[egress]\nanthropic = [\"api.anthropic.com\"]\nempty = []\n"),
			}}
			_, err := r.Resolve(Options{Profile: "p", Spec: "s", Phase: tc.phase})
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestClaudeOptIn(t *testing.T) {
	for _, tc := range []struct {
		profile, spec, command string
		want                   bool
	}{
		{"", "plain", "claude", false},
		{"[claude]", "plain", "sh", true},
		{"", "afresh", "sh", true},
	} {
		r, _ := testResolver(t, "", errors.New("no remote"))
		useProfile(t, r, tc.profile)
		if tc.spec == "plain" {
			r.Source = fakeSource{specs: map[string]fakeSpec{"plain": op("")}}
		}
		p, err := r.Resolve(Options{Profile: "p", Spec: tc.spec, Argv: []string{tc.command}})
		if err != nil {
			t.Fatal(err)
		}
		if p.Claude.PersistTranscripts != (tc.profile == "[claude]") {
			t.Errorf("%+v: unexpected transcript access: %+v", tc, p.Claude)
		}
		if p.Claude.Enabled != tc.want || (tc.spec == "afresh" && len(p.Claude.ManagedSettings) == 0) {
			t.Errorf("%+v: got %+v", tc, p.Claude)
		}
	}
}

func TestSetupPhaseHasNoClaudeState(t *testing.T) {
	r, ws := testResolver(t, "", errors.New("no remote"))
	if err := os.WriteFile(filepath.Join(ws, "yarn.lock"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	run, err := r.Resolve(Options{Profile: "fixer", Spec: "afresh/scanner"})
	if err != nil {
		t.Fatal(err)
	}
	if len(run.Claude.SeedFiles) == 0 || run.Claude.ManagedSettings == nil || run.Claude.Skills == "" || run.Claude.Agents == "" {
		t.Fatalf("run claude plan unexpectedly empty: %+v", run.Claude)
	}
	setup, err := r.Resolve(Options{Profile: "fixer", Spec: "afresh/scanner", Phase: plan.PhaseSetup})
	if err != nil {
		t.Fatal(err)
	}
	c := setup.Claude
	if !c.Enabled || len(c.SeedFiles) != 0 || c.SeedFiles == nil || c.ManagedSettings != nil || c.Skills != "" || c.Agents != "" {
		t.Errorf("setup claude plan = %+v, want empty", c)
	}
}

func TestOriginErrorsHideCredentials(t *testing.T) {
	tests := []struct {
		origin  string
		want    string
		notWant string
	}{
		{"https://user:tok@github.com/o/r/extra", "https://github.com/o/r/extra", "tok"},
		{"https://user:tok@github.com/o/r", "no spec \"o/r\" for origin \"https://github.com/o/r\"", "tok"},
		{"tok@github.com:a/b/c", "(scp-style remote)", "tok"},
		{"https://user:tok@[bad", "(unparseable URL)", "tok"},
	}
	for _, tc := range tests {
		t.Run(tc.origin, func(t *testing.T) {
			r, _ := testResolver(t, tc.origin, nil)
			_, err := r.Resolve(Options{Profile: "nodefault"})
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), tc.notWant) {
				t.Fatalf("want error containing %q and not %q, got %v", tc.want, tc.notWant, err)
			}
		})
	}
}

func TestImageDockerfileEscapingRootIsRejected(t *testing.T) {
	r, _ := testResolver(t, "", errors.New("no remote"))
	r.Source = RootSource{Root: r.Root}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "projects"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "projects", "esc.toml"), []byte("[image]\ndockerfile = \"../../Dockerfile\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.Source = RootSource{Root: config.Root{Dir: dir}}
	_, err := r.Resolve(Options{Profile: "fixer", Spec: "esc"})
	if err == nil || !strings.Contains(err.Error(), "image.dockerfile") || !strings.Contains(err.Error(), `"esc"`) {
		t.Fatalf("err = %v", err)
	}
}

func TestSetupPlanValidation(t *testing.T) {
	tests := []struct {
		name string
		s    Setup
		want string
	}{
		{"cache_dir inside root", Setup{CacheDir: "/var/cache/paddock/setup/yarn"}, ""},
		{"cache_dir shadowing /etc/hosts", Setup{CacheDir: "/etc/hosts"}, "setup.cache_dir"},
		{"cache_dir is the root itself", Setup{CacheDir: "/var/cache/paddock"}, "setup.cache_dir"},
		{"cache_dir is the root with slash", Setup{CacheDir: "/var/cache/paddock/"}, "setup.cache_dir"},
		{"cache_dir escapes with ..", Setup{CacheDir: "/var/cache/paddock/../../../etc"}, "setup.cache_dir"},
		{"cache_dir sibling prefix", Setup{CacheDir: "/var/cache/paddock-evil/x"}, "setup.cache_dir"},
		{"cache_dir relative", Setup{CacheDir: "var/cache/paddock/x"}, "setup.cache_dir"},
		{"cache_key escapes", Setup{CacheKey: "../../lock"}, "setup.cache_key"},
		{"cache_key absolute", Setup{CacheKey: "/etc/passwd"}, "setup.cache_key"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := setupPlan("a/b", tc.s)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), `"a/b"`) {
				t.Fatalf("err = %v, want one naming spec and %s", err, tc.want)
			}
		})
	}
}

func TestClaudeDirsHaveNoLinksBelowTheirMount(t *testing.T) {
	r, ws := testResolver(t, "", errors.New("no remote"))
	real, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	ro := t.TempDir()
	for _, d := range []string{filepath.Join(ro, "skills"), filepath.Join(real, "writable")} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	alias := filepath.Join(t.TempDir(), "alias")
	links := map[string]string{
		filepath.Join(ro, "agents"):           filepath.Join(real, "writable"),
		filepath.Join(ro, "dangling"):         filepath.Join(real, "later"),
		filepath.Join(real, "repo", "skills"): filepath.Join(ro, "skills"),
		alias:                                 ro,
	}
	for link, target := range links {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, key, mount, path, wantErr string
	}{
		{"real directory in a read-only mount", "skills", ro, filepath.Join(ro, "skills"), ""},
		{"missing directory in a read-only mount", "skills", ro, filepath.Join(ro, "none", "skills"), ""},
		{"read-only mount reached through a link", "skills", alias, filepath.Join(alias, "skills"), ""},
		{"link into the rw workspace", "skills", ro, filepath.Join(ro, "agents"), "not under a read-only mount"},
		{"path below a link into the rw workspace", "skills", ro, filepath.Join(ro, "agents", "x"), "not under a read-only mount"},
		{"dangling link into the rw workspace", "skills", ro, filepath.Join(ro, "dangling"), "not under a read-only mount"},
		{"link in a read-only subpath", "skills", ro, filepath.Join(real, "repo", "skills"), "not under a read-only mount"},
		{"rw workspace", "skills", ro, filepath.Join(real, "writable"), "not under a read-only mount"},
		{"agents real directory in a read-only mount", "agents", ro, filepath.Join(ro, "skills"), ""},
		{"agents link into the rw workspace", "agents", ro, filepath.Join(ro, "agents"), "claude.agents"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useProfile(t, r, fmt.Sprintf("[workspace]\nmode = \"rw\"\nreadonly = [\"repo\"]\n[mounts]\nreadonly = [%q]\n[claude]\n%s = %q\n", tc.mount, tc.key, tc.path))
			_, err := r.Resolve(Options{Profile: "p", Spec: "afresh"})
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want one containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestWorkspaceModeDefaultsToReadonly(t *testing.T) {
	r, ws := testResolver(t, "", errors.New("no remote"))
	real, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	useProfile(t, r, "[workspace]\nreadonly = [\"repo\"]\n")
	p, err := r.Resolve(Options{Profile: "p", Spec: "afresh"})
	if err != nil {
		t.Fatal(err)
	}
	if p.Mounts[0] != (plan.Mount{Host: real, Guest: real, ReadOnly: true}) {
		t.Errorf("workspace mount = %+v, want read-only", p.Mounts[0])
	}
}

func TestSeedFilesNeedDistinctNames(t *testing.T) {
	r, _ := testResolver(t, "", errors.New("no remote"))
	useProfile(t, r, "[claude]\nseed_files = [\"~/a/remote-settings.json\", \"~/b/remote-settings.json\"]\n")
	if _, err := r.Resolve(Options{Profile: "p", Spec: "afresh"}); err == nil || !strings.Contains(err.Error(), "claude.seed_files") {
		t.Errorf("colliding seed file names: err = %v", err)
	}
	useProfile(t, r, "[claude]\nseed_files = [\"~/a/remote-settings.json\", \"~/b/other.json\"]\n")
	if _, err := r.Resolve(Options{Profile: "p", Spec: "afresh"}); err != nil {
		t.Errorf("distinct seed file names: %v", err)
	}
}

func TestWorkspaceMountRules(t *testing.T) {
	r, _ := testResolver(t, "", errors.New("no remote"))
	ws := filepath.Join(t.TempDir(), "a:b")
	if err := os.Mkdir(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	useProfile(t, r, "")
	if _, err := r.Resolve(Options{Profile: "p", Spec: "afresh", Workspace: ws}); err == nil || !strings.Contains(err.Error(), "':'") {
		t.Errorf("workspace with ':': err = %v", err)
	}

	r, ws = testResolver(t, "", errors.New("no remote"))
	if err := os.Mkdir(filepath.Join(ws, "a:b"), 0o755); err != nil {
		t.Fatal(err)
	}
	useProfile(t, r, "[workspace]\nreadonly = [\"a:b\"]\n")
	_, err := r.Resolve(Options{Profile: "p", Spec: "afresh", Workspace: ws})
	if err == nil || !strings.Contains(err.Error(), "workspace.readonly") || !strings.Contains(err.Error(), "a:b") || !strings.Contains(err.Error(), "':'") {
		t.Errorf("workspace.readonly subpath with ':': err = %v", err)
	}
}
