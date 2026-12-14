package pinit

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/sdougbrown/paddock/internal/initcfg"
)

func TestWorkerSignalUID(t *testing.T) {
	for status, want := range map[string]bool{"Name: agent\nUid:\t1000 1000 1000 1000\n": true, "Uid: 0 0": false, "Uid: 1000 0": false, "Uid: 970 1000": false, "Uid: 970 970": false, "": false} {
		if workerUID(status, 1000) != want {
			t.Errorf("wrong decision for %q", status)
		}
	}
	if workerUID("Uid: 0 0", 0) {
		t.Fatal("accepted root")
	}
}

func TestWorkerID(t *testing.T) {
	for _, id := range []string{"", ".", "..", "../worker", "a/b", "/root"} {
		if validWorker(id) {
			t.Errorf("accepted %q", id)
		}
	}
	if !validWorker("paddock-123") {
		t.Fatal("rejected worker")
	}
}

func TestPrepareWorker(t *testing.T) {
	root := t.TempDir()
	for _, id := range []string{"first", "second"} {
		dir := filepath.Join(root, id)
		home := filepath.Join(dir, "home")
		overlay := filepath.Join(dir, "home-overlay")
		if err := os.MkdirAll(overlay, 0700); err != nil {
			t.Fatal(err)
		}
		cfg := &initcfg.Config{User: initcfg.User{Name: "worker", Home: home, UID: os.Getuid(), GID: os.Getgid()}, Secrets: filepath.Join(dir, "secrets.env"), HomeOverlay: true}
		if err := os.WriteFile(cfg.Secrets, []byte("TOKEN=fixture\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(overlay, "marker"), []byte(id), 0600); err != nil {
			t.Fatal(err)
		}
		env, err := prepareWorker(dir, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(env, "TOKEN=fixture") || !slices.Contains(env, "HOME="+home) {
			t.Fatal("wrong worker environment")
		}
		if _, err := os.Stat(cfg.Secrets); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("secret retained")
		}
	}
	for _, id := range []string{"first", "second"} {
		b, err := os.ReadFile(filepath.Join(root, id, "home", "marker"))
		if err != nil || string(b) != id {
			t.Fatalf("%s: %v", id, err)
		}
	}
}
