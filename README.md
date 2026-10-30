# Hindsight

Lesson memory that carries across sessions for AI coding agents.

## Try it on your Mac

You need git, Go 1.22 or later and Node 22.12 or later. Details: [cli/README.md](cli/README.md) and [web/README.md](web/README.md).

### 1. Install the CLI

```sh
cd cli
go build -o ~/.local/bin/hs .   # ~/.local/bin must be on your PATH; run again to update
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
hs learn --from-commit <fix sha> --rule "Use X, not Y" --check 'grep:<regex>@<glob>'
hs compile                      # writes verified lessons into CLAUDE.md, AGENTS.md and the others
hs check --staged               # what the pre-commit hook runs
```

If it finds Codex, the Codex hooks go into `~/.codex/hooks.json`, so they apply to every repo. To keep everything inside one repo, use `hs init --hooks claude-code,pre-commit`.

To undo: run `hs hooks uninstall`, delete `.hindsight/`, and delete the `hindsight:start` to `hindsight:end` block in your rules files. To remove the CLI, delete `~/.local/bin/hs` after that.

### 4. Run the dashboard locally

```sh
cd web
cp .dev.vars.example .dev.vars && cp .env.example .env
npm ci
npm run build && npm run db:migrate:local
npm run preview                                # http://127.0.0.1:8788, Ctrl-C stops
node scripts/seed-local.mjs dev@example.com    # in a second terminal: sample lessons
```

Open http://127.0.0.1:8788/signin/ and click **Sign in (dev)**. To start again with an empty database: `rm -rf .wrangler/state/v3/d1`.

### 5. Connect the CLI to the local dashboard

Do this in your own terminal. `hs login` refuses to run inside an AI agent's shell.

```sh
cd <your repo>                  # its origin must be a hosted repo, like github.com/owner/name
HINDSIGHT_API=http://127.0.0.1:8788/api/v1 hs login
hs sync
```

`hs login` shows a code and opens the browser. Sign in (dev), approve the code, then run `hs sync`. Your verified lessons show up under Lessons, and the team's lessons come down to your repo. `hs logout` signs out.

### 6. Run every test

```sh
(cd cli && go vet ./... && go test ./...)
(cd web && npm test && npm run build && npm run e2e)
python3 design/tools/check.py && node design/tools/contrast.mjs
```
