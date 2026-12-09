# multimodel

Run coding agents headless across Claude Code, Codex and Antigravity (`agy`)—
individually or as a parallel panel with optional peer cross-pollination. The
prompt goes in on standard input and the answer comes out on standard output;
multimodel keeps each conversation so later turns continue it.

```sh
multimodel init                                  # create ~/.config/multimodel/config.toml
multimodel config                                # verify panel, models, and installed CLIs

multimodel panel < brief.md                      # run your default panel in parallel
multimodel panel --cross < problem.md            # round 1 blind, round 2 peer critique
multimodel panel claude,codex < brief.md         # ad-hoc subset (uses your [claude]/[codex] defaults)
multimodel ask claude --name r1 < question.md    # single harness, persistent conversation
```

It knows nothing of who calls it. Drive it from Claude Code (`CLAUDE.local.md`
or hooks), Codex, `agy`, scripts, or your terminal.

## Install

Requires the harnesses you mean to use (`claude`, `codex`, `agy`) on `PATH`, signed in.

From a GitHub release (macOS or Linux):

```sh
curl -fsSL https://raw.githubusercontent.com/mascah/multimodel/main/install.sh | sh
```

Or build from source with Go 1.26 (and [`just`](https://github.com/casey/just)):

```sh
just install   # or: go build -o ~/.local/bin/multimodel .
```

## Quick Setup

Run `multimodel init` to create `~/.config/multimodel/config.toml` (or set
`$MULTIMODEL_CONFIG`), then uncomment and set the models you want:

```toml
# Default targets when you run `multimodel panel` with no arguments
panel = ["claude", "codex", "agy"]

# Defaults for each harness (used by both `ask` and `panel`)
[claude]
model = "claude-opus-5-5"
effort = "high"

[codex]
model = "gpt-6.2-sol"
effort = "high"

[agy]
model = "gemini-4-neon-high"

# Optional: named panels (`multimodel panel @quick`)
# [panels]
# quick = ["claude", "codex"]

# Optional: custom roles (`multimodel ask fast` or inside a panel)
# [roles.fast]
# harness = "claude"
# model = "haiku"
# effort = "low"
# access = "read"
```

Run `multimodel config` to confirm the resolved panel, models, effort, and
which harnesses are installed. Without a config file, `multimodel panel`
defaults to `claude, codex, agy` using each CLI's own default model and
read-only access.

## Reviewing a Spec or Diff

```sh
# Spec review (independent 3-way panel)
{ echo "Review this spec against the repo for gaps, wrong assumptions, and missing edge cases."; cat docs/work/my-feature/spec.md; } \
  | multimodel panel --dir . --timeout 9m

# Spec or architecture brainstorm with round-2 peer critique
{ echo "Critique and improve this design:"; cat design.md; } \
  | multimodel panel --cross --dir . --timeout 9m

# Diff review
{ echo "Review this diff against the repo for bugs and regressions."; git diff origin/main...HEAD; } \
  | multimodel panel --dir . --timeout 9m
```

## Using with Claude Code

The cleanest setup splits **how** (global, once) from **when** (per-project, optional):

1. **Teach Claude *how* once** in `~/.claude/CLAUDE.md`:

   ```markdown
   ## multimodel
   When asked to run a multimodel review, panel, or brainstorm (or when a project's `CLAUDE.local.md` requests one):
   - Write a self-contained brief (problem, file paths/revision or diff base, acceptance/question; omit your own conclusion so panelists stay independent).
   - Pipe it to `multimodel panel --dir . --timeout 9m` (add `--cross` for brainstorming or contested designs) with a 10-minute Bash timeout.
   - If exit code is 124, collect unfinished panelists with `multimodel wait <agent>`. If exit code is 3, report which panelists answered and which failed.
   - Verify every claimed finding against the actual code/spec, deduplicate, and present one consolidated report naming who answered.
   ```

   With that in place, you can trigger it on demand in **any** repo just by asking in chat:
   - *"Review `docs/work/.../spec.md` with multimodel."*
   - *"Review my current branch diff with multimodel."*
   - *"Brainstorm approaches for X using multimodel `--cross`."*

2. **Opt in automatically per project** by adding 2 lines to that repo's gitignored `CLAUDE.local.md`:

   ```markdown
   ## Local review checkpoints
   - After writing or updating a spec, run a `multimodel` panel review against the repo before treating it as settled.
   - After implementing a spec (locally or at a PR), run a `multimodel` panel review against the diff and spec before finalizing.
   ```

   Repos without `CLAUDE.local.md` stay untouched and never run extra models automatically.

## Commands

```text
multimodel init [--force]               create ~/.config/multimodel/config.toml
multimodel config                       show effective panel, models, roles, and harnesses
multimodel panel [targets|@preset] [--name N] [--dir D] [--access read|write]
                 [--add-dir D]... [--schema F] [--timeout T] [--out-dir D] [--json]
                 [--cross] [--cross-prompt F]
multimodel ask <harness|role> [--name N] [--dir D] [--access read|write] [--model M] [--effort E]
               [--add-dir D]... [--schema F] [--timeout T] [-- harness flags]
multimodel wait <name> [--timeout T]    wait for its running turn, then print its answer
multimodel read <name>                  print its latest answer
multimodel status [--json] [<name>]     working, idle or none; with no name, every agent
multimodel stop <name>                  end its running turn
multimodel prune [--older-than 7d] [--all]  remove idle agents older than duration
multimodel version                      print multimodel's version
```

`--name` continues that agent's conversation, or makes it; without it a new
agent is made and named on standard error. An agent's folder, access, model,
effort and flags are fixed when it is made, and every later turn has them,
on Codex too, whose `resume` would otherwise drop the sandbox and fall back
to the default model. Asking an agent as another role, or for another folder
or access than it has, is refused. `--schema` is a JSON Schema file the
answer must fit, turn by turn; the answer is then the object alone. The
prompt goes on standard input only, and the harness's own flags after `--`.

`multimodel panel` sends the same prompt to several harnesses or roles in
parallel (defaulting to `panel` in `config.toml`, or `@preset` from `[panels]`,
or a comma-separated list like `claude,codex`). Each panelist is a regular
multimodel agent named `<name>-<slot>` (or `<name>-<slot>-<n>` for duplicates),
so `multimodel wait` collects a straggler, `multimodel ask --name <name>-<slot>`
follows up with one reviewer, and re-running `multimodel panel` with the same
`--name` continues every conversation. Partial results are always printed (or
written to `--out-dir` and formatted as JSON with `--json`).

With `--cross` (or `--cross-prompt F` to supply custom round-2 instructions),
`multimodel panel` runs a second round once at least two panelists answer:
each surviving panelist's conversation is resumed with the other panelists'
round-1 responses labeled neutrally (`Peer A`, `Peer B`, ...) so it can
challenge assumptions, adopt what peers caught, and return a revised position.
`--timeout` applies per round.

Exit 0: answered (all panelists for `panel`). 1: failed. 2: usage. 3: the turn
ended with no answer, as at a usage limit (or a partial `panel` where some
reviewers answered and others failed), and standard error says what the harness
said. 4: the agent is still working. 124: `--timeout` passed; the turn goes on,
and `multimodel wait` takes it up. A turn is a process in a session of its own:
it outlives a killed multimodel, and `multimodel stop` ends it. Two asks of one
name at once never share a turn: the second is told the agent is working.

## What each harness is given

| | claude | codex | agy |
| --- | --- | --- | --- |
| A turn | `-p --output-format stream-json --verbose` | `exec --json -o <n>.last -` | `--output-format json` |
| Read access | `--restricted --tools Read,Grep,Glob,Bash --permission-mode dontAsk --permission-prompts none --allowedTools <read+git> --strict-mcp-config` | `-s read-only` | `--mode plan --sandbox`, and a short list of commands |
| Write access | `--permission-mode auto` | `-s workspace-write` | `--mode auto` |
| Continue | `--resume <session>` | `exec resume <thread>`, the sandbox and folders as `-c` | `--conversation <id>` |
| Schema | `--json-schema <text>` | `--output-schema <file>` | `--json-schema <file>` |

Seen on 2026-12-05–08 with Claude Code 2.1.337, codex-cli 0.172.0 and agy 1.5.25:

- agy takes the prompt on standard input only without `-p`, which reads the
  next flag as its prompt. Its default mode in a headless run is auto, which
  writes files unasked. Plan mode refuses edits and answers a question or a
  review directly, though it may also leave an `implementation_plan.md` in
  its own folder under `~/.gemini`.
- A headless agy ends its turn, with nothing said, at a shell command it may
  not run. With read access multimodel allows it `git diff`, `log`, `show`,
  `status` and `blame`, `ls`, `cat`, `head`, `tail`, `wc`, `rg` and `grep`,
  and when it stops at another, tells it so once in the same conversation
  (including when recovered via `multimodel wait`) and gives that turn's
  answer. Its sandbox reads nothing outside the folder, so multimodel sets
  `GIT_CONFIG_GLOBAL=/dev/null` and `GIT_CONFIG_NOSYSTEM=1` on read-only agy
  turns so a `~/.gitconfig` that includes files from `$HOME` does not break
  `git` commands.
- agy repeats an earlier turn's structured object on later turns that gave no
  schema, so multimodel reads it only for a turn that did. With a schema its
  text is prose and then the object; multimodel answers with the object.
- Claude's read access is its restricted mode with the three reading tools
  plus read-only `git` commands (`diff`, `log`, `show`, `status`, `blame`,
  `rev-parse`, `ls-files`) under `--permission-mode dontAsk` and
  `--permission-prompts none`: no other shell commands, no user settings,
  hooks or plugins, and no MCP servers.
- Codex's `resume` takes `-s`, `--add-dir`, `-c` and `-m` again (the first
  two as config) and a few switches; multimodel says so when another flag is
  given, which then holds for the first turn only.
- A new harness is a case in `harness.go`: its flags, a turn's arguments,
  where its session and its answer are.

## Where an agent is kept

Under `~/.local/state/multimodel` (or `$MULTIMODEL_STATE`), `agents/<name>/`,
which only you can read, holds `agent.json` (harness, role, folder, flags,
session, the latest turn and its process) and, for turn n, `n.prompt`, `n.out`,
`n.err`, `n.schema` when one was given, and for Codex `n.last`. `tail -f n.out`
follows a turn.

## Development

```sh
just build                 # build bin/multimodel
eval "$(just dev-path)"    # build and put bin/ first on PATH
just check                 # gofmt, go vet, and go test
just install               # install to ~/.local/bin/multimodel
```

`go test ./...` builds multimodel and drives it against stand-ins for the three
harnesses that answer in each one's own shape. It starts no real agent.
