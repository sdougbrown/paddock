package docker

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/sdougbrown/paddock/internal/imgtag"
	"github.com/sdougbrown/paddock/internal/plan"
)

// ensureImages builds the base image and each plan layer that is not already
// present, and returns the tag of the last layer. Build output goes to
// stderr. The chain order, hashing, and pruning live in imgtag; the calls
// below are the docker CLI's shape.
func (e *Engine) ensureImages(ctx context.Context, p *plan.Plan) (string, error) {
	return imgtag.EnsureChain(ctx, p, imgtag.ChainOps{
		Build:       e.build,
		ImageExists: e.imageExists,
		Prune:       e.pruneSuperseded,
		Debugf:      e.debugf,
	})
}

// pruneSuperseded removes every tag of a repository in chain that is not in
// chain. Other repositories are never touched, and a failure to list or remove
// is logged and ignored: an image still used by a running container stays.
// Retention is not coordinated across processes: a concurrent run that
// prepared an older chain of the same spec and has not started its container
// yet loses its tag, and its `docker run` fails.
func (e *Engine) pruneSuperseded(ctx context.Context, chain []string) {
	keep := make(map[string]bool, len(chain))
	repos := make(map[string]bool, len(chain))
	for _, t := range chain {
		keep[t] = true
		keep["docker.io/"+t] = true
		keep["docker.io/library/"+t] = true
		repo, _, _ := strings.Cut(t, ":")
		repos[repo] = true
	}
	out, err := e.cliOutput(ctx, "image", "ls", "--format", "{{.Repository}}:{{.Tag}}")
	if err != nil {
		e.debugf("prune images: docker image ls: %v", err)
		return
	}
	for _, name := range listImageTags(out) {
		stripped := strings.TrimPrefix(strings.TrimPrefix(name, "docker.io/"), "localhost/")
		repo, _, ok := strings.Cut(stripped, ":")
		if !ok || !repos[repo] || keep[name] || keep[stripped] {
			continue
		}
		if _, err := e.cliOutput(ctx, "image", "rm", name); err != nil {
			e.debugf("prune images: docker image rm %s: %v", name, err)
			continue
		}
		e.debugf("removed superseded image %s", name)
	}
}

// listImageTags extracts every tag from `docker image ls
// --format '{{.Repository}}:{{.Tag}}'` output: one tag per line, with
// whitespace trimmed and empty or dangling (`<none>`) lines skipped.
func listImageTags(out []byte) []string {
	var names []string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.Contains(line, "<none>") {
			continue
		}
		names = append(names, line)
	}
	return names
}

// imageExists reports whether tag is in local storage, matching the plain
// tag and the fully-qualified forms Docker prints for official and
// namespaced images.
func (e *Engine) imageExists(ctx context.Context, tag string) (bool, error) {
	out, err := e.cliOutput(ctx, "image", "ls", "--format", "{{.Repository}}:{{.Tag}}")
	if err != nil {
		return false, fmt.Errorf("docker image ls: %w", err)
	}
	for _, name := range listImageTags(out) {
		if name == tag || name == "docker.io/"+tag || name == "docker.io/library/"+tag {
			return true, nil
		}
	}
	return false, nil
}

// buildTimeout bounds one `docker build`.
const buildTimeout = 30 * time.Minute

func (e *Engine) build(ctx context.Context, tag, dockerfile, contextDir, parent string) error {
	args := []string{"build", "-f", dockerfile, "-t", tag}
	if parent != "" {
		args = append(args, "--build-arg", "PADDOCK_PARENT="+parent)
	}
	args = append(args, contextDir)
	c, cancel := context.WithTimeout(ctx, buildTimeout)
	defer cancel()
	cmd := exec.CommandContext(c, e.bin(), args...)
	cmd.Stdout = e.Stderr
	cmd.Stderr = e.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker build %s: %w", tag, err)
	}
	return nil
}
