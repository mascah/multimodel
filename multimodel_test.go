package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The tests drive the built binary against stand-ins for the three
// harnesses, which log their arguments and answer in each harness's own
// shape, as seen from the real CLIs. They start no real agent.
var bin string

const fakes = `#!/bin/sh
h=$(basename "$0")
echo "$h $*" >> "$FAKE_LOG"
[ -n "$FAKE_ENV_LOG" ] && echo "$h GIT_CONFIG_GLOBAL=$GIT_CONFIG_GLOBAL GIT_CONFIG_NOSYSTEM=$GIT_CONFIG_NOSYSTEM" >> "$FAKE_ENV_LOG"
p=$(cat)
[ -n "$FAKE_SLEEP" ] && sleep "$FAKE_SLEEP"
[ -n "$FAKE_SLEEP_HARNESS" ] && [ "$FAKE_SLEEP_HARNESS" = "$h" ] && sleep "${FAKE_SLEEP_FOR:-2}"
case $h in
claude)
  so=; case "$*" in *--json-schema*) [ -z "$FAKE_NOSTRUCT" ] && so=',"structured_output":{"a":9007199254740993}';; esac
  if [ -n "$FAKE_SILENT" ] || [ "$FAKE_FAIL_HARNESS" = "claude" ]; then echo '{"type":"result","is_error":true,"result":"usage limit reached"}'
  else echo '{"type":"system"}'; printf '{"type":"result","is_error":false,"result":"claude heard %s"%s}\n' "$(printf '%s' "$p" | tr '\n' ' ')" "$so"; echo '{"type":"system","subtype":"task_notification"}'; fi ;;
agy)
  if [ -n "$FAKE_SILENT" ] || [ "$FAKE_FAIL_HARNESS" = "agy" ]; then echo '{"conversation_id":"c-1","status":"ERROR","response":""}'
  elif [ -n "$FAKE_DENY" ] && ! grep -q conversation "$FAKE_LOG.deny" 2>/dev/null; then echo conversation > "$FAKE_LOG.deny"; echo '{"conversation_id":"c-1","status":"SUCCESS","response":"","denied_actions":[{"action":"command"}]}'
  elif [ -n "$FAKE_PRETTY" ]; then printf '{\n  "conversation_id": "c-pretty",\n  "status": "SUCCESS",\n  "response": "agy pretty %s"\n}\n' "$p"
  elif [ -n "$FAKE_TRAILING" ]; then echo "{\"conversation_id\":\"c-trail\",\"status\":\"SUCCESS\",\"response\":\"agy trail $p\"}"; echo "trailing warning line"
  elif [ -n "$FAKE_PROSE" ]; then echo '{"conversation_id":"c-1","status":"SUCCESS","response":"Prose first. {\"a\":1}","structured_output":{"a":1}}'
  else
    so=; case "$*" in *--json-schema*) so=',"structured_output":{"a":2}';; esac
    printf '{"conversation_id":"c-1","status":"SUCCESS","response":"agy heard %s"%s}\n' "$(printf '%s' "$p" | tr '\n' ' ')" "$so"
  fi ;;
codex)
  out=; prev=; for a in "$@"; do [ "$prev" = "-o" ] && out=$a; prev=$a; done
  echo '{"type":"thread.started","thread_id":"t-1"}'
  if [ -n "$FAKE_SILENT" ] || [ "$FAKE_FAIL_HARNESS" = "codex" ]; then echo '{"type":"turn.failed","error":{"message":"usage limit reached"}}'
  else
    case "$*" in *--output-schema*) printf '{"a":3}' > "$out";; *) printf 'codex heard %s' "$(printf '%s' "$p" | tr '\n' ' ')" > "$out";; esac
    echo '{"type":"turn.completed"}'
  fi ;;
esac
`

func TestMain(m *testing.M) {
	d, _ := os.MkdirTemp("", "multimodel-test")
	bin = d + "/multimodel"
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		panic(string(out))
	}
	for _, h := range harnesses {
		os.WriteFile(d+"/"+h, []byte(fakes), 0o755)
	}
	os.Setenv("PATH", d+":"+os.Getenv("PATH"))
	code := m.Run()
	os.RemoveAll(d)
	os.Exit(code)
}

type sc struct {
	t   *testing.T
	dir string
	env []string
}

func scene(t *testing.T) *sc {
	d := t.TempDir()
	return &sc{t, d, []string{"MULTIMODEL_STATE=" + d + "/state", "MULTIMODEL_CONFIG=" + d + "/config.toml", "FAKE_LOG=" + d + "/log"}}
}

// Runs multimodel with the prompt on its standard input: its output, what it said
// on standard error, and its exit status.
func (s *sc) run(prompt string, args ...string) (string, string, int) {
	c := exec.Command(bin, args...)
	c.Dir = s.dir
	c.Env = append(os.Environ(), s.env...)
	c.Stdin = strings.NewReader(prompt)
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	code := 0
	if err := c.Run(); err != nil {
		code = err.(*exec.ExitError).ExitCode()
	}
	return strings.TrimSpace(out.String()), errb.String(), code
}

// The arguments the nth harness process was given.
func (s *sc) call(n int) string {
	b, _ := os.ReadFile(s.dir + "/log")
	ls := strings.Split(strings.TrimSpace(string(b)), "\n")
	if n >= len(ls) {
		s.t.Fatalf("no harness call %d in %q", n, ls)
	}
	return ls[n]
}

func (s *sc) want(what string, ok bool) {
	s.t.Helper()
	if !ok {
		b, _ := os.ReadFile(s.dir + "/log")
		s.t.Errorf("not so: %s\nharness calls:\n%s", what, b)
	}
}

func has(s string, subs ...string) bool {
	for _, x := range subs {
		if !strings.Contains(s, x) {
			return false
		}
	}
	return true
}

func TestTurns(t *testing.T) {
	for h, w := range map[string]struct{ first, again []string }{
		"claude": {
			[]string{"-p --output-format stream-json --verbose --session-id ", "--restricted --tools Read,Grep,Glob,Bash --permission-mode dontAsk --permission-prompts none --allowedTools Read,Grep,Glob,Bash(git diff *)", "--strict-mcp-config"},
			[]string{"--resume ", "--restricted --tools Read,Grep,Glob,Bash --permission-mode dontAsk --permission-prompts none --allowedTools Read,Grep,Glob,Bash(git diff *)", "--strict-mcp-config"},
		},
		"codex": {[]string{"codex exec -s read-only --skip-git-repo-check --json -o ", "/1.last -"}, []string{`codex exec resume t-1 -c sandbox_mode="read-only" --skip-git-repo-check --json -o `, "/2.last -"}},
		"agy":   {[]string{"agy --output-format json --mode plan --sandbox --settings {", "command(git diff)"}, []string{"agy --output-format json --conversation c-1 --mode plan --sandbox --settings {"}},
	} {
		t.Run(h, func(t *testing.T) {
			s := scene(t)
			out, _, code := s.run("one", "ask", h, "--name", "a")
			s.want("the first turn answers with what the harness said", code == 0 && out == h+" heard one")
			s.want("with read access, the harness's own flags, and no session to resume", has(s.call(0), w.first...) && !has(s.call(0), "resume") && !has(s.call(0), "--conversation"))
			out, _, code = s.run("two", "ask", h, "--name", "a")
			s.want("the second turn resumes the first's session, its access kept", code == 0 && out == h+" heard two" && has(s.call(1), w.again...))
			s.want("each prompt is kept beside the agent", cat(s.dir+"/state/agents/a/2.prompt") == "two")
			out, _, code = s.run("", "read", "a")
			s.want("read prints the latest answer again", code == 0 && out == h+" heard two")
			out, _, _ = s.run("", "status", "a")
			s.want("and the agent is idle", out == "idle")

			_, errb, code := s.run("x", "ask", h, "--name", "quiet")
			s.want("a made-up control", code == 0 && errb == "")
			s.env = append(s.env, "FAKE_SILENT=1")
			_, errb, code = s.run("x", "ask", h, "--name", "quiet")
			s.want("a turn that ends with no answer exits 3 and says what the harness said", code == 3 && has(errb, "ended with no answer") && (h == "agy" || has(errb, "usage limit reached")))
			st, _ := os.Stat(s.dir + "/state/agents/a")
			s.want("and only its owner can read what an agent keeps", st.Mode().Perm() == 0o700)
		})
	}
}

func TestConfigAndFlags(t *testing.T) {
	s := scene(t)
	// Without a config file, defaults work and "config" reports default status.
	out, _, code := s.run("", "config")
	s.want("config works with no file", code == 0 && has(out, "Default panel: claude, codex, agy", "default; run"))

	// init creates config.toml, refuses overwrite without --force, overwrites with --force.
	out, _, code = s.run("", "init")
	s.want("init creates config.toml", code == 0 && out == s.dir+"/config.toml" && has(cat(s.dir+"/config.toml"), `panel = ["claude", "codex", "agy"]`))
	_, errb, code := s.run("", "init")
	s.want("init without --force refuses overwrite", code == 1 && has(errb, "already exists"))
	_, _, code = s.run("", "init", "--force")
	s.want("init --force overwrites", code == 0)

	// Unnamed agent prints generated name to stderr.
	_, errb, code = s.run("x", "ask", "agy")
	s.want("an unnamed agent is named on standard error", code == 0 && has(s.call(0), "agy ") && has(errb, "multimodel: agent agy-"))

	cfgText := `
# Personal panel and harness defaults
panel = ["claude", "codex", "agy"]

[claude]
model = "claude-opus-5-5"
effort = "high"

[codex]
model = "gpt-6.2-sol"
effort = "high"

[agy]
model = "g4"
effort = "high"

[panels]
quick = ["claude", "codex"]

[roles.builder]
harness = "codex"
access = "write" # writes
`
	os.WriteFile(s.dir+"/config.toml", []byte(cfgText), 0o644)

	s.run("x", "ask", "agy", "--name", "r2")
	s.want("[agy] defaults apply model and effort", has(s.call(1), "agy --output-format json --mode plan --sandbox --settings {", "} --model g4 --effort high"))
	s.run("x", "ask", "builder", "--name", "b", "--add-dir", "/tmp/a", "--add-dir", "/tmp/b", "--effort", "low", "--", "-c", "x=1")
	s.want("write access, a flag's override, added folders and the harness's own flags reach the first turn",
		has(s.call(2), `codex exec -s workspace-write --skip-git-repo-check -c model_reasoning_effort="low" --add-dir /tmp/a --add-dir /tmp/b -c x=1 --json`))
	s.run("y", "ask", "builder", "--name", "b")
	s.want("and a resume, where Codex takes them as config",
		has(s.call(3), `resume t-1 -c sandbox_mode="workspace-write"`, `-c model_reasoning_effort="low"`, "-c x=1", `writable_roots=["/tmp/a","/tmp/b"]`) && !has(s.call(3), "--add-dir"))
	s.run("x", "ask", "claude", "--name", "w", "--access", "write", "--model", "opus")
	s.want("CLI flags override [claude] model while keeping configured effort", has(s.call(4), "--permission-mode auto --model opus --effort high") && !has(s.call(4), "--tools"))

	schema := s.dir + "/s.json"
	os.WriteFile(schema, []byte(`{"type":"object"}`), 0o644)
	out, _, _ = s.run("x", "ask", "claude", "--name", "sc", "--schema", "s.json")
	s.want("a schema turn answers with the object alone, its numbers as the harness gave them", out == `{"a":9007199254740993}`)
	s.run("x", "ask", "codex", "--name", "sx", "--schema", "s.json")
	s.want("a schema goes to Claude as text and to Codex as a file, with configured models",
		has(s.call(5), `--model claude-opus-5-5 --effort high`, `--json-schema {"type":"object"}`) &&
			has(s.call(6), "-m gpt-6.2-sol", "--output-schema ", "/agents/sx/1.schema"))

	s.env = append(s.env, "FAKE_PROSE=1")
	out, _, _ = s.run("x", "ask", "agy", "--name", "sa", "--schema", "s.json")
	s.want("and agy's structured answer is the object alone, without the prose before it", out == `{"a":1}` && has(s.call(7), "--json-schema "))
	out, _, _ = s.run("x", "ask", "agy", "--name", "sa")
	s.want("while a later turn with no schema answers in prose, though agy repeats the object", out == `Prose first. {"a":1}`)

	s.env = append(s.env, "FAKE_PROSE=", "FAKE_NOSTRUCT=1")
	_, _, code = s.run("x", "ask", "claude", "--name", "ns", "--schema", "s.json")
	s.want("a schema turn the harness answered in prose alone is no answer", code == 3)

	_, errb, code = s.run("x", "ask", "agy", "--name", "b")
	s.want("an agent is asked as the role it was made as", code == 2 && has(errb, "ask it as builder"))
	_, _, code = s.run("x", "ask", "builder", "--name", "b", "--access", "read")
	s.want("and not for another access than it has", code == 2)
	_, _, code = s.run("x", "ask", "builder", "--name", "b", "--access", "write")
	s.want("though the access it has may be said again", code == 0)
	_, errb, _ = s.run("x", "ask", "codex", "--name", "pr", "--", "-p", "review")
	s.want("a Codex flag its resume cannot take is said to hold for the first turn only", has(errb, "resume takes no -p"))
	s.run("x", "ask", "codex", "--name", "eq", "--", "--model=m9")
	s.run("y", "ask", "codex", "--name", "eq")
	s.want("a Codex flag written --model=x is kept on resume", has(s.call(len(strings.Split(strings.TrimSpace(cat(s.dir+"/log")), "\n"))-1), "resume t-1", "-m m9"))
	_, errb, code = s.run("", "ask", "codex", "review this", "--name", "pos")
	s.want("a prompt given as an argument is refused, not passed to the harness as a flag", code == 2 && has(errb, "standard input"))
	_, _, code = s.run("x", "ask", "codex", "--schema", ".")
	s.want("as is a schema that is no file", code == 2)
	_, _, code = s.run("", "status", "../x")
	s.want("a name is never a path", code == 2)

	out, _, code = s.run("", "config")
	s.want("config prints loaded panel, harnesses, named panels, and roles",
		code == 0 && has(out, "(loaded)", "Default panel: claude, codex, agy",
			"model=claude-opus-5-5 effort=high", "model=gpt-6.2-sol effort=high",
			"@quick", "claude, codex", "builder", "codex access=write"))

	os.WriteFile(s.dir+"/config.toml", []byte("[roles.bad]\nharness = \"grok\"\n"), 0o644)
	_, errb, code = s.run("x", "ask", "bad")
	s.want("a config naming an unknown harness is refused with its line", code == 2 && has(errb, "config.toml:2"))

	os.WriteFile(s.dir+"/config.toml", []byte("panel = [\"claude\", \"ghost\"]\n"), 0o644)
	_, errb, code = s.run("", "config")
	s.want("a panel referencing an unknown target is refused with its line", code == 2 && has(errb, "config.toml:1", "ghost"))

	os.WriteFile(s.dir+"/config.toml", []byte("[roles.claude]\nharness = \"claude\"\n"), 0o644)
	_, errb, code = s.run("", "config")
	s.want("[roles.<harness>] guides user to use [<harness>] instead", code == 2 && has(errb, "with [claude] instead of [roles.claude]"))

	os.Remove(s.dir + "/config.toml")
	_, errb, code = s.run("x", "ask", "nobody")
	s.want("an unknown role is refused", code == 2 && has(errb, "nobody"))
	_, _, code = s.run("", "ask", "codex")
	s.want("and an empty prompt", code == 2)
}

func TestWorkingAgent(t *testing.T) {
	s := scene(t)
	s.env = append(s.env, "FAKE_SLEEP=2")
	_, errb, code := s.run("slow", "ask", "codex", "--name", "a", "--timeout", "300ms")
	s.want("a wait that times out exits 124 and leaves the turn running", code == 124 && has(errb, "still working"))
	out, _, _ := s.run("", "status", "a")
	s.want("the agent is working", out == "working")
	_, _, code = s.run("again", "ask", "codex", "--name", "a")
	s.want("and is not prompted again meanwhile", code == 4)
	_, _, code = s.run("", "read", "a")
	s.want("nor read", code == 4)
	out, _, code = s.run("", "wait", "a")
	s.want("wait gives the answer of the turn nobody waited for", code == 0 && out == "codex heard slow")
	s.env = append(s.env, "FAKE_SLEEP=")
	s.run("next", "ask", "codex", "--name", "a")
	s.want("whose session the next turn resumes", has(s.call(1), "resume t-1"))

	s.env = append(s.env, "FAKE_SLEEP=1")
	codes := make(chan int, 2)
	for range 2 {
		go func() { _, _, c := s.run("both", "ask", "codex", "--name", "twin"); codes <- c }()
	}
	c1, c2 := <-codes, <-codes
	s.want("two asks of one name at once never share a turn: one is told it is working", c1+c2 == 4 && c1*c2 == 0 && cat(s.dir+"/state/agents/twin/2.prompt") == "")

	s.env = append(s.env, "FAKE_SLEEP=", "FAKE_DENY=1")
	out, errb, code = s.run("review", "ask", "agy", "--name", "d")
	s.want("agy stopped at a command it may not run is asked once to go on, and its answer given", code == 0 && has(out, "agy heard The shell command you tried") && has(errb, "asking it once") && cat(s.dir+"/state/agents/d/2.prompt") != "")

	s.env = append(s.env, "FAKE_DENY=", "FAKE_SLEEP=30")
	s.run("stuck", "ask", "agy", "--name", "b", "--timeout", "300ms")
	out, _, _ = s.run("", "stop", "b")
	s.want("stop ends a running turn", out == "b stopped")
	for i := 0; i < 20 && func() bool { o, _, _ := s.run("", "status", "b"); return o == "working" }(); i++ {
		time.Sleep(100 * time.Millisecond)
	}
	out, _, _ = s.run("", "status", "b")
	s.want("leaving the agent idle", out == "idle")
	out, _, _ = s.run("", "status")
	s.want("status with no name lists every agent", has(out, "a\tidle\tcodex\tturn 2", "b\tidle\tagy\tturn 1"))
}

func TestAgyFixes(t *testing.T) {
	s := scene(t)
	envLog := s.dir + "/env.log"
	s.env = append(s.env, "FAKE_ENV_LOG="+envLog)

	// agy read-only isolates git config; write access does not.
	_, _, code := s.run("hi", "ask", "agy", "--name", "ar")
	s.want("agy read succeeds", code == 0)
	_, _, code = s.run("hi", "ask", "agy", "--name", "aw", "--access", "write")
	s.want("agy write succeeds", code == 0)
	envLines := strings.Split(strings.TrimSpace(cat(envLog)), "\n")
	s.want("agy read sets GIT_CONFIG_GLOBAL=/dev/null and GIT_CONFIG_NOSYSTEM=1",
		len(envLines) >= 2 && has(envLines[0], "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1") && !has(envLines[1], "GIT_CONFIG_GLOBAL=/dev/null"))

	// Pretty-printed multi-line JSON and trailing log lines both parse cleanly.
	s.env = append(s.env, "FAKE_PRETTY=1")
	out, _, code := s.run("one", "ask", "agy", "--name", "ap")
	s.want("pretty-printed JSON parses", code == 0 && out == "agy pretty one")
	out, _, code = s.run("two", "ask", "agy", "--name", "ap")
	s.want("and its conversation_id is resumed", code == 0 && has(cat(s.dir+"/log"), "--conversation c-pretty"))

	s.env = append(s.env, "FAKE_PRETTY=", "FAKE_TRAILING=1")
	out, _, code = s.run("one", "ask", "agy", "--name", "at")
	s.want("trailing non-JSON line does not break parsing", code == 0 && out == "agy trail one")
	_, _, code = s.run("two", "ask", "agy", "--name", "at")
	s.want("and conversation_id is still resumed", code == 0 && has(cat(s.dir+"/log"), "--conversation c-trail"))

	// agy denied_actions nudge also fires when wait follows a timeout, preserving schema.
	s2 := scene(t)
	schema := s2.dir + "/s.json"
	os.WriteFile(schema, []byte(`{"type":"object"}`), 0o644)
	s2.env = append(s2.env, "FAKE_SLEEP=1", "FAKE_DENY=1")
	_, _, code = s2.run("review", "ask", "agy", "--name", "dw", "--schema", "s.json", "--timeout", "200ms")
	s2.want("slow agy times out with 124", code == 124)
	out, errb, code := s2.run("", "wait", "dw")
	s2.want("wait recovers from denied_actions with one nudge and preserves schema",
		code == 0 && out == `{"a":2}` && has(errb, "asking it once") && cat(s2.dir+"/state/agents/dw/2.schema") != "")
}

func TestPanel(t *testing.T) {
	// Concurrent 3-way run finishes in ~1x sleep time, not 3x.
	s := scene(t)
	s.env = append(s.env, "FAKE_SLEEP=1")
	start := time.Now()
	out, errb, code := s.run("check this", "panel", "claude,codex,agy")
	elapsed := time.Since(start)
	s.want("3-way panel succeeds concurrently", code == 0 && elapsed < 2500*time.Millisecond)
	s.want("auto-generated panel name printed to stderr", has(errb, "multimodel: panel panel-"))
	s.want("output has all three sections in order",
		has(out, "=== claude (harness=claude", "claude heard check this",
			"=== codex (harness=codex", "codex heard check this",
			"=== agy (harness=agy", "agy heard check this"))

	// --json + --schema + --out-dir + panel resume + single-agent follow-up.
	s = scene(t)
	schema := s.dir + "/s.json"
	os.WriteFile(schema, []byte(`{"type":"object"}`), 0o644)
	outDir := s.dir + "/out"
	out, _, code = s.run("spec v1", "panel", "claude,codex,agy", "--name", "spec1", "--schema", "s.json", "--out-dir", outDir, "--json")
	s.want("json panel with schema exits 0", code == 0)
	var m panelManifest
	s.want("stdout is valid panel JSON", json.Unmarshal([]byte(out), &m) == nil && m.Panel == "spec1" && len(m.Results) == 3)
	compact := func(raw json.RawMessage) string {
		var buf bytes.Buffer
		json.Compact(&buf, raw)
		return buf.String()
	}
	s.want("structured outputs and out-dir files populated",
		compact(m.Results[0].Structured) == `{"a":9007199254740993}` &&
			compact(m.Results[1].Structured) == `{"a":3}` &&
			compact(m.Results[2].Structured) == `{"a":2}` &&
			cat(filepath.Join(outDir, "claude.json")) == "{\"a\":9007199254740993}\n" &&
			cat(filepath.Join(outDir, "panel.json")) != "")

	// Round 2 on the same panel name resumes each agent; single-agent follow-up also works.
	out, _, code = s.run("spec v2", "panel", "claude,codex", "--name", "spec1")
	s.want("round 2 resumes panel agents", code == 0 && has(out, "claude heard spec v2", "codex heard spec v2"))
	out, _, code = s.run("follow up", "ask", "codex", "--name", "spec1-codex")
	s.want("single agent follow-up works on a panelist", code == 0 && out == "codex heard follow up")

	// Duplicate targets get disambiguated slots.
	out, _, code = s.run("dup", "panel", "claude,claude", "--name", "d1", "--json")
	var dm panelManifest
	s.want("duplicate targets get numbered slots",
		code == 0 && json.Unmarshal([]byte(out), &dm) == nil &&
			len(dm.Results) == 2 && dm.Results[0].Agent == "d1-claude-1" && dm.Results[1].Agent == "d1-claude-2")

	// Partial failure exits 3 while still returning the other answers.
	s = scene(t)
	s.env = append(s.env, "FAKE_FAIL_HARNESS=agy")
	out, _, code = s.run("diff", "panel", "claude,codex,agy", "--name", "p1", "--json")
	var pm panelManifest
	s.want("partial failure exits 3 with good answers preserved",
		code == 3 && json.Unmarshal([]byte(out), &pm) == nil &&
			pm.Results[0].Status == "ok" && pm.Results[1].Status == "ok" && pm.Results[2].Status == "no_answer" && pm.Results[2].Exit == 3)

	// Partial timeout exits 124 while returning fast answers and letting wait collect the slow one.
	s = scene(t)
	s.env = append(s.env, "FAKE_SLEEP_HARNESS=codex", "FAKE_SLEEP_FOR=2")
	out, _, code = s.run("slow diff", "panel", "claude,codex", "--name", "pt", "--timeout", "300ms", "--json")
	var tm panelManifest
	s.want("partial timeout exits 124 with fast answer and slow status=timeout",
		code == 124 && json.Unmarshal([]byte(out), &tm) == nil &&
			tm.Results[0].Status == "ok" && tm.Results[1].Status == "timeout" && tm.Results[1].Exit == 124)
	out, _, code = s.run("", "wait", "pt-codex")
	s.want("multimodel wait collects the timed-out panelist", code == 0 && out == "codex heard slow diff")

	// Usage errors exit 2 without starting any harness.
	s = scene(t)
	_, _, code = s.run("x", "panel", "claude,nobody")
	s.want("unknown target exits 2 and runs nothing", code == 2 && cat(s.dir+"/log") == "")
	_, _, code = s.run("", "panel", "claude,codex")
	s.want("empty prompt exits 2", code == 2 && cat(s.dir+"/log") == "")
	_, _, code = s.run("x", "panel", "@missing")
	s.want("unknown @preset exits 2", code == 2 && cat(s.dir+"/log") == "")

	// Zero-arg default panel, configured harness models, flags-before-target, and @preset.
	s = scene(t)
	os.WriteFile(s.dir+"/config.toml", []byte(`
panel = ["claude", "codex", "agy"]

[claude]
model = "claude-opus-5-5"
effort = "high"

[codex]
model = "gpt-6.2-sol"
effort = "high"

[agy]
model = "gemini-4-neon-high"

[panels]
quick = ["claude", "codex"]
`), 0o644)
	out, _, code = s.run("review spec", "panel", "--name", "def1")
	s.want("zero-arg panel uses default panel and configured models",
		code == 0 &&
			has(out, "claude heard review spec", "codex heard review spec", "agy heard review spec") &&
			has(cat(s.dir+"/log"), "--model claude-opus-5-5 --effort high", "-m gpt-6.2-sol", `model_reasoning_effort="high"`, "--model gemini-4-neon-high"))

	out, _, code = s.run("quick check", "panel", "@quick", "--name", "q1", "--json")
	var qm1 panelManifest
	s.want("@preset before flags runs named panel",
		code == 0 && json.Unmarshal([]byte(out), &qm1) == nil && len(qm1.Results) == 2 &&
			qm1.Results[0].Harness == "claude" && qm1.Results[1].Harness == "codex")

	out, _, code = s.run("quick check", "panel", "--json", "--name", "q2", "@quick")
	var qm2 panelManifest
	s.want("flags before @preset runs named panel",
		code == 0 && json.Unmarshal([]byte(out), &qm2) == nil && len(qm2.Results) == 2 &&
			qm2.Results[0].Harness == "claude" && qm2.Results[1].Harness == "codex")
}

func TestPanelCross(t *testing.T) {
	// Basic 3-way cross-pollination in text mode with --add-dir (verifies round 2 resumes cleanly).
	s := scene(t)
	outDir := s.dir + "/cross-out"
	out, _, code := s.run("brainstorm caching", "panel", "claude,codex,agy", "--name", "idea1", "--cross", "--add-dir", "/tmp", "--out-dir", outDir)
	s.want("3-way --cross succeeds", code == 0)
	s.want("text output includes both Round 1 and Round 2 sections",
		has(out, "## Round 1 (independent)", "## Round 2 (cross-pollinated)",
			"=== claude (harness=claude agent=idea1-claude status=ok) ===",
			"----- Peer A -----", "----- Peer B -----"))

	// Check anonymization: claude's round-2 prompt contains codex & agy round-1 answers as Peer A / Peer B, NOT its own.
	claudeR2Prompt := cat(s.dir + "/state/agents/idea1-claude/2.prompt")
	s.want("claude round-2 prompt has Peer A (codex) and Peer B (agy) and not its own round-1 answer",
		has(claudeR2Prompt, "----- Peer A -----\ncodex heard brainstorm caching", "----- Peer B -----\nagy heard brainstorm caching") &&
			!has(claudeR2Prompt, "claude heard brainstorm caching"))
	s.want("out-dir has r1, r2, and panel.json",
		cat(filepath.Join(outDir, "claude-r1.txt")) == "claude heard brainstorm caching\n" &&
			has(cat(filepath.Join(outDir, "claude-r2.txt")), "Peer A") &&
			cat(filepath.Join(outDir, "panel.json")) != "")

	// --cross-prompt implies --cross and uses custom prompt text; --json includes both round1 and final answer.
	s = scene(t)
	cp := s.dir + "/custom.txt"
	os.WriteFile(cp, []byte("Synthesize the strongest hybrid."), 0o644)
	out, _, code = s.run("design api", "panel", "claude,codex", "--name", "api1", "--cross-prompt", cp, "--json")
	var m panelManifest
	s.want("custom --cross-prompt JSON manifest has cross=true and round1 preserved",
		code == 0 && json.Unmarshal([]byte(out), &m) == nil && m.Cross && len(m.Results) == 2 &&
			m.Results[0].Round1 != nil && m.Results[0].Round1.Answer == "claude heard design api" &&
			has(m.Results[0].Answer, "Synthesize the strongest hybrid.", "----- Peer A -----", "codex heard design api") &&
			m.Results[1].Round1 != nil && has(m.Results[1].Answer, "claude heard design api"))

	// Partial Round 1 failure: remaining 2 panelists still cross-pollinate with each other; exit code stays 3.
	s = scene(t)
	s.env = append(s.env, "FAKE_FAIL_HARNESS=agy")
	out, _, code = s.run("hard problem", "panel", "claude,codex,agy", "--name", "part1", "--cross", "--json")
	var pm panelManifest
	s.want("partial round-1 failure still cross-pollinates surviving 2 panelists and exits 3",
		code == 3 && json.Unmarshal([]byte(out), &pm) == nil &&
			pm.Results[0].Round1 != nil && pm.Results[0].Status == "ok" && has(pm.Results[0].Answer, "codex heard hard problem") &&
			pm.Results[1].Round1 != nil && pm.Results[1].Status == "ok" && has(pm.Results[1].Answer, "claude heard hard problem") &&
			pm.Results[2].Round1 == nil && pm.Results[2].Status == "no_answer")

	// --cross with a single target is a usage error (exit 2) and runs nothing.
	s = scene(t)
	_, _, code = s.run("solo", "panel", "claude", "--cross")
	s.want("--cross with 1 target exits 2 and runs nothing", code == 2 && cat(s.dir+"/log") == "")
}

func TestPrune(t *testing.T) {
	s := scene(t)
	s.run("old", "ask", "codex", "--name", "old1")
	s.run("fresh", "ask", "codex", "--name", "fresh1")

	// Backdate old1's agent.json by 10 days.
	tenDaysAgo := time.Now().Add(-10 * 24 * time.Hour)
	os.Chtimes(s.dir+"/state/agents/old1/agent.json", tenDaysAgo, tenDaysAgo)

	// Start a running agent and backdate it too — prune must never delete a working agent.
	s.env = append(s.env, "FAKE_SLEEP=30")
	s.run("busy", "ask", "agy", "--name", "busy1", "--timeout", "200ms")
	os.Chtimes(s.dir+"/state/agents/busy1/agent.json", tenDaysAgo, tenDaysAgo)

	out, _, code := s.run("", "prune", "--older-than", "7d")
	s.want("prune removes only old idle agents", code == 0 && out == "old1")
	_, errOld := os.Stat(s.dir + "/state/agents/old1")
	_, errFresh := os.Stat(s.dir + "/state/agents/fresh1")
	_, errBusy := os.Stat(s.dir + "/state/agents/busy1")
	s.want("old1 gone, fresh1 and busy1 kept", os.IsNotExist(errOld) && errFresh == nil && errBusy == nil)

	out, _, code = s.run("", "prune", "--all")
	s.want("prune --all removes remaining idle agent but keeps busy1", code == 0 && out == "fresh1")
	_, errBusy = os.Stat(s.dir + "/state/agents/busy1")
	s.want("busy1 still kept", errBusy == nil)

	s.run("", "stop", "busy1")
	out, _, code = s.run("", "prune", "--all")
	s.want("stopped agent is now pruned by --all", code == 0 && out == "busy1")
}

func TestVersion(t *testing.T) {
	s := scene(t)
	out, _, code := s.run("", "version")
	s.want("version prints multimodel <version>", code == 0 && strings.HasPrefix(out, "multimodel ") && len(strings.Fields(out)) == 2)

	_, _, code = s.run("", "version", "extra")
	s.want("version rejects extra arguments", code == 2)
}
