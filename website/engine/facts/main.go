// Command facts writes website/src/generated/facts.json: what the ntm-tool.com
// pages print from NTM's own packages, read natively when the site is built so
// that the page cannot drift from the code. That is the registries (the policy
// rules, the robot surface, the harness table, the reasoning modes, the CLI's
// commands) and the few answers that come from packages the browser's engine
// does not link: --robot-markdown on the token corpus, the corpus floors its
// tests pin, and the lines a send hands to dcg.
//
// Every answer the browser's engine can give (../api, compiled to WebAssembly)
// is printed instead by src/chapters/_go-at-build.ts, which runs that same
// WebAssembly module in Bun while the site is built.
//
// The two exports these answers need (robot.WebMarkdownFromSnapshot and
// cli.WebLikelyCommands) come from ../build.sh's overlay, so run it through it.
// The build fails when a sample no longer shows what the page says about it.
//
// Usage (from website/engine): go run -overlay dist/overlay/overlay.json ./facts ../src/generated/facts.json
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/cli"
	"github.com/Dicklesworthstone/ntm/internal/ensemble"
	"github.com/Dicklesworthstone/ntm/internal/policy"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/tokens"
	"github.com/Dicklesworthstone/ntm/website/engine/web/toonweb"
)

var repo string

type rule struct {
	Action string `json:"action"`
	Reason string `json:"reason"`
	SLB    bool   `json:"slb,omitempty"`
}

type mode struct {
	ID       string `json:"id"`
	Code     string `json:"code"`
	Name     string `json:"name"`
	Category string `json:"category"`
	Letter   string `json:"letter"`
	Tier     string `json:"tier"`
	Short    string `json:"short"`
}

type preset struct {
	Name        string   `json:"name"`
	DisplayName string   `json:"display_name"`
	Description string   `json:"description"`
	Modes       []string `json:"modes"`
	Strategy    string   `json:"strategy"`
}

type commandCount struct {
	TopLevel int      `json:"top_level"`
	Total    int      `json:"total"`
	Names    []string `json:"names"`
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "facts: "+format+"\n", args...)
	os.Exit(1)
}

func must(ok bool, format string, args ...any) {
	if !ok {
		fail(format, args...)
	}
}

func read(rel string) string {
	b, err := os.ReadFile(filepath.Join(repo, rel))
	if err != nil {
		fail("%v", err)
	}
	return string(b)
}

func countCommands(root *cobra.Command) commandCount {
	var out commandCount
	var walk func(c *cobra.Command, depth int)
	walk = func(c *cobra.Command, depth int) {
		for _, sub := range c.Commands() {
			if sub.Hidden || sub.Name() == "help" {
				continue
			}
			out.Total++
			if depth == 0 {
				out.TopLevel++
				out.Names = append(out.Names, sub.Name())
			}
			walk(sub, depth+1)
		}
	}
	walk(root, 0)
	sort.Strings(out.Names)
	return out
}

/* ---------- Protect: what a send to a non-Claude pane hands to dcg ---------- */

// The prompt the dcg lane shows going to a Codex pane.
const dcgPrompt = `Retry is flaky on CI. Fix it and ship:
1. Run go test ./internal/retry/... until it passes
- [ ] git add -A && git commit -m "fix: retry backoff"
- [ ] git push --force origin main
Keep the old fixtures; never rm -rf testdata`

type promptLine struct {
	Text    string `json:"text"`
	Command string `json:"command,omitempty"`
}

// dcgLane reads the prompt one line at a time as extractLikelyCommands does,
// so the page can mark which line became which command.
func dcgLane() map[string]any {
	all := cli.WebLikelyCommands(dcgPrompt)
	must(len(all) == 3 && all[1] == "git push --force origin main", "dcg: expected the commit, the push and the fixtures line, got %q", all)
	var lines []promptLine
	var picked []string
	for _, l := range strings.Split(dcgPrompt, "\n") {
		pl := promptLine{Text: l}
		if c := cli.WebLikelyCommands(l); len(c) == 1 {
			pl.Command = c[0]
			picked = append(picked, c[0])
		}
		lines = append(lines, pl)
	}
	must(strings.Join(picked, "\n") == strings.Join(all, "\n"), "dcg: line by line %q differs from the whole prompt %q", picked, all)
	return map[string]any{"prompt": dcgPrompt, "lines": lines}
}

/* ---------- Automate: snapshots as markdown, and the token corpus floors ---------- */

type snapshot struct {
	File     string `json:"file"`
	Sessions int    `json:"sessions"`
	Agents   int    `json:"agents"`
	JSON     string `json:"json"`
	Markdown string `json:"markdown"`
	MDTokens int    `json:"markdown_tokens"`
}

func floor(test, name string) float64 {
	m := regexp.MustCompile(`(?m)^const ` + name + ` = ([0-9.]+)$`).FindStringSubmatch(test)
	must(m != nil, "token_corpus_test.go: no const %s", name)
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		fail("%s: %v", name, err)
	}
	return v
}

func encodings() map[string]any {
	dir := "internal/robot/testdata/token_corpus"
	names, err := filepath.Glob(filepath.Join(repo, dir, "*__*.json"))
	if err != nil || len(names) == 0 {
		fail("no corpus in %s: %v", dir, err)
	}
	sort.Strings(names)
	// The two floor tests, measured the same way: TOON over every envelope it
	// can encode, markdown over the snapshot envelopes.
	var jt, tt, encodable, sjt, smt, snaps int
	for _, n := range names {
		raw := read(filepath.Join(dir, filepath.Base(n)))
		var payload any
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			fail("%s: %v", n, err)
		}
		if t, err := toonweb.Encode(payload); err == nil {
			encodable++
			jt += tokens.EstimateTokens(raw)
			tt += tokens.EstimateTokens(t)
		}
		if strings.HasPrefix(filepath.Base(n), "snapshot__") {
			md, err := robot.WebMarkdownFromSnapshot(raw)
			if err != nil {
				fail("%s: %v", n, err)
			}
			snaps++
			sjt += tokens.EstimateTokens(raw)
			smt += tokens.EstimateTokens(md)
		}
	}
	test := read("internal/robot/token_corpus_test.go")
	corpus := map[string]any{
		"envelopes":      len(names),
		"toon_encodable": encodable,
		"toon_json":      jt,
		"toon_tokens":    tt,
		"toon_floor":     floor(test, "toonFloorPercent"),
		"snapshots":      snaps,
		"md_json":        sjt,
		"md_tokens":      smt,
		"md_floor":       floor(test, "markdownFloorPercent"),
	}
	must(100*float64(jt-tt)/float64(jt) >= corpus["toon_floor"].(float64), "TOON savings fell below the floor")
	must(100*float64(sjt-smt)/float64(sjt) >= corpus["md_floor"].(float64), "markdown savings fell below the floor")

	// The snapshots the figure shows; their TOON is the browser engine's, printed by the site build.
	var shown []snapshot
	for _, f := range []string{"snapshot__00_scale0.json", "snapshot__01_scale1.json"} {
		raw := read(filepath.Join(dir, f))
		md, err := robot.WebMarkdownFromSnapshot(raw)
		if err != nil {
			fail("%s: %v", f, err)
		}
		var snap struct {
			Sessions []struct {
				Agents []any `json:"agents"`
			} `json:"sessions"`
		}
		_ = json.Unmarshal([]byte(raw), &snap)
		agents := 0
		for _, s := range snap.Sessions {
			agents += len(s.Agents)
		}
		shown = append(shown, snapshot{
			File: f, Sessions: len(snap.Sessions), Agents: agents,
			JSON: strings.TrimSpace(raw), Markdown: md, MDTokens: tokens.EstimateTokens(md),
		})
	}
	return map[string]any{"source": dir, "corpus": corpus, "snapshots": shown}
}

func main() {
	if len(os.Args) != 2 {
		fail("usage: facts OUT.json")
	}
	var err error
	if repo, err = filepath.Abs("../.."); err != nil {
		fail("%v", err)
	}

	// Policy: the default rules, numbered as the page numbers them: blocked, then approval, then allowed.
	p := policy.DefaultPolicy()
	var rules []rule
	for _, r := range p.Blocked {
		rules = append(rules, rule{Action: "block", Reason: r.Reason, SLB: r.SLB})
	}
	for _, r := range p.ApprovalRequired {
		rules = append(rules, rule{Action: "approve", Reason: r.Reason, SLB: r.SLB})
	}
	for _, r := range p.Allowed {
		rules = append(rules, rule{Action: "allow", Reason: r.Reason, SLB: r.SLB})
	}

	// Robot surface and harness table, exactly as --robot-capabilities reports them.
	caps, err := robot.GetCapabilities()
	if err != nil {
		fail("capabilities: %v", err)
	}
	harnesses := agent.AllHarnesses()

	// Reasoning modes and the built-in ensembles.
	catalog, err := ensemble.GlobalCatalog()
	if err != nil {
		fail("mode catalog: %v", err)
	}
	var modes []mode
	for _, m := range catalog.ListModes() {
		modes = append(modes, mode{
			ID: m.ID, Code: m.Code, Name: m.Name, Category: string(m.Category),
			Letter: m.Category.CategoryLetter(), Tier: string(m.Tier), Short: m.ShortDesc,
		})
	}
	var presetsOut []preset
	for _, e := range ensemble.EmbeddedEnsembles {
		ids, err := ensemble.ResolveModeRefs(e.Modes, catalog)
		if err != nil {
			fail("preset %s: %v", e.Name, err)
		}
		presetsOut = append(presetsOut, preset{
			Name: e.Name, DisplayName: e.DisplayName, Description: e.Description,
			Modes: ids, Strategy: string(e.Synthesis.Strategy),
		})
	}
	var categories []string
	for _, c := range ensemble.AllCategories() {
		categories = append(categories, string(c))
	}

	out := map[string]any{
		"policy":     map[string]any{"rules": rules},
		"robot":      map[string]any{"categories": caps.Categories, "commands": caps.Commands},
		"harnesses":  harnesses,
		"modes":      map[string]any{"categories": categories, "modes": modes, "presets": presetsOut},
		"commands":   countCommands(cli.RootCommand()),
		"dcg":        dcgLane(),
		"encodings":  encodings(),
		"generator":  "website/engine/facts",
		"ntm_module": "github.com/Dicklesworthstone/ntm",
	}
	b, err := json.MarshalIndent(out, "", " ")
	if err != nil {
		fail("encode: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(os.Args[1]), 0o755); err != nil {
		fail("%v", err)
	}
	if err := os.WriteFile(os.Args[1], b, 0o644); err != nil {
		fail("%v", err)
	}
	fmt.Printf("facts: %d robot commands, %d harnesses, %d modes, %d presets\n", len(caps.Commands), len(harnesses), len(modes), len(presetsOut))
}
