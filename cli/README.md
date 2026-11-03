# hs, the Hindsight CLI

Lessons, not memories, for AI coding agents. `hs` turns a correction or a fix into a lesson with a check. It catches repeats in pre-commit, CI and agent hooks, and it writes the lessons into every agent's rules file.

Everything except `login`, `logout`, `whoami` and `sync` runs locally with zero network, and those four run only when you type them. Transcripts and code never leave your machine. Spec: `../design/cli/cli.md`. Architecture: `../docs/ARCHITECTURE.md`.

## Build and test

```sh
cd cli
go build -o hs .        # Go 1.22+; two deps: yaml.v3, BurntSushi/toml
go test -tags hstest ./...   # unit tests + an end-to-end run on a temp git repo; without the tag it stops at once
./demo.sh               # demo: learn a lesson, catch a repeat, write CLAUDE.md, in a throwaway repo (no hooks)
```

## What works (chunk 1)

```sh
hs init [--targets claude-code,codex,cursor,cline,copilot] [--hooks ...|--no-hooks] [--yes]
hs learn --from-commit <sha> --rule "..." --check 'grep:<regex>@<glob>' | 'file-absent:<path>' | 'command:<cmd>'
hs learn --from-session [<session prefix or candidate id>] | --dismiss   # candidates found by the Stop hook
hs learn --from-session --guard '<regex>' ...          # agent hook blocks the command before it runs
hs lessons ls [--state s] [--scope s] [--by who] [--sort caught|recent|id]
hs lessons show|verify|archive --reason "..."|restore <id>
hs check [--staged | --base <ref> | --all] [--lesson id] [--ci] [--format text|json|github]
hs compile [--check] [--force] [--dry-run]
hs version | hs help <command> | hs <command> --help
hs hooks install|uninstall [claude-code codex pre-commit] [--scope ...] [--dry-run]
HINDSIGHT_API=<server>/api/v1 hs login [--no-browser | --token-stdin] | hs logout [--all-devices] | hs whoami
hs sync [pull | push] [--dry-run] [--prefer local|remote <id>] [--no-compile]
```

- **Verified or nothing.** A lesson is verified only when its check fails on the commit before the fix and passes after it. Otherwise it stays a draft (HS010), and drafts are never compiled. A guard is proven only by replaying the bad command a session recorded, so `--guard` needs `--from-session`; with `--from-commit` the guard is kept in `proposed_checks` (it never blocks) while the other checks verify.
- **Rules files.** `compile` writes a managed block into `CLAUDE.md`, `AGENTS.md`, `.cursor/rules/hindsight.mdc`, `.clinerules/hindsight.md` (or a `.clinerules` file, if you have one) and `.github/copilot-instructions.md`. Your text outside the block is never touched. A hand edit inside the block stops the write (HS020) unless you pass `--force`. Stale, expiring and conflicting lessons are flagged, and the newer side of a conflict is held back.
- **Checks.** `grep` (regex plus path globs), `file-absent`, `command` (timeout kills the whole process group). To allow a line on purpose, add `hs:allow L-123 <reason>` on that line or the line above. Exit codes: 0 clean, 1 repeat found, 2 usage, 3 not initialized.
- **Trust on first use.** A `command` check runs on your machine only after you have seen it: `hs learn` and `hs lessons verify <id>` record it in `.hindsight/state/trusted.jsonl`. A new command check that arrives with `git pull` or `hs sync` is skipped, and `hs check` prints the command and how to trust it. The rule text of a pulled lesson applies at once; only its command waits. `--ci` runs untrusted commands only from lessons committed at `HEAD` and unchanged since (a `CI=true` variable does nothing), so a lesson that `hs sync` added or changed is skipped there too until it is reviewed and committed. Trust records are keyed with your allow key, so a `trusted.jsonl` from git trusts nothing, and hs refuses to write through a symlink in `.hindsight/state/`. Trust covers the command text only, not the scripts or files it runs. Trust records from older hs versions (before keyed records) trust nothing, so run `hs lessons verify <id>` once for each command check you rely on. Guards (`block-command`) and their `instead` text are not commands hs runs, so they apply at once, like the rule.
- **Agent hooks.**
  - Claude Code: `.claude/settings.json`.
  - Codex: `~/.codex/hooks.json`. Approve the hooks once in Codex with `/hooks`.
  - PreToolUse blocks a guarded command or a forbidden file with exit 2 and a reason. An agent command that mentions `HS_ALLOW` at all is refused, and `hs check` ignores `HS_ALLOW` in an agent's shell (Claude Code's `CLAUDE_CODE_CHILD_SESSION=1`, Codex's `CODEX_THREAD_ID`), so a script the agent wrote cannot set it either. The user can allow one in a prompt.
  - Stop reads the local transcript incrementally and records correction candidates in `.hindsight/state/`, with obvious secrets (tokens, passwords, keys in URLs) replaced by `***`. It suggests one per session, once a commit that touches a file the session edited fixed it. Candidates expire after 14 days. Nothing is auto-approved and nothing is sent.
  - `hs:allow L-123 <reason>` typed by the user is a one-time grant, signed with a key in `os.UserConfigDir()/hindsight/allow.key` (`~/.config` on Linux, `~/Library/Application Support` on macOS) and taken under a file lock. A missing or damaged key allows nothing. Agent edits under `.hindsight/state/` are refused, and so are the obvious agent commands that reach it or the key (paths are cleaned, so `.hindsight//state` counts); the key's signature, not that list, is what stops a forged grant. `guards.agent_allow` is read from the committed `config.toml` only.
  - Uninstall restores a settings file byte for byte when it is unchanged since install, and deletes it if install created it. Otherwise it removes only Hindsight's entries. A backup is a copy of the whole settings file, `env` secrets included; backups are 0600 in the git-ignored `.hindsight/state/hook-backups/`.
- **Links.** A rules file, `.husky/pre-commit` or a project settings file that is a symlink is followed when it points inside the repo, and refused (HS020) when it points outside it. Lesson text is folded onto one line, so it cannot add a line to a rules file.
- **Sync** (contract: `../docs/SYNC-API.md`). Only package `cli/cloud` imports `net/http`, and only the four account commands call it; hooks, `check` and `compile` cannot reach the network (a test enforces both). `login` uses the device flow and stores the token in `os.UserConfigDir()/hindsight/credentials` (0600); `HS_TOKEN` overrides it for CI. A token is only sent to the server it was issued by, over https (plain http only to 127.0.0.1/localhost). `sync` sends verified and archived lessons, never drafts: the rule, why and fix text, checks, scope, evidence as `{commit, agent, turn}` with the commit sha only (its subject and the session id are dropped, and so is a body line that is only a commit subject, like the default `Fix:` line from `--from-commit`), and `repo` as the slug from the git origin (below). Commits in evidence and proof are sent as the sha only; a reference that is not a sha (like `HEAD~1`) is left out. The rule is sent as you approved it. Without `--rule`, it is made from the commit subject. Once a default server URL is set, `HS_TOKEN` is only sent to it or to 127.0.0.1/localhost. Until then, it goes to `HINDSIGHT_API`. A skipped lesson (a refused push, an id another repo or member has) makes `hs sync` exit non-zero; an id clash says to renumber yours and never overwrites the server's lesson. On a first sync, a server copy of the same lesson (same rule, or a shared proof or evidence commit with the same known learned_by or the same proof run) that differs from yours, or a server delete of a lesson you would push, stops with HS031; so does `hs sync push` over a server delete (409 `deleted`; keep it with `hs sync push --prefer local <id>`, drop it by deleting the file; a new lesson that only reuses the id is told to renumber). A new id is above every id this checkout's sync has seen and at or above the pull's `next_id` (when the server sends it; ids stop at L-999999), so a synced checkout does not reuse a deleted id; an `hs learn` before the first sync still can. `--prefer local <id>` keeps yours, `--prefer remote <id>` takes theirs. `hs logout` after `hs login --token-stdin` with an API key only forgets the key here: a shared key is not revoked (`--all-devices` exits 2). A key without `lessons:read` cannot pull, so a lesson the server already has is skipped with a message naming that scope. A 404 without `no_workspace` is HS005 "No Hindsight API" (check `HINDSIGHT_API`). An API key never touches personal lessons: the server's 403 `scope` is printed and that lesson is skipped. Redirects are never followed. Pulled lessons are checked against the API limits and refused when they hold control or hidden characters (zero-width, bidi, soft hyphen, tags; `hs learn` refuses them too and names the character); server text is stripped of control and hidden characters before it is printed. `--dry-run` prints every request body and sends nothing. Pull writes `.hindsight/lessons/<id>.md` after validating it, keeps a lesson you changed locally, removes one deleted on the server unless you changed it, and recompiles. A same-field edit on both sides stops with HS031 (exit 5) until `--prefer local|remote <id>`. State: `.hindsight/state/sync.json`.
- **Git.** Every git process goes through one runner (`gitx.go`): a fixed git binary (never `PATH`, never the macOS `/usr/bin/git` shim), an environment built from nothing, and config overrides that turn off filter drivers, hooks, external diff and textconv, fsmonitor, pagers, credential helpers and fetches. The home it gives git is the one in the user record, not `$HOME`. Only the options the code uses are allowed. Each call has 10 s (the batch reader 60 s), and an `hs hook` run gives all its git calls 2 s together. No usable git is HS009. Test builds take `HS_TEST_HOME` as that home.
- **Errors** follow the spec: `✗ message`, cause, `› fix`, and a code (HS001 to HS099). A crash writes a report and exits 10. Ctrl-C exits 130 and leaves no half-written file.

## Not built yet

These print `HS001 not built yet` and exit 2: `review`, `sync status`, `status`, `doctor`, `config`, `upgrade`, `learn --from-pr`, `check --fix`, sarif/junit output, `hooks install ci`, `hooks test`, `--statusline`, `lessons edit/export/import`, `lessons ls --repo/--all`, `init --link`.

Also not built: a guard index and an internal hook deadline (hooks parse the lessons on every call), a baseline for violations already at `HEAD` (such a lesson is verified but held back from rules files, and `hs check --all` reports the violations until they are fixed), the `[e]dit` choice in the save prompt, `hooks.quiet`, `hooks.digest_budget`, `hooks.notify`, the pause after three ignored suggestions, and the HS021/HS040 warning codes. `--offline` makes the four network commands refuse. Sync does not send hit counts (`POST /events`), does not delete on the server a lesson you deleted locally, and does not renumber on `id_taken` (it warns). There is no default server URL until the production URL is settled: set `HINDSIGHT_API`.

## Known shortcuts

Each one is marked in the code as `shortcut: <limit>, <when to upgrade>`.

- lefthook and the pre-commit framework get a printed snippet. `.husky/pre-commit` and plain `.git/hooks` are written directly.
- The correction classifier is English only and uses keywords.
- Guard matching splits shell lines on operators without parsing quotes. Heredoc bodies are dropped first, unless they feed a shell or interpreter.
- Command timeouts are macOS and Linux only.
- `init` imports existing rules from bullet lines only.
- `.hindsight/state/hooks.jsonl` is never rotated.
- The sync token is a 0600 file, not the OS keychain. Upgrade with the keychain.
- Pulled personal-scope lessons are written to `~/.config/hindsight/personal/<workspace>/` (or `$XDG_CONFIG_HOME`), never inside a repo, but they are not compiled into your agents' rules yet. A personal lesson you learn here still lives in `.hindsight/lessons/` and is compiled into the committed rules files. Upgrade: compile personal lessons from that folder into a git-ignored local rules file.
- An agent running as your OS user can read the sync token with its Read tool, like the allow key. PreToolUse refuses the obvious shell spellings (`.../hindsight/credentials`); the Read tool is not hooked. A stolen token can push lessons to your team, which is why a pulled `command:` check never runs before you trust it here.
- Sync sends the repo slug from the `origin` remote, lowercased: `owner/name` for github.com, `host/owner/name` for any other host (`gitlab.com/acme/api`). `www.github.com` and `ssh.github.com` count as github.com. An SSH host alias (`git@github-work:acme/web.git`) is resolved with `ssh -G`, which reads `~/.ssh/config` and does not connect (2 s cap, plus 0.5 s for a child still holding its output; a `Match exec` line there still runs). A repo whose origin is a local path, a private host (an IP, localhost, `.local`, `.lan`, `.localdomain`, `.ts.net`, `.fritz.box`...), a GitLab subgroup path (`host/group/sub/name`, refused rather than shortened), or missing cannot sync. Upgrade: subgroups once the server takes more than three segments.
- An agent running as your OS user could still read the allow key by indirect means. An OS keychain is the upgrade.
- Clean filters are off for every git call, so LFS and git-crypt files read as modified, and `hs learn` replays check them out as stored (LFS pointers, encrypted bytes).
- git does not get a custom `XDG_CONFIG_HOME` or `GIT_CEILING_DIRECTORIES`, a repo used only through `GIT_DIR` and `GIT_WORK_TREE` is not supported, and a revision with a space (`main@{1 week ago}`) is refused.
- Each agent hook now starts git through the checked binary, about 6 ms more per hook.
- `git ls-files -s` output over 64 MB stops `hs check --staged` (a huge index); accepted until whole-command budgets land (piece 1e).
- git is looked for only at fixed paths, so NixOS and MacPorts (`/opt/local/bin/git`) git are not found: commands stop with HS009, and an agent hook checks nothing and says so in one line.
- `hs learn` and `hs lessons verify` refuse to replay a commit (HS002) in a repo whose own git config has an `includeIf` section, until the replay stops using `git worktree add` (piece 1c).
