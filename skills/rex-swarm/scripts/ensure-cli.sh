#!/bin/sh
set -eu

skill=$(CDPATH= cd "$(dirname "$0")/.." && pwd -P)
cli="$skill/bin/swarm"
if [ -f "$cli" ] && [ -x "$cli" ] && "$cli" --help </dev/null >/dev/null 2>&1; then
    printf '%s\n' "$cli"
    exit 0
fi

if ! command -v python3 >/dev/null || ! command -v curl >/dev/null; then
    echo "Installing the Rex Swarm CLI requires python3 and curl." >&2
    exit 1
fi

python3 - "$skill" <<'PY'
import hashlib
import json
import os
from pathlib import Path
import platform
import re
import subprocess
import sys
import tempfile

skill = Path(sys.argv[1])
cli = skill / "bin" / "swarm"
repository = "XGrin/rex-swarm"


def fetch(url, output=None):
    command = [
        "curl", "--disable", "--fail", "--silent", "--show-error", "--location",
        "--proto", "=https", "--proto-redir", "=https",
        "--connect-timeout", "10", "--max-time", "120",
    ]
    if output is not None:
        command.extend(["--output", str(output)])
    return subprocess.check_output([*command, url])


def install():
    system = platform.system().lower()
    machine = platform.machine().lower()
    architecture = {"x86_64": "amd64", "aarch64": "arm64"}.get(machine, machine)
    if system not in {"darwin", "linux"} or architecture not in {"arm64", "amd64"}:
        raise ValueError(f"No release binary for {system}/{machine}")

    version = (skill / "CLI_VERSION").read_text().strip()
    if not re.fullmatch(r"v[0-9]+\.[0-9]+\.[0-9]+", version):
        raise ValueError(f"Invalid CLI_VERSION {version!r}")
    name = f"swarm-{system}-{architecture}"
    print(f"Installing {name} {version} from GitHub Releases.", file=sys.stderr)
    release = json.loads(fetch(f"https://api.github.com/repos/{repository}/releases/tags/{version}"))
    asset = next((asset for asset in release["assets"] if asset["name"] == name), None)
    digest = asset and asset.get("digest")
    if not isinstance(digest, str) or not re.fullmatch(r"sha256:[a-f0-9]{64}", digest):
        raise ValueError(f"Release {version} has no SHA-256 digest for {name}")

    cli.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix=".swarm-", dir=cli.parent) as stage:
        staged = Path(stage) / "swarm"
        fetch(f"https://github.com/{repository}/releases/download/{version}/{name}", staged)
        checksum = hashlib.sha256()
        with staged.open("rb") as binary:
            for chunk in iter(lambda: binary.read(1024 * 1024), b""):
                checksum.update(chunk)
        if digest != f"sha256:{checksum.hexdigest()}":
            raise ValueError(f"SHA-256 mismatch for {name} in {version}")

        staged.chmod(0o755)
        subprocess.run([str(staged), "--help"], check=True, stdin=subprocess.DEVNULL,
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=10)
        os.replace(staged, cli)


try:
    install()
except (KeyError, OSError, ValueError, subprocess.SubprocessError) as error:
    sys.exit(f"Could not install the Rex Swarm CLI: {error}")
print(cli)
PY
