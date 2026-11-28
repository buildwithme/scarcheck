# Hindsight

Lesson memory that carries across sessions for AI coding agents.

## Addresses

- Dev build (latest `dev`, noindex): https://dev.scarline-dev.pages.dev. Deploy it after each push to `dev` with `cd web && npm run deploy:dev`. It is the static site only: the waitlist and Hindsight Cloud (`/api/*`) need their server, so run them locally with `npm run preview`.
- Production: none yet. It waits on the product name and domain (HIND-3).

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

To undo: run `hs hooks uninstall`, delete `.hindsight/`, and delete the `hindsight:start` to `hindsight:end` block in your rules files. `hs hooks uninstall` removes Hindsight's hooks from every place it uses, also the user-wide Claude Code and Codex settings, so other repos stop being checked too. To remove the CLI after that, delete `~/.local/bin/hs`, `~/Library/Application Support/hindsight/` (your sign-in and allow key), `~/.config/hindsight/` (personal lessons from `hs sync`) and `~/Library/Caches/hindsight/` (crash reports).

### 4. Run the dashboard locally

```sh
cd web
[ -f .dev.vars ] || cp .dev.vars.example .dev.vars
[ -f .env ] || cp .env.example .env
npm ci
npm run build && CI=1 npm run db:migrate:local
npm run preview                                # http://127.0.0.1:8788, Ctrl-C stops
```

In a second terminal, from this folder, add sample lessons:

```sh
(cd web && node scripts/seed-local.mjs dev@example.com)
```

Open http://127.0.0.1:8788/signin/ and click **Sign in (dev)**. To start again with an empty database, stop preview, then from `web/` run `rm -rf .wrangler/state/v3/d1 && CI=1 npm run db:migrate:local`, start preview again and add the sample lessons again.

### 5. Connect the CLI to the local dashboard

Do this in your own terminal. `hs login` refuses to run inside an AI agent's shell.

Use a throwaway repo, and sign in with your own email, not `dev@example.com`. The sample workspace's team lessons would otherwise come down into the repo and into its rules files. In the dashboard, sign out, then change the email in **Sign in (dev)** to something like `you@example.test`.

```sh
mkdir /tmp/hs-try && cd /tmp/hs-try && git init
git remote add origin git@github.com:you/hs-try.git   # sync needs a hosted origin; nothing is pushed
hs init --no-hooks --yes
HINDSIGHT_API=http://127.0.0.1:8788/api/v1 hs login
hs sync
```

`hs login` shows a code and opens the browser. Approve the code, then run `hs sync`. To see a lesson arrive, learn one first as in step 3 (make a commit, fix it in a second commit, then `hs learn --from-commit HEAD ...`). Your verified lessons show up under Lessons, and other members' lessons come down to the repo. `hs logout` signs out.

### 6. Run every test

The browser tests need Playwright's Chromium once: `(cd web && npx playwright install chromium)`.

```sh
(cd cli && ! gofmt -l . | grep . && go vet ./... && go vet -tags hstest ./... && go test -tags hstest -timeout 30m ./...)   # a listed file needs gofmt -w
(cd web && npm test && npm run build && npm run e2e)
python3 design/tools/check.py && node design/tools/contrast.mjs
```
