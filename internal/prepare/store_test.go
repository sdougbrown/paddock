package prepare

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Simulate partial evidence from interrupted runtimes. A real watchdog
// commits both proofs together through its owner-bound Complete method.
func (l *Lease) Settle() error {
	return l.update(func(r *leaseRecord) error {
		r.Settled = true
		return nil
	})
}

func (l *Lease) ConfirmAbsent() error {
	return l.update(func(r *leaseRecord) error {
		r.Absent = true
		return nil
	})
}

func toolKey(image string) Key {
	return ToolKey(Identity{Engine: "podman", OS: "linux", Arch: "amd64", ABI: "test", Image: image, Installer: "mise"}, "none", "manifest", "lock", "artifacts")
}

func produce(text string) func(Generation, *Lease) ([]string, error) {
	return func(g Generation, l *Lease) ([]string, error) {
		if err := l.arm("watchdog-ack", "podman"); err != nil {
			return nil, err
		}
		owner := runtimeOwner{l, "watchdog-ack"}
		if err := owner.Activate(); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(g.Host, "result"), []byte(text), 0600); err != nil {
			return nil, err
		}
		return nil, owner.Complete()
	}
}

func TestStoreColdRace(t *testing.T) {
	if home := os.Getenv("PADDOCK_TEST_STORE"); home != "" {
		s := Store{Home: home}
		fmt.Println("contender")
		g, l, err := s.Ensure(context.Background(), toolKey("image"), false, "podman", func(g Generation, l *Lease) ([]string, error) {
			fmt.Println("build")
			if _, err := bufio.NewReader(os.Stdin).ReadString('\n'); err != nil {
				return nil, err
			}
			return produce("ready")(g, l)
		})
		if err != nil {
			t.Fatal(err)
		}
		if err = l.Close(); err != nil {
			t.Fatal(err)
		}
		fmt.Println(g.ID)
		return
	}
	home := t.TempDir()
	type child struct {
		cmd *exec.Cmd
		in  io.WriteCloser
		out *bufio.Scanner
	}
	start := func() child {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestStoreColdRace$")
		cmd.Env = append(os.Environ(), "PADDOCK_TEST_STORE="+home)
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		cmd.Stderr = os.Stderr
		if err = cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		return child{cmd, in, bufio.NewScanner(out)}
	}
	line := func(c child) string {
		t.Helper()
		if !c.out.Scan() {
			t.Fatal("child did not report progress", c.out.Err())
		}
		return c.out.Text()
	}
	a := start()
	if line(a) != "contender" || line(a) != "build" {
		t.Fatal("first process did not enter build")
	}
	s := Store{Home: home}
	if _, _, err := s.Acquire("podman", toolKey("image")); !errors.Is(err, ErrMiss) {
		t.Fatalf("partial allocation visible: %v", err)
	}
	b := start()
	if line(b) != "contender" {
		t.Fatal("second process did not reach acquisition")
	}
	if _, err := fmt.Fprintln(a.in, "release"); err != nil {
		t.Fatal(err)
	}
	id := line(a)
	if got := line(b); got != id {
		t.Fatalf("second process did not reuse winning generation: %q vs %q", got, id)
	}
	for _, c := range []child{a, b} {
		for c.out.Scan() {
		}
		if err := c.cmd.Wait(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRefreshAtomic(t *testing.T) {
	s := Store{Home: t.TempDir()}
	ctx := t.Context()
	key := toolKey("image")
	old, pin, err := s.Ensure(ctx, key, false, "podman", produce("old"))
	if err != nil {
		t.Fatal(err)
	}
	fail := errors.New("validation failed")
	_, _, err = s.Ensure(ctx, key, true, "podman", func(g Generation, l *Lease) ([]string, error) {
		gs, p, e := s.Acquire("podman", key)
		if e != nil {
			return nil, e
		}
		defer p.Close()
		if gs[0].ID != old.ID {
			t.Fatal("refresh displaced current before validation")
		}
		if _, e := produce("partial")(g, l); e != nil {
			return nil, e
		}
		return nil, fail
	})
	if !errors.Is(err, fail) {
		t.Fatalf("failed refresh: %v", err)
	}
	gs, p, err := s.Acquire("podman", key)
	if err != nil || gs[0].ID != old.ID {
		t.Fatalf("failed refresh displaced current: %v %v", gs, err)
	}
	if err = p.Close(); err != nil {
		t.Fatal(err)
	}
	next, p2, err := s.Ensure(ctx, key, true, "podman", produce("new"))
	if err != nil {
		t.Fatal(err)
	}
	if old.ID == next.ID || old.Guest == next.Guest {
		t.Fatal("refresh reused old path")
	}
	dep, p3, err := s.Ensure(ctx, DependencyKey(key, "checkout", "snapshot", "argv", old.ID), false, "podman", produce("deps"))
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(filepath.Dir(dep.Host)) == filepath.Dir(filepath.Dir(old.Host)) {
		t.Fatal("tools and dependencies share backing directory")
	}
	if err = pin.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(old.Host, "result"))
	if err != nil || string(got) != "old" {
		t.Fatalf("dependency lost prior tool: %q %v", got, err)
	}
	for _, l := range []*Lease{p2, p3} {
		if err = l.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = s.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	for _, g := range []Generation{old, next, dep} {
		if _, err := os.Stat(g.Host); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unused generation still available: %v", err)
		}
	}
	if _, _, err = s.Acquire("podman", key); !errors.Is(err, ErrMiss) {
		t.Fatalf("stale pointer: %v", err)
	}
}

func TestCollectAcquireRace(t *testing.T) {
	s := Store{Home: t.TempDir()}
	ctx := t.Context()
	key := toolKey("image")
	for range 12 {
		g, p, err := s.Ensure(ctx, key, false, "podman", produce("live"))
		if err != nil {
			t.Fatal(err)
		}
		if err = p.Close(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { _, err := s.Collect(ctx); done <- err }()
		_, p, err = s.Acquire("podman", key)
		if collectErr := <-done; collectErr != nil {
			t.Fatal(collectErr)
		}
		if err == nil {
			if _, err = os.Stat(filepath.Join(g.Host, "result")); err != nil {
				t.Fatal("successful acquisition lost path", err)
			}
			if err = p.Close(); err != nil {
				t.Fatal(err)
			}
		} else if !errors.Is(err, ErrMiss) {
			t.Fatal(err)
		}
	}
}

func TestUnknownLeasePreserved(t *testing.T) {
	s := Store{Home: t.TempDir()}
	ctx := t.Context()
	key := toolKey("image")
	g, p, err := s.Ensure(ctx, key, false, "podman", produce("live"))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.arm("ack", "podman"); err != nil {
		t.Fatal(err)
	}
	if err := (runtimeOwner{p, "ack"}).Activate(); err != nil {
		t.Fatal(err)
	}
	staging, err := p.Stage()
	if err != nil {
		t.Fatal(err)
	}
	if err = (runtimeOwner{p, "other"}).Complete(); err == nil {
		t.Fatal("another watchdog completed the lease")
	}
	if err = p.Close(); err == nil {
		t.Fatal("unknown lease closed")
	}
	if err = p.Settle(); err != nil {
		t.Fatal(err)
	}
	if err = p.Close(); err == nil {
		t.Fatal("client settlement alone closed runtime")
	}
	report, err := s.Collect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fmt.Sprint(report.Kept), p.Runtime()) {
		t.Fatalf("missing diagnostic: %+v", report)
	}
	for _, path := range []string{g.Host, staging} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
	if err = p.ConfirmAbsent(); err != nil {
		t.Fatal(err)
	}
	if err = p.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(staging); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("confirmed staging still exists: %v", err)
	}
}

func TestPreparedKeyFacets(t *testing.T) {
	base := Identity{Engine: "podman", OS: "linux", Arch: "amd64", ABI: "v1", Image: "image", Installer: "mise"}
	key := ToolKey(base, "none", "a", "bc", "d")
	for i := range 6 {
		v := base
		*([]*string{&v.Engine, &v.OS, &v.Arch, &v.ABI, &v.Image, &v.Installer}[i]) = "different"
		if ToolKey(v, "none", "a", "bc", "d").sum == key.sum {
			t.Fatalf("identity dimension %d omitted", i)
		}
	}
	for _, k := range []Key{ToolKey(base, "none", "ab", "c", "d"), ToolKey(base, "allowlist", "a", "bc", "d"), ToolKey(base, "none", "a", "bc", "e")} {
		if k.sum == key.sum {
			t.Fatal("tool input omitted")
		}
	}
	dep := DependencyKey(key, "scope", "snapshot", "argv", "generation")
	for _, k := range []Key{DependencyKey(key, "different", "snapshot", "argv", "generation"), DependencyKey(key, "scope", "different", "argv", "generation"), DependencyKey(key, "scope", "snapshot", "different", "generation"), DependencyKey(key, "scope", "snapshot", "argv", "different")} {
		if k.sum == dep.sum {
			t.Fatal("dependency input omitted")
		}
	}
}

func TestInterruptedPairPublisher(t *testing.T) {
	key := toolKey("image")
	if home := os.Getenv("PADDOCK_TEST_PAIR_HOME"); home != "" {
		s := Store{Home: home}
		pair := &pairedRefresh{}
		g, _, err := s.ensure(t.Context(), key, true, "podman", pair, produce("candidate"))
		if err != nil {
			t.Fatal(err)
		}
		defer pair.lock.Close()
		if _, err := s.Collect(t.Context()); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(g.Host); err != nil {
			t.Fatal("GC removed a live publisher's candidate", err)
		}
		fmt.Println(g.ID)
		if stage := os.Getenv("PADDOCK_TEST_PAIR_STAGE"); stage != "candidate" {
			dep := DependencyKey(key, "scope", "snapshot", "argv", g.ID)
			_, _, err = s.ensure(t.Context(), dep, true, "podman", pair, func(_ Generation, l *Lease) ([]string, error) {
				if stage == "setup" {
					if err := l.arm("watchdog", "podman"); err != nil {
						t.Fatal(err)
					}
				}
				fmt.Println(l.Runtime())
				os.Exit(23)
				return nil, nil
			})
			t.Fatal(err)
		}
		os.Exit(23)
	}
	for _, stage := range []string{"candidate", "unclaimed", "setup"} {
		t.Run(stage, func(t *testing.T) {
			s := Store{Home: t.TempDir()}
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestInterruptedPairPublisher$")
			cmd.Env = append(os.Environ(), "PADDOCK_TEST_PAIR_HOME="+s.Home, "PADDOCK_TEST_PAIR_STAGE="+stage)
			out, err := cmd.CombinedOutput()
			if err == nil || cmd.ProcessState.ExitCode() != 23 {
				t.Fatalf("publisher failed before interruption: %v %s", err, out)
			}
			ids := strings.Fields(string(out))
			if stage == "setup" {
				report, err := s.Collect(t.Context())
				if err != nil || len(report.Removed) != 0 {
					t.Fatalf("GC before setup teardown: %v %v", report, err)
				}
				l, err := s.OpenLease(ids[1])
				if err != nil {
					t.Fatal(err)
				}
				if err := (runtimeOwner{l, "watchdog"}).Complete(); err != nil {
					t.Fatal(err)
				}
			}
			report, err := s.Collect(t.Context())
			if err != nil || len(report.Kept) != 0 || len(report.Removed) != len(ids) {
				t.Fatalf("orphaned publisher hold: %v %v", report, err)
			}
		})
	}
}

func TestInterruptedBuildPreserved(t *testing.T) {
	if home := os.Getenv("PADDOCK_TEST_INTERRUPTED_STORE"); home != "" {
		s := Store{Home: home}
		_, _, err := s.Ensure(t.Context(), toolKey("image"), false, "podman", func(g Generation, l *Lease) ([]string, error) {
			stage, err := l.Stage()
			if err != nil {
				return nil, err
			}
			if err = l.arm("ack", "podman"); err != nil {
				return nil, err
			}
			fmt.Println(g.Host)
			fmt.Println(stage)
			fmt.Println(l.Runtime())
			_, err = io.Copy(io.Discard, os.Stdin)
			return nil, err
		})
		t.Fatal(err)
	}
	s := Store{Home: t.TempDir()}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestInterruptedBuildPreserved$")
	cmd.Env = append(os.Environ(), "PADDOCK_TEST_INTERRUPTED_STORE="+s.Home)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	scan := bufio.NewScanner(out)
	read := func() string {
		t.Helper()
		if !scan.Scan() {
			t.Fatalf("build did not reach start gate: %v", scan.Err())
		}
		return scan.Text()
	}
	output, stage, name := read(), read(), read()
	if err = cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err = cmd.Wait(); err == nil {
		t.Fatal("expected kill")
	}
	if _, _, err = s.Acquire("podman", toolKey("image")); !errors.Is(err, ErrMiss) {
		t.Fatalf("interrupted generation exposed: %v", err)
	}
	if _, _, err = s.Ensure(t.Context(), toolKey("image"), true, "podman", func(Generation, *Lease) ([]string, error) {
		t.Fatal("refresh entered an unresolved key")
		return nil, nil
	}); err == nil {
		t.Fatal("refresh accepted an unresolved key")
	}
	g, p, err := s.Ensure(t.Context(), toolKey("image"), false, "podman", produce("retry"))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if g.Host == output {
		t.Fatal("retry reused uncertain allocation")
	}
	report, err := s.Collect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fmt.Sprint(report.Kept), name) {
		t.Fatalf("unknown start did not get reported: %+v", report)
	}
	for _, path := range []string{output, stage} {
		if _, err = os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
	reopened := Store{Home: s.Home}
	orphan, err := reopened.OpenLease(name)
	if err != nil {
		t.Fatal(err)
	}
	if err = orphan.Settle(); err != nil {
		t.Fatal(err)
	}
	if _, err = reopened.Collect(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(output); err != nil {
		t.Fatalf("collection before runtime absence: %v", err)
	}
	if err = orphan.ConfirmAbsent(); err != nil {
		t.Fatal(err)
	}
	if _, err = reopened.Collect(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{output, stage} {
		if _, err = os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("recovered allocation remains: %v", err)
		}
	}
	if got, err := os.ReadFile(filepath.Join(g.Host, "result")); err != nil || string(got) != "retry" {
		t.Fatalf("pinned retry lost: %q %v", got, err)
	}
}

func TestCollectDoesNotFollowLinks(t *testing.T) {
	s := Store{Home: t.TempDir()}
	outside := t.TempDir()
	sentinel := filepath.Join(outside, "untouched")
	if err := os.WriteFile(sentinel, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	_, _, err := s.Ensure(t.Context(), toolKey("image"), false, "podman", func(g Generation, l *Lease) ([]string, error) {
		if err := os.Symlink(outside, filepath.Join(g.Host, "unexpected")); err != nil {
			return nil, err
		}
		return nil, errors.New("unsafe output")
	})
	if err == nil {
		t.Fatal("build should fail")
	}
	unknown := filepath.Join(s.path(), string(Tools), "orphan")
	if err = os.Mkdir(unknown, 0700); err != nil {
		t.Fatal(err)
	}
	report, err := s.Collect(t.Context())
	if err != nil || len(report.Removed) != 1 {
		t.Fatalf("failed staging not collected: %+v %v", report, err)
	}
	for _, path := range []string{sentinel, unknown} {
		if _, err = os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
}
