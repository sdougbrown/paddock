package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/sdougbrown/paddock/internal/plan"
	"github.com/sdougbrown/paddock/internal/resolve"
)

func TestPlanMountProvenance(t *testing.T) {
	home, ws, root := realTemp(t), realTemp(t), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PADDOCK_CONFIG_DIR", root)
	write := func(path, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(ws, "setup.lock"), "key")
	cache, err := resolve.CacheDir(home, "child", ws, "setup.lock")
	if err != nil {
		t.Fatal(err)
	}
	profile, parent, child := filepath.Join(root, "profiles", "dev.toml"), filepath.Join(root, "projects", "parent.toml"), filepath.Join(root, "projects", "child.toml")
	profileShared, parentShared := filepath.Join(home, "profile-shared"), filepath.Join(home, "parent-shared")
	write(profile, "engine='podman'\ndefault_spec='child'\n[workspace]\nmode='rw'\n[mounts]\nreadonly=['~/profile-shared']\n")
	write(parent, "[context]\nreadonly=['~/shared','~/parent-shared']\n[setup]\ncommand=['true']\ncache_dir='/var/cache/paddock/test'\ncache_key='setup.lock'\n")
	write(child, fmt.Sprintf("extends='parent'\n[context]\nreadonly=[%q,%q,%q]\n", profileShared, parentShared, cache))
	var out, diag bytes.Buffer
	if code := run([]string{"plan", "--phase", "setup", "--profile", "dev", "--workspace", ws}, &out, &diag); code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, &diag)
	}
	var p plan.Plan
	if err := json.Unmarshal(out.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{ws: profile, profileShared: profile, filepath.Join(home, "shared"): parent, parentShared: parent, cache: child, "/var/cache/paddock/test": parent}
	for i, m := range p.Mounts {
		source := p.Sources[fmt.Sprintf("mounts.%d", i)]
		if expected, ok := want[m.Guest]; !ok || source != expected {
			t.Errorf("mount %q sourced from %q, want %q", m.Guest, source, expected)
		}
		delete(want, m.Guest)
	}
	if len(want) > 0 {
		t.Errorf("missing mounts: %v", want)
	}
}
