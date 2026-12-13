package resolve

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sdougbrown/paddock/examples/botfiles"
	"github.com/sdougbrown/paddock/images"
	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/imgtag"
	"github.com/sdougbrown/paddock/internal/initcfg"
	"github.com/sdougbrown/paddock/internal/plan"
)

// Review owns the project inputs. The plan only exposes a redacted summary.
type Review struct {
	scope                                    checkout
	profile                                  string
	view                                     plan.Project
	manifest, mise, lock, installer          []byte
	setup, bundle                            []treeRecord
	argv                                     []string
	tools                                    []config.LockedTool
	recipe, workerRecipe, misePin, bundlePin string
	prepImage                                string
	network                                  plan.Network
	limits                                   plan.Limits
	engine                                   string
	provisioning                             []string
}

func (r *Review) Digest() string         { return r.view.Prepare.Digest }
func (r *Review) BlockedReason() string  { return r.view.Prepare.BlockedReason }
func (r *Review) NeedsConsent() bool     { return r != nil && len(r.provisioning) != 0 }
func (r *Review) Provisioning() []string { return slices.Clone(r.provisioning) }

// PreparationInputs are detached from the reviewed snapshot. They do not
// grant execution authority; callers must authorize the review first.
type PreparationInputs struct {
	Engine, Target, ImageTag, MisePin, Scope, Snapshot string
	Network                                            plan.Network
	Limits                                             plan.Limits
	Manifest                                           string
	Mise, Lock                                         []byte
	Tools                                              []config.LockedTool
	Argv                                               []string
	Files                                              []PreparationFile
}

type PreparationFile struct {
	Path string
	Mode fs.FileMode
	Data []byte
}

func (r *Review) PreparationInputs() (PreparationInputs, error) {
	if r == nil || r.BlockedReason() != "" || (len(r.tools) == 0 && len(r.argv) == 0) {
		return PreparationInputs{}, errors.New("project has no executable preparation inputs")
	}
	n := r.network
	n.Hosts, n.Sets = slices.Clone(n.Hosts), slices.Clone(n.Sets)
	d := newDigest("paddock/setup-snapshot")
	d.tree(r.setup)
	p := PreparationInputs{Engine: r.engine, Target: r.view.Prepare.Target, ImageTag: r.prepImage, MisePin: r.misePin,
		Scope: r.scope.key(""), Snapshot: d.sum(), Network: n, Limits: r.limits, Argv: slices.Clone(r.argv),
		Tools: slices.Clone(r.tools), Mise: slices.Clone(r.mise), Lock: slices.Clone(r.lock)}
	if req := r.view.Requirements.Tools; req != nil {
		p.Manifest = req.Manifest
	}
	for _, r := range r.setup {
		mode := fs.FileMode(0600 | r.exec)
		if r.directory {
			mode = fs.ModeDir | 0700
		}
		p.Files = append(p.Files, PreparationFile{r.path, mode, slices.Clone(r.data)})
	}
	return p, nil
}
func (r *Review) Key() string {
	return r.scope.key(r.profile)
}

func (scope checkout) key(profile string) string {
	e := newDigest("paddock/trust-scope")
	e.text(scope.root)
	e.text(scope.gitDir)
	e.text(profile)
	return strings.TrimPrefix(e.sum(), "sha256:")
}

// Summary contains no raw TOML, argv, URLs or input payloads.
func (r *Review) Summary() plan.Project {
	p := r.view
	p.Prepare.AllowedHosts = slices.Clone(p.Prepare.AllowedHosts)
	p.Requirements.Protect = slices.Clone(p.Requirements.Protect)
	if tools := p.Requirements.Tools; tools != nil {
		copy := *tools
		copy.Versions = slices.Clone(tools.Versions)
		p.Requirements.Tools = &copy
	}
	if setup := p.Requirements.Setup; setup != nil {
		p.Requirements.Setup = &plan.ProjectSetup{Inputs: slices.Clone(setup.Inputs)}
	}
	if bundle := p.Requirements.Botfiles; bundle != nil {
		copy := *bundle
		p.Requirements.Botfiles = &copy
	}
	return p
}

func (r *Review) SetupCommand() (string, int) {
	if len(r.argv) == 0 {
		return "", 0
	}
	name := r.argv[0]
	if strings.ContainsAny(name, ":@\n\r\t ") {
		name = "(redacted)"
	}
	return name, len(r.argv)
}

// Facets let review explain changes without persisting source bytes or argv.
func (r *Review) Facets() map[string]string {
	out := map[string]string{}
	add := func(name string, write func(digest)) {
		d := newDigest("paddock/project-facet")
		write(d)
		out[name] = d.sum()
	}
	add(config.ProjectFile, func(d digest) { d.field('b', r.manifest) })
	add("prep capabilities and image recipe", func(d digest) {
		d.text(r.recipe)
		d.text(r.misePin)
		d.text(r.engine)
		d.text(r.view.Prepare.Target)
		d.text(r.network.Policy)
		d.list(r.network.Hosts)
		d.number(uint64(r.limits.CPUs))
		d.text(r.limits.Memory)
	})
	if req := r.view.Requirements.Tools; req != nil {
		add(req.Manifest, func(d digest) { d.field('b', r.mise) })
		add(req.Lock, func(d digest) { d.field('b', r.lock) })
	}
	if r.view.Requirements.Setup != nil {
		add("setup argv", func(d digest) { d.list(r.argv) })
		var redacted []treeRecord
		for _, rec := range r.setup {
			if strings.ContainsAny(rec.path, "@:") {
				redacted = append(redacted, rec)
				continue
			}
			add("setup input "+fmt.Sprintf("%q", rec.path), func(d digest) { d.tree([]treeRecord{rec}) })
		}
		if len(redacted) > 0 {
			add("redacted setup inputs", func(d digest) { d.tree(redacted) })
		}
	}
	if r.view.Requirements.Botfiles != nil {
		add("bundle, adapter and installer", r.writeBundle)
	}
	return out
}

func (r *Review) writeBundle(d digest) {
	b := r.view.Requirements.Botfiles
	d.text(r.workerRecipe)
	d.text(b.Bundle)
	d.text(b.Adapter)
	d.text(r.bundlePin)
	d.field('b', r.installer)
}

func (r *Review) Revalidate(fresh *Review) error {
	if fresh == nil || r.Key() != fresh.Key() || r.Digest() != fresh.Digest() || r.BlockedReason() != fresh.BlockedReason() {
		return errors.New("project review changed; run paddock trust review again")
	}
	return nil
}

type digest struct{ hash.Hash }

func newDigest(domain string) digest {
	d := digest{sha256.New()}
	d.text(domain)
	d.number(1)
	return d
}
func (d digest) field(tag byte, b []byte) {
	d.Write([]byte{tag})
	d.Write(binary.BigEndian.AppendUint64(nil, uint64(len(b))))
	d.Write(b)
}
func (d digest) text(s string)   { d.field('s', []byte(s)) }
func (d digest) number(n uint64) { d.field('u', binary.BigEndian.AppendUint64(nil, n)) }
func (d digest) present(b bool) {
	if b {
		d.field('?', []byte{1})
	} else {
		d.field('?', []byte{0})
	}
}
func (d digest) list(ss []string) {
	d.number(uint64(len(ss)))
	for _, s := range ss {
		d.text(s)
	}
}
func (d digest) tree(records []treeRecord) {
	d.number(uint64(len(records)))
	for _, rec := range records {
		if rec.directory {
			d.field('d', []byte(rec.path))
			continue
		}
		d.field('f', []byte(rec.path))
		d.number(rec.exec)
		d.field('b', rec.data)
	}
}
func (d digest) sum() string { return fmt.Sprintf("sha256:%x", d.Sum(nil)) }

func (r *Review) fingerprint() string {
	d := newDigest("paddock/project-review")
	d.field('b', r.manifest)
	d.text(r.view.Prepare.Target)
	d.text(r.engine)
	d.text(r.network.Policy)
	d.list(r.network.Hosts)
	d.number(uint64(r.limits.CPUs))
	d.text(r.limits.Memory)
	d.text(r.recipe)
	req := r.view.Requirements
	d.present(req.Tools != nil)
	if req.Tools != nil {
		d.text(req.Tools.Manifest)
		d.field('b', r.mise)
		d.field('b', r.lock)
		d.text(r.misePin)
	}
	d.present(req.Setup != nil)
	if req.Setup != nil {
		d.list(r.argv)
		d.tree(r.setup)
	}
	d.present(req.Botfiles != nil)
	if req.Botfiles != nil {
		r.writeBundle(d)
	}
	return d.sum()
}

func (r *Review) block(reason string) {
	if r.view.Prepare.BlockedReason != "" {
		r.view.Prepare.BlockedReason += "; "
	}
	r.view.Prepare.BlockedReason += reason
}

func (r *Resolver) review(p *plan.Plan, prof *config.Profile, m *Merged, o Options, pr *config.Project, scope checkout, tree *projectTree, data []byte) (*Review, error) {
	v := &Review{scope: scope, profile: p.Profile, manifest: data, engine: p.Engine, limits: p.Limits, provisioning: pr.Provisioning()}
	execPrep := pr.Tools != nil || pr.Setup != nil
	v.network = plan.Network{Policy: initcfg.PolicyNone, Hosts: []string{}, Sets: []string{}}
	if execPrep && len(prof.Network.Setup) > 0 {
		prepProfile := *prof
		prepProfile.Network.Policy = initcfg.PolicyAllowlist
		n, err := network(&prepProfile, m, plan.PhaseSetup)
		if err != nil {
			return nil, err
		}
		v.network = n
	}
	target, miseTarget := projectTarget(p.Engine, r.arch)
	v.view = plan.Project{Manifest: config.ProjectFile, Version: pr.Version, Trust: "missing", Prepare: plan.ProjectPrepare{Target: target, Network: v.network.Policy, AllowedHosts: v.network.Hosts}}
	if (execPrep || pr.Botfiles != nil) && target == "unknown" {
		v.block("runtime target is unknown")
	} else if execPrep && (p.Engine != config.EnginePodman || target != "linux/amd64") {
		v.block("executable preparation has no supported target for this engine")
	}
	req := &v.view.Requirements
	req.Protect = displayPaths(pr.Protect)
	if execPrep || pr.Botfiles != nil {
		recipe, err := recipeDigest(p.Image.Layers, false)
		if err != nil {
			v.block("operator image recipe identity is unavailable")
		} else {
			v.recipe = recipe
			v.prepImage, err = imgtag.EnsureChain(context.Background(), &plan.Plan{Image: p.Image}, imgtag.ChainOps{
				ImageExists: func(context.Context, string) (bool, error) { return true, nil },
			})
			if err != nil {
				v.block("operator preparation image tag is unavailable")
			}
		}
	}
	if pr.Tools != nil {
		name, err := v.captureMise(tree, pr.Tools, miseTarget)
		if err != nil {
			return nil, err
		}
		req.Tools = &plan.ProjectTools{Manifest: name, Lock: "mise.lock", Versions: []plan.ToolVersion{}}
		for _, tool := range v.tools {
			req.Tools.Versions = append(req.Tools.Versions, plan.ToolVersion{Tool: tool.Name, Requested: tool.Requested, Locked: tool.Locked, TargetResolved: "unknown"})
			if !strings.HasPrefix(tool.Name, "http:") {
				v.block("locked backend has no verified execution path")
			}
		}
		v.misePin = m.MiseSHA256
		if v.misePin == "" {
			v.block("operator image does not pin the mise binary")
		}
	}
	if pr.Setup != nil {
		var err error
		if rel, inside := relInside(scope.root, scope.gitDir); inside && rel != "." {
			tree.blocked = append(tree.blocked, strings.ToLower(rel))
		}
		v.setup, err = tree.capture(pr.Setup.Inputs)
		if err != nil {
			return nil, fmt.Errorf("paddock.toml: setup.inputs: %w", err)
		}
		v.argv = slices.Clone(pr.Setup.Command)
		req.Setup = &plan.ProjectSetup{Inputs: displayPaths(pr.Setup.Inputs)}
	}
	if pr.Botfiles != nil {
		if p.Claude.Enabled {
			worker, err := recipeDigest(p.Image.Layers, true)
			if err != nil {
				v.block("operator worker image recipe identity is unavailable")
			} else {
				v.workerRecipe = worker
			}
		} else {
			v.workerRecipe = v.recipe
		}
		req.Botfiles = &plan.ProjectBotfiles{Bundle: pr.Botfiles.Bundle, Adapter: o.Adapter}
		if err := v.captureBundle(p, prof, pr.Botfiles.Bundle, o.Adapter, r.Home); err != nil {
			return nil, err
		}
	} else if o.Adapter != "" {
		return nil, errors.New("--adapter requires a project botfiles request")
	}
	if err := tree.revalidate(); err != nil {
		return nil, err
	}
	if now, err := gitPath(scope.root, "--absolute-git-dir"); err != nil || now != scope.gitDir {
		return nil, errors.New("project Git directory changed during capture")
	}
	v.view.Prepare.Digest = v.fingerprint()
	return v, nil
}

func displayPaths(paths []string) []string {
	if paths == nil {
		return nil
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if strings.ContainsAny(p, "@:") {
			out = append(out, "(redacted path)")
		} else {
			out = append(out, p)
		}
	}
	return out
}

func (v *Review) captureMise(tree *projectTree, cfg *config.ProjectTools, target string) (string, error) {
	name := ""
	if cfg.Manifest != nil {
		name = *cfg.Manifest
		var err error
		v.mise, err = tree.document(name)
		if err != nil {
			return "", fmt.Errorf("%s: %w", name, err)
		}
	} else {
		for _, candidate := range []string{"mise.toml", ".mise.toml"} {
			data, err := tree.document(candidate)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return "", fmt.Errorf("%s: %w", candidate, err)
			}
			if name != "" {
				return "", errors.New("paddock.toml: tools.manifest required when both mise filenames are present")
			}
			name, v.mise = candidate, data
		}
		if name == "" {
			return "", errors.New("paddock.toml: tools requires a checkout-root mise.toml or .mise.toml")
		}
	}
	var err error
	v.lock, err = tree.document("mise.lock")
	if err != nil {
		return "", fmt.Errorf("mise.lock: %w", err)
	}
	v.tools, err = config.DecodeMise(name, v.mise, v.lock, target, v.network.Hosts)
	if err != nil {
		return "", err
	}
	return name, nil
}

func projectTarget(engine, arch string) (target, mise string) {
	if engine == config.EngineAppleContainer {
		arch = "arm64"
	}
	switch arch {
	case "amd64":
		mise = "linux-x64"
	case "arm64":
		mise = "linux-arm64"
	default:
		return "unknown", ""
	}
	return "linux/" + arch, mise
}

func recipeDigest(layers []plan.ImageLayer, claude bool) (string, error) {
	tag, err := imgtag.Hash(images.BaseDockerfile, "", "")
	if err != nil {
		return "", err
	}
	if claude {
		tag, err = imgtag.Hash(images.ClaudeDockerfile, "", tag)
		if err != nil {
			return "", err
		}
	}
	for _, l := range layers {
		df, err := os.ReadFile(l.Dockerfile)
		if err != nil {
			return "", err
		}
		tag, err = imgtag.Hash(df, l.Context, tag)
		if err != nil {
			return "", err
		}
	}
	return tag, nil
}

func (v *Review) captureBundle(p *plan.Plan, prof *config.Profile, name, adapter, home string) error {
	v.installer = botfiles.Installer()
	if fmt.Sprintf("sha256:%x", sha256.Sum256(v.installer)) != botfiles.Digest {
		return errors.New("botfiles: Paddock installer identity mismatch")
	}
	if adapter != "" && (!config.ValidRef(adapter) || strings.Contains(adapter, "/")) {
		return errors.New("--adapter requires a simple adapter name")
	}
	b, ok := prof.Botfiles[name]
	if !ok {
		v.block("operator profile does not bind the requested botfiles bundle")
		return nil
	}
	dir, err := ExpandHome(b.Path, home)
	if err != nil {
		return errors.New("botfiles: invalid operator bundle path")
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return errors.New("botfiles: cannot resolve operator bundle directory")
	}
	disjoint := func(path string) error {
		overlap, err := hostPathsOverlap(root, path)
		if err != nil || overlap {
			return errors.New("botfiles: bundle must be disjoint from checkout and writable workspace roots")
		}
		return nil
	}
	if err := disjoint(v.scope.root); err != nil {
		return err
	}
	for _, mount := range p.Mounts {
		if !mount.ReadOnly {
			if err := disjoint(mount.Host); err != nil {
				return err
			}
		}
	}
	tree, err := openTree(root)
	if err != nil {
		return fmt.Errorf("botfiles: open bundle: %w", err)
	}
	defer tree.root.Close()
	names, err := namesOf(tree.root)
	if err != nil {
		return err
	}
	v.bundle, err = tree.capture(names)
	if err != nil {
		return fmt.Errorf("botfiles: snapshot bundle: %w", err)
	}
	if err := tree.revalidate(); err != nil {
		return err
	}
	check, err := openDirectory(root)
	if err != nil {
		return err
	}
	defer check.Close()
	currentNames, err := namesOf(check)
	if err != nil || !slices.Equal(names, currentNames) {
		return errors.New("botfiles: bundle changed during capture")
	}
	e := newDigest("paddock/botfiles-bundle")
	e.tree(v.bundle)
	v.bundlePin = e.sum()
	if v.bundlePin != b.Digest {
		return errors.New("botfiles: bundle SHA-256 does not match operator pin")
	}
	return checkBundle(v.bundle, adapter)
}

func checkBundle(tree []treeRecord, adapter string) error {
	var roots = []string{"shared"}
	if adapter != "" {
		roots = append(roots, "harnesses/"+adapter)
	}
	found := map[string]bool{}
	targets := map[string]treeRecord{}
	for _, rec := range tree {
		if strings.EqualFold(rec.path, "install.py") {
			return errors.New("botfiles: bundle cannot supply the Paddock installer")
		}
		for _, root := range roots {
			if rec.path == root && rec.directory {
				found[root] = true
			}
			rel, ok := strings.CutPrefix(rec.path, root+"/")
			if !ok {
				continue
			}
			key := strings.ToLower(rel)
			if prev, dup := targets[key]; dup && (!rec.directory || !prev.directory || prev.path != rel) {
				return errors.New("botfiles: selected files have conflicting destinations")
			}
			targets[key] = treeRecord{path: rel, directory: rec.directory}
		}
	}
	for _, root := range roots {
		if !found[root] {
			return errors.New("botfiles: missing shared tree or selected adapter")
		}
	}
	return nil
}

// Sources tracks ownership, not data from the files.
func (r *Resolver) sources(p *plan.Plan, profile *config.Profile, chain []LoadedSpec, selection string, o Options) map[string]string {
	prof := r.Root.ProfilePath(p.Profile)
	out := map[string]string{"profile": prof, "engine": prof, "spec": selection, "workspace": "current directory", "workdir": "current directory within workspace, otherwise workspace", "phase": "default: run", "limits": "engine defaults", "network.policy": "default: none"}
	maps.Copy(out, p.Sources)
	if o.Workspace != "" {
		out["workspace"] = "--workspace"
	}
	if o.Phase != "" {
		out["phase"] = "selected: " + p.Phase
	}
	if profile.Network.Policy != "" {
		out["network.policy"] = prof
	}
	if profile.Limits.CPUs != 0 {
		out["limits.cpus"] = prof
	}
	if profile.Limits.Memory != "" {
		out["limits.memory"] = prof
	}
	if profile.Workspace.Mode == "" {
		out["workspace.mode"] = "default: ro"
	} else {
		out["workspace.mode"] = prof
	}
	for k := range profile.Env {
		out["env."+k] = prof
	}
	for i, s := range chain {
		path := r.Root.SpecPath(s.Ref)
		out[fmt.Sprintf("spec_chain.%d", i)] = path
		if s.Spec.Image.Dockerfile != "" {
			out["image."+s.Ref] = path
		}
		if s.Spec.Image.MiseSHA256 != "" {
			out["image.mise_sha256"] = path
		}
		for k := range s.Spec.Env {
			out["env."+k] = path
		}
		for k := range s.Spec.Egress {
			out["network.egress."+k] = path
		}
	}
	if p.Project != nil {
		out["project"] = config.ProjectFile
		req := p.Project.Requirements
		if req.Botfiles != nil {
			out["project.requirements.botfiles"] = prof
		}
		if (req.Tools != nil || req.Setup != nil) && len(profile.Network.Setup) > 0 {
			out["project.prepare.allowed_hosts"] = prof
		}
	}
	return out
}
