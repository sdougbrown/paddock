package podman

import "testing"

func TestPreparationClientSettlement(t *testing.T) {
	for _, code := range []int{0, 1, 125, 128, 137, 255} {
		if !clientExitSettled(code, false) {
			t.Fatalf("direct client exit %d was not settled", code)
		}
		if got := clientExitSettled(code, true); got != (code < 128) {
			t.Fatalf("sudo client exit %d settlement=%v", code, got)
		}
	}
}
