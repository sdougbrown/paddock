package prepare

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type Entry struct {
	Kind                    Kind
	ID, Key, Target, Status string
	Current                 bool
	Retained                string
}

func (l leaseRecord) reason() string {
	switch {
	case l.Watchdog == "":
		return "pending hold"
	case l.Absent:
		return "teardown confirmed; awaiting publisher"
	default:
		return "runtime teardown unknown"
	}
}

// retention is shared by inspection and both collection passes. A refresh
// protects the previous tool and its current dependents until setup settles.
func (c *catalog) retention() map[string]string {
	reasons := map[string][]string{}
	add := func(id, reason string) {
		if id != "" {
			reasons[id] = append(reasons[id], reason)
		}
	}
	for _, l := range c.Leases {
		if l.Phase != closed {
			for _, id := range l.Generations {
				add(id, l.reason())
			}
		}
	}
	fallback := map[string]bool{}
	for id, g := range c.Generations {
		if g.Status == "building" {
			if len(reasons[id]) == 0 {
				add(id, "build not finalized")
			}
			fallback[c.Current[g.Key]] = true
			if tool := c.Generations[g.Tool]; tool.Status == "candidate" {
				fallback[c.Current[tool.Key]] = true
			}
		}
		if g.Status == "candidate" && len(reasons[id]) != 0 {
			fallback[c.Current[g.Key]] = true
		}
	}
	for id, g := range c.Generations {
		add(g.Tool, "dependency reference")
		if fallback[id] || g.Tool != "" && fallback[g.Tool] && c.Current[g.Key] == id {
			add(id, "refresh fallback")
		}
	}
	result := make(map[string]string, len(reasons))
	for id, list := range reasons {
		slices.Sort(list)
		result[id] = strings.Join(slices.Compact(list), ", ")
	}
	return result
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
		reasons := c.retention()
		for _, id := range slices.Sorted(maps.Keys(c.Generations)) {
			g := c.Generations[id]
			target := "unknown"
			if g.Facets["os"] == checksum([]byte("linux")) && g.Facets["arch"] == checksum([]byte("amd64")) {
				target = "linux/amd64"
			}
			entries = append(entries, Entry{Kind: g.Kind, ID: id, Key: g.Key, Target: target, Status: g.Status,
				Current: c.Current[g.Key] == id, Retained: reasons[id]})
		}
		return nil
	})
	return entries, err
}
