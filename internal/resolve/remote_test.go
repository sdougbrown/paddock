package resolve

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/paddock/internal/config"
)

func TestRemoteResolution(t *testing.T) {
	ws, home, root := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "profiles"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "paddock.toml"), []byte("version=1\n[tools]\ngo='1.26'"), 0600); err != nil {
		t.Fatal(err)
	}
	r := New(config.Root{Dir: root}, home)
	profile := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, "profiles/p.toml"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const body = "[remote]\nhost='build'\nidentity_file='~/key'\n"
	profile(body)
	o := Options{Workspace: ws, Engine: "ssh", Profile: "p", ExportPatch: "changes", Exports: []string{"out:dest:1"}}
	p, err := r.Resolve(o)
	if err != nil {
		t.Fatal(err)
	}
	if p.Remote.Host != "build" || p.Remote.IdentityFile != filepath.Join(home, "key") || p.Remote.WorkdirRoot != "/tmp/paddock-remote" || !filepath.IsAbs(p.Remote.ExportPatch) || !strings.HasSuffix(p.Remote.Exports[0].LocalPath, "/dest:1") || p.Tools != nil || p.Network.Policy != "host" {
		t.Fatalf("unexpected plan %+v", p)
	}
	for _, tc := range []struct{ prof, engine, export, want string }{
		{"", "ssh", "a:b", "[remote] host"},
		{body + "[workspaces.other]\npath='/a'", "ssh", "a:b", "workspaces"},
		{body + "[mounts]\nreadonly=['/a']", "ssh", "a:b", "mounts.readonly"},
		{body + "[claude]\n", "ssh", "a:b", "[claude]"},
		{body + "[workspace]\nmode='rw'\nreadonly=['sub']", "ssh", "a:b", "workspace.readonly"},
		{body, "ssh", "a/../b:c", "--export"},
		{body, "bwrap", "a:b", "only to remote"},
	} {
		profile(tc.prof)
		o.Engine = tc.engine
		o.Exports = []string{tc.export}
		if _, err := r.Resolve(o); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}
