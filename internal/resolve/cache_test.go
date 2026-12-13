package resolve

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sdougbrown/paddock/internal/plan"
)

func TestLegacyPreparedSpecCache(t *testing.T) {
	r, ws, opts := projectResolver(t)
	put(t, filepath.Join(ws, "lock"), "pinned")
	opts.Phase = "setup"
	for _, ref := range []string{"prepared", "prepared/repo"} {
		opts.Spec = ref
		put(t, filepath.Join(r.Root.Dir, "projects", ref+".toml"), "[setup]\ncommand=['true']\ncache_key='lock'\ncache_dir='/var/cache/paddock/setup'\n")
		p, err := r.Resolve(opts)
		if err != nil {
			t.Fatal(err)
		}
		_, release, err := PrepareSetupCache(p.Setup)
		if err != nil {
			t.Fatal(err)
		}
		release()
	}
	if _, err := ReservePreparedRoot(r.Home); err != nil {
		t.Fatal(err)
	}
}

func TestSetupCacheHitAndMiss(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a", "b")
	s := &plan.SetupPlan{CacheHost: dir}
	hit, release, err := PrepareSetupCache(s)
	if err != nil || hit {
		t.Fatalf("new dir: hit=%v err=%v", hit, err)
	}
	release()
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		t.Fatalf("dir not created: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pkg.zip"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	hit, release, err = PrepareSetupCache(s)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if hit {
		t.Error("populated dir without a completion marker counted as a hit")
	}
	if err := CompleteSetupCache(s); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("marker written inside the mounted cache dir: %v", entries)
	}
	hit, release, err = PrepareSetupCache(s)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if !hit {
		t.Error("completed dir not counted as a hit")
	}
	if err := CompleteSetupCache(s); err != nil {
		t.Fatalf("complete after prepare: %v", err)
	}
}

func TestSetupCachePrepareClearsMarker(t *testing.T) {
	s := &plan.SetupPlan{CacheHost: filepath.Join(t.TempDir(), "c")}
	_, release, err := PrepareSetupCache(s)
	if err != nil {
		t.Fatal(err)
	}
	if err := CompleteSetupCache(s); err != nil {
		t.Fatal(err)
	}
	release()
	hit, release, err := PrepareSetupCache(s)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if !hit {
		t.Fatal("want a hit")
	}
	if _, err := os.Lstat(s.CacheHost + ".complete"); !os.IsNotExist(err) {
		t.Fatalf("marker survived prepare: %v", err)
	}
}

func TestSetupCacheMarkerDoesNotFollowSymlinks(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "victim")
	if err := os.WriteFile(target, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := &plan.SetupPlan{CacheHost: filepath.Join(root, "cache")}
	if err := os.Symlink(target, s.CacheHost+".complete"); err != nil {
		t.Fatal(err)
	}
	hit, release, err := PrepareSetupCache(s)
	defer release()
	if err != nil || hit {
		t.Fatalf("planted symlink: hit=%v err=%v", hit, err)
	}
	if err := CompleteSetupCache(s); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(target); string(b) != "keep" {
		t.Fatalf("symlink target overwritten: %q", b)
	}
	// A symlink planted after prepare is refused, not followed.
	os.Remove(s.CacheHost + ".complete")
	if err := os.Symlink(target, s.CacheHost+".complete"); err != nil {
		t.Fatal(err)
	}
	if err := CompleteSetupCache(s); err == nil {
		t.Error("marking through a symlink succeeded")
	}
	if b, _ := os.ReadFile(target); string(b) != "keep" {
		t.Fatalf("symlink target overwritten: %q", b)
	}
}

func TestCacheDirNestsRef(t *testing.T) {
	ws := t.TempDir()
	os.WriteFile(filepath.Join(ws, "yarn.lock"), []byte("a"), 0o644)
	d, err := CacheDir("/h", "Afresh/Scanner", ws, "yarn.lock")
	if err != nil || !strings.HasPrefix(d, filepath.Join("/h", ".cache", "paddock", "Afresh", "Scanner")+string(filepath.Separator)) {
		t.Fatalf("CacheDir = %q, %v", d, err)
	}
}

func TestCacheDirNeedsAbsoluteHome(t *testing.T) {
	ws := t.TempDir()
	os.WriteFile(filepath.Join(ws, "yarn.lock"), []byte("a"), 0o644)
	for _, home := range []string{"", "rel/home"} {
		if d, err := CacheDir(home, "afresh", ws, "yarn.lock"); err == nil {
			t.Errorf("home %q: CacheDir = %q, want an error", home, d)
		}
	}
}

func TestSetupCacheRejectsOverlappingMounts(t *testing.T) {
	for _, guest := range []string{"/var/cache/paddock/setup", "/var/cache/paddock/setup/sub", "/var/cache", "/"} {
		r := &Resolver{Home: t.TempDir()}
		ws := t.TempDir()
		os.WriteFile(filepath.Join(ws, "yarn.lock"), []byte("a"), 0o644)
		p := &plan.Plan{
			Spec: "a/b", Workdir: ws,
			Mounts: []plan.Mount{{Host: "/x", Guest: guest}},
			Setup:  &plan.SetupPlan{CacheKeyFile: "yarn.lock", CacheDir: "/var/cache/paddock/setup"},
		}
		if err := r.setupCache(p); err == nil || !strings.Contains(err.Error(), "overlaps") {
			t.Errorf("mount at %q: err = %v", guest, err)
		}
	}
	r := &Resolver{Home: t.TempDir()}
	ws := t.TempDir()
	os.WriteFile(filepath.Join(ws, "yarn.lock"), []byte("a"), 0o644)
	p := &plan.Plan{
		Spec: "a/b", Workdir: ws,
		Mounts: []plan.Mount{{Host: "/x", Guest: "/var/cache/paddock/setup2"}},
		Setup:  &plan.SetupPlan{CacheKeyFile: "yarn.lock", CacheDir: "/var/cache/paddock/setup"},
	}
	if err := r.setupCache(p); err != nil {
		t.Errorf("sibling path rejected: %v", err)
	}
}

func TestPrepareSetupCacheSerializes(t *testing.T) {
	s := &plan.SetupPlan{CacheHost: filepath.Join(t.TempDir(), "c")}
	_, release, err := PrepareSetupCache(s)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(s.CacheHost + ".lock"); err != nil {
		t.Fatalf("lock file beside the cache dir: %v", err)
	}
	if entries, _ := os.ReadDir(s.CacheHost); len(entries) != 0 {
		t.Fatalf("lock written inside the mounted cache dir: %v", entries)
	}
	type result struct {
		release func()
		err     error
	}
	second := make(chan result, 1)
	go func() {
		_, rel, err := PrepareSetupCache(s)
		second <- result{rel, err}
	}()
	select {
	case <-second:
		t.Fatal("second prepare returned while the first held the lock")
	case <-time.After(200 * time.Millisecond):
	}
	release()
	release()
	select {
	case r := <-second:
		if r.err != nil {
			t.Fatal(r.err)
		}
		r.release()
	case <-time.After(30 * time.Second):
		t.Fatal("second prepare still blocked after release")
	}
}

func TestPrepareSetupCacheWithoutCacheTakesNoLock(t *testing.T) {
	_, release, err := PrepareSetupCache(&plan.SetupPlan{})
	if err != nil {
		t.Fatal(err)
	}
	release()
}

func TestCompleteSetupCacheWithoutCacheWritesNothing(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := CompleteSetupCache(&plan.SetupPlan{}); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir("."); err != nil || len(entries) != 0 {
		t.Errorf("wrote %v, %v", entries, err)
	}
}

func TestSetupCacheGuards(t *testing.T) {
	r, ws := testResolver(t, "", errors.New("no remote"))
	if err := os.WriteFile(filepath.Join(ws, "yarn.lock"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	useProfile(t, r, "[workspace]\nmode = \"rw\"\n")
	r.Source = fakeSource{specs: map[string]fakeSpec{
		"nocache": op("[setup]\ncommand = [\"true\"]\n"),
		"onlydir": op("[setup]\ncommand = [\"true\"]\ncache_dir = \"/var/cache/paddock/x\"\n"),
		"onlykey": op("[setup]\ncommand = [\"true\"]\ncache_key = \"yarn.lock\"\n"),
	}}
	p, err := r.Resolve(Options{Profile: "p", Spec: "nocache", Phase: plan.PhaseSetup})
	if err != nil {
		t.Fatal(err)
	}
	if p.Setup.CacheHost != "" || len(p.Mounts) != 1 {
		t.Errorf("no cache fields: host %q, mounts %+v", p.Setup.CacheHost, p.Mounts)
	}
	for _, spec := range []string{"onlydir", "onlykey"} {
		_, err := r.Resolve(Options{Profile: "p", Spec: spec, Phase: plan.PhaseSetup})
		if err == nil || !strings.Contains(err.Error(), "must be set together") {
			t.Errorf("%s: err = %v", spec, err)
		}
	}
}

func TestCacheDirKeyFileRules(t *testing.T) {
	ws, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("s"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "real.lock"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real.lock", filepath.Join(ws, "inside.lock")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(ws, "real.lock"), filepath.Join(ws, "absolute.lock")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(ws, "outside.lock")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(ws, "dir.lock"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(ws, "fifo.lock"), 0o644); err != nil {
		t.Fatal(err)
	}

	want, err := CacheDir("/h", "a", ws, "real.lock")
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"inside.lock", "absolute.lock"} {
		if d, err := CacheDir("/h", "a", ws, key); err != nil || d != want {
			t.Errorf("%s: %q, %v; want %q", key, d, err, want)
		}
	}
	for key, wantErr := range map[string]string{
		"outside.lock": "outside the workdir",
		"dir.lock":     "not a regular file",
		"fifo.lock":    "not a regular file",
	} {
		if d, err := CacheDir("/h", "a", ws, key); err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Errorf("%s: %q, %v; want an error containing %q", key, d, err, wantErr)
		}
	}
}

func TestCacheDirKeyFileSizeLimit(t *testing.T) {
	ws := t.TempDir()
	for name, size := range map[string]int64{"max.lock": maxKeyFileSize, "over.lock": maxKeyFileSize + 1} {
		f, err := os.Create(filepath.Join(ws, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(size); err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	if _, err := CacheDir("/h", "a", ws, "max.lock"); err != nil {
		t.Errorf("file at the limit: %v", err)
	}
	if _, err := CacheDir("/h", "a", ws, "over.lock"); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("file over the limit: %v", err)
	}
}

func TestPrepareSetupCacheErrorsAfterLockingReleaseTheLock(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, s *plan.SetupPlan)
	}{
		{"cache path is a file", func(t *testing.T, s *plan.SetupPlan) {
			if err := os.WriteFile(s.CacheHost, nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{"marker is a non-empty directory", func(t *testing.T, s *plan.SetupPlan) {
			if err := os.MkdirAll(filepath.Join(completionMarker(s), "x"), 0o755); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &plan.SetupPlan{CacheHost: filepath.Join(t.TempDir(), "c")}
			tc.setup(t, s)
			hit, release, err := PrepareSetupCache(s)
			if release == nil {
				t.Fatal("release is nil")
			}
			defer release()
			if err == nil || hit {
				t.Fatalf("hit %v, err %v; want an error", hit, err)
			}
			lf, err := os.OpenFile(lockFile(s), os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer lf.Close()
			if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
				t.Errorf("lock still held after the error: %v", err)
			}
		})
	}
}

func TestSetupCacheMountFollowsMountRules(t *testing.T) {
	wd := t.TempDir()
	if err := os.WriteFile(filepath.Join(wd, "yarn.lock"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := &Resolver{Home: t.TempDir()}
	p := &plan.Plan{Spec: "s", Workdir: wd, Setup: &plan.SetupPlan{CacheDir: "/var/cache/paddock/a:b", CacheKeyFile: "yarn.lock"}}
	if err := r.setupCache(p); err == nil || !strings.Contains(err.Error(), "':'") {
		t.Errorf("cache_dir with ':': err = %v", err)
	}
}
