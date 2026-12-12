#!/usr/bin/env python3
"""Prepare reviewed mise tools once, then optionally run a Bubblewrap worker."""

import fcntl
import hashlib
import os
from pathlib import Path
import platform
import shutil
import stat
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
    setup_files = {name: (config / name).read_bytes()
                   for name in ("profiles/prepare.toml", "projects/tools.toml")}
    key = hashlib.sha256()
    for part in (platform.system().encode(), platform.machine().encode(),
                 *setup_files.values(), *inputs.values()):
        key.update(hashlib.sha256(part).digest())
    cache = Path.home() / ".cache/paddock-tools"
    cache.mkdir(mode=0o700, parents=True, exist_ok=True)
    info = cache.lstat()
    if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.getuid() or info.st_mode & 0o022:
        raise ValueError(f"cache must be a directory only you can write: {cache}")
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
            with tempfile.TemporaryDirectory(dir=cache) as setup_config:
                for name, content in setup_files.items():
                    target = Path(setup_config) / name
                    target.parent.mkdir()
                    target.write_bytes(content)
                subprocess.run(
                    ["paddock", "setup", "--profile", "prepare", "--spec", "tools",
                     "--workspace", build], check=True, stdin=subprocess.DEVNULL,
                    stdout=sys.stderr if sys.stderr is not None else subprocess.DEVNULL,
                    env=dict(os.environ, PADDOCK_CONFIG_DIR=setup_config),
                    # Setup retains the lock if the wrapper is terminated.
                    pass_fds=(lock.fileno(),),
                )
            paths = bin_paths(build)
            ready.symlink_to(build.name)
        except BaseException:
            if not ready.is_symlink():
                shutil.rmtree(build, ignore_errors=True)
            raise
        return paths


def main():
    config = os.environ.get("PADDOCK_CONFIG_DIR")
    if not config or not Path(config).is_absolute():
        raise ValueError("set PADDOCK_CONFIG_DIR to an absolute operator config directory")
    if any(not Path(entry).is_absolute() for entry in os.get_exec_path()):
        raise ValueError("use only absolute, trusted directories on PATH")
    if len(sys.argv) > 1 and sys.argv[1].startswith("-"):
        raise ValueError("worker command names starting with '-' need a path")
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
