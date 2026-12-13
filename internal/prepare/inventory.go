package prepare

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
)

type Entry struct {
	Kind                    Kind
	ID, Key, Target, Status string
	Current, InUse, Unknown bool
}

// Inventory describes one catalog snapshot without reserving a missing store.
func (s Store) Inventory(ctx context.Context) ([]Entry, error) {
	if !filepath.IsAbs(s.Home) {
		return nil, errors.New("prepared storage requires an absolute home")
	}
	if _, err := os.Lstat(filepath.Join(s.path(), "catalog.json")); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	root, err := s.open()
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var entries []Entry
	err = inspect(ctx, root, func(c *catalog) error {
		used, unknown := map[string]bool{}, map[string]bool{}
		for _, l := range c.Leases {
			if l.Phase == closed {
				continue
			}
			for _, id := range l.Generations {
				used[id] = true
				if l.Watchdog != "" && !l.Absent {
					unknown[id] = true
				}
			}
		}
		for _, g := range c.Generations {
			if g.Tool != "" {
				used[g.Tool] = true
			}
		}
		for _, id := range slices.Sorted(maps.Keys(c.Generations)) {
			g := c.Generations[id]
			target := "unknown"
			if g.Facets["os"] == checksum([]byte("linux")) && g.Facets["arch"] == checksum([]byte("amd64")) {
				target = "linux/amd64"
			}
			entries = append(entries, Entry{Kind: g.Kind, ID: id, Key: g.Key, Target: target, Status: g.Status,
				Current: c.Current[g.Key] == id, InUse: used[id], Unknown: unknown[id]})
		}
		return nil
	})
	return entries, err
}
