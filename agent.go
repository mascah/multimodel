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
// in $GRAFT_STATE/agents/<name>/, which only its owner can read: agent.json,
// and per turn n its n.prompt, n.out, n.err, n.schema when one was given and,
// for Codex, n.last. Each turn is one process of the harness, started in a
// session of its own so it outlives a killed graft, with its prompt on its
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

// One graft at a time decides an agent's next turn or settles its last, so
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

// Asks the agent once and prints its answer. unlock ends the caller's hold
// on the agent, once the turn is recorded. Returns graft's exit status.
func (a *agent) turn(name, text, schema string, timeout time.Duration, unlock func()) int {
	var deadline time.Time // for the whole ask, a second try included
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}
	code := a.run(name, text, schema, deadline, unlock)
	if code == 3 && a.Harness == "agy" && a.Access != "write" && strings.Contains(cat(fmt.Sprintf("%s/%d.out", dirOf(name), a.Turn)), `"denied_actions"`) {
		fmt.Fprintf(os.Stderr, "graft: %s stopped at a command it may not run; asking it once to go on without\n", name)
		unlock = lock(name)
		if cur := stored(name); cur == nil || cur.Turn != a.Turn || cur.PID > 0 {
			unlock() // somebody else has asked it since
		} else {
			code = a.run(name, agyNudge, schema, deadline, unlock)
		}
	}
	if code == 0 || code == 3 {
		return a.report(name, a.Turn)
	}
	return code
}

// One turn: the prompt written beside the agent, its process started and
// recorded before graft waits for it. A wait that times out leaves the turn
// running. 0 is an answer, 3 none, 1 a harness that did not start, 124 a
// turn still running.
func (a *agent) run(name, text, schema string, deadline time.Time, unlock func()) int {
	defer unlock()
	a.Turn++
	p := fmt.Sprintf("%s/%d", dirOf(name), a.Turn)
	must(os.WriteFile(p+".prompt", []byte(text), 0o600))
	if schema != "" { // kept beside the turn: it says how to read the answer
		must(os.WriteFile(p+".schema", []byte(cat(schema)), 0o600))
		schema = p + ".schema"
	}
	resume := a.Turn > 1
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
			fmt.Fprintf(os.Stderr, "graft: %s did not start: %v\n", a.Harness, err)
			return 1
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
			fmt.Fprintf(os.Stderr, "graft: %s is still working; graft wait %s\n", name, name)
			return 124
		case err = <-done:
		}
		// A Claude session is made by its first turn: a first turn killed
		// after making it, or a later one before, is sent again the other way.
		if e := cat(p + ".err"); err != nil && try == 0 && a.Harness == "claude" &&
			(strings.Contains(e, "is already in use") || strings.Contains(e, "No conversation found")) {
			resume = !resume
			unlock = lock(name) // the second try is recorded as the first was
			if cur := stored(name); cur == nil || cur.Turn != a.Turn {
				unlock()
				return 3 // somebody else has asked it since
			}
			continue
		}
		break
	}
	unlock = lock(name)
	if cur := stored(name); cur != nil && cur.Turn == a.Turn && cur.PID == a.PID {
		a.settle(name)
	} else if cur != nil {
		*a = *cur // settled, or asked again, by another graft meanwhile
	}
	unlock()
	if _, ok := answer(a.Harness, p); ok {
		return 0
	}
	return 3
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
		return nil, err
	}
	e, err := os.OpenFile(p+".err", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	c.Stdin, c.Stdout, c.Stderr = in, o, e
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	c.Env = append(os.Environ(), "GRAFT_AGENT="+name)
	return c, nil
}

// Prints what turn n answered; with no answer, says why on standard error.
func (a *agent) report(name string, n int) int {
	p := fmt.Sprintf("%s/%d", dirOf(name), n)
	s, ok := answer(a.Harness, p)
	if ok {
		fmt.Println(strings.TrimRight(s, "\n"))
		return 0
	}
	if s == "" {
		s = cat(p + ".err")
		s = s[max(0, len(s)-2000):]
	}
	fmt.Fprintf(os.Stderr, "graft: %s's turn %d ended with no answer (%s.out, %s.err)\n%s\n", name, n, p, p, strings.TrimSpace(s))
	return 3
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
		fmt.Fprintln(os.Stderr, "graft:", err)
		os.Exit(1)
	}
}
