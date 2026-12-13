package pinit

import (
	"encoding/json"
	"errors"
	"github.com/sdougbrown/paddock/internal/plan"
	"github.com/sdougbrown/paddock/internal/runstage"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/sdougbrown/paddock/internal/initcfg"
)

func writeFile(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const basePasswd = "root:x:0:0:root:/root:/bin/bash\nnode:x:1000:1000::/home/node:/bin/bash\n"

const baseGroup = "root:x:0:\ndialout:x:20:\nnode:x:1000:\n"

func TestEnsureAccount(t *testing.T) {
	agent := account{"doug", "doug", 501, 20, "/Users/doug", initcfg.AgentShell}
	tests := []struct {
		name       string
		a          account
		wantErr    string
		wantPasswd string
		wantGroup  string
	}{
		{"reuses gid 20", agent, "", basePasswd + "doug:x:501:20::/Users/doug:/bin/bash\n", baseGroup},
		{"new group", account{proxyName, proxyName, 970, 970, "/nonexistent", "/usr/sbin/nologin"}, "",
			basePasswd + "paddock-proxy:x:970:970::/nonexistent:/usr/sbin/nologin\n", baseGroup + "paddock-proxy:x:970:\n"},
		{"existing user kept", account{"node", "node", 1000, 1000, "/home/node", initcfg.AgentShell}, "", basePasswd, baseGroup},
		{"existing user other home", account{"node", "node", 1000, 1000, "/x", initcfg.AgentShell}, `user "node" already exists`, basePasswd, baseGroup},
		{"existing user other gid", account{"node", "node", 1000, 20, "/home/node", initcfg.AgentShell}, `user "node" already exists`, basePasswd, baseGroup},
		{"existing user other shell", account{"node", "node", 1000, 1000, "/home/node", "/bin/zsh"}, `user "node" already exists`, basePasswd, baseGroup},
		{"uid taken", account{"doug", "doug", 1000, 20, "/Users/doug", initcfg.AgentShell}, `uid 1000 is taken by user "node"`, basePasswd, baseGroup},
		{"name taken", account{"node", "node", 501, 20, "/Users/node", initcfg.AgentShell}, `user "node" exists with uid 1000`, basePasswd, baseGroup},
		{"group name taken", account{"doug", "node", 501, 77, "/Users/doug", initcfg.AgentShell}, `group "node" exists with gid 1000`, basePasswd, baseGroup},
		{"colon in home", account{"doug", "doug", 501, 20, "/a:b", initcfg.AgentShell}, "invalid passwd field", basePasswd, baseGroup},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			writeFile(t, filepath.Join(root, "etc/passwd"), basePasswd, 0o644)
			writeFile(t, filepath.Join(root, "etc/group"), baseGroup, 0o644)
			err := ensureAccount(root, tt.a)
			if tt.wantErr == "" && err != nil || tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
			if got := readFile(t, filepath.Join(root, "etc/passwd")); got != tt.wantPasswd {
				t.Errorf("passwd:\n%s\nwant:\n%s", got, tt.wantPasswd)
			}
			if got := readFile(t, filepath.Join(root, "etc/group")); got != tt.wantGroup {
				t.Errorf("group:\n%s\nwant:\n%s", got, tt.wantGroup)
			}
			if err == nil {
				if err := ensureAccount(root, tt.a); err != nil {
					t.Fatalf("second run: %v", err)
				}
				if got := readFile(t, filepath.Join(root, "etc/passwd")); got != tt.wantPasswd {
					t.Errorf("second run changed passwd:\n%s", got)
				}
				if got := readFile(t, filepath.Join(root, "etc/group")); got != tt.wantGroup {
					t.Errorf("second run changed group:\n%s", got)
				}
			}
		})
	}
}

const sentinel = "s3cr3t-SENTINEL"

func TestParseSecrets(t *testing.T) {
	got, err := parseSecrets([]byte("A=1\r\n\nTOKEN=x=y\n"))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"A=1", "TOKEN=x=y"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	for _, bad := range []string{
		sentinel + "\n",
		"A=1\n" + sentinel + " x=" + sentinel + "\n",
		"1A=" + sentinel + "\n",
		"A=" + sentinel + "\x00\n",
		"A=1\nA=" + sentinel + "\n",
	} {
		_, err := parseSecrets([]byte(bad))
		if err == nil {
			t.Errorf("%q: no error", bad)
			continue
		}
		if strings.Contains(err.Error(), sentinel) {
			t.Errorf("error leaks the value: %v", err)
		}
	}
}

func TestTakeSecretsUnlinks(t *testing.T) {
	for _, tt := range []struct {
		data    string
		want    []string
		wantErr bool
	}{
		{"A=" + sentinel + "\n", []string{"A=" + sentinel}, false},
		{"broken " + sentinel + "\n", nil, true},
	} {
		p := filepath.Join(t.TempDir(), "secrets.env")
		writeFile(t, p, tt.data, 0o600)
		got, err := takeSecrets(p)
		if (err != nil) != tt.wantErr || !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%q: got %q, %v", tt.data, got, err)
		}
		if err != nil && strings.Contains(err.Error(), sentinel) {
			t.Errorf("error leaks the value: %v", err)
		}
		if _, serr := os.Stat(p); !os.IsNotExist(serr) {
			t.Errorf("%q: secrets file still exists (err %v)", tt.data, err)
		}
	}
	if _, err := takeSecrets(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("missing secrets file: no error")
	}
	if got, err := takeSecrets(""); got != nil || err != nil {
		t.Errorf("no secrets path: got %q, %v", got, err)
	}
}

func TestAgentEnv(t *testing.T) {
	u := initcfg.User{Name: "doug", UID: 501, GID: 20, Home: "/Users/doug"}
	fixed := []string{"HOME=/Users/doug", "USER=doug", "LOGNAME=doug", "SHELL=/bin/bash"}
	tests := []struct {
		name      string
		inherited []string
		extra     []string
		secrets   []string
		want      []string
		wantErr   bool
	}{
		{
			name:      "inherited var kept",
			inherited: []string{"LANG=C.UTF-8"},
			want:      append([]string{"LANG=C.UTF-8", "PATH=" + initcfg.DefaultPath}, fixed...),
		},
		{
			name:      "inherited PATH kept",
			inherited: []string{"PATH=/inherited/bin"},
			want:      append([]string{"PATH=/inherited/bin"}, fixed...),
		},
		{
			name:      "fixed HOME overrides inherited HOME",
			inherited: []string{"HOME=/elsewhere", "LANG=C"},
			want:      append([]string{"HOME=/Users/doug", "LANG=C", "PATH=" + initcfg.DefaultPath}, fixed[1:]...),
		},
		{
			name:      "Config.Env and secrets override",
			inherited: []string{"TERM=dumb", "LANG=C"},
			extra:     []string{"TERM=xterm", "PATH=/opt/bin"},
			secrets:   []string{"LANG=secret", "TOKEN=t"},
			want:      append([]string{"TERM=xterm", "LANG=secret", "PATH=/opt/bin"}, append(fixed, "TOKEN=t")...),
		},
		{
			name:      "Config.Env overrides a fixed name; a secret overrides Config.Env",
			inherited: []string{"HOME=/elsewhere"},
			extra:     []string{"SHELL=/bin/sh", "TOKEN=from-env"},
			secrets:   []string{"TOKEN=from-secret"},
			want: []string{"HOME=/Users/doug", "PATH=" + initcfg.DefaultPath, "USER=doug", "LOGNAME=doug",
				"SHELL=/bin/sh", "TOKEN=from-secret"},
		},
		{
			name:    "entry without '=' rejected",
			extra:   []string{"NOEQUALS"},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := initcfg.AgentEnv(tt.inherited, u, tt.extra, tt.secrets)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got  %q\nwant %q", got, tt.want)
			}
		})
	}
}

func TestPrepareHome(t *testing.T) {
	root := t.TempDir()
	home := "/Users/doug"
	transcript := home + "/.claude/projects/-ws"
	// The engine's mount created the transcript dir and its parents.
	writeFile(t, filepath.Join(root, transcript, "old.jsonl"), "keep", 0o644)
	writeFile(t, filepath.Join(root, initcfg.SeedDir, "remote-settings.json"), `{"seed":1}`, 0o644)
	cfg := &initcfg.Config{
		User: initcfg.User{Name: "doug", UID: 501, GID: 20, Home: home},
		Claude: initcfg.ClaudeHome{
			ManagedSettings: json.RawMessage(`{"permissions":{}}`),
			ClaudeJSON:      json.RawMessage(`{"hasCompletedOnboarding":true}`),
			SeedFiles:       []string{"remote-settings.json"},
			Skills:          "/Users/doug/.botfiles/skills",
			TranscriptDir:   transcript,
		},
	}
	var chowned []string
	h := initcfg.NewHomeFS(root, cfg)
	h.Chown = func(p string, uid, gid int) error {
		if uid != 501 || gid != 20 {
			t.Errorf("chown %s to %d:%d", p, uid, gid)
		}
		chowned = append(chowned, strings.TrimPrefix(p, root))
		return nil
	}
	if err := initcfg.PrepareHome(h, cfg); err != nil {
		t.Fatal(err)
	}
	want := []string{home, home + "/.claude", home + "/.claude/projects", home + "/.claude/remote-settings.json",
		home + "/.claude.json", home + "/.claude/skills"}
	slices.Sort(chowned)
	slices.Sort(want)
	if !reflect.DeepEqual(chowned, want) {
		t.Errorf("chowned %q\nwant    %q", chowned, want)
	}
	if got := readFile(t, filepath.Join(root, transcript, "old.jsonl")); got != "keep" {
		t.Errorf("mounted dir content changed: %q", got)
	}
	seed := filepath.Join(root, home, ".claude/remote-settings.json")
	if st, err := os.Stat(seed); err != nil || st.Mode().Perm() != 0o600 || readFile(t, seed) != `{"seed":1}` {
		t.Errorf("seed file: %v %v", st, err)
	}
	if target, err := os.Readlink(filepath.Join(root, home, ".claude/skills")); err != nil || target != cfg.Claude.Skills {
		t.Errorf("skills link %q, %v", target, err)
	}
	ms := filepath.Join(root, initcfg.ManagedSettingsPath)
	if st, err := os.Stat(ms); err != nil || st.Mode().Perm() != 0o644 || readFile(t, ms) != `{"permissions":{}}` {
		t.Errorf("managed settings: %v %v", st, err)
	}

	// A second run keeps an existing ~/.claude.json and replaces the link.
	writeFile(t, filepath.Join(root, home, ".claude.json"), "mine", 0o600)
	cfg.Claude.Skills = "/Users/doug/other-skills"
	if err := initcfg.PrepareHome(h, cfg); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(root, home, ".claude.json")); got != "mine" {
		t.Errorf(".claude.json overwritten: %q", got)
	}
	if target, err := os.Readlink(filepath.Join(root, home, ".claude/skills")); err != nil || target != cfg.Claude.Skills {
		t.Errorf("skills link after second run %q, %v", target, err)
	}

	// A directory where the symlink goes is never replaced.
	cfg.Claude.Agents = "/Users/doug/.botfiles/agents"
	writeFile(t, filepath.Join(root, home, ".claude/agents/x"), "", 0o644)
	if err := initcfg.PrepareHome(h, cfg); err == nil || !strings.Contains(err.Error(), "not a symlink") {
		t.Errorf("agents dir: err = %v", err)
	}
}

func TestLookPath(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a", "tool"), "", 0o644)
	writeFile(t, filepath.Join(dir, "b", "tool"), "", 0o755)
	got, err := lookPath("tool", filepath.Join(dir, "a")+":"+filepath.Join(dir, "b"))
	if err != nil || got != filepath.Join(dir, "b", "tool") {
		t.Errorf("got %q, %v", got, err)
	}
	if _, err := lookPath("missing", dir); err == nil {
		t.Error("missing: no error")
	}
	if got, err := lookPath("/bin/tool", ""); err != nil || got != "/bin/tool" {
		t.Errorf("absolute path: got %q, %v", got, err)
	}
	// An empty entry does not search the working directory.
	t.Chdir(filepath.Join(dir, "b"))
	if got, err := lookPath("tool", ":"+filepath.Join(dir, "a")); err == nil {
		t.Errorf("empty entry searched the working directory: %q", got)
	}
}

func TestEnvValue(t *testing.T) {
	env := []string{"AB=1", "A=2", "C="}
	for _, tt := range []struct{ name, want string }{
		{"A", "2"},
		{"AB", "1"},
		{"C", ""},
		{"MISSING", ""},
	} {
		if got := envValue(env, tt.name); got != tt.want {
			t.Errorf("envValue(%q) = %q, want %q", tt.name, got, tt.want)
		}
	}
	if got := envValue([]string{"AB=1"}, "A"); got != "" {
		t.Errorf("prefix collision: got %q", got)
	}
}

func TestEnsureAccounts(t *testing.T) {
	user := initcfg.User{Name: "doug", UID: 501, GID: 20, Home: "/Users/doug"}
	tests := []struct {
		name      string
		cfg       initcfg.Config
		wantErr   string
		wantProxy bool
	}{
		{"agent only", initcfg.Config{User: user}, "", false},
		{"proxy uid without gid", initcfg.Config{User: user, ProxyUID: 970}, "invalid proxy gid", false},
		{"full", initcfg.Config{User: user, ProxyUID: 970, ProxyGID: 970}, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			writeFile(t, filepath.Join(root, "etc/passwd"), basePasswd, 0o644)
			writeFile(t, filepath.Join(root, "etc/group"), baseGroup, 0o644)
			err := ensureAccounts(root, &tt.cfg)
			if tt.wantErr == "" && err != nil || tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
			passwd := readFile(t, filepath.Join(root, "etc/passwd"))
			if !strings.Contains(passwd, "doug:x:501:20::/Users/doug:/bin/bash\n") {
				t.Errorf("agent entry missing:\n%s", passwd)
			}
			if got := strings.Contains(passwd, "paddock-proxy:x:970:970::/nonexistent:/usr/sbin/nologin\n"); got != tt.wantProxy {
				t.Errorf("proxy entry present = %v, want %v:\n%s", got, tt.wantProxy, passwd)
			}
		})
	}
}

func TestPrepareHomeLeavesFileMountAlone(t *testing.T) {
	root := t.TempDir()
	home := "/Users/doug"
	settings := home + "/.claude/settings.json"
	writeFile(t, filepath.Join(root, settings), `{"mounted":true}`, 0o644)
	cfg := &initcfg.Config{
		User:   initcfg.User{Name: "doug", UID: 501, GID: 20, Home: home},
		Mounts: []initcfg.Mount{{Path: settings, ReadOnly: true}},
		Claude: initcfg.ClaudeHome{ManagedSettings: json.RawMessage(`{"mounted":true}`)},
	}
	h := initcfg.NewHomeFS(root, cfg)
	var chowned []string
	h.Chown = func(p string, _, _ int) error {
		chowned = append(chowned, strings.TrimPrefix(p, root))
		return nil
	}
	if err := initcfg.PrepareHome(h, cfg); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(root, settings)); got != `{"mounted":true}` {
		t.Errorf("mounted file changed: %q", got)
	}
	slices.Sort(chowned)
	if want := []string{home, home + "/.claude"}; !reflect.DeepEqual(chowned, want) {
		t.Errorf("chowned %q, want %q", chowned, want)
	}
	if !h.IsMount(settings) {
		t.Error("file mount not recognised")
	}
}

func TestPrepareHomeRefusesRoot(t *testing.T) {
	root := t.TempDir()
	cfg := &initcfg.Config{User: initcfg.User{Name: "doug", UID: 501, GID: 20, Home: "/"}}
	h := initcfg.NewHomeFS(root, cfg)
	h.Chown = func(p string, _, _ int) error {
		t.Errorf("chown %s", p)
		return nil
	}
	if err := initcfg.PrepareHome(h, cfg); err == nil || !strings.Contains(err.Error(), "filesystem root") {
		t.Errorf("prepareHome with HOME=/: err = %v", err)
	}
}

// Invalid managed settings fail closed at config-build time, so every
// engine inherits the check the container path used to apply in PrepareHome.
func TestBuildInitConfigRejectsInvalidManagedSettings(t *testing.T) {
	p := &plan.Plan{
		Workspace: "/w", Workdir: "/w", Argv: []string{"x"}, Network: plan.Network{Policy: "none"},
		Claude: plan.ClaudePlan{ManagedSettings: json.RawMessage(`{not json`)},
	}
	if _, err := runstage.BuildInitConfig(p, runstage.InitInput{User: initcfg.User{Name: "doug", UID: 501, GID: 20, Home: "/Users/doug"}, TranscriptDir: "/t"}); err == nil || !strings.Contains(err.Error(), "not valid JSON") {
		t.Fatalf("err = %v", err)
	}
}

// A seed destination that is a symlink or a hard link is replaced, and the
// file it shares or points at is left alone.
func TestPrepareHomeReplacesLinkedSeedDestination(t *testing.T) {
	for _, kind := range []string{"symlink", "hardlink"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			home := "/Users/doug"
			writeFile(t, filepath.Join(root, initcfg.SeedDir, "remote-settings.json"), `{"seed":1}`, 0o644)
			other := filepath.Join(root, home, ".claude/other")
			writeFile(t, other, "original", 0o644)
			// Pin the mode the umask may have narrowed.
			if err := os.Chmod(other, 0o644); err != nil {
				t.Fatal(err)
			}
			dest := filepath.Join(root, home, ".claude/remote-settings.json")
			link := os.Symlink
			if kind == "hardlink" {
				link = os.Link
			}
			if err := link(other, dest); err != nil {
				t.Fatal(err)
			}
			cfg := &initcfg.Config{
				User:   initcfg.User{Name: "doug", UID: 501, GID: 20, Home: home},
				Claude: initcfg.ClaudeHome{SeedFiles: []string{"remote-settings.json"}},
			}
			otherInfo, err := os.Stat(other)
			if err != nil {
				t.Fatal(err)
			}
			h := initcfg.NewHomeFS(root, cfg)
			h.Chown = func(p string, _, _ int) error {
				if st, err := os.Lstat(p); err == nil && os.SameFile(st, otherInfo) {
					t.Errorf("chown %s reaches the linked file", strings.TrimPrefix(p, root))
				}
				return nil
			}
			if err := initcfg.PrepareHome(h, cfg); err != nil {
				t.Fatal(err)
			}
			if got := readFile(t, other); got != "original" {
				t.Errorf("linked file overwritten: %q", got)
			}
			if st, err := os.Stat(other); err != nil || st.Mode().Perm() != 0o644 {
				t.Errorf("linked file mode: %v %v", st, err)
			}
			st, err := os.Lstat(dest)
			if err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0o600 || readFile(t, dest) != `{"seed":1}` {
				t.Errorf("seed file: %v %v", st, err)
			}
			if err := os.Remove(other); err != nil {
				t.Fatal(err)
			}
			if got := readFile(t, dest); got != `{"seed":1}` {
				t.Errorf("seed file shares the linked inode: %q", got)
			}
		})
	}
}

func TestPrepareHomeRejectsFileAtAgentDir(t *testing.T) {
	for _, file := range []string{"/Users/doug", "/Users/doug/.claude"} {
		root := t.TempDir()
		writeFile(t, filepath.Join(root, file), "", 0o644)
		cfg := &initcfg.Config{User: initcfg.User{Name: "doug", UID: 501, GID: 20, Home: "/Users/doug"}}
		cfg.Claude.ClaudeJSON = json.RawMessage(`{}`)
		h := initcfg.NewHomeFS(root, cfg)
		h.Chown = func(string, int, int) error { return nil }
		if err := initcfg.PrepareHome(h, cfg); err == nil || !strings.Contains(err.Error(), "is not a directory") {
			t.Errorf("file at %s: err = %v", file, err)
		}
	}
}

func TestPrepareHomeLeavesDirMountAlone(t *testing.T) {
	root := t.TempDir()
	home := "/Users/doug"
	writeFile(t, filepath.Join(root, home, ".claude/keep"), "keep", 0o644)
	if err := os.Chmod(filepath.Join(root, home, ".claude"), 0o750); err != nil {
		t.Fatal(err)
	}
	cfg := &initcfg.Config{
		User:   initcfg.User{Name: "doug", UID: 501, GID: 20, Home: home},
		Mounts: []initcfg.Mount{{Path: home + "/.claude", ReadOnly: true}},
	}
	h := initcfg.NewHomeFS(root, cfg)
	var chowned []string
	h.Chown = func(p string, _, _ int) error {
		chowned = append(chowned, strings.TrimPrefix(p, root))
		return nil
	}
	if err := initcfg.PrepareHome(h, cfg); err != nil {
		t.Fatal(err)
	}
	if want := []string{home}; !reflect.DeepEqual(chowned, want) {
		t.Errorf("chowned %q, want %q", chowned, want)
	}
	if got := readFile(t, filepath.Join(root, home, ".claude/keep")); got != "keep" {
		t.Errorf("mounted dir content changed: %q", got)
	}
	if st, err := os.Stat(filepath.Join(root, home, ".claude")); err != nil || st.Mode().Perm() != 0o750 {
		t.Errorf("mounted dir mode: %v %v", st, err)
	}
}

func TestPrepareHomeSeedOntoDirectoryFails(t *testing.T) {
	root := t.TempDir()
	home := "/Users/doug"
	writeFile(t, filepath.Join(root, initcfg.SeedDir, "remote-settings.json"), `{"seed":1}`, 0o644)
	writeFile(t, filepath.Join(root, home, ".claude/remote-settings.json/keep"), "keep", 0o644)
	cfg := &initcfg.Config{
		User:   initcfg.User{Name: "doug", UID: 501, GID: 20, Home: home},
		Claude: initcfg.ClaudeHome{SeedFiles: []string{"remote-settings.json"}},
	}
	h := initcfg.NewHomeFS(root, cfg)
	h.Chown = func(string, int, int) error { return nil }
	if err := initcfg.PrepareHome(h, cfg); err == nil {
		t.Error("seed onto a directory: no error")
	}
	if got := readFile(t, filepath.Join(root, home, ".claude/remote-settings.json/keep")); got != "keep" {
		t.Errorf("directory content changed: %q", got)
	}
	left, err := filepath.Glob(filepath.Join(root, home, ".claude/.remote-settings.json.*"))
	if err != nil || len(left) != 0 {
		t.Errorf("temporary files left: %q %v", left, err)
	}
}

func TestPrepareHomeErrors(t *testing.T) {
	home := "/Users/doug"
	user := initcfg.User{Name: "doug", UID: 501, GID: 20, Home: home}
	t.Run("missing seed source", func(t *testing.T) {
		root := t.TempDir()
		cfg := &initcfg.Config{User: user, Claude: initcfg.ClaudeHome{
			SeedFiles:  []string{"absent.json"},
			ClaudeJSON: json.RawMessage(`{}`),
		}}
		h := initcfg.NewHomeFS(root, cfg)
		h.Chown = func(string, int, int) error { return nil }
		if err := initcfg.PrepareHome(h, cfg); err == nil || !strings.Contains(err.Error(), "seed file") {
			t.Errorf("err = %v", err)
		}
		if _, err := os.Lstat(filepath.Join(root, home, ".claude.json")); !os.IsNotExist(err) {
			t.Errorf(".claude.json written after the failure: %v", err)
		}
	})
	t.Run("chown failure", func(t *testing.T) {
		root := t.TempDir()
		cfg := &initcfg.Config{User: user, Claude: initcfg.ClaudeHome{ClaudeJSON: json.RawMessage(`{}`)}}
		h := initcfg.NewHomeFS(root, cfg)
		h.Chown = func(string, int, int) error { return os.ErrPermission }
		if err := initcfg.PrepareHome(h, cfg); !errors.Is(err, os.ErrPermission) {
			t.Errorf("err = %v", err)
		}
		if _, err := os.Lstat(filepath.Join(root, home, ".claude.json")); !os.IsNotExist(err) {
			t.Errorf(".claude.json written after the failure: %v", err)
		}
	})
}

func TestPrepareHomeOpensManagedSettingsDir(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, filepath.Dir(initcfg.ManagedSettingsPath))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := &initcfg.Config{
		User:   initcfg.User{Name: "doug", UID: 501, GID: 20, Home: "/Users/doug"},
		Claude: initcfg.ClaudeHome{ManagedSettings: json.RawMessage(`{}`)},
	}
	h := initcfg.NewHomeFS(root, cfg)
	h.Chown = func(string, int, int) error { return nil }
	if err := initcfg.PrepareHome(h, cfg); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(dir); err != nil || st.Mode().Perm() != 0o755 {
		t.Errorf("managed settings dir: %v %v", st, err)
	}
}

func TestEnsureAccountReadError(t *testing.T) {
	for _, db := range []string{"etc/group", "etc/passwd"} {
		root := t.TempDir()
		writeFile(t, filepath.Join(root, "etc/passwd"), basePasswd, 0o644)
		writeFile(t, filepath.Join(root, "etc/group"), baseGroup, 0o644)
		if err := os.Remove(filepath.Join(root, db)); err != nil {
			t.Fatal(err)
		}
		// A symlink to itself fails to read, but a rename would replace it.
		if err := os.Symlink(filepath.Base(db), filepath.Join(root, db)); err != nil {
			t.Fatal(err)
		}
		a := account{"doug", "doug", 501, 77, "/Users/doug", initcfg.AgentShell}
		if err := ensureAccount(root, a); err == nil {
			t.Errorf("%s unreadable: no error", db)
		}
	}
}
