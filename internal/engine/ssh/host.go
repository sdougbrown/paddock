package ssh

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"runtime"
	"strings"
	"time"

	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/engine"
	"github.com/sdougbrown/paddock/internal/imgtag"
	"github.com/sdougbrown/paddock/internal/initcfg"
	"github.com/sdougbrown/paddock/internal/plan"
	"github.com/sdougbrown/paddock/internal/remote"
	"github.com/sdougbrown/paddock/internal/runstage"
)

type host struct {
	Engine
	tr                        remote.Transport
	runtime, arch, bin, image string
	user                      initcfg.User
}

const probe = `set -eu
case "$1" in
 auto|'') if command -v docker >/dev/null; then echo docker; elif command -v podman >/dev/null; then echo podman; else exit 1; fi;;
 docker|podman) command -v "$1" >/dev/null; echo "$1";;
 *) exit 1;;
esac
uname -m; id -u; id -g
umask 077
mkdir -p "$2"
[ ! -L "$2" ] && [ "$(stat -c %u:%a "$2")" = "$(id -u):700" ] || exit 2`

func (h *host) prepare(ctx context.Context, p *plan.Plan) error {
	r := p.Remote
	var out bytes.Buffer
	code, err := h.tr.Run(ctx, remote.Command{Script: probe, Args: []string{r.Runtime, r.WorkdirRoot}, Stdout: &out})
	if err != nil {
		return err
	}
	if code == 2 {
		return fmt.Errorf("remote.workdir_root must be private (0700) and owned by the SSH user")
	}
	if code != 0 {
		return fmt.Errorf("no available remote container runtime %q (install docker or podman)", r.Runtime)
	}
	h.user = initcfg.User{Name: "agent", Home: "/home/agent"}
	if _, err := fmt.Fscan(&out, &h.runtime, &h.arch, &h.user.UID, &h.user.GID); err != nil || (h.runtime != config.EngineDocker && h.runtime != config.EnginePodman) || h.user.UID <= 0 || h.user.GID <= 0 {
		return fmt.Errorf("invalid SSH probe; use a non-root Linux account with docker or podman")
	}
	switch h.arch {
	case "x86_64", "amd64":
		h.arch = "amd64"
	case "aarch64", "arm64":
		h.arch = "arm64"
	default:
		return fmt.Errorf("unsupported SSH host architecture %q", h.arch)
	}
	if err = h.ensureInit(ctx, r.WorkdirRoot); err != nil {
		return err
	}
	h.image, err = imgtag.EnsureChain(ctx, p, imgtag.ChainOps{Debugf: h.debugf, ImageExists: func(ctx context.Context, tag string) (bool, error) {
		code, err := h.tr.Run(ctx, command(h.runtime, "image", "inspect", tag))
		return code == 0, err
	}, Build: h.build, Prune: h.pruneSuperseded})
	return err
}

func (h *host) pruneSuperseded(ctx context.Context, chain []string) {
	keep := make(map[string]bool, len(chain)*3)
	repos := make(map[string]bool, len(chain))
	for _, t := range chain {
		keep[t] = true
		keep["docker.io/"+t] = true
		keep["docker.io/library/"+t] = true
		repo, _, _ := strings.Cut(t, ":")
		repos[repo] = true
	}
	var out bytes.Buffer
	c := command(h.runtime, "image", "ls", "--format", "{{.Repository}}:{{.Tag}}")
	c.Stdout = &out
	if code, err := h.tr.Run(ctx, c); err != nil || code != 0 {
		h.debugf("prune remote images: %s image ls failed (code=%d err=%v)", h.runtime, code, err)
		return
	}
	for _, line := range strings.Split(out.String(), "\n") {
		name := strings.TrimSpace(line)
		if name == "" || strings.Contains(name, "<none>") {
			continue
		}
		stripped := strings.TrimPrefix(strings.TrimPrefix(name, "docker.io/"), "localhost/")
		repo, _, ok := strings.Cut(stripped, ":")
		if !ok || !repos[repo] || keep[name] || keep[stripped] {
			continue
		}
		if code, err := h.tr.Run(ctx, command(h.runtime, "image", "rm", name)); err != nil || code != 0 {
			h.debugf("prune remote images: %s image rm %s failed (code=%d err=%v)", h.runtime, name, code, err)
			continue
		}
		h.debugf("removed superseded remote image %s", name)
	}
}

func command(args ...string) remote.Command { return remote.Command{Script: `exec "$@"`, Args: args} }
func (h *host) getenv(k string) string      { return engine.Env(h.Getenv, k) }

func (h *host) ensureInit(ctx context.Context, root string) error {
	file, err := runstage.LocateInitBinary(h.getenv, os.Executable)
	if err != nil {
		return err
	}
	if runtime.GOARCH != h.arch && h.getenv("PADDOCK_INIT") == "" {
		file += "-" + h.arch
	}
	f, err := os.Open(file)
	if err != nil {
		return fmt.Errorf("paddock-init: %w; build with GOOS=linux GOARCH=%s CGO_ENABLED=0 go build -o %q ./cmd/paddock", err, h.arch, file)
	}
	defer f.Close()
	hash := sha256.New()
	if _, err = io.Copy(hash, f); err != nil {
		return err
	}
	h.bin = path.Join(root, "bin", fmt.Sprintf("paddock-init-%x", hash.Sum(nil)[:16]))
	code, err := h.tr.Run(ctx, command("test", "-x", h.bin))
	if err != nil || code == 0 {
		return err
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return remote.Checked(ctx, h.tr, remote.Command{Script: `set -eu
umask 077
mkdir -p "$1"
tmp=$(mktemp "$1/.init.XXXXXXXX")
trap 'rm -f "$tmp"' EXIT
cat > "$tmp"
chmod 0755 "$tmp"
mv -f "$tmp" "$2"`, Args: []string{path.Dir(h.bin), h.bin}, Stdin: f})
}

func (h *host) build(ctx context.Context, tag, df, dir, parent string) error {
	args := []string{h.runtime, "build", "-t", tag, "-f", remote.BuildFile}
	if parent != "" {
		args = append(args, "--build-arg", "PADDOCK_PARENT="+parent)
	}
	c := command(append(args, "-")...)
	c.Stdout, c.Stderr = h.Stderr, h.Stderr
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	if err := remote.SendTree(ctx, h.tr, c, dir, df); err != nil {
		return fmt.Errorf("build %s: %w", tag, err)
	}
	return nil
}

// Never run Git or tar over a worker-controlled checkout on the SSH host.
// Even a read-only Git command can execute a program from .git/config.
type exportTransport struct {
	remote.Transport
	host *host
	ws   string
}

func (t exportTransport) Run(ctx context.Context, c remote.Command) (int, error) {
	h := t.host
	name, err := runstage.NewRunName()
	if err != nil {
		return 1, err
	}
	args := []string{h.runtime, "run", "--rm", "--name", name, "--network=none", "--cap-drop=ALL", "--security-opt=no-new-privileges"}
	if h.runtime == config.EnginePodman {
		args = append(args, "--userns=keep-id", "--security-opt", "label=disable")
	}
	args = append(args, "--user", fmt.Sprintf("%d:%d", h.user.UID, h.user.GID), "-v", runstage.Volume(t.ws, "/ws", true), "--entrypoint", "sh", h.image, "-c", c.Script, "paddock")
	c.Script = `exec "$@"`
	c.Args = append(args, c.Args...)
	code, err := t.Transport.Run(ctx, c)
	if err != nil || ctx.Err() != nil {
		err = errors.Join(err, ctx.Err(), removeContainer(t.Transport, h.runtime, name))
	}
	return code, err
}

func removeContainer(tr remote.Transport, rt, name string) error {
	if (rt != config.EngineDocker && rt != config.EnginePodman) || !strings.HasPrefix(name, "paddock-") {
		return fmt.Errorf("invalid remote container metadata")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return remote.Checked(ctx, tr, remote.Command{Script: `"$1" rm -f "$2" >/dev/null 2>&1 || { ids=$("$1" ps -aq --filter "name=^/$2$") && [ -z "$ids" ]; }`, Args: []string{rt, name}})
}
