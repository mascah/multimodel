# graft

One turn of a coding agent, headless, whatever its harness: Claude Code,
Codex or Antigravity (`agy`). The prompt goes in on standard input and the
answer comes out on standard output; graft keeps the conversation, so the
next turn continues it.

```sh
git diff HEAD | graft ask reviewer --name r1        # a role, here Codex, read-only
echo "and the second finding?" | graft ask reviewer --name r1    # the same conversation
graft panel claude,codex,agy --timeout 9m < brief.md             # three independent reviews at once
graft ask agy --access write --dir ../worktree < task.md         # a harness by name, writing
```

It knows nothing of who calls it. Skills and hooks in Claude Code call it to
put a plan or a diff to another model (the `graft` plugin in
[claude-plugins](https://github.com/mascah/claude-plugins)); a runner can
call it instead of each harness's own command line.

## Install

Go 1.26, and the harnesses you mean to use on `PATH`, signed in:

```sh
go build -o ~/.local/bin/graft .
```

## Commands

```text
graft ask <role|harness> [--name N] [--dir D] [--access read|write] [--model M] [--effort E]
          [--add-dir D]... [--schema F] [--timeout T] [-- harness flags]
graft panel <target>[,<target>...] [--name N] [--dir D] [--access read|write]
            [--add-dir D]... [--schema F] [--timeout T] [--out-dir D] [--json]
graft wait <name> [--timeout T]   wait for its running turn, then print its answer
graft read <name>                 print its latest answer
graft status [--json] [<name>]    working, idle or none; with no name, every agent
graft stop <name>                 end its running turn
graft prune [--older-than 7d] [--all]  remove idle agents older than duration
graft roles                       the roles in effect, and the harnesses not installed
```

`--name` continues that agent's conversation, or makes it; without it a new
agent is made and named on standard error. An agent's folder, access, model,
effort and flags are fixed when it is made, and every later turn has them,
on Codex too, whose `resume` would otherwise drop the sandbox and fall back
to the default model. Asking an agent as another role, or for another folder
or access than it has, is refused. `--schema` is a JSON Schema file the
answer must fit, turn by turn; the answer is then the object alone. The
prompt goes on standard input only, and the harness's own flags after `--`.

`graft panel` sends the same prompt to several roles or harnesses in parallel,
naming each agent `<name>-<slot>` (or `<name>-<slot>-<n>` when a target is
repeated). Each panelist is a regular graft agent, so `graft wait` collects a
straggler, `graft ask --name <name>-<slot>` follows up with one reviewer, and
re-running `graft panel` with the same `--name` continues every conversation.
Partial results are always printed (or written to `--out-dir` and formatted as
JSON with `--json`).

Exit 0: answered (all panelists for `panel`). 1: failed. 2: usage. 3: the turn
ended with no answer, as at a usage limit (or a partial `panel` where some
reviewers answered and others failed), and standard error says what the harness
said. 4: the agent is still working. 124: `--timeout` passed; the turn goes on,
and `graft wait` takes it up. A turn is a process in a session of its own: it
outlives a killed graft, and `graft stop` ends it. Two asks of one name at once
never share a turn: the second is told the agent is working.

## Roles

Callers name a role, never a harness, so changing who reviews is one line. A
line of `~/.config/graft/roles` (or `$GRAFT_ROLES`) is a role:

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

Seen on 2026-12-05 with Claude Code 2.1.337, codex-cli 0.172.0 and agy 1.5.25:

- agy takes the prompt on standard input only without `-p`, which reads the
  next flag as its prompt. Its default mode in a headless run is auto, which
  writes files unasked. Plan mode refuses edits and answers a question or a
  review directly, though it may also leave an `implementation_plan.md` in
  its own folder under `~/.gemini`.
- A headless agy ends its turn, with nothing said, at a shell command it may
  not run. With read access graft allows it `git diff`, `log`, `show`,
  `status` and `blame`, `ls`, `cat`, `head`, `tail`, `wc`, `rg` and `grep`,
  and when it stops at another, tells it so once in the same conversation
  (including when recovered via `graft wait`) and gives that turn's answer.
  Its sandbox reads nothing outside the folder, so graft sets
  `GIT_CONFIG_GLOBAL=/dev/null` and `GIT_CONFIG_NOSYSTEM=1` on read-only agy
  turns so a `~/.gitconfig` that includes files from `$HOME` does not break
  `git` commands.
- agy repeats an earlier turn's structured object on later turns that gave no
  schema, so graft reads it only for a turn that did. With a schema its text
  is prose and then the object; graft answers with the object.
- Claude's read access is its restricted mode with the three reading tools
  plus read-only `git` commands (`diff`, `log`, `show`, `status`, `blame`,
  `rev-parse`, `ls-files`) under `--permission-mode dontAsk` and
  `--permission-prompts none`: no other shell commands, no user settings,
  hooks or plugins, and no MCP servers.
- Codex's `resume` takes `-s`, `--add-dir`, `-c` and `-m` again (the first
  two as config) and a few switches; graft says so when another flag is
  given, which then holds for the first turn only.
- A new harness is a case in `harness.go`: its flags, a turn's arguments,
  where its session and its answer are.

## Where an agent is kept

Under `~/.local/state/graft` (or `$GRAFT_STATE`), `agents/<name>/`, which
only you can read, holds
`agent.json` (harness, role, folder, flags, session, the latest turn and its
process) and, for turn n, `n.prompt`, `n.out`, `n.err`, `n.schema` when one
was given, and for Codex `n.last`. `tail -f n.out` follows a turn. The layout
is tend's, which this was lifted from.

## Tests

`go test ./...` builds graft and drives it against stand-ins for the three
harnesses that answer in each one's own shape. It starts no real agent.
