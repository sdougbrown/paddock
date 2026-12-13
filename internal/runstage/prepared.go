package runstage

import (
	"os"
	"path/filepath"
	"slices"

	"github.com/sdougbrown/paddock/internal/plan"
	"github.com/sdougbrown/paddock/internal/resolve"
)

// PreparedMasks places empty read-only binds after the mounts they cover.
// Reserve the host mountpoint even when the real store does not yet exist.
func PreparedMasks(home string, targets []string, dirs RunDirs, rootBind bool) ([]GuestMount, error) {
	if !rootBind && len(targets) == 0 {
		return nil, nil
	}
	root, err := resolve.ReservePreparedRoot(home)
	if err != nil {
		return nil, err
	}
	if rootBind {
		targets = append(slices.Clone(targets), root)
	}
	slices.Sort(targets)
	targets = slices.Compact(targets)
	empty := filepath.Join(dirs.State, "empty-prepared")
	if err = os.Mkdir(empty, 0700); err != nil {
		return nil, err
	}
	var mounts []GuestMount
	for _, guest := range targets {
		m := plan.Mount{Host: empty, Guest: guest, ReadOnly: true}
		if err := m.Check(); err != nil {
			return nil, err
		}
		mounts = append(mounts, GuestMount{m.Host, m.Guest, m.ReadOnly})
	}
	return mounts, nil
}
