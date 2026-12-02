# Rex Swarm

Give a coding agent a task and let it coordinate workers in Rex. Each worker gets its own Git worktree. A separate verifier reviews the changes, and the Monitor shows progress in the terminal.

[Install](#install) · [Quick start](#quick-start) · [Monitor](#monitor) · [Configuration](#configuration)

## Install

You need Git, a running Rex service with the `rex` CLI on PATH, and a signed-in coding agent. [Rex installation](https://www.superlogical.com/rex/docs/installation)

Clone this repository and copy the entire [`skills/rex-swarm/`](skills/rex-swarm/) folder into your agent's skill directory.

| Agent | Copy the folder into |
| --- | --- |
| Codex | `~/.agents/skills/` |
| Claude Code | `~/.claude/skills/` |
| Antigravity | `~/.gemini/config/skills/` |

The first invocation uses Python 3 and curl to download and verify the CLI, then installs it in the skill folder. CLI builds target macOS and Linux on ARM64 and x86-64. [GitHub Releases](https://github.com/XGrin/rex-swarm/releases)

## Quick start

Open your Git project in a Rex terminal, start your agent, and enter a task.

**Codex**

```text
$rex-swarm Add email validation to the signup form and cover invalid addresses with tests.
```

**Claude Code or Antigravity**

```text
/rex-swarm Add email validation to the signup form and cover invalid addresses with tests.
```

The agent coordinates implementation and review, runs the project's checks, and asks you to approve the final commit before merging it locally.

## Monitor

The Monitor in Rex shows task status, active agents, and items that need your attention. Press `m` for member details, `g` for the dependency graph, or `a` for attention items. Use the arrow keys to scroll, `Esc` to return to the overview, or `q` to close the display.

## Configuration

Use `.swarm/registry.yaml` in your project, or `~/.swarm/registry.yaml` for shared defaults, to choose harnesses, models, and concurrency limits. Set `worker.candidates` and `verifier.candidates` to control which agents can fill each role. The project registry takes precedence. Bundled adapters cover Codex, Claude Code, Antigravity, and Droid.

## License

Rex Swarm is available under the [MIT License](LICENSE).
