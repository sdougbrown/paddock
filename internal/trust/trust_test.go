package trust

import (
	"testing"

	"github.com/sdougbrown/paddock/internal/config"
)

func TestHashRequiresLoadedManifest(t *testing.T) {
	if _, err := Hash(nil); err == nil {
		t.Fatal("Hash(nil) succeeded, want error")
	}
	if _, err := Hash(&config.Project{}); err == nil {
		t.Fatal("Hash with nil Manifest succeeded, want error")
	}
}
