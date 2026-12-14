package runstage

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/sdougbrown/botfiles"

	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/initcfg"
	"github.com/sdougbrown/paddock/internal/plan"
)

// StagedHomeOverlayDir is the host path of a run's staged home overlay.
func StagedHomeOverlayDir(dirs RunDirs) string {
	return filepath.Join(dirs.State, filepath.Base(initcfg.HomeOverlayDir))
}

// StageBotfiles builds the selected trees in a private, portable home overlay.
//
// A manifest plan resolves through botfiles.toml and applies in copy mode, so
// the overlay is stateless: composed JSON is rebuilt from the manifest's
// sources and never reads the host target or a local overlay. A legacy plan
// copies shared/ and harnesses/<adapter>/ directly.
func StageBotfiles(dirs RunDirs, b *plan.BotfilesPlan) error {
	return StageBotfilesForHome(dirs, b, "")
}

// StageBotfilesForHome builds the selected trees in a private, portable home
// overlay, expanding {HOME} in manifest compose entries to guestHome when set.
func StageBotfilesForHome(dirs RunDirs, b *plan.BotfilesPlan, guestHome string) error {
	overlay := StagedHomeOverlayDir(dirs)
	if b.Manifest {
		if err := stageBotfilesManifest(overlay, b, guestHome); err != nil {
			return fmt.Errorf("botfiles: %w", err)
		}
		return nil
	}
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
	if err := copyOverlayTrees(overlay, roots); err != nil {
		return fmt.Errorf("botfiles: %w", err)
	}
	return nil
}

// stageBotfilesManifest loads the manifest again and applies the plan's
// selection to overlay. Load and Resolve are pure reads, so resolving twice
// (at plan time and here) cannot disagree.
func stageBotfilesManifest(overlay string, b *plan.BotfilesPlan, guestHome string) error {
	manifest, err := botfiles.Load(b.Source)
	if err != nil {
		return err
	}
	sel := botfiles.Select{Harnesses: b.Harnesses, Variants: b.Variants, SkillSetsOverride: b.SkillSets}
	if len(sel.Variants) == 0 && b.Variant != "" {
		sel.Variant = b.Variant
	}
	res, err := manifest.Resolve(sel)
	if err != nil {
		return err
	}
	if err := os.Mkdir(overlay, 0o700); err != nil {
		return err
	}
	_, err = res.Apply(overlay, botfiles.ModeCopy, botfiles.ApplyOptions{HomeDir: guestHome})
	return err
}

// copyOverlayTrees copies each root tree into overlay. Source trees may hold
// only directories and regular files; two roots may not write the same
// destination. Directories and executables land 0700, other files 0600.
func copyOverlayTrees(overlay string, roots []string) error {
	if err := os.Mkdir(overlay, 0o700); err != nil {
		return err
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
			return err
		}
	}
	return nil
}
