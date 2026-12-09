package main

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// An agent is a named conversation with one harness. Everything about it is
// in $MULTIMODEL_STATE/agents/<name>/, which only its owner can read: agent.json,
// and per turn n its n.prompt, n.out, n.err, n.schema when one was given and,
// for Codex, n.last. Each turn is one process of the harness, started in a
// session of its own so it outlives a killed multimodel, with its prompt on its
// standard input. The agent is working while that process runs; what the
// turn left is read from its files, so a turn nobody waited for is read the
// same as one somebody did.
type agent struct {
	Harness string   `json:"harness"`
	Role    string   `json:"role,omitempty"`
	Access  string   `json:"access,omitempty"`
	Model   string   `json:"model,omitempty"`
	Effort  string   `json:"effort,omitempty"`
	Dir     string   `json:"dir,omitempty"`     // where its turns run
	Args    []string `json:"args"`              // the harness's own flags, fixed when the agent is made
	Session string   `json:"session,omitempty"` // Claude's, chosen at start; Codex's and agy's, from a turn
	Turn    int      `json:"turn"`              // the latest turn
	PID     int      `json:"pid,omitempty"`     // its process
	Began   string   `json:"began,omitempty"`   // when that process began, as ps says, so a reused pid is not taken for it
}

func dirOf(name string) string { return state + "/agents/" + name }

// The agent as its file has it.
func stored(name string) *agent {
	b, err := os.ReadFile(dirOf(name) + "/agent.json")
	if err != nil {
		return nil
	}
	var a agent
	if json.Unmarshal(b, &a) != nil {
		return nil
	}
	return &a
}

// The agent as it stands: a turn that ended with nobody waiting is settled.
func load(name string) *agent {
	a := stored(name)
	if a != nil && a.PID > 0 && !a.running() {
		unlock := lock(name)
		if a = stored(name); a != nil && a.PID > 0 && !a.running() {
			a.settle(name)
		}
		unlock()
	}
	return a
}

// One multimodel at a time decides an agent's next turn or settles its last, so
// two asks of one name never share a turn. Unlocking twice is harmless.
func lock(name string) func() {
	f, err := os.OpenFile(dirOf(name)+"/lock", os.O_CREATE|os.O_RDWR, 0o600)
	must(err)
	must(syscall.Flock(int(f.Fd()), syscall.LOCK_EX))
	var once sync.Once
	return func() { once.Do(func() { f.Close() }) }
}

func (a *agent) save(name string) {
	b, _ := json.MarshalIndent(a, "", "  ")
	f := dirOf(name) + "/agent.json"
	must(os.WriteFile(f+".tmp", append(b, '\n'), 0o600))
	must(os.Rename(f+".tmp", f))
}

// The start time ps gives process pid, or "" when there is none.
func began(pid int) string {
	c := exec.Command("ps", "-o", "lstart=", "-p", strconv.Itoa(pid))
	c.Env = append(os.Environ(), "TZ=UTC", "LC_ALL=C") // the same words whoever asks
	b, err := c.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (a *agent) running() bool {
	return a != nil && a.PID > 0 && a.Began != "" && began(a.PID) == a.Began
}

// The turn is over: its session is kept for the next one. Under the lock.
func (a *agent) settle(name string) {
	if a.Session == "" {
		a.Session = session(a.Harness, cat(fmt.Sprintf("%s/%d.out", dirOf(name), a.Turn)))
	}
	a.PID, a.Began = 0, ""
	a.save(name)
}

// agy ends a headless turn, with nothing said, at a shell command outside
// the ones it may run. It is told so once, in the same conversation.
const agyNudge = "The shell command you tried is not available: this session is read-only and unattended, and a command outside its list ends your turn. Go on without it. Read and search with your file tools, or with only these commands: git diff, git log, git show, git status, git blame, ls, cat, head, tail, wc, rg, grep. Then give your whole answer to the request before this message."

// The result of one turn, without writing to standard output or error so
// concurrent callers (such as multimodel panel) can format results cleanly.
type turnResult struct {
	Code   int    // 0 answered, 1 failed to start, 3 no answer, 124 timed out
	Turn   int    // the turn number reported
	Answer string // the harness's answer when Code == 0
	Schema bool   // true when the turn requested --schema
	Err    string // diagnostic text when Code != 0
}

// Asks the agent once and returns its result. unlock ends the caller's hold
// on the agent, once the turn is recorded.
func (a *agent) turn(name, text, schema string, timeout time.Duration, unlock func(), onNudge func()) turnResult {
	var deadline time.Time // for the whole ask, a second try included
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}
	res := a.run(name, text, schema, deadline, unlock)
	if res.Code == 3 {
		if nudged, ok := a.nudgeIfDenied(name, res.Turn, deadline, onNudge); ok {
			res = nudged
		}
	}
	if res.Code == 0 || res.Code == 3 {
		return a.outcome(name, res.Turn)
	}
	return res
}

// If an agy read-only turn ended with denied_actions (and wasn't itself already
// a nudge), asks it once in the same conversation to continue without the command.
func (a *agent) nudgeIfDenied(name string, turn int, deadline time.Time, onNudge func()) (turnResult, bool) {
	if a.Harness != "agy" || a.Access == "write" || turn <= 0 {
		return turnResult{}, false
	}
	if !deadline.IsZero() && !time.Now().Before(deadline) {
		return turnResult{}, false
	}
	p := fmt.Sprintf("%s/%d", dirOf(name), turn)
	if cat(p+".prompt") == agyNudge || !strings.Contains(cat(p+".out"), `"denied_actions"`) {
		return turnResult{}, false
	}
	unlock := lock(name)
	cur := stored(name)
	if cur == nil || cur.Turn != turn || cur.PID > 0 {
		unlock() // somebody else has asked it since
		return turnResult{}, false
	}
	if onNudge != nil {
		onNudge()
	}
	*a = *cur
	schema := ""
	if cat(p+".schema") != "" {
		schema = p + ".schema"
	}
	return a.run(name, agyNudge, schema, deadline, unlock), true
}

// One turn: the prompt written beside the agent, its process started and
// recorded before multimodel waits for it. A wait that times out leaves the turn
// running. 0 is an answer, 3 none, 1 a harness that did not start, 124 a
// turn still running.
func (a *agent) run(name, text, schema string, deadline time.Time, unlock func()) turnResult {
	defer unlock()
	a.Turn++
	turn := a.Turn
	p := fmt.Sprintf("%s/%d", dirOf(name), turn)
	must(os.WriteFile(p+".prompt", []byte(text), 0o600))
	if schema != "" { // kept beside the turn: it says how to read the answer
		must(os.WriteFile(p+".schema", []byte(cat(schema)), 0o600))
		schema = p + ".schema"
	}
	resume := turn > 1
	for try := 0; ; try++ {
		c, err := a.command(name, p, schema, resume)
		if err == nil {
			err = c.Start()
			for _, f := range []any{c.Stdin, c.Stdout, c.Stderr} {
				f.(*os.File).Close() // the turn's own now
			}
		}
		if err != nil {
			a.Turn--
			return turnResult{Code: 1, Turn: turn, Err: fmt.Sprintf("%s did not start: %v", a.Harness, err)}
		}
		a.PID, a.Began = c.Process.Pid, began(c.Process.Pid)
		a.save(name)
		unlock()
		done := make(chan error, 1)
		go func() { done <- c.Wait() }()
		var late <-chan time.Time
		if !deadline.IsZero() {
			late = time.After(time.Until(deadline))
		}
		select {
		case <-late:
			return turnResult{Code: 124, Turn: turn, Err: fmt.Sprintf("%s is still working; multimodel wait %s", name, name)}
		case err = <-done:
		}
		// A Claude session is made by its first turn: a first turn killed
		// after making it, or a later one before, is sent again the other way.
		if e := cat(p + ".err"); err != nil && try == 0 && a.Harness == "claude" &&
			(strings.Contains(e, "is already in use") || strings.Contains(e, "No conversation found")) {
			resume = !resume
			unlock = lock(name) // the second try is recorded as the first was
			if cur := stored(name); cur == nil || cur.Turn != turn {
				unlock()
				return turnResult{Code: 3, Turn: turn} // somebody else has asked it since
			}
			continue
		}
		break
	}
	unlock = lock(name)
	if cur := stored(name); cur != nil && cur.Turn == turn && cur.PID == a.PID {
		a.settle(name)
	} else if cur != nil {
		*a = *cur // settled, or asked again, by another multimodel meanwhile
	}
	unlock()
	if _, ok := answer(a.Harness, p); ok {
		return turnResult{Code: 0, Turn: turn}
	}
	return turnResult{Code: 3, Turn: turn}
}

// The turn's process: the harness in the agent's folder, in a session of its
// own, reading the prompt and writing beside it.
func (a *agent) command(name, p, schema string, resume bool) (*exec.Cmd, error) {
	c := exec.Command(a.Harness, argv(a, p, schema, resume)...)
	c.Dir = a.Dir
	in, err := os.Open(p + ".prompt")
	if err != nil {
		return nil, err
	}
	o, err := os.OpenFile(p+".out", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		in.Close()
		return nil, err
	}
	e, err := os.OpenFile(p+".err", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		in.Close()
		o.Close()
		return nil, err
	}
	c.Stdin, c.Stdout, c.Stderr = in, o, e
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	c.Env = append(os.Environ(), "MULTIMODEL_AGENT="+name)
	if a.Harness == "agy" && a.Access != "write" {
		// agy's sandbox cannot read files in $HOME included from ~/.gitconfig.
		c.Env = append(c.Env, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	}
	return c, nil
}

// Reads what turn n answered, or why it had no answer.
func (a *agent) outcome(name string, n int) turnResult {
	p := fmt.Sprintf("%s/%d", dirOf(name), n)
	hasSchema := cat(p+".schema") != ""
	s, ok := answer(a.Harness, p)
	if ok {
		return turnResult{Code: 0, Turn: n, Answer: strings.TrimRight(s, "\n"), Schema: hasSchema}
	}
	if s == "" {
		s = cat(p + ".err")
		s = s[max(0, len(s)-2000):]
	}
	msg := fmt.Sprintf("%s's turn %d ended with no answer (%s.out, %s.err)", name, n, p, p)
	if s = strings.TrimSpace(s); s != "" {
		msg += "\n" + s
	}
	return turnResult{Code: 3, Turn: n, Schema: hasSchema, Err: msg}
}

// Prints a turn result and returns multimodel's exit status.
func printResult(r turnResult) int {
	if r.Code == 0 {
		fmt.Println(r.Answer)
		return 0
	}
	if r.Err != "" {
		fmt.Fprintf(os.Stderr, "multimodel: %s\n", r.Err)
	}
	return r.Code
}

// Prints what turn n answered; with no answer, says why on standard error.
func (a *agent) report(name string, n int) int {
	return printResult(a.outcome(name, n))
}

func uuid() string {
	b := make([]byte, 16)
	rand.Read(b)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func cat(f string) string {
	b, _ := os.ReadFile(f)
	return string(b)
}

func parse(s string) map[string]any {
	var x map[string]any
	json.Unmarshal([]byte(s), &x)
	return x
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "multimodel:", err)
		os.Exit(1)
	}
}
