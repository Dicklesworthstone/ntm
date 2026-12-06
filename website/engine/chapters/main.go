// Command chapters writes website/src/generated/chapters.json: the inputs the
// chapter figures of ntm-tool.com open on (Protect, Recover, Automate) and NTM's
// answer to each, computed natively when the site is built. Where a figure runs
// the engine in the browser (../api, compiled to WebAssembly), the answer here
// comes from the same function, so the page prints it before the engine starts
// and then shows the browser's own, which matches. The rest is printed only:
// --robot-markdown and the lines NTM hands to dcg come from packages the
// browser build does not link (internal/robot and internal/cli, through the
// exports ../build.sh's overlay adds).
//
// The build fails when an answer is an error, or when a sample no longer shows
// what the page says about it.
//
// Usage (from website/engine, through build.sh's overlay):
//
//	go run -overlay dist/overlay/overlay.json ./chapters OUT.json
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/Dicklesworthstone/ntm/internal/cli"
	"github.com/Dicklesworthstone/ntm/internal/handoff"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/tokens"
	"github.com/Dicklesworthstone/ntm/website/engine/api"
	"github.com/Dicklesworthstone/ntm/website/engine/web/toonweb"
)

var repo string

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "chapters: "+format+"\n", args...)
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

// call runs one api function on input, fails the build on an error answer, and
// returns the answer both raw (for the page) and decoded into T (for checks).
func call[T any](fn string, input any) (json.RawMessage, T) {
	var out T
	raw, err := json.Marshal(input)
	if err != nil {
		fail("%s: %v", fn, err)
	}
	answer := api.Call(fn, raw)
	var e map[string]any
	if json.Unmarshal(answer, &e) == nil && len(e) == 1 {
		if msg, ok := e["error"].(string); ok {
			fail("%s answered an error: %s", fn, msg)
		}
	}
	if err := json.Unmarshal(answer, &out); err != nil {
		fail("%s: %v", fn, err)
	}
	return answer, out
}

type sample struct {
	ID     string          `json:"id"`
	Label  string          `json:"label"`
	Note   string          `json:"note,omitempty"`
	Input  any             `json:"input"`
	Output json.RawMessage `json:"output"`
}

/* ---------- Recover: the handoff a fresh agent receives ---------- */

// The clocks the handoff figure offers: how long after the handoff was last
// written the next agent reads it. The page computes the same instants from the
// YAML's updated_at (else created_at); a handoff with neither is read at noDate.
var ages = []struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Minutes int    `json:"minutes"`
}{
	{"soon", "15 min later", 15},
	{"day", "Next day", 20 * 60},
	{"days", "3 days on", 3 * 24 * 60},
	{"month", "A month on", 30 * 24 * 60},
}

const noDate = "2026-12-05T15:00:00Z"

type handoffAnswer struct {
	Valid   bool `json:"valid"`
	Quality struct {
		Score  int    `json:"score"`
		Status string `json:"status"`
	} `json:"quality"`
	Injection struct {
		FreshSpawn string `json:"fresh_spawn"`
	} `json:"injection"`
}

func readAt(text string, minutes int) string {
	var h handoff.Handoff
	if err := yaml.Unmarshal([]byte(text), &h); err != nil {
		fail("handoff: %v", err)
	}
	base := h.UpdatedAt
	if base.IsZero() {
		base = h.CreatedAt
	}
	if base.IsZero() {
		return noDate
	}
	return base.Add(time.Duration(minutes) * time.Minute).UTC().Format(time.RFC3339)
}

func handoffs() map[string]any {
	files := []struct{ id, label, file string }{
		{"example", "The example handoff", "internal/handoff/testdata/example.yaml"},
		{"complete", "Every field", "testdata/handoffs/valid_complete.yaml"},
		{"minimal", "Goal and now only", "testdata/handoffs/valid_minimal.yaml"},
		{"nogoal", "No goal", "testdata/handoffs/invalid_missing_goal.yaml"},
	}
	var out []sample
	for _, f := range files {
		text := read(f.file)
		in := map[string]string{"yaml": text, "now": readAt(text, ages[0].Minutes), "path": filepath.Base(f.file)}
		raw, a := call[handoffAnswer]("handoff", in)
		out = append(out, sample{ID: f.id, Label: f.label, Note: f.file, Input: in, Output: raw})
		switch f.id {
		case "example":
			must(a.Valid && a.Quality.Status == "high", "example.yaml should be a valid, high-quality handoff: %+v", a.Quality)
			must(strings.Contains(a.Injection.FreshSpawn, "**Your immediate task:** Add refresh token rotation"), "example.yaml's prompt no longer leads with its now: %q", a.Injection.FreshSpawn)
		case "nogoal":
			must(!a.Valid, "invalid_missing_goal.yaml should fail validation")
		}
	}
	return map[string]any{"samples": out, "ages": ages, "no_date": noDate}
}

/* ---------- Recover: one pane's lease, and the context forecast ---------- */

type lifecycleAnswer struct {
	Steps []struct {
		OK        bool   `json:"ok"`
		ErrorCode string `json:"error_code"`
		After     *struct {
			State string `json:"state"`
		} `json:"after"`
	} `json:"steps"`
}

type step = map[string]string

const pane = "%7"

func rotator(op string, kv ...string) step {
	return with(step{"op": op, "pane": pane, "owner": "context-rotator", "kind": "context_rotation"}, kv...)
}

func with(s step, kv ...string) step {
	for i := 0; i+1 < len(kv); i += 2 {
		s[kv[i]] = kv[i+1]
	}
	return s
}

func lifecycles() []sample {
	failover := step{"op": "acquire", "pane": pane, "owner": "caam-failover", "kind": "caam_failover"}
	restart := step{"op": "acquire", "pane": pane, "owner": "auth-restart", "kind": "auth_restart"}
	scenarios := []struct {
		id, label, note string
		steps           []step
		want            []string // the state after each step, or the refusal's code
	}{
		{
			"rotate", "A full rotation", "context rotation, with an account failover arriving mid-way",
			[]step{
				rotator("acquire"),
				rotator("transition", "to", "handing_off", "reason", "spawn_and_handoff"),
				failover,
				rotator("transition", "to", "verifying", "reason", "handoff_delivered"),
				rotator("complete", "reason", "context_rotation_completed"),
			},
			[]string{"draining", "handing_off", "lease_held", "verifying", "idle"},
		},
		{
			"compact", "Compaction was enough", "try_compact_first: the agent's own compaction brought usage back under the threshold",
			[]step{
				rotator("acquire"),
				restart,
				rotator("abort", "reason", "compaction succeeded, rotation not needed"),
			},
			[]string{"draining", "lease_held", "idle"},
		},
		{
			"crash", "Interrupted mid-handoff", "the handoff could not be sent; the pane waits, recoverable, at its checkpoint",
			[]step{
				rotator("acquire"),
				rotator("transition", "to", "handing_off", "reason", "spawn_and_handoff"),
				rotator("fail", "checkpoint", "handing_off", "reason", "failed to send handoff context; original agent preserved", "recovery_hint", "inspect durable continuation state and retry or resolve rotation"),
				rotator("acquire"),
				rotator("transition", "to", "handing_off", "reason", "spawn_and_handoff"),
				rotator("transition", "to", "verifying", "reason", "handoff_delivered"),
				rotator("complete", "reason", "context_rotation_completed"),
			},
			[]string{"draining", "handing_off", "failed_recoverable", "draining", "handing_off", "verifying", "idle"},
		},
		{
			"skip", "Skipping a step", "verifying before the handoff happened",
			[]step{
				rotator("acquire"),
				rotator("transition", "to", "verifying", "reason", "handoff_delivered"),
				rotator("transition", "to", "handing_off", "reason", "spawn_and_handoff"),
				rotator("transition", "to", "verifying", "reason", "handoff_delivered"),
				rotator("complete", "reason", "context_rotation_completed"),
			},
			[]string{"draining", "invalid_transition", "handing_off", "verifying", "idle"},
		},
	}
	var out []sample
	for _, s := range scenarios {
		in := map[string]any{"steps": s.steps}
		raw, a := call[lifecycleAnswer]("lifecycle", in)
		must(len(a.Steps) == len(s.want), "lifecycle %s: %d steps answered, want %d", s.id, len(a.Steps), len(s.want))
		for i, st := range a.Steps {
			got := st.ErrorCode
			if st.OK && st.After != nil {
				got = st.After.State
			}
			must(got == s.want[i], "lifecycle %s step %d: got %q, want %q", s.id, i, got, s.want[i])
		}
		out = append(out, sample{ID: s.id, Label: s.label, Note: s.note, Input: in, Output: raw})
	}
	return out
}

// The rotation figure's pane: a steady climb sampled every 30 seconds, as the
// coordinator's observation pass would see it, until usage passes the rotation
// threshold the figure sets. Then either the agent's own compaction brings it
// down, or (weak) compaction frees little and a replacement pane takes over.
// The page builds the same readings for other rates with series() in
// src/figures/rotation.ts.
type climbSpec struct {
	Key            string  `json:"key"`
	Generation     string  `json:"generation"`
	ContextLimit   int64   `json:"context_limit"`
	StartTokens    int64   `json:"start_tokens"`
	Start          string  `json:"start"`
	StepSeconds    int     `json:"step_seconds"`
	SpanMinutes    int     `json:"span_minutes"`
	StopAt         float64 `json:"stop_at"`
	Rate           int     `json:"rate"`
	MinRate        int     `json:"min_rate"`
	MaxRate        int     `json:"max_rate"`
	RateStep       int     `json:"rate_step"`
	Threshold      float64 `json:"threshold"`
	CompactTo      float64 `json:"compact_to"`
	WeakTo         float64 `json:"weak_to"`
	NextKey        string  `json:"next_key"`
	NextGeneration string  `json:"next_generation"`
	NextStart      float64 `json:"next_start"`
}

var climb = climbSpec{
	Key: "%7", Generation: "claude:4821", ContextLimit: 200_000, StartTokens: 80_000,
	Start: "2026-12-05T14:00:00Z", StepSeconds: 30, SpanMinutes: 45, StopAt: 0.98,
	Rate: 3000, MinRate: 1000, MaxRate: 8000, RateStep: 500,
	Threshold: 0.90, CompactTo: 0.31, WeakTo: 0.87, NextKey: "%9", NextGeneration: "claude:5170", NextStart: 0.09,
}

type reading struct {
	Key          string `json:"key"`
	Generation   string `json:"generation"`
	Tokens       int64  `json:"tokens"`
	ContextLimit int64  `json:"context_limit"`
	ObservedAt   string `json:"observed_at"`
}

// series is series() in src/figures/rotation.ts, step for step.
func series(rate int, weak bool) []reading {
	c := climb
	start, err := time.Parse(time.RFC3339, c.Start)
	if err != nil {
		fail("%v", err)
	}
	of := func(f float64) int64 { return int64(math.Round(f * float64(c.ContextLimit))) }
	var out []reading
	tokens, key, gen, trigger := c.StartTokens, c.Key, c.Generation, -1
	for k := 0; k*c.StepSeconds <= c.SpanMinutes*60; k++ {
		switch {
		case k == 0:
		case trigger >= 0 && k == trigger+1 && !weak:
			tokens = of(c.CompactTo)
		case trigger >= 0 && k == trigger+1:
			tokens = of(c.WeakTo)
		case trigger >= 0 && k == trigger+2 && weak:
			key, gen, tokens = c.NextKey, c.NextGeneration, of(c.NextStart)
		default:
			tokens += int64(rate * c.StepSeconds / 60)
		}
		if float64(tokens) > c.StopAt*float64(c.ContextLimit) {
			break
		}
		out = append(out, reading{key, gen, tokens, c.ContextLimit, start.Add(time.Duration(k*c.StepSeconds) * time.Second).UTC().Format(time.RFC3339)})
		if trigger < 0 && float64(tokens) > c.Threshold*float64(c.ContextLimit) {
			trigger = k
		}
	}
	return out
}

func forecasts() map[string]any {
	var samples []sample
	for _, s := range []struct {
		id   string
		weak bool
	}{{"compact", false}, {"rotate", true}} {
		in := map[string]any{"readings": series(climb.Rate, s.weak)}
		raw, a := call[struct {
			Forecasts []struct {
				Level string  `json:"level"`
				Usage float64 `json:"usage"`
			} `json:"forecasts"`
		}]("forecast", in)
		first := map[string]float64{}
		for _, f := range a.Forecasts {
			if _, seen := first[f.Level]; !seen {
				first[f.Level] = f.Usage
			}
		}
		must(len(a.Forecasts) > 0 && a.Forecasts[0].Level == "warning", "forecast %s: a steady climb should warn first: %+v", s.id, a.Forecasts)
		must(math.Round(first["warning"]*100) == 78 && math.Round(first["urgent"]*100) == 89, "forecast %s: the page says warning at 78%% and urgent at 89%%: %+v", s.id, a.Forecasts)
		must(first["urgent"] < climb.Threshold, "forecast %s: urgent should come before the rotation threshold", s.id)
		samples = append(samples, sample{ID: s.id, Input: in, Output: raw})
	}
	return map[string]any{"climb": climb, "samples": samples}
}

/* ---------- Protect: a command taken apart, and what dcg is handed ---------- */

type presets struct {
	Policy []struct {
		Label   string `json:"label"`
		Command string `json:"command"`
	} `json:"policy"`
}

func explained(p presets) []sample {
	var out []sample
	for i, c := range p.Policy {
		in := map[string]string{"command": c.Command}
		raw, _ := call[map[string]any]("explain", in)
		out = append(out, sample{ID: "p" + strconv.Itoa(i), Label: c.Label, Input: in, Output: raw})
	}
	return out
}

// The prompt the dcg lane shows going to a Codex pane, and the lines NTM
// takes out of it for dcg.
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

/* ---------- Automate: one snapshot as JSON, TOON and markdown; the corpus floors ---------- */

type encoding struct {
	File       string `json:"file"`
	Sessions   int    `json:"sessions"`
	Agents     int    `json:"agents"`
	JSON       string `json:"json"`
	TOON       string `json:"toon"`
	Markdown   string `json:"markdown"`
	JSONTokens int    `json:"json_tokens"`
	TOONTokens int    `json:"toon_tokens"`
	MDTokens   int    `json:"markdown_tokens"`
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

	var shown []encoding
	for _, f := range []string{"snapshot__00_scale0.json", "snapshot__01_scale1.json", "snapshot__02_scale2.json"} {
		raw := read(filepath.Join(dir, f))
		_, t := call[struct {
			TOON       string `json:"toon"`
			JSONTokens int    `json:"json_tokens"`
			TOONTokens int    `json:"toon_tokens"`
		}]("toon", map[string]string{"json": raw})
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
		shown = append(shown, encoding{
			File: f, Sessions: len(snap.Sessions), Agents: agents,
			JSON: strings.TrimSpace(raw), TOON: t.TOON, Markdown: md,
			JSONTokens: t.JSONTokens, TOONTokens: t.TOONTokens, MDTokens: tokens.EstimateTokens(md),
		})
	}
	return map[string]any{"source": dir, "corpus": corpus, "snapshots": shown}
}

func main() {
	if len(os.Args) != 3 {
		fail("usage: chapters PRESETS.json OUT.json")
	}
	slog.SetDefault(slog.New(slog.DiscardHandler))
	log.SetOutput(io.Discard)
	var err error
	if repo, err = filepath.Abs("../.."); err != nil {
		fail("%v", err)
	}
	var p presets
	b, err := os.ReadFile(os.Args[1])
	if err != nil {
		fail("%v", err)
	}
	if err := json.Unmarshal(b, &p); err != nil {
		fail("%s: %v", os.Args[1], err)
	}
	out := map[string]any{
		"generator": "website/engine/chapters",
		"handoff":   handoffs(),
		"lifecycle": lifecycles(),
		"forecast":  forecasts(),
		"explain":   explained(p),
		"dcg":       dcgLane(),
		"encodings": encodings(),
	}
	if b, err = json.Marshal(out); err != nil {
		fail("encode: %v", err)
	}
	if err := os.WriteFile(os.Args[2], b, 0o644); err != nil {
		fail("%v", err)
	}
	fmt.Printf("chapters: %d bytes\n", len(b))
}
