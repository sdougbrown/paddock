package initcfg

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestPrepareHomeOverlay(t *testing.T) {
	root := t.TempDir()
	u := User{UID: os.Getuid(), GID: os.Getgid(), Home: "/home/agent"}
	cfg := &Config{User: u, HomeOverlay: true}
	h := NewHomeFS(root, cfg)
	owned := map[string]bool{}
	h.Chown = func(p string, uid, gid int) error {
		owned[p] = uid == u.UID && gid == u.GID
		return os.Lchown(p, uid, gid)
	}
	if err := os.MkdirAll(h.P(HomeOverlayDir+"/bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.P(HomeOverlayDir+"/bin/tool"), []byte("script"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := PrepareHome(h, cfg); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"bin", "bin/tool"} {
		p := h.P(u.Home + "/" + rel)
		st, err := os.Lstat(p)
		if err != nil || st.Mode().Perm() != 0o700 || !owned[p] {
			t.Fatalf("%s: %v, %v; owned=%v", p, st, err, owned[p])
		}
	}
	if b, err := os.ReadFile(h.P(u.Home + "/bin/tool")); err != nil || string(b) != "script" {
		t.Fatalf("tool = %q, %v", b, err)
	}
}

func TestPrepareHomeOverlayRejectsCollisions(t *testing.T) {
	for _, tc := range []struct{ rel, collision string }{
		{".claude/seed", ".claude/seed"}, {".claude.json", ".claude.json"},
		{".claude/skills/tool", ".claude/skills"}, {".claude/settings.json", ".claude/settings.json"},
	} {
		t.Run(tc.rel, func(t *testing.T) {
			u := User{UID: os.Getuid(), GID: os.Getgid(), Home: "/home/agent"}
			cfg := &Config{User: u, HomeOverlay: true,
				Claude: ClaudeHome{SeedFiles: []string{"seed"}, Skills: "/outside", ClaudeJSON: []byte(`{"seeded":true}`)},
				Mounts: []Mount{{Path: u.Home + "/.claude/settings.json"}},
			}
			h := NewHomeFS(t.TempDir(), cfg)
			for _, f := range []struct{ path, body string }{{SeedDir + "/seed", "seeded"}, {HomeOverlayDir + "/" + tc.rel, "overlay"}} {
				if err := os.MkdirAll(filepath.Dir(h.P(f.path)), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(h.P(f.path), []byte(f.body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := PrepareHome(h, cfg); err == nil || !strings.Contains(err.Error(), `collision at "`+tc.collision+`"`) {
				t.Fatalf("PrepareHome = %v, want collision at %s", err, tc.collision)
			}
			if b, err := os.ReadFile(h.P(u.Home + "/.claude/seed")); err != nil || string(b) != "seeded" {
				t.Fatalf("seed after collision = %q, %v", b, err)
			}
		})
	}
}

// TestWriteFileInPlaceKeepsInode checks the bind-mount fallback: the file's
// content and mode change, the inode does not, so a mount that pins the file
// keeps working.
func TestWriteFileInPlaceKeepsInode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hosts")
	if err := os.WriteFile(path, []byte("127.0.0.1 localhost\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeFileInPlace(path, []byte("10.0.0.1 api.example.com\n"), 0o644); err != nil {
		t.Fatalf("writeFileInPlace: %v", err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Error("writeFileInPlace replaced the inode; a bind mount would break")
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != "10.0.0.1 api.example.com\n" {
		t.Errorf("content = %q, %v", b, err)
	}
	if after.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v; want 0644", after.Mode().Perm())
	}
}

// TestWriteFileAtomicFallsBackWhenPinned pins the EBUSY glue: when rename
// fails because a bind mount pins the file, WriteFileAtomic writes in place
// — content lands, the inode survives, and a pinned mount keeps working.
func TestWriteFileAtomicFallsBackWhenPinned(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hosts")
	if err := os.WriteFile(path, []byte("127.0.0.1 localhost\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	orig := rename
	rename = func(_, _ string) error { return syscall.EBUSY }
	t.Cleanup(func() { rename = orig })
	if err := WriteFileAtomic(path, []byte("10.0.0.1 api.example.com\n"), 0o644); err != nil {
		t.Fatalf("WriteFileAtomic: %v", err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Error("the fallback replaced the inode; a pinned bind mount would break")
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != "10.0.0.1 api.example.com\n" {
		t.Errorf("content = %q, %v", b, err)
	}
}
