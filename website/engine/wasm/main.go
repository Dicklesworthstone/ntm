//go:build js && wasm

// Command wasm exposes pieces of NTM to the ntm-tool.com figures, compiled from
// internal/: the default destructive-command policy and the pane-state parser
// (check and parse, below), and the demos' entry points in api.go. The page
// calls them through globalThis.ntmEngine; each call takes strings and returns
// a JSON string.
package main

import (
	"encoding/json"
	"io"
	"log"
	"log/slog"
	"syscall/js"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/policy"
)

type verdict struct {
	Action string `json:"action"`
	Reason string `json:"reason,omitempty"`
	Rule   string `json:"rule,omitempty"`
	SLB    bool   `json:"slb,omitempty"`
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

func encode(v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		return `{"error":` + jsonString(err.Error()) + `}`
	}
	return string(b)
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func main() {
	// Some packages log as they work (rotation logs each FSM transition); in a
	// browser that would only fill the worker's console.
	slog.SetDefault(slog.New(slog.DiscardHandler))
	log.SetOutput(io.Discard)

	rules := policy.DefaultPolicy()
	parser := agent.NewParser()

	check := js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 1 {
			return encode(verdict{Action: "allow"})
		}
		m := rules.Check(args[0].String())
		if m == nil {
			return encode(verdict{Action: "allow"})
		}
		return encode(verdict{Action: string(m.Action), Reason: m.Reason, Rule: m.Pattern, SLB: m.SLB})
	})

	parse := js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 1 {
			return encode(map[string]string{"error": "no capture"})
		}
		hint := agent.AgentType("")
		if len(args) > 1 {
			hint = agent.AgentType(args[1].String())
		}
		s, err := parser.ParseWithHint(args[0].String(), hint)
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
	})

	fns := map[string]any{
		"check": check,
		"parse": parse,
	}
	for name, fn := range api() {
		fns[name] = fn
	}
	js.Global().Set("ntmEngine", js.ValueOf(fns))
	js.Global().Call("dispatchEvent", js.Global().Get("Event").New("ntm-engine-ready"))
	select {}
}
