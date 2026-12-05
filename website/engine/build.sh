#!/usr/bin/env bash
# Builds what the site takes from NTM's Go code:
#   dist/ntm.wasm         internal/policy and internal/agent, compiled for the browser
#   dist/wasm_exec.js     the Go toolchain's loader for it
#   ../src/generated/facts.json   registries and verdicts, from ./facts run natively
#
# The browser build needs no change to NTM's sources. Three files in packages the
# policy imports touch processes, FIFOs or file locks, which a browser lacks; an
# overlay (go build -overlay) gives the js target the repo's own non-unix
# fallbacks for two of them, by changing only their //go:build line, and one
# stub for the third (overlay/registry_lock_js.go.txt). The figures never call
# any of the three.
set -euo pipefail
cd "$(dirname "$0")"
here="$(pwd -P)"
repo="$(cd ../.. && pwd -P)"
dist="$here/dist"
ov="$dist/overlay"
rm -rf "$dist"
mkdir -p "$ov"

# reuse SRC as DEST under a new //go:build line, keeping every other byte
retag() {
  local dest="$1" src="$2" tag="$3" file
  head -1 "$repo/$src" | grep -q '^//go:build' || { echo "build.sh: $src has no //go:build line" >&2; exit 1; }
  file="$ov/$(echo "$dest" | tr '/' '_').txt"
  { echo "//go:build $tag"; tail -n +2 "$repo/$src"; } > "$file"
  printf '"%s":"%s"' "$repo/$dest" "$file"
}
{
  printf '{"Replace":{'
  retag internal/process/detach_unix.go internal/process/detach_unix.go '!windows && !js'; printf ','
  retag internal/process/detach_js.go internal/process/detach_windows.go 'js'; printf ','
  retag internal/tmux/fifo_js.go internal/tmux/fifo_windows.go 'js'; printf ','
  printf '"%s":"%s"' "$repo/internal/agentmail/registry_lock_js.go" "$here/overlay/registry_lock_js.go.txt"
  printf '}}\n'
} > "$ov/overlay.json"

GOOS=js GOARCH=wasm go build -overlay "$ov/overlay.json" -trimpath -ldflags "-s -w" -o "$dist/ntm.wasm" ./wasm
cp "$(go env GOROOT)/lib/wasm/wasm_exec.js" "$dist/wasm_exec.js"
go run ./facts "$here/../src/presets.json" "$here/../src/generated/facts.json"
echo "engine: $(wc -c < "$dist/ntm.wasm" | tr -d ' ') bytes of wasm"
