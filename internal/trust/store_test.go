package trust_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/resolve"
	"github.com/sdougbrown/paddock/internal/trust"
)

func TestGrantAuthorization(t *testing.T) {
	if runtime.GOARCH != "amd64" {
		t.Skip("the executable prep candidate is linux/amd64")
	}
	home, ws, root := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.Chmod(home, 0700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", ws, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	put := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	put(filepath.Join(root, "profiles", "dev.toml"), "engine='podman'\ndefault_spec='generic'\n")
	put(filepath.Join(root, "projects", "generic.toml"), "")
	put(filepath.Join(ws, "paddock.toml"), "version=1\n[setup]\ncommand=['true']\ninputs=['input']\n")
	input := filepath.Join(ws, "input")
	put(input, "initial")
	resolver := resolve.New(config.Root{Dir: root}, home)
	opt := resolve.Options{Profile: "dev", Workspace: ws}
	resolved, err := resolver.Resolve(opt)
	if err != nil {
		t.Fatal(err)
	}
	review := resolved.Review
	store := trust.Store{Root: resolved.TrustRoot}
	ctx := context.Background()
	fresh := func() (*resolve.Review, error) {
		r, err := resolver.Resolve(opt)
		if err != nil {
			return nil, err
		}
		return r.Review, nil
	}
	accept := func() error { t.Error("refusal reached the authorization callback"); return nil }
	if err := store.Authorize(ctx, review, fresh, accept); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("missing grant: %v", err)
	}
	put(input, "different")
	if err := store.Approve(ctx, review, review.Digest(), fresh); err == nil {
		t.Fatal("approved drift")
	}
	if _, err := os.Stat(resolved.TrustRoot); !os.IsNotExist(err) {
		t.Fatalf("drift created state: %v", err)
	}
	put(input, "initial")
	if err := store.Approve(ctx, review, review.Digest(), fresh); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(resolved.TrustRoot, review.Key()+".json")
	if st, err := os.Stat(record); err != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("grant permissions: %v %v", st, err)
	}
	if st, err := os.Stat(resolved.TrustRoot); err != nil || st.Mode().Perm() != 0700 {
		t.Fatalf("trust permissions: %v %v", st, err)
	}
	accepted := false
	if err := store.Authorize(ctx, review, fresh, func() error { accepted = true; return nil }); err != nil || !accepted {
		t.Fatalf("authorization: accepted=%v %v", accepted, err)
	}
	put(input, "different")
	if err := store.Authorize(ctx, review, fresh, accept); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("drift at launch: %v", err)
	}
	if err := store.Revoke(ctx, review.Key()); err != nil {
		t.Fatal(err)
	}
	if err := store.Authorize(ctx, review, fresh, accept); err == nil || !strings.Contains(err.Error(), "revoked") {
		t.Fatalf("revoked grant: %v", err)
	}
	if err := os.Chmod(record, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Inspect(review.Key()); err == nil {
		t.Fatal("accepted non-private grant")
	}
}
