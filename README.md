# Rex Swarm

Run coding agents in [Rex](https://www.superlogical.com/rex/docs/installation) with isolated Git worktrees, independent review, and a live terminal dashboard. Rex Swarm schedules work locally through a file-backed board and delivers approved changes to a local Git branch.

[Install](#install) · [Quick start](#quick-start) · [Configuration](#configuration) · [Monitor](#monitor) · [Testing](#testing)

- **Isolated work.** Each ready task gets its own Worker and Git worktree. Task dependencies determine when downstream work can start.
- **Independent review.** Monitor assigns submitted evidence to an eligible, idle Verifier and prefers the previous reviewer on rework when their context is still available.
- **Local delivery.** Integration runs the project's checks. The Coordinator can fast-forward the target branch after the user approves the exact commit.

## Install

You need Git with a configured commit identity, a running Rex service with its CLI, and at least one authenticated coding agent on your PATH. The repository includes adapters for Antigravity, Claude Code, Codex, and Droid. The adapters were tested on macOS.

### Agent skill

Clone this repository and copy the entire `skills/rex-swarm/` folder into your skill directory. It contains the adapters, role instructions, and first-run CLI installer.

```sh
git clone https://github.com/XGrin/rex-swarm.git
cd rex-swarm
mkdir -p "$HOME/.agents/skills"
cp -R skills/rex-swarm "$HOME/.agents/skills/"
```

Invoke `$rex-swarm` in Codex. For Antigravity, copy to the directory below and invoke `/rex-swarm`.

```sh
mkdir -p "$HOME/.gemini/config/skills"
cp -R skills/rex-swarm "$HOME/.gemini/config/skills/"
```

On first use, the skill downloads the matching CLI from [GitHub Releases](https://github.com/XGrin/rex-swarm/releases), verifies its SHA-256 digest, and installs it in the skill's `bin/` directory. This step uses Python 3 and curl. Release binaries target macOS and Linux on ARM64 and x86-64. Subsequent calls reuse the installed binary.

`sh scripts/install-skill.sh [DEST]` is a shortcut from the clone. When the shortcut replaces an existing adapter directory, it uses `trash`.

### CLI from source

To build from this checkout, use Go 1.27.3 or later and add the binary to PATH for the current shell.

```sh
go build -o bin/swarm ./cmd/swarm
export PATH="$PWD/bin:$PATH"
swarm --help
```

Keep the `bin/` and `adapters/` directories next to each other, or point `SWARM_ADAPTERS` at the adapter directory when moving the binary.

## Quick start

With the skill installed, open your project in Codex and ask it to plan a swarm around a specific goal.

> $rex-swarm Add input validation for empty email addresses. Show me the task split and test plan first.

### Run one task from the CLI

This example uses Codex in two separate Rex terminals. Run it in the shell where you added `swarm` to PATH. It creates a temporary Git repository and a registry for the two roles.

```sh
demo_root=$(mktemp -d "${TMPDIR:-/tmp}/rex-swarm-demo.XXXXXX")
swarm_id=$(basename "$demo_root")
mkdir "$demo_root/repo"
cd "$demo_root/repo"
git init -b main
git commit --allow-empty -m "Initialize demo"

export SWARM_DIR="$(pwd -P)/.swarm/$swarm_id" SWARM_MEMBER=coordinator
export SWARM_WORKTREE_ROOT="$demo_root/worktrees"
mkdir -p .swarm
printf '/.swarm/\n' >> .git/info/exclude

cat > .swarm/registry.yaml <<'YAML'
schema_version: 1
agents:
  - id: build
    harness: codex
  - id: review
    harness: codex
worker:
  candidates: [build]
  max_concurrent: 1
verifier:
  candidates: [review]
  max_concurrent: 1
YAML

swarm doctor --repo . --registry .swarm/registry.yaml
swarm init --goal "Add a greeting file" --base HEAD --target main \
  --registry .swarm/registry.yaml \
  --test 'printf "%s\n" "Hello, Rex!" | cmp -s - hello.txt'
```

Create and assign a task, then open the Monitor and the two agent terminals.

```sh
cat > .swarm/task.json <<'JSON'
{
  "scope": "Create hello.txt containing Hello, Rex! followed by a newline.",
  "forbidden": "Leave every other file unchanged.",
  "depends_on": [],
  "done_definition": "hello.txt contains exactly the greeting and a newline.",
  "delivery": "Submit the commit and a log of the greeting check.",
  "paths": ["hello.txt"]
}
JSON

swarm task create --task T1 --spec .swarm/task.json
swarm assign --task T1 --worker w1 --agent build --base HEAD
swarm monitor start --no-join
swarm member start --member w1 --role worker
swarm member start --member v1 --role verifier --agent review
swarm status
```

Accept any first-run directory trust prompts in Rex. Monitor delivers the assignment to the Worker and queues its evidence for the Verifier. Use `swarm status` to check when `T1` reaches `verified`.

Integrate the task and run the delivery gate. After the gate passes, review the integration commit before approving it.

```sh
swarm integrate --task T1
swarm gate
commit=$(git rev-parse "swarm/$swarm_id/integration")
git show "$commit"
```

Once you're satisfied with the commit, approve and deliver it from the same shell.

```sh
SWARM_MEMBER=user swarm approve --commit "$commit"
swarm merge --commit "$commit"
swarm teardown
```

To end the demo early, run `swarm stop` followed by `swarm teardown`. Teardown reclaims managed windows, clean worktrees, and merged branches. It keeps dirty worktrees, unmerged branches, and resources it cannot safely identify.

## Configuration

Set `SWARM_DIR` or pass `swarm --swarm DIR` to select a board. Set `SWARM_MEMBER` to the identity sending commands. Member launch sets both values in the new terminal.

The registry lookup order is `--registry FILE`, `<repo>/.swarm/registry.yaml`, then `~/.swarm/registry.yaml`. The first available file supplies the whole registry. `swarm init` snapshots that file for the run. Use `swarm registry` to inspect it and `swarm doctor` to check the local prerequisites. Only run repository-provided agent arguments and test commands from repositories you trust.

| Registry field | Purpose |
| --- | --- |
| `agents[].harness`, `agents[].model`, `agents[].args` | Select a harness and optionally pass a model and harness-specific flags. |
| `worker.candidates`, `verifier.candidates` | Select the agent IDs each role can use. |
| `max_concurrent`, `quota_groups` | Limit concurrency by role, agent, or shared quota group. |
| `monitor`, `limits` | Set Monitor timing and default rework, handoff, and restart limits. |

Managed worktrees default to `~/.swarm/worktrees/`. Set `SWARM_WORKTREE_ROOT` to use another location. Set `SWARM_REX_BIN` to select a different Rex executable. For agent behavior and test evidence requirements, see the [role instructions](skills/rex-swarm/references/).

## Monitor

`swarm monitor start` opens a live dashboard in Rex. It shows task states, current and recent member activity, items that need attention, and the event stream. Press `m` for member details, `g` for the task dependency graph, or `a` for attention items. Use the arrow keys to scroll, `Esc` to return to the overview, and `q` to exit the display. Commands shown in the dashboard use the original IDs such as `w1` and `T1`.

| Command | Use |
| --- | --- |
| `swarm status` | Read the current board state. Add `--json` before `status` for structured output. |
| `swarm board --after N` | Read events after event N. Add `--task T1` to filter by task. |
| `swarm monitor` | Open the Monitor directly or stream text events when redirected. |
| `swarm sidebar` | Toggle the read-only sidebar in the current Rex tab. |
| `swarm pause --member M` | Pause deliveries to one member. Use `swarm resume --member M` to resume. |

## Testing

```sh
go test ./...
go test -race ./...
go test ./tests/acceptance
```

The acceptance suite uses the real CLI, board, and Git worktrees with fake Rex terminals. It covers scheduling, review, delivery, crash recovery, teardown, and the sidebar. Live tests are opt-in and create temporary Rex sessions.

```sh
SWARM_REX_E2E=1 SWARM_REX_BIN=/path/to/rex go test ./internal/runtime/rex
SWARM_E2E=1 go test ./tests/acceptance -run TestA13_RealRexSidebar -v
SWARM_E2E=1 SWARM_E2E_HARNESSES=droid,codex go test ./tests/acceptance -run TestA01_RealHarnessParallelE2E -v
```

The live harness test requires the named agent CLIs to be installed and authenticated.

### Publishing the CLI

Set [`CLI_VERSION`](skills/rex-swarm/CLI_VERSION) to the release tag, such as `v0.1.0`. The [release workflow](.github/workflows/release.yml) runs the test suite when that tag is pushed and publishes the four platform executables to GitHub Releases.

### Manual rate-limit check

Use an adapter with a measured `rate_limit.patterns` entry for the harness under test. Set `SWARM_ADAPTERS` to the root of your local adapter collection.

1. In a disposable swarm, assign a task with `--fallback ANOTHER_AGENT`.
2. Start the assigned Worker in a harness session that shows a quota error matching its adapter's rate-limit pattern.
3. Run `swarm monitor --once`. Confirm the board records `rate_limited` and hands off to the fallback. Check that the affected terminal received no new delivery.
4. Repeat with only the current agent in the fallback list. Confirm one block with reason `fallback_exhausted`.

## License

Rex Swarm is available under the [MIT License](LICENSE).
