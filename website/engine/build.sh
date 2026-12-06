#!/usr/bin/env bash
# Builds what the site takes from NTM's Go code:
#   dist/ntm.wasm         NTM's own packages behind ./api, compiled for the browser (./wasm)
#   dist/wasm_exec.js     the Go toolchain's loader for it
#   ../src/generated/facts.json   registries and verdicts, from ./facts run natively
#   ../src/generated/demos.json   the demos' inputs, taken from the repo by ./demos run natively
#   ../src/generated/theater.json the live console's samples and NTM's answers to them,
#                                 from ./theater running ./api natively: the same code
#                                 the browser runs, so the page can print them before
#                                 the engine has started
#   ../src/generated/chapters.json the chapter figures' samples and NTM's answers, from
#                                 ./chapters: ./api natively, as for theater.json, plus
#                                 two answers the browser build does not link
#                                 (--robot-markdown, and the lines a send hands to dcg)
#
# Neither build changes NTM's sources. Both go through an overlay
# (go build -overlay) generated here into dist/overlay, of five kinds:
#  - retag:  a file that touches processes, FIFOs or file locks, which a browser
#            lacks, kept for its own platforms by changing only its //go:build
#            line, or one of the repo's pure-Go non-unix fallbacks reused for js
#            the same way;
#  - stub:   a js-only file written for this build (overlay/*.go.txt), where the
#            repo has no fallback that compiles for js; the figures never reach
#            any of them;
#  - drop:   internal/sqliteutil without its blank import of the SQLite driver,
#            whose C runtime has no js port (nothing here opens a database);
#  - shim:   one exported wrapper added to a package as site_export.go
#            (overlay/*_web_js.go.txt), for an unexported function a demo runs;
#  - virtual package: a file or two of internal/ compiled as their own package
#            under web/ (a path that exists only in the overlay), so a demo can
#            use them without linking everything their home package imports;
#            only the package clause, and for deadlock.go one import path, change.
# Every generator checks that the text it changes is there exactly once.
set -euo pipefail
cd "$(dirname "$0")"
here="$(pwd -P)"
repo="$(cd ../.. && pwd -P)"
dist="$here/dist"
ov="$dist/overlay"
rm -rf "$dist"
mkdir -p "$ov"

entries=()
die() { echo "build.sh: $*" >&2; exit 1; }
# where the generated text for overlay path DEST is written
gen() { echo "$ov/$(echo "$1" | tr '/' '_').txt"; }
add() { entries+=("\"$repo/$1\":\"$2\""); }

# reuse SRC as DEST under a new //go:build line, keeping every other byte
retag() {
  local dest="$1" src="$2" tag="$3" file
  head -1 "$repo/$src" | grep -q '^//go:build' || die "$src has no //go:build line"
  file="$(gen "$dest")"
  { echo "//go:build $tag"; tail -n +2 "$repo/$src"; } > "$file"
  add "$dest" "$file"
}

# reuse SRC, which is constrained only by its file name, as DEST under a //go:build line
tag() {
  local dest="$1" src="$2" tag="$3" file
  head -1 "$repo/$src" | grep -q '^//go:build' && die "$src already has a //go:build line"
  file="$(gen "$dest")"
  { echo "//go:build $tag"; echo; cat "$repo/$src"; } > "$file"
  add "$dest" "$file"
}

# a file written for this build, overlay/NAME, as DEST
stub() {
  [ -f "$here/overlay/$2" ] || die "overlay/$2 is missing"
  add "$1" "$here/overlay/$2"
}

# SRC as DEST without the one line that equals LINE
drop() {
  local dest="$1" src="$2" line="$3" file
  [ "$(grep -cxF -- "$line" "$repo/$src")" = 1 ] || die "$src: expected exactly one line '$line'"
  file="$(gen "$dest")"
  grep -vxF -- "$line" "$repo/$src" > "$file"
  add "$dest" "$file"
}

# SRC as DEST in package PKG; then each FROM line (matched whole) becomes TO
repackage() {
  local dest="$1" src="$2" pkg="$3" file
  shift 3
  [ "$(grep -c '^package [a-z][a-z0-9_]*$' "$repo/$src")" = 1 ] || die "$src: expected one package clause"
  file="$(gen "$dest")"
  sed "s/^package [a-z][a-z0-9_]*\$/package $pkg/" "$repo/$src" > "$file"
  while [ $# -ge 2 ]; do
    [ "$(grep -cxF -- "$1" "$file")" = 1 ] || die "$src: expected exactly one line '$1'"
    awk -v from="$1" -v to="$2" '$0 == from { print to; next } { print }' "$file" > "$file.next"
    mv "$file.next" "$file"
    shift 2
  done
  add "$dest" "$file"
}

# DEST in package PKG importing IMPORT, holding the named struct types copied whole from SRC
types() {
  local dest="$1" src="$2" pkg="$3" import="$4" file t body
  shift 4
  file="$(gen "$dest")"
  { echo "package $pkg"; echo; echo "import \"$import\""; } > "$file"
  for t in "$@"; do
    body="$(awk -v t="type $t struct {" '$0 == t { on = 1 } on { print } on && $0 == "}" { exit }' "$repo/$src")"
    [ -n "$body" ] && [ "$(echo "$body" | tail -1)" = "}" ] || die "$src: no 'type $t struct' declaration"
    { echo; echo "$body"; } >> "$file"
  done
  add "$dest" "$file"
}

# DEST in package PKG importing IMPORT, holding LINEs that each appear once, whole, in SRC
lines() {
  local dest="$1" src="$2" pkg="$3" import="$4" file l
  shift 4
  file="$(gen "$dest")"
  { echo "package $pkg"; echo; echo "import \"$import\""; echo; } > "$file"
  for l in "$@"; do
    [ "$(grep -cxF -- "$l" "$repo/$src")" = 1 ] || die "$src: expected exactly one line '$l'"
    echo "$l" >> "$file"
  done
  add "$dest" "$file"
}

web=website/engine/web
mod=github.com/Dicklesworthstone/ntm

# Processes, FIFOs and file locks (retag, stub).
retag internal/process/detach_unix.go internal/process/detach_unix.go '!windows && !js'
retag internal/process/detach_js.go internal/process/detach_windows.go 'js'
retag internal/tmux/fifo_js.go internal/tmux/fifo_windows.go 'js'
stub internal/agentmail/registry_lock_js.go registry_lock_js.go.txt
retag internal/events/logger_lock_unix.go internal/events/logger_lock_unix.go '!windows && !js'
stub internal/events/logger_lock_js.go events_logger_lock_js.go.txt
stub internal/assignment/store_lock_js.go assignment_store_lock_js.go.txt

# SQLite's driver (drop).
drop internal/sqliteutil/dsn.go internal/sqliteutil/dsn.go '	_ "modernc.org/sqlite"'

# Shims for the demos.
stub internal/health/site_export.go health_web_js.go.txt
stub internal/tmux/site_export.go tmux_web_js.go.txt
stub internal/worksource/site_export.go worksource_web_js.go.txt
stub internal/policy/site_export.go policy_web.go.txt
# Two more, used only by ./chapters, run natively: the browser build never links these packages.
stub internal/robot/site_export.go robot_web.go.txt
stub internal/cli/site_export.go cli_web.go.txt

# Virtual packages for the demos.
repackage $web/toonweb/toon.go internal/robot/toon.go toonweb
stub $web/toonweb/export.go toonweb_export.go.txt
repackage $web/forecastweb/forecast.go internal/context/forecast.go forecastweb
repackage $web/forecastweb/predictor.go internal/context/predictor.go forecastweb
repackage $web/deadlockweb/deadlock.go internal/coordinator/deadlock.go deadlockweb \
  "	\"$mod/internal/robot\"" "	\"$mod/$web/robot\""
lines $web/deadlockweb/conflict.go internal/coordinator/conflicts.go deadlockweb "$mod/$web/robot" \
  'type Conflict = robot.CoordinatorConflict'
types $web/robot/types.go internal/robot/swarm_ops_types.go robot time \
  CoordinatorDeadlockCycle CoordinatorConflict CoordinatorConflictHolder

( IFS=,; echo "{\"Replace\":{${entries[*]}}}" ) > "$ov/overlay.json"

GOOS=js GOARCH=wasm go build -overlay "$ov/overlay.json" -trimpath -ldflags "-s -w" -o "$dist/ntm.wasm" ./wasm
cp "$(go env GOROOT)/lib/wasm/wasm_exec.js" "$dist/wasm_exec.js"
go run ./facts "$here/../src/presets.json" "$here/../src/generated/facts.json"
go run ./demos "$here/../src/generated/demos.json"
go run -overlay "$ov/overlay.json" ./theater "$here/../src/presets.json" "$here/../src/generated/demos.json" "$here/../src/generated/theater.json"
go run -overlay "$ov/overlay.json" ./chapters "$here/../src/presets.json" "$here/../src/generated/chapters.json"
echo "engine: $(wc -c < "$dist/ntm.wasm" | tr -d ' ') bytes of wasm"
