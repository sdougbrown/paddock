package resolve

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/paddock/internal/plan"
)

func TestTrustMountAliases(t *testing.T) {
	root := mustReal(t, t.TempDir())
	home := filepath.Join(root, "home")
	state := StateRoot(home)
	aliasParent := filepath.Join(root, "target")
	transcripts := filepath.Join(root, "transcripts")
	for _, path := range []string{state, aliasParent, transcripts} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	reserved := TrustRoot(home)
	alias := filepath.Join(aliasParent, "not-created")
	if err := os.Symlink(alias, reserved); err != nil {
		t.Fatal(err)
	}
	indirect := filepath.Join(root, "link")
	if err := os.Symlink(aliasParent, indirect); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, bind string
		ro, allow  bool
	}{
		{"reserved path", reserved, false, false},
		{"reserved target parent", aliasParent, false, false},
		{"writable mount alias", indirect, false, false},
		{"missing reserved descendant", filepath.Join(alias, "grant"), false, false},
		{"read-only target parent", aliasParent, true, true},
		{"disjoint writable", transcripts, false, true},
		{"disjoint future sibling", filepath.Join(aliasParent, "other"), false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := CheckTrustMounts(home, []plan.Mount{{Host: c.bind, ReadOnly: c.ro}})
			if c.allow && err != nil || !c.allow && (err == nil || !strings.Contains(err.Error(), "overlaps reserved trust storage")) {
				t.Fatalf("allow=%v, got %v", c.allow, err)
			}
		})
	}
	if _, err := os.Stat(alias); !os.IsNotExist(err) {
		t.Fatalf("guard touched missing reservation: %v", err)
	}
}

func TestTrustMountMissingCaseAlias(t *testing.T) {
	home := mustReal(t, t.TempDir())
	state := StateRoot(home)
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(state, "Trust", "future-bind")
	if err := CheckTrustMounts(home, nil, alias); err == nil || !strings.Contains(err.Error(), "overlaps reserved trust storage") {
		t.Fatalf("accepted a missing case alias: %v", err)
	}
	if err := CheckTrustMounts(home, nil, filepath.Join(state, "other", "future-bind")); err != nil {
		t.Fatalf("unrelated pending bind refused: %v", err)
	}
}

func TestPreparedStorageMounts(t *testing.T) {
	home := t.TempDir()
	root := PreparedRoot(home)
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{root, alias, filepath.Join(alias, "tools")} {
		if _, err := PreparedMaskTargets(home, []plan.Mount{{Host: h, Guest: "/alias", ReadOnly: true}}); err == nil {
			t.Fatalf("exposed prepared storage via %q", h)
		}
	}
	targets, err := PreparedMaskTargets(home, []plan.Mount{{Host: home, Guest: "/alias", ReadOnly: true}})
	if err != nil || len(targets) != 1 || targets[0] != "/alias/.cache/paddock/prepared" {
		t.Fatalf("mask targets = %v: %v", targets, err)
	}
	cache := filepath.Join(home, ".cache")
	nested := []plan.Mount{{Host: home, Guest: home, ReadOnly: true}, {Host: cache, Guest: cache, ReadOnly: true}}
	if got, err := PreparedMaskTargets(home, nested); err != nil || len(got) != 1 || got[0] != root {
		t.Fatalf("equivalent read-only mounts: %v, %v", got, err)
	}
	nested[1].Host = t.TempDir()
	if _, err := PreparedMaskTargets(home, nested); err == nil {
		t.Fatal("accepted unrelated mount over the mask parent")
	}
	if _, err = PreparedMaskTargets(home, nil, alias); err == nil {
		t.Fatal("implicit writable alias accepted")
	}
	if _, err = PreparedMaskTargets(home, []plan.Mount{{Host: t.TempDir()}}); err != nil {
		t.Fatal(err)
	}
}
