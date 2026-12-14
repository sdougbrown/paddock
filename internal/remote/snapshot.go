package remote

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type SnapshotInfo struct {
	Git                                     bool
	HeadSHA, PatchSHA, UntrackedSHA, Digest string
}
type Snapshot struct {
	Info    SnapshotInfo
	payload *snapshotPayload
}
type snapshotPayload struct {
	files []string
	patch []byte
}

func git(ctx context.Context, ws string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks", "-C", ws}, args...)...)
	return cmd.Output()
}
func ComputeSnapshot(ws string) (*Snapshot, error) {
	s, p, err := snapshot(context.Background(), ws)
	if err != nil {
		return nil, err
	}
	return &Snapshot{Info: s, payload: p}, nil
}
func snapshot(ctx context.Context, ws string) (s SnapshotInfo, p *snapshotPayload, err error) {
	ws, err = filepath.Abs(ws)
	if err != nil {
		return
	}
	ws, err = filepath.EvalSymlinks(ws)
	if err != nil {
		return
	}
	p = &snapshotPayload{}
	root, _ := git(ctx, ws, "rev-parse", "--show-toplevel")
	top, _ := filepath.EvalSymlinks(strings.TrimSuffix(string(root), "\n"))
	if top == ws {
		if head, e := git(ctx, ws, "rev-parse", "--verify", "HEAD"); e == nil {
			s.Git = true
			s.HeadSHA = strings.TrimSpace(string(head))
		}
	}
	if s.Git {
		p.patch, err = git(ctx, ws, "diff", "--binary", "--no-ext-diff", "--no-textconv", "HEAD")
		if err != nil {
			return
		}
		var names []byte
		names, err = git(ctx, ws, "ls-files", "--others", "--exclude-standard", "-z")
		if err != nil {
			return
		}
		if len(names) > 0 {
			p.files = strings.Split(strings.TrimSuffix(string(names), "\x00"), "\x00")
			slices.Sort(p.files)
		}
	} else {
		p.files, err = treeFiles(ws)
		if err != nil {
			return
		}
	}
	h := sha256.New()
	if err = pack(ctx, h, ws, p.files); err != nil {
		return
	}
	s.PatchSHA = fmt.Sprintf("%x", sha256.Sum256(p.patch))
	s.UntrackedSHA = fmt.Sprintf("%x", h.Sum(nil))
	s.Digest = fmt.Sprintf("%x", sha256.Sum256([]byte(s.HeadSHA+s.PatchSHA+s.UntrackedSHA)))
	return
}
func treeFiles(dir string) ([]string, error) {
	var names []string
	err := fs.WalkDir(os.DirFS(dir), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name != "." && (entry.IsDir() || entry.Type().IsRegular() || entry.Type()&fs.ModeSymlink != 0) {
			names = append(names, name)
		}
		return nil
	})
	return names, err
}

// Normalize metadata so touching a file alone doesn't invalidate a lease.
func pack(ctx context.Context, w io.Writer, dir string, names []string) error {
	return packTree(ctx, tar.NewWriter(w), dir, names)
}

func packTree(ctx context.Context, tw *tar.Writer, dir string, names []string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := root.Lstat(name)
		if err != nil {
			return err
		}
		link := ""
		if info.Mode()&fs.ModeSymlink != 0 {
			link, err = root.Readlink(name)
			if err != nil {
				return err
			}
		}
		hdr, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		hdr.Name = name
		hdr.ModTime = time.Time{}
		hdr.AccessTime = time.Time{}
		hdr.ChangeTime = time.Time{}
		hdr.Uid, hdr.Gid = 0, 0
		hdr.Uname, hdr.Gname = "", ""
		if err = tw.WriteHeader(hdr); err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			f, err := root.Open(name)
			if err != nil {
				return err
			}
			_, err = io.Copy(tw, f)
			f.Close()
			if err != nil {
				return err
			}
		}
	}
	return tw.Close()
}
func sendTarHashed(ctx context.Context, tr Transport, c Command, dir string, names []string) (string, error) {
	h := sha256.New()
	err := stream(ctx, tr, c, func(w io.Writer) error { return pack(ctx, io.MultiWriter(w, h), dir, names) })
	return fmt.Sprintf("%x", h.Sum(nil)), err
}

// SendTree streams a staging directory or an image context. A spec's
// Dockerfile may live outside the context, so include it under a private name.
func SendTree(ctx context.Context, tr Transport, c Command, dir, dockerfile string) error {
	names, err := treeFiles(dir)
	if err != nil {
		return err
	}
	return stream(ctx, tr, c, func(w io.Writer) error {
		tw := tar.NewWriter(w)
		if dockerfile != "" {
			if slices.Contains(names, BuildFile) {
				return fmt.Errorf("image context contains reserved %s", BuildFile)
			}
			df, err := os.ReadFile(dockerfile)
			if err != nil {
				return err
			}
			if err := tw.WriteHeader(&tar.Header{Name: BuildFile, Size: int64(len(df)), Mode: 0644}); err != nil {
				return err
			}
			if _, err := tw.Write(df); err != nil {
				return err
			}
		}
		return packTree(ctx, tw, dir, names)
	})
}

const BuildFile = ".paddock.Dockerfile"

func stream(ctx context.Context, tr Transport, c Command, write func(io.Writer) error) error {
	rd, wr := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := write(wr)
		wr.CloseWithError(err)
		done <- err
	}()
	c.Stdin = rd
	err := Checked(ctx, tr, c)
	rd.Close()
	return errors.Join(err, <-done)
}

const checkout = `set -eu
umask 077
mkdir -p "$(dirname "$1")"
mkdir "$1"
cd "$1"
if [ -n "$2" ]; then
 mkdir _sync
 tar -xf - -C _sync
 git clone --quiet _sync/repo.bundle ws
 git -C ws checkout --quiet --detach "$2"
 if [ -s _sync/worktree.patch ]; then git -C ws apply --allow-empty < _sync/worktree.patch; fi
 if [ -f _sync/untracked.tar ]; then tar -xf _sync/untracked.tar -C ws; fi
 rm -rf _sync
else
 mkdir ws
 tar -xf - -C ws
fi
if [ "$3" = false ]; then chmod -R a-w ws; fi`

func sendTar(ctx context.Context, tr Transport, c Command, dir string, names []string) error {
	_, err := sendTarHashed(ctx, tr, c, dir, names)
	return err
}

func SyncCheckout(ctx context.Context, tr Transport, ws, base string, writable bool) (SnapshotInfo, error) {
	s, p, err := snapshot(ctx, ws)
	if err != nil {
		return s, err
	}
	err = SyncSnapshot(ctx, tr, ws, base, writable, &Snapshot{Info: s, payload: p})
	return s, err
}

// SyncSnapshot streams a precomputed workspace snapshot to base without
// recomputing git diff or rescanning untracked files, while still detecting
// concurrent workspace edits during packing.
func SyncSnapshot(ctx context.Context, tr Transport, ws, base string, writable bool, snap *Snapshot) error {
	if snap == nil || snap.payload == nil {
		return errors.New("nil workspace snapshot")
	}
	s, p := snap.Info, snap.payload
	dir, names := ws, p.files
	if s.Git {
		var err error
		dir, err = os.MkdirTemp("", "paddock-sync-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		if head, err := git(ctx, ws, "rev-parse", "--verify", "HEAD"); err != nil {
			return fmt.Errorf("git HEAD: %w", err)
		} else if strings.TrimSpace(string(head)) != s.HeadSHA {
			return errors.New("workspace changed during sync")
		}
		if _, err = git(ctx, ws, "bundle", "create", filepath.Join(dir, "repo.bundle"), "HEAD"); err != nil {
			return fmt.Errorf("git bundle: %w", err)
		}
		names = []string{"repo.bundle"}
		if len(p.patch) > 0 {
			if err = os.WriteFile(filepath.Join(dir, "worktree.patch"), p.patch, 0600); err != nil {
				return err
			}
			names = append(names, "worktree.patch")
		}
		if len(p.files) > 0 {
			f, err := os.Create(filepath.Join(dir, "untracked.tar"))
			if err != nil {
				return err
			}
			h := sha256.New()
			err = pack(ctx, io.MultiWriter(f, h), ws, p.files)
			if err = errors.Join(err, f.Close()); err != nil {
				return err
			}
			if fmt.Sprintf("%x", h.Sum(nil)) != s.UntrackedSHA {
				return errors.New("workspace changed during sync")
			}
			names = append(names, "untracked.tar")
		}
		return sendTar(ctx, tr, Command{Script: checkout, Args: []string{base, s.HeadSHA, fmt.Sprint(writable)}}, dir, names)
	}
	sum, err := sendTarHashed(ctx, tr, Command{Script: checkout, Args: []string{base, "", fmt.Sprint(writable)}}, dir, names)
	if err != nil {
		return err
	}
	if sum != s.UntrackedSHA {
		return errors.New("workspace changed during sync")
	}
	return nil
}
