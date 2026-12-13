package prepare

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/engine"
	"github.com/sdougbrown/paddock/internal/plan"
	"github.com/sdougbrown/paddock/internal/resolve"
	"golang.org/x/sys/unix"
)

const fixtureBytes = "#!/bin/sh\nprintf \"%s\\n\" fixture-1.2.3\n"
const fixtureDigest = "c213deb7454cb033be9527d98669d9daa8020ec7a24294fe14db7a282a65100f"
const fixtureURL = "file:///paddock/prep/source/" + fixtureDigest
const manifest = `[tools."http:fixture"]
version = "1.2.3"
bin = "fixture"
url = "` + fixtureURL + `"
checksum = "sha256:` + fixtureDigest + `"
`
const lockfile = `lockfile_version = 3
[[tools."http:fixture"]]
version = "1.2.3"
backend = "http:fixture"
specifiers = ["1.2.3"]
[tools."http:fixture"."platforms.linux-x64"]
checksum = "sha256:` + fixtureDigest + `"
url = "` + fixtureURL + `"
`

func TestLockedInputs(t *testing.T) {
	cut := func(in, prefix string) string {
		var lines []string
		for line := range strings.SplitSeq(in, "\n") {
			if !strings.HasPrefix(line, prefix) {
				lines = append(lines, line)
			}
		}
		return strings.Join(lines, "\n")
	}
	wrong := strings.Repeat("a", 64)
	cases := []struct {
		name, manifest, lock string
		good                 bool
	}{
		{"matching", manifest, lockfile, true},
		{"lock SHA only", cut(manifest, "checksum"), lockfile, true},
		{"missing lock", manifest, "", false},
		{"stale lock", strings.ReplaceAll(manifest, "1.2.3", "1.2.4"), lockfile, false},
		{"wrong target", manifest, strings.ReplaceAll(lockfile, "linux-x64", "linux-arm64"), false},
		{"wrong lock SHA", manifest, strings.ReplaceAll(lockfile, "sha256:"+fixtureDigest, "sha256:"+wrong), false},
		{"wrong manifest SHA", strings.ReplaceAll(manifest, "sha256:"+fixtureDigest, "sha256:"+wrong), lockfile, false},
		{"manifest SHA only", manifest, cut(lockfile, "checksum"), false},
		{"no SHA", cut(manifest, "checksum"), cut(lockfile, "checksum"), false},
		{"missing manifest URL", cut(manifest, "url"), lockfile, false},
		{"missing lock URL", manifest, cut(lockfile, "url"), false},
		{"mismatched manifest URL", strings.ReplaceAll(manifest, fixtureURL, "file:///absent"), lockfile, false},
		{"mismatched lock URL", manifest, strings.ReplaceAll(lockfile, fixtureURL, "file:///absent"), false},
		{"file escape", strings.ReplaceAll(manifest, fixtureURL, "file:///paddock/prep/source/../"+fixtureDigest), strings.ReplaceAll(lockfile, fixtureURL, "file:///paddock/prep/source/../"+fixtureDigest), false},
		{"hooks", manifest + "\n[hooks]\nenter='bad'\n", lockfile, false},
		{"https without allowlist", strings.ReplaceAll(manifest, fixtureURL, "https://example.com/a"), strings.ReplaceAll(lockfile, fixtureURL, "https://example.com/a"), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for _, name := range []string{"mise.toml", ".mise.toml"} {
				if _, err := config.DecodeMise(name, []byte(c.manifest), []byte(c.lock), "linux-x64", nil); (err == nil) != c.good {
					t.Fatalf("%s: %v", name, err)
				}
			}
		})
	}
	for _, kind := range []string{"intact", "missing", "tampered", "symlink", "unsafe mode"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			dst := filepath.Join(t.TempDir(), "source")
			local := filepath.Join(root, "prep-sources", fixtureDigest)
			if err := os.Mkdir(filepath.Dir(local), 0700); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "intact":
				put(t, local, fixtureBytes, 0600)
			case "tampered":
				put(t, local, strings.ReplaceAll(fixtureBytes, "1.2.3", "9.9.9"), 0600)
			case "symlink":
				outside := filepath.Join(t.TempDir(), "payload")
				put(t, outside, fixtureBytes, 0600)
				if err := os.Symlink(outside, local); err != nil {
					t.Fatal(err)
				}
			case "unsafe mode":
				put(t, local, fixtureBytes, 0666)
				if err := os.Chmod(local, 0666); err != nil {
					t.Fatal(err)
				}
			}
			err := stageSources(config.Root{Dir: root}, dst, []artifact{{Digest: fixtureDigest}})
			if (err == nil) != (kind == "intact") {
				t.Fatalf("stage result: %v", err)
			}
			if err == nil {
				got, e := os.ReadFile(filepath.Join(dst, fixtureDigest))
				if e != nil || string(got) != fixtureBytes {
					t.Fatalf("verified copy: %q %v", got, e)
				}
			}
		})
	}
}

func put(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
}

func fixtureReview(t *testing.T, configDir, workspace, home, name, mise, setup, profileNetwork, image string) *resolve.Resolution {
	t.Helper()
	if runtime.GOARCH != "amd64" {
		t.Skip("the locked preparation fixture requires the linux/amd64 target")
	}
	for _, d := range []string{workspace, filepath.Join(configDir, "profiles"), filepath.Join(configDir, "projects"), filepath.Join(configDir, "prep-sources")} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := exec.Command("git", "-C", workspace, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	put(t, filepath.Join(configDir, "profiles", "dev.toml"), "engine = 'podman'\ndefault_spec = 'fixture'\n[workspace]\nmode = 'rw'\n"+profileNetwork, 0600)
	if image == "" {
		put(t, filepath.Join(configDir, "Dockerfile"), "FROM scratch\n", 0600)
		image = "dockerfile='Dockerfile'\n"
	}
	put(t, filepath.Join(configDir, "projects", "fixture.toml"), "[image]\nmise_sha256 = '"+misePin+"'\n"+image, 0600)
	put(t, filepath.Join(workspace, "paddock.toml"), "version=1\n[tools]\nmanifest='"+name+"'\n"+setup, 0600)
	put(t, filepath.Join(workspace, name), mise, 0600)
	put(t, filepath.Join(workspace, "mise.lock"), lockfile, 0600)
	put(t, filepath.Join(configDir, "prep-sources", fixtureDigest), fixtureBytes, 0600)
	r := resolve.New(config.Root{Dir: configDir}, home)
	resolution, err := r.Resolve(resolve.Options{Profile: "dev", Workspace: workspace, Argv: []string{"true"}})
	if err != nil {
		t.Fatal(err)
	}
	return resolution
}

type prepFake struct {
	run func(*plan.Plan, engine.Options) (int, error)
}

func (f prepFake) PinnedImage(context.Context, string) (engine.Image, error) {
	return engine.Image{ID: "sha256:" + strings.Repeat("a", 64), OS: "linux", Arch: "amd64", ABI: "test"}, nil
}
func (f prepFake) Run(_ context.Context, p *plan.Plan, o engine.Options) (int, error) {
	return f.run(p, o)
}

func TestPreparationFailurePreservesHostCause(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	r := fixtureReview(t, root, t.TempDir(), home, "mise.toml", manifest, "", "", "")
	fake := prepFake{run: func(_ *plan.Plan, o engine.Options) (int, error) {
		fmt.Fprintln(o.Preparation.Stderr, "private guest diagnostic")
		return 1, fmt.Errorf("watchdog startup: %w", context.Canceled)
	}}
	b := Builder{Store: Store{Home: home}, Config: config.Root{Dir: root}, Runtime: fake}
	_, err := b.Prepare(t.Context(), r.Review, false)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "watchdog startup") || strings.Contains(err.Error(), "private guest diagnostic") {
		t.Fatalf("expected host failure without guest output: %v", err)
	}
}

func workerProfile(companion string) string {
	return fmt.Sprintf(`[network]
policy='host'
[env]
SECRET='env:SECRET'
[mounts]
readonly=[%q]
`, companion)
}

func checkWorkerProfile(t *testing.T, r *resolve.Resolution, companion string) map[string]bool {
	t.Helper()
	if len(r.Env) != 1 || r.Env[0].Name != "SECRET" || r.Env[0].Source != plan.SourceEnv || r.Env[0].Ref != "SECRET" || r.Network.Policy != "host" {
		t.Fatal("fixture did not resolve the worker's credential and host network")
	}
	workerMounts := make(map[string]bool)
	for _, m := range r.Mounts {
		if m.Host == companion && !m.ReadOnly {
			t.Fatal("fixture companion must be read-only")
		}
		workerMounts[m.Host] = true
	}
	if !workerMounts[companion] || !workerMounts[r.Workspace] {
		t.Fatal("fixture did not mount both checkout and companion")
	}
	return workerMounts
}

func TestFailedRefreshKeepsPreparedPair(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	r := fixtureReview(t, root, t.TempDir(), home, "mise.toml", manifest, "[setup]\ncommand=['true']\ninputs=[]\n", "", "")
	calls, fault := 0, ""
	b := Builder{Store: Store{Home: home}, Config: config.Root{Dir: root}}
	b.Runtime = prepFake{run: func(p *plan.Plan, o engine.Options) (int, error) {
		calls++
		l := o.Preparation.Lease
		stage, err := l.Stage()
		if err != nil {
			t.Fatal(err)
		}
		owner, err := ClaimRuntime(home, l.Runtime(), stage, p.Engine, "test")
		if err != nil {
			t.Fatal(err)
		}
		if err := owner.Activate(); err != nil {
			t.Fatal(err)
		}
		if p.Mounts[len(p.Mounts)-1].Guest == plan.PrepSource {
			const bin = "mise/installs/http-fixture/1.2.3"
			m := p.Mounts[1]
			if err := os.MkdirAll(filepath.Join(m.Host, bin), 0700); err != nil {
				t.Fatal(err)
			}
			put(t, filepath.Join(m.Host, bin, "fixture"), fixtureBytes, 0700)
			fmt.Fprintln(o.Preparation.Stdout, m.Guest+"/"+bin)
		} else if fault == "unresolved" {
			return 1, fmt.Errorf("runtime absence unknown")
		} else if fault == "failed" {
			return 1, owner.Complete()
		}
		return 0, owner.Complete()
	}}
	prepare := func(refresh bool) Prepared {
		t.Helper()
		p, err := b.Prepare(t.Context(), r.Review, refresh)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Close(); err != nil {
			t.Fatal(err)
		}
		return p
	}
	first := prepare(false)
	old := prepare(true)
	if old.Tools.ID == first.Tools.ID || old.Dependencies.ID == first.Dependencies.ID {
		t.Fatal("successful refresh did not replace both generations")
	}
	for _, fault = range []string{"failed", "unresolved"} {
		if _, err := b.Prepare(t.Context(), r.Review, true); err == nil {
			t.Fatal("failed setup published")
		}
		before := calls
		if fault == "unresolved" {
			report, err := b.Store.Collect(t.Context())
			if err != nil || !strings.Contains(strings.Join(report.Kept, "\n"), old.Dependencies.ID+": refresh fallback") {
				t.Fatalf("missing fallback: %v %v", report, err)
			}
			if _, err := b.Prepare(t.Context(), r.Review, true); err == nil || calls != before {
				t.Fatal("refresh bypassed unresolved setup")
			}
		}
		if warm := prepare(false); calls != before || warm.Tools.ID != old.Tools.ID || warm.Dependencies.ID != old.Dependencies.ID {
			t.Fatal("lost the last working pair")
		}
	}
}

func TestPrepPlanAuthority(t *testing.T) {
	root, home, ws := t.TempDir(), t.TempDir(), t.TempDir()
	companion := t.TempDir()
	r := fixtureReview(t, root, ws, home, "mise.toml", manifest, "", workerProfile(companion)+"[claude]\n", "")
	workerMounts := checkWorkerProfile(t, r, companion)
	if !r.Claude.Enabled {
		t.Fatal("fixture did not enable Claude for the worker")
	}
	for _, failure := range []string{"install failed", "empty lookup", "invalid lookup"} {
		t.Run(failure, func(t *testing.T) {
			called := 0
			fake := prepFake{run: func(p *plan.Plan, o engine.Options) (int, error) {
				called++
				if p.Network.Policy != "none" || p.Claude.Enabled || p.Workspace != "" || len(p.Env) != 0 || p.Workdir != "/paddock/prep/input" {
					t.Fatalf("run authority leaked to prep: %+v", p)
				}
				for _, m := range p.Mounts {
					if !m.ReadOnly && !strings.HasPrefix(m.Guest, "/paddock/prepared/") {
						t.Fatalf("unexpected write bind: %v", m)
					}
					if workerMounts[m.Host] {
						t.Fatalf("checkout or companion leaked: %v", m)
					}
				}
				l := o.Preparation.Lease
				stage, err := l.Stage()
				if err != nil {
					return 1, err
				}
				owner, err := ClaimRuntime(home, l.Runtime(), stage, p.Engine, "ready")
				if err != nil {
					return 1, err
				}
				for _, op := range []func() error{owner.Activate, owner.Complete} {
					if err := op(); err != nil {
						return 1, err
					}
				}
				if failure == "install failed" {
					return 27, nil
				}
				if failure == "invalid lookup" {
					fmt.Fprintln(o.Preparation.Stdout, "/etc")
				}
				return 0, nil
			}}
			p := Builder{Store: Store{Home: home}, Config: config.Root{Dir: root}, Runtime: fake}
			if _, err := p.Prepare(t.Context(), r.Review, false); err == nil {
				t.Fatal("invalid prep published")
			}
			if called != 1 {
				t.Fatalf("expected exactly one sandbox, got %d", called)
			}
		})
	}
	for _, kind := range []string{"missing", "tampered"} {
		t.Run(kind, func(t *testing.T) {
			path := filepath.Join(root, "prep-sources", fixtureDigest)
			if kind == "missing" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			} else {
				put(t, path, strings.ReplaceAll(fixtureBytes, "1.2.3", "9.9.9"), 0600)
			}
			fake := prepFake{run: func(*plan.Plan, engine.Options) (int, error) {
				t.Fatal("unverified bytes reached sandbox")
				return 1, nil
			}}
			p := Builder{Store: Store{Home: home}, Config: config.Root{Dir: root}, Runtime: fake}
			if _, err := p.Prepare(t.Context(), r.Review, false); err == nil {
				t.Fatal("unverified input accepted")
			}
		})
	}
}

func TestOutputContainment(t *testing.T) {
	for _, kind := range []string{"regular", "setid", "fifo", "hardlink", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			p := filepath.Join(dir, "tool")
			put(t, p, "data", 0700)
			switch kind {
			case "setid":
				if err := os.Chmod(p, os.ModeSetuid|0700); err != nil {
					t.Fatal(err)
				}
			case "fifo":
				if err := unix.Mkfifo(filepath.Join(dir, "pipe"), 0600); err != nil {
					t.Fatal(err)
				}
			case "hardlink":
				if err := os.Link(p, filepath.Join(dir, "alias")); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.Symlink("/outside", filepath.Join(dir, "alias")); err != nil {
					t.Fatal(err)
				}
			}
			if err := validateOutput(dir); (err == nil) != (kind == "regular") {
				t.Fatalf("validation: %v", err)
			}
		})
	}
}
