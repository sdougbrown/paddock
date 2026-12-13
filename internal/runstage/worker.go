package runstage

import (
	"errors"
	"path"
	"strings"

	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/plan"
	"github.com/sdougbrown/paddock/internal/resolve"
)

const dependenciesEnv = "PADDOCK_DEPENDENCIES"

// CheckWorkerPlan checks the resolved run authority without accessing secrets
// or provisioning a cold generation.
func CheckWorkerPlan(home string, p *plan.Plan) error {
	if p.Engine != config.EnginePodman || p.Phase != plan.PhaseRun {
		return errors.New("prepared workers require a run profile using direct rootless Podman")
	}
	if p.Claude.Enabled {
		return errors.New("prepared workers cannot use the Claude image variant; select a rootless Podman profile without the Claude layer")
	}
	if p.Project != nil && p.Project.Requirements.Botfiles != nil {
		return errors.New("prepared workers do not support a project botfiles bundle; remove the bundle request")
	}
	for _, env := range p.Env {
		if env.Name == dependenciesEnv {
			return errors.New("PADDOCK_DEPENDENCIES is reserved for prepared workers; remove it from the profile environment")
		}
	}
	transcript := resolve.RunTranscriptDir(home, p)
	var targets []string
	if transcript != "" {
		targets = append(targets, transcript)
	}
	if len(p.Claude.ManagedSettings) != 0 {
		targets = append(targets, UserSettingsPath(home))
	}
	if err := CheckMountTargets(p, targets); err != nil {
		return err
	}
	for _, m := range p.Mounts {
		targets = append(targets, m.Guest)
	}
	for _, target := range targets {
		g := path.Clean(target)
		if !path.IsAbs(target) || g != target || g == "/" || AtOrUnder(g, plan.PreparedRoot) || strings.HasPrefix(plan.PreparedRoot, g+"/") {
			return errors.New("worker mount conflicts with the reserved prepared guest paths")
		}
	}
	if err := resolve.CheckWorkerTrustMounts(home, p.Mounts); err != nil {
		return err
	}
	_, err := resolve.PreparedMaskTargets(home, p.Mounts, transcript)
	return err
}
