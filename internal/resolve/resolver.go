package resolve

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"

	"github.com/sdougbrown/botfiles"

	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/initcfg"
	"github.com/sdougbrown/paddock/internal/plan"
)

// Options selects what to resolve.
type Options struct {
	ExportPatch  string
	ExportBranch string
	Exports      []string
	Instance     string
	Profile      string
	Adapter      string // overrides the profile's Botfiles adapter
	Spec         string // explicit spec ref; empty selects automatically
	Workspace    string // empty means the current directory
	Phase        string // empty means plan.PhaseRun
	Engine       string // explicit --engine override; empty defers to the profile and PADDOCK_ENGINE
	Argv         []string
}

// Resolver builds Plans from a config root.
type Resolver struct {
	Root   config.Root
	Source SpecSource
	Home   string
	Cwd    func() (string, error)
	Origin func(dir string) (string, error)
	Getenv func(string) string
	GOOS   string
}

// New returns a Resolver reading operator specs from root.
func New(root config.Root, home string) *Resolver {
	return &Resolver{Root: root, Source: RootSource{Root: root}, Home: home, Cwd: os.Getwd, Origin: GitOrigin, Getenv: os.Getenv, GOOS: runtime.GOOS}
}

// Resolve produces the Plan for one command.
func (r *Resolver) Resolve(o Options) (*plan.Plan, error) {
	phase := o.Phase
	if phase == "" {
		phase = plan.PhaseRun
	}
	if o.Instance != "" {
		if phase == plan.PhaseSetup {
			return nil, fmt.Errorf("--instance is not supported for setup")
		}
		if !config.ValidInstanceKey(o.Instance) {
			return nil, fmt.Errorf("invalid instance key %q", o.Instance)
		}
	}
	if phase != plan.PhaseRun && phase != plan.PhaseSetup {
		return nil, fmt.Errorf("phase %q must be %q or %q", phase, plan.PhaseRun, plan.PhaseSetup)
	}
	prof, err := r.Root.LoadProfile(o.Profile)
	if err != nil {
		return nil, fmt.Errorf("profile %q: %w", o.Profile, err)
	}
	if o.Adapter != "" {
		if prof.Botfiles == nil {
			return nil, errors.New("--adapter requires [botfiles] in the profile")
		}
		if !config.ValidAdapter(o.Adapter) {
			return nil, fmt.Errorf("--adapter: invalid adapter name %q", o.Adapter)
		}
	}
	if phase == plan.PhaseSetup && prof.Workspace.Mode != "rw" {
		return nil, fmt.Errorf("phase setup: setup needs a read-write workspace; profile %q workspace.mode is %s", o.Profile, modeName(prof.Workspace.Mode))
	}
	ws, err := r.workspace(o.Workspace)
	if err != nil {
		return nil, err
	}
	project, err := config.LoadProject(ws)
	if err != nil {
		return nil, err
	}
	ref, err := r.selectSpec(o, prof, ws, project != nil)
	if err != nil {
		return nil, err
	}
	chain, err := LoadChain(r.Source, ref)
	if err != nil {
		return nil, err
	}
	merged, err := Merge(r.Source, chain)
	if err != nil {
		return nil, err
	}

	engine, err := r.engine(o.Engine, prof)
	if err != nil {
		return nil, err
	}
	prof.Engine = engine
	if err := config.CheckEngineCapabilities(engine, prof.Network.Policy, prof.Limits); err != nil {
		return nil, err
	}

	p := &plan.Plan{Profile: o.Profile, Spec: ref, Engine: engine, Phase: phase, Workspace: ws, Workdir: r.workdir(ws)}
	if err := r.remote(p, prof, o, merged); err != nil {
		return nil, err
	}
	proj := projectMerge{setup: merged.Setup}
	if project != nil {
		if proj, err = r.mergeProject(p, prof, merged, project); err != nil {
			return nil, err
		}
	}
	if err := checkSetupCachePairing(ref, project, proj.setup); err != nil {
		return nil, err
	}
	p.SpecChain = []string{}
	for _, ls := range chain {
		p.SpecChain = append(p.SpecChain, ls.Ref)
	}
	p.Image.Layers = []plan.ImageLayer{}
	for _, l := range merged.Layers {
		p.Image.Layers = append(p.Image.Layers, plan.ImageLayer{Spec: l.Spec, Dockerfile: l.Dockerfile, Context: l.Context})
	}
	if p.Mounts, err = r.mounts(prof, merged, p, proj.readonly); err != nil {
		return nil, err
	}
	if p.Env, err = r.env(prof, merged, phase, proj.env); err != nil {
		return nil, err
	}
	if p.Network, err = network(prof, merged, phase); err != nil {
		return nil, err
	}
	p.Limits = plan.Limits{CPUs: prof.Limits.CPUs, Memory: prof.Limits.Memory}
	if p.Claude, err = r.claude(prof, merged, phase, p.Mounts); err != nil {
		return nil, err
	}
	if len(proj.setup.Command) > 0 {
		if p.Setup, err = setupPlan(ref, proj.setup); err != nil {
			return nil, err
		}
	}
	switch phase {
	case plan.PhaseSetup:
		if p.Setup == nil {
			return nil, fmt.Errorf("phase setup: spec %q defines no [setup] command", ref)
		}
		if len(o.Argv) > 0 {
			return nil, errors.New("phase setup: the setup command comes from the spec; do not pass a command")
		}
		if err := r.setupCache(p); err != nil {
			return nil, err
		}
		p.Argv = append([]string{}, p.Setup.Command...)
	default:
		if prof.Botfiles != nil {
			if p.Botfiles, p.AgentTools, err = r.botfiles(prof, merged, p.Engine, o.Adapter); err != nil {
				return nil, err
			}
		}
		p.Argv = append([]string{}, o.Argv...)
	}
	for _, t := range []*plan.ToolsPlan{p.Tools, p.AgentTools} {
		if t == nil {
			continue
		}
		for _, mount := range p.Mounts {
			if pathsOverlap(t.CacheGuest, mount.Guest) {
				return nil, fmt.Errorf("tool cache %q overlaps mount at %q", t.CacheGuest, mount.Guest)
			}
		}
	}
	if p.Tools != nil && p.AgentTools != nil && pathsOverlap(p.Tools.CacheGuest, p.AgentTools.CacheGuest) {
		return nil, fmt.Errorf("agent tool cache %q overlaps tool cache %q", p.AgentTools.CacheGuest, p.Tools.CacheGuest)
	}
	if o.Instance != "" {
		if err := resolveInstance(p, o.Instance, prof.Instance); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// botfiles resolves the profile's botfiles selection into a BotfilesPlan and,
// in manifest mode, the agent toolchain the selection installs.
//
// A source holding botfiles.toml resolves through the manifest and, off a
// remote engine, contributes the merged mise tools as a second tool cache. A
// source without one keeps the legacy shared/ + harnesses/<adapter>/ walk, and
// fails closed on any selection the walk cannot express.
func (r *Resolver) botfiles(prof *config.Profile, m *Merged, engine, adapter string) (*plan.BotfilesPlan, *plan.ToolsPlan, error) {
	b := prof.Botfiles
	source, err := ExpandHome(b.Source, r.Home)
	if err != nil {
		return nil, nil, fmt.Errorf("botfiles.source: %w", err)
	}
	source, err = filepath.EvalSymlinks(source)
	if err != nil {
		return nil, nil, fmt.Errorf("botfiles.source: %w", err)
	}
	harnesses := botfilesHarnesses(b, adapter)
	if _, err := os.Stat(filepath.Join(source, botfiles.ManifestName)); err == nil {
		return r.botfilesManifest(prof, m, engine, source, harnesses)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, fmt.Errorf("botfiles.source: %w", err)
	}
	if b.Variant != "" || len(b.Variants) > 0 || len(b.SkillSets) > 0 || len(harnesses) > 1 {
		return nil, nil, errors.New("botfiles.toml is required for variant, variants, skill_sets, or multiple harnesses")
	}
	if len(harnesses) == 1 {
		adapter = harnesses[0]
	} else {
		adapter = ""
	}
	dirs := []string{source, filepath.Join(source, "shared")}
	if adapter != "" {
		dirs = append(dirs, filepath.Join(source, "harnesses"), filepath.Join(source, "harnesses", adapter))
	}
	for _, dir := range dirs {
		st, err := os.Lstat(dir)
		if err != nil {
			return nil, nil, fmt.Errorf("botfiles.source: %w", err)
		}
		if !st.IsDir() {
			return nil, nil, fmt.Errorf("botfiles.source: %s must be a directory, not a symlink or file", dir)
		}
	}
	return &plan.BotfilesPlan{Source: source, Adapter: adapter}, nil, nil
}

// botfilesHarnesses is the effective harness selection: --adapter overrides
// the profile, else harnesses, else the legacy adapter.
func botfilesHarnesses(b *config.ProfileBotfiles, adapter string) []string {
	switch {
	case adapter != "":
		return []string{adapter}
	case len(b.Harnesses) > 0:
		return slices.Clone(b.Harnesses)
	case b.Adapter != "":
		return []string{b.Adapter}
	}
	return nil
}

func botfilesVariants(b *config.ProfileBotfiles) []string {
	if len(b.Variants) > 0 {
		return slices.Clone(b.Variants)
	}
	if b.Variant != "" {
		return []string{b.Variant}
	}
	return nil
}

// botfilesManifest resolves the selection through botfiles.toml. Any load or
// resolve error fails closed: a manifest that names a missing harness, variant,
// or skill set is an operator error, not a partial install.
func (r *Resolver) botfilesManifest(prof *config.Profile, m *Merged, engine, source string, harnesses []string) (*plan.BotfilesPlan, *plan.ToolsPlan, error) {
	b := prof.Botfiles
	manifest, err := botfiles.Load(source)
	if err != nil {
		return nil, nil, fmt.Errorf("botfiles.source: %w", err)
	}
	variants := botfilesVariants(b)
	res, err := manifest.Resolve(botfiles.Select{Harnesses: harnesses, Variants: variants, SkillSetsOverride: b.SkillSets})
	if err != nil {
		return nil, nil, fmt.Errorf("botfiles.source: %w", err)
	}
	out := &plan.BotfilesPlan{Source: source, Harnesses: slices.Clone(harnesses), Variants: variants, SkillSets: slices.Clone(b.SkillSets), Manifest: true}
	if len(variants) == 1 {
		out.Variant = variants[0]
	}
	// A single harness still reads as the legacy adapter, so downstream code
	// and operators see one field for "which harness" when there is only one.
	if len(harnesses) == 1 {
		out.Adapter = harnesses[0]
	}
	if miseTOML := res.MiseTOML(); len(miseTOML) > 0 && !config.IsRemoteEngine(engine) {
		return out, r.newToolsPlan(prof, m, engine, agentToolsSubdir, agentToolsGuest, miseTOML), nil
	}
	return out, nil, nil
}

// engine resolves the effective engine: --engine, else the profile's
// concrete engine, else PADDOCK_ENGINE, else the OS default. The resolved
// engine re-runs the capability check a deferred profile skipped.
func (r *Resolver) engine(flag string, prof *config.Profile) (string, error) {
	goos := r.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	getenv := r.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	switch {
	case flag != "":
		if !slices.Contains(config.Engines(), flag) {
			return "", fmt.Errorf("--engine: %q is not a sandbox engine (want one of %q)", flag, config.Engines())
		}
		return flag, nil
	case prof.Engine != "" && prof.Engine != config.EngineAuto:
		return prof.Engine, nil
	case getenv("PADDOCK_ENGINE") != "":
		env := getenv("PADDOCK_ENGINE")
		if !slices.Contains(config.Engines(), env) {
			return "", fmt.Errorf("PADDOCK_ENGINE: %q is not a sandbox engine (want one of %q)", env, config.Engines())
		}
		return env, nil
	case goos == "darwin":
		return config.EngineAppleContainer, nil
	case goos == "linux":
		return config.EnginePodman, nil
	default:
		return "", fmt.Errorf("no sandbox engine for %s: set --engine, PADDOCK_ENGINE, or the profile's engine", goos)
	}
}

// workdir returns the process's symlink-resolved current directory when it is
// the workspace or below it, else the workspace.
func (r *Resolver) workdir(ws string) string {
	cwd, err := r.Cwd()
	if err != nil {
		return ws
	}
	real, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return ws
	}
	if _, ok := relInside(ws, real); !ok {
		return ws
	}
	return real
}

func (r *Resolver) workspace(dir string) (string, error) {
	if dir == "" {
		cwd, err := r.Cwd()
		if err != nil {
			return "", fmt.Errorf("workspace: %w", err)
		}
		dir = cwd
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("workspace %q: %w", dir, err)
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("workspace %q: %w", dir, err)
	}
	if st, err := os.Stat(real); err != nil || !st.IsDir() {
		return "", fmt.Errorf("workspace %q is not a directory", dir)
	}
	return real, nil
}

// selectSpec picks the spec: --spec, else the origin remote's
// <owner>/<repo> if such a spec exists, else the profile default.
func (r *Resolver) selectSpec(o Options, prof *config.Profile, ws string, hasProject bool) (string, error) {
	if o.Spec != "" {
		return o.Spec, nil
	}
	tried := []string{"no --spec"}
	url, err := r.Origin(ws)
	switch {
	case err != nil:
		tried = append(tried, "no git origin in "+ws)
	default:
		ref, ok := ParseOrigin(url)
		if !ok {
			tried = append(tried, fmt.Sprintf("origin %q is not owner/repo", redactOrigin(url)))
			break
		}
		found, err := SpecExists(r.Source, ref)
		if err != nil {
			return "", err
		}
		if found {
			return ref, nil
		}
		tried = append(tried, fmt.Sprintf("no spec %q for origin %q", ref, redactOrigin(url)))
	}
	if prof.DefaultSpec != "" || hasProject {
		return prof.DefaultSpec, nil
	}
	tried = append(tried, fmt.Sprintf("profile %q has no default_spec", o.Profile))
	return "", fmt.Errorf("no spec selected: %s", strings.Join(tried, "; "))
}

// modeName renders a workspace mode for error messages; an unset mode is ro.
func modeName(m string) string {
	if m == "" {
		return "ro"
	}
	return m
}

func workspaceMounts(ws, name string, w config.ProfileWorkspace) ([]plan.Mount, error) {
	key := "workspace"
	if name != "" {
		key = "workspaces." + name
	}
	mounts := []plan.Mount{{Host: ws, Guest: ws, ReadOnly: w.Mode != "rw", Workspace: name}}
	if err := mounts[0].Check(); err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	for _, sub := range w.Readonly {
		clean := filepath.Clean(sub)
		if _, ok := relInside(".", sub); !ok {
			return nil, fmt.Errorf("%s.readonly: %q must be a relative path inside the workspace", key, sub)
		}
		p, err := readonlySubpath(ws, clean)
		if err != nil {
			return nil, fmt.Errorf("%s.readonly: %q: %w", key, sub, err)
		}
		if p == ws && (name != "" || w.Mode == "rw") {
			return nil, fmt.Errorf("%s.readonly: %q resolves to the workspace root", key, sub)
		}
		if hasMount(mounts, p) {
			continue
		}
		mount := plan.Mount{Host: p, Guest: p, ReadOnly: true}
		if err := mount.Check(); err != nil {
			return nil, fmt.Errorf("%s.readonly: %w", key, err)
		}
		mounts = append(mounts, mount)
	}
	return mounts, nil
}

type operatorPath struct {
	name, path string
	dangling   bool
	aliases    []protectedPath
}

func (r *Resolver) operatorPaths(p *plan.Plan, label string) ([]operatorPath, error) {
	protected := []operatorPath{
		{name: "managed home state", path: filepath.Join(r.Home, ".claude")},
		{name: "managed home state", path: filepath.Join(r.Home, ".claude.json"), dangling: true},
		{name: "transcript root", path: TranscriptRoot(r.Home)},
		{name: "config root", path: r.Root.Dir},
		{name: "config profiles", path: filepath.Join(r.Root.Dir, "profiles")},
		{name: "config projects", path: filepath.Join(r.Root.Dir, "projects")},
		{name: "cache root", path: CacheRoot(r.Home)},
		{name: "cache binaries", path: filepath.Join(CacheRoot(r.Home), "bin")},
		{name: "state root", path: StateRoot(r.Home)},
		{name: "run state", path: filepath.Join(StateRoot(r.Home), "runs")},
		{name: "config file", path: r.Root.ProfilePath(p.Profile)},
	}
	if source, ok := r.Source.(RootSource); ok {
		for _, ref := range p.SpecChain {
			protected = append(protected, operatorPath{name: "config file", path: source.Root.SpecPath(ref)})
		}
	}
	for i := range protected {
		op := &protected[i]
		var err error
		op.aliases, err = protectedPaths(op.path, op.dangling)
		if err != nil {
			return nil, fmt.Errorf("%s: resolve %s: %w", label, op.name, err)
		}
	}
	return protected, nil
}

func checkProtectedOverlap(label, root string, protected []operatorPath) error {
	for _, op := range protected {
		for _, alias := range op.aliases {
			check := hostPathsOverlap
			if alias.dependency {
				check = hostPathContains
			}
			overlap, err := check(root, alias.path)
			if err != nil {
				return fmt.Errorf("%s: compare %s: %w", label, op.name, err)
			}
			if overlap {
				return fmt.Errorf("%s: %q overlaps %s %q", label, root, op.name, alias.path)
			}
		}
	}
	return nil
}

func (r *Resolver) mounts(prof *config.Profile, m *Merged, p *plan.Plan, extraReadonly []string) ([]plan.Mount, error) {
	ws := p.Workspace
	primary := prof.Workspace
	if len(extraReadonly) > 0 {
		primary.Readonly = append(append([]string(nil), primary.Readonly...), extraReadonly...)
	}
	if config.IsRemoteEngine(p.Engine) && primary.Mode == "rw" && len(primary.Readonly) > 0 {
		return nil, fmt.Errorf("remote engines cannot enforce workspace.readonly subpaths in a writable checkout")
	}
	mounts, err := workspaceMounts(ws, "", primary)
	if err != nil {
		return nil, err
	}
	var protected []operatorPath
	if prof.Workspace.Mode == "rw" {
		protected, err = r.operatorPaths(p, "workspace")
		if err != nil {
			return nil, err
		}
		if err := checkProtectedOverlap("workspace", ws, protected); err != nil {
			return nil, err
		}
	}
	roots := []string{ws}
	if p.Phase == plan.PhaseRun && len(prof.Workspaces) > 0 {
		home, err := filepath.EvalSymlinks(r.Home)
		if err != nil {
			return nil, fmt.Errorf("workspaces: resolve home: %w", err)
		}
		if protected == nil {
			protected, err = r.operatorPaths(p, "workspaces")
			if err != nil {
				return nil, err
			}
		}
		for _, name := range sortedKeys(prof.Workspaces) {
			w := prof.Workspaces[name]
			for part := range strings.SplitSeq(w.Path, string(filepath.Separator)) {
				if part == ".." {
					return nil, fmt.Errorf("workspaces.%s.path: parent traversal (..) is not allowed", name)
				}
			}
			dir, err := ExpandHome(w.Path, home)
			if err != nil {
				return nil, fmt.Errorf("workspaces.%s.path: %w", name, err)
			}
			root, err := r.workspace(dir)
			if err != nil {
				return nil, fmt.Errorf("workspaces.%s.path: %w", name, err)
			}
			for _, other := range roots {
				overlap, err := hostPathsOverlap(root, other)
				if err != nil {
					return nil, fmt.Errorf("workspaces.%s.path: %w", name, err)
				}
				if overlap {
					return nil, fmt.Errorf("workspaces.%s.path: %q overlaps workspace %q", name, root, other)
				}
			}
			if dir != root {
				return nil, fmt.Errorf("workspaces.%s.path: use the resolved path %q instead of a symlink", name, root)
			}
			if err := checkProtectedOverlap("workspaces."+name+".path", root, protected); err != nil {
				return nil, err
			}
			extra, err := workspaceMounts(root, name, w.ProfileWorkspace)
			if err != nil {
				return nil, err
			}
			roots = append(roots, root)
			mounts = append(mounts, extra...)
		}
	}
	add := func(key string, paths []string) error {
		for _, raw := range paths {
			p, err := ExpandHome(raw, r.Home)
			if err != nil {
				return fmt.Errorf("%s: %w", key, err)
			}
			if err := (plan.Mount{Host: p, Guest: p}).Check(); err != nil {
				return fmt.Errorf("%s: %w", key, err)
			}
			source, resolveErr := filepath.EvalSymlinks(p)
			for _, root := range roots {
				var contains bool
				if resolveErr != nil {
					_, contains = relInside(p, root)
				} else {
					contains, err = hostPathContains(source, root)
					if err != nil {
						return fmt.Errorf("%s: %w", key, err)
					}
				}
				if contains {
					return fmt.Errorf("%s: %q equals or contains the workspace %s", key, p, root)
				}
			}
			if !hasMount(mounts, p) {
				mounts = append(mounts, plan.Mount{Host: p, Guest: p, ReadOnly: true})
			}
		}
		return nil
	}
	if err := add("mounts.readonly", prof.Mounts.Readonly); err != nil {
		return nil, err
	}
	if err := add("context.readonly", m.ContextRO); err != nil {
		return nil, err
	}
	return mounts, nil
}

// relInside returns p relative to base when p is base or lies below it. The
// comparison is lexical; callers resolve symlinks first where that matters. A
// relative p against base "." is inside when it is not absolute and does not
// climb out with "..".
func relInside(base, p string) (string, bool) {
	rel, err := filepath.Rel(base, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return rel, true
}

// readonlySubpath resolves ws/rel through symlinks and requires an existing
// directory that still lies inside ws, so a symlink cannot redirect the
// read-only mount outside the workspace.
func readonlySubpath(ws, rel string) (string, error) {
	p, err := filepath.EvalSymlinks(filepath.Join(ws, rel))
	if err != nil {
		return "", err
	}
	if st, err := os.Stat(p); err != nil || !st.IsDir() {
		return "", errors.New("is not a directory")
	}
	if _, ok := relInside(ws, p); !ok {
		return "", errors.New("resolves outside the workspace")
	}
	return p, nil
}

func hasMount(ms []plan.Mount, p string) bool {
	for _, m := range ms {
		if m.Guest == p {
			return true
		}
	}
	return false
}

// env lists the plan's environment. The setup phase runs dependency installs,
// so it receives literals only: file and env sources are credentials.
func (r *Resolver) env(prof *config.Profile, m *Merged, phase string, projectEnv map[string]string) ([]plan.EnvVar, error) {
	var out []plan.EnvVar
	for _, name := range sortedKeys(prof.Env) {
		kind, ref, err := ParseSource(prof.Env[name])
		if err != nil {
			return nil, fmt.Errorf("env.%s: %w", name, err)
		}
		if phase == plan.PhaseSetup && kind != plan.SourceLiteral {
			continue
		}
		v := plan.EnvVar{Name: name, Source: kind}
		switch kind {
		case plan.SourceLiteral:
			v.Value = ref
		case plan.SourceFile:
			if v.Ref, err = ExpandHome(ref, r.Home); err != nil {
				return nil, fmt.Errorf("env.%s: %w", name, err)
			}
		default:
			v.Ref = ref
		}
		out = append(out, v)
	}
	for _, name := range sortedKeys(m.Env) {
		if _, dup := prof.Env[name]; dup {
			return nil, fmt.Errorf("env.%s: set by both the profile and the spec chain", name)
		}
		out = append(out, plan.EnvVar{Name: name, Source: plan.SourceLiteral, Value: m.Env[name]})
	}
	for _, name := range sortedKeys(projectEnv) {
		out = append(out, plan.EnvVar{Name: name, Source: plan.SourceLiteral, Value: projectEnv[name]})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	if out == nil {
		out = []plan.EnvVar{}
	}
	return out, nil
}

func network(prof *config.Profile, m *Merged, phase string) (plan.Network, error) {
	policy := prof.Network.Policy
	if policy == "" && config.IsRemoteEngine(prof.Engine) {
		policy = initcfg.PolicyHost
	}
	if policy == "" {
		policy = initcfg.PolicyNone
	}
	n := plan.Network{Policy: policy, Sets: []string{}, Hosts: []string{}}
	if policy != initcfg.PolicyAllowlist {
		return n, nil
	}
	names, key := prof.Network.Run, "network.run"
	if phase == plan.PhaseSetup {
		names, key = prof.Network.Setup, "network.setup"
	}
	if len(names) == 0 {
		return n, fmt.Errorf("%s: allowlist policy needs at least one egress set", key)
	}
	hosts := map[string]bool{}
	for _, name := range names {
		set, ok := m.Egress[name]
		if !ok {
			return n, fmt.Errorf("%s: unknown egress set %q (defined: %s)", key, name, strings.Join(sortedKeys(m.Egress), ", "))
		}
		n.Sets = append(n.Sets, name)
		for _, h := range set {
			hosts[h] = true
		}
	}
	if len(hosts) == 0 {
		return n, fmt.Errorf("%s: egress sets %s define no hosts", key, strings.Join(names, ", "))
	}
	n.Hosts = sortedKeys(hosts)
	return n, nil
}

func (r *Resolver) claude(prof *config.Profile, m *Merged, phase string, mounts []plan.Mount) (plan.ClaudePlan, error) {
	// Setup shares the image chain, but never receives the run's home state.
	c := plan.ClaudePlan{Enabled: prof.Claude != nil || m.ManagedSettings != nil, SeedFiles: []string{}}
	if phase == plan.PhaseSetup {
		return c, nil
	}
	c.ManagedSettings = m.ManagedSettings
	if prof.Claude == nil {
		return c, nil
	}
	c.PersistTranscripts = true
	// Seed files land in the guest's ~/.claude under their base names.
	names := map[string]string{}
	for _, f := range prof.Claude.SeedFiles {
		p, err := ExpandHome(f, r.Home)
		if err != nil {
			return c, fmt.Errorf("claude.seed_files: %w", err)
		}
		base := filepath.Base(p)
		if prev, dup := names[base]; dup {
			return c, fmt.Errorf("claude.seed_files: %s and %s share the name %s", prev, p, base)
		}
		names[base] = p
		c.SeedFiles = append(c.SeedFiles, p)
	}
	for _, t := range []struct {
		key, raw string
		dst      *string
	}{{"claude.skills", prof.Claude.Skills, &c.Skills}, {"claude.agents", prof.Claude.Agents, &c.Agents}} {
		if t.raw == "" {
			continue
		}
		p, err := ExpandHome(t.raw, r.Home)
		if err != nil {
			return c, fmt.Errorf("%s: %w", t.key, err)
		}
		if !underReadonlyMount(mounts, p) {
			return c, fmt.Errorf("%s: %s is not under a read-only mount", t.key, p)
		}
		*t.dst = p
	}
	return c, nil
}

// underReadonlyMount reports whether p lies in a read-only mount: the deepest
// mount holding p is read-only, and no symlink lies between that mount and p.
// The guest would follow such a link into whatever mount holds its target.
func underReadonlyMount(mounts []plan.Mount, p string) bool {
	var m *plan.Mount
	for i := range mounts {
		g := mounts[i].Guest
		if (p == g || strings.HasPrefix(p, g+string(filepath.Separator))) && (m == nil || len(g) > len(m.Guest)) {
			m = &mounts[i]
		}
	}
	if m == nil || !m.ReadOnly {
		return false
	}
	rel, err := filepath.Rel(m.Guest, p)
	if err != nil {
		return false
	}
	cur := m.Host
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		st, err := os.Lstat(cur)
		if errors.Is(err, fs.ErrNotExist) {
			return true
		}
		if err != nil || st.Mode()&fs.ModeSymlink != 0 {
			return false
		}
	}
	return true
}

// checkSetupCachePairing rejects a setup that sets one of cache_dir and
// cache_key without the other, in either phase. It names the manifest that
// supplied the unmatched field, since a project may pair its own field with a
// spec's.
func checkSetupCachePairing(ref string, project *config.Project, s Setup) error {
	if (s.CacheDir == "") == (s.CacheKey == "") {
		return nil
	}
	setKey := "setup.cache_dir"
	if s.CacheDir == "" {
		setKey = "setup.cache_key"
	}
	source := fmt.Sprintf("spec %q", ref)
	if project != nil && (project.Setup.CacheDir == s.CacheDir || project.Setup.CacheKey == s.CacheKey) && projectFieldSet(project, setKey) {
		source = project.Source()
	}
	return fmt.Errorf("%s: setup.cache_dir and setup.cache_key must be set together", source)
}

// projectFieldSet reports whether the project itself sets the named setup key.
func projectFieldSet(p *config.Project, key string) bool {
	switch key {
	case "setup.cache_dir":
		return p.Setup.CacheDir != ""
	default:
		return p.Setup.CacheKey != ""
	}
}

func setupPlan(ref string, s Setup) (*plan.SetupPlan, error) {
	sp := &plan.SetupPlan{Command: s.Command, CacheKeyFile: s.CacheKey, CacheDir: s.CacheDir}
	if err := config.CheckCacheDir(s.CacheDir); err != nil {
		return nil, fmt.Errorf("spec %q: %w", ref, err)
	}
	if s.CacheKey != "" {
		if _, ok := relInside(".", s.CacheKey); !ok {
			return nil, fmt.Errorf("spec %q: setup.cache_key: %q must be a relative path inside the workspace", ref, s.CacheKey)
		}
	}
	return sp, nil
}
