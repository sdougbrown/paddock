# Configuration reference

A profile controls what a command can access. A project spec supplies the image layers, environment, and named egress sets that the profile can select. Use [the walkthrough](profiles.md) to build a profile and spec, and see [Remote placement](remote.md) for homelab SSH and Boxery examples.

## Config root and spec selection

paddock chooses the first nonempty location:

1. `PADDOCK_CONFIG_DIR`
2. `$XDG_CONFIG_HOME/paddock`
3. `~/.config/paddock`

Paths in `PADDOCK_CONFIG_DIR` can be relative to the caller's current directory. The root is operator-owned, including any files it references.

```text
<root>/
  profiles/<role>.toml
  projects/<owner>.toml
  projects/<owner>/<repo>.toml
  images/...                  # optional Dockerfiles and build contexts
  claude/...                  # optional managed-settings JSON
```

Profile names and spec reference components start with an American Standard Code for Information Interchange (ASCII) letter or digit. Letters, digits, `.`, `_`, or `-` follow; `..` is forbidden.

A spec reference has one or two components. Unknown TOML keys are errors. Host hooks are not supported in profiles or specs.

Selection order:

1. Explicit `--spec`.
2. The workspace's Git `origin`, if its URL yields `owner/repo` and that spec exists.
3. The profile's `default_spec`.

A matching spec that exists but is invalid is an error, not a fallback. If none is selected, resolution fails. A writable workspace can change the origin, so pass `--spec` explicitly from unattended callers.

Repository-committed specs are not loaded in v1. The resolver rejects egress sets and managed settings in a repository-trust spec and requires it to extend an operator-trust spec. It does not restrict image layers, setup fields, or `context.readonly`; see [Security](../SECURITY.md).

## Profile keys

All defaults below apply when the key is omitted. `engine` is required unless the host's default engine is enough: omitted or `"auto"` picks the node's engine.

| Key | Type and default | Validation and effect |
| --- | --- | --- |
| `engine` | string; `"auto"` | `"apple-container"`, `"podman"`, `"docker"`, `"bwrap"`, `"ssh"`, `"boxery"`, or `"auto"`. Empty or `"auto"` resolves at run time: `--engine` wins, then `PADDOCK_ENGINE`, then the OS default (`apple-container` on macOS, `podman` on Linux). A concrete value pins the engine on every host; `--engine` overrides it for one command. Bubblewrap uses host tools and supports only `host` and `none` network policies and no resource limits, whatever way it is selected. |
| `default_spec` | string; empty | Valid spec reference. Used only after origin selection fails. |
| `workspace.mode` | string; `"ro"` | `"ro"` or `"rw"`. Mounts the workspace at the same path in the guest, read-only or read-write in both phases. Setup requires `"rw"`. |
| `workspace.readonly` | array of strings; `[]` | Relative paths inside the workspace. Each must resolve to an existing directory inside it, including after symlink resolution. Mounts each at its host path read-only, even when the workspace is writable. |
| `workspaces.<name>.path` | string; required per named workspace | Absolute or `~/` path to an existing directory. Run phase only. See [Multiple workspaces](#multiple-workspaces). |
| `workspaces.<name>.mode` | string; `"ro"` | `"ro"` or `"rw"`, independent of the primary workspace. |
| `workspaces.<name>.readonly` | array of strings; `[]` | Same rules as `workspace.readonly`, relative to this named root. |
| `mounts.readonly` | array of strings; `[]` | Absolute host paths or `~/` paths. Mounts each read-only at the same guest path. A path cannot equal or contain any mounted workspace. |
| `network.policy` | string; `"none"` (`"host"` for SSH and Boxery) | `"allowlist"`, `"none"`, or `"host"`; see below. |
| `network.run` | array of strings; `[]` | Names of spec egress sets for the run phase. With `allowlist`, at least one set and at least one resulting host are required. |
| `network.setup` | array of strings; `[]` | Names of spec egress sets for setup, subject to the same allowlist requirements. |
| `env.<NAME>` | string; absent | Literal, `file:<absolute-or-~/path>`, or `env:<host-variable>`. See [Environment](#environment). |
| `limits.cpus` | integer; `0` | Nonnegative. A positive value is passed to `container run`; zero leaves the engine default. |
| `limits.memory` | string; empty | Digits followed by `K`, `M`, or `G`, case-insensitive, such as `"6G"`. Passed to `container run`; empty leaves the engine default. |
| `claude.seed_files` | array of strings; `[]` | Absolute or `~/` host **file paths**, copied into guest `~/.claude/` by basename at launch. Basenames must be unique. Run phase only. At launch, a seed named `settings.json` is rejected when the spec chain has managed settings. |
| `claude.skills` | string; empty | Absolute or `~/` host **directory path**, inside a read-only mount: `mounts.readonly`, `context.readonly`, `workspace.readonly`, or a workspace with mode `"ro"`. Guest `~/.claude/skills` is a symlink to that same path. No symlink can intervene below the covering mount. Run phase only. |
| `claude.agents` | string; empty | Same rules as `claude.skills`; links guest `~/.claude/agents`. |
| `botfiles.source` | string; required in `[botfiles]` | Absolute or `~/` path to a portable Botfiles directory. Run phase only. |
| `botfiles.adapter` | string; empty | Legacy single-harness selection: a name under `harnesses/` when the source has no `botfiles.toml`. Override it with `paddock plan --adapter` or `paddock run --adapter`. Mutually exclusive with `harnesses`. |
| `botfiles.harnesses` | array of strings; `[]` | Harness names resolved through `botfiles.toml`, in declared order. A `--adapter` flag replaces the whole list for one run. Requires `botfiles.toml` at `source`. |
| `botfiles.variant` | string; empty | `[variants.<name>]` applied last, overriding destinations and appending compose sources. Requires `botfiles.toml`. |
| `botfiles.skill_sets` | array of strings; `[]` | Task-scoped narrowing: replaces every layer's skill-set list for this run. Requires `botfiles.toml`. |

Mount paths cannot contain `:` or target paddock-managed guest paths under `/opt/paddock`, `/run/paddock`, `/run/paddock-secrets`, or `/run/paddock-log`. The engine also reserves its transcript and managed user-settings mount paths. Do not assume a read-only mount makes other mounts read-only.

## Boxery runs

Install the Boxery CLI and configure a VM pool. Only the engine setting is required:

```toml
engine = "boxery"

[boxery]
host = "pool" # omit to use the Boxery default host
ttl = "30m"   # 1m to 8h
wait = "60s"  # 0 to fail immediately if the pool is busy
workdir_root = "/tmp/paddock-remote"
```

Durations are passed in whole seconds. The VM needs Git, tar, a POSIX shell and the worker toolchain. It uses its own network (host policy only). No local CPU or memory limits, setup, verify, named workspaces or extra mounts. Boxery manages the lease's SSH key.

Sync is one-way. Request `--export-patch changes.patch` or `--export out:./artifacts` before the VM resets on release. A shared instance leases one VM and syncs once. Each active worker renews the lease every third of its TTL. Idle instances do not renew: keep `idle_ttl` well below the lease TTL or leave it zero to release on last exit.

## SSH runs

```toml
engine = "ssh"

[remote]
host = "user@builder" # required; an SSH config alias also works
runtime = "auto"       # default: prefer docker, then podman; or pin either name
port = 2222            # omitted or 0 uses the SSH default
identity_file = "~/.ssh/build" # optional
workdir_root = "/tmp/paddock-remote" # default; absolute remote path
ssh_options = ["Compression=yes"] # optional OpenSSH -o values, without -o
```

Use a trusted non-root Linux account with noninteractive SSH, `sh`, `tar`, Git and Docker or rootless Podman. The account must own `workdir_root` (0700). There is no host execution fallback. SSH supports container network policies (default `host`), CPU and memory limits, `[claude]` and fresh-run `--verify`. No `setup`, named workspaces or extra host mounts. Put only non-secret options in the profile; connection settings appear in plans and instance metadata.

At a Git root with HEAD, paddock transfers HEAD history, tracked edits and non-ignored untracked files. Other directories transfer the whole tree. Each worker gets a private home. `--instance` reuses the remote checkout through `idle_ttl`; local snapshot changes require a different key or stopping the instance.

For both SSH and Boxery, `--export-branch NAME` imports commits since the snapshot into a **new** local branch, without checkout. No commits or an existing branch is an error. On `plan` and `run`, `--export-patch FILE` selects the remote binary Git diff against HEAD (including initial tracked edits). Repeat `--export REL:DIR` to extract each selected workspace-relative path under a local directory, preserving `REL`. Use fresh destinations; existing files are not overwritten by `--export`. Without exports the local checkout is untouched.

## Shared instances

`plan --instance <key>` shows the compatibility fingerprint. `run --instance <key>`
starts or joins a group of workers with the same profile, workspace, mounts,
image, Claude settings, network, limits and tools. Commands and homes stay private;
workspace edits are visible to all workers. Setup does not accept `--instance`.
Keys start with an ASCII letter or digit, may also contain `.`, `_` and `-`, and
must not contain `..` or exceed 64 bytes.

```toml
[instance]
allow_shared_write = false
idle_ttl = "0s"
```

Set `allow_shared_write = true` to permit writable mounts, including named workspaces.
`idle_ttl` is a non-negative Go duration. By default the last worker tears down
the instance immediately. With `idle_ttl = "5m"`, `podman`, `docker`, and
`apple-container` keep the shared container running for up to five idle minutes.
A compatible worker reuses it with a fresh home. The timer restarts when the
last worker exits again. A one-shot process stops the container at expiry.
`bwrap` uses separate namespaces and retains only the compatibility metadata;
joining or listing checks expiry.

Use `paddock instance ls` for JSON status, including worker counts and idle times.
`paddock instance stop <key>` or `paddock instance stop --all` stops containers
or signals bwrap workers and removes instance state without waiting for expiry.

## Portable Botfiles

Point a profile at the [example layout](../examples/botfiles/README.md):

```toml
[botfiles]
source = "~/paddock/examples/botfiles"
adapter = "poo"
```

Paddock copies `shared/` and, if selected, `harnesses/<adapter>/` directly into the worker's private `$HOME` before running the command. No Python installer or source mount is needed. Source trees may contain only directories and regular files. Paths cannot overlap between the two trees or replace existing files, symlinks, or mounts in the worker's home. Directories and executable files use mode `0700`; other files use `0600`.

### `botfiles.toml` manifests

A source holding `botfiles.toml` resolves through the manifest instead, so one profile can install several harnesses, a work/personal variant, and a narrowed skill set:

```toml
[botfiles]
source = "~/.botfiles"
harnesses = ["poo", "claude", "opencode"]
variants = ["personal", "cloud"] # or single variant = "work"
skill_sets = ["review"] # optional; replaces every layer's skill-set list
```

Paddock resolves `[shared]`, then the selected harnesses in order, then each selected variant in order, and copies the result into the worker's private `$HOME`. Composed JSON and TOML (`[[*.compose]]`) are rebuilt from their declared sources as real files, expanding `{HOME}` to the worker's guest `$HOME` when `expand_home = true`; `preserve_existing`, `local_overlay`, and `[workstation]` entries or hooks are skipped so workers get deterministic, hook-free configs. Any load or resolve error — an unknown harness, variant, or skill set — fails the run rather than installing part of the selection.

Variant, `skill_sets`, and multiple harnesses need `botfiles.toml`; without one, paddock keeps the `shared/` + `harnesses/<adapter>/` walk and refuses that selection.

The manifest's `[tools]`, harness `tools`, and variant `tools` tables merge into a mise document that paddock installs into its own cache, `~/.cache/paddock/agent-tools/<target>/<hash>`, mounted read-only at `/var/cache/paddock/agent-tools` and prepended to `PATH`. That cache is separate from a project's `paddock.toml` toolchain, so changing a project's Node version never reinstalls `poo`, `claude`, or `opencode`. Remote engines skip the agent toolchain and install tools on the target host.

## Multiple workspaces

For a cross-repo change, put the additional directories in an operator profile such as `profiles/cross-repo.toml`:

```toml
engine = "bwrap"
default_spec = "dev"

[workspace]
mode = "rw"

[workspaces.api]
path = "~/Code/api"
mode = "rw"
readonly = ["fixtures"]

[workspaces.library]
path = "~/Code/library"

[workspaces.worktrees]
path = "~/Code/_wt"
mode = "rw"
```

With an existing `projects/dev.toml` (an empty file works), inspect the resolved paths before launching:

```sh
paddock plan --profile cross-repo --workspace ~/Code/frontend -- bash
paddock run --profile cross-repo --workspace ~/Code/frontend -- bash
```

The primary workspace still determines the working directory and spec selection. `setup` mounts only the primary workspace and its usual supporting mounts. A run adds each named directory at its resolved host path, in name order. Names start with an ASCII letter or digit and may also contain `.`, `_` and `-`. Workspace roots must be disjoint after resolving symlinks. Each directory must already exist, including protected subdirectories.

These are live checkouts. A reviewer sees uncommitted edits in the selected tree. The caller creates and selects any Git worktrees. For a linked worktree, make the originating repository's Git metadata available at its original path too. Read-only metadata permits inspection; creating worktrees and committing require write access. Scope the worktree parent to the directories this worker should control.

Use canonical paths for named roots. Paddock expands `~` and rejects `..` components and symlinks in the remaining path. Named roots cannot overlap the operator config root, selected profile and spec files, `~/.cache/paddock`, `~/.local/state/paddock`, `~/.claude`, `~/.claude.json`, or a relocated transcript directory. Paddock checks the symlinks used to reach these paths. Entries in a named workspace’s `readonly` list must resolve to directories strictly below its root.

## Network policies

* `allowlist` redirects guest TCP port 443 to a separate Server Name Indication (SNI) proxy. The proxy checks the exact TLS server name and resolves it through the pinned resolver. Only the proxy uid can use DNS; paddock writes allowlisted names to the guest's `/etc/hosts`. Direct DNS tools that bypass hosts, such as `dig`, do not get answers. Other ports, direct IP traffic and IPv6 are blocked. Encrypted Client Hello (ECH) is refused because it hides the server name.
* `none` allows loopback traffic only.
* `host` does not install guest network restrictions. It does not mean the workspace is mounted read-write, nor does it turn the VM into the host.

`network.policy` applies to both setup and run. With `allowlist`, the selected phase needs at least one egress set: `network.setup` for setup, or `network.run` for run. An empty list produces `allowlist policy needs at least one egress set`. For networked setup followed by an offline run, use an `allowlist` profile for `paddock setup` and a separate `none` profile for `paddock run`. See [Offline tests for a Go module](profiles.md#offline-tests-for-a-go-module).

`network.run` and `network.setup` are ignored for policies other than `allowlist`. Set names start with an ASCII letter or digit, followed by letters, digits, `.`, `_`, or `-`. A set must exist in the selected spec chain. Hosts are unioned and deduplicated. An allowed service can still receive data from the guest; see [Security](../SECURITY.md).

## Environment

Environment names follow `[A-Za-z_][A-Za-z0-9_]*`. A profile and its spec chain cannot define the same name. Spec values must be literals; neither `file:` nor `env:` is allowed in a spec. Prefixes are recognized at the start of a value, so a value beginning with either prefix is not a literal.

Literal values in profile and spec `[env]` apply to both phases. For a variable needed only during setup, wrap the setup command in a shell instead of setting it in `[env]`:

```toml
[setup]
command = ["sh", "-c", "GOMODCACHE=/var/cache/paddock/gomod go mod vendor"]
```

A profile's `file:` source reads a host file at launch and trims surrounding whitespace. It rejects an empty value, interior whitespace, and control characters. `env:` reads a named host environment variable at launch; it must be nonempty and contain no line breaks.

The plan includes source references, not secret values. paddock handles resolved secrets in four steps:

1. paddock writes them to a temporary per-run file.
2. paddock mounts the file into the guest.
3. Guest init reads and unlinks the file.
4. Guest init passes the values in the command's environment.

Secrets are not passed in command arguments or init config. Setup receives literal values only, not `file:` or `env:` credentials. The engine also passes through nonempty `TERM`, `COLORTERM`, and `LANG` unless the plan sets them.

## Spec keys

Spec files are operator-owned. Paths for image and managed-settings files are relative to the config root, not the spec file. Absolute paths and paths that escape the root are rejected.

| Key | Type and default | Validation and effect |
| --- | --- | --- |
| `extends` | string; empty | A valid parent spec reference. Parent files must exist; cycles are errors. Layers merge parent first. |
| `image.dockerfile` | string; empty | Config-root-relative Dockerfile path. Adds an image layer over the preceding layer. Declare `ARG PADDOCK_PARENT` before the first `FROM` and use `FROM ${PADDOCK_PARENT}` for the final stage. |
| `image.context` | string; empty | Config-root-relative build context; defaults to the Dockerfile's directory. Cannot be set without `image.dockerfile`. |
| `egress.<set>` | array of strings; absent | Exact DNS hostnames. No wildcards, IP literals, numeric top-level domains, `.invalid`, or `.localhost`. Names are compared case-insensitively without a trailing dot. Labels are 1–63 bytes; the full normalized name is at most 253 bytes. |
| `setup.command` | array of strings; `[]` | Command and arguments, executed directly in the guest during setup. Required for `paddock setup`. A spec file that sets `cache_key` or `cache_dir` must set `command` in the same file. No shell parsing occurs unless you explicitly invoke a shell. |
| `setup.cache_key` | string; empty | Relative path to an existing regular file of at most 64 MiB, resolved against the working directory (see [Setup cache](#setup-cache)). Its resolved symlinks must remain inside the working directory. Set together with `cache_dir` for setup. |
| `setup.cache_dir` | string; empty | Clean absolute guest path strictly under `/var/cache/paddock/`, not overlapping any other mount. Set together with `cache_key` for setup. Only setup mounts this cache read-write. |
| `context.readonly` | array of strings; `[]` | Absolute or `~/` host paths, mounted read-only at the same guest paths, with the same restrictions as profile `mounts.readonly`. This is not the image build context. |
| `claude.managed_settings` | string; empty | Config-root-relative path to a JSON object. Selects Claude compatibility in both phases. Only runs install the merged settings as managed settings and read-only user settings. |
| `env.<NAME>` | string; absent | Literal environment value for both phases. Name rules match profile environment names. |

A child adds to its parent: it cannot redefine an egress set, environment name, or setup field. Managed-settings objects merge recursively; arrays union with parent entries first, and conflicting scalar values or types fail. Multiple image layers build in chain order. Specs cannot add arbitrary writable mounts, credentials, or host hooks.

## Image layers

The base image uses `node:22.15-bookworm-slim`. It installs Git, Python 3, nftables, iproute2, certificate authority (CA) certificates and procps, and enables Corepack. A spec layer can install more packages with `apt-get install` at build time. Image builds run on the host, outside the guest egress policy.

Multi-stage Dockerfiles can copy tools from another image, provided the final stage uses the paddock parent. For example:

```dockerfile
ARG PADDOCK_PARENT
FROM golang:1.26 AS gotool
FROM ${PADDOCK_PARENT}
COPY --from=gotool /usr/local/go /usr/local/go
ENV PATH="/usr/local/go/bin:${PATH}"
```

paddock builds `paddock/base:<hash12>`, then the optional `paddock/claude:<hash12>` compatibility layer, then each spec layer in chain order. It passes the previous image tag as the build argument `PADDOCK_PARENT`. Spec layers built with Claude use the `paddock/claude/` prefix so that switching environments keeps both caches. A plain layer's tag is `paddock/<lowercased spec, "/" as "-">-<ref8>:<hash12>`:

- `ref8` is the first 8 hex digits of the sha256 of the spec reference as written. Specs whose names differ only by case or by `/` versus `-` therefore keep separate repositories.
- `hash12` is the first 12 hex digits of a sha256 over the Dockerfile bytes, the build context tree, and the parent tag.

The tree hash covers relative paths, modes, and file contents. A symlink inside the context is hashed by its target path, not by the content it points at. A symlinked context directory is resolved first. The base hash covers only the base Dockerfile.

A layer whose tag exists is not rebuilt. After the chain is built or reused, paddock removes other tags of `paddock/base` and of the chain's layer repositories. Other images are left alone, and an image in use by a running container stays.

## Setup cache

`paddock setup` mounts a host cache directory read-write at `setup.cache_dir`:

```text
~/.cache/paddock/<spec ref>/<hash16>
```

- `<spec ref>` is the selected spec reference as written, with `/` as a directory separator.
- `<hash16>` is the first 16 hex digits of the sha256 of the `setup.cache_key` file.

The key file resolves against the guest working directory. That directory is the caller's current directory when it is inside the workspace, and the workspace root otherwise. From a subdirectory, the key is that subdirectory's file.

The cache is shared per spec and key file across workspaces. A cache hit does not skip the setup command. Run-phase commands do not mount the cache.

Dependencies stored only under `cache_dir` are invisible during run. Setup must leave what the run needs in the workspace. Examples are `node_modules` from `npm ci`, `vendor/` from `go mod vendor` with `GOFLAGS=-mod=vendor` during run, and a project-local virtualenv. See the [Go walkthrough](profiles.md#offline-tests-for-a-go-module).

To clear all caches for a spec, remove `~/.cache/paddock/<spec ref>`.

The cache is shared across workspaces, and a killed setup can leave a mixed cache while its VM stops. Use install commands that check cached packages against lockfile checksums, and do not share a spec's cache between trusted and untrusted workspaces. See [the cache risks](../SECURITY.md) before using it with untrusted workspaces.

- `<cache dir>.complete` marks a finished setup. paddock removes it before each setup run and creates it only when the command exits 0. A hit means the marker existed before this run.
- Setups for the same cache serialize on an exclusive flock of `<cache dir>.lock`, held until the setup run ends.
- `setup.cache_dir` is a clean absolute guest path strictly under `/var/cache/paddock/`. It cannot equal, contain, or lie under another plan mount.
- Setup uses the profile's `workspace.mode`. A profile whose workspace is `"ro"` cannot run setup.

## Plan output

`paddock plan` prints the resolved plan as JSON without starting a VM. Optional fields can be absent.

| JSON field | What to check |
| --- | --- |
| `profile`, `spec`, `spec_chain` | Selected profile and spec, and the spec chain. |
| `engine`, `phase` | Engine and selected `run` or `setup` phase. |
| `workspace`, `workdir` | Workspace and working directory paths. |
| `image.layers` | Spec layers in order; each has `spec`, `dockerfile`, and `context`. The base image is implicit. |
| `mounts` | Each mount's `host`, `guest`, and `read_only` fields. Additional workspace roots also have `workspace`, the profile's name for that root. |
| `env` | Each variable's `name` and `source`; literals have `value` (omitted when empty), while file and environment sources have `ref`, not secret values. |
| `network` | `policy`, selected `sets`, and resolved `hosts` for the phase. |
| `setup` | When present, `command` and optional `cache_key_file`, `cache_dir`, and `cache_host`. `cache_host` is set only for setup. |
| `limits` | `cpus` and `memory`. |
| `claude` | `enabled` indicates compatibility selection. `seed_files` and optional `managed_settings`, `skills`, and `agents` describe run-only state. |
| `argv` | Command and arguments. |

## Verify checks

`paddock run --verify` checks dropped privileges and the read-only and writable mounts under every policy. Its network checks depend on the policy:

| Policy | Network checks |
| --- | --- |
| `allowlist` | Firewall flush and proxy signal are refused. Protected name-resolution files refuse writes. Pinned and external DNS are refused. Unlisted names do not resolve. Denied hosts, raw IPs, other ports and IPv6 are refused. An allowed host connects through the proxy. |
| `none` | Firewall flush, IPv4 egress, IPv6 and external DNS are refused. Protected name-resolution files refuse writes. Pinned DNS is refused and unlisted names do not resolve. |
| `host` | No network probes apply. |

These checks are not a guarantee against every escape or data leak. See [Security](../SECURITY.md).

## Claude Code state

By default paddock prepares a home without Claude configuration or a host transcript mount. To opt in, include a `[claude]` table in the profile (even empty), or select a spec chain that declares `claude.managed_settings`. The command name and environment variables do not select compatibility. To run without it, use a profile and spec chain with neither declaration.

On the container engines, opting in adds Claude Code 2.1.303 before project layers. Setup and run use the same image chain. Bubblewrap uses the host toolchain, so install the CLI on the host if needed. Setup never stages onboarding, settings, skills or transcripts.

For an opted-in run:

- It seeds `~/.claude.json` with onboarding completion and trust for the selected working directory.
- Only a profile with `[claude]` maps the transcript directory for that working directory read-write to the corresponding host `~/.claude/projects/` directory. A spec alone keeps transcripts in the disposable home. Treat transcripts as untrusted input.
- Seed files are copied, not mounted; skills and agents are symlinks into read-only mounts.

These conveniences do not provide an agent permission boundary; mounts, credentials, and network policy do.

Turn Claude Code's own sandbox off for commands that run in paddock: set `sandbox.enabled` to `false` in the spec's managed settings. paddock's mounts, egress policy, dropped privileges, and the caller's permission hook are the boundary. Claude Code's Linux sandbox needs bubblewrap and socat, which paddock images do not ship. It also cannot mount a fresh `/proc` in the guest.
