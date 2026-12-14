package imgtag

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/sdougbrown/paddock/images"
	"github.com/sdougbrown/paddock/internal/plan"
)

// ChainOps carries the runtime-specific parts of building a spec chain:
// building one layer, reporting whether a tag exists, and pruning
// superseded tags of the chain's repositories.
type ChainOps struct {
	// Build builds the image tag from the Dockerfile and context, with
	// parent as its base when parent is not empty.
	Build func(ctx context.Context, tag, dockerfile, contextDir, parent string) error
	// ImageExists reports whether tag is in local storage.
	ImageExists func(ctx context.Context, tag string) (bool, error)
	// Prune removes every tag of a chain repository that is not in chain.
	Prune func(ctx context.Context, chain []string)
	// Debugf is optional; a non-nil one receives progress notes.
	Debugf func(format string, args ...any)
}

func (o ChainOps) debugf(format string, a ...any) {
	if o.Debugf != nil {
		o.Debugf(format, a...)
	}
}

// EnsureChain builds the base image and each plan layer that is not already
// present, and returns the tag of the last layer. The base tag hashes the
// base Dockerfile and the parent it builds on; each layer tag hashes its
// Dockerfile, its context tree, and the parent tag. Once the chain is built
// or reused, Prune runs with the chain.
func EnsureChain(ctx context.Context, p *plan.Plan, ops ChainOps) (string, error) {
	parent, err := ops.ensureBaseParent(ctx, p.Image)
	if err != nil {
		return "", err
	}
	tag, err := ops.ensureEmbeddedImage(ctx, "paddock/base", images.BaseDockerfile, parent)
	if err != nil {
		return "", err
	}
	chain := []string{tag}
	if p.Claude.Enabled {
		tag, err = ops.ensureEmbeddedImage(ctx, "paddock/claude", images.ClaudeDockerfile, tag)
		if err != nil {
			return "", err
		}
		chain = append(chain, tag)
	}
	for _, l := range p.Image.Layers {
		if l.Dockerfile == "" {
			continue
		}
		df, err := os.ReadFile(l.Dockerfile)
		if err != nil {
			return "", fmt.Errorf("image layer %s: %w", l.Spec, err)
		}
		dir := l.Context
		if dir == "" {
			dir = filepath.Dir(l.Dockerfile)
		}
		if dir, err = filepath.EvalSymlinks(dir); err != nil {
			return "", fmt.Errorf("image layer %s: %w", l.Spec, err)
		}
		hash, err := Hash(df, dir, tag)
		if err != nil {
			return "", fmt.Errorf("image layer %s: %w", l.Spec, err)
		}
		next := LayerTag(l.Spec, hash)
		if p.Claude.Enabled {
			// Pruning operates per repository. Keep the two variants independent.
			next = "paddock/claude/" + strings.TrimPrefix(next, "paddock/")
		}
		previous := tag
		if err := ops.ensureImage(ctx, next, func() error {
			return ops.Build(ctx, next, l.Dockerfile, dir, previous)
		}); err != nil {
			return "", err
		}
		tag = next
		chain = append(chain, tag)
	}
	if ops.Prune != nil {
		ops.Prune(ctx, chain)
	}
	return tag, nil
}

func (o ChainOps) ensureImage(ctx context.Context, tag string, build func() error) error {
	have, err := o.ImageExists(ctx, tag)
	if err != nil {
		return err
	}
	if have {
		return nil
	}
	o.debugf("building image %s", tag)
	return build()
}

// ensureBaseParent builds the project's own base image, if the plan has one,
// and returns the tag or reference the embedded paddock/base layer builds on.
// An empty result means the embedded Dockerfile's default parent.
func (o ChainOps) ensureBaseParent(ctx context.Context, img plan.ImagePlan) (string, error) {
	if img.BaseBuild == nil {
		return img.Base, nil
	}
	b := img.BaseBuild
	df, err := os.ReadFile(b.Dockerfile)
	if err != nil {
		return "", fmt.Errorf("project image: %w", err)
	}
	dir, err := filepath.EvalSymlinks(b.Context)
	if err != nil {
		return "", fmt.Errorf("project image: %w", err)
	}
	hash, err := Hash(df, dir, "")
	if err != nil {
		return "", fmt.Errorf("project image: %w", err)
	}
	tag := ProjectBaseTag(hash)
	if err := o.ensureImage(ctx, tag, func() error {
		return o.Build(ctx, tag, b.Dockerfile, dir, "")
	}); err != nil {
		return "", err
	}
	return tag, nil
}

func (o ChainOps) ensureEmbeddedImage(ctx context.Context, repo string, dockerfile []byte, parent string) (string, error) {
	hash, err := Hash(dockerfile, "", parent)
	if err != nil {
		return "", err
	}
	tag := repo + ":" + hash[:12]
	err = o.ensureImage(ctx, tag, func() error {
		return o.buildEmbedded(ctx, tag, dockerfile, parent)
	})
	return tag, err
}

func (o ChainOps) buildEmbedded(ctx context.Context, tag string, dockerfile []byte, parent string) error {
	dir, err := os.MkdirTemp("", "paddock-base-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	df := filepath.Join(dir, "Dockerfile")
	if err := os.WriteFile(df, dockerfile, 0o644); err != nil {
		return err
	}
	return o.Build(ctx, tag, df, dir, parent)
}
