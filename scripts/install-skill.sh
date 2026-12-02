#!/bin/sh
# Builds swarm and installs it with its adapters as the Rex Swarm skill.
# Usage: scripts/install-skill.sh [DEST]   (default: ~/.agents/skills/rex-swarm)
set -eu
repo=$(cd "$(dirname "$0")/.." && pwd)
dest=${1:-"$HOME/.agents/skills/rex-swarm"}

mkdir -p "$dest/bin" "$dest/references"
dest=$(cd "$dest" && pwd)
if [ -e "$dest/adapters" ] || [ -L "$dest/adapters" ]; then
    if ! command -v trash >/dev/null; then
        echo "Install trash to replace the existing adapter directory." >&2
        exit 1
    fi
fi
stage=$(mktemp -d "$dest/.install.XXXXXX")
go -C "$repo" build -o "$stage/swarm" ./cmd/swarm
cp -R "$repo/adapters" "$stage/adapters"

if [ -e "$dest/adapters" ] || [ -L "$dest/adapters" ]; then
    trash "$dest/adapters"
fi
mv "$stage/adapters" "$dest/adapters"
# Rename instead of overwriting the binary used by running Monitors.
mv -f "$stage/swarm" "$dest/bin/swarm"
rmdir "$stage"

cp "$repo/skill/references/coordinator.md" "$repo/skill/references/worker.md" "$repo/skill/references/verifier.md" "$dest/references/"
cp "$repo/skill/SKILL.md" "$dest/SKILL.md"
echo "Installed rex-swarm skill in $dest"
