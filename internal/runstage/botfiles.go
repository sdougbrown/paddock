package runstage

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/initcfg"
	"github.com/sdougbrown/paddock/internal/plan"
)

// StagedHomeOverlayDir is the host path of a run's staged home overlay.
func StagedHomeOverlayDir(dirs RunDirs) string {
	return filepath.Join(dirs.State, filepath.Base(initcfg.HomeOverlayDir))
}

// StageBotfiles copies the selected trees into a private, portable home overlay.
func StageBotfiles(dirs RunDirs, b *plan.BotfilesPlan) error {
	roots := []string{filepath.Join(b.Source, "shared")}
	if b.Adapter != "" {
		if !config.ValidAdapter(b.Adapter) {
			return fmt.Errorf("botfiles.adapter: invalid adapter name")
		}
		harnesses := filepath.Join(b.Source, "harnesses")
		st, err := os.Lstat(harnesses)
		if err != nil {
			return fmt.Errorf("botfiles: %w", err)
		}
		if !st.IsDir() {
			return fmt.Errorf("botfiles: %s must be a directory, not a symlink or file", harnesses)
		}
		roots = append(roots, filepath.Join(harnesses, b.Adapter))
	}

	overlay := StagedHomeOverlayDir(dirs)
	if err := os.Mkdir(overlay, 0o700); err != nil {
		return fmt.Errorf("botfiles: %w", err)
	}
	for _, root := range roots {
		err := filepath.WalkDir(root, func(src string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() && !d.Type().IsRegular() {
				return fmt.Errorf("%s: portable botfiles must not contain symlinks or special files", src)
			}
			if src == root {
				if !d.IsDir() {
					return fmt.Errorf("%s must be a directory", root)
				}
				return nil
			}
			rel := src[len(root)+1:]
			dst := filepath.Join(overlay, rel)
			if st, err := os.Lstat(dst); err == nil {
				if d.IsDir() && st.IsDir() {
					return nil
				}
				return fmt.Errorf("duplicate destination %q", rel)
			} else if !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			if d.IsDir() {
				return os.Mkdir(dst, 0o700)
			}
			st, err := d.Info()
			if err != nil {
				return err
			}
			data, err := os.ReadFile(src)
			if err != nil {
				return err
			}
			return initcfg.WriteFileAtomic(dst, data, 0o600|st.Mode()&0o100)
		})
		if err != nil {
			return fmt.Errorf("botfiles: %w", err)
		}
	}
	return nil
}
