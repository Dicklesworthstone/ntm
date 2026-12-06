//go:build js && wasm

package main

import (
	"syscall/js"

	"github.com/Dicklesworthstone/ntm/website/engine/api"
)

// demos are the functions of ../api, merged into globalThis.ntmEngine beside
// check and parse. Each takes one JSON object as a string and returns one JSON
// object as a string, or {"error": "..."} when the input cannot be used.
func demos() map[string]any {
	fns := map[string]any{}
	for _, name := range api.Names() {
		fns[name] = js.FuncOf(func(_ js.Value, args []js.Value) any {
			if len(args) < 1 || args[0].Type() != js.TypeString {
				return `{"error":"expected one argument: a JSON object as a string"}`
			}
			return string(api.Call(name, []byte(args[0].String())))
		})
	}
	return fns
}
