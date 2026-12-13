//go:build !linux

package prepare

import (
	"testing"

	"github.com/sdougbrown/paddock/internal/engine/podman"
	"github.com/sdougbrown/paddock/internal/resolve"
)

func testPreparedWorkerResize(t *testing.T, _ Builder, _ *podman.Engine, _ *resolve.Resolution) {
	t.Skip("requires a Linux PTY")
}
