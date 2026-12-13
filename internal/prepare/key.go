// Package prepare owns native prepared generations and their leases.
package prepare

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	"github.com/sdougbrown/paddock/internal/plan"
)

type Kind string

const (
	Tools         Kind = "tools"
	Dependencies  Kind = "dependencies"
	layoutVersion      = 1
	preparedRoot       = plan.PreparedRoot + "/"
)

// Identity describes the effective guest, never the invoking host.
type Identity struct{ Engine, OS, Arch, ABI, Image, Installer string }

type Key struct {
	kind   Kind
	sum    string
	facets map[string]string
	tool   string
}

func ToolKey(id Identity, policy, manifest, lock, artifacts string) Key {
	return makeKey(Tools, "", map[string]string{
		"engine": id.Engine, "os": id.OS, "arch": id.Arch, "abi": id.ABI, "image": id.Image, "installer": id.Installer,
		"prep policy": policy, "manifest": manifest, "lock": lock, "artifacts": artifacts,
	})
}

func DependencyKey(base Key, scope, snapshot, argv, tool string) Key {
	facets := maps.Clone(base.facets)
	for name, value := range map[string]string{"project scope": scope, "snapshot": snapshot, "argv": argv, "tool generation": tool} {
		facets[name] = checksum([]byte(value))
	}
	return keyFromFacets(Dependencies, tool, facets)
}

func makeKey(kind Kind, tool string, inputs map[string]string) Key {
	for name, value := range inputs {
		inputs[name] = checksum([]byte(value))
	}
	return keyFromFacets(kind, tool, inputs)
}

func keyFromFacets(kind Kind, tool string, facets map[string]string) Key {
	// JSON object keys are sorted; encoding the version and kind separately
	// keeps keys disjoint across layouts and stores.
	b, _ := json.Marshal([]any{"paddock/prepared", layoutVersion, kind, facets})
	return Key{kind, checksum(b), facets, tool}
}

func checksum(b []byte) string     { return fmt.Sprintf("%x", sha256.Sum256(b)) }
func hexName(s string, n int) bool { return len(s) == n && strings.Trim(s, "0123456789abcdef") == "" }
