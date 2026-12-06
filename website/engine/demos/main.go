// Command demos writes website/src/generated/demos.json: the inputs the
// engine's demos run on in the browser, taken from NTM's repository each time
// the site is built, so they cannot drift from it. Each section is a slice of
// real data: captured panes and their calibration labels, two epics from NTM's
// own Beads tracker, the glob tables from reservationpath's tests, the
// redaction test cases, robot-output envelopes and handoff files. The test
// tables are read from the _test.go files' syntax, not copied.
//
// Usage (from website/engine): go run ./demos ../src/generated/demos.json
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	ntmctx "github.com/Dicklesworthstone/ntm/internal/context"
)

var repo string

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "demos: "+format+"\n", args...)
	os.Exit(1)
}

func read(rel string) string {
	b, err := os.ReadFile(filepath.Join(repo, rel))
	if err != nil {
		fail("%v", err)
	}
	return string(b)
}

/* ---------- Panes: the health calibration corpus and the rate-limit captures ---------- */

type calibration struct {
	ID        string          `json:"id"`
	Category  string          `json:"category"`
	AgentType string          `json:"agent_type"`
	File      string          `json:"file"`
	Expect    json.RawMessage `json:"expect"`
	Notes     string          `json:"notes,omitempty"`
	Capture   string          `json:"capture"`
}

type capture struct {
	File      string `json:"file"`
	AgentType string `json:"agent_type"`
	Capture   string `json:"capture"`
}

func panes() map[string]any {
	const dir = "internal/health/testdata/calibration"
	var manifest struct {
		Fixtures []calibration `json:"fixtures"`
	}
	if err := json.Unmarshal([]byte(read(dir+"/manifest.json")), &manifest); err != nil {
		fail("calibration manifest: %v", err)
	}
	if len(manifest.Fixtures) == 0 {
		fail("calibration manifest lists no fixtures")
	}
	for i := range manifest.Fixtures {
		manifest.Fixtures[i].Capture = read(dir + "/" + manifest.Fixtures[i].File)
	}
	// Each provider's out-of-quota pane beside the same provider at work.
	var captures []capture
	for _, f := range []string{"cc_ratelimit.txt", "cc_working.txt", "cod_ratelimit.txt", "cod_working.txt", "gmi_ratelimit.txt", "gmi_working.txt"} {
		captures = append(captures, capture{File: f, AgentType: strings.SplitN(f, "_", 2)[0], Capture: read("internal/agent/testdata/" + f)})
	}
	return map[string]any{"source": dir, "calibration": manifest.Fixtures, "captures": captures}
}

/* ---------- Beads: two epics from NTM's own tracker, with every bead they depend on ---------- */

type dependency struct {
	DependsOnID string `json:"depends_on_id"`
	Type        string `json:"type"`
}

type bead struct {
	ID           string       `json:"id"`
	Title        string       `json:"title"`
	Description  string       `json:"description,omitempty"`
	Status       string       `json:"status"`
	IssueType    string       `json:"issue_type"`
	Priority     int          `json:"priority"`
	Labels       []string     `json:"labels,omitempty"`
	Assignee     string       `json:"assignee,omitempty"`
	Dependencies []dependency `json:"dependencies,omitempty"`
}

type epic struct {
	Epic  string `json:"epic"`
	Title string `json:"title"`
	Beads []bead `json:"beads"`
}

func beads(epicIDs ...string) map[string]any {
	f, err := os.Open(filepath.Join(repo, ".beads/issues.jsonl"))
	if err != nil {
		fail("%v", err)
	}
	defer f.Close()
	all := map[string]bead{}
	var order []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	for sc.Scan() {
		var b bead
		if err := json.Unmarshal(sc.Bytes(), &b); err != nil {
			fail("issues.jsonl: %v", err)
		}
		all[b.ID] = b
		order = append(order, b.ID)
	}
	if err := sc.Err(); err != nil {
		fail("issues.jsonl: %v", err)
	}
	var out []epic
	for _, id := range epicIDs {
		e, ok := all[id]
		if !ok || e.IssueType != "epic" {
			fail("epic %s is not in .beads/issues.jsonl", id)
		}
		in := map[string]bool{id: true}
		list := []bead{e}
		for _, bid := range order {
			for _, d := range all[bid].Dependencies {
				if d.Type == "parent-child" && d.DependsOnID == id && !in[bid] {
					in[bid] = true
					list = append(list, all[bid])
				}
			}
		}
		if len(list) < 3 {
			fail("epic %s has fewer than two children", id)
		}
		// A blocker outside the epic comes along, as it is, so readiness is decided on real data.
		for _, b := range list {
			for _, d := range b.Dependencies {
				if d.Type == "blocks" && !in[d.DependsOnID] {
					if dep, ok := all[d.DependsOnID]; ok {
						in[dep.ID] = true
						list = append(list, dep)
					}
				}
			}
		}
		out = append(out, epic{Epic: id, Title: e.Title, Beads: list})
	}
	return map[string]any{"source": ".beads/issues.jsonl", "epics": out}
}

/* ---------- Test tables, read from the _test.go files' syntax ---------- */

func parseFile(rel string) *ast.File {
	f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(repo, rel), nil, 0)
	if err != nil {
		fail("%v", err)
	}
	return f
}

func funcBody(f *ast.File, name string) *ast.BlockStmt {
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Name.Name == name {
			return fd.Body
		}
	}
	fail("%s: no func %s", f.Name.Name, name)
	return nil
}

func str(e ast.Expr) (string, bool) {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(lit.Value)
	return s, err == nil
}

func boolean(e ast.Expr) (bool, bool) {
	id, ok := e.(*ast.Ident)
	if !ok || (id.Name != "true" && id.Name != "false") {
		return false, false
	}
	return id.Name == "true", true
}

// rows collects the {string, string, bool} literals of the table in one test function.
func rows(rel, test string) [][3]any {
	var out [][3]any
	ast.Inspect(funcBody(parseFile(rel), test), func(n ast.Node) bool {
		cl, ok := n.(*ast.CompositeLit)
		if !ok || len(cl.Elts) != 3 {
			return true
		}
		a, ok1 := str(cl.Elts[0])
		b, ok2 := str(cl.Elts[1])
		want, ok3 := boolean(cl.Elts[2])
		if ok1 && ok2 && ok3 {
			out = append(out, [3]any{a, b, want})
		}
		return true
	})
	if len(out) == 0 {
		fail("%s %s: found no table rows", rel, test)
	}
	return out
}

func reservations() map[string]any {
	const file = "internal/reservationpath/pattern_test.go"
	type overlap struct {
		A    string `json:"a"`
		B    string `json:"b"`
		Want bool   `json:"want"`
	}
	type match struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
		Want    bool   `json:"want"`
	}
	var overlaps []overlap
	for _, r := range rows(file, "TestMayOverlap") {
		overlaps = append(overlaps, overlap{r[0].(string), r[1].(string), r[2].(bool)})
	}
	var matches []match
	for _, r := range rows(file, "TestMatchesReservationGlobs") {
		matches = append(matches, match{r[0].(string), r[1].(string), r[2].(bool)})
	}
	return map[string]any{"source": file, "overlap": overlaps, "match": matches}
}

// value evaluates the small subset of Go the redaction tests build their inputs
// with (string literals, +, strings.Repeat and local variables), so the inputs
// here are exactly the ones the tests scan.
func value(e ast.Expr, env map[string]string) (string, bool) {
	switch x := e.(type) {
	case *ast.BasicLit:
		return str(x)
	case *ast.ParenExpr:
		return value(x.X, env)
	case *ast.Ident:
		v, ok := env[x.Name]
		return v, ok
	case *ast.BinaryExpr:
		if x.Op != token.ADD {
			return "", false
		}
		l, ok1 := value(x.X, env)
		r, ok2 := value(x.Y, env)
		return l + r, ok1 && ok2
	case *ast.CallExpr:
		sel, ok := x.Fun.(*ast.SelectorExpr)
		if !ok || len(x.Args) != 2 {
			return "", false
		}
		if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "strings" || sel.Sel.Name != "Repeat" {
			return "", false
		}
		s, ok1 := value(x.Args[0], env)
		lit, ok2 := x.Args[1].(*ast.BasicLit)
		if !ok1 || !ok2 || lit.Kind != token.INT {
			return "", false
		}
		n, err := strconv.Atoi(lit.Value)
		return strings.Repeat(s, n), err == nil
	}
	return "", false
}

func run(body *ast.BlockStmt) (string, bool) {
	env := map[string]string{}
	for _, st := range body.List {
		switch s := st.(type) {
		case *ast.AssignStmt:
			if len(s.Lhs) != 1 || len(s.Rhs) != 1 {
				return "", false
			}
			id, ok := s.Lhs[0].(*ast.Ident)
			v, ok2 := value(s.Rhs[0], env)
			if !ok || !ok2 {
				return "", false
			}
			env[id.Name] = v
		case *ast.ReturnStmt:
			if len(s.Results) != 1 {
				return "", false
			}
			return value(s.Results[0], env)
		default:
			return "", false
		}
	}
	return "", false
}

// inputs collects the []string literal bound to `inputs` in one test function.
func inputs(f *ast.File, test string) []string {
	var out []string
	ast.Inspect(funcBody(f, test), func(n ast.Node) bool {
		as, ok := n.(*ast.AssignStmt)
		if !ok || len(as.Lhs) != 1 || len(as.Rhs) != 1 {
			return true
		}
		if id, ok := as.Lhs[0].(*ast.Ident); !ok || id.Name != "inputs" {
			return true
		}
		if cl, ok := as.Rhs[0].(*ast.CompositeLit); ok {
			for _, e := range cl.Elts {
				if s, ok := str(e); ok {
					out = append(out, s)
				}
			}
		}
		return false
	})
	if len(out) == 0 {
		fail("%s: no inputs", test)
	}
	return out
}

func redaction() map[string]any {
	const dir = "internal/redaction"
	// The Category constants' values, from types.go.
	names := map[string]string{}
	for _, d := range parseFile(dir + "/types.go").Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs := spec.(*ast.ValueSpec)
			for i, n := range vs.Names {
				if i < len(vs.Values) {
					if s, ok := str(vs.Values[i]); ok {
						names[n.Name] = s
					}
				}
			}
		}
	}
	type category struct {
		Name     string `json:"name"`
		Category string `json:"category"`
		Input    string `json:"input"`
	}
	var cases []category
	skipped := 0
	ast.Inspect(funcBody(parseFile(dir+"/redaction_test.go"), "TestCategoryDetection"), func(n ast.Node) bool {
		cl, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		var c category
		var body *ast.BlockStmt
		for _, e := range cl.Elts {
			kv, ok := e.(*ast.KeyValueExpr)
			if !ok {
				return true
			}
			key, ok := kv.Key.(*ast.Ident)
			if !ok {
				return true
			}
			switch key.Name {
			case "name":
				c.Name, _ = str(kv.Value)
			case "category":
				if id, ok := kv.Value.(*ast.Ident); ok {
					c.Category = names[id.Name]
				}
			case "input":
				if fl, ok := kv.Value.(*ast.FuncLit); ok {
					body = fl.Body
				}
			}
		}
		if c.Name == "" || c.Category == "" || body == nil {
			return true
		}
		if c.Input, ok = run(body); ok {
			cases = append(cases, c)
		} else {
			skipped++
		}
		return false
	})
	if len(cases) < 10 {
		fail("TestCategoryDetection: read %d cases (%d skipped); expected at least 10", len(cases), skipped)
	}
	pw := parseFile(dir + "/password_false_positive_test.go")
	return map[string]any{
		"source":     dir,
		"categories": cases,
		// Text the PASSWORD rule must leave alone, and passwords it must still catch.
		"not_secrets":    append(inputs(pw, "TestPasswordRule_IgnoresWorkingDirectoryVariables"), inputs(pw, "TestPasswordRule_IgnoresPlaceholderValues")...),
		"real_passwords": inputs(pw, "TestPasswordRule_StillReportsRealPasswords"),
	}
}

/* ---------- Robot envelopes for TOON, and handoff files ---------- */

type file struct {
	File string `json:"file"`
	Text string `json:"text"`
}

func toon() map[string]any {
	const dir = "internal/robot/testdata/token_corpus"
	var files []file
	// --robot-status as the swarm grows, then one of each other kind.
	for _, f := range []string{
		"status__21_scale1.json", "status__23_scale3.json", "status__25_scale5.json",
		"agent_names__33_scale2.json", "alerts__28_scale2.json", "tail__43_scale1.json",
		"dashboard_projection__14_small.json", "error__36_session_not_found.json",
	} {
		files = append(files, file{File: f, Text: strings.TrimSpace(read(dir + "/" + f))})
	}
	return map[string]any{"source": dir, "files": files}
}

func handoffs() map[string]any {
	files := []file{{File: "internal/handoff/testdata/example.yaml", Text: read("internal/handoff/testdata/example.yaml")}}
	more, err := filepath.Glob(filepath.Join(repo, "testdata/handoffs/*.yaml"))
	if err != nil || len(more) == 0 {
		fail("testdata/handoffs: no yaml files")
	}
	sort.Strings(more)
	for _, p := range more {
		rel, _ := filepath.Rel(repo, p)
		files = append(files, file{File: rel, Text: read(rel)})
	}
	return map[string]any{"files": files}
}

/* ---------- The context forecaster's thresholds ---------- */

func forecast() map[string]any {
	c := ntmctx.DefaultPredictorConfig()
	return map[string]any{
		"source":                "internal/context/predictor.go DefaultPredictorConfig",
		"window_seconds":        c.Window.Seconds(),
		"poll_interval_seconds": c.PollInterval.Seconds(),
		"min_samples":           c.MinSamples,
		"warn_usage":            c.WarnUsage,
		"warn_minutes":          c.WarnMinutes,
		"compact_usage":         c.CompactUsage,
		"compact_minutes":       c.CompactMinutes,
	}
}

func main() {
	if len(os.Args) != 2 {
		fail("usage: demos OUT.json")
	}
	var err error
	if repo, err = filepath.Abs("../.."); err != nil {
		fail("%v", err)
	}
	out := map[string]any{
		"generator":    "website/engine/demos",
		"panes":        panes(),
		"beads":        beads("bd-3s2f", "bd-hh0ac.6"),
		"reservations": reservations(),
		"redaction":    redaction(),
		"toon":         toon(),
		"handoffs":     handoffs(),
		"forecast":     forecast(),
	}
	b, err := json.Marshal(out)
	if err != nil {
		fail("encode: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(os.Args[1]), 0o755); err != nil {
		fail("%v", err)
	}
	if err := os.WriteFile(os.Args[1], b, 0o644); err != nil {
		fail("%v", err)
	}
	fmt.Printf("demos: %d bytes\n", len(b))
}
