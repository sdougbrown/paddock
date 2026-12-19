# paddock

Run one command in an Apple `container` VM, a rootless Podman or Docker container, or a bubblewrap
namespace, on a trusted SSH host, or in a leased Boxery VM. Existing rootful Podman use remains available with explicit `PADDOCK_PODMAN_SUDO=1`.

**Claude Code is opt-in.** If you relied on the bundled CLI or host transcript sharing, add `[claude]` to your profile. An empty table is enough. Specs with `claude.managed_settings` enable the CLI without granting host transcript access. See [Claude Code state](docs/config.md#claude-code-state) and the [portable configuration starter](examples/botfiles/README.md).

To inspect a plan without starting a VM, run this from a checkout of paddock:

```sh
make build
mkdir -p /tmp/paddock-example/repo
PADDOCK_CONFIG_DIR="$PWD/internal/resolve/testdata/root" bin/paddock plan \
  --profile fixer --spec afresh --workspace /tmp/paddock-example -- claude
```

The fixture profile mounts the `repo` subdirectory read-only. The command prints JSON; it does not run Claude. For your own configuration, start with the [profile walkthrough](docs/profiles.md), use the [configuration reference](docs/config.md) for all keys and defaults, and see [Remote placement](docs/remote.md) for homelab SSH, Boxery pools, and Avenor placements. Read [Security](SECURITY.md) for the threat model and residual risks.

## Install

### Homebrew (macOS)

```sh
brew install sdougbrown/tap/paddock
```

### mise (macOS)

```sh
mise use -g github:sdougbrown/paddock
```

### GitHub Releases

Download the latest release archive and extract it into a directory on `PATH`:

```sh
gh release download --repo sdougbrown/paddock --pattern paddock_darwin_arm64.tar.gz
mkdir -p ~/.local/bin
tar -xzf paddock_darwin_arm64.tar.gz -C ~/.local/bin
```

The binaries are not notarized. `gh` and `curl` downloads carry no quarantine attribute; for an archive downloaded in a browser, run `xattr -d com.apple.quarantine ~/.local/bin/paddock` before the first run. The archive includes `paddock-init`, the Linux guest entrypoint. paddock looks for it beside its own executable; set `PADDOCK_INIT` to use another path.

## Commands

`plan`, `run`, and `setup` take `--profile <name>` (required), `--spec <ref>` (otherwise selected from Git origin or the profile default), `--workspace <dir>` (default: current directory), and `--engine <name>` (override the sandbox engine: `apple-container`, `podman`, `docker`, `bwrap`, `ssh`, or `boxery`; otherwise the profile's `engine`, `PADDOCK_ENGINE`, or the host default). Put flags before `--` and the command.

- `paddock plan [flags] [-- command ...]` prints the resolved plan as JSON. `--phase run|setup` defaults to `run`; a setup plan takes no command.
- `paddock run [flags] -- command ...` starts the command. `--verify` runs isolation checks instead and takes no command.
- `paddock setup [flags]` runs the resolved setup command; it takes no command argument and needs a writable workspace.
- `paddock trust [--workspace <dir>] [--revoke]` approves the current project files or removes approval.
- `paddock version` prints the version.
- `paddock schema` prints paddock's command surface as one JSON document, in the [`cli-contract`](https://github.com/sdougbrown/cli-contract) v1 schema-document shape, so a consumer can read the surface as data instead of parsing help text.

`paddock --help` (or `-h`, or bare `paddock`) lists the commands; `paddock <command> --help` lists a command's flags. `plan` does not start a VM; `run` and `setup` do.

For a [Boxery pool](docs/config.md#boxery-runs), set `engine = "boxery"`. Paddock leases a VM, syncs the checkout one way, and retrieves requested exports before release resets the VM.

For [SSH runs](docs/config.md#ssh-runs), set `engine = "ssh"` and `[remote] host` in the profile. Docker or rootless Podman runs the snapshot on the SSH host. Use `--export-branch review/work` to import new commits without push credentials. Nothing is copied back unless requested: `--export-patch changes.patch` saves tracked changes and `--export out:./artifacts` copies `out` into `./artifacts`.

Use `--instance <key>` with `plan` or `run` to group compatible workers on
`podman`, `docker`, `apple-container`, `bwrap`, `ssh`, or `boxery`.
Each gets a private home. Writable mounts require `allow_shared_write = true`
in the profile's [`[instance]` section](docs/config.md#shared-instances).
Set `idle_ttl = "5m"` there to keep a container available for reuse for five
minutes after the last worker exits. Bwrap retains only the instance metadata.
`paddock instance ls` lists workers by instance; `paddock instance stop <key>`
or `paddock instance stop --all` stops them.

## Project manifests

A workspace-root `paddock.toml` can supply project defaults without an operator spec:

```toml
version = 1
tools.node = "22"
setup.command = ["npm", "ci"]
```

Use `mise = "mise.toml"` or `mise = ".mise.toml"` instead of inline tools to use an existing config.
`workspace.readonly` adds workspace subdirectories. `[env]` adds literal, non-secret values.
Conflicting env names and setup commands are errors. Review the files before approving them.
The profile's `project_trust` defaults to `"prompt"`; `"deny"` refuses projects and `"auto"` skips approval.
Non-interactive launches need prior approval under `"prompt"`. `plan` never prompts.

On the first `run` or `setup`, mise installs tools using setup network access. Bwrap needs mise on
the host PATH. Subsequent launches mount the cached tools read-only and prepend their bins to PATH.

## Troubleshooting

- **Claude stops at “Managed settings require approval”.** If your organization pushes managed settings, list the host's `~/.claude/remote-settings.json` in the profile's `[claude] seed_files`.
- **Claude's own sandbox fails in the guest.** Set `sandbox.enabled` to `false` in Claude settings. Do not use `CLAUDE_CODE_SUBPROCESS_ENV_SCRUB`: it crashes Claude in the guest because it needs bubblewrap, which cannot mount `/proc` there.
- **`container system status` says “not running”.** It can report that while the service works. Check with `container list`.
- **A memory-heavy run stalls.** This is a known issue at the default memory limit. A run can stop producing output and use no CPU, and `container kill` and `container exec` may also hang. Send SIGTERM to the `paddock run` process, then SIGKILL if it does not exit. After paddock dies, its watchdog attempts to stop and delete the VM. A hung container service can prevent cleanup. Check `container list`. For a Node monorepo test run, try `memory = "4G"` in the run profile's `[limits]`; see [Networked setup, offline run](docs/profiles.md#networked-setup-offline-run).
- **An experimental config edit changed the live config.** If `~/.config/paddock` is a symlink, copy it with `cp -RL` for experiments. Otherwise edits through the symlink land in the live config. Point `PADDOCK_CONFIG_DIR` at the copy.
- **An image disappears during concurrent runs.** An image chain rebuild prunes the chain's other tags. A concurrent run can lose an image before it starts; retry it. See [Security](SECURITY.md) for the image-pruning residual risk.
