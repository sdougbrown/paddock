package prepare

import (
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/plan"
)

const misePin = "sha256:8d48bc510b7d844fad0bc7156c0855c2a1e7230c51e498a7f6b63b021f8b57c5"
const miseBin = "/usr/local/bin/mise"

type artifact struct {
	Tool   config.LockedTool
	Digest string
}

func lockedArtifacts(tools []config.LockedTool, pin string) ([]artifact, error) {
	if pin != misePin {
		return nil, errors.New("mise binary has no verified preparation compatibility")
	}
	var out []artifact
	for _, t := range tools {
		digest := strings.TrimPrefix(t.Checksum, "sha256:")
		if !strings.HasPrefix(t.Name, "http:") || t.Bin == "" || !hexName(digest, 64) || t.URL != "file://"+plan.PrepSource+"/"+digest {
			return nil, errors.New("mise artifact requires a verified offline HTTP backend with an explicit bin; fix the lock outside Paddock")
		}
		out = append(out, artifact{t, digest})
	}
	return out, nil
}

const install = `printf '%s  %s\n' "$1" "$2" | /usr/bin/sha256sum --check --status
"$2" install --locked >&2
exec "$2" bin-paths --locked`

// Only exact locked directories are used. Discard mise's floating aliases and
// shims without following them, then validate the entire retained output.
func discardMiseAliases(dir string, artifacts []artifact) error {
	aliases := map[string]string{}
	for _, a := range artifacts {
		t := a.Tool
		aliases[filepath.Join("mise", "shims", t.Bin)] = miseBin
		base := filepath.Join("mise", "installs", "http-"+strings.TrimPrefix(t.Name, "http:"))
		aliases[filepath.Join(base, "latest")] = "./" + t.Locked
		for version := t.Locked; ; {
			i := strings.LastIndexByte(version, '.')
			if i < 0 {
				break
			}
			version = version[:i]
			aliases[filepath.Join(base, version)] = "./" + t.Locked
		}
	}
	return filepath.WalkDir(dir, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return errors.New("mise output not traversable")
		}
		if d.Type()&os.ModeSymlink == 0 {
			return nil
		}
		rel, err := filepath.Rel(dir, name)
		if err != nil {
			return errors.New("mise alias outside output")
		}
		want := aliases[rel]
		got, err := os.Readlink(name)
		if want == "" || err != nil || got != want {
			return errors.New("unexpected mise output alias")
		}
		return os.Remove(name)
	})
}

func miseArgv(g Generation) []string {
	home := plan.PrepHome
	return cleanArgv([]string{
		"MISE_OFFLINE=1", "MISE_DATA_DIR=" + path.Join(g.Guest, "mise"),
		"MISE_CONFIG_DIR=" + home + "/config", "MISE_CACHE_DIR=" + home + "/cache",
		"MISE_STATE_DIR=" + home + "/state", "MISE_TRUSTED_CONFIG_PATHS=" + plan.PrepInput,
		"MISE_CEILING_PATHS=/paddock/prep",
		"MISE_SYSTEM_CONFIG_DIR=" + home + "/system", "MISE_SYSTEM_DATA_DIR=" + home + "/system-data", "LC_ALL=C",
	}, []string{"/bin/sh", "-ec", install, "paddock-mise", strings.TrimPrefix(misePin, "sha256:"), miseBin})
}

func lockedBins(g Generation, artifacts []artifact, out string) ([]string, error) {
	want := map[string]artifact{}
	for _, a := range artifacts {
		bin := path.Join(g.Guest, "mise", "installs", "http-"+strings.TrimPrefix(a.Tool.Name, "http:"), a.Tool.Locked)
		if _, dup := want[bin]; dup {
			return nil, errors.New("ambiguous mise bin directory")
		}
		want[bin] = a
	}
	if out == "" {
		return nil, errors.New("mise returned no locked bin paths")
	}
	bins := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	for _, bin := range bins {
		a, ok := want[bin]
		if !ok {
			return nil, errors.New("mise returned an unexpected locked bin directory")
		}
		delete(want, bin)
		rel := strings.TrimPrefix(bin, g.Guest+"/")
		executable := filepath.Join(g.Host, filepath.FromSlash(rel), a.Tool.Bin)
		info, err := os.Lstat(executable)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0100 == 0 {
			return nil, errors.New("locked executable missing or not executable")
		}
		f, err := os.Open(executable)
		if err != nil {
			return nil, errors.New("locked executable unreadable")
		}
		sum, err := hashCopy(nil, f)
		f.Close()
		if err != nil || sum != a.Digest {
			return nil, errors.New("locked executable checksum mismatch")
		}
	}
	if len(want) != 0 {
		return nil, errors.New("mise lookup did not cover all locked tools")
	}
	return bins, nil
}
