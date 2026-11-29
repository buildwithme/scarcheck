# Hindsight

Lesson memory that carries across sessions for AI coding agents.

## Addresses

- Website: https://buildwithme.github.io/scarline/ (GitHub Pages). `.github/workflows/pages.yml` builds `web/` and deploys it on every push to `main`.

## Try it on your Mac

You need git, Go 1.25 or later and Node 22.12 or later. Details: [cli/README.md](cli/README.md) and [web/README.md](web/README.md).

Run each block from this folder (the Hindsight repo root) unless it says otherwise.

### 1. Install the CLI

```sh
(cd cli && go build -o ~/.local/bin/hs .)   # ~/.local/bin must be on your PATH; run again to update
hs version
```

### 2. See the whole loop in a throwaway repo

```sh
cli/demo.sh
```

It turns a fix commit into a lesson, blocks the same mistake in a new commit, and writes the lesson into `CLAUDE.md`. It installs no hooks and deletes its repo at the end.

### 3. Use it in a real repo

Start with a test repo or a branch.

```sh
cd <your repo>
hs init                         # creates .hindsight/, installs hooks for the agents it finds and pre-commit
hs learn --from-commit <fix sha> --rule "Use X, not Y." --check 'grep:<regex>@<glob>'
hs compile                      # writes verified lessons into CLAUDE.md, AGENTS.md and the others
hs check --staged               # what the pre-commit hook runs
```

`hs init` puts Codex hooks into `~/.codex/hooks.json`, which applies to every repo. It does this when the repo has `AGENTS.md` or `.codex/`, when `~/.codex` exists, or when it finds no agent at all. To install only this repo's Claude Code and pre-commit hooks, use `hs init --hooks claude-code,pre-commit`. If you set git's `core.hooksPath` globally, the pre-commit hook goes into that folder.

To undo: run `hs hooks uninstall`, delete `.hindsight/`, and delete the `hindsight:start` to `hindsight:end` block in your rules files. `hs hooks uninstall` removes Hindsight's hooks from every place it uses, also the user-wide Claude Code and Codex settings, so other repos stop being checked too. To remove the CLI after that, delete `~/.local/bin/hs`, `~/Library/Application Support/hindsight/` (your allow key), `~/.config/hindsight/` (personal lessons) and `~/Library/Caches/hindsight/` (crash reports).

### 4. Run the website locally

```sh
cd web
npm ci
npm run dev                                    # http://localhost:4321/scarline/, Ctrl-C stops
```

### 5. Run every test

```sh
(cd cli && ! gofmt -l . | grep . && go vet ./... && go vet -tags hstest ./... && go test -tags hstest -timeout 30m ./...)   # a listed file needs gofmt -w
(cd web && npm test && npm run build && npm run check:links)
python3 design/tools/check.py && node design/tools/contrast.mjs
```
