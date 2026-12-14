package config

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func writeRoot(t *testing.T, files map[string]string) Root {
	t.Helper()
	dir := t.TempDir()
	for rel, content := range files {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return Root{Dir: dir}
}

func TestResolveRoot(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		home string
		want string
		fail bool
	}{
		{"explicit", map[string]string{"PADDOCK_CONFIG_DIR": "/x", "XDG_CONFIG_HOME": "/y"}, "/h", "/x", false},
		{"xdg", map[string]string{"XDG_CONFIG_HOME": "/y"}, "/h", "/y/paddock", false},
		{"home", nil, "/h", "/h/.config/paddock", false},
		{"nothing", nil, "", "", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, err := ResolveRoot(func(k string) string { return tc.env[k] }, tc.home)
			if (err != nil) != tc.fail || r.Dir != tc.want {
				t.Fatalf("got %q, %v", r.Dir, err)
			}
		})
	}
}

func TestInstanceConfig(t *testing.T) {
	for _, ttl := range []string{"10m", "0s", "-1s", "bad"} {
		r := writeRoot(t, map[string]string{"profiles/p.toml": "[instance]\nallow_shared_write=true\nidle_ttl='" + ttl + "'"})
		p, err := r.LoadProfile("p")
		if ttl == "bad" || ttl == "-1s" {
			if err == nil || !strings.Contains(err.Error(), "instance.idle_ttl") {
				t.Errorf("%s: %v", ttl, err)
			}
			continue
		}
		if err != nil || !p.Instance.AllowSharedWrite || p.Instance.IdleTTL != ttl {
			t.Errorf("%s: %v, %v", ttl, p, err)
		}
	}
	for _, key := range []string{"a.B_0-9", strings.Repeat("x", 64)} {
		if !ValidInstanceKey(key) {
			t.Errorf("rejected %q", key)
		}
	}
	for _, key := range []string{"", ".a", "a..b", "a/b", "a b", strings.Repeat("x", 65)} {
		if ValidInstanceKey(key) {
			t.Errorf("accepted %q", key)
		}
	}
}

func TestRemoteProfile(t *testing.T) {
	load := func(body string) (*Profile, error) {
		return writeRoot(t, map[string]string{"profiles/p.toml": "engine='ssh'\n[remote]\n" + body}).LoadProfile("p")
	}
	p, err := load("host='user@host'\nport=2222\nssh_options=['Compression=yes']")
	if err != nil || p.Remote.Port != 2222 {
		t.Fatal(p, err)
	}
	for _, rt := range []string{"auto", "docker", "podman"} {
		if _, err := load("host='a'\nruntime='" + rt + "'\n[limits]\ncpus=1\nmemory='1G'\n[network]\npolicy='allowlist'"); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range []string{"", "host='-o'", "host='two words'", "host='a'\nport=65536", "host='a'\nworkdir_root='/a/../b'", "host='a'\nworkdir_root='a'", "host='a'\nssh_options=['-F']", "host='a'\nruntime='host'", "host='a'\nruntime='bad'"} {
		if _, err := load(s); err == nil {
			t.Errorf("accepted %s", s)
		}
	}
}

func TestLoadProfile(t *testing.T) {
	const ok = `engine = "apple-container"
[workspace]
mode = "rw"
readonly = ["repo"]
[network]
policy = "allowlist"
run = ["anthropic"]
[limits]
cpus = 4
memory = "6G"
`
	tests := []struct {
		name    string
		body    string
		wantErr string
		check   func(t *testing.T, p *Profile)
	}{
		{"valid", ok, "", func(t *testing.T, p *Profile) {
			if p.Limits.CPUs != 4 {
				t.Fatalf("limits.cpus = %d, want 4", p.Limits.CPUs)
			}
			if !slices.Equal(p.Workspace.Readonly, []string{"repo"}) || !slices.Equal(p.Network.Run, []string{"anthropic"}) {
				t.Fatalf("workspace.readonly = %v, network.run = %v", p.Workspace.Readonly, p.Network.Run)
			}
		}},
		{"valid env, mounts, and claude", ok + "[env]\nA = \"1\"\n[mounts]\nreadonly = [\"~/x\"]\n[claude]\nseed_files = [\"CLAUDE.md\"]\nskills = \"~/s\"\nagents = \"~/a\"\n", "", func(t *testing.T, p *Profile) {
			if p.Env["A"] != "1" || !slices.Equal(p.Mounts.Readonly, []string{"~/x"}) {
				t.Fatalf("env = %v, mounts.readonly = %v", p.Env, p.Mounts.Readonly)
			}
			if !slices.Equal(p.Claude.SeedFiles, []string{"CLAUDE.md"}) || p.Claude.Skills != "~/s" || p.Claude.Agents != "~/a" {
				t.Fatalf("claude = %+v", p.Claude)
			}
		}},
		{"valid default_spec", "default_spec = \"owner/repo\"\n" + ok, "", nil},
		{"botfiles source required", ok + "[botfiles]\n", "botfiles.source: required", nil},
		{"botfiles adapter name", ok + "[botfiles]\nsource = \"~/botfiles\"\nadapter = \"../poo\"\n", "botfiles.adapter: invalid adapter name", nil},
		{"botfiles harness and variant selection", ok + "[botfiles]\nsource = \"~/botfiles\"\nharnesses = [\"poo\", \"claude\"]\nvariant = \"work\"\nskill_sets = [\"review\"]\n", "", func(t *testing.T, p *Profile) {
			b := p.Botfiles
			if !slices.Equal(b.Harnesses, []string{"poo", "claude"}) || b.Variant != "work" || !slices.Equal(b.SkillSets, []string{"review"}) || b.Adapter != "" {
				t.Fatalf("botfiles = %+v", b)
			}
		}},
		{"botfiles adapter and harnesses", ok + "[botfiles]\nsource = \"~/botfiles\"\nadapter = \"poo\"\nharnesses = [\"claude\"]\n", "adapter and harnesses are mutually exclusive", nil},
		{"botfiles harness name", ok + "[botfiles]\nsource = \"~/botfiles\"\nharnesses = [\"../poo\"]\n", "invalid harness name", nil},
		{"botfiles freeform variant and skill sets", ok + "[botfiles]\nsource = \"~/botfiles\"\nvariant = \"work flow\"\nskill_sets = [\"code review\"]\n", "", func(t *testing.T, p *Profile) {
			if p.Botfiles.Variant != "work flow" || !slices.Equal(p.Botfiles.SkillSets, []string{"code review"}) {
				t.Fatalf("botfiles = %+v", p.Botfiles)
			}
		}},
		{"botfiles empty skill set name", ok + "[botfiles]\nsource = \"~/botfiles\"\nskill_sets = [\"\"]\n", "empty skill set name", nil},
		{"botfiles composable variants", ok + "[botfiles]\nsource = \"~/botfiles\"\nvariants = [\"personal\", \"cloud\"]\n", "", func(t *testing.T, p *Profile) {
			if !slices.Equal(p.Botfiles.Variants, []string{"personal", "cloud"}) || p.Botfiles.Variant != "" {
				t.Fatalf("botfiles = %+v", p.Botfiles)
			}
		}},
		{"botfiles variant and variants", ok + "[botfiles]\nsource = \"~/botfiles\"\nvariant = \"work\"\nvariants = [\"cloud\"]\n", "variant and variants are mutually exclusive", nil},
		{"botfiles empty variant entry", ok + "[botfiles]\nsource = \"~/botfiles\"\nvariants = [\"work\", \"\"]\n", "empty variant name", nil},
		{"valid zero cpus", strings.Replace(ok, "cpus = 4", "cpus = 0", 1), "", func(t *testing.T, p *Profile) {
			if p.Limits.CPUs != 0 {
				t.Fatalf("limits.cpus = %d, want 0", p.Limits.CPUs)
			}
		}},
		{"valid ro mode", strings.Replace(ok, `"rw"`, `"ro"`, 1), "", func(t *testing.T, p *Profile) {
			if p.Workspace.Mode != "ro" {
				t.Fatalf("workspace.mode = %q, want \"ro\"", p.Workspace.Mode)
			}
		}},
		{"valid no optional tables", "engine = \"apple-container\"\n", "", func(t *testing.T, p *Profile) {
			if p.Workspace.Mode != "" || p.Network.Policy != "" {
				t.Fatalf("workspace.mode = %q, network.policy = %q, want both empty", p.Workspace.Mode, p.Network.Policy)
			}
		}},
		{"valid none policy", strings.Replace(ok, "allowlist", "none", 1), "", func(t *testing.T, p *Profile) {
			if p.Network.Policy != "none" {
				t.Fatalf("network.policy = %q, want \"none\"", p.Network.Policy)
			}
		}},
		{"valid host policy", strings.Replace(ok, "allowlist", "host", 1), "", func(t *testing.T, p *Profile) {
			if p.Network.Policy != "host" {
				t.Fatalf("network.policy = %q, want \"host\"", p.Network.Policy)
			}
		}},
		{"valid lowercase memory unit", strings.Replace(ok, "6G", "512m", 1), "", func(t *testing.T, p *Profile) {
			if p.Limits.Memory != "512m" {
				t.Fatalf("limits.memory = %q, want \"512m\"", p.Limits.Memory)
			}
		}},
		{"negative cpus", strings.Replace(ok, "cpus = 4", "cpus = -1", 1), "limits.cpus", nil},
		{"traversing default_spec", "default_spec = \"../x\"\n" + ok, "default_spec", nil},
		{"unknown top-level key", ok + "bogus = 1\n", "bogus", nil},
		{"unknown nested key", ok + "[network.extra]\nx = 1\n", "network.extra", nil},
		{"hooks table", ok + "[hooks]\npre = \"x\"\n", "host hooks are not supported", nil},
		{"empty hooks table", ok + "[hooks]\n", "host hooks are not supported", nil},
		{"auto engine", strings.Replace(ok, "apple-container", "auto", 1), "", func(t *testing.T, p *Profile) {
			if p.Engine != "auto" {
				t.Errorf("engine = %q; want auto", p.Engine)
			}
		}},
		{"auto engine with bwrap limits", strings.Replace(strings.Replace(ok, "apple-container", "auto", 1), "cpus = 4\n", "", 1), "", nil},
		{"empty engine", strings.Replace(ok, "engine = \"apple-container\"\n", "", 1), "", nil},
		{"podman engine", strings.Replace(ok, "apple-container", "podman", 1), "", func(t *testing.T, p *Profile) {
			if p.Engine != "podman" {
				t.Errorf("engine = %q; want podman", p.Engine)
			}
		}},
		{"docker engine", strings.Replace(ok, "apple-container", "docker", 1), "", func(t *testing.T, p *Profile) {
			if p.Engine != "docker" {
				t.Errorf("engine = %q; want docker", p.Engine)
			}
		}},
		{"bwrap engine", strings.Replace(strings.Replace(strings.Replace(strings.Replace(ok, "apple-container", "bwrap", 1), "policy = \"allowlist\"", "policy = \"none\"", 1), "cpus = 4\n", "", 1), "memory = \"6G\"\n", "", 1), "", func(t *testing.T, p *Profile) {
			if p.Engine != "bwrap" {
				t.Errorf("engine = %q; want bwrap", p.Engine)
			}
		}},
		{"bwrap with limits", strings.Replace(strings.Replace(ok, "apple-container", "bwrap", 1), "policy = \"allowlist\"", "policy = \"none\"", 1), "cannot enforce cpu or memory limits", nil},
		{"bwrap with allowlist", strings.Replace(strings.Replace(ok, "apple-container", "bwrap", 1), "policy = \"allowlist\"", "policy = \"allowlist\"", 1), "cannot enforce an egress allowlist", nil},
		{"bad engine", strings.Replace(ok, "apple-container", "containerd", 1), "want one of", nil},
		{"bad mode", strings.Replace(ok, `"rw"`, `"wx"`, 1), "workspace.mode", nil},
		{"bad policy", strings.Replace(ok, "allowlist", "open", 1), "network.policy", nil},
		{"bad run set name", strings.Replace(ok, `run = ["anthropic"]`, `run = ["-bad"]`, 1), "network.run", nil},
		{"bad setup set name", strings.Replace(ok, `run = ["anthropic"]`, "run = [\"anthropic\"]\nsetup = [\"a/b\"]", 1), "network.setup", nil},
		{"bad memory", strings.Replace(ok, "6G", "lots", 1), "limits.memory", nil},
		{"unit-less memory", strings.Replace(ok, "6G", "512", 1), "limits.memory", nil},
		{"bad env name", ok + "[env]\n\"A-B\" = \"x\"\n", "env.A-B", nil},
		{"syntax error", "engine = \n", "p.toml", nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := writeRoot(t, map[string]string{"profiles/p.toml": tc.body})
			p, err := r.LoadProfile("p")
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("got %+v, %v", p, err)
				}
				if tc.check != nil {
					tc.check(t, p)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || !strings.Contains(err.Error(), "p.toml") {
				t.Fatalf("want error containing %q and file name, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestLoadSpec(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantErr string
		check   func(t *testing.T, s *Spec)
	}{
		{"valid", "extends = \"afresh\"\n[egress]\na = [\"x.example.com\"]\n[context]\nreadonly = [\"~/x\"]\n", "", func(t *testing.T, s *Spec) {
			if s.Extends != "afresh" || !slices.Equal(s.Egress["a"], []string{"x.example.com"}) || !slices.Equal(s.Context.Readonly, []string{"~/x"}) {
				t.Fatalf("extends = %q, egress = %v, context.readonly = %v", s.Extends, s.Egress, s.Context.Readonly)
			}
		}},
		{"valid image", "[image]\ndockerfile = \"Dockerfile\"\ncontext = \"..\"\n", "", func(t *testing.T, s *Spec) {
			if s.Image.Dockerfile != "Dockerfile" || s.Image.Context != ".." {
				t.Fatalf("image = %+v", s.Image)
			}
		}},
		{"valid image without context", "[image]\ndockerfile = \"Dockerfile\"\n", "", nil},
		{"valid setup", "[setup]\ncommand = [\"yarn\", \"install\"]\ncache_key = \"yarn.lock\"\ncache_dir = \"/cache\"\n", "", func(t *testing.T, s *Spec) {
			if !slices.Equal(s.Setup.Command, []string{"yarn", "install"}) || s.Setup.CacheKey != "yarn.lock" || s.Setup.CacheDir != "/cache" {
				t.Fatalf("setup = %+v", s.Setup)
			}
		}},
		{"unknown key", "wat = 1\n", "wat", nil},
		{"rw mount key", "[mounts]\nreadwrite = [\"/x\"]\n", "mounts", nil},
		{"hooks table", "[hooks]\npre = \"x\"\n", "host hooks are not supported", nil},
		{"env file source", "[env]\nT = \"file:/x\"\n", "env.T", nil},
		{"env env source", "[env]\nT = \"env:X\"\n", "env.T", nil},
		{"literal env", "[env]\nT = \"1\"\n", "", nil},
		{"bad env name", "[env]\n\"A-B\" = \"x\"\n", "env.A-B", nil},
		{"bad egress host", "[egress]\na = [\"x/y\"]\n", "egress.a", nil},
		{"bad egress set name", "[egress]\n\"-bad\" = [\"x.example.com\"]\n", "egress.", nil},
		{"cache without command", "[setup]\ncache_key = \"yarn.lock\"\n", "setup", nil},
		{"context without dockerfile", "[image]\ncontext = \"x\"\n", "image.context", nil},
		{"bad extends", "extends = \"../x\"\n", "extends", nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := writeRoot(t, map[string]string{"projects/o/r.toml": tc.body})
			s, err := r.LoadSpec("o/r")
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				if tc.check != nil {
					tc.check(t, s)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || !strings.Contains(err.Error(), "r.toml") {
				t.Fatalf("want error containing %q and file name, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestLoadSpecMissing(t *testing.T) {
	r := writeRoot(t, nil)
	if _, err := r.LoadSpec("nope"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("want ErrNotExist, got %v", err)
	}
	if _, err := r.LoadSpec("a/b/c"); err == nil {
		t.Fatal("want error for three-segment ref")
	} else if errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid ref reported as missing: %v", err)
	}
	if _, err := r.LoadProfile("../x"); err == nil {
		t.Fatal("want error for traversing profile name")
	}
}

func TestLoadProfileRejectsSpecStyleName(t *testing.T) {
	r := writeRoot(t, map[string]string{"profiles/a/b.toml": "engine = \"apple-container\"\n"})
	if _, err := r.LoadProfile("a/b"); err == nil || !strings.Contains(err.Error(), "invalid profile name") {
		t.Fatalf("want invalid profile name error, got %v", err)
	}
}

func TestValidEngine(t *testing.T) {
	for _, name := range []string{"apple-container", "podman", "docker", "bwrap", "auto"} {
		if !ValidEngine(name) {
			t.Errorf("ValidEngine(%q) = false; want true", name)
		}
	}
	for _, name := range []string{"", "containerd", "Auto", "apple"} {
		if ValidEngine(name) {
			t.Errorf("ValidEngine(%q) = true; want false", name)
		}
	}
}

func TestBoxeryProfile(t *testing.T) {
	load := func(body string) error {
		r := writeRoot(t, map[string]string{"profiles/p.toml": "engine='boxery'\n" + body})
		_, err := r.LoadProfile("p")
		return err
	}
	for _, body := range []string{"", "[boxery]\nttl='1m'\nwait='0'", "[boxery]\nhost='pool'\nttl='8h'\nwait='15s'\nworkdir_root='/work'"} {
		if err := load(body); err != nil {
			t.Fatal(err)
		}
	}
	for _, body := range []string{"ttl='59s'", "ttl='9h'", "wait='-1s'", "host='-bad'", "host='two words'", "workdir_root='/a/../b'", "workdir_root='relative'", "workdir_root='/a:b'", "workdir_root='/a b'"} {
		if load("[boxery]\n"+body) == nil {
			t.Errorf("accepted %s", body)
		}
	}
	for _, body := range []string{"network.policy='none'", "limits.cpus=1", "limits.memory='1G'"} {
		if load(body) == nil {
			t.Errorf("accepted %s", body)
		}
	}
}

func TestRootPath(t *testing.T) {
	r := Root{Dir: "/cfg"}
	if got, err := r.Path("images/a/Dockerfile"); err != nil || got != filepath.FromSlash("/cfg/images/a/Dockerfile") {
		t.Errorf("Path(images/a/Dockerfile) = %q, %v", got, err)
	}
	for _, rel := range []string{"/etc/passwd", "../x", "a/../../x", ""} {
		if _, err := r.Path(rel); err == nil {
			t.Errorf("Path(%q) succeeded, want error", rel)
		}
	}
}

func TestDecodeErrorLocation(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{"wrong type", "engine = \"apple-container\"\n[limits]\ncpus = \"four\"\n", "p.toml:3:8: limits.cpus: "},
		{"unknown key", "engine = \"apple-container\"\nbogus = 1\n", "p.toml:2:1: bogus: unknown key"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := writeRoot(t, map[string]string{"profiles/p.toml": tc.body})
			_, err := r.LoadProfile("p")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}
