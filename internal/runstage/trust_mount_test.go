package runstage

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/paddock/internal/plan"
	"github.com/sdougbrown/paddock/internal/resolve"
)

func TestContainerTrustMountsPreflight(t *testing.T) {
	for _, source := range []string{"workspace", "transcripts", "run state"} {
		t.Run(source, func(t *testing.T) {
			home, ws := t.TempDir(), t.TempDir()
			trust := resolve.TrustRoot(home)
			p := &plan.Plan{Workdir: ws, Env: []plan.EnvVar{{Name: "SECRET", Source: plan.SourceEnv, Ref: "SECRET"}}}
			ops := ContainerOps{
				Home: home, StateRoot: resolve.StateRoot(home),
				Lookup: func(string) (string, bool) { t.Error("read credentials before rejecting the bind"); return "", false },
				EnsureImages: func(context.Context, *plan.Plan) (string, string, string, error) {
					t.Error("resolved images before rejecting the bind")
					return "", "", "", nil
				},
			}
			switch source {
			case "workspace":
				p.Mounts = []plan.Mount{{Host: home, Guest: ws}}
			case "transcripts":
				p.Claude.PersistTranscripts = true
				tdir := resolve.RunTranscriptDir(home, p)
				if err := os.MkdirAll(filepath.Dir(tdir), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(trust, tdir); err != nil {
					t.Fatal(err)
				}
			case "run state":
				ops.StateRoot = trust
			}
			if code, err := ContainerRun(t.Context(), p, false, ops); code != 1 || err == nil || !strings.Contains(err.Error(), "overlaps reserved trust storage") {
				t.Fatalf("exit=%d: %v", code, err)
			}
			for _, path := range []string{trust, filepath.Join(ops.StateRoot, "runs")} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("preflight created %q: %v", path, err)
				}
			}
		})
	}
}
