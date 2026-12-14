# Remote placement (homelab SSH and Boxery)

Paddock keeps `paddock.toml`, Botfiles, and the command invocation identical across local and remote engines. Moving a workload from your laptop to a homelab box or a cloud VM pool changes only the profile (or Avenor `--placement`).

## How remote runs work

1. **One-way checkout sync.** Before running a command, paddock takes a snapshot of the primary workspace without touching your local working tree or index:
   - Git checkouts transfer `HEAD` (via `git bundle`), tracked staged/unstaged changes (`git diff --binary HEAD`), and non-ignored untracked files (`git ls-files --others --exclude-standard`). Ignored paths like `node_modules/` are skipped.
   - Non-Git directories transfer regular files and symlinks as a tar stream.
   - Read-only workspaces (`workspace.mode = "ro"` or omitted) are marked `a-w` on the remote target.
2. **Private worker homes.** Each worker gets its own `0700` remote `$HOME` populated with `[botfiles]` (`[claude]` also works on SSH, with ephemeral transcripts). Secret env values stream over stdin into a `0600` file that the remote bootstrap unlinks before `exec`; they never appear in `Plan`, logs, or remote argv.
3. **Independent cancellation.** Signaling or canceling one `paddock run` sends `TERM` (then `KILL` after grace) to only that worker's remote process group, leaving sibling workers and any shared instance running.
4. **Explicit export, never silent writeback.** Pass `--export-patch <file>` to write the remote `git diff --binary HEAD` to a local patch file, or `--export <remote-rel>:<local-dir>` to retrieve a relative artifact path before teardown or VM reset. For a writable Git snapshot, use `--export-branch review/work` to import new commits from remote `HEAD` via `git bundle`. This creates a new local branch without changing your current branch, working tree or index. Existing branches and empty ranges are errors. Uncommitted changes need a separate patch. Review locally before pushing; workers need no `gh` or push credentials.

## Homelab SSH (`engine = "ssh"`)

Use an operator profile with `[remote]` (see [examples/placements/profiles/homelab-ssh.toml](../examples/placements/profiles/homelab-ssh.toml)):

```toml
engine = "ssh"
default_spec = "dev"

[workspace]
mode = "ro"

[network]
policy = "host"

[remote]
host = "grace"
runtime = "auto" # prefer docker, otherwise podman; or pin one
workdir_root = "/tmp/paddock-remote"

[instance]
idle_ttl = "5m"
```

The Linux SSH host needs Git, tar and Docker or rootless Podman, not paddock. The launcher caches a matching static Linux `paddock-init` under `workdir_root/bin` and builds missing image layers on the remote daemon. For a different architecture, place `paddock-init-amd64` or `paddock-init-arm64` next to the launcher, or set `PADDOCK_INIT`. Use a private (0700) workdir root on an executable filesystem. Project mise tools install in a separate setup container and mount read-only from `cache/tools/<arch>/<hash>`.

A fresh run uses a disposable container. `--instance` shares a detached container and checkout, with private worker homes and separate signal delivery:

```sh
# Fresh remote run with explicit patch export (writable profile)
paddock run --profile homelab-dev --export-patch /tmp/fix.patch -- sh -c 'make fix'

# Shared read-only review swarm: syncs once, private home per reviewer
paddock run --profile homelab-ssh --instance pr-482 -- poo -p "Review error handling"
paddock run --profile homelab-ssh --instance pr-482 -- poo -p "Review test coverage"
```

If the local checkout changes while a shared remote instance is live, joining workers fail closed rather than resyncing beneath active readers.

## Boxery VM pools (`engine = "boxery"`)

Use `engine = "boxery"` to lease an exclusive VM from a [Boxery](https://github.com/modem-dev/boxery) pool (see [examples/placements/profiles/boxery-review.toml](../examples/placements/profiles/boxery-review.toml)):

```toml
engine = "boxery"
default_spec = "dev"

[workspace]
mode = "ro"

[network]
policy = "host"

[boxery]
ttl = "30m"
wait = "60s"

[instance]
idle_ttl = "5m"
```

Paddock handles the full lease lifecycle outside worker access:
- Acquires one VM via `boxery lease acquire --ttl ... --wait ...` (exiting clearly if no pool VM frees up before `wait`).
- Renews the lease automatically every `ttl / 3` while workers are active; if renewal fails, the worker is canceled cleanly instead of continuing past expiry.
- Shares one leased VM and one synced snapshot across concurrent `--instance <key>` workers.
- Runs `--export-branch`, `--export-patch` and `--export` **before** calling `boxery lease release <vm>`, which resets the VM to its clean snapshot.
- Releases idle VMs automatically via `paddock instance stop <key>` or after `idle_ttl` expires (`idle_ttl` cannot exceed `boxery.ttl`).

## Switching targets via Avenor `--placement`

Register operator-owned wrapper recipes in Avenor's supervisor policy (see [examples/placements/avenor-placements.json](../examples/placements/avenor-placements.json)). Each placement points at a different paddock profile while keeping the agent command and project manifest unchanged:

```sh
avenor spawn --placement local-review  --dir ~/Code/daywatch --prompt "Review PR"
avenor spawn --placement homelab-ssh   --dir ~/Code/daywatch --prompt "Review PR"
avenor spawn --placement boxery-review --dir ~/Code/daywatch --prompt "Review PR"
```

See [Security](../SECURITY.md) for remote trust boundaries and [Configuration reference](config.md) for every `[remote]` and `[boxery]` key.
