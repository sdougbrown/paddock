package resolve

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/plan"
)

func gitFixture(t *testing.T, dir string, args ...string) []byte {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=fixture", "GIT_AUTHOR_EMAIL=test@example.invalid", "GIT_COMMITTER_NAME=fixture", "GIT_COMMITTER_EMAIL=test@example.invalid")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %q: %v: %s", args, err, out)
	}
	return out
}

func projectResolver(t *testing.T) (*Resolver, string, Options) {
	t.Helper()
	root := t.TempDir()
	put(t, filepath.Join(root, "profiles", "dev.toml"), "engine='podman'\ndefault_spec='generic'\n[workspace]\nmode='rw'\n")
	put(t, filepath.Join(root, "projects", "generic.toml"), "")
	ws := t.TempDir()
	gitFixture(t, ws, "init", "-q")
	r := New(config.Root{Dir: root}, t.TempDir())
	r.Cwd = func() (string, error) { return ws, nil }
	return r, ws, Options{Profile: "dev"}
}

func put(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestProjectDiscovery(t *testing.T) {
	r, ws, o := projectResolver(t)
	p, err := r.Resolve(o)
	if err != nil || p.Project != nil || p.Sources["workspace"] != "current directory" || p.Sources["project"] != "" {
		t.Fatalf("absent manifest: %v, %+v", err, p)
	}
	manifest := filepath.Join(ws, "paddock.toml")
	put(t, manifest, "version=1\n")
	gitFixture(t, ws, "add", "paddock.toml")
	gitFixture(t, ws, "commit", "-qm", "initial")
	nested := filepath.Join(ws, "nested")
	put(t, filepath.Join(nested, "untracked"), "untracked")
	put(t, manifest, "version=1\n# staged\n")
	gitFixture(t, ws, "add", "paddock.toml")
	body := "version=1\n# working bytes\n"
	put(t, manifest, body)
	index := gitFixture(t, ws, "ls-files", "--stage")
	gitFixture(t, ws, "remote", "add", "origin", "https://user:origin-secret@example.org/acme/project.git?token=ignored")
	put(t, filepath.Join(r.Root.Dir, "projects", "acme", "project.toml"), "")
	r.Cwd = func() (string, error) { return nested, nil }
	p, err = r.Resolve(o)
	realNested, _ := filepath.EvalSymlinks(nested)
	if err != nil || p.Project == nil || p.Spec != "acme/project" || p.Workspace != realNested || p.Workdir != realNested || p.Sources["spec"] != "git origin" {
		t.Fatalf("implicit cwd: %v, %+v", err, p)
	}
	digest, key := p.Review.Digest(), p.Review.Key()
	if !bytes.Equal(p.Review.manifest, []byte(body)) {
		t.Fatal("did not read working manifest bytes")
	}
	o.Workspace = nested
	if p, err := r.Resolve(o); err != nil || p.Project != nil {
		t.Fatalf("explicit nested: %v, %+v", err, p)
	}
	o.Workspace = ws
	o.Spec = "generic"
	p, err = r.Resolve(o)
	if err != nil || p.Project == nil || p.Spec != "generic" || p.Sources["spec"] != "--spec" || p.Review.Key() != key {
		t.Fatalf("explicit root/spec: %v, %+v", err, p)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(ws, alias); err != nil {
		t.Fatal(err)
	}
	o.Workspace = alias
	p, err = r.Resolve(o)
	if err != nil || p.Review.Key() != key {
		t.Fatalf("alias has different grant scope: %v", err)
	}
	linked := filepath.Join(t.TempDir(), "linked")
	gitFixture(t, ws, "worktree", "add", "-qb", "fixture-linked", linked)
	put(t, filepath.Join(linked, "paddock.toml"), body)
	o.Workspace = linked
	p, err = r.Resolve(o)
	if err != nil || p.Project == nil || p.Review.Key() == key || p.Review.Digest() != digest {
		t.Fatalf("linked worktree scope or consent inputs: %v, %+v", err, p)
	}
	if !bytes.Equal(index, gitFixture(t, ws, "ls-files", "--stage")) {
		t.Fatal("original Git index changed")
	}
	if got, err := os.ReadFile(manifest); err != nil || string(got) != body {
		t.Fatalf("working file changed: %q %v", got, err)
	}
	o.Workspace = filepath.Join(ws, ".git")
	if p, err := r.Resolve(o); err != nil || p.Project != nil {
		t.Fatalf("Git directory: %v, %+v", err, p)
	}
	bare := t.TempDir()
	gitFixture(t, bare, "init", "--bare", "-q")
	put(t, filepath.Join(bare, "paddock.toml"), "bad intentionally")
	o.Workspace = bare
	if p, err := r.Resolve(o); err != nil || p.Project != nil {
		t.Fatalf("bare: %v, %+v", err, p)
	}
}

func TestProjectBoundaries(t *testing.T) {
	r, ws, o := projectResolver(t)
	manifest := filepath.Join(ws, "paddock.toml")
	nested := filepath.Join(ws, "nested")
	for _, dir := range []string{nested, filepath.Join(ws, "operator"), filepath.Join(ws, "project")} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	companion, readonly := t.TempDir(), t.TempDir()
	put(t, filepath.Join(companion, "paddock.toml"), "ignored")
	put(t, filepath.Join(r.Root.Dir, "profiles", "dev.toml"), fmt.Sprintf("engine='podman'\ndefault_spec='generic'\n[workspace]\nmode='rw'\nreadonly=['operator']\n[workspaces.write]\npath=%q\nmode='rw'\n[workspaces.read]\npath=%q\n", mustReal(t, companion), mustReal(t, readonly)))
	for _, tc := range []struct{ body, want string }{
		{"version=2", "version"}, {"version=1\n[network]\npolicy='host'", "unknown key"},
		{"version=1\n[setup]\ncommand=['true']", "setup.inputs"},
		{"version=1\nprotect=['../escape']", "canonical"},
	} {
		put(t, manifest, tc.body)
		if _, err := r.Resolve(o); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: %v", tc.body, err)
		}
	}
	if err := os.Remove(manifest); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(companion, "paddock.toml"), manifest); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Resolve(o); err == nil || !strings.Contains(err.Error(), "paddock.toml") {
		t.Fatalf("symlink manifest: %v", err)
	}
	if err := os.Remove(manifest); err != nil {
		t.Fatal(err)
	}
	put(t, manifest, "version=1\nprotect=['operator','project']\n")
	p, err := r.Resolve(o)
	if err != nil {
		t.Fatal(err)
	}
	for _, check := range []struct {
		path, source string
		ro           bool
	}{
		{filepath.Join(ws, "project"), "paddock.toml", true},
		{filepath.Join(ws, "operator"), r.Root.ProfilePath("dev"), true},
		{companion, "", false},
		{readonly, "", true},
	} {
		path := mustReal(t, check.path)
		count := 0
		for i, mount := range p.Mounts {
			if mount.Guest != path {
				continue
			}
			count++
			if mount.Host != path || mount.ReadOnly != check.ro {
				t.Errorf("mount for %q = %+v; want same host path and read_only=%v", path, mount, check.ro)
			}
			if got := p.Sources[fmt.Sprintf("mounts.%d", i)]; check.source != "" && got != check.source {
				t.Errorf("source for %q = %q, want %q", path, got, check.source)
			}
		}
		if count != 1 {
			t.Errorf("mount count for %q = %d, want 1", path, count)
		}
	}
	r.Cwd = func() (string, error) { return nested, nil }
	put(t, filepath.Join(nested, "operator", "sentinel"), "")
	if _, err := r.Resolve(o); err == nil || !strings.Contains(err.Error(), "paddock.toml") || !strings.Contains(err.Error(), "profiles") {
		t.Fatalf("nested primary/protect conflict: %v", err)
	}
	o.Workspace = ws
	o.OperatorOnly = true
	if p, err := r.Resolve(o); err != nil || p.Project != nil || hasMount(p.Mounts, mustReal(t, filepath.Join(ws, "project"))) {
		t.Fatalf("verify inherited project: %v %+v", err, p)
	}
}

func mustReal(t *testing.T, path string) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return real
}

func TestTrustInputDrift(t *testing.T) {
	r, ws, o := projectResolver(t)
	if runtime.GOARCH != "amd64" {
		t.Skip("executable prep candidate is linux/amd64")
	}
	put(t, filepath.Join(ws, "paddock.toml"), "version=1\n[setup]\ncommand=['true']\ninputs=['input']\n")
	file := filepath.Join(ws, "input", ".ignored")
	put(t, file, "original")
	a, err := r.Resolve(o)
	if err != nil {
		t.Fatal(err)
	}
	changes := []func(){func() {
		if err := os.Chmod(file, 0700); err != nil {
			t.Fatal(err)
		}
	}, func() { put(t, file, "replaced") }, func() {
		if err := os.Mkdir(filepath.Join(ws, "input", "empty"), 0700); err != nil {
			t.Fatal(err)
		}
	}}
	for _, change := range changes {
		change()
		b, err := r.Resolve(o)
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Review.Revalidate(b.Review); err == nil {
			t.Fatal("drift was accepted")
		}
	}
	if len(a.Review.setup) != 2 || string(a.Review.setup[1].data) != "original" || a.Review.setup[1].exec != 0 {
		t.Fatal("owned bytes or mode changed after capture")
	}
	tree, err := openTree(mustReal(t, ws))
	if err != nil {
		t.Fatal(err)
	}
	defer tree.root.Close()
	if _, err := tree.capture([]string{"input"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(file, file+"-moved"); err != nil {
		t.Fatal(err)
	}
	put(t, file, "replaced")
	if err := tree.revalidate(); err == nil {
		t.Fatal("same-content inode replacement was not detected")
	}
}

func TestProjectUnknownTarget(t *testing.T) {
	r, ws, o := projectResolver(t)
	r.arch = "386"
	put(t, filepath.Join(ws, "paddock.toml"), "version=1\n[tools]\n")
	put(t, filepath.Join(ws, "mise.toml"), "[tools]\nnode='22'\n")
	put(t, filepath.Join(ws, "mise.lock"), "lockfile_version=3\n[[tools.node]]\nversion='22.16.0'\nbackend='node'\nspecifiers=['22']\n")
	p, err := r.Resolve(o)
	if err != nil {
		t.Fatal(err)
	}
	if p.Project.Prepare.Target != "unknown" || !strings.Contains(p.Review.BlockedReason(), "runtime target is unknown") {
		t.Fatalf("unknown target must be inspectable but not approvable: %+v", p.Project.Prepare)
	}
	if got := p.Project.Requirements.Tools.Versions[0]; got.Locked != "22.16.0" || got.TargetResolved != "unknown" {
		t.Fatalf("unknown target selected a runtime artifact: %+v", got)
	}
	r.arch = "amd64"
	if _, err := r.Resolve(o); err == nil || !strings.Contains(err.Error(), "missing matching target entry") {
		t.Fatalf("known target missing its lock: %v", err)
	}
}

func TestProjectBundleReview(t *testing.T) {
	r, ws, o := projectResolver(t)
	put(t, filepath.Join(ws, "paddock.toml"), "version=1\n[botfiles]\nbundle='starter'\n")
	p, err := r.Resolve(o)
	if err != nil || p.Review.BlockedReason() == "" {
		t.Fatalf("missing binding must block approval: %v", err)
	}
	bundle := mustReal(t, t.TempDir())
	put(t, filepath.Join(bundle, "shared", ".config", "base"), "base")
	put(t, filepath.Join(bundle, "harnesses", "demo", ".config", "adapter"), "adapter")
	bind := func(dir string) {
		t.Helper()
		tree, err := openTree(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer tree.root.Close()
		names, err := namesOf(tree.root)
		if err != nil {
			t.Fatal(err)
		}
		records, err := tree.capture(names)
		if err != nil {
			t.Fatal(err)
		}
		d := newDigest("paddock/botfiles-bundle")
		d.tree(records)
		binding := fmt.Sprintf("path=%q\ndigest=%q\n", dir, d.sum())
		put(t, filepath.Join(r.Root.Dir, "profiles", "dev.toml"), "engine='podman'\ndefault_spec='generic'\n[botfiles.starter]\n"+binding+"[botfiles.alias]\n"+binding)
	}
	bind(bundle)
	shared, err := r.Resolve(o)
	if err != nil || shared.Review.BlockedReason() != "" {
		t.Fatalf("shared review: %v", err)
	}
	put(t, filepath.Join(ws, "paddock.toml"), "version=1\n[botfiles]\nbundle='alias'\n")
	alias, err := r.Resolve(o)
	if err != nil || alias.Review.BlockedReason() != "" {
		t.Fatalf("alias review: %v", err)
	}
	const facet = "bundle, adapter and installer"
	if alias.Review.Facets()[facet] == shared.Review.Facets()[facet] {
		t.Fatal("changing only the binding name did not flag the bundle in review")
	}
	put(t, filepath.Join(ws, "paddock.toml"), "version=1\n[botfiles]\nbundle='starter'\n")
	o.Adapter = "demo"
	p, err = r.Resolve(o)
	if err != nil {
		t.Fatal(err)
	}
	if p.Review.Digest() == shared.Review.Digest() || len(p.Review.installer) == 0 {
		t.Fatal("adapter or installer is not captured")
	}
	o.Adapter = "unknown"
	if _, err := r.Resolve(o); err == nil || !strings.Contains(err.Error(), "selected adapter") {
		t.Fatalf("unknown adapter: %v", err)
	}
	o.Adapter = "demo"
	put(t, filepath.Join(bundle, "install.py"), "substituted")
	if _, err := r.Resolve(o); err == nil || !strings.Contains(err.Error(), "operator pin") {
		t.Fatalf("bundle drift: %v", err)
	}
	bind(bundle)
	if _, err := r.Resolve(o); err == nil || !strings.Contains(err.Error(), "cannot supply") {
		t.Fatalf("pinned installer substitution: %v", err)
	}
	if err := os.Remove(filepath.Join(bundle, "install.py")); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(bundle, "harnesses", "demo", ".config", "base"), "collision")
	bind(bundle)
	if _, err := r.Resolve(o); err == nil || !strings.Contains(err.Error(), "conflicting destinations") {
		t.Fatalf("bundle collision: %v", err)
	}
	inner := filepath.Join(mustReal(t, ws), "inner")
	put(t, filepath.Join(inner, "shared", "file"), "not operator-owned")
	bind(inner)
	if _, err := r.Resolve(o); err == nil || !strings.Contains(err.Error(), "disjoint") {
		t.Fatalf("checkout bundle root: %v", err)
	}
}

func TestProjectReviewDigest(t *testing.T) {
	r := Review{
		manifest: []byte("version=1\n"), engine: "podman", recipe: "recipe", network: plan.Network{Policy: "none"},
		view: plan.Project{Prepare: plan.ProjectPrepare{Target: "linux/amd64"}, Requirements: plan.ProjectRequirements{Setup: &plan.ProjectSetup{}}},
		argv: []string{"a", "bc"}, setup: []treeRecord{{path: "empty"}},
	}
	const golden = "sha256:549663b9e30b1b4a0bb15b871d20f9ba852aaaccd42acb6f6c8f948b62cee7c2"
	if got := r.fingerprint(); got != golden {
		t.Fatalf("digest wire contract: got %s want %s", got, golden)
	}
	r.argv = []string{"ab", "c"}
	if r.fingerprint() == golden {
		t.Fatal("ambiguous argv encoding")
	}
	r.argv = []string{"a", "bc"}
	r.setup[0].directory = true
	dir := r.fingerprint()
	r.setup = nil
	empty := r.fingerprint()
	if dir == golden || empty == golden || empty == dir {
		t.Fatal("empty directory, empty file and no records are distinct")
	}
	r.view.Requirements.Setup = nil
	if r.fingerprint() == empty {
		t.Fatal("missing setup and empty inputs are distinct")
	}
}

func TestProjectInputLimits(t *testing.T) {
	ws := mustReal(t, t.TempDir())
	put(t, filepath.Join(ws, "input", "file"), "fixture")
	if err := os.Link(filepath.Join(ws, "input", "file"), filepath.Join(ws, "hardlink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("input", filepath.Join(ws, "symlink")); err != nil {
		t.Fatal(err)
	}
	for _, paths := range [][]string{{"."}, {"../x"}, {"input//file"}, {".git/config"}, {"symlink/file"}, {"hardlink"}, {"input", "input"}, {"input", "input/file"}, {"input/*"}, {strings.Repeat("x/", 64) + "x"}, {strings.Repeat("x", 4097)}} {
		tree, err := openTree(ws)
		if err != nil {
			t.Fatal(err)
		}
		_, err = tree.capture(paths)
		tree.root.Close()
		if err == nil {
			t.Errorf("accepted %q", paths)
		}
	}
	f, err := os.Create(filepath.Join(ws, "oversize"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxInputBytes + 1); err != nil {
		t.Fatal(err)
	}
	f.Close()
	tree, err := openTree(ws)
	if err != nil {
		t.Fatal(err)
	}
	defer tree.root.Close()
	if _, err := tree.capture([]string{"oversize"}); err == nil {
		t.Fatal("accepted oversized input")
	}
	if _, err := tree.document("oversize"); err == nil {
		t.Fatal("accepted oversized document")
	}
	if _, err := tree.document("no-such-file"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}
