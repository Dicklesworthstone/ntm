// Command facts writes website/src/generated/facts.json: the registries and
// verdicts the ntm-tool.com pages show, read from NTM's own packages when the
// site is built so that the page cannot drift from the code.
//
// Usage (from website/engine): go run ./facts ../src/presets.json ../src/generated/facts.json
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/cli"
	"github.com/Dicklesworthstone/ntm/internal/ensemble"
	"github.com/Dicklesworthstone/ntm/internal/policy"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/tokens"
)

type presets struct {
	Policy []struct {
		Label   string `json:"label"`
		Command string `json:"command"`
	} `json:"policy"`
	Fixtures []struct {
		File  string `json:"file"`
		Hint  string `json:"hint"`
		Label string `json:"label"`
	} `json:"fixtures"`
	Encodings []struct {
		File  string `json:"file"`
		Label string `json:"label"`
	} `json:"encodings"`
}

type verdict struct {
	Command string `json:"command"`
	Action  string `json:"action"`
	Reason  string `json:"reason,omitempty"`
	SLB     bool   `json:"slb,omitempty"`
}

type rule struct {
	Action string `json:"action"`
	Reason string `json:"reason"`
	SLB    bool   `json:"slb,omitempty"`
}

type reading struct {
	File           string   `json:"file"`
	Hint           string   `json:"hint"`
	Capture        string   `json:"capture"`
	Type           string   `json:"type"`
	Working        bool     `json:"working"`
	Idle           bool     `json:"idle"`
	RateLimited    bool     `json:"rate_limited"`
	ContextLow     bool     `json:"context_low"`
	Error          bool     `json:"error"`
	Confidence     float64  `json:"confidence"`
	Recommendation string   `json:"recommendation"`
	Context        *float64 `json:"context_remaining,omitempty"`
	Work           []string `json:"work_indicators,omitempty"`
	Limits         []string `json:"limit_indicators,omitempty"`
}

type encoding struct {
	File       string `json:"file"`
	JSON       string `json:"json"`
	TOON       string `json:"toon,omitempty"`
	TOONError  string `json:"toon_error,omitempty"`
	JSONTokens int    `json:"json_tokens"`
	TOONTokens int    `json:"toon_tokens,omitempty"`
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

func main() {
	if len(os.Args) != 3 {
		fail("usage: facts PRESETS.json OUT.json")
	}
	repo, err := filepath.Abs("../..")
	if err != nil {
		fail("%v", err)
	}
	raw, err := os.ReadFile(os.Args[1])
	if err != nil {
		fail("read presets: %v", err)
	}
	var in presets
	if err := json.Unmarshal(raw, &in); err != nil {
		fail("parse presets: %v", err)
	}

	// Policy: the default rules and the verdict on each preset command.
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
	var verdicts []verdict
	for _, c := range in.Policy {
		v := verdict{Command: c.Command, Action: "allow"}
		if m := p.Check(c.Command); m != nil {
			v.Action, v.Reason, v.SLB = string(m.Action), m.Reason, m.SLB
		}
		verdicts = append(verdicts, v)
	}

	// Parser: each fixture from internal/agent/testdata, read as NTM reads a pane.
	parser := agent.NewParser()
	var readings []reading
	for _, f := range in.Fixtures {
		b, err := os.ReadFile(filepath.Join(repo, "internal/agent/testdata", f.File))
		if err != nil {
			fail("fixture %s: %v", f.File, err)
		}
		s, err := parser.ParseWithHint(string(b), agent.AgentType(f.Hint))
		if err != nil {
			fail("parse %s: %v", f.File, err)
		}
		readings = append(readings, reading{
			File: f.File, Hint: f.Hint, Capture: string(b), Type: string(s.Type),
			Working: s.IsWorking, Idle: s.IsIdle, RateLimited: s.IsRateLimited, ContextLow: s.IsContextLow,
			Error: s.IsInError, Confidence: s.Confidence, Recommendation: string(s.GetRecommendation()),
			Context: s.ContextRemaining, Work: s.WorkIndicators, Limits: s.LimitIndicators,
		})
	}

	// Encodings: committed robot-output envelopes, rendered by the production renderers.
	var encodings []encoding
	for _, f := range in.Encodings {
		b, err := os.ReadFile(filepath.Join(repo, "internal/robot/testdata/token_corpus", f.File))
		if err != nil {
			fail("corpus %s: %v", f.File, err)
		}
		var payload any
		if err := json.Unmarshal(b, &payload); err != nil {
			fail("corpus %s: %v", f.File, err)
		}
		// The JSON is the committed envelope itself, in the order NTM wrote its fields.
		js := strings.TrimSpace(string(b))
		e := encoding{File: f.File, JSON: js, JSONTokens: tokens.EstimateTokens(js)}
		if toon, err := robot.Render(payload, robot.FormatTOON); err != nil {
			e.TOONError = err.Error()
		} else {
			e.TOON, e.TOONTokens = toon, tokens.EstimateTokens(toon)
		}
		encodings = append(encodings, e)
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
		"policy":     map[string]any{"rules": rules, "verdicts": verdicts},
		"readings":   readings,
		"encodings":  encodings,
		"robot":      map[string]any{"categories": caps.Categories, "commands": caps.Commands},
		"harnesses":  harnesses,
		"modes":      map[string]any{"categories": categories, "modes": modes, "presets": presetsOut},
		"commands":   countCommands(cli.RootCommand()),
		"generator":  "website/engine/facts",
		"ntm_module": "github.com/Dicklesworthstone/ntm",
	}
	b, err := json.MarshalIndent(out, "", " ")
	if err != nil {
		fail("encode: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(os.Args[2]), 0o755); err != nil {
		fail("%v", err)
	}
	if err := os.WriteFile(os.Args[2], b, 0o644); err != nil {
		fail("%v", err)
	}
	fmt.Printf("facts: %d robot commands, %d harnesses, %d modes, %d presets, %d fixtures, %d verdicts\n",
		len(caps.Commands), len(harnesses), len(modes), len(presetsOut), len(readings), len(verdicts))
}
