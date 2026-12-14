package remote

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/sdougbrown/paddock/internal/plan"
)

func RunExports(ctx context.Context, tr Transport, ws, patch string, exports []plan.ExportSpec) error {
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
	err = checked(ctx, tr, Command{Script: `git -C "$1" diff --binary --no-ext-diff --no-textconv HEAD`, Args: []string{ws}, Stdout: f})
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
	err = checked(ctx, tr, Command{Script: `tar -cf - -C "$1" -- "$2"`, Args: []string{ws, rel}, Stdout: wr})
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
