package runstage

import (
	"strings"
	"testing"

	"github.com/sdougbrown/paddock/internal/plan"
)

func TestSharedGuards(t *testing.T) {
	p := &plan.Plan{Workdir: "/ws", Instance: &plan.InstancePlan{Key: "demo"}, Mounts: []plan.Mount{{Guest: "/ws"}}}
	for verify, want := range map[bool]string{true: "--verify", false: "allow_shared_write"} {
		_, err := ContainerRun(t.Context(), p, verify, ContainerOps{})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatal(err)
		}
	}
	if (plan.Mount{Guest: "/run/paddock-workers"}).Check() == nil {
		t.Fatal("reserved worker mount accepted")
	}
	if _, err := GuestMounts(&plan.Plan{}, MountLayout{WorkersDir: "/bad:path"}); err == nil {
		t.Fatal("invalid worker mount accepted")
	}
}
