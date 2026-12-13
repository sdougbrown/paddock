package botfiles

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"testing"
)

func TestStandaloneInstallerMatchesReviewedBytes(t *testing.T) {
	standalone, err := os.ReadFile("../../examples/botfiles/install.py")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(standalone, Installer()) {
		t.Fatal("standalone installer differs from the embedded installer; run go generate ./internal/botfiles")
	}
	if got := fmt.Sprintf("sha256:%x", sha256.Sum256(standalone)); got != Digest {
		t.Fatalf("installer has digest %s, expected reviewed digest %s", got, Digest)
	}
}
