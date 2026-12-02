---
name: rex-swarm
description: Coordinate coding agents across harnesses in long-lived Rex sessions. Use when the user asks to start a Rex Swarm, delegate parallel tasks through its board, request independent verification, or act as its coordinator.
---

# Rex Swarm

Resolve `scripts/ensure-cli.sh` relative to this file and run it with `sh` before issuing swarm commands. It prints the absolute path to `bin/swarm` and installs the CLI from GitHub Releases if needed. Use that path to send board updates and manage members. End the turn after handling the current event so Monitor can wake you again.

When Rex delivers a pointer, run `swarm inbox --delivery N` and follow the returned `role_prompt`. Acknowledge the delivery with `swarm ack --delivery N` before working on it. When entering the workflow directly, read the instructions for your role.

- [Coordinator](references/coordinator.md) for starting or advancing a swarm.
- [Worker](references/worker.md) for implementing an assigned task or rework.
- [Verifier](references/verifier.md) for independently reviewing the specified evidence.

To start a swarm, run `swarm doctor --repo .` in the target repository and check the worktree, Rex, and selected harnesses. Set `SWARM_DIR="$PWD/.swarm/<id>"` and `SWARM_MEMBER=coordinator`. Inspect the registry with `swarm --json registry`, then run `swarm init --goal "Goal" --base HEAD --target main --test "Test command"`. IDs may contain ASCII letters, digits, periods, underscores, and hyphens.
