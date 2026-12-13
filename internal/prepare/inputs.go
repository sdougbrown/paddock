package prepare

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/resolve"
	"golang.org/x/sys/unix"
)

const maxSourceBytes = 256 << 20

func stageSources(cfg config.Root, dst string, artifacts []artifact) error {
	root, err := os.OpenRoot(cfg.Dir)
	if err != nil {
		return errors.New("prep-sources: operator config root unavailable")
	}
	defer root.Close()
	dir, err := root.OpenFile("prep-sources", os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return errors.New("prep-sources: expected an operator source directory")
	}
	defer dir.Close()
	var st unix.Stat_t
	if err := unix.Fstat(int(dir.Fd()), &st); err != nil || st.Uid != uint32(os.Geteuid()) || st.Mode&07022 != 0 {
		return errors.New("prep-sources: unsafe source directory ownership or mode")
	}
	if err := os.Mkdir(dst, 0700); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, a := range artifacts {
		if seen[a.Digest] {
			continue
		}
		seen[a.Digest] = true
		if !hexName(a.Digest, 64) {
			return errors.New("prep-sources: invalid digest")
		}
		fd, err := unix.Openat(int(dir.Fd()), a.Digest, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if err != nil {
			return errors.New("prep-sources: locked artifact missing or unsafe")
		}
		f := os.NewFile(uintptr(fd), a.Digest)
		err = copySource(f, filepath.Join(dst, a.Digest), a.Digest)
		f.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func copySource(src *os.File, dest, digest string) error {
	var st unix.Stat_t
	if err := unix.Fstat(int(src.Fd()), &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&07022 != 0 || st.Uid != uint32(os.Geteuid()) || st.Nlink != 1 || st.Size > maxSourceBytes {
		return errors.New("prep-sources: unsafe artifact type, size, ownership or mode")
	}
	f, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0400)
	if err != nil {
		return err
	}
	sum, err := hashCopy(f, src)
	err = errors.Join(err, f.Close())
	if err != nil || sum != digest {
		return errors.New("prep-sources: locked artifact checksum mismatch")
	}
	return nil
}

func hashCopy(dst io.Writer, src io.Reader) (string, error) {
	h := sha256.New()
	if dst == nil {
		dst = io.Discard
	}
	n, err := io.Copy(io.MultiWriter(h, dst), io.LimitReader(src, maxSourceBytes+1))
	if n > maxSourceBytes {
		return "", errors.New("artifact exceeds size limit")
	}
	return hex.EncodeToString(h.Sum(nil)), err
}

func stageInputs(dir string, files []resolve.PreparationFile) error {
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, f := range files {
		if !fs.ValidPath(f.Path) || f.Path == "." {
			return errors.New("invalid captured input path")
		}
		if f.Mode.IsDir() {
			err = root.MkdirAll(f.Path, 0700)
		} else {
			if err = root.MkdirAll(filepath.Dir(f.Path), 0700); err == nil {
				err = root.WriteFile(f.Path, f.Data, f.Mode.Perm())
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}
