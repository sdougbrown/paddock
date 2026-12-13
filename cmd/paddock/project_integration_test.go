package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sdougbrown/paddock/images"
	"github.com/sdougbrown/paddock/internal/imgtag"
	"github.com/sdougbrown/paddock/internal/plan"
)

const nativeMiseSHA = "8d48bc510b7d844fad0bc7156c0855c2a1e7230c51e498a7f6b63b021f8b57c5"
const nativeFixture = "testdata/project"

func TestProjectProvisionPodman(t *testing.T) {
	if os.Getenv("PADDOCK_PODMAN_TESTS") != "1" || os.Getenv("PADDOCK_BUILD_TESTS") != "1" {
		t.Skip("set PADDOCK_PODMAN_TESTS=1 and PADDOCK_BUILD_TESTS=1 for native acceptance")
	}
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" || os.Geteuid() == 0 || os.Getenv("PADDOCK_PODMAN_SUDO") == "1" {
		t.Fatal("native Linux amd64 and direct rootless Podman required")
	}
	p := newNativeProject(t)
	source := p.lock("1.2.3", "1.2.3", "c213deb7454cb033be9527d98669d9daa8020ec7a24294fe14db7a282a65100f")
	digest := p.review("1.2.3", "1.2.3")
	p.failure("project consent is missing", "prepare", "--no-prompt")
	p.call(0, "trust", "approve", "--digest", digest)
	// Start independent CLI processes before waiting for any of them.
	var cold []*nativeClient
	for range 3 {
		cold = append(cold, p.start(strings.NewReader(""), "prepare", "--no-prompt"))
	}
	first := cold[0].check(0)
	old := nativePair(t, first)
	for _, client := range cold[1:] {
		if got := client.check(0); got != first {
			t.Fatalf("cold clients selected different outputs: %q vs %q", first, got)
		}
	}
	p.events("install\nsetup\n")
	p.removeSources(source)
	// Keep a real old worker blocked on its stdin pipe after an executable
	// lookup. A second lookup and exec must still succeed after refresh + GC.
	reader, release, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer release.Close()
	defer reader.Close()
	worker := p.start(reader, nativeWorkerArgs()...)
	reader.Close()
	select {
	case <-worker.firstLine:
	case <-worker.done:
		t.Fatalf("old worker exited before release: %v: %s", worker.err, &worker.stderr)
	case <-worker.ctx.Done():
		t.Fatal("timed out waiting for old worker's first lookup")
	}
	p.checkWorker(p.call(37, nativeWorkerArgs()...), old, "1.2.3")
	p.events("install\nsetup\n")
	// Reject a wrong target even with reusable output and no download source.
	lockPath := filepath.Join(p.workspace, "mise.lock")
	lock := nativeRead(t, lockPath)
	nativeWrite(t, lockPath, bytes.ReplaceAll(lock, []byte("linux-x64"), []byte("linux-arm64")), 0600)
	p.failure("missing matching target entry", "prepare", "--no-prompt")
	nativeWrite(t, lockPath, lock, 0600)
	p.failure("locked artifact missing", "prepare", "--no-prompt", "--refresh")
	for line := range strings.SplitSeq(p.call(0, "cache", "inspect"), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 1 && (fields[0] == "tools" || fields[0] == "dependencies") &&
			!slices.Contains(old[:], fields[1]) && !strings.Contains(line, "failed, not selected for reuse") {
			t.Fatalf("failed refresh exposed reusable output: %s", line)
		}
	}
	if got := p.call(0, "prepare", "--no-prompt"); got != first {
		t.Fatalf("warm selection after failure: %q, want %q", got, first)
	}
	p.events("install\nsetup\n")

	nativeWrite(t, source, nativeRead(t, filepath.Join(nativeFixture, "tool-1.2.3")), 0600)
	refreshed := nativePair(t, p.call(0, "prepare", "--no-prompt", "--refresh"))
	if old[0] == refreshed[0] || old[1] == refreshed[1] {
		t.Fatalf("successful refresh did not replace both generations: %v -> %v", old, refreshed)
	}
	p.checkWorker(p.call(37, nativeWorkerArgs()...), refreshed, "1.2.3")
	gc := p.call(0, "cache", "gc")
	p.checkRemoved(gc, refreshed)
	inventory := p.call(0, "cache", "inspect")
	for _, id := range old {
		if strings.Contains(gc, "removed "+id+"\n") || !slices.ContainsFunc(strings.Split(inventory, "\n"), func(line string) bool {
			return strings.Contains(line, " "+id+" ") && strings.Contains(line, "in use:")
		}) {
			t.Fatalf("active generation %s not protected:\n%s\n%s", id, gc, inventory)
		}
	}

	p.lock("1.2", "1.2.4", "0c360bcf857ea339ef0bf36f0a262c4d1e8ca2a606ab3cc0f117069fcb1de42c")
	p.failure("consent is stale", nativeWorkerArgs()...)
	p.failure("digest", "trust", "approve", "--digest", digest)
	p.events("install\nsetup\ninstall\nsetup\n")
	p.call(0, "trust", "approve", "--digest", p.review("1.2", "1.2.4"))
	// Launch, not prewarm, must provision on the newly approved lock.
	newOutput := p.call(37, nativeWorkerArgs()...)
	latest := nativePair(t, p.call(0, "prepare", "--no-prompt"))
	p.checkWorker(newOutput, latest, "1.2.4")
	p.checkWorktree()
	p.events(strings.Repeat("install\nsetup\n", 3))
	if _, err := io.WriteString(release, "pipe payload\n"); err != nil {
		t.Fatal(err)
	}
	release.Close()
	p.checkWorker(worker.check(37), old, "1.2.3")
	gc = p.call(0, "cache", "gc")
	p.checkRemoved(gc, old)
	p.checkRemoved(gc, latest)
	if got := p.call(0, "cache", "inspect"); !strings.Contains(got, "Cache empty.") {
		t.Fatalf("cache not empty after worker release: %s", got)
	}
	t.Logf("cold %v; refreshed %v; changed lock %v; old worker retained through GC and collected after exit", old, refreshed, latest)
}

func nativeWorkerArgs() []string {
	return []string{"run", "--no-prompt", "--", "/bin/sh", "worker.sh", "--literal", "two words", "$(exit 99);*", ""}
}

func (p nativeProject) checkWorker(out string, generations [2]string, version string) {
	p.t.Helper()
	lookup := fmt.Sprintf("/paddock/prepared/%s/mise/installs/http-fixture/%s/fixture fixture-%s\n", generations[0], version, version)
	want := lookup + lookup + "pipe payload:dependency bytes\n<--literal>\n<two words>\n<$(exit 99);*>\n<>\n"
	if out != want {
		p.t.Fatalf("worker stdout: got %q, want %q", out, want)
	}
}

func nativePair(t *testing.T, out string) [2]string {
	t.Helper()
	var pair [2]string
	if _, err := fmt.Sscanf(out, "Prepared tools: %s\nPrepared dependencies: %s", &pair[0], &pair[1]); err != nil {
		t.Fatalf("unexpected prepare output: %q", out)
	}
	return pair
}

func (p nativeProject) checkRemoved(out string, pair [2]string) {
	p.t.Helper()
	for _, id := range pair {
		if !strings.Contains(out, "removed "+id+"\n") {
			p.t.Fatalf("GC did not remove %s: %s", id, out)
		}
	}
}

func (p nativeProject) events(want string) {
	p.t.Helper()
	if got := string(nativeRead(p.t, p.eventLog)); got != want {
		p.t.Fatalf("prep container launches: got %q, want %q", got, want)
	}
}

func (p nativeProject) removeSources(source string) {
	p.t.Helper()
	if err := os.Remove(source); err != nil {
		p.t.Fatal(err)
	}
	// Remove retained copies of this download only, not closed lease state.
	staging := filepath.Join(p.home, ".cache/paddock/.prepared/staging")
	err := filepath.WalkDir(staging, func(path string, entry os.DirEntry, err error) error {
		if err == nil && entry.Name() == filepath.Base(source) && filepath.Base(filepath.Dir(path)) == "source" {
			return os.Remove(path)
		}
		return err
	})
	if err != nil && !os.IsNotExist(err) {
		p.t.Fatal(err)
	}
}

type nativeProject struct {
	t                                         *testing.T
	home, config, workspace, binary, eventLog string
	env                                       []string
}

func (p nativeProject) git(dir string, args ...string) {
	p.t.Helper()
	nativeExec(p.t, 15*time.Second, dir, p.env, append([]string{"git"}, args...)...)
}

func (p nativeProject) checkWorktree() {
	p.t.Helper()
	t, root := p.t, filepath.Dir(p.workspace)
	caller, rw, ro := filepath.Join(root, "caller"), filepath.Join(root, "rw"), filepath.Join(root, "ro")
	meta := filepath.Join(caller, ".git")
	index := nativeRead(t, filepath.Join(meta, "index"))
	result := p.plan()
	for path, readOnly := range map[string]bool{p.workspace: false, rw: false, ro: true, meta: true} {
		if !slices.ContainsFunc(result.Mounts, func(m plan.Mount) bool {
			return m.Host == path && m.Guest == path && m.ReadOnly == readOnly
		}) {
			t.Fatalf("plan lacks mount %s (read-only: %v): %+v", path, readOnly, result.Mounts)
		}
	}
	p.call(0, "run", "--no-prompt", "--", "/bin/sh", "-ec", `
test "$(git branch --show-current)" = native-worker
test "$(cat tracked)" = base && test "$(cat "$2/sentinel")" = read-only
test ! -e "$3/untracked"
echo worker > tracked; echo companion > "$1/new"
if touch "$2/forbidden" 2>/dev/null; then exit 90; fi`, "check-worktree", rw, ro, caller)
	for path, want := range map[string]string{filepath.Join(p.workspace, "tracked"): "worker\n", filepath.Join(rw, "new"): "companion\n",
		filepath.Join(caller, "tracked"): "unstaged\n", filepath.Join(caller, "untracked"): "untracked\n", filepath.Join(ro, "sentinel"): "read-only\n"} {
		if got := string(nativeRead(t, path)); got != want {
			t.Fatalf("%s: got %q, want %q", path, got, want)
		}
	}
	if !bytes.Equal(index, nativeRead(t, filepath.Join(meta, "index"))) {
		t.Fatal("worker changed caller's staged index bytes")
	}
}

func newNativeProject(t *testing.T) nativeProject {
	t.Helper()
	misePath := os.Getenv("PADDOCK_TEST_MISE")
	if !filepath.IsAbs(misePath) {
		t.Fatal("set PADDOCK_TEST_MISE to the absolute path of the pinned Linux x64 binary")
	}
	mise := nativeRead(t, misePath)
	if sum := fmt.Sprintf("%x", sha256.Sum256(mise)); sum != nativeMiseSHA {
		t.Fatalf("wrong mise SHA-256: %s", sum)
	}
	cache, err := filepath.Abs(nativeDir(t, "../../.cache"))
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.MkdirTemp(cache, "native-project-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	})
	p := nativeProject{t: t, home: nativeDir(t, root, "home"), config: nativeDir(t, root, "config"),
		workspace: nativeDir(t, root, "workspace"), binary: filepath.Join(root, "paddock"), eventLog: filepath.Join(root, "prep-events")}
	nativeWrite(t, p.eventLog, nil, 0600)
	binDir := nativeDir(t, root, "bin")
	initBin := filepath.Join(root, "paddock-init")
	buildEnv := append(os.Environ(), "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0", "GOPROXY=off", "GOSUMDB=off", "GOTOOLCHAIN=local", "GOTELEMETRY=off", "TMPDIR="+root)
	nativeExec(t, 2*time.Minute, "", buildEnv, "go", "build", "-o", p.binary, ".")
	binary := nativeRead(t, p.binary)
	nativeWrite(t, initBin, binary, 0700)
	podman, err := exec.LookPath("podman")
	if err != nil {
		t.Fatal(err)
	}
	hostHome, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(hostHome) {
		t.Fatal("missing operator Podman HOME", err)
	}
	nativeWrite(t, filepath.Join(binDir, "podman"), nativeRead(t, filepath.Join(nativeFixture, "podman")), 0700)
	p.env = []string{"HOME=" + p.home, "PATH=" + binDir + ":" + os.Getenv("PATH"), "LC_ALL=C", "TMPDIR=" + root,
		"PADDOCK_CONFIG_DIR=" + p.config, "PADDOCK_INIT=" + initBin, "NATIVE_PODMAN=" + podman,
		"NATIVE_PODMAN_HOME=" + hostHome, "NATIVE_EVENTS=" + p.eventLog, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
	var storage []string
	for _, name := range []string{"XDG_DATA_HOME", "XDG_CONFIG_HOME", "XDG_RUNTIME_DIR", "CONTAINERS_STORAGE_CONF"} {
		if value, ok := os.LookupEnv(name); ok {
			storage = append(storage, name+"="+value)
			p.env = append(p.env, "NATIVE_"+name+"="+value)
		}
	}
	podEnv := append(storage, "PATH="+os.Getenv("PATH"), "HOME="+hostHome, "TMPDIR="+root, "CONTAINERS_CONF=/dev/null", "CONTAINERS_CONF_OVERRIDE=/dev/null")
	pod := func(budget time.Duration, args ...string) string {
		return nativeExec(t, budget, "", podEnv, append([]string{podman, "--remote=false"}, args...)...)
	}
	version := strings.TrimSpace(pod(15*time.Second, "info", "--format", "{{.Host.Security.Rootless}} {{.Version.Version}}"))
	if !strings.HasPrefix(version, "true ") {
		t.Fatalf("expected rootless Podman, got %q", version)
	}
	baseHash, err := imgtag.Hash(images.BaseDockerfile, "", "")
	if err != nil {
		t.Fatal(err)
	}
	base := "paddock/base:" + baseHash[:12]
	pod(15*time.Second, "image", "exists", "localhost/"+base)
	spec := filepath.Base(root)
	layer := nativeDir(t, p.config, "layer")
	dockerfile := "ARG PADDOCK_PARENT\nFROM ${PADDOCK_PARENT}\nCOPY --chmod=0755 mise /usr/local/bin/mise\nLABEL paddock-native-fixture=" + spec + "\n"
	df := filepath.Join(layer, "Dockerfile")
	nativeWrite(t, df, []byte(dockerfile), 0600)
	nativeWrite(t, filepath.Join(layer, "mise"), mise, 0600)
	hash, err := imgtag.Hash([]byte(dockerfile), layer, base)
	if err != nil {
		t.Fatal(err)
	}
	tag := "localhost/" + imgtag.LayerTag(spec, hash)
	pod(2*time.Minute, "build", "--pull=never", "--network=none", "--build-arg", "PADDOCK_PARENT=localhost/"+base, "-t", tag, "-f", df, layer)
	t.Cleanup(func() { pod(15*time.Second, "rmi", "--no-prune", tag) })
	t.Logf("Podman %s; image %s; mise 2026.10.3 sha256:%s; CLI/init sha256:%x", version, tag, nativeMiseSHA, sha256.Sum256(binary))
	nativeWrite(t, filepath.Join(nativeDir(t, p.config, "projects"), spec+".toml"), []byte(fmt.Sprintf("[image]\ndockerfile='layer/Dockerfile'\nmise_sha256='sha256:%s'\n", nativeMiseSHA)), 0600)
	caller, rw, ro := nativeDir(t, root, "caller"), nativeDir(t, root, "rw"), nativeDir(t, root, "ro")
	nativeWrite(t, filepath.Join(ro, "sentinel"), []byte("read-only\n"), 0600)
	profile := fmt.Sprintf("engine='podman'\ndefault_spec=%q\n[workspace]\nmode='rw'\n[network]\npolicy='none'\n"+
		"[workspaces.rw]\npath=%q\nmode='rw'\n[workspaces.ro]\npath=%q\n[workspaces.metadata]\npath=%q\n", spec, rw, ro, filepath.Join(caller, ".git"))
	nativeWrite(t, filepath.Join(nativeDir(t, p.config, "profiles"), "native.toml"), []byte(profile), 0600)
	p.git(caller, "init", "-q")
	tracked := filepath.Join(caller, "tracked")
	nativeWrite(t, tracked, []byte("base\n"), 0600)
	p.git(caller, "add", "tracked")
	p.git(caller, "-c", "user.name=Paddock Fixture", "-c", "user.email=fixture@localhost", "commit", "-qm", "fixture base")
	p.git(caller, "worktree", "add", "-qb", "native-worker", p.workspace)
	nativeWrite(t, tracked, []byte("staged\n"), 0600)
	p.git(caller, "add", "tracked")
	nativeWrite(t, tracked, []byte("unstaged\n"), 0600)
	nativeWrite(t, filepath.Join(caller, "untracked"), []byte("untracked\n"), 0600)
	for _, name := range []string{"paddock.toml", "setup.sh", "worker.sh"} {
		nativeWrite(t, filepath.Join(p.workspace, name), nativeRead(t, filepath.Join(nativeFixture, name)), 0600)
	}
	nativeWrite(t, filepath.Join(p.workspace, "dependency"), []byte("dependency bytes\n"), 0600)
	return p
}

func (p nativeProject) lock(requested, version, digest string) string {
	p.t.Helper()
	payload := nativeRead(p.t, filepath.Join(nativeFixture, "tool-"+version))
	if got := fmt.Sprintf("%x", sha256.Sum256(payload)); got != digest {
		p.t.Fatalf("fixture %s SHA-256: %s, want %s", version, got, digest)
	}
	url := "file:///paddock/prep/source/" + digest
	manifest := fmt.Sprintf("[tools.\"http:fixture\"]\nversion = %q\nbin = \"fixture\"\nurl = %q\nchecksum = %q\n", requested, url, "sha256:"+digest)
	lock := fmt.Sprintf(`lockfile_version = 3
[[tools."http:fixture"]]
version = %q
backend = "http:fixture"
specifiers = [%q]
[tools."http:fixture"."platforms.linux-x64"]
checksum = %q
url = %q
`, version, requested, "sha256:"+digest, url)
	nativeWrite(p.t, filepath.Join(p.workspace, "mise.toml"), []byte(manifest), 0600)
	nativeWrite(p.t, filepath.Join(p.workspace, "mise.lock"), []byte(lock), 0600)
	source := filepath.Join(nativeDir(p.t, p.config, "prep-sources"), digest)
	nativeWrite(p.t, source, payload, 0600)
	return source
}

func (p nativeProject) plan() plan.Plan {
	p.t.Helper()
	var result plan.Plan
	if err := json.Unmarshal([]byte(p.call(0, "plan")), &result); err != nil {
		p.t.Fatal(err)
	}
	return result
}

func (p nativeProject) review(requested, version string) string {
	p.t.Helper()
	project := p.plan().Project
	want := plan.ToolVersion{Tool: "http:fixture", Requested: requested, Locked: version, TargetResolved: "unknown"}
	if project == nil || project.Prepare.Target != "linux/amd64" || project.Prepare.Network != "none" || project.Requirements.Tools == nil ||
		!slices.Equal(project.Requirements.Tools.Versions, []plan.ToolVersion{want}) || !strings.HasPrefix(project.Prepare.Digest, "sha256:") {
		p.t.Fatalf("unexpected preparation review: %+v", project)
	}
	return project.Prepare.Digest
}

func (p nativeProject) call(status int, args ...string) string {
	p.t.Helper()
	return p.start(strings.NewReader("pipe payload\n"), args...).check(status)
}

func (p nativeProject) failure(message string, args ...string) {
	p.t.Helper()
	c := p.start(strings.NewReader(""), args...)
	if out := c.check(1); out != "" || !strings.Contains(c.stderr.String(), message) {
		p.t.Fatalf("%q should fail with %q: stdout %q stderr %q", args, message, out, &c.stderr)
	}
}

type nativeClient struct {
	t               *testing.T
	ctx             context.Context
	cmd             *exec.Cmd
	firstLine, done chan struct{}
	stdout, stderr  bytes.Buffer
	err             error
}

func (p nativeProject) start(in io.Reader, args ...string) *nativeClient {
	p.t.Helper()
	if args[0] != "cache" {
		at := slices.Index(args, "--")
		if at == -1 {
			at = len(args)
		}
		args = slices.Insert(slices.Clone(args), at, "--profile", "native", "--workspace", p.workspace)
	}
	ctx, cancel := context.WithTimeout(p.t.Context(), 4*time.Minute)
	cmd := exec.CommandContext(ctx, p.binary, args...)
	c := &nativeClient{t: p.t, ctx: ctx, cmd: cmd, firstLine: make(chan struct{}), done: make(chan struct{})}
	cmd.Dir, cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr = filepath.Join(filepath.Dir(p.workspace), "caller"), p.env, in, c, &c.stderr
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 20 * time.Second
	if err := cmd.Start(); err != nil {
		cancel()
		p.t.Fatal(err)
	}
	p.t.Logf("CLI pid %d: %s", cmd.Process.Pid, strings.Join(args[:min(2, len(args))], " "))
	go func() { c.err = cmd.Wait(); close(c.done) }()
	p.t.Cleanup(func() { cancel(); <-c.done })
	return c
}

func (c *nativeClient) Write(b []byte) (int, error) {
	n, err := c.stdout.Write(b)
	if bytes.Contains(b, []byte{'\n'}) {
		select {
		case <-c.firstLine:
		default:
			close(c.firstLine)
		}
	}
	return n, err
}

func (c *nativeClient) check(status int) string {
	c.t.Helper()
	<-c.done
	if got := c.cmd.ProcessState.ExitCode(); got != status || c.ctx.Err() != nil || (status == 0 && c.err != nil) ||
		(status == 37 && c.stderr.String() != "worker diagnostic\n") {
		c.t.Fatalf("%q: status %d want %d, wait %v, context %v\nstdout: %s\nstderr: %s", c.cmd.Args, got, status, c.err, c.ctx.Err(), &c.stdout, &c.stderr)
	}
	return c.stdout.String()
}

func nativeExec(t *testing.T, budget time.Duration, dir string, env []string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	bounded := exec.CommandContext(ctx, args[0], args[1:]...)
	bounded.Env, bounded.Dir = env, dir
	bounded.WaitDelay = 5 * time.Second
	var out bytes.Buffer
	bounded.Stdout, bounded.Stderr = &out, &out
	if err := bounded.Start(); err != nil {
		t.Fatal(err)
	}
	t.Logf("pid %d: %s", bounded.Process.Pid, strings.Join(args[:min(2, len(args))], " "))
	if err := bounded.Wait(); err != nil {
		t.Fatalf("%q: %v\n%s", args, err, &out)
	}
	return out.String()
}

func nativeDir(t *testing.T, paths ...string) string {
	t.Helper()
	path := filepath.Join(paths...)
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func nativeRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func nativeWrite(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
}
