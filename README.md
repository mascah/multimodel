# multimodel

Run coding agents headless across Claude Code, Codex and Antigravity (`agy`)—
individually or as a parallel panel with optional peer cross-pollination. The
prompt goes in on standard input and the answer comes out on standard output;
multimodel keeps each conversation so later turns continue it.

```sh
git diff HEAD | multimodel ask reviewer --name r1                      # one role, read-only
echo "and the second finding?" | multimodel ask reviewer --name r1     # same conversation
multimodel panel claude,codex,agy --timeout 9m < brief.md              # three independent reviews at once
multimodel panel claude,codex,agy --cross --timeout 9m < problem.md    # diverge, then critique each other
multimodel ask agy --access write --dir ../worktree < task.md          # a harness by name, writing
```

It knows nothing of who calls it. Drive it from Claude Code (`CLAUDE.local.md`
or hooks), Codex, `agy`, scripts, or your terminal.

## Install

Go 1.26, and the harnesses you mean to use on `PATH`, signed in:

```sh
go build -o ~/.local/bin/multimodel .
```

## Commands

```text
multimodel ask <role|harness> [--name N] [--dir D] [--access read|write] [--model M] [--effort E]
               [--add-dir D]... [--schema F] [--timeout T] [-- harness flags]
multimodel panel <target>[,<target>...] [--name N] [--dir D] [--access read|write]
                 [--add-dir D]... [--schema F] [--timeout T] [--out-dir D] [--json]
                 [--cross] [--cross-prompt F]
multimodel wait <name> [--timeout T]   wait for its running turn, then print its answer
multimodel read <name>                 print its latest answer
multimodel status [--json] [<name>]    working, idle or none; with no name, every agent
multimodel stop <name>                 end its running turn
multimodel prune [--older-than 7d] [--all]  remove idle agents older than duration
multimodel roles                       the roles in effect, and the harnesses not installed
```

`--name` continues that agent's conversation, or makes it; without it a new
agent is made and named on standard error. An agent's folder, access, model,
effort and flags are fixed when it is made, and every later turn has them,
on Codex too, whose `resume` would otherwise drop the sandbox and fall back
to the default model. Asking an agent as another role, or for another folder
or access than it has, is refused. `--schema` is a JSON Schema file the
answer must fit, turn by turn; the answer is then the object alone. The
prompt goes on standard input only, and the harness's own flags after `--`.

`multimodel panel` sends the same prompt to several roles or harnesses in
parallel, naming each agent `<name>-<slot>` (or `<name>-<slot>-<n>` when a
target is repeated). Each panelist is a regular multimodel agent, so
`multimodel wait` collects a straggler, `multimodel ask --name <name>-<slot>`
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

## Roles

Callers can name either a harness (`claude`, `codex`, `agy`) or a role. A line
of `~/.config/multimodel/roles` (or `$MULTIMODEL_ROLES`) is a role:

```text
# <role> <harness> [model=M] [effort=E] [access=read|write]
reviewer  codex  effort=high
arbiter   agy    model=gemini-4-hydrogen-high
builder   codex  access=write
```

Without the file, `reviewer` is codex and `arbiter` is agy. Access is read
unless a role or `--access` says write.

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

## Tests

`go test ./...` builds multimodel and drives it against stand-ins for the three
harnesses that answer in each one's own shape. It starts no real agent.
