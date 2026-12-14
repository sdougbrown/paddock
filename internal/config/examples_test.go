package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPlacementExampleProfilesLoad(t *testing.T) {
	base := filepath.Join("..", "..", "examples", "placements")
	entries, err := os.ReadDir(filepath.Join(base, "profiles"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatal("no placement example profiles found")
	}
	root := Root{Dir: base}
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".toml")
		if !ok {
			continue
		}
		if _, err := root.LoadProfile(name); err != nil {
			t.Errorf("LoadProfile(%q): %v", name, err)
		}
	}
	raw, err := os.ReadFile(filepath.Join(base, "avenor-placements.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		LaunchWrappers []struct {
			ID   string   `json:"id"`
			Argv []string `json:"argv"`
		} `json:"launch_wrappers"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("avenor-placements.json: %v", err)
	}
	if len(doc.LaunchWrappers) == 0 {
		t.Fatal("avenor-placements.json has no launch_wrappers")
	}
	for _, w := range doc.LaunchWrappers {
		if w.ID == "" || len(w.Argv) == 0 {
			t.Errorf("invalid wrapper entry: %+v", w)
		}
	}
}
