package resolve

import (
	"fmt"

	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/instance"
	"github.com/sdougbrown/paddock/internal/plan"
)

func resolveInstance(p *plan.Plan, key string, c config.ProfileInstance) error {
	s := instance.SpecFromPlan(p)
	if s.Writable && !c.AllowSharedWrite {
		return fmt.Errorf("instance %q: shared instances are read-only by default; set [instance] allow_shared_write = true in profile %q to share a writable workspace", key, p.Profile)
	}
	p.Instance = &plan.InstancePlan{Key: key, AllowSharedWrite: c.AllowSharedWrite, IdleTTL: c.IdleTTL, Writable: s.Writable, Fingerprint: s.Fingerprint()}
	return nil
}
