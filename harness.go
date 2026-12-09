package main

import (
	"encoding/json"
	"strconv"
	"strings"
)

// What multimodel knows of each harness: its flags for an agent, the arguments of
// one turn, and where a turn leaves its session and its answer. Each was
// checked against the CLI itself; the README says what was seen.
var harnesses = []string{"claude", "codex", "agy"}

// The read-only tools and git commands Claude may run with read access.
const claudeReads = "Read,Grep,Glob,Bash(git diff *),Bash(git diff),Bash(git log *),Bash(git log),Bash(git show *),Bash(git show),Bash(git status *),Bash(git status),Bash(git blame *),Bash(git rev-parse *),Bash(git ls-files *),Bash(git ls-files)"

// The shell commands agy may run with read access. Any other ends its turn.
const agyReads = `{"permissions":{"allow":["command(git diff)","command(git log)","command(git show)","command(git status)","command(git blame)","command(ls)","command(cat)","command(head)","command(tail)","command(wc)","command(rg)","command(grep)"]}}`

// The flags an agent keeps for all its turns. Read access is the harness's
// own enforced kind: Claude restricted to its reading tools and read-only
// git commands (with no user settings, hooks or MCP servers); Codex's
// read-only sandbox; agy's plan mode, which refuses edits, in its terminal
// sandbox with a short list of commands.
func flags(r role, addDirs []string) []string {
	var f []string
	write := r.Access == "write"
	switch r.Harness {
	case "claude":
		if write {
			f = append(f, "--permission-mode", "auto")
		} else {
			f = append(f, "--restricted", "--tools", "Read,Grep,Glob,Bash", "--permission-mode", "dontAsk", "--permission-prompts", "none", "--allowedTools", claudeReads, "--strict-mcp-config")
		}
		if r.Model != "" {
			f = append(f, "--model", r.Model)
		}
		if r.Effort != "" {
			f = append(f, "--effort", r.Effort)
		}
	case "codex":
		if write {
			f = append(f, "-s", "workspace-write")
		} else {
			f = append(f, "-s", "read-only")
		}
		f = append(f, "--skip-git-repo-check")
		if r.Model != "" {
			f = append(f, "-m", r.Model)
		}
		if r.Effort != "" {
			f = append(f, "-c", "model_reasoning_effort="+strconv.Quote(r.Effort))
		}
	case "agy":
		if write {
			f = append(f, "--mode", "auto")
		} else {
			f = append(f, "--mode", "plan", "--sandbox", "--settings", agyReads)
		}
		if r.Model != "" {
			f = append(f, "--model", r.Model)
		}
		if r.Effort != "" {
			f = append(f, "--effort", r.Effort)
		}
	}
	for _, d := range addDirs {
		f = append(f, "--add-dir", d)
	}
	return f
}

// What codex exec resume can be given again, under the spelling it takes:
// flags with a value, and switches. Any other flag holds for the first turn.
var codexValue = map[string]string{"-s": "-s", "--sandbox": "-s", "-c": "-c", "--config": "-c", "-m": "-m", "--model": "-m", "--add-dir": "--add-dir"}
var codexSwitch = map[string]bool{"--skip-git-repo-check": true, "--ephemeral": true, "--ignore-user-config": true, "--ignore-rules": true}

// The arguments of one turn, its prompt on standard input.
func argv(a *agent, p, schema string, resume bool) []string {
	switch a.Harness {
	case "claude":
		args := []string{"-p", "--output-format", "stream-json", "--verbose"}
		if resume {
			args = append(args, "--resume", a.Session)
		} else {
			args = append(args, "--session-id", a.Session)
		}
		args = append(args, a.Args...)
		if schema != "" {
			args = append(args, "--json-schema", cat(schema)) // Claude takes the schema itself, not its file
		}
		return args
	case "agy": // no -p: it would take the next flag as the prompt
		args := []string{"--output-format", "json"}
		if a.Session != "" {
			args = append(args, "--conversation", a.Session)
		}
		args = append(args, a.Args...)
		if schema != "" {
			args = append(args, "--json-schema", schema)
		}
		return args
	}
	args := []string{"exec"}
	if a.Session == "" {
		args = append(args, a.Args...)
	} else {
		// codex exec resume takes no -s, --add-dir or profile, and falls back
		// to the default model: each goes again, the sandbox as config.
		args = append(args, "resume", a.Session)
		var roots []string
		for i := 0; i < len(a.Args); i++ {
			f := a.Args[i]
			if codexSwitch[f] {
				args = append(args, f)
				continue
			}
			k, ok := codexValue[f]
			if !ok || i+1 >= len(a.Args) {
				continue
			}
			i++
			switch v := a.Args[i]; k {
			case "-s":
				args = append(args, "-c", "sandbox_mode="+strconv.Quote(v))
			case "--add-dir":
				roots = append(roots, strconv.Quote(v))
			default:
				args = append(args, k, v)
			}
		}
		if len(roots) > 0 {
			args = append(args, "-c", "sandbox_workspace_write.writable_roots=["+strings.Join(roots, ",")+"]")
		}
	}
	args = append(args, "--json", "-o", p+".last")
	if schema != "" {
		args = append(args, "--output-schema", schema)
	}
	return append(args, "-")
}

// The session a turn's output names: Codex's thread, in the event that starts it;
// agy's conversation, in its one object. Claude's is chosen before its
// first turn.
func session(harness, out string) string {
	var s any
	switch harness {
	case "codex":
		s = parse(lastEvent(out, "thread.started"))["thread_id"]
	case "agy":
		s = parse(agyJSON(out))["conversation_id"]
	}
	id, _ := s.(string)
	return id
}

// What the turn whose files are p.* answered. Not ok is a turn that ended
// with no answer, as at a usage limit, with what the harness said of it.
// A turn given a schema answers with the object alone, as the harness gave
// it: agy's text has prose before it, and repeats an earlier turn's object
// on turns that gave none.
func answer(harness, p string) (string, bool) {
	out := cat(p + ".out")
	if harness == "codex" {
		if s := cat(p + ".last"); strings.TrimSpace(s) != "" {
			return s, true
		}
		for _, typ := range []string{"turn.failed", "error"} {
			if x := parse(lastEvent(out, typ)); x != nil {
				b, _ := json.Marshal(x)
				return string(b), false
			}
		}
		return "", false
	}
	var x struct {
		Type, Result, Status, Response string
		IsError                        bool            `json:"is_error"`
		Structured                     json.RawMessage `json:"structured_output"`
	}
	text, ok := "", false
	if harness == "claude" { // its result may be followed by other events
		json.Unmarshal([]byte(lastEvent(out, "result")), &x)
		text, ok = x.Result, x.Type == "result" && !x.IsError
	} else {
		raw := agyJSON(out)
		json.Unmarshal([]byte(raw), &x)
		text, ok = x.Response, x.Status == "SUCCESS"
		if !ok && text == "" {
			text = raw // what agy said of its failure
		}
	}
	if cat(p+".schema") != "" {
		if o := string(x.Structured); ok && o != "" && o != "null" {
			return o, true
		}
		return text, false
	}
	return text, ok && text != ""
}

// The last line of out that is an event of this type; of any, with "".
func lastEvent(out, typ string) string {
	ls := strings.Split(strings.TrimSpace(out), "\n")
	for i := len(ls) - 1; i >= 0; i-- {
		if typ == "" || parse(ls[i])["type"] == typ {
			return ls[i]
		}
	}
	return ""
}

// agy's JSON response: the whole output if it is one JSON object (including
// pretty-printed JSON), otherwise the last line that parses as a JSON object.
func agyJSON(out string) string {
	trimmed := strings.TrimSpace(out)
	if parse(trimmed) != nil {
		return trimmed
	}
	ls := strings.Split(trimmed, "\n")
	for i := len(ls) - 1; i >= 0; i-- {
		if parse(ls[i]) != nil {
			return ls[i]
		}
	}
	return lastEvent(out, "")
}
