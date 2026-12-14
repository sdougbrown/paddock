# Start a portable harness configuration

Copy this directory into your own repository, including the hidden directories. `shared/` mirrors the parts of the home directory every harness should receive. Each directory under `harnesses/` adds files for one harness. For example, `harnesses/poo/.config/poo/settings.toml` becomes `~/.config/poo/settings.toml`.

Try it in an empty home on Linux with Python 3 and the harnesses on `PATH`:

```sh
home=$(mktemp -d)
python3 install.py --target "$home" poo -- poo prompt
python3 install.py --target "$home" opencode -- opencode debug config --standalone
```

Look for `check-change` in the Poo prompt and `checkout-review` in OpenCode's configuration. The optional command runs with `HOME` set to the target. Other environment variables, including explicit XDG paths, still apply.

For a workstation, `python3 install.py --link poo` links individual files into your current home. Keep the source checkout in place. For disposable workers, use the default copy mode. The installer refuses conflicting targets and symlinks in source trees. It skips identical installed files; it never reconciles changed copies or prunes old files. Keep credentials, per-machine settings and session state outside the trees.

## Use with Paddock

Assume the starter lives at `~/.botfiles` on the host. In the Paddock config root, create an empty `projects/dev.toml` and this `profiles/portable.toml`:

```toml
engine = "bwrap"
default_spec = "dev"

[botfiles]
source = "~/.botfiles"
adapter = "poo"
```

From the checkout you want to inspect:

```sh
paddock run --profile portable -- poo prompt
paddock run --profile portable --adapter opencode -- opencode debug config --standalone
```

Paddock copies `shared/` and the selected adapter's files into the worker's disposable home, then runs the command directly. No Python installer or read-only Botfiles mount is needed. Omit `adapter` to copy only `shared/`; `--adapter` overrides the profile for one run. This profile is offline and mounts the workspace read-only; it uses the host toolchain through bubblewrap. Container images need the chosen harness installed separately.

## Use a `botfiles.toml` manifest

A directory with a `botfiles.toml` at its root installs several harnesses, a variant, and a narrowed skill set in one run, and puts the harness CLIs on `PATH` for you:

```toml
[botfiles]
source = "~/.botfiles"
harnesses = ["poo", "claude", "opencode"]
variant = "work"
skill_sets = ["review"] # optional, replaces every layer's skill-set list
```

```sh
paddock run --profile portable -- poo prompt
paddock run --profile portable --adapter claude -- claude -p "summarize this repo"
```

Paddock resolves `[shared]`, then each selected harness in order, then the variant, and copies the result into the worker's disposable home. Composed JSON is rebuilt from its declared sources, so `preserve_existing` and `local_overlay` are skipped and every worker gets the same clean config. The manifest's `[tools]`, harness `tools`, and variant `tools` tables merge into a mise document that Paddock installs into `~/.cache/paddock/agent-tools/` and prepends to `PATH`, so `poo`, `claude`, `opencode`, and `rg` are there without a custom image. That cache is separate from a project's own toolchain, so changing a project's Node version never reinstalls the agent CLIs.

`variant`, `skill_sets`, and more than one harness need `botfiles.toml`. Without one, Paddock keeps the `shared/` + `harnesses/<adapter>/` walk shown above.

## Reuse a tool across disposable homes

For automatic preparation and concurrent launches, see [Prepared tools](../prepared-tools/README.md). The manual recipe below uses only Paddock and mise.

For a tool distributed as a standalone binary, prepare it once in a separate directory you control. For example, put a reviewed `mise.toml` and its `mise.lock` in `/srv/worker-tools`. The manifest describes the versions you want; the lock records the versions and downloads you selected for this platform. Keep `data/` out of version control.

Create `projects/tools.toml`:

```toml
[setup]
command = ["mise", "install", "--locked"]
```

Create `profiles/prepare.toml` for that directory only:

```toml
engine = "bwrap"

[workspace]
mode = "rw"

[network]
policy = "host"

[env]
MISE_TRUSTED_CONFIG_PATHS = "/srv/worker-tools"
MISE_DATA_DIR = "/srv/worker-tools/data"
```

Add this read-only workspace to `profiles/portable.toml`:

```toml
[workspaces.tools]
path = "/srv/worker-tools"
```

If your manifest installs `rg`, run these commands from the project checkout:

```sh
tools=/srv/worker-tools
paddock setup --profile prepare --spec tools --workspace "$tools"
rg=$(paddock run --profile prepare --spec tools --workspace "$tools" -- mise which rg)
paddock run --profile portable --spec dev -- "$rg" --version
```

The worker uses the resolved binary without activating the project's mise configuration. Setup can reuse installed versions even though Paddock reports `no cache`: mise owns the installation directory. To refresh, run `mise lock --bump` in the tool directory, review the diff, then repeat setup and resolve the executable again. Keep old versions while workers still use them.
