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

const defaultCrossPrompt = `Below are independent responses to the same request from other reviewers who did not see yours. Review them critically against the evidence and your own analysis:
1. Challenge the weakest assumption, gap, or error in each peer's response.
2. Acknowledge anything a peer caught that you missed or got wrong.
3. Give your revised, final recommendation (or strongest hybrid). Do not defer to peers just to agree.`

type roundOutput struct {
	Status     string          `json:"status"` // ok, no_answer, timeout, busy, failed
	Exit       int             `json:"exit"`
	Answer     string          `json:"answer,omitempty"`
	Structured json.RawMessage `json:"structured,omitempty"`
	Error      string          `json:"error,omitempty"`
	OutFile    string          `json:"out_file,omitempty"`
	rawAnswer  string          // unformatted answer for text output and --out-dir
}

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
	Round1     *roundOutput    `json:"round1,omitempty"`
	rawAnswer  string          // unformatted final answer for text output and --out-dir
}

type panelManifest struct {
	Panel   string        `json:"panel"`
	Cross   bool          `json:"cross,omitempty"`
	Results []panelResult `json:"results"`
}

func panel(args []string) int {
	targetArg := ""
	flagArgs := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		targetArg = args[0]
		flagArgs = args[1:]
	}
	fs := flagSet("panel")
	name := fs.String("name", "", "")
	dir := fs.String("dir", "", "")
	access := fs.String("access", "", "")
	schema := fs.String("schema", "", "")
	timeout := fs.Duration("timeout", 0, "")
	outDir := fs.String("out-dir", "", "")
	asJSON := fs.Bool("json", false, "")
	cross := fs.Bool("cross", false, "")
	crossPromptFile := fs.String("cross-prompt", "", "")
	var addDirs multi
	fs.Var(&addDirs, "add-dir", "")
	if fs.Parse(flagArgs) != nil {
		return 2
	}
	if fs.NArg() > 0 {
		if targetArg == "" && fs.NArg() == 1 {
			targetArg = fs.Arg(0)
		} else {
			badArg := fs.Arg(0)
			if targetArg == "" && fs.NArg() > 1 {
				badArg = fs.Arg(1)
			}
			return bad("panel: unexpected argument %q (the prompt goes on standard input)", badArg)
		}
	}

	cfg, err := loadConfig()
	if err != nil {
		return bad("%v", err)
	}

	var targets []string
	switch {
	case targetArg == "":
		targets = append([]string(nil), cfg.Panel...)
	case strings.HasPrefix(targetArg, "@"):
		pname := strings.TrimPrefix(targetArg, "@")
		ts, ok := cfg.Panels[pname]
		if !ok {
			return bad("panel: no panel @%s in %s", pname, cfg.Path)
		}
		targets = append([]string(nil), ts...)
	default:
		for _, t := range strings.Split(targetArg, ",") {
			t = strings.TrimSpace(t)
			if t == "" {
				return bad("panel: empty target in %q", targetArg)
			}
			targets = append(targets, t)
		}
	}

	doCross := *cross || *crossPromptFile != ""
	crossIntro := defaultCrossPrompt
	if *crossPromptFile != "" {
		b, err := os.ReadFile(*crossPromptFile)
		if err != nil {
			return bad("panel: cannot read --cross-prompt %s: %v", *crossPromptFile, err)
		}
		crossIntro = strings.TrimSpace(string(b))
		if crossIntro == "" {
			return bad("panel: --cross-prompt %s is empty", *crossPromptFile)
		}
	}
	if doCross && len(targets) < 2 {
		return bad("panel: --cross requires at least two targets")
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
		a, msg := resolveNewAgent(t, cfg, *access, "", "", d, addDirs, nil)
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
		fmt.Fprintln(os.Stderr, "multimodel: panel", *name)
	}
	prompt := string(text)

	// Round 1: independent responses in parallel.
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

	ext := ".txt"
	if *schema != "" {
		ext = ".json"
	}
	if *outDir != "" {
		suffix := ext
		if doCross {
			suffix = "-r1" + ext
		}
		for i := range results {
			if results[i].Status == "ok" {
				outPath := filepath.Join(*outDir, results[i].Slot+suffix)
				must(os.WriteFile(outPath, []byte(results[i].rawAnswer+"\n"), 0o644))
				results[i].OutFile = outPath
			}
		}
	}

	// Round 2 (--cross): each answering panelist critiques anonymized peer answers in its own conversation.
	ranCross := false
	if doCross {
		var okIndices []int
		for i, r := range results {
			if r.Status == "ok" {
				okIndices = append(okIndices, i)
			}
		}
		if len(okIndices) >= 2 {
			ranCross = true
			r2 := make([]panelResult, len(specs))
			var wg2 sync.WaitGroup
			for _, idx := range okIndices {
				peerPrompt := buildCrossPrompt(crossIntro, idx, okIndices, results)
				sp := specs[idx]
				wg2.Add(1)
				go func(i int, sp slotSpec, p string) {
					defer wg2.Done()
					// Pass nil addDirs on Round 2 because the agent already exists with its fixed addDirs.
					r2[i] = runPanelSlot(sp.slot, sp.target, sp.agent, sp.fresh, p, *dir, *access, *schema, *timeout, nil)
				}(idx, sp, peerPrompt)
			}
			wg2.Wait()

			for _, idx := range okIndices {
				r1 := results[idx]
				prev := &roundOutput{
					Status:     r1.Status,
					Exit:       r1.Exit,
					Answer:     r1.Answer,
					Structured: r1.Structured,
					Error:      r1.Error,
					OutFile:    r1.OutFile,
					rawAnswer:  r1.rawAnswer,
				}
				next := r2[idx]
				next.Round1 = prev
				if *outDir != "" && next.Status == "ok" {
					outPath := filepath.Join(*outDir, next.Slot+"-r2"+ext)
					must(os.WriteFile(outPath, []byte(next.rawAnswer+"\n"), 0o644))
					next.OutFile = outPath
				}
				results[idx] = next
			}
		}
	}

	manifest := panelManifest{Panel: *name, Cross: doCross, Results: results}
	if *outDir != "" {
		b, _ := json.MarshalIndent(manifest, "", "  ")
		must(os.WriteFile(filepath.Join(*outDir, "panel.json"), append(b, '\n'), 0o644))
	}

	if *asJSON {
		b, _ := json.MarshalIndent(manifest, "", "  ")
		fmt.Println(string(b))
	} else if ranCross {
		fmt.Println("## Round 1 (independent)")
		fmt.Println()
		for i, r := range results {
			if i > 0 {
				fmt.Println()
			}
			if r.Round1 != nil {
				printSection(r.Slot, r.Harness, r.Agent, r.Round1.Status, r.Round1.Exit, r.Round1.rawAnswer, r.Round1.Error)
			} else {
				printSection(r.Slot, r.Harness, r.Agent, r.Status, r.Exit, r.rawAnswer, r.Error)
			}
		}
		fmt.Println()
		fmt.Println("## Round 2 (cross-pollinated)")
		fmt.Println()
		for i, r := range results {
			if i > 0 {
				fmt.Println()
			}
			if r.Round1 != nil {
				printSection(r.Slot, r.Harness, r.Agent, r.Status, r.Exit, r.rawAnswer, r.Error)
			} else {
				printSection(r.Slot, r.Harness, r.Agent, "skipped", r.Exit, "", fmt.Sprintf("not included in round 2 (round 1: %s)", r.Status))
			}
		}
	} else {
		for i, r := range results {
			if i > 0 {
				fmt.Println()
			}
			printSection(r.Slot, r.Harness, r.Agent, r.Status, r.Exit, r.rawAnswer, r.Error)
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

func printSection(slot, harness, agentName, status string, exitCode int, rawAnswer, errMsg string) {
	if status == "ok" {
		fmt.Printf("=== %s (harness=%s agent=%s status=ok) ===\n%s\n", slot, harness, agentName, rawAnswer)
	} else {
		fmt.Printf("=== %s (harness=%s agent=%s status=%s exit=%d) ===\n%s\n", slot, harness, agentName, status, exitCode, errMsg)
	}
}

func peerLabel(n int) string {
	if n < 26 {
		return string(rune('A' + n))
	}
	return strconv.Itoa(n + 1)
}

func buildCrossPrompt(intro string, selfIdx int, okIndices []int, results []panelResult) string {
	var b strings.Builder
	b.WriteString(intro)
	peerNum := 0
	for _, idx := range okIndices {
		if idx == selfIdx {
			continue
		}
		fmt.Fprintf(&b, "\n\n----- Peer %s -----\n%s", peerLabel(peerNum), results[idx].rawAnswer)
		peerNum++
	}
	return b.String()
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
		fmt.Fprintf(os.Stderr, "multimodel: %v\n", err)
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
			fmt.Fprintf(os.Stderr, "multimodel: prune %s: %v\n", n, err)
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
