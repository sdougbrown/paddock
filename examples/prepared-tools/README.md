# Prepare tools once for several workers

`run.py` wraps the existing `paddock setup` and `paddock run` commands on Linux. It prepares a reviewed, locked mise installation on first use. Workers share the installed tools read-only and each gets a disposable home. Run it without a command to prewarm the cache.

Use an unprivileged Linux account on a host that permits Bubblewrap to create namespaces. You need Python 3.9+, Bubblewrap, `paddock` and `mise`. Use absolute, trusted directories on PATH, including when you launch from someone else's checkout. Use standalone tools that only need their binary directories on PATH. The wrapper does not activate mise hooks or export runtime-specific variables.

## Try it

From the root of this repository, create a separate operator configuration:

```sh
recipe="$PWD/examples/prepared-tools"
export PADDOCK_CONFIG_DIR="$(mktemp -d "$HOME/paddock-tools.XXXXXXXX")"
cp -R "$recipe/profiles" "$recipe/projects" "$PADDOCK_CONFIG_DIR/"
mkdir "$PADDOCK_CONFIG_DIR/tools"
```

Put your reviewed `mise.toml` and `mise.lock` in `$PADDOCK_CONFIG_DIR/tools`. Both files must describe the tools for this machine, including the expected download URLs and checksums. Keep these files and the preparation profile and spec self-contained: the wrapper copies them before setup. If mise needs to download tools, set `policy = "host"` in the **prepare** profile. The worker keeps its separate network namespace.

```sh
# Optional prewarm. Then run from the checkout you want the worker to see.
python3 "$recipe/run.py"
cd /path/to/checkout
python3 "$recipe/run.py" sh -c 'echo "$HOME"; echo "$PATH"'
```

The worker sees the current checkout read-only. Paddock rejects a checkout that overlaps `~/.cache/paddock-tools`. If `~/.cache` is a symlink, set `workspaces.tools.path` in the **worker** profile to the resolved cache path.

The wrapper takes the tool requirements from the operator config, even when the checkout has its own mise files. It sends installation output to stderr so a worker can use stdout for its protocol. Bubblewrap also exposes user-readable host files and any accessible pathname Unix sockets; see the [threat model](../../SECURITY.md).

## Reuse and refresh

The cache lives under `~/.cache/paddock-tools`. The key covers the host OS and architecture, preparation profile, setup spec, manifest and lock. Concurrent launches for one key wait for a single installer. Each attempt gets a unique directory. Only a successful install with usable binary paths publishes a link under the key. A warm run skips setup entirely.

Update and review the manifest and lock together to select a new installation. Earlier workers keep their paths. Keep the cache outside writable checkouts and never share it across users. Before clearing it, stop new launches and wait for all workers, setups and prewarms to finish. A changed system toolchain or mise binary may also require clearing it.

This example caches tools, not project dependencies or running environments. Paddock's setup summary says `no cache` because the separate writable dependency cache is unused.

## Run the offline probe

On Linux, run `make build` and `python3 examples/prepared-tools/probe.py` from the repository root. The probe generates a lockfile for a local fixture and uses a temporary home and operator config. It checks concurrent cold starts, warm reuse, read-only mounts, stdout and exit status, and retry after a failed install.
