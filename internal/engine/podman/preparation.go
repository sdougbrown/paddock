package podman

import (
	"context"
	"errors"
	"os/exec"
	"strings"

	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/engine"
)

func clientExitSettled(code int, sudo bool) bool { return !sudo || code < 128 }

// PinnedImage resolves only existing local images. Subsequent runs pass the
// immutable ID to Podman rather than looking up the tag again.
func (e Engine) PinnedImage(ctx context.Context, tag string) (engine.Image, error) {
	e.local = true
	out, err := e.cliOutput(ctx, "info", "--format", "{{.Host.Security.Rootless}} {{.Version.Version}}")
	runtime := strings.Fields(string(out))
	if err != nil || len(runtime) != 2 || runtime[0] != "false" {
		return engine.Image{}, errors.New("preparation requires a known rootful Podman runtime")
	}
	out, err = e.cliOutput(ctx, "image", "inspect", "--format", "{{.Id}} {{.Os}} {{.Architecture}}", tag)
	parts := strings.Fields(string(out))
	if err != nil || len(parts) != 3 {
		return engine.Image{}, errors.New("preparation needs an existing local operator image")
	}
	id := "sha256:" + strings.TrimPrefix(parts[0], "sha256:")
	if !config.ValidDigest(id) {
		return engine.Image{}, errors.New("invalid immutable operator image identity")
	}
	return engine.Image{ID: id, OS: parts[1], Arch: parts[2], ABI: "podman/" + runtime[1]}, nil
}

func (e *Engine) confirmAbsent(name string) error {
	_, err := e.cliOutput(context.Background(), "container", "exists", name)
	var exit *exec.ExitError
	// Podman distinguishes absence (1) from a storage or command error (125).
	if errors.As(err, &exit) && exit.ExitCode() == 1 && len(exit.Stderr) == 0 {
		return nil
	}
	return errors.New("Podman did not confirm container absence")
}
