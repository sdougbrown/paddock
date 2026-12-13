# Security

## Threat model

paddock runs one command, typically a coding agent, in an Apple `container` VM with explicit mounts, a
dropped-privilege user, and an nftables egress allowlist enforced by an SNI proxy. The agent reads
untrusted text (issues, pull requests, source files, web content) and may be prompt-injected, so paddock
treats everything the agent does inside the guest as attacker-influenced. The sandbox is meant to
bound what an injected agent can read, where it can send data, and what it can change on the host.
Credentials are resolved at launch and held only by the guest process tree that needs them; they
never appear in argv, the plan, init config, or error messages.

Inside the guest, `paddock-init` drops to an unprivileged uid (capabilities cleared, `no_new_privs`),
runs the allowlist proxy as a separate uid, and installs a firewall the agent cannot flush. The checks in
`internal/guest/verify` (`paddock run --verify`) assert the properties below at run time.

## What verify covers

- Privileges are dropped, and each read-only mount refuses a write while each writable directory accepts one.
- Denied hosts, raw IPs, other ports, IPv6, and external or pinned resolvers are refused.
- Names outside the allowlist do not resolve, and `/etc/hosts`, `/etc/nsswitch.conf` and
  `/etc/resolv.conf` refuse writes from the agent.
- An allowlisted host connects through the proxy.

## Checkout consent

`paddock.toml` declares requirements, not host authority. `plan` and `trust review` inspect inputs
without launching an engine or materializing credentials. The review digest binds captured bytes,
target, and operator prep capabilities. It is not a code audit or proof of sandbox support. This
build refuses all project provisioning requests on `run`, regardless of the grant state.

Internal executable preparation supports the vetted Linux amd64 mise HTTP single-file backend
under direct rootless Podman. It stages only verified operator-local source bytes and the reviewed
inputs, and uses an immutable local operator image. Setup gets a separate sandbox with only
its snapshot, read-only tools and a fresh output; the run's workspace, credentials, and network
policy are not carried over. Published outputs are mounted read-only at their install paths.
Uncertain teardown retains the generation and staging rather than making them collectible.
This is not support for online installation, arbitrary mise backends, or Apple/Bubblewrap prep.
Direct Podman runs ignore `containers.conf`, `CONTAINERS_CONF_OVERRIDE` and `mounts.conf`
so these files cannot add host mounts outside the plan. Preparation also disables OCI hooks
and health checks. It excludes the host's `/etc/hosts` entries. It refuses sudo and does
not fall back if local Podman cannot enforce those controls.

Explicit legacy `PADDOCK_PODMAN_SUDO=1` runs trust the system Podman configuration.
Paddock cannot check or mask volumes added by that configuration. Operators using this mode
must exclude mounts exposing trust records, prepared storage, credentials or their ancestors.

Extra read-only mounts cannot depend on paths inside a writable workspace in the same plan.
Ordinary launches refuse direct or writable plan binds of the prepared store. An allowed read-only
parent bind masks only the store subdirectory in the guest, not its siblings. Bubblewrap applies
the mask to its implicit root bind too. When a mask is needed, launch may create an empty private
store mountpoint; inspection does not create it. This does not revoke mounts already granted to
older running sandboxes or upgrade Bubblewrap's same-user threat model.

Grants are scoped to the canonical worktree root, its per-worktree Git directory, and the operator
profile. All launches, including those without a manifest, refuse writable plan binds that overlap
the reserved trust directory or can redirect its path. The guard checks workspace, cache, and
transcript paths even before trust state exists. It does not revoke mounts held by workers that
were already running, or defend against an operator concurrently reconfiguring host mount paths.
Updates are serialized and replace the record atomically. Changed inputs need a new grant.
Revocation denies future authorizations but does not terminate a worker or remove artifacts.

An inline consent prompt requires foreground controlling-terminal input, output and diagnostics.
A supervisor can allocate a PTY, so a terminal does not prove human intent. Use `--no-prompt` in
automation and approve a reviewed digest explicitly if unattended authorization is intended.

## Residual risks

1. **`api.anthropic.com` is a write channel.** An allowlisted host that accepts authenticated requests
   can carry data out: a request made with an attacker's API key leaves the sandbox as ordinary
   TLS to an allowed name. Closing this needs a credential-injecting, TLS-terminating proxy, which v1
   does not have. The same holds for any other allowlisted host that accepts authenticated writes,
   such as an OpenTelemetry metrics endpoint.
2. **A read-write workspace is untrusted output.** The agent can write `.git/config` (fsmonitor,
   `core.sshCommand`), git hooks, `.envrc`, package scripts and similar files that run later with the
   operator's privileges. Review each writable workspace before running anything from it on the host.
   A profile can grant write access to multiple live checkouts during a run. A writable worktree
   parent exposes every checkout below it and lets a run change paths another run may mount.
   Writable common Git metadata affects all linked worktrees. Keep backing files for operator
   config and engine state outside writable workspaces, including files reached through symlinks.
3. **Only profiles with `[claude]` mount the transcript directory read-write on the host.**
   The table enables this during runs even when the command is
   not Claude. The agent can forge session files or plant
   symlinks there. Treat transcripts as untrusted input.
4. **Spec selection reads the git origin, which the agent can write.** An agent that changes the
   workspace's remote can steer which spec a later run selects. Unattended callers should pass
   `--spec` explicitly.
5. **Deny rules in managed settings are not a boundary.** The agent's own deny rules and hooks are
   advisory: `git -C repo push -f` or `git push origin +HEAD:main` can get past a pattern, and
   `python3` with `urllib` gets past a `curl` deny. The mounts, credentials, and egress allowlist
   are the boundary.
6. **Repository-trust specs are not loaded in v1.** `checkSpec` already rejects egress sets and
   managed settings (and with them allow rules and hooks) from them. Before they are loaded, it must
   also block `context.readonly` host mounts, `setup.command`, `setup.cache_dir`/`setup.cache_key`,
   and image Dockerfiles.
7. **The setup cache is shared between workspaces.** The host cache directory is keyed on the spec
   ref and a hash of the `setup.cache_key` file in the working directory (the workspace root or a
   subdirectory of it), and the workspace controls that file: copying another project's lockfile
   gives the same key. The setup phase mounts the cache
   read-write and runs the workspace's package scripts (risk 2), so a setup in one workspace can
   plant entries that a later setup of another workspace with the same spec and lockfile reads. A
   cache hit is only reported; the setup command still runs. Use install commands that check cached
   packages against the lockfile's checksums, do not run setup for an untrusted workspace under a
   spec that trusted workspaces use, or clear `~/.cache/paddock/<spec>`.
8. **Image pruning is not coordinated between runs.** After it builds or reuses a spec's image
   chain, paddock removes the other tags of that chain's repositories. Two concurrent runs of one
   spec whose Dockerfile or build context changed between them can remove the image the other run
   has prepared but not yet started, and that run's `container run` fails. Running it again
   recovers. A container that is already running keeps its image.
9. **The setup cache lock ends with the paddock process, not with its VM.** `paddock setup` holds
   an exclusive lock on the cache while the setup command runs. If paddock is killed, the lock is
   released at once, but the VM keeps writing the cache until the watchdog stops it, a few seconds
   later. A setup started in that window can write the same cache at the same time and leave a
   mixed package tree. The killed run never marks the cache complete, and every setup runs its
   install command again (risk 7), so an install that checks cached packages against the lockfile
   repairs the tree on the next setup. Clearing `~/.cache/paddock/<spec>` also recovers.
10. **The podman engine shares the host kernel and disables SELinux labels.** A podman container is
   not a VM: the agent shares the host kernel. Direct Podman starts init as namespace root and maps
   the invoking uid/gid for the agent's bind mounts. Explicit legacy rootful runs start init as real uid 0. The engine
   also runs with `--security-opt label=disable`, the pattern that rootless stacks on SELinux-enforcing
   hosts (Fedora) need for bind mounts, which turns off the MCS separation between the container's
   processes and the host's files. The egress policy, privilege drop, and mount rules are unchanged,
   but the isolation boundary is a container namespace plus the firewall, not a VM. Use the podman
   engine on hosts whose operator accepts that boundary, and prefer the apple-container engine for
   untrusted workloads on capable hardware.
11. **`paddock-init` rewrites bind-mounted files in place.** Where podman pins `/etc/hosts` as a
   bind mount, the hosts file is rewritten by truncation instead of an atomic rename, so a crash
   mid-write can leave a partial hosts file until the next run rewrites it. The file is root-owned
   and rewritten before the privilege drop; the agent cannot exploit the window.
12. **The bwrap engine has tier-0 isolation.** A bwrap run shares the host kernel and user: no VM,
   no uid change, and no resource limits. The egress policy is limited to host and none, since the
   allowlist needs capabilities namespaces never grant. The agent can read anything the invoking
   user can, and its writes to the host are bounded only by the mount rules. Use it for trusted
   toolchains on concurrency-critical bot fleets, and a container engine wherever the workload is
   untrusted. Signals the run forwards (TERM, INT, HUP) go to the bwrap process, whose default
   action terminates it and kills the agent through --die-with-parent: Ctrl-C can never be
   handled by the agent under this profile, unlike a container run where the runtime delivers
   trappable signals.

13. **The bwrap engine's settings enforcement is scope-bounded.** The container engines write managed settings at the system scope (`/etc/claude-code/managed-settings.json`), which Claude Code puts above every project-scope file. The bwrap engine cannot write there (the host rootfs is read-only and the engine runs unprivileged), so it pins the managed settings read-only over the user-scope path and over any project-scope settings files that exist in the workspace at staging time. An agent that *creates* a project-scope settings file mid-run cannot change the current run's policy (settings load at startup), but the created file can influence a later run in the same workspace. Remove the created file, or run untrusted workspaces on a container engine.

14. **An unproven leased teardown retains its pins and staging.** Internal rootless Podman
   preparation hands its start client to a watchdog before launch. An early missing-container
   response cannot end cleanup while that client might still start it. The watchdog waits for
   settlement before checking exact container absence. If the watchdog dies, or settlement or
   absence cannot be established, garbage collection keeps the allocation; this is not a
   guarantee that the runtime stopped. An orphaned build with committed teardown proofs still
   needs store recovery to retire its unpublished output. There is no automatic idle lease
   owner: any future idle holder must keep its pins until it proves it can no longer use them.

## Notes on the network policy

- DNS is permitted only from the proxy uid. The agent's lookups cannot reach a resolver, so a name
  cannot carry data out. `paddock-init` writes a root-owned `/etc/hosts` that maps each allowlisted host
  to a proxy address, and the proxy resolves the SNI name itself through the pinned resolver.
- The allowlist is exact host names. There are no wildcards, IP literals, or `.invalid` and
  `.localhost` names, because a wildcard would let the agent make the proxy look up names of its choosing.
- The proxy refuses a ClientHello that carries Encrypted Client Hello (ECH), because ECH hides the name
  the client is really asking for behind an outer name. Chromium sends ECH-GREASE by default, so a
  Chromium-based browser, including headless Chrome under Playwright, is refused under the allowlist
  policy. Run browsers on an open-egress profile instead.
- The proxy's denial log is diagnostic, not tamper-evident. It lives on a read-write mount that any
  guest uid can write, so the agent can alter or fill it. Do not use it as an audit record.
