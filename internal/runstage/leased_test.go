package runstage

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestLeasedUnclaimedBeforeWatchdogSpawn(t *testing.T) {
	t.Run("canceled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		cmd := exec.Command(os.Args[0])
		result, err := RunLeased(ctx, cmd)
		if !errors.Is(err, context.Canceled) || !result.Unclaimed || cmd.Process != nil {
			t.Fatalf("watchdog unexpectedly owned a canceled run: %+v, %v", result, err)
		}
	})
	t.Run("exec failure", func(t *testing.T) {
		cmd := exec.Command(filepath.Join(t.TempDir(), "missing-watchdog"))
		result, err := RunLeased(t.Context(), cmd)
		if !errors.Is(err, os.ErrNotExist) || !result.Unclaimed || cmd.Process != nil {
			t.Fatalf("watchdog unexpectedly owned an unspawned run: %+v, %v", result, err)
		}
	})
}
