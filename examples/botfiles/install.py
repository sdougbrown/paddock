#!/usr/bin/env python3
"""Install a shared home tree and one harness tree, then optionally exec a command."""

import argparse
import filecmp
import os
from pathlib import Path
import shutil
import stat
import sys


ROOT = Path(__file__).resolve().parent


def files(tree):
    for entry in sorted(tree.iterdir()):
        if entry.is_symlink():
            raise ValueError(f"source links are not portable: {entry}")
        if entry.is_dir():
            yield from files(entry)
        elif entry.is_file():
            yield entry
        else:
            raise ValueError(f"expected a regular file: {entry}")


def install(home, harness, link):
    # Check the entire selection before writing any files.
    targets = {}
    parents = set()
    for tree in (ROOT / "shared", ROOT / "harnesses" / harness):
        if tree.is_symlink():
            raise ValueError(f"source links are not portable: {tree}")
        for source in files(tree):
            target = home / source.relative_to(tree)
            if target in targets or target in parents:
                raise ValueError(f"conflicting targets: {target}")
            parent = target.parent
            while parent != home:
                if parent in targets or parent.is_symlink() or (parent.exists() and not parent.is_dir()):
                    raise ValueError(f"invalid target directory: {parent}")
                parents.add(parent)
                parent = parent.parent
            if target.is_symlink():
                if link and os.readlink(target) == str(source):
                    continue
                raise ValueError(f"target is a link: {target}")
            if target.exists():
                if not link and target.is_file() and filecmp.cmp(source, target, shallow=False):
                    continue
                raise ValueError(f"target already exists: {target}")
            targets[target] = source

    for target, source in targets.items():
        target.parent.mkdir(parents=True, exist_ok=True)
        if link:
            target.symlink_to(source)
        else:
            with source.open("rb") as src, target.open("xb") as dst:
                shutil.copyfileobj(src, dst)
            if source.stat().st_mode & stat.S_IXUSR:
                target.chmod(0o700)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--target", type=Path, default=Path.home())
    parser.add_argument("--link", action="store_true", help="link files to this checkout instead of copying")
    parser.add_argument("harness", choices=sorted(p.name for p in (ROOT / "harnesses").iterdir() if p.is_dir()))
    parser.add_argument("command", nargs=argparse.REMAINDER)
    args = parser.parse_args()
    home = args.target.resolve()
    previous = os.umask(0o077)
    try:
        install(home, args.harness, args.link)
    finally:
        os.umask(previous)
    if args.command:
        os.environ["HOME"] = str(home)
        os.execvp(args.command[0], args.command)


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError) as error:
        sys.exit(f"botfiles: {error}")
