# ntm-tool.com

The site for NTM. One page in nine chapters (spawn, watch, send, assign, protect, recover, automate, ensembles, why tmux), each with figures you can operate, plus a page per chapter that opens the same document at that chapter with its own share card.

Nothing on the page about NTM is typed in by hand. When the site builds it reads `VERSION`, `go.mod`, `docs/openapi.json`, `CHANGELOG.md` and git from the repository, and calls NTM's own Go packages for the robot command list, the harness table, the default safety policy, the pane-state parser and the reasoning-mode catalog. Two figures go further and run NTM's code in the visitor's browser: `internal/policy` and `internal/agent`, compiled to WebAssembly. Every figure carries a tag saying which of these it is, and links to the files it comes from.

## Build and preview

Run these in `website/` with Go, Bun and Google Chrome installed.

```sh
bun install --frozen-lockfile
bun run engine     # engine/build.sh: the WebAssembly module and src/generated/facts.json
bun run build      # static pages in out/, then src/check.ts checks links and ids
bun run serve      # http://localhost:4321 (PORT=… to change it)
```

`bun run engine` must run again after a change to NTM's Go code, to `src/presets.json` (the example commands, pane captures and robot envelopes the figures use), or to `engine/`.

## The engine

`engine/` is a separate Go module (`github.com/Dicklesworthstone/ntm/website/engine`) that builds against the repository it sits in, so `go build ./...`, the tests and the guards at the root never see it.

- `engine/facts` runs natively and writes `src/generated/facts.json`.
- `engine/wasm` is compiled with `GOOS=js GOARCH=wasm`. A few files in packages the policy imports touch processes, FIFOs or file locks, which a browser lacks. `engine/build.sh` passes `go build -overlay`, which gives the js target the repository's own non-unix fallbacks for two of them (only their `//go:build` lines change) and one stub for the third (`engine/overlay/`). No file in NTM's source tree is edited, and the figures never call those functions.

## Layout

| Path | Holds |
| --- | --- |
| `src/data.ts` | Every number and registry, read from the repository and `facts.json` |
| `src/home.ts`, `src/chapters/` | The page, rendered to HTML |
| `src/figures/` | One module per figure, each with a default `mount(root)`; files starting with `_` are shared |
| `src/client/home.ts` | Mounts each figure as it nears the screen |
| `src/styles/`, `static/` | Styles, the header script, the icon |
| `src/stills.ts` | Share cards in `media/share/`, photographed in Chrome (`bun run stills`, with a preview running) |

## Publish

`bun run deploy` rebuilds the engine and the site and publishes `out/` to the Cloudflare Worker in `wrangler.jsonc`, which serves ntm-tool.com and redirects www to it. Redeploy after each NTM release so the version and counts match the tag; the release preflight (`release_artifacts.toml`) checks that the site still takes its version from `VERSION`.
