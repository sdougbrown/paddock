package main

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/sdougbrown/paddock/internal/prepare"
	"github.com/sdougbrown/paddock/internal/resolve"
)

func TestCacheLifecycle(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cache := func(action string, want ...string) {
		t.Helper()
		var out, diag strings.Builder
		if code := run([]string{"cache", action}, &out, &diag); code != 0 || diag.Len() != 0 {
			t.Fatalf("%s: exit %d: %s", action, code, diag.String())
		}
		for _, part := range want {
			if !strings.Contains(out.String(), part) {
				t.Fatalf("%s missing %q: %s", action, part, out.String())
			}
		}
	}
	cache("inspect", "empty")
	if _, err := os.Stat(resolve.PreparedRoot(home)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("inspection created storage: %v", err)
	}
	s := prepare.Store{Home: home}
	key := prepare.ToolKey(prepare.Identity{OS: "linux", Arch: "amd64"}, "", "", "", "")
	g, pin, err := s.Ensure(t.Context(), key, false, "podman", func(_ prepare.Generation, l *prepare.Lease) ([]string, error) {
		stage, err := l.Stage()
		if err != nil {
			return nil, err
		}
		owner, err := prepare.ClaimRuntime(home, l.Runtime(), stage, "podman", "test")
		if err != nil {
			return nil, err
		}
		if err := owner.Activate(); err != nil {
			return nil, err
		}
		return nil, owner.Complete()
	})
	if err != nil {
		t.Fatal(err)
	}
	cache("inspect", "tools", g.ID, "linux/amd64", "current", "in use: pending hold")
	cache("gc", "kept", g.ID)
	if err := pin.Close(); err != nil {
		t.Fatal(err)
	}
	cache("gc", "removed", g.ID)
	cache("inspect", "empty")
}
