# hs, the Hindsight CLI

Lessons, not memories, for AI coding agents. `hs` turns a correction or a fix into a lesson with a check. It catches repeats in pre-commit, CI and agent hooks, and it writes the lessons into every agent's rules file.

Everything here runs locally with zero network. Transcripts and code never leave your machine. Spec: `../design/cli/cli.md`. Architecture: `../docs/ARCHITECTURE.md`.

## Build and test

```sh
cd cli
go build -o hs .        # Go 1.22+; two deps: yaml.v3, BurntSushi/toml
go test ./...           # unit tests + an end-to-end run on a temp git repo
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
```

- **Verified or nothing.** A lesson is verified only when its check fails on the commit before the fix and passes after it. Otherwise it stays a draft (HS010), and drafts are never compiled. A guard is proven only by replaying the bad command a session recorded, so `--guard` needs `--from-session`; with `--from-commit` the guard is kept in `proposed_checks` (it never blocks) while the other checks verify.
- **Rules files.** `compile` writes a managed block into `CLAUDE.md`, `AGENTS.md`, `.cursor/rules/hindsight.mdc`, `.clinerules/hindsight.md` (or a `.clinerules` file, if you have one) and `.github/copilot-instructions.md`. Your text outside the block is never touched. A hand edit inside the block stops the write (HS020) unless you pass `--force`. Stale, expiring and conflicting lessons are flagged, and the newer side of a conflict is held back.
- **Checks.** `grep` (regex plus path globs), `file-absent`, `command` (timeout kills the whole process group). To allow a line on purpose, add `hs:allow L-123 <reason>` on that line or the line above. Exit codes: 0 clean, 1 repeat found, 2 usage, 3 not initialized.
- **Trust on first use.** A `command` check runs on your machine only after you have seen it: `hs learn` and `hs lessons verify <id>` record it in `.hindsight/state/trusted.jsonl`. A new command check that arrives with `git pull` is skipped, and `hs check` prints the command and how to trust it. Only the `--ci` flag runs them untrusted (a `CI=true` variable does not). Trust covers the command text only, not the scripts or files it runs.
- **Agent hooks.**
  - Claude Code: `.claude/settings.json`.
  - Codex: `~/.codex/hooks.json`. Approve the hooks once in Codex with `/hooks`.
  - PreToolUse blocks a guarded command or a forbidden file with exit 2 and a reason. An agent command that mentions `HS_ALLOW` at all is refused, and `hs check` ignores `HS_ALLOW` in an agent's shell (Claude Code's `CLAUDE_CODE_CHILD_SESSION=1`, Codex's `CODEX_THREAD_ID`), so a script the agent wrote cannot set it either. The user can allow one in a prompt.
  - Stop reads the local transcript incrementally and records correction candidates in `.hindsight/state/`, with obvious secrets (tokens, passwords, keys in URLs) replaced by `***`. It suggests one per session, once a commit that touches a file the session edited fixed it. Candidates expire after 14 days. Nothing is auto-approved and nothing is sent.
  - `hs:allow L-123 <reason>` typed by the user is a one-time grant, signed with a key in `os.UserConfigDir()/hindsight/allow.key` (`~/.config` on Linux, `~/Library/Application Support` on macOS) and taken under a file lock. A missing or damaged key allows nothing. Agent edits under `.hindsight/state/` are refused, and so are the obvious agent commands that reach it or the key (paths are cleaned, so `.hindsight//state` counts); the key's signature, not that list, is what stops a forged grant. `guards.agent_allow` is read from the committed `config.toml` only.
  - Uninstall restores a settings file byte for byte when it is unchanged since install, and deletes it if install created it. Otherwise it removes only Hindsight's entries. A backup is a copy of the whole settings file, `env` secrets included; backups are 0600 in the git-ignored `.hindsight/state/hook-backups/`.
- **Links.** A rules file, `.husky/pre-commit` or a project settings file that is a symlink is followed when it points inside the repo, and refused (HS020) when it points outside it. Lesson text is folded onto one line, so it cannot add a line to a rules file.
- **Errors** follow the spec: `✗ message`, cause, `› fix`, and a code (HS001 to HS099). A crash writes a report and exits 10. Ctrl-C exits 130 and leaves no half-written file.

## Not built yet

These print `HS001 not built yet` and exit 2: `review`, `sync`, `login`/`logout`/`whoami`, `status`, `doctor`, `config`, `upgrade`, `learn --from-pr`, `check --fix`, sarif/junit output, `hooks install ci`, `hooks test`, `--statusline`, `lessons edit/export/import`, `lessons ls --repo/--all`, `init --link`.

Also not built: a guard index and an internal hook deadline (hooks parse the lessons on every call), a baseline for violations already at `HEAD` (such a lesson is verified but held back from rules files, and `hs check --all` reports the violations until they are fixed), the `[e]dit` choice in the save prompt, `hooks.quiet`, `hooks.digest_budget`, `hooks.notify`, the pause after three ignored suggestions, and the HS021/HS040 warning codes. `--offline` is accepted and does nothing: nothing here uses the network.

## Known shortcuts

Each one is marked in the code as `shortcut: <limit>, <when to upgrade>`.

- lefthook and the pre-commit framework get a printed snippet. `.husky/pre-commit` and plain `.git/hooks` are written directly.
- The correction classifier is English only and uses keywords.
- Guard matching splits shell lines on operators without parsing quotes. Heredoc bodies are dropped first, unless they feed a shell or interpreter.
- Command timeouts are macOS and Linux only.
- `init` imports existing rules from bullet lines only.
- `.hindsight/state/hooks.jsonl` is never rotated.
- An agent running as your OS user could still read the allow key by indirect means. An OS keychain is the upgrade.
