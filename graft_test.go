package main

import (
	"bytes"
	"os"
	"os/exec"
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
p=$(cat)
[ -n "$FAKE_SLEEP" ] && sleep "$FAKE_SLEEP"
case $h in
claude)
  so=; case "$*" in *--json-schema*) [ -z "$FAKE_NOSTRUCT" ] && so=',"structured_output":{"a":9007199254740993}';; esac
  if [ -n "$FAKE_SILENT" ]; then echo '{"type":"result","is_error":true,"result":"usage limit reached"}'
  else echo '{"type":"system"}'; echo "{\"type\":\"result\",\"is_error\":false,\"result\":\"claude heard $p\"$so}"; echo '{"type":"system","subtype":"task_notification"}'; fi ;;
agy)
  if [ -n "$FAKE_SILENT" ]; then echo '{"conversation_id":"c-1","status":"ERROR","response":""}'
  elif [ -n "$FAKE_DENY" ] && ! grep -q conversation "$FAKE_LOG.deny" 2>/dev/null; then echo conversation > "$FAKE_LOG.deny"; echo '{"conversation_id":"c-1","status":"SUCCESS","response":"","denied_actions":[{"action":"command"}]}'
  elif [ -n "$FAKE_PROSE" ]; then echo '{"conversation_id":"c-1","status":"SUCCESS","response":"Prose first. {\"a\":1}","structured_output":{"a":1}}'
  else echo "{\"conversation_id\":\"c-1\",\"status\":\"SUCCESS\",\"response\":\"agy heard $p\"}"; fi ;;
codex)
  out=; prev=; for a in "$@"; do [ "$prev" = "-o" ] && out=$a; prev=$a; done
  echo '{"type":"thread.started","thread_id":"t-1"}'
  if [ -n "$FAKE_SILENT" ]; then echo '{"type":"turn.failed","error":{"message":"usage limit reached"}}'
  else printf 'codex heard %s' "$p" > "$out"; echo '{"type":"turn.completed"}'; fi ;;
esac
`

func TestMain(m *testing.M) {
	d, _ := os.MkdirTemp("", "graft-test")
	bin = d + "/graft"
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
	return &sc{t, d, []string{"GRAFT_STATE=" + d + "/state", "GRAFT_ROLES=" + d + "/roles", "FAKE_LOG=" + d + "/log"}}
}

// Runs graft with the prompt on its standard input: its output, what it said
// on standard error, and its exit status.
func (s *sc) graft(prompt string, args ...string) (string, string, int) {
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
		"claude": {[]string{"-p --output-format stream-json --verbose --session-id ", "--restricted --tools Read,Grep,Glob --strict-mcp-config"}, []string{"--resume ", "--restricted --tools Read,Grep,Glob --strict-mcp-config"}},
		"codex":  {[]string{"codex exec -s read-only --skip-git-repo-check --json -o ", "/1.last -"}, []string{`codex exec resume t-1 -c sandbox_mode="read-only" --skip-git-repo-check --json -o `, "/2.last -"}},
		"agy":    {[]string{"agy --output-format json --mode plan --sandbox --settings {", "command(git diff)"}, []string{"agy --output-format json --conversation c-1 --mode plan --sandbox --settings {"}},
	} {
		t.Run(h, func(t *testing.T) {
			s := scene(t)
			out, _, code := s.graft("one", "ask", h, "--name", "a")
			s.want("the first turn answers with what the harness said", code == 0 && out == h+" heard one")
			s.want("with read access, the harness's own flags, and no session to resume", has(s.call(0), w.first...) && !has(s.call(0), "resume") && !has(s.call(0), "--conversation"))
			out, _, code = s.graft("two", "ask", h, "--name", "a")
			s.want("the second turn resumes the first's session, its access kept", code == 0 && out == h+" heard two" && has(s.call(1), w.again...))
			s.want("each prompt is kept beside the agent", cat(s.dir+"/state/agents/a/2.prompt") == "two")
			out, _, code = s.graft("", "read", "a")
			s.want("read prints the latest answer again", code == 0 && out == h+" heard two")
			out, _, _ = s.graft("", "status", "a")
			s.want("and the agent is idle", out == "idle")

			_, errb, code := s.graft("x", "ask", h, "--name", "quiet")
			s.want("a made-up control", code == 0 && errb == "")
			s.env = append(s.env, "FAKE_SILENT=1")
			_, errb, code = s.graft("x", "ask", h, "--name", "quiet")
			s.want("a turn that ends with no answer exits 3 and says what the harness said", code == 3 && has(errb, "ended with no answer") && (h == "agy" || has(errb, "usage limit reached")))
			st, _ := os.Stat(s.dir + "/state/agents/a")
			s.want("and only its owner can read what an agent keeps", st.Mode().Perm() == 0o700)
		})
	}
}

func TestRolesAndFlags(t *testing.T) {
	s := scene(t)
	out, _, code := s.graft("x", "ask", "reviewer", "--name", "r")
	s.want("with no roles file the reviewer is codex", code == 0 && has(out, "codex heard"))
	_, errb, _ := s.graft("x", "ask", "arbiter")
	s.want("the arbiter is agy, and an unnamed agent is named on standard error", has(s.call(1), "agy ") && has(errb, "graft: agent arbiter-"))

	os.WriteFile(s.dir+"/roles", []byte("# mine\nreviewer agy model=g4 effort=high\nbuilder codex access=write # writes\n"), 0o644)
	s.graft("x", "ask", "reviewer", "--name", "r2")
	s.want("the file's line replaces the built-in role, with its model and effort", has(s.call(2), "agy --output-format json --mode plan --sandbox --settings {", "} --model g4 --effort high"))
	s.graft("x", "ask", "builder", "--name", "b", "--add-dir", "/tmp/a", "--add-dir", "/tmp/b", "--effort", "low", "--", "-c", "x=1")
	s.want("write access, a flag's override, added folders and the harness's own flags reach the first turn",
		has(s.call(3), `codex exec -s workspace-write --skip-git-repo-check -c model_reasoning_effort="low" --add-dir /tmp/a --add-dir /tmp/b -c x=1 --json`))
	s.graft("y", "ask", "builder", "--name", "b")
	s.want("and a resume, where Codex takes them as config",
		has(s.call(4), `resume t-1 -c sandbox_mode="workspace-write"`, `-c model_reasoning_effort="low"`, "-c x=1", `writable_roots=["/tmp/a","/tmp/b"]`) && !has(s.call(4), "--add-dir"))
	s.graft("x", "ask", "claude", "--name", "w", "--access", "write", "--model", "opus")
	s.want("a harness is named directly, Claude writing in auto mode", has(s.call(5), "--permission-mode auto --model opus") && !has(s.call(5), "--tools"))

	schema := s.dir + "/s.json"
	os.WriteFile(schema, []byte(`{"type":"object"}`), 0o644)
	out, _, _ = s.graft("x", "ask", "claude", "--name", "sc", "--schema", "s.json")
	s.want("a schema turn answers with the object alone, its numbers as the harness gave them", out == `{"a":9007199254740993}`)
	s.graft("x", "ask", "codex", "--name", "sx", "--schema", "s.json")
	s.want("a schema goes to Claude as text and to Codex as a file, kept beside the turn", has(s.call(6), `--json-schema {"type":"object"}`) && has(s.call(7), "--output-schema ", "/agents/sx/1.schema"))

	s.env = append(s.env, "FAKE_PROSE=1")
	out, _, _ = s.graft("x", "ask", "agy", "--name", "sa", "--schema", "s.json")
	s.want("and agy's structured answer is the object alone, without the prose before it", out == `{"a":1}` && has(s.call(8), "--json-schema "))
	out, _, _ = s.graft("x", "ask", "agy", "--name", "sa")
	s.want("while a later turn with no schema answers in prose, though agy repeats the object", out == `Prose first. {"a":1}`)

	s.env = append(s.env, "FAKE_PROSE=", "FAKE_NOSTRUCT=1")
	_, _, code = s.graft("x", "ask", "claude", "--name", "ns", "--schema", "s.json")
	s.want("a schema turn the harness answered in prose alone is no answer", code == 3)

	_, errb, code = s.graft("x", "ask", "agy", "--name", "b")
	s.want("an agent is asked as the role it was made as", code == 2 && has(errb, "ask it as builder"))
	_, _, code = s.graft("x", "ask", "builder", "--name", "b", "--access", "read")
	s.want("and not for another access than it has", code == 2)
	_, _, code = s.graft("x", "ask", "builder", "--name", "b", "--access", "write")
	s.want("though the access it has may be said again", code == 0)
	_, errb, _ = s.graft("x", "ask", "codex", "--name", "pr", "--", "-p", "review")
	s.want("a Codex flag its resume cannot take is said to hold for the first turn only", has(errb, "resume takes no -p"))
	s.graft("x", "ask", "codex", "--name", "eq", "--", "--model=m9")
	s.graft("y", "ask", "codex", "--name", "eq")
	s.want("a Codex flag written --model=x is kept on resume", has(s.call(len(strings.Split(strings.TrimSpace(cat(s.dir+"/log")), "\n"))-1), "resume t-1", "-m m9"))
	_, errb, code = s.graft("", "ask", "codex", "review this", "--name", "pos")
	s.want("a prompt given as an argument is refused, not passed to the harness as a flag", code == 2 && has(errb, "standard input"))
	_, _, code = s.graft("x", "ask", "codex", "--schema", ".")
	s.want("as is a schema that is no file", code == 2)
	_, _, code = s.graft("", "status", "../x")
	s.want("a name is never a path", code == 2)

	out, _, _ = s.graft("", "roles")
	s.want("roles prints the roles in effect", has(out, "arbiter agy", "builder codex access=write", "reviewer agy model=g4 effort=high"))
	os.WriteFile(s.dir+"/roles", []byte("reviewer grok\n"), 0o644)
	_, errb, code = s.graft("x", "ask", "reviewer")
	s.want("a roles file naming an unknown harness is refused with its line", code == 2 && has(errb, "roles:1"))
	_, errb, code = s.graft("x", "ask", "nobody")
	s.want("as is a role nobody defined", code == 2)
	_, _, code = s.graft("", "ask", "codex")
	s.want("and an empty prompt", code == 2)
}

func TestWorkingAgent(t *testing.T) {
	s := scene(t)
	s.env = append(s.env, "FAKE_SLEEP=2")
	_, errb, code := s.graft("slow", "ask", "codex", "--name", "a", "--timeout", "300ms")
	s.want("a wait that times out exits 124 and leaves the turn running", code == 124 && has(errb, "still working"))
	out, _, _ := s.graft("", "status", "a")
	s.want("the agent is working", out == "working")
	_, _, code = s.graft("again", "ask", "codex", "--name", "a")
	s.want("and is not prompted again meanwhile", code == 4)
	_, _, code = s.graft("", "read", "a")
	s.want("nor read", code == 4)
	out, _, code = s.graft("", "wait", "a")
	s.want("wait gives the answer of the turn nobody waited for", code == 0 && out == "codex heard slow")
	s.env = append(s.env, "FAKE_SLEEP=")
	s.graft("next", "ask", "codex", "--name", "a")
	s.want("whose session the next turn resumes", has(s.call(1), "resume t-1"))

	s.env = append(s.env, "FAKE_SLEEP=1")
	codes := make(chan int, 2)
	for range 2 {
		go func() { _, _, c := s.graft("both", "ask", "codex", "--name", "twin"); codes <- c }()
	}
	c1, c2 := <-codes, <-codes
	s.want("two asks of one name at once never share a turn: one is told it is working", c1+c2 == 4 && c1*c2 == 0 && cat(s.dir+"/state/agents/twin/2.prompt") == "")

	s.env = append(s.env, "FAKE_SLEEP=", "FAKE_DENY=1")
	out, errb, code = s.graft("review", "ask", "agy", "--name", "d")
	s.want("agy stopped at a command it may not run is asked once to go on, and its answer given", code == 0 && has(out, "agy heard The shell command you tried") && has(errb, "asking it once") && cat(s.dir+"/state/agents/d/2.prompt") != "")

	s.env = append(s.env, "FAKE_DENY=", "FAKE_SLEEP=30")
	s.graft("stuck", "ask", "agy", "--name", "b", "--timeout", "300ms")
	out, _, _ = s.graft("", "stop", "b")
	s.want("stop ends a running turn", out == "b stopped")
	for i := 0; i < 20 && func() bool { o, _, _ := s.graft("", "status", "b"); return o == "working" }(); i++ {
		time.Sleep(100 * time.Millisecond)
	}
	out, _, _ = s.graft("", "status", "b")
	s.want("leaving the agent idle", out == "idle")
	out, _, _ = s.graft("", "status")
	s.want("status with no name lists every agent", has(out, "a\tidle\tcodex\tturn 2", "b\tidle\tagy\tturn 1"))
}
