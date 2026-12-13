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
	if err := os.Chmod(home, 0700); err != nil {
		t.Fatal(err)
	}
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
	} else if !strings.Contains(review, "setup not wired in this build") {
		t.Errorf("review did not explain availability: %s", review)
	}
	approve := append([]string{"trust", "approve"}, flags...)
	invoke(1, append(approve, "--digest", "sha256:"+strings.Repeat("1", 64))...)
	if _, err := os.Lstat(resolve.StateRoot(home)); !os.IsNotExist(err) {
		t.Fatalf("inspection/refusal changed state: %v", err)
	}
	if out := invoke(0, append(approve, "--digest", digest)...); !strings.Contains(out, "Consent stored") || !strings.Contains(out, "setup not wired in this build") {
		t.Errorf("approval did not distinguish consent from availability: %s", out)
	}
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
	spec := filepath.Join(os.Getenv("PADDOCK_CONFIG_DIR"), "projects", "generic.toml")
	if err := os.Remove(spec); err != nil {
		t.Fatal(err)
	}
	invoke(1, "trust", "revoke", "--profile", "nested/profile", "--workspace", ws)
	invoke(0, append([]string{"trust", "revoke"}, flags...)...)
	if err := os.WriteFile(spec, nil, 0600); err != nil {
		t.Fatal(err)
	}
	putProject(t, ws, "[setup]\ncommand=['true','do-not-print-this-argument']\ninputs=['input']\n")
	readPlan("revoked")
	invoke(2, append([]string{"trust", "revoke", "--adapter", "opencode"}, flags...)...)
	invoke(2, "trust", "no-such-command")
	invoke(2, append([]string{"trust", "approve"}, flags...)...)
	invoke(0, "trust", "review", "--help")
}

func TestTrustMiseLockDrift(t *testing.T) {
	ws, _, flags := trustFixture(t)
	root := os.Getenv("PADDOCK_CONFIG_DIR")
	sha := strings.Repeat("a", 64)
	url := "file:///paddock/prep/source/" + sha
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	putProject(t, ws, "[tools]\n")
	write(filepath.Join(root, "projects", "generic.toml"), "[image]\ndockerfile='Dockerfile'\ncontext='projects'\nmise_sha256='sha256:"+sha+"'\n")
	write(filepath.Join(root, "Dockerfile"), "FROM scratch\n")
	write(filepath.Join(ws, "mise.toml"), "[tools.\"http:fixture\"]\nversion='1'\nbin='fixture'\nurl='"+url+"'\n")
	lock := filepath.Join(ws, "mise.lock")
	body := "lockfile_version=3\n[[tools.\"http:fixture\"]]\nversion='1.2.3'\nbackend='http:fixture'\nspecifiers=['1']\n[tools.\"http:fixture\".\"platforms.linux-x64\"]\nchecksum='sha256:" + sha + "'\nurl='" + url + "'\n"
	write(lock, body)
	invoke := func(code int, args ...string) string {
		t.Helper()
		var out, diag bytes.Buffer
		if got := run(append(args, flags...), &out, &diag); got != code {
			t.Fatalf("%v: exit=%d stdout=%q stderr=%q", args, got, &out, &diag)
		}
		return out.String() + diag.String()
	}
	readPlan := func(status string) string {
		t.Helper()
		var p plan.Plan
		if err := json.Unmarshal([]byte(invoke(0, "plan")), &p); err != nil || p.Project == nil || p.Project.Trust != status {
			t.Fatalf("want %s: project=%+v %v", status, p.Project, err)
		}
		return p.Project.Prepare.Digest
	}
	old := readPlan("missing")
	invoke(0, "trust", "approve", "--digest", old)
	readPlan("current")
	write(lock, strings.Replace(body, "version='1.2.3'", "version='1.2.4'", 1))
	if readPlan("stale") == old {
		t.Fatal("lock version did not change review digest")
	}
	if out := invoke(1, "trust", "approve", "--digest", old); !strings.Contains(out, "exact current review digest") {
		t.Fatalf("old digest refusal: %s", out)
	}
	if out := invoke(0, "trust", "review"); !strings.Contains(out, `changed: "mise.lock"`) || !strings.Contains(out, "1.2.4") {
		t.Fatalf("missing lock change: %s", out)
	}
}

func TestTrustReviewProtectionOnly(t *testing.T) {
	ws, _, flags := trustFixture(t)
	putProject(t, ws, "protect=['policy']\n")
	if err := os.Mkdir(filepath.Join(ws, "policy"), 0700); err != nil {
		t.Fatal(err)
	}
	var out, diag bytes.Buffer
	code := run(append([]string{"trust", "review"}, flags...), &out, &diag)
	if code != 0 || diag.Len() != 0 || !strings.Contains(out.String(), "no consent required") || strings.Contains(out.String(), "not wired") || strings.Contains(out.String(), "prep network") {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, &out, &diag)
	}
}
