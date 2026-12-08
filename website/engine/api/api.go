// Package api is what the ntm-tool.com engine runs: NTM's own packages behind
// functions that each take one JSON object and return one JSON object, or
// {"error": "..."} when the input cannot be used. ../wasm exposes them to the
// page, compiled to WebAssembly; ../theater runs the same functions natively
// when the site is built, so the answers printed in the page are the ones the
// browser recomputes.
//
// Anything that depends on the time takes it as "now" (RFC 3339) from the
// caller, so the same input gives the same answer on every visit and machine.
// Stateful coordinators are created afresh for every call.
//
// It builds only through ../build.sh's overlay (go build -overlay): it calls the
// exported wrappers and virtual packages that overlay adds.
package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/assign"
	"github.com/Dicklesworthstone/ntm/internal/handoff"
	"github.com/Dicklesworthstone/ntm/internal/health"
	"github.com/Dicklesworthstone/ntm/internal/policy"
	"github.com/Dicklesworthstone/ntm/internal/ratelimit"
	"github.com/Dicklesworthstone/ntm/internal/recovery"
	"github.com/Dicklesworthstone/ntm/internal/redaction"
	"github.com/Dicklesworthstone/ntm/internal/reservationpath"
	"github.com/Dicklesworthstone/ntm/internal/reservationsim"
	"github.com/Dicklesworthstone/ntm/internal/rotation"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/tokens"
	"github.com/Dicklesworthstone/ntm/internal/worksource"
	"github.com/Dicklesworthstone/ntm/website/engine/web/deadlockweb"
	"github.com/Dicklesworthstone/ntm/website/engine/web/forecastweb"
	"github.com/Dicklesworthstone/ntm/website/engine/web/toonweb"
)

type handler func([]byte) (any, error)

func decode[T any](f func(T) (any, error)) handler {
	return func(raw []byte) (any, error) {
		var in T
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, fmt.Errorf("input: %v", err)
		}
		return f(in)
	}
}

var handlers = map[string]handler{
	"paneHealth":         decode(paneHealth),
	"eligibility":        decode(eligibility),
	"planAllocations":    decode(planAllocations),
	"handOut":            decode(handOut),
	"reservationPaths":   decode(reservationPaths),
	"globOverlap":        decode(globOverlap),
	"globMatch":          decode(globMatch),
	"adviseReservations": decode(adviseReservations),
	"detectDeadlocks":    decode(detectDeadlocks),
	"redact":             decode(redact),
	"toon":               decode(toon),
	"handoff":            decode(readHandoff),
	"lifecycle":          decode(lifecycle),
	"forecast":           decode(forecast),
	"pasteOrType":        decode(pasteOrType),
	"explain":            decode(explain),
}

// Names lists every function Call answers.
func Names() []string {
	names := make([]string, 0, len(handlers))
	for n := range handlers {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Call runs one function on one JSON object and returns its answer as JSON.
func Call(name string, input []byte) []byte {
	h, ok := handlers[name]
	if !ok {
		return encode(failure{fmt.Sprintf("no function %q", name)})
	}
	out, err := h(input)
	if err != nil {
		return encode(failure{err.Error()})
	}
	return encode(out)
}

type failure struct {
	Error string `json:"error"`
}

func encode(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		e, _ := json.Marshal(err.Error())
		return []byte(`{"error":` + string(e) + `}`)
	}
	return b
}

func at(field, s string) (time.Time, error) {
	if strings.TrimSpace(s) == "" {
		return time.Time{}, fmt.Errorf("%s is required (RFC 3339, e.g. 2026-12-05T15:00:00Z)", field)
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("%s: %v", field, err)
	}
	return t, nil
}

/* ---------- The policy and the pane parser (the page's check and parse) ---------- */

var (
	rules  = policy.DefaultPolicy()
	parser = agent.NewParser()
)

type verdict struct {
	Action string `json:"action"`
	Reason string `json:"reason,omitempty"`
	Rule   string `json:"rule,omitempty"`
	SLB    bool   `json:"slb,omitempty"`
}

// Check is NTM's default destructive-command policy's verdict on one command.
func Check(command string) []byte {
	m := rules.Check(command)
	if m == nil {
		return encode(verdict{Action: "allow"})
	}
	return encode(verdict{Action: string(m.Action), Reason: m.Reason, Rule: m.Pattern, SLB: m.SLB})
}

type explainIn struct {
	Command string `json:"command"`
}

// explainPart is one subcommand the policy checks on its own: its action, or
// "none" when no rule matches it, and which default rule decided it.
type explainPart struct {
	Text   string `json:"text"`
	Action string `json:"action"`
	Reason string `json:"reason,omitempty"`
	Rule   int    `json:"rule"`
	SLB    bool   `json:"slb,omitempty"`
}

type explainOut struct {
	verdict
	RuleIndex int           `json:"rule_index"`
	Parts     []explainPart `json:"parts"`
}

// ruleIndex places a match in the default rules read as one list: blocked,
// then approval_required, then allowed, as facts.json lists them. -1: no rule.
func ruleIndex(m *policy.Match) int {
	if m == nil {
		return -1
	}
	lists := [][]policy.Rule{rules.Blocked, rules.ApprovalRequired, rules.Allowed}
	pick := map[policy.Action]int{policy.ActionBlock: 0, policy.ActionApprove: 1, policy.ActionAllow: 2}[m.Action]
	base := 0
	for i := 0; i < pick; i++ {
		base += len(lists[i])
	}
	for i, r := range lists[pick] {
		if r.Pattern == m.Pattern {
			return base + i
		}
	}
	return -1
}

// explain is Check's verdict on a command together with the subcommands it
// took the command apart into and the verdict on each: the most restrictive
// one is the answer (block, then approve, then allow).
func explain(in explainIn) (any, error) {
	out := explainOut{verdict: verdict{Action: "allow"}, RuleIndex: -1, Parts: []explainPart{}}
	if m := rules.Check(in.Command); m != nil {
		// The rule is named by its place in the list (rule_index); its regex can run to a kilobyte.
		out.verdict = verdict{Action: string(m.Action), Reason: m.Reason, SLB: m.SLB}
		out.RuleIndex = ruleIndex(m)
	}
	parts, matches := rules.WebExplain(in.Command)
	for i, text := range parts {
		p := explainPart{Text: text, Action: "none", Rule: -1}
		if m := matches[i]; m != nil {
			p.Action, p.Reason, p.Rule, p.SLB = string(m.Action), m.Reason, ruleIndex(m), m.SLB
		}
		out.Parts = append(out.Parts, p)
	}
	return out, nil
}

type reading struct {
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

// Parse is internal/agent's reading of one pane capture, with an optional agent-type hint.
func Parse(capture, hint string) []byte {
	s, err := parser.ParseWithHint(capture, agent.AgentType(hint))
	if err != nil {
		return encode(map[string]string{"error": err.Error()})
	}
	return encode(reading{
		Type:           string(s.Type),
		Working:        s.IsWorking,
		Idle:           s.IsIdle,
		RateLimited:    s.IsRateLimited,
		ContextLow:     s.IsContextLow,
		Error:          s.IsInError,
		Confidence:     s.Confidence,
		Recommendation: string(s.GetRecommendation()),
		Context:        s.ContextRemaining,
		Work:           s.WorkIndicators,
		Limits:         s.LimitIndicators,
	})
}

/* ---------- 1. Pane reader: internal/health and internal/ratelimit ---------- */

type paneIn struct {
	Capture   string `json:"capture"`
	AgentType string `json:"agent_type"`
}

type paneOut struct {
	AtPrompt    bool           `json:"at_prompt"`
	Crashed     bool           `json:"crashed"`
	RateLimited bool           `json:"rate_limited"`
	Issues      []health.Issue `json:"issues"`
	Banner      string         `json:"banner,omitempty"`
	WaitSeconds int            `json:"wait_seconds,omitempty"`
	ResetHint   string         `json:"reset_hint,omitempty"`
}

func paneHealth(in paneIn) (any, error) {
	atPrompt, limit, issues, crashed := health.WebClassify(in.Capture, in.AgentType)
	if issues == nil {
		issues = []health.Issue{}
	}
	out := paneOut{AtPrompt: atPrompt, Crashed: crashed, RateLimited: limit.RateLimited, Issues: issues}
	if limit.RateLimited {
		out.Banner = ratelimit.LiveRateLimitBanner(in.Capture, agent.AgentType(in.AgentType), 0)
		out.WaitSeconds, out.ResetHint = limit.WaitSeconds, limit.ResetHint
	}
	return out, nil
}

/* ---------- 2. Ready work to agents: internal/worksource and internal/assign ---------- */

type eligibilityIn struct {
	Beads         []json.RawMessage   `json:"beads"`
	Candidates    []string            `json:"candidates"`
	GatedLabels   []string            `json:"gated_labels"`
	ProgramLabels []string            `json:"program_labels"`
	OwnedBeads    map[string]string   `json:"owned_beads"`
	ReservedBeads map[string][]string `json:"reserved_beads"`
	HeldMutexes   map[string]string   `json:"held_mutexes"`
	Now           string              `json:"now"`
}

func eligible(in eligibilityIn) (worksource.Eligibility, error) {
	now, err := at("now", in.Now)
	if err != nil {
		return worksource.Eligibility{}, err
	}
	// One bead per line, as `br` exports them: the snapshot reads JSONL.
	var jsonl bytes.Buffer
	candidates := in.Candidates
	for i, raw := range in.Beads {
		if err := json.Compact(&jsonl, raw); err != nil {
			return worksource.Eligibility{}, fmt.Errorf("beads[%d]: %v", i, err)
		}
		jsonl.WriteByte('\n')
		if in.Candidates == nil {
			var id struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(raw, &id)
			candidates = append(candidates, id.ID)
		}
	}
	snap, err := worksource.WebSnapshot(jsonl.Bytes())
	if err != nil {
		return worksource.Eligibility{}, err
	}
	return snap.Filter(candidates, worksource.EligibilityPolicy{
		GatedLabels:   in.GatedLabels,
		ProgramLabels: in.ProgramLabels,
		OwnedBeads:    in.OwnedBeads,
		ReservedBeads: in.ReservedBeads,
		HeldMutexes:   in.HeldMutexes,
		Now:           now,
	}), nil
}

func eligibility(in eligibilityIn) (any, error) {
	return eligible(in)
}

// planBead is one ready bead. UnblocksIDs and PageRank are bv's graph signals
// for it, which `ntm assign` copies into AllocationReadyBead: the beads its
// completion makes ready, and its PageRank normalized to [0,1] across open
// work.
type planBead struct {
	ID          string   `json:"id"`
	Title       string   `json:"title"`
	Priority    int      `json:"priority"`
	Labels      []string `json:"labels"`
	UnblocksIDs []string `json:"unblocks_ids"`
	PageRank    float64  `json:"pagerank"`
}

type planAgent struct {
	ID                string  `json:"id"`
	AgentType         string  `json:"agent_type"`
	PaneIndex         int     `json:"pane_index"`
	Idle              bool    `json:"idle"`
	ContextUsage      float64 `json:"context_usage"`
	ActiveAssignments int     `json:"active_assignments"`
}

type planIn struct {
	Beads               []planBead  `json:"beads"`
	Agents              []planAgent `json:"agents"`
	Session             string      `json:"session"`
	Relax               bool        `json:"relax"`
	BVAvailable         bool        `json:"bv_available"`
	MaxRecommendations  int         `json:"max_recommendations"`
	AlternativesPerBead int         `json:"alternatives_per_bead"`
}

// plan builds AllocationInput the way internal/cli/assign.go does
// (buildAssignAllocationBeads and buildAssignAllocationInput) from rows a page
// can supply, then runs NTM's planner.
func plan(in planIn) assign.AllocationPlan {
	session := in.Session
	if session == "" {
		session = "ntm"
	}
	beads := make([]assign.AllocationReadyBead, 0, len(in.Beads))
	for _, b := range in.Beads {
		taskType := assign.InferTaskType(b.Title)
		beads = append(beads, assign.AllocationReadyBead{
			ID:           b.ID,
			Title:        b.Title,
			TaskType:     taskType,
			Priority:     b.Priority,
			Labels:       append([]string(nil), b.Labels...),
			UnblocksIDs:  append([]string(nil), b.UnblocksIDs...),
			PageRank:     b.PageRank,
			ResourceCost: assign.EstimateBeadResourceCost(b.Title, taskType),
		})
	}
	agents := make([]assign.AllocationAgent, 0, len(in.Agents))
	totalActive, totalHeadroom := 0, 0.0
	for _, a := range in.Agents {
		headroom := assign.EstimateAgentResourceHeadroom(a.ContextUsage, "", a.ActiveAssignments)
		totalActive += a.ActiveAssignments
		totalHeadroom += headroom
		agents = append(agents, assign.AllocationAgent{
			ID:                a.ID,
			Session:           session,
			PaneIndex:         a.PaneIndex,
			AgentType:         tmux.AgentType(a.AgentType).Canonical(),
			Idle:              a.Idle,
			ContextUsage:      a.ContextUsage,
			ActiveAssignments: a.ActiveAssignments,
			AssignmentLimit:   1,
			ResourceHeadroom:  headroom,
		})
	}
	sessionHeadroom := 0.0
	if len(agents) > 0 {
		sessionHeadroom = totalHeadroom / float64(len(agents))
	}
	return assign.PlanAllocations(assign.AllocationInput{
		Relax:      in.Relax,
		ReadyBeads: beads,
		Agents:     agents,
		Sessions: []assign.AllocationSession{{
			Name:              session,
			ActiveAssignments: totalActive,
			AssignmentLimit:   totalActive + len(agents),
			ResourceHeadroom:  sessionHeadroom,
		}},
		BVAvailable:         in.BVAvailable,
		MaxRecommendations:  in.MaxRecommendations,
		AlternativesPerBead: in.AlternativesPerBead,
	})
}

func planAllocations(in planIn) (any, error) {
	return plan(in), nil
}

type pathsIn struct {
	Title       string `json:"title"`
	Description string `json:"description"`
}

type pathsOut struct {
	Paths         []string `json:"paths"`
	DeclaresOwned bool     `json:"declares_owned"`
	Refusal       string   `json:"refusal,omitempty"`
	RefusalCode   string   `json:"refusal_code,omitempty"`
}

// paths is the file scope `ntm assign` reserves for a bead, or the reason it
// refuses the bead unclaimed (ntm#336).
func paths(in pathsIn) (pathsOut, error) {
	out := pathsOut{Paths: []string{}, DeclaresOwned: assign.DeclaresOwnedPaths(in.Description)}
	p, err := assign.ReservationPathsForAssignment(in.Title, in.Description)
	switch {
	case err == nil:
		out.Paths = p
	case errors.Is(err, assign.ErrOwnedSectionHasNoPaths):
		out.Refusal, out.RefusalCode = err.Error(), "owned_section_has_no_paths"
	case errors.Is(err, assign.ErrNoReservationPaths):
		out.Refusal, out.RefusalCode = err.Error(), "no_reservation_paths"
	default:
		return out, err
	}
	return out, nil
}

func reservationPaths(in pathsIn) (any, error) {
	return paths(in)
}

type handOutBead struct {
	ID           string   `json:"id"`
	Title        string   `json:"title"`
	Description  string   `json:"description"`
	Status       string   `json:"status"`
	Priority     int      `json:"priority"`
	Labels       []string `json:"labels"`
	Dependencies []struct {
		DependsOnID string `json:"depends_on_id"`
		Type        string `json:"type"`
	} `json:"dependencies"`
}

type handOutIn struct {
	Beads       []json.RawMessage `json:"beads"`
	GatedLabels []string          `json:"gated_labels"`
	HeldMutexes map[string]string `json:"held_mutexes"`
	Agents      []planAgent       `json:"agents"`
	Now         string            `json:"now"`
}

// graphSignals is what bv tells the planner about one bead (bv.GraphSignals):
// the beads its completion makes ready, and its PageRank normalized to [0,1]
// across open work.
type graphSignals struct {
	UnblocksIDs []string `json:"unblocks_ids"`
	PageRank    float64  `json:"pagerank"`
}

type handOutOut struct {
	Eligibility worksource.Eligibility `json:"eligibility"`
	// Graph is bv's graph signals for each dispatchable bead, as the planner
	// was given them.
	Graph        map[string]graphSignals `json:"graph"`
	Plan         assign.AllocationPlan   `json:"plan"`
	Reservations map[string]pathsOut     `json:"reservations"`
}

// handOut is one round of handing out work, in three of NTM's steps: which
// beads may be dispatched (worksource), which idle pane takes which of those
// (the allocation planner, with bv present), and the files each pick would
// reserve. The planner gets bv's graph signals for each dispatchable bead,
// worked out from the beads given by bv's own rules: what it unblocks
// (bvUnblocks) and its PageRank (bvPageRank). Its betweenness stays 0, which
// is what bv reports for it: bv measures betweenness over the beads not
// closed, and a dispatchable bead waits on none of them, so no shortest path
// runs through it.
func handOut(in handOutIn) (any, error) {
	el, err := eligible(eligibilityIn{Beads: in.Beads, GatedLabels: in.GatedLabels, HeldMutexes: in.HeldMutexes, Now: in.Now})
	if err != nil {
		return nil, err
	}
	ok := map[string]bool{}
	for _, id := range el.EligibleIDs {
		ok[id] = true
	}
	beads := make([]handOutBead, len(in.Beads))
	byID := map[string]handOutBead{}
	for i, raw := range in.Beads {
		if err := json.Unmarshal(raw, &beads[i]); err != nil {
			return nil, fmt.Errorf("beads[%d]: %v", i, err)
		}
		byID[beads[i].ID] = beads[i]
	}
	out := handOutOut{Eligibility: el, Graph: map[string]graphSignals{}, Reservations: map[string]pathsOut{}}
	rank := bvPageRank(beads)
	var ready []planBead
	for _, b := range beads {
		if !ok[b.ID] {
			continue
		}
		g := graphSignals{UnblocksIDs: bvUnblocks(beads, b.ID), PageRank: rank[b.ID]}
		if g.UnblocksIDs == nil {
			g.UnblocksIDs = []string{}
		}
		out.Graph[b.ID] = g
		ready = append(ready, planBead{ID: b.ID, Title: b.Title, Priority: b.Priority, Labels: b.Labels, UnblocksIDs: g.UnblocksIDs, PageRank: g.PageRank})
	}
	out.Plan = plan(planIn{Beads: ready, Agents: in.Agents, BVAvailable: true})
	for _, r := range out.Plan.Recommendations {
		b := byID[r.BeadID]
		if out.Reservations[b.ID], err = paths(pathsIn{Title: b.Title, Description: b.Description}); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// bvUnblocks is what bv reports a bead unblocks (beads_viewer pkg/analysis
// computeUnblocks: the "unblocks" of each --robot-plan item, which `ntm
// assign` hands the planner): the open or in-progress beads that are not ready
// now and would be if that bead alone were closed. It applies bv's readiness
// rules (beads_viewer pkg/model/readiness.go) to the beads' dependency edges:
// a blocks, conditional-blocks or waits-for edge, or one with no type, holds a
// bead until the bead it names is closed, and a parent-child edge makes a bead
// inherit its open parent's readiness. A blocking edge to a bead outside the
// sample holds it, as an unknown one does in bv; a parent outside the sample
// does not, because the samples are epics cut from NTM's tracker, where their
// parents are there and ready. Deferred, pinned and template rows, which the
// samples do not have, are not modelled.
func bvUnblocks(beads []handOutBead, id string) []string {
	byID := make(map[string]*handOutBead, len(beads))
	for i := range beads {
		byID[beads[i].ID] = &beads[i]
	}
	closed := func(b *handOutBead) bool { return b.Status == "closed" || b.Status == "tombstone" }
	if b := byID[id]; b == nil || closed(b) {
		return nil
	}
	// clear reports whether every dependency of b is resolved once done is
	// closed. seen holds the parent chain walked so far: a parent cycle never
	// resolves, as in bv.
	var clear func(b *handOutBead, done string, seen map[string]bool) bool
	clear = func(b *handOutBead, done string, seen map[string]bool) bool {
		for _, d := range b.Dependencies {
			on := byID[d.DependsOnID]
			switch {
			case bvBlocking(d.Type):
				if on == nil || (on.ID != done && !closed(on)) {
					return false
				}
			case d.Type == "parent-child":
				if on == nil || on.ID == done || closed(on) {
					continue
				}
				if seen[on.ID] {
					return false
				}
				seen[on.ID] = true
				ok := clear(on, done, seen)
				delete(seen, on.ID)
				if !ok {
					return false
				}
			}
		}
		return true
	}
	ready := func(b *handOutBead, done string) bool {
		return (b.Status == "open" || b.Status == "in_progress") && b.ID != done && clear(b, done, map[string]bool{b.ID: true})
	}
	var out []string
	for i := range beads {
		if b := &beads[i]; b.ID != id && !ready(b, "") && ready(b, id) {
			out = append(out, b.ID)
		}
	}
	sort.Strings(out)
	return out
}

// bvBlocking is bv's DependencyType.IsBlocking: the edges that hold a bead.
func bvBlocking(t string) bool {
	return t == "" || t == "blocks" || t == "conditional-blocks" || t == "waits-for"
}

// bvPageRank is bv's normalized PageRank of each bead (the pagerank_norm of
// --robot-triage, which `ntm assign` hands the planner), computed as bv
// computes it (beads_viewer pkg/analysis NewAnalyzer, computePageRank and
// ComputeImpactScores) over the beads given: one node per bead in ID order,
// an edge from each bead to every bead it is held by (bvBlocking), power
// iteration from a uniform start with damping 0.85, the rank of beads held by
// none spread over all, until the step is under 1e-6 or 1000 rounds; then
// each rank divided by the highest among beads not closed.
func bvPageRank(beads []handOutBead) map[string]float64 {
	byID := make(map[string]*handOutBead, len(beads))
	for i := range beads {
		byID[beads[i].ID] = &beads[i]
	}
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	index := make(map[string]int, len(ids))
	for i, id := range ids {
		index[id] = i
	}
	out := make([][]int, len(ids))
	for u, id := range ids {
		seen := map[int]bool{}
		for _, d := range byID[id].Dependencies {
			if v, ok := index[d.DependsOnID]; ok && bvBlocking(d.Type) && !seen[v] {
				seen[v] = true
				out[u] = append(out[u], v)
			}
		}
		sort.Ints(out[u])
	}
	const damp, tol = 0.85, 1e-6
	n := float64(len(ids))
	rank := make([]float64, len(ids))
	next := make([]float64, len(ids))
	for i := range rank {
		rank[i] = 1.0 / n
	}
	for iter := 0; iter < 1000; iter++ {
		for i := range next {
			next[i] = (1 - damp) / n
		}
		dangling := 0.0
		for j := range ids {
			if len(out[j]) == 0 {
				dangling += rank[j]
				continue
			}
			share := damp * rank[j] / float64(len(out[j]))
			for _, i := range out[j] {
				next[i] += share
			}
		}
		if dangling != 0 {
			add := damp * dangling / n
			for i := range next {
				next[i] += add
			}
		}
		diff := 0.0
		for i := range rank {
			d := next[i] - rank[i]
			diff += d * d
		}
		rank, next = next, rank
		if math.Sqrt(diff) < tol {
			break
		}
	}
	top := 0.0
	for i, id := range ids {
		if s := byID[id].Status; s != "closed" && s != "tombstone" && rank[i] > top {
			top = rank[i]
		}
	}
	norm := make(map[string]float64, len(ids))
	for i, id := range ids {
		if top > 0 {
			norm[id] = rank[i] / top
		}
	}
	return norm
}

/* ---------- 3. Reservations: internal/reservationpath, internal/reservationsim, coordinator deadlocks ---------- */

type overlapIn struct {
	A string `json:"a"`
	B string `json:"b"`
}

func globOverlap(in overlapIn) (any, error) {
	return map[string]bool{"may_overlap": reservationpath.MayOverlap(in.A, in.B)}, nil
}

type matchIn struct {
	Pattern string `json:"pattern"`
	Path    string `json:"path"`
}

func globMatch(in matchIn) (any, error) {
	return map[string]bool{"matches": reservationpath.Matches(in.Pattern, in.Path)}, nil
}

type adviseIn struct {
	Reservations            []reservationsim.ReservationRiskInput `json:"reservations"`
	Now                     string                                `json:"now"`
	HolderLastActive        map[string]time.Time                  `json:"holder_last_active"`
	StaleInProgressByHolder map[string]bool                       `json:"stale_in_progress_by_holder"`
	StaleInProgressByReason map[string]bool                       `json:"stale_in_progress_by_reason"`
	AgentMailUnavailable    bool                                  `json:"agent_mail_unavailable"`
	AgentMailError          string                                `json:"agent_mail_error"`
}

func adviseReservations(in adviseIn) (any, error) {
	now, err := at("now", in.Now)
	if err != nil {
		return nil, err
	}
	return reservationsim.AdviseReservations(in.Reservations, reservationsim.ReservationAdvisorOptions{
		Now:                     now,
		AgentMailUnavailable:    in.AgentMailUnavailable,
		AgentMailError:          in.AgentMailError,
		HolderLastActive:        in.HolderLastActive,
		StaleInProgressByHolder: in.StaleInProgressByHolder,
		StaleInProgressByReason: in.StaleInProgressByReason,
	}), nil
}

type deadlockIn struct {
	Edges []deadlockweb.WaitEdge `json:"edges"`
	Now   string                 `json:"now"`
}

func detectDeadlocks(in deadlockIn) (any, error) {
	now, err := at("now", in.Now)
	if err != nil {
		return nil, err
	}
	return deadlockweb.DetectDeadlocks(in.Edges, deadlockweb.DetectDeadlockOptions{Now: func() time.Time { return now }}), nil
}

/* ---------- 4. Secret redaction: internal/redaction ---------- */

type redactIn struct {
	Text string `json:"text"`
	Mode string `json:"mode"`
}

func redact(in redactIn) (any, error) {
	cfg := redaction.DefaultConfig()
	switch in.Mode {
	case "", "redact":
		cfg.Mode = redaction.ModeRedact
	case "warn":
		cfg.Mode = redaction.ModeWarn
	case "block":
		cfg.Mode = redaction.ModeBlock
	default:
		return nil, fmt.Errorf("mode %q: use redact, warn or block", in.Mode)
	}
	r := redaction.ScanAndRedact(in.Text, cfg)
	if r.Findings == nil {
		r.Findings = []redaction.Finding{}
	}
	redaction.AddLineInfo(in.Text, r.Findings)
	return r, nil
}

/* ---------- 5. TOON: internal/robot/toon.go and internal/tokens ---------- */

type toonIn struct {
	JSON string `json:"json"`
}

type toonOut struct {
	TOON       string `json:"toon"`
	JSONTokens int    `json:"json_tokens"`
	TOONTokens int    `json:"toon_tokens"`
}

// toon renders a robot payload as facts/main.go does for the encodings figure:
// decoded into `any`, encoded as TOON, each side counted by tokens.EstimateTokens.
func toon(in toonIn) (any, error) {
	text := strings.TrimSpace(in.JSON)
	var payload any
	if err := json.Unmarshal([]byte(text), &payload); err != nil {
		return nil, fmt.Errorf("json: %v", err)
	}
	t, err := toonweb.Encode(payload)
	if err != nil {
		return nil, err
	}
	return toonOut{TOON: t, JSONTokens: tokens.EstimateTokens(text), TOONTokens: tokens.EstimateTokens(t)}, nil
}

/* ---------- 6. Handoff to the prompt a fresh agent gets: internal/handoff and internal/recovery ---------- */

type handoffIn struct {
	YAML string `json:"yaml"`
	Now  string `json:"now"`
	Path string `json:"path"`
}

type fieldError struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

type handoffOut struct {
	Valid     bool                  `json:"valid"`
	Errors    []fieldError          `json:"errors"`
	Quality   handoff.QualityReport `json:"quality"`
	Injection struct {
		FreshSpawn   string `json:"fresh_spawn"`
		AfterClear   string `json:"after_clear"`
		AfterCompact string `json:"after_compact"`
	} `json:"injection"`
}

// readHandoff parses as handoff.Reader.Read does (yaml.Unmarshal, then Validate,
// keeping a partial handoff), scores it, and renders what recovery injects.
func readHandoff(in handoffIn) (any, error) {
	now, err := at("now", in.Now)
	if err != nil {
		return nil, err
	}
	var h handoff.Handoff
	if err := yaml.Unmarshal([]byte(in.YAML), &h); err != nil {
		return nil, err // yaml.v3's errors begin "yaml: "
	}
	out := handoffOut{Errors: []fieldError{}}
	for _, e := range h.Validate() {
		out.Errors = append(out.Errors, fieldError{Field: e.Field, Message: e.Message})
	}
	out.Valid = len(out.Errors) == 0
	out.Quality = h.ScoreQuality(now)
	path := in.Path
	if path == "" {
		path = "handoff.yaml"
	}
	hc := recovery.HandoffContextFromHandoff(&h, path)
	hc.Age = now.Sub(h.CreatedAt)
	out.Injection.FreshSpawn = recovery.GetInjectionForType(recovery.SessionFreshSpawn, hc, nil)
	out.Injection.AfterClear = recovery.GetInjectionForType(recovery.SessionAfterClear, hc, nil)
	out.Injection.AfterCompact = recovery.GetInjectionForType(recovery.SessionAfterCompact, hc, nil)
	return out, nil
}

/* ---------- 7. Rotation lifecycle (internal/rotation) and context forecast (internal/context) ---------- */

type lifecycleStep struct {
	Op           string `json:"op"` // acquire, transition, complete, abort, fail
	Pane         string `json:"pane"`
	Owner        string `json:"owner"`
	OpID         string `json:"op_id"`
	Kind         string `json:"kind"`
	To           string `json:"to"`
	Reason       string `json:"reason"`
	Checkpoint   string `json:"checkpoint"`
	RecoveryHint string `json:"recovery_hint"`
}

type lifecycleIn struct {
	Steps []lifecycleStep `json:"steps"`
}

type paneState struct {
	Pane           string   `json:"pane"`
	State          string   `json:"state"`
	Owner          string   `json:"owner,omitempty"`
	OpID           string   `json:"op_id,omitempty"`
	Kind           string   `json:"kind,omitempty"`
	FailedFrom     string   `json:"failed_from,omitempty"`
	LastCheckpoint string   `json:"last_checkpoint,omitempty"`
	RecoveryHint   string   `json:"recovery_hint,omitempty"`
	History        []string `json:"history"`
}

type stepOut struct {
	Op        string     `json:"op"`
	Pane      string     `json:"pane"`
	Owner     string     `json:"owner"`
	OK        bool       `json:"ok"`
	Error     string     `json:"error,omitempty"`
	ErrorCode string     `json:"error_code,omitempty"`
	After     *paneState `json:"after,omitempty"`
}

type lifecycleOut struct {
	States      []string    `json:"states"`
	Transitions [][2]string `json:"transitions"`
	Steps       []stepOut   `json:"steps"`
}

var lifecycleStates = []rotation.LifecycleState{
	rotation.StateIdle, rotation.StateDraining, rotation.StateHandingOff,
	rotation.StateVerifying, rotation.StateActive, rotation.StateFailedRecoverable,
}

// lifecycle replays steps against a new, in-memory LifecycleCoordinator (the
// coordinator NTM uses to fence context rotation, account failover and auth
// restarts on one pane). It also lists every transition ValidTransition allows.
// Timestamps are left out so the answer does not depend on the clock.
func lifecycle(in lifecycleIn) (any, error) {
	out := lifecycleOut{Transitions: [][2]string{}, Steps: []stepOut{}}
	for _, from := range lifecycleStates {
		out.States = append(out.States, string(from))
		for _, to := range lifecycleStates {
			if rotation.ValidTransition(from, to) {
				out.Transitions = append(out.Transitions, [2]string{string(from), string(to)})
			}
		}
	}
	c := rotation.NewLifecycleCoordinator()
	leases := map[[2]string]*rotation.LifecycleLease{}
	for _, s := range in.Steps {
		key := [2]string{s.Pane, s.Owner}
		var err error
		switch s.Op {
		case "acquire":
			var lease *rotation.LifecycleLease
			if lease, err = c.Acquire(s.Pane, s.Owner, s.OpID, s.Kind); err == nil {
				leases[key] = lease
			}
		case "transition", "complete", "abort", "fail":
			lease := leases[key]
			if lease == nil {
				err = fmt.Errorf("%s holds no lease on %s", s.Owner, s.Pane)
				break
			}
			switch s.Op {
			case "transition":
				err = c.Transition(lease, rotation.LifecycleState(s.To), s.Reason)
			case "complete":
				err = c.Complete(lease, s.Reason)
			case "abort":
				err = c.Abort(lease, s.Reason)
			case "fail":
				err = c.FailRecoverable(lease, s.Checkpoint, s.Reason, s.RecoveryHint)
			}
		default:
			return nil, fmt.Errorf("step op %q: use acquire, transition, complete, abort or fail", s.Op)
		}
		step := stepOut{Op: s.Op, Pane: s.Pane, Owner: s.Owner, OK: err == nil}
		if err != nil {
			step.Error = err.Error()
			switch {
			case errors.Is(err, rotation.ErrLifecycleLeaseHeld):
				step.ErrorCode = "lease_held"
			case errors.Is(err, rotation.ErrLeaseFenced):
				step.ErrorCode = "lease_fenced"
			case errors.Is(err, rotation.ErrInvalidTransition):
				step.ErrorCode = "invalid_transition"
			}
		}
		if snap, ok := c.Snapshot(s.Pane); ok {
			ps := paneState{
				Pane: snap.PaneKey, State: string(snap.State), Owner: snap.OwnerID, OpID: snap.OpID, Kind: snap.Kind,
				FailedFrom: string(snap.FailedFrom), LastCheckpoint: snap.LastCheckpoint, RecoveryHint: snap.RecoveryHint,
				History: []string{},
			}
			for _, t := range snap.History {
				ps.History = append(ps.History, string(t.From)+"→"+string(t.To))
			}
			step.After = &ps
		}
		out.Steps = append(out.Steps, step)
	}
	return out, nil
}

type contextReading struct {
	Key          string `json:"key"`
	Generation   string `json:"generation"`
	Tokens       int64  `json:"tokens"`
	ContextLimit int64  `json:"context_limit"`
	ObservedAt   string `json:"observed_at"`
}

type forecastIn struct {
	Readings []contextReading `json:"readings"`
}

type forecastOut struct {
	Key                 string  `json:"key"`
	Level               string  `json:"level"`
	ObservedAt          string  `json:"observed_at"`
	Usage               float64 `json:"usage"`
	Tokens              int64   `json:"tokens"`
	ContextLimit        int64   `json:"context_limit"`
	TokensPerMinute     float64 `json:"tokens_per_minute"`
	MinutesToExhaustion float64 `json:"minutes_to_exhaustion"`
	Samples             int     `json:"samples"`
	WindowMinutes       float64 `json:"window_minutes"`
}

// forecast feeds readings, oldest first, to a new ExhaustionForecaster (the
// coordinator's context forecaster), one observation pass per reading at that
// reading's time, and returns every advisory it raises.
func forecast(in forecastIn) (any, error) {
	rs := append([]contextReading(nil), in.Readings...)
	type timed struct {
		r contextReading
		t time.Time
	}
	ts := make([]timed, 0, len(rs))
	for i, r := range rs {
		t, err := at(fmt.Sprintf("readings[%d].observed_at", i), r.ObservedAt)
		if err != nil {
			return nil, err
		}
		ts = append(ts, timed{r, t})
	}
	sort.SliceStable(ts, func(i, j int) bool { return ts[i].t.Before(ts[j].t) })
	f := forecastweb.NewExhaustionForecaster()
	out := map[string][]forecastOut{"forecasts": {}}
	for _, x := range ts {
		for _, fc := range f.Observe([]forecastweb.ForecastObservation{{
			Key: x.r.Key, Generation: x.r.Generation, Tokens: x.r.Tokens, ContextLimit: x.r.ContextLimit, ObservedAt: x.t,
		}}, x.t) {
			p := fc.Prediction
			out["forecasts"] = append(out["forecasts"], forecastOut{
				Key: fc.Key, Level: fc.Level, ObservedAt: fc.ObservedAt.UTC().Format(time.RFC3339),
				Usage: p.CurrentUsage, Tokens: p.CurrentTokens, ContextLimit: p.ContextLimit,
				TokensPerMinute: p.TokenVelocity, MinutesToExhaustion: p.MinutesToExhaustion,
				Samples: p.SampleCount, WindowMinutes: p.WindowDuration,
			})
		}
	}
	return out, nil
}

/* ---------- 8. Paste or type: internal/tmux needsBufferSend ---------- */

type pasteIn struct {
	AgentType string `json:"agent_type"`
	Text      string `json:"text"`
}

func pasteOrType(in pasteIn) (any, error) {
	return map[string]bool{"paste": tmux.WebNeedsBufferSend(tmux.AgentType(in.AgentType), in.Text)}, nil
}
