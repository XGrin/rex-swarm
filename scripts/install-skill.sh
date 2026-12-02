#!/bin/sh
# Installs Rex Swarm skill files and adapters. The skill downloads the CLI on first use.
# Usage: scripts/install-skill.sh [DEST]   (default: ~/.agents/skills/rex-swarm)
set -eu
repo=$(CDPATH= cd "$(dirname "$0")/.." && pwd -P)
dest=${1:-"$HOME/.agents/skills/rex-swarm"}
skill="$repo/skills/rex-swarm"

mkdir -p "$dest/references" "$dest/scripts"
dest=$(CDPATH= cd "$dest" && pwd -P)
if [ -e "$dest/adapters" ] || [ -L "$dest/adapters" ]; then
    if ! command -v trash >/dev/null; then
        echo "Install trash to replace the existing adapter directory." >&2
        exit 1
    fi
fi
stage=$(mktemp -d "$dest/.install.XXXXXX")
cp -R "$skill/adapters" "$stage/adapters"

if [ -e "$dest/adapters" ] || [ -L "$dest/adapters" ]; then
    trash "$dest/adapters"
fi
mv "$stage/adapters" "$dest/adapters"
rmdir "$stage"

cp "$skill/references/coordinator.md" "$skill/references/worker.md" "$skill/references/verifier.md" "$dest/references/"
cp "$skill/scripts/ensure-cli.sh" "$dest/scripts/"
cp "$skill/CLI_VERSION" "$skill/SKILL.md" "$skill/LICENSE" "$dest/"
echo "Installed rex-swarm skill in $dest"
