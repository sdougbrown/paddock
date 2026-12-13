package prepare

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/paddock/images"
	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/engine/podman"
	"github.com/sdougbrown/paddock/internal/imgtag"
	"github.com/sdougbrown/paddock/internal/plan"
	"github.com/sdougbrown/paddock/internal/resolve"
	"github.com/sdougbrown/paddock/internal/runstage"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "lease-controller":
			os.Exit(leaseTestController())
		case "lease-fake":
			os.Exit(leaseTestFake(os.Args[2:]))
		case podman.WatchdogCommand:
			if os.Getenv("LEASE_TEST_DIR") != "" {
				if os.Getenv("LEASE_TEST_FAULT") == "stuck" {
					runstage.LeasedCancelTimeout = time.Second
				}
				c := leaseTestEvent("watchdog")
				ok := leaseTestGate(c)
				c.Close()
				if !ok {
					os.Exit(2)
				}
			}
		}
	}
	if code, ok := podman.Dispatch(os.Args[1:], leaseTestClaim); ok {
		os.Exit(code)
	}
	os.Exit(m.Run())
}

func projectPodmanFixture(t *testing.T) (initBin, dockerfile, tag string, bin []byte) {
	t.Helper()
	if os.Getenv("PADDOCK_PREP_TESTS") != "1" {
		t.Skip("set PADDOCK_PREP_TESTS=1 and PADDOCK_TEST_MISE to the pinned Linux x64 binary")
	}
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Fatal("native Linux amd64 proof required")
	}
	bin, err := os.ReadFile(os.Getenv("PADDOCK_TEST_MISE"))
	if err != nil || "sha256:"+checksum(bin) != misePin {
		t.Fatal("exact vetted mise binary unavailable", err)
	}
	initBin = filepath.Join(t.TempDir(), "paddock")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", initBin, "../../cmd/paddock")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build init: %v\n%s", err, out)
	}
	layer := t.TempDir()
	dockerfile = "ARG PADDOCK_PARENT\nFROM ${PADDOCK_PARENT}\nCOPY --chmod=0755 mise /usr/local/bin/mise\nENV SECRET=ambient-image-value MISE_OFFLINE=0\nLABEL paddock-prep-fixture=" + filepath.Base(filepath.Dir(layer)) + "\n"
	df := filepath.Join(layer, "Dockerfile")
	put(t, df, dockerfile, 0600)
	put(t, filepath.Join(layer, "mise"), string(bin), 0700)
	baseHash, err := imgtag.Hash(images.BaseDockerfile, "", "")
	if err != nil {
		t.Fatal(err)
	}
	base := "paddock/base:" + baseHash[:12]
	digest, err := imgtag.Hash([]byte(dockerfile), layer, base)
	if err != nil {
		t.Fatal(err)
	}
	tag = imgtag.LayerTag("fixture", digest)
	if out, err := fixturePodman("build", "--pull=never", "--network=none", "--build-arg", "PADDOCK_PARENT=localhost/"+base, "-t", tag, "-f", df, layer).CombinedOutput(); err != nil {
		t.Fatalf("local image build: %v\n%s", err, out)
	}
	t.Cleanup(func() {
		if out, err := fixturePodman("rmi", "--no-prune", tag).CombinedOutput(); err != nil {
			t.Errorf("remove fixture image: %v %s", err, out)
		}
	})
	return initBin, dockerfile, tag, bin
}

func fixturePodman(args ...string) *exec.Cmd {
	return exec.Command("podman", append([]string{"--remote=false"}, args...)...)
}

func TestProjectProvisionPodman(t *testing.T) {
	initBin, dockerfile, tag, bin := projectPodmanFixture(t)
	for _, name := range []string{"mise.toml", ".mise.toml"} {
		t.Run(name, func(t *testing.T) {
			root, home, ws := t.TempDir(), t.TempDir(), t.TempDir()
			if err := os.Mkdir(filepath.Join(root, "layer"), 0700); err != nil {
				t.Fatal(err)
			}
			put(t, filepath.Join(root, "layer", "Dockerfile"), dockerfile, 0600)
			put(t, filepath.Join(root, "layer", "mise"), string(bin), 0700)
			companion := filepath.Join(t.TempDir(), "sentinel")
			put(t, companion, "untouched", 0600)
			preconf, override := filepath.Join(root, "ambient.conf"), filepath.Join(root, "override.conf")
			put(t, preconf, fmt.Sprintf("[containers]\nvolumes=[%q,{append=true}]\n", companion+":/configured-sentinel:ro"), 0600)
			put(t, override, fmt.Sprintf("[containers]\nvolumes=[%q]\n", companion+":/override-sentinel:ro"), 0600)
			t.Setenv("CONTAINERS_CONF", preconf)
			t.Setenv("CONTAINERS_CONF_OVERRIDE", override)
			if out, err := fixturePodman("--default-mounts-file=/dev/null", "run", "--rm", "--pull=never", "--network=none", "--security-opt", "label=disable", tag,
				"/bin/sh", "-ec", `test -f /configured-sentinel && test -f /override-sentinel`).CombinedOutput(); err != nil {
				t.Fatalf("ambient config control: %v\n%s", err, out)
			}
			setup := fmt.Sprintf(`test -z "${SECRET+x}" && test ! -e %q && test ! -e %q &&
test ! -e /configured-sentinel && test ! -e /override-sentinel &&
! touch /paddock/prep/input/mutated && ! touch /paddock/prep/source/mutated &&
! touch "$(dirname "$(command -v fixture)")/mutated" &&
test "$(ls /sys/class/net)" = lo && test -z "$(cat)" &&
awk '$5=="/run/secrets" {unsafe=1} END {exit unsafe}' /proc/self/mountinfo &&
fixture > "$PADDOCK_OUTPUT/result" &&
printf '#!%%s\n' "$(command -v fixture)" > "$PADDOCK_OUTPUT/stable" && chmod 700 "$PADDOCK_OUTPUT/stable"`, ws, companion)
			cfg := fmt.Sprintf("[setup]\ninputs=[]\ncommand=['/bin/sh','-ec', '''%s''']\n", setup)
			m := manifest
			if name == ".mise.toml" {
				m = strings.Split(manifest, "checksum")[0]
			}
			r := fixtureReview(t, root, ws, home, name, m, cfg, workerProfile(companion), "dockerfile='layer/Dockerfile'\n")
			checkWorkerProfile(t, r, companion)
			e := &podman.Engine{Home: home, Getenv: func(k string) string {
				switch k {
				case "PADDOCK_INIT":
					return initBin
				case "SECRET":
					return "operator-secret"
				case "TERM":
					return "fixture-term"
				}
				return ""
			}}
			b := Builder{Store: Store{Home: home}, Config: config.Root{Dir: root}, Runtime: e}
			if err := os.Remove(filepath.Join(ws, name)); err != nil {
				t.Fatal(err)
			}
			p, err := b.Prepare(t.Context(), r.Review, false)
			if err != nil {
				_ = filepath.WalkDir(filepath.Join(b.Store.path(), "staging"), func(path string, d os.DirEntry, err error) error {
					if err == nil && !d.IsDir() && strings.HasSuffix(path, ".log") {
						body, _ := os.ReadFile(path)
						t.Logf("%s: %s", path, body)
					}
					return nil
				})
				_ = filepath.WalkDir(filepath.Join(b.Store.path(), "tools"), func(path string, d os.DirEntry, err error) error {
					if err == nil && d.Type()&os.ModeSymlink != 0 {
						target, _ := os.Readlink(path)
						t.Logf("symlink %s -> %s", path, target)
					}
					return nil
				})
				t.Fatal(err)
			}
			first := p
			if got, err := os.ReadFile(filepath.Join(p.Dependencies.Host, "result")); err != nil || string(got) != "fixture-1.2.3\n" {
				t.Fatalf("setup did not execute locked tool: %q %v", got, err)
			}
			if err = p.Close(); err != nil {
				t.Fatal(err)
			}
			if err = os.RemoveAll(filepath.Join(root, "prep-sources")); err != nil {
				t.Fatal(err)
			}
			if err = os.RemoveAll(filepath.Join(b.Store.path(), "staging")); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			put(t, filepath.Join(ws, "stdin"), "worker stdin\n", 0600)
			stdin, err := os.Open(filepath.Join(ws, "stdin"))
			if err != nil {
				t.Fatal(err)
			}
			defer stdin.Close()
			e.Stdin, e.Stdout, e.Stderr = stdin, &stdout, &stderr
			r.Network = plan.Network{Policy: "none"}
			r.Claude.PersistTranscripts = true
			r.Env = append(r.Env, plan.EnvVar{Name: "PATH", Source: plan.SourceLiteral, Value: "/usr/bin:/bin:/profile-path"})
			r.Argv = []string{"/bin/sh", "-ec", `
IFS= read -r payload
[ "$SECRET" = operator-secret ]
[ "${TERM:-}" = fixture-term ]
[ "${PATH}" = "$1:/usr/bin:/bin:/profile-path" ]
[ "$PADDOCK_DEPENDENCIES" = "$2" ]
[ "$(command -v fixture)" = "$1/fixture" ]
[ ! -e /run/paddock-secrets/secrets.env ]
[ ! -e /configured-sentinel ] && [ ! -e /override-sentinel ]
if touch "$1/forbidden" 2>/dev/null || touch "$2/forbidden" 2>/dev/null; then exit 96; fi
printf '%s' transcript > "$3/worker-proof"
printf '%s:%s\n' "$payload" "$("$PADDOCK_DEPENDENCIES/stable")"
printf 'worker stderr\n' >&2
exit 37`, "prepared-worker", first.Tools.Bins[0], first.Dependencies.Guest, resolve.TranscriptDir(home, r.Workdir)}
			code, err := b.Run(t.Context(), r)
			if err != nil || code != 37 || stdout.String() != "worker stdin:fixture-1.2.3\n" || stderr.String() != "worker stderr\n" {
				t.Fatalf("prepared worker: code %d err %v stdout %q stderr %q", code, err, stdout.String(), stderr.String())
			}
			if body, err := os.ReadFile(filepath.Join(resolve.TranscriptDir(home, r.Workdir), "worker-proof")); err != nil || string(body) != "transcript" {
				t.Fatalf("worker transcript: %q %v", body, err)
			}
			if name == "mise.toml" {
				t.Run("interactive_resize", func(t *testing.T) { testPreparedWorkerResize(t, b, e, r) })
			}
		})
	}
}
