package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/paddock/internal/engine"
	"github.com/sdougbrown/paddock/internal/resolve"
)

func TestTrustMountsLegacyCLI(t *testing.T) {
	for _, tc := range []struct {
		name, mode, path string
		allowed          bool
	}{
		{"home", "rw", "home", false},
		{"home alias", "rw", "alias", false},
		{"home ancestor", "rw", "parent", false},
		{"home read-only", "ro", "home", true},
		{"home checkout", "rw", "checkout", true},
		{"unrelated state sibling", "rw", "sibling", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := realTemp(t)
			home := filepath.Join(parent, "home")
			checkout := filepath.Join(home, "checkout")
			sibling := filepath.Join(resolve.StateRoot(home), "unrelated")
			mkdirTrustFixture(t, checkout, sibling)
			alias := filepath.Join(parent, "alias")
			linkTrustFixture(t, home, alias)
			ws := map[string]string{"home": home, "alias": alias, "parent": parent, "checkout": checkout, "sibling": sibling}[tc.path]
			prepareTrustMountCLI(t, home, tc.mode, false)
			assertTrustMountCLI(t, tc.allowed, "run", "--workspace", ws, "--", "true")
			if !tc.allowed {
				assertTrustMountCLI(t, false, "run", "--workspace", ws, "--verify")
			}
			if _, err := os.Lstat(filepath.Join(resolve.StateRoot(home), "trust")); !os.IsNotExist(err) {
				t.Fatalf("launch check created trust state: %v", err)
			}
		})
	}
}

func TestTrustMountsSetupCLI(t *testing.T) {
	home, ws := realTemp(t), realTemp(t)
	prepareTrustMountCLI(t, home, "rw", false)
	if err := os.WriteFile(filepath.Join(home, "setup.lock"), []byte("local"), 0600); err != nil {
		t.Fatal(err)
	}
	assertTrustMountCLI(t, false, "setup", "--workspace", home)
	if err := os.WriteFile(filepath.Join(ws, "setup.lock"), []byte("local"), 0600); err != nil {
		t.Fatal(err)
	}
	cache, err := resolve.CacheDir(home, "generic", ws, "setup.lock")
	if err != nil {
		t.Fatal(err)
	}
	mkdirTrustFixture(t, filepath.Dir(cache))
	trust := filepath.Join(resolve.StateRoot(home), "trust")
	linkTrustFixture(t, trust, cache)
	assertTrustMountCLI(t, false, "setup", "--workspace", ws)
	for _, path := range []string{trust, cache + ".lock", cache + ".complete"} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("setup touched %q: %v", path, err)
		}
	}
}

func TestTrustMountsTranscriptCLI(t *testing.T) {
	home, ws := realTemp(t), realTemp(t)
	prepareTrustMountCLI(t, home, "rw", true)
	transcript := resolve.TranscriptDir(home, ws)
	mkdirTrustFixture(t, filepath.Dir(transcript))
	trust := filepath.Join(resolve.StateRoot(home), "trust")
	linkTrustFixture(t, trust, transcript)
	assertTrustMountCLI(t, false, "run", "--workspace", ws, "--", "true")
	assertTrustMountCLI(t, false, "run", "--workspace", ws, "--verify")
	if _, err := os.Lstat(trust); !os.IsNotExist(err) {
		t.Fatalf("transcript check touched trust: %v", err)
	}
}

func prepareTrustMountCLI(t *testing.T, home, mode string, claude bool) {
	t.Helper()
	root := t.TempDir()
	mkdirTrustFixture(t, filepath.Join(root, "profiles"), filepath.Join(root, "projects"))
	profile := "engine='podman'\ndefault_spec='generic'\n[workspace]\nmode='" + mode + "'\n[env]\nTOKEN='file:/missing-trust-guard-sentinel'\n"
	if claude {
		profile += "[claude]\n"
	}
	for path, text := range map[string]string{
		"profiles/dev.toml":     profile,
		"projects/generic.toml": "[setup]\ncommand=['true']\ncache_dir='/var/cache/paddock/generic'\ncache_key='setup.lock'\n",
	} {
		if err := os.WriteFile(filepath.Join(root, path), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("PADDOCK_CONFIG_DIR", root)
}

func assertTrustMountCLI(t *testing.T, allowed bool, cmd string, args ...string) {
	t.Helper()
	calls := 0
	defer func(f func(string) (engine.Engine, error)) { newEngine = f }(newEngine)
	newEngine = func(string) (engine.Engine, error) { calls++; return &recordingEngine{}, nil }
	var out, diag bytes.Buffer
	code := run(append([]string{cmd, "--profile", "dev"}, args...), &out, &diag)
	if allowed {
		if code != 0 || calls != 1 {
			t.Fatalf("expected engine: exit=%d calls=%d stderr=%q", code, calls, &diag)
		}
	} else if code != 1 || calls != 0 || out.Len() != 0 || !strings.Contains(diag.String(), "overlaps reserved trust storage") {
		t.Fatalf("expected early trust refusal: exit=%d calls=%d stdout=%q stderr=%q", code, calls, &out, &diag)
	}
}

func realTemp(t *testing.T) string {
	t.Helper()
	path, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func mkdirTrustFixture(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
}

func linkTrustFixture(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}
