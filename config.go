package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
)

type role struct{ Harness, Model, Effort, Access string }

type config struct {
	Path      string
	Exists    bool
	Panel     []string
	Harnesses map[string]role
	Panels    map[string][]string
	Roles     map[string]role
}

const starterConfig = `# multimodel configuration
# Run "multimodel config" to verify effective settings and installed harnesses.

# Default targets when you run "multimodel panel" with no arguments
panel = ["claude", "codex", "agy"]

# Defaults for each harness (used by both "ask" and "panel")
[claude]
# model = "claude-opus-5-5"
# effort = "high"

[codex]
# model = "gpt-6.2-sol"
# effort = "high"

[agy]
# model = "gemini-4-neon-high"

# Optional: named panels (invoke with "multimodel panel @quick")
# [panels]
# quick = ["claude", "codex"]

# Optional: custom roles (invoke with "multimodel ask fast" or in a panel)
# [roles.fast]
# harness = "claude"
# model = "haiku"
# effort = "low"
# access = "read"
`

func configFile() string {
	if f := os.Getenv("MULTIMODEL_CONFIG"); f != "" {
		return f
	}
	c := os.Getenv("XDG_CONFIG_HOME")
	if c == "" {
		c = os.Getenv("HOME") + "/.config"
	}
	return c + "/multimodel/config.toml"
}

func defaultConfig(path string) *config {
	hs := make(map[string]role, len(harnesses))
	for _, h := range harnesses {
		hs[h] = role{Harness: h}
	}
	return &config{
		Path:      path,
		Panel:     append([]string(nil), harnesses...),
		Harnesses: hs,
		Panels:    map[string][]string{},
		Roles:     map[string]role{},
	}
}

func loadConfig() (*config, error) {
	path := configFile()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return defaultConfig(path), nil
	}
	if err != nil {
		return nil, err
	}
	return parseConfig(path, string(b))
}

func parseConfig(path, text string) (*config, error) {
	cfg := defaultConfig(path)
	cfg.Exists = true

	section := ""
	roleLines := map[string]int{}
	panelLines := map[string]int{}
	defaultPanelLine := 0

	lines := strings.Split(text, "\n")
	for i := 0; i < len(lines); i++ {
		lineNo := i + 1
		line := strings.TrimSpace(stripComment(lines[i]))
		if line == "" {
			continue
		}
		at := fmt.Sprintf("%s:%d", path, lineNo)

		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			sec := strings.TrimSpace(line[1 : len(line)-1])
			switch {
			case slices.Contains(harnesses, sec):
				section = sec
			case sec == "panels":
				section = "panels"
			case strings.HasPrefix(sec, "roles."):
				rname := strings.TrimPrefix(sec, "roles.")
				if !nameOK.MatchString(rname) {
					return nil, fmt.Errorf("%s: invalid role name %q", at, rname)
				}
				if slices.Contains(harnesses, rname) {
					return nil, fmt.Errorf("%s: configure harness %q with [%s] instead of [roles.%s]", at, rname, rname, rname)
				}
				section = sec
				if _, exists := cfg.Roles[rname]; !exists {
					cfg.Roles[rname] = role{}
					roleLines[rname] = lineNo
				}
			default:
				return nil, fmt.Errorf("%s: unknown section [%s] (expected [claude], [codex], [agy], [panels], or [roles.<name>])", at, sec)
			}
			continue
		}

		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("%s: expected key = value", at)
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)

		// Support multi-line arrays like panel = [\n "claude",\n "codex"\n].
		if strings.HasPrefix(v, "[") && !arrayClosed(v) {
			var buf strings.Builder
			buf.WriteString(v)
			for i+1 < len(lines) && !arrayClosed(buf.String()) {
				i++
				part := strings.TrimSpace(stripComment(lines[i]))
				if part != "" {
					buf.WriteByte(' ')
					buf.WriteString(part)
				}
			}
			v = buf.String()
		}

		switch {
		case section == "":
			if k != "panel" {
				return nil, fmt.Errorf("%s: unknown top-level key %q (only \"panel\" is allowed before a [section])", at, k)
			}
			arr, err := parseTOMLStringArray(v)
			if err != nil {
				return nil, fmt.Errorf("%s: panel: %v", at, err)
			}
			cfg.Panel = arr
			defaultPanelLine = lineNo

		case slices.Contains(harnesses, section):
			r := cfg.Harnesses[section]
			if err := applyRoleKV(&r, k, v, false); err != nil {
				return nil, fmt.Errorf("%s: %v", at, err)
			}
			cfg.Harnesses[section] = r

		case section == "panels":
			if !nameOK.MatchString(k) {
				return nil, fmt.Errorf("%s: invalid panel name %q", at, k)
			}
			arr, err := parseTOMLStringArray(v)
			if err != nil {
				return nil, fmt.Errorf("%s: panel %q: %v", at, k, err)
			}
			cfg.Panels[k] = arr
			panelLines[k] = lineNo

		case strings.HasPrefix(section, "roles."):
			rname := strings.TrimPrefix(section, "roles.")
			r := cfg.Roles[rname]
			if err := applyRoleKV(&r, k, v, true); err != nil {
				return nil, fmt.Errorf("%s: %v", at, err)
			}
			cfg.Roles[rname] = r
		}
	}

	// Validate roles have a valid harness.
	for rname, r := range cfg.Roles {
		if r.Harness == "" {
			return nil, fmt.Errorf("%s:%d: [roles.%s] is missing harness (%s)", path, roleLines[rname], rname, strings.Join(harnesses, ", "))
		}
	}

	// Validate targets in default panel and named panels.
	checkTargets := func(label string, lineNo int, ts []string) error {
		for _, t := range ts {
			if _, ok := cfg.lookup(t); !ok {
				return fmt.Errorf("%s:%d: %s references unknown target %q", path, lineNo, label, t)
			}
		}
		return nil
	}
	if defaultPanelLine > 0 {
		if err := checkTargets("panel", defaultPanelLine, cfg.Panel); err != nil {
			return nil, err
		}
	}
	for pname, ts := range cfg.Panels {
		if err := checkTargets("panel "+pname, panelLines[pname], ts); err != nil {
			return nil, err
		}
	}
	return cfg, nil
}

func (c *config) lookup(target string) (role, bool) {
	if slices.Contains(harnesses, target) {
		r := c.Harnesses[target]
		r.Harness = target
		return r, true
	}
	r, ok := c.Roles[target]
	return r, ok
}

func applyRoleKV(r *role, k, raw string, allowHarness bool) error {
	val, err := parseTOMLString(raw)
	if err != nil {
		return fmt.Errorf("%s: %v", k, err)
	}
	switch k {
	case "harness":
		if !allowHarness {
			return fmt.Errorf("harness is implied by the section header")
		}
		if !slices.Contains(harnesses, val) {
			return fmt.Errorf("harness must be one of %s, not %q", strings.Join(harnesses, ", "), val)
		}
		r.Harness = val
	case "model":
		if val == "" {
			return fmt.Errorf("model cannot be empty")
		}
		r.Model = val
	case "effort":
		if val == "" {
			return fmt.Errorf("effort cannot be empty")
		}
		r.Effort = val
	case "access":
		if val != "read" && val != "write" {
			return fmt.Errorf("access must be \"read\" or \"write\", not %q", val)
		}
		r.Access = val
	default:
		if allowHarness {
			return fmt.Errorf("unknown key %q (expected harness, model, effort, or access)", k)
		}
		return fmt.Errorf("unknown key %q (expected model, effort, or access)", k)
	}
	return nil
}

// Removes a # comment outside quoted strings.
func stripComment(s string) string {
	inDouble, inSingle, esc := false, false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if esc {
			esc = false
			continue
		}
		if inDouble {
			if c == '\\' {
				esc = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '#':
			return s[:i]
		}
	}
	return s
}

func arrayClosed(s string) bool {
	inDouble, inSingle, esc := false, false, false
	depth := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if esc {
			esc = false
			continue
		}
		if inDouble {
			if c == '\\' {
				esc = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				return true
			}
		}
	}
	return false
}

func parseTOMLString(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		s, err := strconv.Unquote(raw)
		if err != nil {
			return "", fmt.Errorf("invalid string %s", raw)
		}
		return s, nil
	}
	if len(raw) >= 2 && raw[0] == '\'' && raw[len(raw)-1] == '\'' {
		return raw[1 : len(raw)-1], nil
	}
	return "", fmt.Errorf("expected quoted string, got %q", raw)
}

func parseTOMLStringArray(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, "[") || !strings.HasSuffix(raw, "]") {
		return nil, fmt.Errorf("expected array like [\"claude\", \"codex\", \"agy\"]")
	}
	inner := strings.TrimSpace(raw[1 : len(raw)-1])
	if inner == "" {
		return nil, fmt.Errorf("array cannot be empty")
	}
	var items []string
	inDouble, inSingle, esc := false, false, false
	start := 0
	for i := 0; i <= len(inner); i++ {
		if i < len(inner) {
			c := inner[i]
			if esc {
				esc = false
				continue
			}
			if inDouble {
				if c == '\\' {
					esc = true
				} else if c == '"' {
					inDouble = false
				}
				continue
			}
			if inSingle {
				if c == '\'' {
					inSingle = false
				}
				continue
			}
			if c == '"' {
				inDouble = true
				continue
			}
			if c == '\'' {
				inSingle = true
				continue
			}
			if c != ',' {
				continue
			}
		}
		tok := strings.TrimSpace(inner[start:i])
		start = i + 1
		if tok == "" {
			if i == len(inner) {
				break // trailing comma
			}
			return nil, fmt.Errorf("empty element in array")
		}
		s, err := parseTOMLString(tok)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(s) == "" {
			return nil, fmt.Errorf("array element cannot be empty")
		}
		items = append(items, s)
	}
	if inDouble || inSingle {
		return nil, fmt.Errorf("unterminated string in array")
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("array cannot be empty")
	}
	return items, nil
}

func initConfig(args []string) int {
	fs := flagSet("init")
	force := fs.Bool("force", false, "")
	if fs.Parse(args) != nil {
		return 2
	}
	if fs.NArg() > 0 {
		return bad("init: unexpected argument %q", fs.Arg(0))
	}
	path := configFile()
	if !*force {
		if _, err := os.Stat(path); err == nil {
			fmt.Fprintf(os.Stderr, "multimodel: %s already exists (pass --force to overwrite)\n", path)
			return 1
		}
	}
	must(os.MkdirAll(filepath.Dir(path), 0o755))
	must(os.WriteFile(path, []byte(starterConfig), 0o644))
	fmt.Println(path)
	return 0
}

func showConfig(args []string) int {
	fs := flagSet("config")
	if fs.Parse(args) != nil {
		return 2
	}
	if fs.NArg() > 0 {
		return bad("config: unexpected argument %q", fs.Arg(0))
	}
	cfg, err := loadConfig()
	if err != nil {
		return bad("%v", err)
	}
	src := "default; run \"multimodel init\" to create"
	if cfg.Exists {
		src = "loaded"
	}
	fmt.Printf("Config: %s (%s)\n", cfg.Path, src)
	fmt.Printf("Default panel: %s\n", strings.Join(cfg.Panel, ", "))
	fmt.Println()
	fmt.Println("Harnesses:")
	for _, h := range harnesses {
		r := cfg.Harnesses[h]
		installed := "installed"
		if _, err := exec.LookPath(h); err != nil {
			installed = "not installed"
		}
		fmt.Printf("  %-8s %-14s %s\n", h, installed, formatRoleAttrs(r))
	}
	if len(cfg.Panels) > 0 {
		fmt.Println()
		fmt.Println("Panels:")
		pnames := make([]string, 0, len(cfg.Panels))
		for n := range cfg.Panels {
			pnames = append(pnames, n)
		}
		sort.Strings(pnames)
		for _, n := range pnames {
			fmt.Printf("  @%-10s %s\n", n, strings.Join(cfg.Panels[n], ", "))
		}
	}
	if len(cfg.Roles) > 0 {
		fmt.Println()
		fmt.Println("Roles:")
		rnames := make([]string, 0, len(cfg.Roles))
		for n := range cfg.Roles {
			rnames = append(rnames, n)
		}
		sort.Strings(rnames)
		for _, n := range rnames {
			r := cfg.Roles[n]
			attrs := formatRoleAttrs(r)
			if attrs == "(defaults)" {
				fmt.Printf("  %-11s %s\n", n, r.Harness)
			} else {
				fmt.Printf("  %-11s %s %s\n", n, r.Harness, attrs)
			}
		}
	}
	return 0
}

func formatRoleAttrs(r role) string {
	var parts []string
	for _, kv := range [][2]string{{"model", r.Model}, {"effort", r.Effort}, {"access", r.Access}} {
		if kv[1] != "" {
			parts = append(parts, kv[0]+"="+kv[1])
		}
	}
	if len(parts) == 0 {
		return "(defaults)"
	}
	return strings.Join(parts, " ")
}
