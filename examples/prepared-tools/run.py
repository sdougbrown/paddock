#!/usr/bin/env python3
"""Prepare reviewed mise tools once, then optionally run a Bubblewrap worker."""

import fcntl
import hashlib
import os
from pathlib import Path
import platform
import shutil
import subprocess
import sys
import tempfile


def bin_paths(build):
    build = build.resolve(strict=True)
    data = (build / "data").resolve(strict=True)
    if data.parent != build:
        raise ValueError("mise data directory must stay inside the build")
    paths = []
    for line in (build / "bin-paths").read_text().splitlines():
        if not Path(line).is_absolute():
            raise ValueError("mise returned a relative binary directory")
        path = Path(line).resolve(strict=True)
        if not path.is_dir() or not path.is_relative_to(data) or ":" in str(path):
            raise ValueError(f"unexpected mise binary directory: {path}")
        paths.append(str(path))
    if not paths:
        raise ValueError("mise returned no binary directories")
    return os.pathsep.join(paths)


def prepare(config):
    inputs = {name: (config / "tools" / name).read_bytes()
              for name in ("mise.toml", "mise.lock")}
    key = hashlib.sha256()
    for part in (platform.system().encode(), platform.machine().encode(),
                 (config / "profiles/prepare.toml").read_bytes(),
                 (config / "projects/tools.toml").read_bytes(), *inputs.values()):
        key.update(hashlib.sha256(part).digest())
    cache = Path.home() / ".cache/paddock-tools"
    cache.mkdir(mode=0o700, parents=True, exist_ok=True)
    ready = cache / key.hexdigest()
    with ready.with_suffix(".lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        if ready.is_symlink():
            return bin_paths(ready)
        # Keep the install path stable for tools that embed absolute paths.
        build = Path(tempfile.mkdtemp(dir=cache))
        try:
            for name, content in inputs.items():
                (build / name).write_bytes(content)
            subprocess.run(["paddock", "setup", "--profile", "prepare", "--spec", "tools",
                            "--workspace", build], check=True, stdin=subprocess.DEVNULL,
                           stdout=sys.stderr)
            paths = bin_paths(build)
            ready.symlink_to(build.name)
        except BaseException:
            if not ready.is_symlink():
                shutil.rmtree(build)
            raise
        return paths


def main():
    config = os.environ.get("PADDOCK_CONFIG_DIR")
    if not config or not Path(config).is_absolute():
        raise ValueError("set PADDOCK_CONFIG_DIR to an absolute operator config directory")
    paths = prepare(Path(config))
    if len(sys.argv) > 1:
        os.execvp("paddock", ["paddock", "run", "--profile", "worker", "--spec", "tools",
                              "--", "/bin/sh", "-ec", 'export PATH="$1:$PATH"; shift; exec "$@"',
                              "worker", paths, *sys.argv[1:]])


if __name__ == "__main__":
    try:
        main()
    except subprocess.CalledProcessError as error:
        sys.exit(error.returncode)
    except (OSError, ValueError) as error:
        sys.exit(f"prepared tools: {error}")
