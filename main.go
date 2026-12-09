// multimodel runs coding agents headless across Claude Code, Codex and
// Antigravity, individually or as a parallel panel with optional peer critique.
package main

import (
	"crypto/rand"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
)

const usage = `multimodel: run coding agents headless across Claude Code, Codex and Antigravity.

  multimodel ask <role|harness> [--name N] [--dir D] [--access read|write] [--model M] [--effort E]
                 [--add-dir D]... [--schema F] [--timeout T] [-- harness flags]
        The prompt on standard input, the answer on standard output. --name
        continues that agent's conversation, or makes it; without it a new
        agent is made and named on standard error. --schema is a JSON Schema
        file the answer must fit. All else is fixed when the agent is made.
  multimodel panel <target>[,<target>...] [--name N] [--dir D] [--access read|write]
                   [--add-dir D]... [--schema F] [--timeout T] [--out-dir D] [--json]
                   [--cross] [--cross-prompt F]
        Run one prompt on standard input across several roles or harnesses in
        parallel, each as agent <name>-<slot>. With --cross, run a second round
        where each panelist critiques and revises after seeing anonymized peer
        answers. Partial answers are still reported on failure or timeout.
  multimodel wait <name> [--timeout T]   wait for its running turn, then print its answer
  multimodel read <name>                 print its latest answer
  multimodel status [--json] [<name>]    working, idle or none; with no name, every agent
  multimodel stop <name>                 end its running turn
  multimodel prune [--older-than 7d] [--all]  remove idle agents older than duration
  multimodel roles                       the roles in effect, and the harnesses installed

A role is a line of ~/.config/multimodel/roles (or $MULTIMODEL_ROLES):
  <role> <harness> [model=M] [effort=E] [access=read|write]
Without the file, reviewer is codex and arbiter is agy. Harnesses: claude, codex, agy.
Agents are kept under ~/.local/state/multimodel (or $MULTIMODEL_STATE).

Exit: 0 answered, 1 failed, 2 usage, 3 no answer (or partial panel),
4 the agent is still working, 124 timed out waiting (the turn goes on).
`

var state = func() string {
	s := os.Getenv("MULTIMODEL_STATE")
	if s == "" {
		if s = os.Getenv("XDG_STATE_HOME"); s == "" {
			s = os.Getenv("HOME") + "/.local/state"
		}
		s += "/multimodel"
	}
	s, _ = filepath.Abs(s)
	return s
}()

var nameOK = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func main() {
	cmds := map[string]func([]string) int{"ask": ask, "panel": panel, "wait": wait, "read": read, "status": status, "stop": stop, "prune": prune, "roles": listRoles}
	if len(os.Args) > 1 {
		if f, ok := cmds[os.Args[1]]; ok {
			os.Exit(f(os.Args[2:]))
		}
		if slices.Contains([]string{"help", "-h", "--help"}, os.Args[1]) {
			fmt.Print(usage)
			return
		}
	}
	fmt.Fprint(os.Stderr, usage)
	os.Exit(2)
}

func bad(format string, a ...any) int {
	fmt.Fprintf(os.Stderr, "multimodel: "+format+"\n", a...)
	return 2
}

type role struct{ Harness, Model, Effort, Access string }

func rolesFile() string {
	if f := os.Getenv("MULTIMODEL_ROLES"); f != "" {
		return f
	}
	c := os.Getenv("XDG_CONFIG_HOME")
	if c == "" {
		c = os.Getenv("HOME") + "/.config"
	}
	return c + "/multimodel/roles"
}

// The roles in effect: the two built in, then the file's, a role a line.
func roles() (map[string]role, error) {
	rs := map[string]role{"reviewer": {Harness: "codex"}, "arbiter": {Harness: "agy"}}
	b, err := os.ReadFile(rolesFile())
	if os.IsNotExist(err) {
		return rs, nil
	} else if err != nil {
		return nil, err
	}
	for i, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(strings.SplitN(l, "#", 2)[0])
		if len(f) == 0 {
			continue
		}
		at := fmt.Sprintf("%s:%d", rolesFile(), i+1)
		if len(f) < 2 || !slices.Contains(harnesses, f[1]) {
			return nil, fmt.Errorf("%s: want <role> <harness> [key=value]..., the harness one of %s", at, strings.Join(harnesses, ", "))
		}
		r := role{Harness: f[1]}
		for _, kv := range f[2:] {
			k, v, _ := strings.Cut(kv, "=")
			switch {
			case k == "model" && v != "":
				r.Model = v
			case k == "effort" && v != "":
				r.Effort = v
			case k == "access" && (v == "read" || v == "write"):
				r.Access = v
			default:
				return nil, fmt.Errorf("%s: %q is not model=M, effort=E or access=read|write", at, kv)
			}
		}
		rs[f[0]] = r
	}
	return rs, nil
}

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(s string) error { *m = append(*m, s); return nil }

func flagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	return fs
}

// A name is one conversation: asking it as another role, or for another
// folder or access than it has, is refused rather than quietly ignored.
func checkTaken(a *agent, target, name, dirFlag, accessFlag, modelFlag, effortFlag string, addDirs, rest []string) (int, string) {
	who := a.Role
	if who == "" {
		who = a.Harness
	}
	d, _ := filepath.Abs(dirFlag)
	switch {
	case a.running():
		return 4, fmt.Sprintf("%s is still working; multimodel wait %s", name, name)
	case target != who:
		return 2, fmt.Sprintf("%s is a %s agent: ask it as %s, or use another name", name, who, who)
	case dirFlag != "" && d != a.Dir, accessFlag != "" && accessFlag != a.Access, modelFlag != "" && modelFlag != a.Model, effortFlag != "" && effortFlag != a.Effort, len(addDirs)+len(rest) > 0:
		return 2, fmt.Sprintf("%s exists, with %s access in %s: its folder, access, model, effort and flags are fixed, so leave those out or use another name", name, a.Access, a.Dir)
	}
	return 0, ""
}

func resolveNewAgent(target string, rs map[string]role, accessFlag, modelFlag, effortFlag, dirAbs string, addDirs, rest []string) (*agent, string) {
	r, ok := rs[target]
	if !ok {
		if !slices.Contains(harnesses, target) {
			return nil, fmt.Sprintf("%q is no role of %s and no harness (%s)", target, rolesFile(), strings.Join(harnesses, ", "))
		}
		r = role{Harness: target}
	}
	for _, o := range []struct{ to *string; from string }{{&r.Access, accessFlag}, {&r.Model, modelFlag}, {&r.Effort, effortFlag}} {
		if o.from != "" {
			*o.to = o.from
		}
	}
	if r.Access == "" {
		r.Access = "read"
	}
	if r.Access != "read" && r.Access != "write" {
		return nil, fmt.Sprintf("access is read or write, not %q", r.Access)
	}
	if r.Harness == "codex" {
		var split []string // --model=x as --model x, so a resume finds it
		for _, f := range rest {
			if k, v, ok := strings.Cut(f, "="); ok && codexValue[k] != "" {
				split = append(split, k, v)
				continue
			}
			if _, carried := codexValue[f]; strings.HasPrefix(f, "-") && !carried && !codexSwitch[f] {
				fmt.Fprintf(os.Stderr, "multimodel: codex exec resume takes no %s: it holds for the first turn only\n", f)
			}
			split = append(split, f)
		}
		rest = split
	}
	a := &agent{Harness: r.Harness, Role: target, Access: r.Access, Model: r.Model, Effort: r.Effort, Dir: dirAbs, Args: append(flags(r, addDirs), rest...)}
	if a.Harness == "claude" {
		a.Session = uuid()
	}
	return a, ""
}

func ask(args []string) int {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return bad("ask: name a role or a harness first")
	}
	fs := flagSet("ask")
	name := fs.String("name", "", "")
	dir := fs.String("dir", "", "")
	access := fs.String("access", "", "")
	model := fs.String("model", "", "")
	effort := fs.String("effort", "", "")
	schema := fs.String("schema", "", "")
	timeout := fs.Duration("timeout", 0, "")
	var addDirs multi
	fs.Var(&addDirs, "add-dir", "")
	if fs.Parse(args[1:]) != nil {
		return 2
	}
	if *name == "" {
		b := make([]byte, 3)
		rand.Read(b)
		*name = fmt.Sprintf("%s-%x", args[0], b)
		fmt.Fprintln(os.Stderr, "multimodel: agent", *name)
	}
	if !nameOK.MatchString(*name) {
		return bad("ask: a name is letters, digits, dots, dashes and underscores, not %q", *name)
	}
	if *schema != "" {
		if b, err := os.ReadFile(*schema); err != nil || parse(string(b)) == nil {
			return bad("ask: %s is no JSON Schema file", *schema)
		}
		*schema, _ = filepath.Abs(*schema)
	}
	rest := fs.Args() // the harness's own flags, which only -- hands over
	if len(rest) > 0 && args[len(args)-len(rest)-1] != "--" {
		return bad("ask: the prompt goes on standard input, and the harness's own flags after --: what is %q?", rest[0])
	}
	taken := func(a *agent) int {
		code, msg := checkTaken(a, args[0], *name, *dir, *access, *model, *effort, addDirs, rest)
		if code == 4 {
			fmt.Fprintf(os.Stderr, "multimodel: %s\n", msg)
		} else if code != 0 {
			return bad("ask: %s", msg)
		}
		return code
	}
	a := load(*name)
	if a != nil {
		if code := taken(a); code != 0 {
			return code
		}
	} else {
		rs, err := roles()
		if err != nil {
			return bad("%v", err)
		}
		d, err := filepath.Abs(*dir)
		if st, e := os.Stat(d); err != nil || e != nil || !st.IsDir() {
			return bad("ask: no folder %s", *dir)
		}
		for i, x := range addDirs {
			addDirs[i], _ = filepath.Abs(x)
		}
		var msg string
		a, msg = resolveNewAgent(args[0], rs, *access, *model, *effort, d, addDirs, rest)
		if a == nil {
			return bad("ask: %s", msg)
		}
	}
	if _, err := exec.LookPath(a.Harness); err != nil {
		fmt.Fprintf(os.Stderr, "multimodel: %s is not installed (not on PATH)\n", a.Harness)
		return 1
	}
	text, err := io.ReadAll(os.Stdin)
	must(err)
	if strings.TrimSpace(string(text)) == "" {
		return bad("ask: no prompt on standard input")
	}
	must(os.MkdirAll(dirOf(*name), 0o700))
	unlock := lock(*name)
	if cur := stored(*name); cur != nil { // as it stands now that nobody else can ask it
		if code := taken(cur); code != 0 {
			unlock()
			return code
		}
		if cur.PID > 0 {
			cur.settle(*name)
		}
		a = cur
	}
	res := a.turn(*name, string(text), *schema, *timeout, unlock, func() {
		fmt.Fprintf(os.Stderr, "multimodel: %s stopped at a command it may not run; asking it once to go on without\n", *name)
	})
	return printResult(res)
}

// The agent a command names, or multimodel's exit status when there is none.
func named(cmd string, args []string) (string, *agent, int) {
	if len(args) == 0 || !nameOK.MatchString(args[0]) {
		return "", nil, bad("%s: name an agent", cmd)
	}
	a := load(args[0])
	if a == nil {
		fmt.Fprintf(os.Stderr, "multimodel: no agent %s under %s\n", args[0], state)
		return "", nil, 1
	}
	return args[0], a, 0
}

func wait(args []string) int {
	name, a, code := named("wait", args)
	if a == nil {
		return code
	}
	fs := flagSet("wait")
	timeout := fs.Duration("timeout", 0, "")
	if fs.Parse(args[1:]) != nil {
		return 2
	}
	turn := a.Turn // the one running now, whatever is asked after it
	var deadline time.Time
	if *timeout > 0 {
		deadline = time.Now().Add(*timeout)
	}
	for a.running() {
		nap := 500 * time.Millisecond
		if !deadline.IsZero() {
			left := time.Until(deadline)
			if left <= 0 {
				fmt.Fprintf(os.Stderr, "multimodel: %s is still working after %s\n", name, *timeout)
				return 124
			}
			nap = min(nap, left)
		}
		time.Sleep(nap)
	}
	if cur := load(name); cur != nil {
		a = cur
	}
	res := a.outcome(name, turn)
	if res.Code == 3 {
		if nudged, ok := a.nudgeIfDenied(name, turn, deadline, func() {
			fmt.Fprintf(os.Stderr, "multimodel: %s stopped at a command it may not run; asking it once to go on without\n", name)
		}); ok {
			if nudged.Code == 0 || nudged.Code == 3 {
				res = a.outcome(name, nudged.Turn)
			} else {
				res = nudged
			}
		}
	}
	return printResult(res)
}

func read(args []string) int {
	name, a, code := named("read", args)
	switch {
	case a == nil:
		return code
	case a.running():
		fmt.Fprintf(os.Stderr, "multimodel: %s is still working; multimodel wait %s\n", name, name)
		return 4
	case a.Turn == 0:
		fmt.Fprintf(os.Stderr, "multimodel: %s has had no turn\n", name)
		return 3
	}
	return a.report(name, a.Turn)
}

func stop(args []string) int {
	name, a, code := named("stop", args)
	if a == nil {
		return code
	}
	if !a.running() {
		fmt.Println(name, "is not working")
		return 0
	}
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		syscall.Kill(-a.PID, sig) // the turn's whole session
		for i := 0; i < 50 && a.running(); i++ {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if a.running() {
		fmt.Fprintf(os.Stderr, "multimodel: %s did not stop (pid %d)\n", name, a.PID)
		return 1
	}
	load(name) // settles it
	fmt.Println(name, "stopped")
	return 0
}

func status(args []string) int {
	fs := flagSet("status")
	asJSON := fs.Bool("json", false, "")
	if fs.Parse(args) != nil {
		return 2
	}
	names := fs.Args()
	for _, n := range names {
		if !nameOK.MatchString(n) {
			return bad("status: %q is no agent's name", n)
		}
	}
	if len(names) == 0 {
		es, _ := os.ReadDir(state + "/agents")
		for _, e := range es {
			names = append(names, e.Name())
		}
	}
	type row struct {
		Name    string `json:"name"`
		State   string `json:"state"`
		Updated string `json:"updated,omitempty"`
		*agent
	}
	rows := []row{}
	for _, n := range names {
		a := load(n)
		r := row{Name: n, State: "none", agent: a}
		if a != nil {
			r.State = "idle"
			if a.running() {
				r.State = "working"
			}
			if st, err := os.Stat(dirOf(n) + "/agent.json"); err == nil {
				r.Updated = st.ModTime().Format(time.RFC3339)
			}
		} else if fs.NArg() == 0 {
			continue // a folder that is no agent
		}
		rows = append(rows, r)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Updated > rows[j].Updated })
	if *asJSON {
		b, _ := json.MarshalIndent(rows, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	for _, r := range rows {
		if fs.NArg() > 0 { // asked by name: its state alone
			fmt.Println(r.State)
			continue
		}
		fmt.Printf("%s\t%s\t%s\tturn %d\t%s\n", r.Name, r.State, r.Harness, r.Turn, r.Dir)
	}
	return 0
}

func listRoles([]string) int {
	rs, err := roles()
	if err != nil {
		return bad("%v", err)
	}
	names := make([]string, 0, len(rs))
	for n := range rs {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		r := rs[n]
		l := []string{n, r.Harness}
		for _, kv := range [][2]string{{"model", r.Model}, {"effort", r.Effort}, {"access", r.Access}} {
			if kv[1] != "" {
				l = append(l, kv[0]+"="+kv[1])
			}
		}
		fmt.Println(strings.Join(l, " "))
	}
	for _, h := range harnesses {
		if _, err := exec.LookPath(h); err != nil {
			fmt.Printf("# %s is not installed\n", h)
		}
	}
	return 0
}
