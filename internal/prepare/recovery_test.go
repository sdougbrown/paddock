package prepare

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestOutputFlushBeforeRefresh(t *testing.T) {
	ctx := t.Context()
	s := Store{Home: t.TempDir()}
	key := toolKey("image")
	old, use, err := s.Ensure(ctx, key, false, "podman", produce("old"))
	if err != nil {
		t.Fatal(err)
	}
	if err = use.Close(); err != nil {
		t.Fatal(err)
	}
	var order []string
	fault := errors.New("flush failed")
	s.syncOutput = func(f *os.File) error {
		order = append(order, filepath.Base(f.Name()))
		current, lease, err := s.Acquire("podman", key)
		if err != nil || current[0].ID != old.ID {
			t.Fatalf("prior current unavailable during flush: %v %v", current, err)
		}
		if err = lease.Close(); err != nil {
			t.Fatal(err)
		}
		if filepath.Base(f.Name()) == "output" {
			return fault
		}
		return f.Sync()
	}
	_, _, err = s.Ensure(ctx, key, true, "podman", func(g Generation, l *Lease) ([]string, error) {
		if err := os.Mkdir(filepath.Join(g.Host, "nested"), 0700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(g.Host, "nested", "artifact"), []byte("new"), 0600); err != nil {
			return nil, err
		}
		return produce("new")(g, l)
	})
	if !errors.Is(err, fault) {
		t.Fatalf("durability failure did not reject refresh: %v", err)
	}
	if !reflect.DeepEqual(order, []string{"artifact", "nested", "result", "output"}) && !reflect.DeepEqual(order, []string{"result", "artifact", "nested", "output"}) {
		t.Fatalf("flush was not bottom-up: %v", order)
	}
	current, lease, err := s.Acquire("podman", key)
	if err != nil || current[0].ID != old.ID {
		t.Fatalf("failed refresh changed current: %v %v", current, err)
	}
	if err = lease.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestCollectionDuringPublication(t *testing.T) {
	s := Store{Home: t.TempDir()}
	g, pin, err := s.Ensure(t.Context(), toolKey("live"), false, "podman", func(g Generation, l *Lease) ([]string, error) {
		if _, err := produce("ready")(g, l); err != nil {
			return nil, err
		}
		// The guest has exited, but the publisher still owns the build lock.
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		_, err := s.Collect(ctx)
		return nil, err
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	if b, err := os.ReadFile(filepath.Join(g.Host, "result")); err != nil || string(b) != "ready" {
		t.Fatalf("live output lost: %q %v", b, err)
	}
}

func TestRecoverFailedBuildAfterLateProofs(t *testing.T) {
	s := Store{Home: t.TempDir()}
	ctx := t.Context()
	key := toolKey("image")
	old, use, err := s.Ensure(ctx, key, false, "podman", produce("old"))
	if err != nil {
		t.Fatal(err)
	}
	if err := use.Close(); err != nil {
		t.Fatal(err)
	}
	var orphan *Lease
	var interrupted Generation
	_, _, err = s.Ensure(ctx, key, true, "podman", func(g Generation, l *Lease) ([]string, error) {
		orphan, interrupted = l, g
		if _, err := l.Stage(); err != nil {
			return nil, err
		}
		if err := l.arm("start-gate", "podman"); err != nil {
			return nil, err
		}
		if err := (runtimeOwner{l, "start-gate"}).Activate(); err != nil {
			return nil, err
		}
		return nil, errors.New("interrupted")
	})
	if err == nil {
		t.Fatal("uncertain refresh succeeded")
	}
	if _, err := s.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	_, hold, err := s.Acquire("podman", key)
	if err != nil {
		t.Fatalf("collection lost the fallback during unresolved refresh: %v", err)
	}
	defer hold.Close()
	if err = orphan.Settle(); err != nil {
		t.Fatal(err)
	}
	if err = orphan.ConfirmAbsent(); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(interrupted.Host); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("recovered allocation not collected: %v", err)
	}
	got, l, err := s.Acquire("podman", key)
	if err != nil || got[0].ID != old.ID {
		t.Fatalf("recovery changed current: %v %v", got, err)
	}
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestCatalogVisibleCommitRetainsOwnership(t *testing.T) {
	ctx := t.Context()
	s := Store{Home: t.TempDir()}
	key := toolKey("image")
	old, l, err := s.Ensure(ctx, key, false, "podman", produce("old"))
	if err != nil {
		t.Fatal(err)
	}
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}
	fault := errors.New("directory sync failed after rename")
	fail := true
	s.afterRename = func(root *os.Root) error {
		if fail {
			return fault
		}
		return syncDir(root, ".")
	}
	gs, pin, err := s.Acquire("podman", key)
	if !errors.Is(err, ErrCommitUncertain) || !errors.Is(err, fault) || pin == nil || gs[0].ID != old.ID {
		t.Fatalf("visible acquisition lost ownership: %v %v %v", gs, pin, err)
	}
	fail = false
	if _, err = s.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(old.Host); err != nil {
		t.Fatal("visible acquisition was not protected", err)
	}
	if err = pin.Close(); err != nil {
		t.Fatal(err)
	}
	ans, lease, err := s.Ensure(ctx, key, true, "podman", func(g Generation, l *Lease) ([]string, error) {
		bins, err := produce("new")(g, l)
		fail = true
		return bins, err
	})
	if !errors.Is(err, ErrCommitUncertain) || lease == nil || ans.ID == old.ID {
		t.Fatalf("visible publication lost ownership: %v %v %v", ans, lease, err)
	}
	// Even a visible-but-uncertain release can be retried idempotently.
	if err = lease.Close(); !errors.Is(err, ErrCommitUncertain) {
		t.Fatalf("expected release sync fault: %v", err)
	}
	if err = lease.Close(); err != nil {
		t.Fatal(err)
	}
	fail = false
	got, again, err := s.Acquire("podman", key)
	if err != nil || got[0].ID != ans.ID {
		t.Fatalf("post-rename failure was treated as rollback: %v %v", got, err)
	}
	if err = again.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestRuntimeClaimAfterUncertainCommit(t *testing.T) {
	for _, tc := range []struct {
		name              string
		blockConfirmation bool
	}{
		{name: "reconfirm before allowing activation"},
		{name: "retain pins if confirmation fails", blockConfirmation: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := Store{Home: t.TempDir()}
			g, pin, err := s.Ensure(t.Context(), toolKey("image"), false, "podman", produce("ready"))
			if err != nil {
				t.Fatal(err)
			}
			stage, err := pin.Stage()
			if err != nil {
				t.Fatal(err)
			}
			fault := errors.New("directory sync failed after claim rename")
			const metadata = "locks/metadata"
			claim := *pin
			claim.store.afterRename = func(root *os.Root) error {
				if tc.blockConfirmation {
					// Make the metadata lock fail its private-file check until the claim returns.
					if err := root.Chmod(metadata, 0644); err != nil {
						t.Fatal(err)
					}
				}
				return fault
			}
			const watchdog = "watchdog"
			err = claim.arm(watchdog, "podman")
			if tc.blockConfirmation {
				if !errors.Is(err, ErrCommitUncertain) || !errors.Is(err, fault) {
					t.Fatalf("unconfirmed claim must not be acknowledged: %v", err)
				}
				if err := os.Chmod(filepath.Join(s.path(), metadata), 0600); err != nil {
					t.Fatal(err)
				}
				if err := pin.Abort(); err != nil {
					t.Fatal(err)
				}
			} else {
				if err != nil {
					t.Fatalf("claim with a recoverable sync error was not acknowledged: %v", err)
				}
				owner := runtimeOwner{pin, watchdog}
				if err := owner.Activate(); err != nil {
					t.Fatal(err)
				}
				if err := owner.Complete(); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.Collect(t.Context()); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{g.Host, stage} {
				_, err := os.Stat(path)
				if tc.blockConfirmation && err != nil || !tc.blockConfirmation && !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("after GC, stat %s: %v (want retained: %t)", path, err, tc.blockConfirmation)
				}
			}
		})
	}
}
