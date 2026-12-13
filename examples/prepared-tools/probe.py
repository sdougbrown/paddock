"""Exercise the recipe with local tools, no downloads, and real Bubblewrap workers."""

from concurrent.futures import ThreadPoolExecutor
import hashlib
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import threading


def probe(root):
    example = Path(__file__).resolve().parent
    config = root / "config"
    tools = config / "tools"
    home = root / "home"
    checkout = root / "checkout"
    for folder in (home, checkout, tools):
        folder.mkdir(parents=True)
    for folder in ("profiles", "projects"):
        shutil.copytree(example / folder, config / folder)
    spec = config / "projects/tools.toml"
    spec.write_text(spec.read_text().replace(
        "mise install --locked",
        'echo "fixture-setup-stdout $(readlink /proc/self/ns/net)"\nmise install --locked',
        1,
    ))
    env = {
        "HOME": str(home),
        "PADDOCK_CONFIG_DIR": str(config),
        "PATH": str(example.parents[1] / "bin") + os.pathsep + os.environ["PATH"],
    }
    (checkout / "mise.toml").write_text("this is deliberately invalid")
    (root / "mise.toml").write_text("this is deliberately invalid too")

    def run(*args, close_stderr=False, **overrides):
        cmd = ["python3", example / "run.py", *args]
        if close_stderr:
            cmd = ["/bin/sh", "-c", 'exec 2>&-; exec "$@"', "probe", *cmd]
        return subprocess.run(
            cmd, env=dict(env, **overrides), cwd=checkout,
            capture_output=True, text=True, timeout=45,
        )

    def lock(version):
        artifact = root / f"fixture-{version}"
        artifact.write_text(f"#!/bin/sh\necho {version}\n")
        checksum = hashlib.sha256(artifact.read_bytes()).hexdigest()
        (tools / "mise.toml").write_text(f'''[tools."http:fixture"]
version = "{version}"
url = "{artifact.as_uri()}"
bin = "fixture"
checksum = "sha256:{checksum}"
''')
        subprocess.run(
            ["mise", "lock"], cwd=tools, check=True, timeout=30,
            env=dict(env, MISE_TRUSTED_CONFIG_PATHS=str(tools),
                     MISE_CEILING_PATHS=str(config), MISE_OFFLINE="1",
                     MISE_SYSTEM_CONFIG_DIR=str(home / "mise-system")),
        )
        return artifact

    def worker():
        result = run("sh", "-ec", 'f=$(command -v fixture); test ! -w "$f"; '
                     'test ! -w "${f%/*}"; test ! -w "$PWD"; '
                     'echo "$f"; echo "$HOME"; readlink /proc/self/ns/net; fixture')
        assert result.returncode == 0, result
        return result

    first = lock("1.0.0")
    bad_path = run(PATH=".:" + env["PATH"])
    assert bad_path.returncode and "absolute, trusted directories" in bad_path.stderr, bad_path
    bad_command = run("-c", "echo should not run")
    assert bad_command.returncode and not bad_command.stdout, bad_command
    cache = home / ".cache/paddock-tools"
    cache.mkdir(parents=True)
    cache.chmod(0o777)
    bad_cache = run()
    assert bad_cache.returncode and "only you can write" in bad_cache.stderr, bad_cache
    cache.rmdir()

    gate = threading.Barrier(6, timeout=20)

    def start(_):
        gate.wait()
        return worker()

    with ThreadPoolExecutor(6) as pool:
        results = list(pool.map(start, range(6)))
    setup_messages = [line for result in results for line in result.stderr.splitlines()
                      if line.startswith("fixture-setup-stdout ")]
    paths, homes, networks, versions = zip(*(result.stdout.splitlines() for result in results))
    host_network = os.readlink("/proc/self/ns/net")
    assert len(setup_messages) == 1, results
    assert host_network not in setup_messages[0] and host_network not in networks
    assert set(versions) == {"1.0.0"} and len(set(paths)) == 1 and len(set(homes)) == 6
    print("Six cold workers, one setup, read-only checkout and tool, six homes: OK")

    first.unlink()
    warm = worker()
    warm_path, _, _, version = warm.stdout.splitlines()
    assert (warm_path, version) == (paths[0], "1.0.0")
    assert "paddock setup:" not in warm.stderr
    status = run("sh", "-c", "printf protocol; exit 17")
    assert (status.returncode, status.stdout) == (17, "protocol"), status
    print("Source-free warm reuse, stdout and exit-code forwarding: OK")

    second = lock("1.1.0")
    payload = second.read_bytes()
    second.unlink()
    failed = run("echo", "should not run")
    assert failed.returncode and not failed.stdout, failed
    assert subprocess.check_output([paths[0]], text=True).strip() == "1.0.0"
    second.write_bytes(payload)
    prewarm = run(close_stderr=True)
    assert prewarm.returncode == 0 and not prewarm.stdout, prewarm
    second.unlink()
    refreshed = worker()
    updated_path, _, _, version = refreshed.stdout.splitlines()
    assert updated_path != paths[0] and version == "1.1.0"
    assert "paddock setup:" not in refreshed.stderr
    assert subprocess.check_output([paths[0]], text=True).strip() == "1.0.0"
    print("Failed install withheld, retry and prewarm, old install preserved: OK")


if __name__ == "__main__":
    if not __debug__:
        raise RuntimeError("run this probe with Python assertions enabled")
    # Bubblewrap replaces /tmp, so keep the local fixture under the host home.
    with tempfile.TemporaryDirectory(prefix="paddock-tools-probe-", dir=Path.home()) as tmp:
        probe(Path(tmp).resolve())
