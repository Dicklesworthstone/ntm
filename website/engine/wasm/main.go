//go:build js && wasm

// Command wasm exposes pieces of NTM to the ntm-tool.com figures, compiled from
// internal/ through ../api: the default destructive-command policy and the
// pane-state parser (check and parse, below), and the demos' functions
// (api.go). The page calls them through globalThis.ntmEngine; each call takes
// strings and returns a JSON string.
package main

import (
	"io"
	"log"
	"log/slog"
	"syscall/js"

	"github.com/Dicklesworthstone/ntm/website/engine/api"
)

func main() {
	// Some packages log as they work (rotation logs each FSM transition); in a
	// browser that would only fill the worker's console.
	slog.SetDefault(slog.New(slog.DiscardHandler))
	log.SetOutput(io.Discard)

	check := js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 1 {
			return `{"action":"allow"}`
		}
		return string(api.Check(args[0].String()))
	})

	parse := js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 1 {
			return `{"error":"no capture"}`
		}
		hint := ""
		if len(args) > 1 {
			hint = args[1].String()
		}
		return string(api.Parse(args[0].String(), hint))
	})

	fns := map[string]any{
		"check": check,
		"parse": parse,
	}
	for name, fn := range demos() {
		fns[name] = fn
	}
	js.Global().Set("ntmEngine", js.ValueOf(fns))
	js.Global().Call("dispatchEvent", js.Global().Get("Event").New("ntm-engine-ready"))
	select {}
}
