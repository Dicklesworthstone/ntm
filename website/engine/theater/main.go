// Command theater writes website/src/generated/theater.json: the samples the
// live console under the hero opens on, and NTM's answer to each, computed by
// running ../api natively when the site is built. The browser runs the same
// functions compiled to WebAssembly, so the page can print these answers before
// its engine has started, and then shows its own, which match.
//
// The inputs are NTM's: pane captures from its tests, two epics from its own
// tracker (replayed from an earlier state), its policy presets, its redaction
// test cases, robot-output envelopes and the glob table from reservationpath's
// tests. The deadlock scenarios are worked examples. The build fails when an
// answer is an error, or when a sample no longer shows what its label says.
//
// Usage (from website/engine, through build.sh's overlay):
//
//	go run -overlay dist/overlay/overlay.json ./theater PRESETS.json DEMOS.json OUT.json
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/Dicklesworthstone/ntm/website/engine/api"
)

// now is every sample's clock: the answers must not depend on when the site is built.
const now = "2026-12-05T15:00:00Z"

var repo string

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "theater: "+format+"\n", args...)
	os.Exit(1)
}

type sample struct {
	ID     string          `json:"id"`
	Label  string          `json:"label"`
	Note   string          `json:"note,omitempty"`
	Input  any             `json:"input"`
	Output json.RawMessage `json:"output"`
	Want   *bool           `json:"want,omitempty"`
}

// call runs one api function on input and fails the build on an error answer.
func call(fn string, input any) json.RawMessage {
	raw, err := json.Marshal(input)
	if err != nil {
		fail("%s: %v", fn, err)
	}
	return answer(fn, api.Call(fn, raw))
}

func answer(fn string, out []byte) json.RawMessage {
	var e struct {
		Error *string `json:"error"`
	}
	if json.Unmarshal(out, &e) == nil && e.Error != nil {
		var m map[string]any
		if json.Unmarshal(out, &m) == nil && len(m) == 1 {
			fail("%s answered an error: %s", fn, *e.Error)
		}
	}
	return out
}

func must(ok bool, format string, args ...any) {
	if !ok {
		fail(format, args...)
	}
}

/* ---------- The repo's inputs, from demos.json and presets.json ---------- */

type bead map[string]any

type demos struct {
	Panes struct {
		Calibration []struct {
			ID        string `json:"id"`
			AgentType string `json:"agent_type"`
			File      string `json:"file"`
			Capture   string `json:"capture"`
		} `json:"calibration"`
		Captures []struct {
			File      string `json:"file"`
			AgentType string `json:"agent_type"`
			Capture   string `json:"capture"`
		} `json:"captures"`
	} `json:"panes"`
	Beads struct {
		Epics []struct {
			Epic  string `json:"epic"`
			Title string `json:"title"`
			Beads []bead `json:"beads"`
		} `json:"epics"`
	} `json:"beads"`
	Reservations struct {
		Overlap []struct {
			A    string `json:"a"`
			B    string `json:"b"`
			Want bool   `json:"want"`
		} `json:"overlap"`
	} `json:"reservations"`
	Redaction struct {
		Categories []struct {
			Name     string `json:"name"`
			Category string `json:"category"`
			Input    string `json:"input"`
		} `json:"categories"`
		NotSecrets    []string `json:"not_secrets"`
		RealPasswords []string `json:"real_passwords"`
	} `json:"redaction"`
	TOON struct {
		Files []struct {
			File string `json:"file"`
			Text string `json:"text"`
		} `json:"files"`
	} `json:"toon"`
}

type presets struct {
	Policy []struct {
		Label   string `json:"label"`
		Command string `json:"command"`
	} `json:"policy"`
}

func readJSON(path string, v any) {
	b, err := os.ReadFile(path)
	if err != nil {
		fail("%v", err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		fail("%s: %v", path, err)
	}
}

/* ---------- 1. Read a pane ---------- */

func panes(d demos) []sample {
	capture := func(file string) (string, string) {
		for _, c := range d.Panes.Captures {
			if c.File == file {
				return c.Capture, c.AgentType
			}
		}
		b, err := os.ReadFile(filepath.Join(repo, "internal/agent/testdata", file))
		if err != nil {
			fail("%v", err)
		}
		// The agent-type hint each capture is parsed with (the codes the page's picker offers).
		hint := map[string]string{"claude": "cc", "omp": "omp"}[strings.SplitN(file, "_", 2)[0]]
		must(hint != "", "no agent type for %s", file)
		return string(b), hint
	}
	calibration := func(id string) (string, string, string) {
		for _, c := range d.Panes.Calibration {
			if c.ID == id {
				return c.Capture, c.AgentType, "internal/health/testdata/calibration/" + c.File
			}
		}
		fail("calibration fixture %s is missing", id)
		return "", "", ""
	}
	var out []sample
	add := func(id, label, note, capture, agentType string) {
		in := map[string]string{"capture": capture, "agent_type": agentType}
		health := call("paneHealth", in)
		parse := answer("parse", api.Parse(capture, agentType))
		out = append(out, sample{ID: id, Label: label, Note: note, Input: in, Output: json.RawMessage(fmt.Sprintf(`{"parse":%s,"health":%s}`, parse, health))})
	}
	for _, f := range []struct{ id, label, file string }{
		{"cc-limit", "Claude Code, out of quota", "cc_ratelimit.txt"},
		{"cod-work", "Codex, writing code", "cod_working.txt"},
		{"gmi-limit", "Gemini, quota spent", "gmi_ratelimit.txt"},
	} {
		c, t := capture(f.file)
		add(f.id, f.label, "internal/agent/testdata/"+f.file, c, t)
	}
	for _, f := range []struct{ id, label, fixture string }{
		{"panic", "A Go panic", "crash-unrecovered-go-panic"},
		{"recovered", "Panic, then a prompt", "recovered-prompt-after-panic"},
	} {
		c, t, note := calibration(f.fixture)
		add(f.id, f.label, note, c, t)
	}
	for _, f := range []struct{ id, label, file string }{
		{"omp-sub", "Oh My Pi, running subagents", "omp_nerd_working_subagents.txt"},
		{"cc-work", "Claude Code, mid-turn", "claude_working_monitor.txt"},
	} {
		c, t := capture(f.file)
		add(f.id, f.label, "internal/agent/testdata/"+f.file, c, t)
	}
	return out
}

/* ---------- 2. Hand out work ---------- */

// The panes the work goes to: three idle, one busy.
var agents = []map[string]any{
	{"id": "cc_1", "agent_type": "cc", "pane_index": 1, "idle": true, "context_usage": 0.31},
	{"id": "cc_2", "agent_type": "cc", "pane_index": 2, "idle": false, "context_usage": 0.62, "active_assignments": 1},
	{"id": "cod_1", "agent_type": "cod", "pane_index": 3, "idle": true, "context_usage": 0.12},
	{"id": "gmi_1", "agent_type": "gmi", "pane_index": 4, "idle": true, "context_usage": 0.78},
}

func assignments(d demos) []sample {
	epic := func(id string) (string, []bead) {
		for _, e := range d.Beads.Epics {
			if e.Epic == id {
				return e.Title, e.Beads
			}
		}
		fail("epic %s is missing from demos.json", id)
		return "", nil
	}
	// replay reopens the epic as it stood before the beads in done were closed:
	// open and unclaimed, so no assignee yet.
	replay := func(beads []bead, done []string, gate string) []bead {
		closed := map[string]bool{}
		for _, id := range done {
			closed[id] = true
		}
		out := make([]bead, 0, len(beads))
		for _, b := range beads {
			c := bead{}
			for k, v := range b {
				c[k] = v
			}
			c["status"] = "open"
			delete(c, "assignee")
			if closed[b["id"].(string)] {
				c["status"] = "closed"
			}
			if b["id"] == gate {
				var labels []any
				if l, ok := b["labels"].([]any); ok {
					labels = append(labels, l...)
				}
				c["labels"] = append(labels, "human-gated")
			}
			out = append(out, c)
		}
		return out
	}
	var out []sample
	add := func(id, label, epicID string, done []string, gate string) {
		title, beads := epic(epicID)
		in := map[string]any{"beads": replay(beads, done, gate), "agents": agents, "now": now}
		if gate != "" {
			in["gated_labels"] = []string{"human-gated"}
		}
		out = append(out, sample{ID: id, Label: label, Note: epicID + " · " + title, Input: in, Output: call("handOut", in)})
	}
	add("retry-gated", "Design done, one held for review", "bd-hh0ac.6", []string{"bd-hh0ac.6.1"}, "bd-hh0ac.6.2")
	add("retry-start", "Retry policies, from the start", "bd-hh0ac.6", nil, "")
	add("hooks-mid", "Webhooks, dispatcher shipped", "bd-3s2f", []string{"bd-2o8r"}, "")

	// The default must hand out work, hold the gated bead and reserve files.
	var first struct {
		Eligibility struct {
			Excluded []struct {
				ID      string   `json:"id"`
				Reasons []string `json:"reasons"`
			} `json:"excluded"`
		} `json:"eligibility"`
		Plan struct {
			Recommendations []struct {
				BeadID string `json:"bead_id"`
			} `json:"recommendations"`
		} `json:"plan"`
	}
	must(json.Unmarshal(out[0].Output, &first) == nil, "handOut answer did not decode")
	must(len(first.Plan.Recommendations) >= 2, "the default hand-out recommends %d beads", len(first.Plan.Recommendations))
	gated := false
	for _, x := range first.Eligibility.Excluded {
		gated = gated || (x.ID == "bd-hh0ac.6.2" && strings.Contains(strings.Join(x.Reasons, ","), "operator_gated"))
	}
	must(gated, "the default hand-out no longer holds the human-gated bead")
	return out
}

/* ---------- 3. Guard ---------- */

func guard(p presets) []sample {
	var out []sample
	for i, c := range p.Policy {
		out = append(out, sample{ID: fmt.Sprintf("p%d", i), Label: c.Label, Input: map[string]string{"command": c.Command}, Output: answer("check", api.Check(c.Command))})
	}
	must(len(out) > 0, "presets.json has no policy commands")
	// Open on the command hidden in a substitution, the case a plain pattern match misses.
	for i, s := range out {
		if strings.Contains(s.Input.(map[string]string)["command"], "$(") {
			out[0], out[i] = out[i], out[0]
			break
		}
	}
	return out
}

/* ---------- 4. Scrub secrets ---------- */

func secrets(d demos) []sample {
	input := func(category string) string {
		for _, c := range d.Redaction.Categories {
			if c.Category == category {
				return c.Input
			}
		}
		fail("no redaction test case for %s", category)
		return ""
	}
	named := func(name string) string {
		for _, c := range d.Redaction.Categories {
			if c.Name == name {
				return c.Input
			}
		}
		fail("no redaction test case named %q", name)
		return ""
	}
	var out []sample
	add := func(id, label, note, text string, want []string, none bool) {
		in := map[string]string{"text": text}
		res := call("redact", in)
		var r struct {
			Findings []struct {
				Category string `json:"category"`
			} `json:"findings"`
		}
		must(json.Unmarshal(res, &r) == nil, "redact answer did not decode")
		found := map[string]bool{}
		for _, f := range r.Findings {
			found[f.Category] = true
		}
		for _, w := range want {
			must(found[w], "%s: no %s finding", id, w)
		}
		must(!none || len(r.Findings) == 0, "%s: expected no findings, got %d", id, len(r.Findings))
		out = append(out, sample{ID: id, Label: label, Note: note, Input: in, Output: res})
	}
	// The test cases' own values, in the lines an agent's shell would print them in.
	shell := strings.Join([]string{
		"$ cat .env.local",
		"DATABASE_URL=" + input("DATABASE_URL"),
		"AWS_ACCESS_KEY_ID=" + named("AWS Access Key ID (AKIA)"),
		input("AWS_SECRET_KEY"),
		input("PASSWORD"),
		d.Redaction.NotSecrets[0],
		`$ curl -s -H "Authorization: ` + input("BEARER_TOKEN") + `" https://ci.internal/api/runs`,
		"$ head -1 deploy/id_rsa",
		input("PRIVATE_KEY"),
	}, "\n")
	add("shell", "An agent's shell", "values from internal/redaction's tests", shell, []string{"DATABASE_URL", "AWS_ACCESS_KEY", "AWS_SECRET_KEY", "PASSWORD", "BEARER_TOKEN", "PRIVATE_KEY"}, false)

	var keys []string
	var cats []string
	for _, n := range []string{"OpenAI project key", "Anthropic key", "GitHub personal token (ghp)", "Google API key", "JWT token"} {
		for _, c := range d.Redaction.Categories {
			if c.Name == n {
				keys = append(keys, "# "+c.Name, c.Input)
				cats = append(cats, c.Category)
			}
		}
	}
	add("providers", "Provider tokens", "one test case per provider", strings.Join(keys, "\n"), cats, false)
	add("lookalikes", "Look-alikes it leaves alone", "password_false_positive_test.go", strings.Join(d.Redaction.NotSecrets, "\n"), nil, true)
	add("passwords", "Passwords it still catches", "password_false_positive_test.go", strings.Join(d.Redaction.RealPasswords, "\n"), []string{"PASSWORD"}, false)
	return out
}

/* ---------- 5. TOON ---------- */

func encodings(d demos) []sample {
	command := map[string]string{"status": "--robot-status", "agent_names": "--robot-agent-names", "alerts": "--robot-alerts", "tail": "--robot-tail", "error": "an error envelope"}
	var out []sample
	for _, f := range []string{"status__25_scale5.json", "status__21_scale1.json", "agent_names__33_scale2.json", "alerts__28_scale2.json", "tail__43_scale1.json", "error__36_session_not_found.json"} {
		text := ""
		for _, t := range d.TOON.Files {
			if t.File == f {
				text = t.Text
			}
		}
		must(text != "", "token corpus file %s is missing from demos.json", f)
		kind := strings.SplitN(f, "__", 2)[0]
		label, note := command[kind], f
		if kind == "status" {
			var s struct {
				Sessions []any `json:"sessions"`
				Summary  struct {
					Total int `json:"total_agents"`
				} `json:"summary"`
			}
			must(json.Unmarshal([]byte(text), &s) == nil, "%s did not decode", f)
			label = fmt.Sprintf("%s, %d sessions", label, len(s.Sessions))
			note = fmt.Sprintf("%d sessions, %d agents · %s", len(s.Sessions), s.Summary.Total, f)
		}
		in := map[string]string{"json": text}
		out = append(out, sample{ID: strings.TrimSuffix(f, ".json"), Label: label, Note: note, Input: in, Output: call("toon", in)})
	}
	return out
}

/* ---------- 6. Reservations ---------- */

func overlaps(d demos) []sample {
	var out []sample
	for _, p := range [][2]string{
		{"src/*/main.go", "src/service/*.go"},
		{"src/[a-c]*", "src/[d-f]*"},
		{"src/**/test?.go", "src/pkg/*1.go"},
		{"src/*/main.go", "src/service/*.rs"},
		{"src/**/a/**/b.go", "src/x/ab.go"},
		{"src/*", "src/nested/file.go"},
	} {
		for _, r := range d.Reservations.Overlap {
			if r.A == p[0] && r.B == p[1] {
				in := map[string]string{"a": r.A, "b": r.B}
				res := call("globOverlap", in)
				var o struct {
					MayOverlap bool `json:"may_overlap"`
				}
				must(json.Unmarshal(res, &o) == nil && o.MayOverlap == r.Want, "%s ~ %s: NTM no longer agrees with its test", r.A, r.B)
				want := r.Want
				out = append(out, sample{ID: fmt.Sprintf("g%d", len(out)), Label: r.A + "  ·  " + r.B, Input: in, Output: res, Want: &want})
			}
		}
	}
	must(len(out) >= 4, "found only %d of the glob pairs in reservationpath's tests", len(out))
	return out
}

func deadlocks() []sample {
	edge := func(waiter, holder, resource, since string) map[string]string {
		return map[string]string{"waiter": waiter, "holder": holder, "resource": resource, "reason": "reservation", "since": "2026-12-05T" + since + ":00Z"}
	}
	var out []sample
	add := func(id, label, note string, edges ...map[string]string) {
		in := map[string]any{"edges": edges, "now": now}
		out = append(out, sample{ID: id, Label: label, Note: note, Input: in, Output: call("detectDeadlocks", in)})
	}
	add("ring", "Three agents in a ring", "a worked example",
		edge("BlueLake", "GreenCastle", "internal/store/migrations/**", "14:40"),
		edge("GreenCastle", "RedStone", "internal/ledger/post.go", "14:44"),
		edge("RedStone", "BlueLake", "internal/api/**", "14:47"),
		edge("AmberRiver", "BlueLake", "internal/api/router.go", "14:50"))
	add("pair", "Two agents, crossed", "a worked example",
		edge("BlueLake", "GreenCastle", "internal/auth/session.go", "14:31"),
		edge("GreenCastle", "BlueLake", "internal/auth/token.go", "14:36"))
	add("queue", "A queue, no cycle", "a worked example",
		edge("BlueLake", "GreenCastle", "internal/api/**", "14:40"),
		edge("GreenCastle", "RedStone", "internal/ledger/post.go", "14:44"),
		edge("AmberRiver", "RedStone", "internal/ledger/post.go", "14:52"))
	return out
}

func main() {
	if len(os.Args) != 4 {
		fail("usage: theater PRESETS.json DEMOS.json OUT.json")
	}
	slog.SetDefault(slog.New(slog.DiscardHandler))
	log.SetOutput(io.Discard)
	var err error
	if repo, err = filepath.Abs("../.."); err != nil {
		fail("%v", err)
	}
	var p presets
	readJSON(os.Args[1], &p)
	var d demos
	readJSON(os.Args[2], &d)
	out := map[string]any{
		"generator": "website/engine/theater",
		"now":       now,
		"pane":      panes(d),
		"assign":    assignments(d),
		"policy":    guard(p),
		"redact":    secrets(d),
		"toon":      encodings(d),
		"overlap":   overlaps(d),
		"deadlock":  deadlocks(),
	}
	b, err := json.Marshal(out)
	if err != nil {
		fail("encode: %v", err)
	}
	if err := os.WriteFile(os.Args[3], b, 0o644); err != nil {
		fail("%v", err)
	}
	fmt.Printf("theater: %d bytes\n", len(b))
}
