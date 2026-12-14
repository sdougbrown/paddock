package runstage

import (
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"

	"github.com/sdougbrown/paddock/internal/initcfg"
	"github.com/sdougbrown/paddock/internal/plan"
)

const InstallTools = `
export MISE_DATA_DIR="$1/data" MISE_CONFIG_DIR="$1/mise-cfg" MISE_TRUSTED_CONFIG_PATHS="$1/config"
export MISE_CACHE_DIR=/tmp/mise-cache MISE_STATE_DIR=/tmp/mise-state
build=$1
set --
if [ -f "$build/config/mise.lock" ]; then set -- --locked; fi
mise -C "$build/config" install "$@" >&2
bins=$(mise -C "$build/config" bin-paths)
printf '%s\n' "$bins" | while IFS= read -r bin; do
  case "$bin" in "$MISE_DATA_DIR"/*) printf '%s\n' "${bin#"$MISE_DATA_DIR"/}";; esac
done > "$build/bin-paths.txt"
`

func ToolBinPaths(b []byte, guest string) ([]string, error) {
	var bins []string
	for rel := range strings.SplitSeq(strings.TrimSuffix(string(b), "\n"), "\n") {
		if !filepath.IsLocal(rel) || strings.ContainsAny(rel, ":\x00") {
			return nil, errors.New("mise: empty or invalid relative bin path")
		}
		bins = append(bins, path.Join(guest, rel))
	}
	return bins, nil
}

func ToolNetwork(p *plan.Plan, t *plan.ToolsPlan) (plan.Network, error) {
	net := p.Network
	if p.Phase != plan.PhaseSetup && net.Policy != initcfg.PolicyHost {
		if t.NetworkError != nil {
			return net, fmt.Errorf("mise install: %w", t.NetworkError)
		}
		net = t.Network
	}
	if net.Policy == initcfg.PolicyNone || net.Policy == "" {
		return net, errors.New("mise install requires setup network access (policy is none)")
	}
	return net, nil
}
