package runstage

import (
	"strings"
	"testing"

	"github.com/sdougbrown/paddock/internal/plan"
)

func TestContainerRejectsSharedInstance(t *testing.T) {
	_, err := ContainerRun(t.Context(), &plan.Plan{Instance: &plan.InstancePlan{Key: "demo"}}, false, ContainerOps{EngineName: "podman"})
	if err == nil || !strings.Contains(err.Error(), `--instance "demo"`) || !strings.Contains(err.Error(), "podman") {
		t.Fatal(err)
	}
}
