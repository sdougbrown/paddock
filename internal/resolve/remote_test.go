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
	o := Options{Workspace: ws, Engine: "ssh", Profile: "p", ExportBranch: "work/new", ExportPatch: "changes", Exports: []string{"out:dest:1"}}
	p, err := r.Resolve(o)
	if err != nil {
		t.Fatal(err)
	}
	if p.Remote.Host != "build" || p.Remote.IdentityFile != filepath.Join(home, "key") || p.Remote.WorkdirRoot != "/tmp/paddock-remote" || !filepath.IsAbs(p.Remote.ExportPatch) || !strings.HasSuffix(p.Remote.Exports[0].LocalPath, "/dest:1") || p.Tools == nil || p.Tools.CacheHost != "" || p.Network.Policy != "host" || p.Remote.Runtime != "auto" || p.Remote.ExportBranch != "work/new" {
		t.Fatalf("unexpected plan %+v", p)
	}
	profile(body + "runtime='podman'\n[claude]\n[network]\npolicy='none'")
	if p, err := r.Resolve(o); err != nil || p.Remote.Runtime != "podman" || p.Network.Policy != "none" || !p.Claude.Enabled {
		t.Fatal(p, err)
	}
	for _, bad := range []string{"..", "-f", "a b", "bad\nname", ".hidden", "name.lock", "foo//bar", "HEAD"} {
		q := o
		q.ExportBranch = bad
		if _, err := r.Resolve(q); err == nil || !strings.Contains(err.Error(), "--export-branch") {
			t.Fatal(bad, err)
		}
	}
	o.Engine = "boxery"
	profile("")
	p, err = r.Resolve(o)
	if err != nil {
		t.Fatal(err)
	}
	b := p.Boxery
	if b.ExportBranch != "work/new" {
		t.Fatal(b)
	}
	if b.Host != "" || b.WorkdirRoot != "/tmp/paddock-remote" || b.TTLSeconds != 1800 || b.WaitSeconds != 60 || !filepath.IsAbs(b.ExportPatch) || !strings.HasSuffix(b.Exports[0].LocalPath, "/dest:1") || p.Tools != nil || p.Network.Policy != "host" {
		t.Fatalf("unexpected boxery plan %+v", b)
	}
	profile("[boxery]\nhost='pool'\nttl='2h'\nwait='0'\nworkdir_root='/work'")
	p, err = r.Resolve(o)
	if err != nil {
		t.Fatal(err)
	}
	if b := p.Boxery; b.Host != "pool" || b.TTLSeconds != 7200 || b.WaitSeconds != 0 || b.WorkdirRoot != "/work" {
		t.Fatalf("unexpected boxery plan %+v", b)
	}
	for _, tc := range []struct{ prof, engine, export, want string }{
		{"[workspaces.other]\npath='/a'", "boxery", "a:b", "workspaces"},
		{"[mounts]\nreadonly=['/a']", "boxery", "a:b", "mounts.readonly"},
		{"[boxery]\nttl='10m'\n[instance]\nidle_ttl='15m'", "boxery", "a:b", "idle_ttl"},
		{"[instance]\nidle_ttl='45m'", "boxery", "a:b", "idle_ttl"},
		{"", "ssh", "a:b", "[remote] host"},
		{body + "[workspaces.other]\npath='/a'", "ssh", "a:b", "workspaces"},
		{body + "[mounts]\nreadonly=['/a']", "ssh", "a:b", "mounts.readonly"},
		{"[claude]\n", "boxery", "a:b", "[claude]"},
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
