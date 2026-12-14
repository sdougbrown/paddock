package remote

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/sdougbrown/paddock/internal/plan"
)

func RunExports(ctx context.Context, tr Transport, ws string, p *plan.Plan, baseSHA string) error {
	var patch, branch string
	var exports []plan.ExportSpec
	if b := p.Boxery; b != nil {
		patch, branch, exports = b.ExportPatch, b.ExportBranch, b.Exports
	} else {
		r := p.Remote
		patch, branch, exports = r.ExportPatch, r.ExportBranch, r.Exports
	}
	if dest := patch; dest != "" {
		if err := ExportPatch(ctx, tr, ws, dest); err != nil {
			return fmt.Errorf("export patch: %w", err)
		}
	}
	for _, x := range exports {
		if err := ExportPath(ctx, tr, ws, x.RemoteRel, x.LocalPath); err != nil {
			return fmt.Errorf("export %s: %w", x.RemoteRel, err)
		}
	}
	if branch != "" {
		if err := ExportBranch(ctx, tr, ws, p.Workspace, baseSHA, branch); err != nil {
			return fmt.Errorf("export branch: %w", err)
		}
	}
	return nil
}

func ExportBranch(ctx context.Context, tr Transport, remoteWS, localWS, baseSHA, branch string) error {
	if !plan.ValidBranch(branch) {
		return fmt.Errorf("invalid --export-branch name %q", branch)
	}
	if baseSHA == "" {
		return errors.New("--export-branch requires a Git workspace root with HEAD")
	}
	var count bytes.Buffer
	args := []string{remoteWS, baseSHA + "..HEAD"}
	if err := Checked(ctx, tr, Command{Script: `git -C "$1" rev-list --count "$2"`, Args: args, Stdout: &count}); err != nil {
		return err
	}
	n, err := strconv.Atoi(strings.TrimSpace(count.String()))
	if err != nil {
		return errors.New("invalid remote commit count")
	}
	if n == 0 {
		return fmt.Errorf("remote HEAD has no new commits beyond %.12s; commit changes or use --export-patch", baseSHA)
	}
	f, err := os.CreateTemp("", "paddock-*.bundle")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = Checked(ctx, tr, Command{Script: `git -C "$1" bundle create - "$2"`, Args: args, Stdout: f})
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	// A non-force fetch could still fast-forward an existing branch. Import
	// objects only, then atomically create the requested ref if absent.
	head, err := git(ctx, localWS, "bundle", "list-heads", f.Name(), "HEAD")
	if err != nil {
		return fmt.Errorf("read branch bundle: %w", err)
	}
	sha, rest, _ := strings.Cut(string(head), " ")
	if rest != "HEAD\n" || len(sha) != len(baseSHA) {
		return errors.New("invalid bundle HEAD")
	}
	if _, err := git(ctx, localWS, "fetch", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules", f.Name(), "HEAD"); err != nil {
		return fmt.Errorf("fetch bundle: %w", err)
	}
	if _, err := git(ctx, localWS, "update-ref", "--no-deref", "refs/heads/"+branch, sha, ""); err != nil {
		return fmt.Errorf("cannot create local branch %q (already exists or unavailable): %w", branch, err)
	}
	return nil
}

func ExportPatch(ctx context.Context, tr Transport, ws, dest string) error {
	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".patch-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = Checked(ctx, tr, Command{Script: `git -C "$1" diff --binary --no-ext-diff --no-textconv HEAD`, Args: []string{ws}, Stdout: f})
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), dest)
}

func ExportPath(ctx context.Context, tr Transport, ws, rel, dest string) error {
	if !plan.ValidExportPath(rel) {
		return fmt.Errorf("unsafe export path %q", rel)
	}
	rel = filepath.Clean(rel)
	if err := os.MkdirAll(dest, 0700); err != nil {
		return err
	}
	root, err := os.OpenRoot(dest)
	if err != nil {
		return err
	}
	defer root.Close()
	rd, wr := io.Pipe()
	done := make(chan error, 1)
	go func() { err := extract(rd, root, rel); rd.CloseWithError(err); done <- err }()
	err = Checked(ctx, tr, Command{Script: `tar -cf - -C "$1" -- "$2"`, Args: []string{ws, rel}, Stdout: wr})
	wr.CloseWithError(err)
	return errors.Join(err, <-done)
}

func extract(r io.Reader, root *os.Root, rel string) error {
	ar := tar.NewReader(r)
	for {
		h, err := ar.Next()
		if err == io.EOF {
			_, err = io.Copy(io.Discard, r)
			return err
		}
		if err != nil {
			return err
		}
		name := filepath.Clean(h.Name)
		if !plan.ValidExportPath(h.Name) || name != rel && !strings.HasPrefix(name, rel+"/") {
			return fmt.Errorf("unsafe export entry %q", h.Name)
		}
		if err = root.MkdirAll(filepath.Dir(name), 0700); err != nil {
			return err
		}
		switch h.Typeflag {
		case tar.TypeDir:
			err = root.MkdirAll(name, 0700)
		case tar.TypeReg:
			// Never truncate a pre-existing hard link or follow a leaf symlink.
			f, e := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600|os.FileMode(h.Mode)&0100)
			if e != nil {
				return e
			}
			_, err = io.Copy(f, ar)
			err = errors.Join(err, f.Close())
		case tar.TypeSymlink:
			if !plan.ValidExportPath(h.Linkname) {
				return fmt.Errorf("unsafe export symlink %q", name)
			}
			err = root.Symlink(h.Linkname, name)
		default:
			return fmt.Errorf("unsupported export entry %q", name)
		}
		if err != nil {
			return err
		}
	}
}
