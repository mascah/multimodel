package main

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type panelResult struct {
	Slot       string          `json:"slot"`
	Target     string          `json:"target"`
	Harness    string          `json:"harness"`
	Agent      string          `json:"agent"`
	Status     string          `json:"status"` // ok, no_answer, timeout, busy, failed
	Exit       int             `json:"exit"`
	Answer     string          `json:"answer,omitempty"`
	Structured json.RawMessage `json:"structured,omitempty"`
	Error      string          `json:"error,omitempty"`
	OutFile    string          `json:"out_file,omitempty"`
	rawAnswer  string          // unformatted answer for text output and --out-dir
}

type panelManifest struct {
	Panel   string        `json:"panel"`
	Results []panelResult `json:"results"`
}

func panel(args []string) int {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return bad("panel: list comma-separated roles or harnesses first (e.g. claude,codex,agy)")
	}
	fs := flagSet("panel")
	name := fs.String("name", "", "")
	dir := fs.String("dir", "", "")
	access := fs.String("access", "", "")
	schema := fs.String("schema", "", "")
	timeout := fs.Duration("timeout", 0, "")
	outDir := fs.String("out-dir", "", "")
	asJSON := fs.Bool("json", false, "")
	var addDirs multi
	fs.Var(&addDirs, "add-dir", "")
	if fs.Parse(args[1:]) != nil {
		return 2
	}
	if fs.NArg() > 0 {
		return bad("panel: unexpected argument %q (the prompt goes on standard input)", fs.Arg(0))
	}

	rawTargets := strings.Split(args[0], ",")
	targets := make([]string, 0, len(rawTargets))
	for _, t := range rawTargets {
		t = strings.TrimSpace(t)
		if t == "" {
			return bad("panel: empty target in %q", args[0])
		}
		targets = append(targets, t)
	}

	autoNamed := *name == ""
	if autoNamed {
		b := make([]byte, 3)
		rand.Read(b)
		*name = fmt.Sprintf("panel-%x", b)
	}
	if !nameOK.MatchString(*name) {
		return bad("panel: a name is letters, digits, dots, dashes and underscores, not %q", *name)
	}
	if *schema != "" {
		if b, err := os.ReadFile(*schema); err != nil || parse(string(b)) == nil {
			return bad("panel: %s is no JSON Schema file", *schema)
		}
		*schema, _ = filepath.Abs(*schema)
	}
	d, err := filepath.Abs(*dir)
	if st, e := os.Stat(d); err != nil || e != nil || !st.IsDir() {
		return bad("panel: no folder %s", *dir)
	}
	for i, x := range addDirs {
		addDirs[i], _ = filepath.Abs(x)
	}
	if *outDir != "" {
		absOut, err := filepath.Abs(*outDir)
		if err != nil {
			return bad("panel: %v", err)
		}
		*outDir = absOut
	}

	rs, err := roles()
	if err != nil {
		return bad("%v", err)
	}

	// Count duplicate targets so repeated targets get distinct slots (e.g. claude-1, claude-2).
	counts := map[string]int{}
	for _, t := range targets {
		counts[t]++
	}
	seen := map[string]int{}
	usedSlots := map[string]bool{}
	for _, t := range targets {
		if counts[t] == 1 {
			usedSlots[t] = true
		}
	}

	type slotSpec struct {
		slot   string
		target string
		agent  string
		fresh  *agent
	}
	specs := make([]slotSpec, len(targets))
	for i, t := range targets {
		slot := t
		if counts[t] > 1 {
			for {
				seen[t]++
				slot = fmt.Sprintf("%s-%d", t, seen[t])
				if !usedSlots[slot] {
					usedSlots[slot] = true
					break
				}
			}
		}
		agentName := *name + "-" + slot
		if !nameOK.MatchString(agentName) {
			return bad("panel: invalid agent name %q", agentName)
		}
		a, msg := resolveNewAgent(t, rs, *access, "", "", d, addDirs, nil)
		if a == nil {
			return bad("panel: %s", msg)
		}
		specs[i] = slotSpec{slot: slot, target: t, agent: agentName, fresh: a}
	}

	text, err := io.ReadAll(os.Stdin)
	must(err)
	if strings.TrimSpace(string(text)) == "" {
		return bad("panel: no prompt on standard input")
	}
	if *outDir != "" {
		if err := os.MkdirAll(*outDir, 0o755); err != nil {
			return bad("panel: cannot create out-dir %s: %v", *outDir, err)
		}
	}
	if autoNamed {
		fmt.Fprintln(os.Stderr, "graft: panel", *name)
	}
	prompt := string(text)

	results := make([]panelResult, len(specs))
	var wg sync.WaitGroup
	for i, sp := range specs {
		wg.Add(1)
		go func(idx int, sp slotSpec) {
			defer wg.Done()
			results[idx] = runPanelSlot(sp.slot, sp.target, sp.agent, sp.fresh, prompt, *dir, *access, *schema, *timeout, addDirs)
		}(i, sp)
	}
	wg.Wait()

	if *outDir != "" {
		ext := ".txt"
		if *schema != "" {
			ext = ".json"
		}
		for i := range results {
			if results[i].Status == "ok" {
				outPath := filepath.Join(*outDir, results[i].Slot+ext)
				must(os.WriteFile(outPath, []byte(results[i].rawAnswer+"\n"), 0o644))
				results[i].OutFile = outPath
			}
		}
	}

	manifest := panelManifest{Panel: *name, Results: results}
	if *outDir != "" {
		b, _ := json.MarshalIndent(manifest, "", "  ")
		must(os.WriteFile(filepath.Join(*outDir, "panel.json"), append(b, '\n'), 0o644))
	}

	if *asJSON {
		b, _ := json.MarshalIndent(manifest, "", "  ")
		fmt.Println(string(b))
	} else {
		for i, r := range results {
			if i > 0 {
				fmt.Println()
			}
			if r.Status == "ok" {
				fmt.Printf("=== %s (harness=%s agent=%s status=ok) ===\n%s\n", r.Slot, r.Harness, r.Agent, r.rawAnswer)
			} else {
				fmt.Printf("=== %s (harness=%s agent=%s status=%s exit=%d) ===\n%s\n", r.Slot, r.Harness, r.Agent, r.Status, r.Exit, r.Error)
			}
		}
	}

	okCount, timeoutCount := 0, 0
	for _, r := range results {
		switch r.Status {
		case "ok":
			okCount++
		case "timeout":
			timeoutCount++
		}
	}
	switch {
	case okCount == len(results):
		return 0
	case timeoutCount > 0:
		return 124
	case okCount > 0:
		return 3
	default:
		return 1
	}
}

func runPanelSlot(slot, target, agentName string, fresh *agent, prompt, dirFlag, accessFlag, schema string, timeout time.Duration, addDirs multi) panelResult {
	base := panelResult{Slot: slot, Target: target, Harness: fresh.Harness, Agent: agentName}
	a := load(agentName)
	if a != nil {
		base.Harness = a.Harness
		if code, msg := checkTaken(a, target, agentName, dirFlag, accessFlag, "", "", addDirs, nil); code != 0 {
			base.Exit = code
			base.Error = msg
			if code == 4 {
				base.Status = "busy"
			} else {
				base.Status = "failed"
			}
			return base
		}
	} else {
		a = fresh
	}
	if _, err := exec.LookPath(a.Harness); err != nil {
		base.Status = "failed"
		base.Exit = 1
		base.Error = fmt.Sprintf("%s is not installed (not on PATH)", a.Harness)
		return base
	}
	must(os.MkdirAll(dirOf(agentName), 0o700))
	unlock := lock(agentName)
	if cur := stored(agentName); cur != nil {
		base.Harness = cur.Harness
		if code, msg := checkTaken(cur, target, agentName, dirFlag, accessFlag, "", "", addDirs, nil); code != 0 {
			unlock()
			base.Exit = code
			base.Error = msg
			if code == 4 {
				base.Status = "busy"
			} else {
				base.Status = "failed"
			}
			return base
		}
		if cur.PID > 0 {
			cur.settle(agentName)
		}
		a = cur
	}
	res := a.turn(agentName, prompt, schema, timeout, unlock, nil)
	base.Exit = res.Code
	switch res.Code {
	case 0:
		base.Status = "ok"
		base.rawAnswer = res.Answer
		if res.Schema && json.Valid([]byte(res.Answer)) {
			base.Structured = json.RawMessage(res.Answer)
		} else {
			base.Answer = res.Answer
		}
	case 124:
		base.Status = "timeout"
		base.Error = res.Err
	case 3:
		base.Status = "no_answer"
		base.Error = res.Err
	default:
		base.Status = "failed"
		base.Error = res.Err
	}
	return base
}

func prune(args []string) int {
	fs := flagSet("prune")
	older := fs.String("older-than", "7d", "")
	all := fs.Bool("all", false, "")
	if fs.Parse(args) != nil {
		return 2
	}
	if fs.NArg() > 0 {
		return bad("prune: unexpected argument %q", fs.Arg(0))
	}
	var maxAge time.Duration
	if !*all {
		var err error
		maxAge, err = parseAge(*older)
		if err != nil || maxAge < 0 {
			return bad("prune: invalid duration %q (use e.g. 7d, 24h, 30m)", *older)
		}
	}
	es, err := os.ReadDir(state + "/agents")
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "graft: %v\n", err)
		return 1
	}
	var names []string
	for _, e := range es {
		if e.IsDir() && nameOK.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	now := time.Now()
	for _, n := range names {
		a := load(n)
		if a != nil && a.running() {
			continue
		}
		if !*all {
			st, err := os.Stat(dirOf(n) + "/agent.json")
			if err != nil {
				st, err = os.Stat(dirOf(n))
			}
			if err != nil || now.Sub(st.ModTime()) < maxAge {
				continue
			}
		}
		unlock := lock(n)
		cur := stored(n)
		if cur != nil && cur.running() {
			unlock()
			continue
		}
		err := os.RemoveAll(dirOf(n))
		unlock()
		if err != nil {
			fmt.Fprintf(os.Stderr, "graft: prune %s: %v\n", n, err)
			continue
		}
		fmt.Println(n)
	}
	return 0
}

// Parses a duration, supporting a trailing "d" for days (e.g. "7d") in
// addition to Go's standard time.ParseDuration syntax.
func parseAge(s string) (time.Duration, error) {
	if strings.HasSuffix(s, "d") {
		n, err := strconv.ParseFloat(strings.TrimSuffix(s, "d"), 64)
		if err != nil {
			return 0, err
		}
		return time.Duration(n * float64(24*time.Hour)), nil
	}
	return time.ParseDuration(s)
}
