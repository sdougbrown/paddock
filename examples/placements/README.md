# Placement examples

Starter profiles and an Avenor `launch_wrappers` policy for moving the same checkout across local containers, a homelab SSH host, and a Boxery VM pool.

- `profiles/local-review.toml` — local node default (`engine = "auto"`), read-only, shared-instance ready
- `profiles/homelab-ssh.toml` — remote homelab host over SSH (`engine = "ssh"`), read-only
- `profiles/homelab-dev.toml` — remote homelab host over SSH (`engine = "ssh"`), writable (pair with `--export-patch` or `--export`)
- `profiles/boxery-review.toml` — leased Boxery pool VM (`engine = "boxery"`), read-only
- `profiles/boxery-dev.toml` — leased Boxery pool VM, writable (pair with `--export-patch` or `--export`)
- `avenor-placements.json` — Avenor `launch_wrappers` mapping placement IDs to those profiles

See [Remote placement](../../docs/remote.md) for usage and security boundaries.
