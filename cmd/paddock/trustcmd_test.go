package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sdougbrown/paddock/internal/plan"
	"github.com/sdougbrown/paddock/internal/resolve"
)

func trustFixture(t *testing.T) (string, string, []string) {
	t.Helper()
	if runtime.GOARCH != "amd64" {
		t.Skip("the executable prep candidate is linux/amd64")
	}
	ws := t.TempDir()
	root := t.TempDir()
	for _, dir := range []string{"profiles", "projects"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "profiles", "fixer.toml"), []byte("engine='podman'\ndefault_spec='generic'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "projects", "generic.toml"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PADDOCK_CONFIG_DIR", root)
	home := t.TempDir()
	t.Setenv("HOME", home)
	if out, err := exec.Command("git", "-C", ws, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	putProject(t, ws, "[setup]\ncommand=['true','do-not-print-this-argument']\ninputs=['input']\n")
	if err := os.WriteFile(filepath.Join(ws, "input"), []byte("never-print-input-payload"), 0600); err != nil {
		t.Fatal(err)
	}
	return ws, home, []string{"--profile", "fixer", "--workspace", ws}
}

func putProject(t *testing.T, ws, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(ws, "paddock.toml"), []byte("version=1\n"+body), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestTrustLifecycle(t *testing.T) {
	ws, home, flags := trustFixture(t)
	invoke := func(want int, args ...string) string {
		t.Helper()
		var out, diag bytes.Buffer
		if code := run(args, &out, &diag); code != want {
			t.Fatalf("%v: exit=%d want=%d stdout=%q stderr=%q", args, code, want, &out, &diag)
		}
		if want != 0 && out.Len() != 0 {
			t.Fatalf("failure wrote stdout: %q", &out)
		}
		if strings.Contains(out.String()+diag.String(), "do-not-print-this-argument") || strings.Contains(out.String()+diag.String(), "never-print-input-payload") {
			t.Fatalf("exposed private inputs: %q %q", &out, &diag)
		}
		return out.String()
	}
	readPlan := func(status string) string {
		t.Helper()
		var p plan.Plan
		if err := json.Unmarshal([]byte(invoke(0, append([]string{"plan"}, flags...)...)), &p); err != nil {
			t.Fatal(err)
		}
		if p.Project == nil || p.Project.Trust != status {
			t.Fatalf("want trust %q, got %+v", status, p.Project)
		}
		return p.Project.Prepare.Digest
	}
	digest := readPlan("missing")
	if review := invoke(0, append([]string{"trust", "review"}, flags...)...); !strings.Contains(review, digest) {
		t.Fatalf("plan and review disagree: %s", review)
	}
	approve := append([]string{"trust", "approve"}, flags...)
	invoke(1, append(approve, "--digest", "sha256:"+strings.Repeat("1", 64))...)
	if _, err := os.Lstat(resolve.StateRoot(home)); !os.IsNotExist(err) {
		t.Fatalf("inspection/refusal changed state: %v", err)
	}
	invoke(0, append(approve, "--digest", digest)...)
	if got := readPlan("current"); got != digest {
		t.Fatalf("approval changed review digest: %s", got)
	}
	if err := os.Chmod(filepath.Join(ws, "input"), 0700); err != nil {
		t.Fatal(err)
	}
	changed := readPlan("stale")
	if changed == digest {
		t.Fatal("executable mode did not change digest")
	}
	if out := invoke(0, append([]string{"trust", "review"}, flags...)...); !strings.Contains(out, "input") || !strings.Contains(out, "changed") {
		t.Fatalf("missing change explanation: %s", out)
	}
	invoke(1, append(approve, "--digest", digest)...)
	invoke(0, append(approve, "--digest", changed)...)
	if err := os.Remove(filepath.Join(ws, "paddock.toml")); err != nil {
		t.Fatal(err)
	}
	invoke(0, append([]string{"trust", "revoke"}, flags...)...)
	putProject(t, ws, "[setup]\ncommand=['true','do-not-print-this-argument']\ninputs=['input']\n")
	readPlan("revoked")
	invoke(2, append([]string{"trust", "revoke", "--adapter", "opencode"}, flags...)...)
	invoke(2, "trust", "no-such-command")
	invoke(2, append([]string{"trust", "approve"}, flags...)...)
	invoke(0, "trust", "review", "--help")
}
