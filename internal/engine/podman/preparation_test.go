package podman

import (
	"strings"
	"testing"
)

func TestPreparationRefusesSudo(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	_, err := (Engine{Sudo: true}).PinnedImage(t.Context(), "local-image")
	if err == nil || !strings.Contains(err.Error(), "requires direct rootless Podman") {
		t.Fatalf("privileged preparation was not refused before lookup: %v", err)
	}
}
