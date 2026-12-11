# Scarcheck CLI

Design spec for `scarcheck`, alias `scar`. Version 1, 2026-10-25.

Every output below is exact: spacing, symbols and wording are what the CLI prints. Colors follow the grammar in [Output grammar](#3-output-grammar); the code blocks here are the plain-text form (what you get with `NO_COLOR=1`). Fictional data follows `design/CONVENTIONS.md`.

## Contents

1. [Principles](#1-principles)
2. [Install, files and state](#2-install-files-and-state)
3. [Output grammar](#3-output-grammar)
4. [Exit codes](#4-exit-codes)
5. [Global flags and environment](#5-global-flags-and-environment)
6. [Commands](#6-commands): [init](#scar-init), [learn](#scar-learn), [check](#scar-check), [compile](#scar-compile), [lessons](#scar-lessons), [review](#scar-review), [hooks](#scar-hooks), [doctor](#scar-doctor), [status](#scar-status), [config](#scar-config), [small commands](#small-commands)
7. [Agent hooks: Claude Code and Codex](#7-agent-hooks-claude-code-and-codex)
8. [Pre-commit and CI](#8-pre-commit-and-ci)
9. [Plain output: NO_COLOR, ASCII, JSON](#9-plain-output-no_color-ascii-json)
10. [Error catalogue](#10-error-catalogue)
11. [Copy style](#11-copy-style)
12. [Open questions](#12-open-questions)

## 1. Principles

Each principle has a number we can test.

1. **Fast.** `scar check --staged` finishes in under 300 ms (p95) with 50 lessons on a staged change of up to 20 files. Agent hooks finish in under 50 ms (p95). Cold start of the binary is under 15 ms. How: one static binary; hooks parse the lesson files on each call (a guard index in `.scarcheck/cache/` is not built yet: add it when parsing shows up in the hook p95); checks read staged blobs straight from the git index; `grep`, `file-absent` and `ast-grep` run in-process and in parallel; only lessons whose triggers match the changed paths run at all.
2. **Quiet by default.** Success is one line, or nothing with `-q`. Detail lives behind `-v`. A hint (`›`) appears only when there is a next step, at most two per output. An agent session gets at most one lesson suggestion.
3. **Color only with meaning.** Color marks state (pass, fail, warn, draft, conflict) and nothing else. Every colored state also has a symbol and a word, so the output reads the same in `NO_COLOR`, in a screen reader and on paper.
4. **Works offline.** Everything works without a network: learn, verify, check, compile, review, hooks. Only `--from-pr` (not built) would read a pull request. Hooks never touch the network.
5. **Scriptable.** `--json` on every command, one document on stdout with a stable schema (`scarcheck/v1`). Exit codes are stable and documented. Results go to stdout; progress, hints, warnings and errors go to stderr. Nothing prompts when stdin is not a TTY or with `--no-input`; a needed answer becomes exit 2 naming the flag to pass.
6. **CI-aware.** `CI=true` or a known CI variable (`GITHUB_ACTIONS`, `GITLAB_CI`, `BUILDKITE`, `CIRCLECI`, `JENKINS_URL`, `TF_BUILD`) turns on `--no-input`, turns off spinners, and makes skipped checks count as failures.
7. **Never uploads anything.** Lessons, session transcripts and repository files stay on your machine. There is no account, no server and no telemetry. Lessons travel only the way you choose: in git, when the repo commits `.scarcheck/`.
8. **Safe writes.** Rules files change only inside the block Scarcheck owns. Writes are atomic (temp file, then rename). Existing hooks are kept and chained, never replaced. Verification reads straight from the object database, or runs a `command` check in a temporary folder scar fills with the commit's files itself; never in your working tree.
9. **Fail open in agents, fail closed in CI.** An internal error in an agent hook allows the tool call and logs it (`guards.fail = "closed"` flips this). In CI, a check that cannot run fails the job.
10. **Reversible.** Lessons are archived, never deleted. Review decisions can be undone. `scar hooks uninstall` restores a settings file byte for byte when it has not changed since install (and deletes it if install created it); otherwise it removes only Scarcheck's entries and keeps your edits.

## 2. Install, files and state

```sh
curl -fsSL scarcheck.dev/install | sh     # ~/.local/bin/scar, verifies SHA-256 and signature
brew install scarcheck
npm i -g scarcheck-cli                     # ships the same native binary
```

The binary is `scarcheck`; `scar` is a symlink installed next to it. Both names behave the same. Shell completions: `scar completion zsh|bash|fish|powershell`.

| Path | What | In git |
|---|---|---|
| `.scarcheck/config.toml` | Repo settings | yes (no after `scar init --local`) |
| `.scarcheck/lessons/L-NNN.md` | One lesson per file, YAML front matter + Markdown body. At most 1000 files and 8 MB in all, archived lessons included; each file is at most 256 KB | yes (no after `scar init --local`) |
| `.scarcheck/.gitignore` | Ignores `state/`, `cache/`, `config.local.toml`. After `scar init --local` it holds `*`: git ignores all of `.scarcheck/`, this file too | yes (no after `scar init --local`) |
| `.scarcheck/config.local.toml` | Your overrides for this repo | no |
| `.scarcheck/state/` | Lesson candidates, hit and block events, the catch totals of events that were dropped (`caught.json`), one-time allowances, files each session edited, trusted command checks, hook-file backups. Session files are in `state/sessions/` for the main checkout, and in `state/sessions/<w>/` for a linked worktree that borrows this home, where `<w>` is the first 12 hex characters of sha256 of the worktree's id (the last part of its git folder, `<common dir>/worktrees/<id>`). `hooks.jsonl` and `events.jsonl` rotate at 4 MB and keep one older file each (`.1`); see [section 7](#7-agent-hooks-claude-code-and-codex). Files are `0600`; `state/.gitignore` ignores everything even without `.scarcheck/.gitignore` | no |
| `.scarcheck/cache/` | Reserved for a guard index (not built yet) | no |
| `~/.config/scarcheck/allow.key` (`~/Library/Application Support/scarcheck/allow.key` on macOS) | Per-user key that signs `scar:allow` grants, so a line an agent appends to `state/` is not a grant | n/a |
| `~/.config/scarcheck/sessions/<session>.jsonl` (`~/Library/Application Support/scarcheck/sessions/` on macOS) | The session record: one line when a session first edits a file in a work tree, and one per block, each signed with the allow key; a line without a valid signature is ignored. Session start removes records older than 14 days. Agents cannot write the folder | n/a |
| `~/.config/scarcheck/hook-backups/<16 hex>.json` (`~/Library/Application Support/scarcheck/hook-backups/` on macOS) | The backup of a workspace root's `.claude/settings.local.json`, which has no `.scarcheck/state` of its own | n/a |
| `~/.config/scarcheck/config.toml` (`~/Library/Application Support/scarcheck/config.toml` on macOS) | User settings | n/a |
| `~/.cache/scarcheck/` (`~/Library/Caches/scarcheck/` on macOS) | Crash reports | n/a |

**Home folders.** Every path under your home folder is built from the home folder in the user record, with fixed parts. `$HOME`, `XDG_CONFIG_HOME` and `XDG_CACHE_HOME` are not read: a repo's agent settings can set them for every hook. The config folder (the allow key) is `~/Library/Application Support/scarcheck` on macOS and `~/.config/scarcheck` elsewhere. The cache folder is `~/Library/Caches/scarcheck` on macOS and `~/.cache/scarcheck` elsewhere. User-scope agent settings are `~/.claude/settings.json` and `~/.codex/hooks.json`. These files follow links, as they are your own folders. A folder scar makes there is 0700; a crash report is 0600. When the user record has no home folder, no home file is read or written: no allow key is made (so nothing is signed or allowed: a prompt with `scar:allow L-1 <reason>` gets "Scarcheck: could not record scar:allow L-1 (the home folder is not known, so there is no allow key), so nothing was allowed."), no crash report is written, and a user-scope settings install stops with SC041 "~/.claude/settings.json cannot be read, so it was not changed: the home folder is not known".

**The repo of a path, and its home.** Every command and hook starts from a path: a file an agent edits, the hook's `cwd`, or `-C` or the working folder of a typed command. Scarcheck walks up from the deepest part of the path that exists, with no git process, to the first folder whose `.git` git counts as a repo: a folder, or a file whose `gitdir:` line names a folder, that holds `HEAD`, with `objects` and `refs` in it or in the folder its `commondir` names. That folder is the path's repo. A nested repo, a submodule and a linked worktree are each their own repo, so an outer repo's lessons do not judge their files. Any other `.git` (an empty file, garbage, a link to nothing) does not end the walk, so `touch src/.git` changes nothing. The walk also ends at another file system, at a folder it cannot read, and at a folder that holds `HEAD`, `objects` and `refs`. Then the repo's home, the folder whose `.scarcheck/` gives the lessons and the config:

| Home | When | Lessons and config |
|---|---|---|
| Borrowed | The repo is a linked worktree whose common dir is the `.git` folder of a main checkout that holds `.scarcheck/config.toml`, and the repo is not bare | The main checkout's, found through the git common dir, whatever the worktree holds. A typed command in a worktree that has its own `.scarcheck` warns once: `! <worktree>/.scarcheck is not used: this worktree uses <main>/.scarcheck`. The main checkout and its `.scarcheck` must be yours, and its `.git` the same folder as the worktree's common dir; otherwise SC002 "Scarcheck does not read this repo: <main>/.git is not the common dir of <worktree>" |
| Own | The repo holds `.scarcheck/config.toml` | Its own. A worktree's own `.scarcheck/` counts only when its main checkout has none |
| Outer | Neither, and the walk above the repo reaches a set-up repo | The outer repo's, only for a path the outer index tracks (one `git ls-files` there, nothing runs in the inner repo), so a repo an agent makes inside a set-up repo (`git init src`) does not take the outer repo's files out of its lessons. Any other path has no home |
| None | Otherwise | Not set up: no git process starts, and a typed command gives SC003 |

Worktrees of a bare repo, of a `--separate-git-dir` checkout and of a submodule borrow nothing. Lesson files, `state/` and every `.scarcheck/...` path scar prints are under the home; checked files and their git calls use the repo itself, so a lesson's `paths: [env/**]` matches `env/x.yaml` in a worktree at `.claude/worktrees/wt` too.

**Workspaces.** A workspace is a folder that holds several independent git repos and their worktrees. It may be a git repo that is not set up, or a plain folder. At a workspace root (a folder with no home where the scan below finds a set-up repo):

- `scar check` checks each set-up repo below ([scar check](#scar-check)), `scar learn --from-commit <sha>` finds the repo that holds the commit ([scar learn](#scar-learn)), and `scar hooks install claude-code --scope local` installs the root's own local hooks ([scar hooks](#scar-hooks)).
- Every other command keeps its error, SC003 (SC002 in a plain folder) and its exit code, and its Fix lists up to 5 set-up repos below, one `scar -C <repo> <the command line>` each (as typed, without a typed `-C`, every argument quoted), then "and N more". A repo path that would print escaped gets "cd to <repo> and run the command there" instead. Under `--staged` no scan runs and the Fix stays "scar init, or -C <dir> to a repo that is set up".
- Agent hooks judge each edited file by its own repo's lessons, wherever the session started ([section 7](#7-agent-hooks-claude-code-and-codex)).

**The scan** for the set-up repos below a folder: breadth first, at most 3 levels down, entries in byte order, at most 2000 folders opened, no git process. Links, files, FIFOs, folders on another file system and folders named like `.git`, `.scarcheck` or `node_modules` are skipped. A folder that is a repo is recorded and not entered, so a repo nested in a repo, and the worktrees under a repo's `.claude/worktrees`, are not found from above; run the command in them. A linked worktree the scan finds counts, with its main checkout's home. A folder swapped after the scan is SC002 "Scarcheck does not read this repo: <repo> changed after Scarcheck found it". A typed command has no time limit (Ctrl-C stops it, exit 130) and warns when it stops at 2000 folders: `! Stopped looking for repos after 2000 folders; run it in a smaller folder`. The session-start hook stops after 30 ms, says nothing when it stops, and never scans from your home folder or a folder above it.

**Local-only repos.** `scar init --local` sets up a repo whose team never sees a Scarcheck file: `.scarcheck/.gitignore` holds `*`, the Claude Code hooks go in `.claude/settings.local.json`, and the pre-commit hook only into a hooks folder git does not track ([scar init](#scar-init)). A repo that lists `.scarcheck/` in `.git/info/exclude` is local only too. Inside a workspace, a local-only repo compiles its lessons into the workspace's `CLAUDE.md` and `AGENTS.md`, never into its own ([scar compile](#scar-compile)).

**Accepted limits of workspaces.**

- Shell commands are judged by the `cwd`'s repo only: scar does not follow `cd <dir>` or `git -C <dir>` in a command.
- A session whose `cwd` has no home gets no lesson suggestion at stop and no correction match. `scar learn --from-commit` at the root works.
- A session started in a nested repo that is not set up runs that repo's hooks only (none), so its edits in set-up sibling repos get no check at edit time; their pre-commit hook still checks them.
- A file tool can name a set-up repo anywhere on the machine: scar judges the path by that repo's lessons and runs its checked git, and that repo's state records the block.
- At most 3 levels and 2000 folders per scan; at most 8 work trees judged and 8 homes of the session record opened per hook call.
- At a `cwd` with no home, a shell word that only expands later (a variable, a glob) to a home's `.scarcheck/state` is not refused.
- An agent's shell can delete or change lesson files and `config.toml`, which silences checks: file tools are refused only for the config files and `state/`. In a global hooks folder, moving `.scarcheck/` aside makes `--skip-unset` pass the commit. The agent can as easily edit `.git/hooks/pre-commit`. A guard rail, not a wall.
- An agent that commits `agent_allow = true` in `.scarcheck/config.toml` on its own branch in a main checkout turns it on for its own session; review sees it only at merge. Borrowed and untracked configs never turn it on.
- A process the agent detaches from itself (a `launchd` job, `open -a Terminal`) has no agent parent and can hold a terminal, so the trust question of `scar learn` does not see it.
- A repo an agent makes inside a set-up repo keeps the outer lessons at edit time only for the files the outer index tracks. A new file there is not judged at edit time: it reaches the outer repo only through a commit, which the outer pre-commit check judges. A commit made in the inner repo runs only its own hooks.
- A folder that holds `HEAD`, `objects` and `refs` ends the walk, as the repo finder's does, so an agent that makes them in `src` takes the files below out of every repo's lessons. It could as easily delete a lesson file from its shell.
- git overwrites ignored files on `checkout` and `switch`: a branch that tracks `.scarcheck/` replaces a local-only repo's lessons. Keep such repos' branches free of `.scarcheck/`.
- A `scar` older than this build on `PATH` does not know `--skip-unset`: the script in a global hooks folder then exits 2 and blocks commits until `scar` is upgraded.
- The workspace is the nearest outer git work tree, whatever it is: a local-only repo directly under `~/dev` compiles into `~/dev/CLAUDE.md`, which may be pushed. `scar compile` prints the full path of every workspace file it writes; `compile.targets = []` turns it off.
- A cloned repo whose committed `.gitignore` lists `.scarcheck/` counts as local only after a plain `scar init`, so its lessons compile into the workspace's rules files. The text is your own lessons, and `scar compile` prints the full path of every workspace file it writes.
- A `scar` older than this build reads a workspace file with several blocks as hand-edited.
- A session that edits only through the shell gets, as its fix commit, the first commit by the same git user after the correction. In a checkout several sessions share, that can be another session's commit. The replay still decides whether the lesson is verified.
- `--finding` and `--verified-by` are what you typed: scar checks their form, not their truth. The proof is the replay.

Lesson ids are the next free number in the repo. If two branches create the same id, git shows the clash when they merge: rename the newer file and its id. Planned: `scar doctor` renumbers the newer lesson for you, keeping the old id in `aliases:` so references still resolve.

A lesson file, as written by `scar learn`:

```yaml
---
id: L-142
rule: Use pnpm. Never npm or yarn in this repo.
scope: repo
trigger: ["package.json", "tool:Bash"]
status: verified
evidence:
  - commit: a41f9e2
  - correction: claude-code session 7f3c, turn 12
checks:
  - file-absent: [package-lock.json, yarn.lock]
  - block-command: "^(npm (i|install)|yarn add)\\b"
    instead: "pnpm add {args}"
proof:
  before: { commit: 7c01d55, result: fail }   # a41f9e2^
  after: { commit: a41f9e2, result: pass }
  verified_at: 2026-10-21T09:14:03Z
learned_by: alex@acme.dev
review_after: 2027-01-23
---
The repo is a pnpm workspace. npm writes a lockfile
pnpm ignores, so CI installs different versions.
Fix: pnpm add <pkg> --filter <app>
```

## 3. Output grammar

### Streams

- **stdout** carries the result: tables, findings, JSON. Pipe it.
- **stderr** carries progress, spinners, hints, warnings and errors. `scar lessons export > lessons.json` stays clean.
- Width: wrap to the terminal, between 60 and 100 columns. Tables truncate their last column with `…`. When stdout is not a TTY nothing is truncated.
- Links: lesson ids and `file:line` locations are OSC 8 hyperlinks where the terminal supports them (iTerm2, WezTerm, kitty, Ghostty, Windows Terminal, VS Code). `SCAR_HYPERLINKS=0` turns them off.

### Symbols

Symbols carry the meaning. Color repeats it; it never replaces it.

| Symbol | Means | Color | ASCII fallback |
|---|---|---|---|
| `✓` | Done, passed, verified | green | `ok` |
| `✗` | Failed, blocked, repeat found | red | `x` |
| `!` | Warning: needs attention, not failing | amber | `!` |
| `●` | Agent or tool activity, evidence from a session | amber | `*` |
| `›` | Hint: the next command to run | dim | `>` |
| `?` | Prompt waiting for you | bold | `?` |
| `○` | Draft lesson | blue | `o` |
| `⇄` | Conflicting lessons | violet | `<>` |
| `⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏` | Working (spinner, 80 ms per frame) | amber | `- \ \| /` |
| `█░` | Progress with a known total | amber, dim | `#.` |


Text roles: **bold** for things you type or act on (commands, lesson ids) and for error headlines; underline for links; cyan for check kinds and code; dim for metadata and hints. Nothing else gets color.

### Color levels

Detection, first match wins: `--color` flag, then `NO_COLOR` (any non-empty value: no color), then `FORCE_COLOR` (`0` to `3`), then stdout not a TTY (no color), then `TERM=dumb` (no color), then `COLORTERM=truecolor|24bit` or `WT_SESSION` (truecolor), then `TERM=*256color*` (256), else 16. GitHub Actions renders ANSI, so color stays on there (256).

| Role | Truecolor | 256 | 16 | No color |
|---|---|---|---|---|
| Success `✓` | `#5fd49a` | 78 | 32 green | symbol and word |
| Failure `✗` | `#ff7a72` | 209 | 31 red | symbol and word |
| Warning `!`, agent `●`, spinner | `#ffc44d` | 221 | 33 yellow | symbol and word |
| Hint `›`, metadata | `#8f897e` | 245 | 90 bright black | plain |
| Check kinds, code | `#6fd6dd` | 80 | 36 cyan | plain |
| Draft `○` | `#8fb0ff` | 111 | 34 blue | symbol and word |
| Conflict `⇄` | `#c4a1ff` | 183 | 35 magenta | symbol and word |
| Emphasis | bold | bold | bold | plain |

The truecolor values are the terminal tokens in `tokens.css` (`--term-green` and friends), so the docs, the marketing hero and a real terminal match.

### Spinner and progress

- The spinner is braille, 10 frames at 80 ms: `⠋ ⠙ ⠹ ⠸ ⠼ ⠴ ⠦ ⠧ ⠇ ⠏`. It appears only after 150 ms, so fast work never flashes. It sits on its own stderr line and is replaced in place by the result line (`✓` or `✗`). One spinner at a time. The cursor is hidden while it spins and restored on exit, error and Ctrl-C.
- Progress bars appear for work with a known total that takes over 1 s (downloads, `scar check --all` on large repos): 32 cells, percent, then amounts. At most 10 redraws per second.
- No spinner and no bar when stderr is not a TTY, in CI, with `--json` or `TERM=dumb`. Instead one line when the work starts and one when it ends.
- Ctrl-C once (or `Ctrl-\` (SIGQUIT), SIGTERM, SIGHUP, or a closed output pipe): stop cleanly, kill the process group of a running `command` check (a replay's or `scar check`'s), remove a replay's temporary folder, print `Cancelled. Nothing was written.` (an agent hook prints nothing), exit 130. Twice: quit at once, with the groups killed and a replay's temporary folder left for a later sweep.

### ASCII fallback

When the locale is not UTF-8 (`LC_ALL`, `LC_CTYPE`, `LANG`) or `SCAR_ASCII=1`, every symbol switches to the fallback column above, box lines become `|` and `-`, `·` becomes `-`, `→` becomes `->`. Fallbacks are padded to the same width so columns stay aligned.

### Error shape

Every error has the same three parts and a reference line:

```text
✗ <what happened, one line, bold>
  <why, one or two lines>
› <what to do, a command you can paste>
  <code> · exit <n>
```

Warnings use `!` and the same shape without the exit line. The codes are listed in the [Error catalogue](#10-error-catalogue).

## 4. Exit codes

| Code | Name | When |
|---|---|---|
| `0` | OK | The command did what you asked. `scar check` found no repeat. |
| `1` | Failed | A check found a repeat, a lesson did not verify, or scar refused an unsafe write (a hand-edited rules block, a settings file it cannot parse). |
| `2` | Usage | Unknown command, flag, setting, lesson id or git ref, or a prompt was needed under `--no-input`. At a workspace root, a commit id shorter than 12 hex characters, or one that is in several repos (SC070). |
| `3` | Not initialized | The repo that holds the folder has no `.scarcheck/` (a linked worktree uses its main checkout's), or the folder is not inside a git repository. At a workspace root the error's Fix lists the set-up repos below. |
| `10` | Internal | A bug in scar. A local crash report was written. Nothing was sent. |
| `130` | Interrupted | Ctrl-C, `Ctrl-\` (SIGQUIT), SIGTERM, SIGHUP or a closed output pipe. A running `command` check killed (a replay's or `scar check`'s), a replay's temporary folder removed, nothing half-written. |

`scar hook <agent> <event>`, the command agents call, speaks the agent's protocol instead: `0` allow, `2` block (the agent reads stderr). It never exits with anything else. Internal errors exit 0 and are logged, unless the repo sets `guards.fail = "closed"`. A run that reaches 2.5 s is ended by the hook timer (see the hooks section): exit 2 for `pre-tool-use` with `guards.fail = "closed"` once the run has read its repo's config, exit 0 for every other run.

## 5. Global flags and environment

| Flag | Does |
|---|---|
| `-C <dir>` | Run as if started in `<dir>` |
| `--json` | One JSON document on stdout; no color, spinners, hints or prompts |
| `--color <when>` | `auto` (default), `always`, `never` |
| `--no-input` | Never prompt. A needed answer is exit 2 naming the flag to pass |
| `--offline` | Accepted so older scripts keep working; scar never uses the network |
| `-q, --quiet` | Errors only. `scar check -q` prints nothing when clean |
| `-v, --verbose` | More detail. `-vv` adds per-step timings |
| `-h, --help` | Help for any command. `scar help <command>` does the same |
| `-V, --version` | Print the version and build |

| Variable | Does |
|---|---|
| `NO_COLOR` | Any non-empty value turns color off |
| `FORCE_COLOR` | `0` off, `1` 16 colors, `2` 256, `3` truecolor, even when piped |
| `CI` | `true` turns on CI mode (also the known CI variables) |
| `SCAR_ALLOW` | Lesson ids to skip for one run, comma separated: `SCAR_ALLOW=L-142` |
| `SCAR_QUIET` | `1` silences hook suggestions for this shell and its agents |
| `SCAR_ASCII` | `1` forces ASCII symbols |
| `VISUAL`, `EDITOR` | Editor for `scar lessons edit` and `scar config edit` |

Settings resolve in this order, highest first: flags, environment, `.scarcheck/config.local.toml`, `.scarcheck/config.toml`, `~/.config/scarcheck/config.toml` (`~/Library/Application Support/scarcheck/config.toml` on macOS), defaults.

## 6. Commands

The root help:

```text
$ scar --help
scarcheck 0.9.2 - lessons, not memories, for AI coding agents

Usage
  scar <command> [flags]

Start
  init        Set up Scarcheck in this repo
  learn       Turn a correction or a fix into a verified lesson
  check       Catch repeats of your lessons in code
  compile     Write lessons into every agent's rules file

Lessons
  lessons     List, show, edit, verify, archive, export, import
  review      Work through conflicts, stale lessons and drafts

Setup and health
  hooks       Install agent, pre-commit and CI hooks
  status      What applies here, what was caught, what needs you
  doctor      Find setup problems and fix them
  config      Read and change settings

Global flags
  -C <dir>          Run as if started in <dir>
  --json            Machine-readable output on stdout
  --color <when>    auto, always or never (NO_COLOR works too)
  --no-input        Never prompt; on by default in CI
  -q, --quiet       Errors only
  -v, --verbose     More detail; -vv adds timings
  -h, --help        Help for any command
  -V, --version     Print the version

Docs: scarcheck.tech/docs/ · Bug report: scar doctor --report
```

---

### scar init

Set up Scarcheck in a repo. Finds the git root, detects which agents are in use, creates `.scarcheck/`, offers to import rules you already wrote as drafts, and installs hooks.

**Synopsis** `scar init [--local] [--targets <list>] [--hooks <list> | --no-hooks] [--import | --no-import] [-y]`

**Behaviour**

1. Requires a git repository (exit 3, SC002, otherwise). Running it again in a set-up repo changes nothing and says so (exit 0). In a linked worktree whose main checkout is set up, `scar init` and `scar init --local` change nothing and say `✓ Already set up: <main> (this worktree uses it)`: every worktree uses that home.
2. Detects agents: `.claude/`, `CLAUDE.md` or `~/.claude/` (Claude Code), `AGENTS.md`, `.codex/` or `~/.codex/` (Codex), `.cursor/` (Cursor), `.clinerules` (Cline), `.github/copilot-instructions.md` (Copilot). Detected agents become compile targets.
3. Creates `.scarcheck/config.toml`, `.scarcheck/lessons/` and `.scarcheck/.gitignore`.
4. Finds rules already written in those files and offers to import them as drafts. Imported drafts keep a link to the line they came from. Your text in those files is not changed, and drafts never reach the Scarcheck block until verified. If the drafts would not all fit under the lesson caps (see [scar lessons](#scar-lessons)), none is written (SC020, "No room for ...").
5. Offers hooks for the detected agents plus pre-commit (see [scar hooks](#scar-hooks)).
6. Writes nothing to rules files. The first `scar compile` adds the block.

**`--local`: no file your team sees.**

- `.scarcheck/.gitignore` holds `*`, so git ignores all of `.scarcheck/`, that file too. Nothing is written in the git folder. A repo that already lists `.scarcheck/` in `.git/info/exclude` needs no more.
- `compile.targets`: the detected targets when the repo is inside a workspace (they name the workspace's files, see [scar compile](#scar-compile)); `[]` outside one, since the repo's own rules files are its team's. The `Rules files` line says which.
- Hooks: Claude Code at `--scope local` (`.claude/settings.local.json`) and pre-commit. Codex reads hooks from your home folder only, so no Codex hooks go in, and when Codex was named or detected one warning says so: `! Installed no Codex hooks: Codex reads them from your user folder, which --local does not change`, with `Install them yourself: scar hooks install codex`. The pre-commit hook goes only into the hooks folder git runs from when git does not track it: husky, lefthook, the pre-commit framework, a tracked `core.hooksPath` folder and husky's hooks folder are skipped, each with one line, `- <file> · skipped: <why>, and Scarcheck is local only here`.
- Every check runs before anything is written, and a failure writes nothing. git must track no file under `.scarcheck/` (any letter case): otherwise SC001, exit 2, "This repo shares .scarcheck/ through git, so it cannot be local only", Why "git tracks <path>.", Fix "Run scar init without --local". When the Claude Code hooks go in, git must ignore `.claude/settings.local.json`: otherwise SC041, exit 1, "git does not ignore .claude/settings.local.json here, so Scarcheck would add a file your team sees", Fix "Add .claude/settings.local.json to .git/info/exclude, then run this again".
- In a linked worktree whose main checkout has no home, `--local` sets up the main checkout, the home every worktree then uses.
- The last line: `✓ Local only: git ignores .scarcheck/. Its lessons stay on this machine.`

```text
$ scar init --help
scar init - set up Scarcheck in this repo

Usage
  scar init [flags]

Creates .scarcheck/ with a config and an empty lessons folder,
offers to import the rules you already wrote as drafts, and
installs agent and pre-commit hooks. Writes nothing to your
rules files until you compile.

Flags
  --targets <list>   Rules files to compile to (default: detected)
                     claude-code, codex, cursor, cline, copilot
  --hooks <list>     Hooks to install (default: detected agents
                     and pre-commit)
  --no-hooks         Install no hooks
  --local            No file your team sees: git ignores
                     .scarcheck/, hooks are local only; in a
                     workspace, lessons compile into its files
  --import           Import existing rules as drafts, no prompt
  --no-import        Skip the import question
  -y, --yes          Accept every default

Examples
  scar init
  scar init --yes --no-import
  scar init --targets claude-code,codex --hooks claude-code,pre-commit

Exit codes: 0 ok · 2 usage · 3 not a git repository
```

Success:

```text
$ scar init
✓ Git repo     ~/acme/mobile · main
✓ Agents       Claude Code, Codex, Cursor
✓ Created      .scarcheck/config.toml, .scarcheck/lessons/
? Import 11 rules from CLAUDE.md and AGENTS.md as drafts? [Y/n] y
✓ Imported     11 drafts · they stay out of rules files until verified
? Install hooks for Claude Code, Codex and pre-commit? [Y/n] y
✓ Hooks        .claude/settings.json · ~/.codex/hooks.json · .husky/pre-commit

› scar compile writes verified lessons into CLAUDE.md, AGENTS.md and Cursor
› Commit .scarcheck/ and .claude/settings.json so your team gets them
```

Already set up (exit 0):

```text
$ scar init
✓ Already set up: ~/acme/web has .scarcheck/ with 20 lessons
› Missing a hook? scar hooks status
```

Local only, in a repo inside the workspace `~/acme` (exit 0):

```text
$ scar init --local --yes --no-import
✓ Git repo     ~/acme/mobile · main
✓ Agents       Claude Code, Codex
✓ Rules files  the workspace's, in ~/acme
✓ Created      .scarcheck/config.toml, .scarcheck/lessons/
! Installed no Codex hooks: Codex reads them from your user folder, which --local does not change
  Install them yourself: scar hooks install codex
✓ .claude/settings.local.json · added 5 hooks, kept your 0
  SessionStart, UserPromptSubmit, PreToolUse, PostToolUse, Stop
✓ Self-test · blocks "SCAR_ALLOW=L-000 git commit" in 9ms · allows "echo scarcheck" in 6ms
! Open Claude Code sessions load hooks at start. Restart them, or run /hooks.
✓ .git/hooks/pre-commit

✓ Local only: git ignores .scarcheck/. Its lessons stay on this machine.
```

Outside a workspace, and without `--targets`, the third line reads `✓ Rules files  none: with no workspace, the repo's own rules files stay its team's`.

Error, not a git repository:

```text
$ scar init
✗ ~/Downloads/invoices is not inside a git repository
  Scarcheck keeps lessons next to your code and checks them against
  git history, so it needs a repository.
› git init first, or run it inside a repo, or pass -C <dir>
  SC002 · exit 3
```

---

### scar learn

Turn a correction or a fix into a lesson, but only with evidence. Scarcheck drafts a rule and a check, you confirm, then it replays history: the check must fail on the commit before the fix and pass on the fix. No proof, no lesson: it stays a draft that never reaches rules files and never blocks.

**Synopsis** `scar learn [--from-session [<id>] | --from-commit <sha> | --from-pr <url|number> | --test "<cmd>"] [--rule "<text>"] [--check <kind>:<arg>] [--guard "<regex>"] [--scope repo|org|personal] [--finding "<text>"] [--verified-by "<text>"] [--draft] [--compile] [-y]`, `scar learn --dismiss [<id>]`

**Room.** Before its first prompt, `scar learn` checks that `.scarcheck/lessons` has room for another lesson (see the lesson caps under [scar lessons](#scar-lessons)). With none, it stops with SC020, exit 1, and writes nothing. A new lesson file is created without replacing one: when a parallel `scar learn` (another worktree of the same home, say) took the id meanwhile, it takes the next free number and the done line says `saved as L-008 (L-007 was taken meanwhile)`. After 50 tries it stops with SC001 "No free lesson id after 50 tries". A disk that cannot make hard links (exFAT, SMB) is SC015 "This disk cannot create a lesson file without replacing one".

**At a workspace root** (a folder with no home, [section 2](#2-install-files-and-state)), `--from-commit` takes a commit id only: 12 to 64 hex characters. A ref name (`HEAD`, a branch) names a commit in every repo, and a shorter id can match a commit in a clone someone else controls, so either is SC070, exit 2, "At a workspace root, pass at least 12 characters of the commit's sha, or run it with -C <repo>", with one `scar -C <repo> learn ...` Fix line per set-up repo (up to 5, then "and N more"). `--test` without `--from-commit` names `HEAD` and is the same SC070. Inside a repo, or with `-C`, a 7-character sha and any ref still work. `--from-session`, or no evidence flag, keeps the error at the root (SC003, with the Fix of [section 2](#2-install-files-and-state)).

- The scan finds the set-up repos below, and each home is asked once, its main checkout first, with one git call (`rev-parse --verify -q <sha>^{commit}`). A repo that cannot be opened or asked is skipped with a warning: `! <repo> was not searched: <message>`.
- One home holds the commit: `learn` runs there as with `-C <repo>`, and the first line says `✓ Found a41f9e2 in acme-storefront`.
- Several hold it: SC070, exit 2, "a41f9e2 is in 2 repos here", the Why "Pick the repo whose history holds the fix:" and the repo paths one per line, and one Fix line per repo that repeats the command line, `--rule` and `--check` included, with `-C <repo>`. Each argument is quoted, so a repo folder named `a'$(x)'` runs nothing when the line is pasted into `sh`; a path that would print escaped gets "cd to <repo> and run the command there". Nothing is written, and nothing asks: an agent cannot answer a prompt.
- None holds it: SC012, exit 2, "Cannot find a41f9e2c7d01 in any set-up repo below ~/dev/acmeco", Why "No set-up repo below this folder holds that commit.", Fix "git fetch in the repo that should hold it, or check the sha".
- A folder of a set-up outer repo that its index does not track (a nested clone, say) counts as a root too.

**In a worktree** `learn` works as in the main checkout: the replay reads objects through the worktree's git, which shares the common dir, and the lesson is saved in the main checkout's `.scarcheck/`. Candidates record the work tree they came from. `--from-session` with no id takes this work tree's newest candidate; one from another work tree is SC070 "This candidate came from worktree <id>; run scar learn --from-session there" ("the main checkout" for the main checkout's), Why "Its fix commit is on that work tree's branch, and its edited files are that work tree's.", Fix "cd to that work tree, then scar learn --from-session <id>".

**Review findings.** Two flags record where a lesson came from when a review finding, not a correction, found the mistake (a lane's fix commit, proven by a test):

- `--finding "<text>"`: the finding's one-line title. It is the rule when `--rule` is not given, and the body gets the line `Found in review: <text>`.
- `--verified-by "<text>"`: the name of the test that failed on the old code and passes on the fix. The body gets the line `Verified by: <text>`. scar never runs it.
- Both need `--from-commit`, and each is one line of at most 200 characters after secrets are redacted, with no hidden character. Otherwise SC001, exit 2: "--finding needs --from-commit", "--finding must be one line", "--finding is 201 characters; it takes at most 200" or "--finding has a hidden character, <where>" (`--verified-by` alike).
- They are body text, not front-matter keys, so older `scar` builds read the lesson file. They travel with the body: into git when the repo commits `.scarcheck/`. The evidence gate is unchanged: the replay must still fail on the parent and pass on the fix.

**Evidence gate.** A lesson becomes `verified` only when all of these hold:

1. At least one piece of evidence: a fix commit, a merged PR, a test that failed and now passes, or a correction recorded by an agent hook together with the commit that fixed it. A correction alone is not enough.
2. At least one check or guard, and every check passes the replay below.
3. The check runs on `HEAD` too. Existing violations there are shown and the lesson is held back from rules files until they are fixed. (A `.scarcheck/baseline.json` that accepts existing violations is not built yet.)

**Verification replay.**

1. Resolve the pair. Commit: `before = <sha>^` (first parent), `after = <sha>`. PR: `before = merge-base(base, head)`, `after = head`. Session: the first commit after the correction that touches the corrected files. A commit with no parent here (a root commit, or the last one a shallow clone holds) is SC012 "<sha> has no parent to compare with", in `scar learn` and `scar lessons verify` alike.
2. `file-absent`, `grep`, `ast-grep` and `semgrep` checks read blobs straight from the object database, no checkout. Each `command` check runs in a fresh fill of the commit's files that scar writes itself under `$TMPDIR/scar-verify-*`, removed afterwards and on Ctrl-C (below). Your working tree is never touched.
3. On `before` the check must fail (at least one finding, or a non-zero exit). On `after` it must pass.
4. Guards (`block-command`) must match the bad command recorded in the session and must not match the command that replaced it. A guard with no recorded bad command to replay (for example one added by hand to a draft) stays in `proposed_checks` with a warning; the other checks are promoted.
5. Run on `HEAD`, read once before its replay, so a commit that lands meanwhile changes neither the files its checks see nor its label. Findings there are shown before saving.
6. The result goes into the lesson's `proof:` block with both SHAs, the date and the scar version. `scar lessons verify <id>` repeats the replay at any time.

**Trust needs a person at the terminal.** A `command` check that is trusted runs later in your own `scar check` and pre-commit hook, outside any agent's sandbox, so `scar learn` and `scar lessons verify` record trust only after a yes to `? Trust this command on this machine? <command> [y/N]`, asked after the replay. The question goes to `/dev/tty` and is asked only when the terminal's foreground process group is `scar`'s own, so a background or piped `scar` never asks; Enter alone is no. It is never asked with `--yes`, `--no-input`, without a terminal, or in an agent shell. Then no trust is written, and scar warns: `! L-007 has a command check that is not trusted on this machine: pnpm test`, with `A person trusts it by running scar lessons verify L-007 in a terminal outside the agent app.` The replay itself runs as before.

An agent shell is `CLAUDE_CODE_CHILD_SESSION=1` or `CODEX_THREAD_ID` set, or a parent process, walked up to pid 1 (at most 64 steps), that is an agent:

- its short name is `claude`, `Claude` or `codex`;
- the last part of its executable path, or of its `argv[0]`, is `claude` (the CLI started through its `~/.local/bin/claude` link);
- its executable path has a part `Claude.app`, or the parts `claude/versions` (the native installer's folder, where the CLI's short name is its version, such as `2.1.280`);
- or an argument has the parts `@anthropic-ai/claude-code` (the npm install runs `node`).

A step whose parent or short name cannot be read counts as an agent, and so does a Linux step whose parent is 0 (a process outside the pid namespace, as under `docker exec`), so no trust is recorded. A path or arguments that cannot be read (a process of another user, such as `login`) leave the step judged by its short name. A person who runs `scar` in the desktop app's own terminal panel counts as an agent there, and trusts from another terminal.

**Replays of `command` checks** (spec: `docs/specs/hands-off-p1c-no-checkout.md`). Git never checks the commit out. scar lists it with one `git ls-tree` call and writes its files itself into `$TMPDIR/scar-verify-*/wt`, reading each file through the batch reader, so no filter, hook or config the repo chose runs, and the command's own git finds no repo there.

- Before anything is written, every entry is checked. A path with an empty, `.` or `..` part, or a part named like `.git` (any letter case, HFS ignorable characters, `git~1`, trailing dots and spaces, an NTFS stream), is SC002. So are more than 200000 files and folders, more than 1 GB of files (counted per entry, so one file named many times counts each time) and a path deeper than 64 parts. Too little free disk space or inodes (the files, plus 512 MB) is SC015. Files over 50 MB, link files over 1023 bytes and anything named like `.hg` (any letter case, HFS ignorable characters, trailing dots and spaces, an NTFS stream) or under it are skipped and never read. Then the temp folder is made and judged by the kernel's real path: a `:` in it is SC015, and so is a `TMPDIR` inside a repository, where `TMPDIR` or a folder above it holds a `.git` or `.hg` entry or a bare repo's `HEAD`, `objects` and `refs` (a name that cannot be looked up counts as there): `go build` and other tools search up from the fill past any ceiling and would run that repo's git or hg.
- Folders and files are written one at a time inside the fill, files with mode 0644 or 0755 only, submodules as empty folders. Two names the disk takes as one (letter case, Unicode form) are SC002. Links come next, after every file and folder: a link is made only when its target is not empty, is relative, holds no NUL, and, walked part by part from the link's folder, stays inside the fill, meets only real folders where a part exists, and has no part named like `.git` or `.hg` (matched as entry names are, so `.hg.`, `.hg ` and `.hg:x` count); the others are skipped. Then the disk itself is asked: a `.git` entry anywhere is SC002, and the `HEAD` file or link of a folder that looks like a git repo (beside `objects`, `refs`, `commondir`, `config` or `hooks`) is removed and skipped (on a disk that ignores letter case, a removed `head` is listed as `HEAD`). Then the links are judged, once all exist, so the order of their names never changes a verdict: a link is removed and listed with the refused ones when its walk now fails, when it loops or cannot be followed, when it leaves the fill once resolved, when its target is missing and has a `..` part, or when its target names a `HEAD`, `commondir`, `objects`, `refs`, `config` or `hooks` that does not exist (letter case and Unicode folding ignored, HFS ignorable characters dropped, a trailing `/` or `/.` counted). When a removal leaves another link at such a missing name, or at a missing target through `..`, that link is removed and listed too, until nothing changes. A fill has 60 s; past that it is SC015.
- The command runs in the fill with git stopped there (`GIT_CEILING_DIRECTORIES` on the fill and its parent) and bare repos refused (`safe.bareRepository=explicit`). `LD_*` and `DYLD_*` are dropped, every empty or relative entry of `PATH` and the other search paths (`PYTHONPATH`, `NODE_PATH`, `PERL5LIB`, `PERLLIB`, `RUBYLIB`, `CLASSPATH`, `GCONV_PATH`, `GEM_PATH`, `XDG_CONFIG_DIRS`, `XDG_DATA_DIRS`, `PYTHONHOME`, `KUBECONFIG`, `SSL_CERT_DIR`, `TERMINFO_DIRS`, `LOCPATH`, `NLSPATH`) is dropped, and so is `HOME`, any `XDG_*` variable, `BASH_ENV`, `ENV`, `ZDOTDIR`, `PYTHONUSERBASE`, `PYTHONSTARTUP`, `TMPDIR`, `GEM_HOME`, `BUNDLE_GEMFILE`, `CURL_HOME`, `PHPRC`, `AWS_CONFIG_FILE`, `PIP_CONFIG_FILE`, `SSL_CERT_FILE`, `TERMINFO`, `JAVA_HOME` or `CARGO_HOME` whose value does not start with `/` (a relative one would name a file or folder of the commit). `LUA_PATH` and `LUA_CPATH` (and their `LUA_PATH_5_4`-style forms), which use `;`, lose every entry that does not start with `/`, while `;;`, where Lua puts its default path, stays where it was; `MAKEFILES` loses every blank-separated entry that does not start with `/`; a variable left with no entry goes. Any other variable whose value, or a `:` entry of it, starts with `.` or `~` is dropped whole, never cut, since a value that is not a path list changes meaning when cut (`CURL_HOME=.` would make curl read the commit's `.curlrc`; `RUBYOPT=-I/opt/lib:./lib -rbundler/setup`, `RSYNC_DEST=host:./x` and `BORG_REPO=user@host:~/backup` go whole), except `NO_PROXY` and `no_proxy`, kept as they are (their entries are host suffixes like `.example.com`); `DISPLAY=:0` and `TZ=:Europe/Bucharest` start no entry with `.` or `~` and are kept. A `PATH` left empty or unset becomes `PATH=/usr/bin:/bin` (`sh`'s own default can end in `.`). Its output goes to `/dev/null`. When it ends, its process group is killed before the fill is removed.
- Each fill holds a lock while scar or the command lives. At the start of a fill, older fills (over 10 minutes) that nobody holds are removed.
- What a commit's fills left out is printed once, right after its replay line, with how many of each kind and the first 5 paths; with `--json`, `data.replays` lists each replay that ran as `{"commit", "skipped": [{"path", "reason"}]}`, the commit as git's shortest unique sha of at least 7 characters (`HEAD`'s too), as in the proof, paths as stored, and `reason` one of `file over 50 MB`, `link that was refused`, `HEAD file of a repo-shaped folder` and `.hg file`:

```text
  Verifying without touching your working tree
  ✗ a41f9e2^  check fails, as it should · pnpm test exited 1
              Skipped in the replay: 2 files over 50 MB, 1 .hg file · assets/demo.mov, assets/intro.mp4, .hg/hgrc
  ✓ a41f9e2   check passes
```

A file left out of both commits does not, by itself, block the lesson. A file the check read before the fix and could not read after it (a binary, a file over the cap, an excluded path, or a link) is not a pass, and neither is moving the bytes it matched onto a path the replay does not read. That includes the same blob under `.scarcheck/` or in a managed file such as `CLAUDE.md`, even when the lesson names no such path. The extra scan looks for the exact text the check matched. It does not prove the pattern cannot match some other string: a hidden `mooment` does not block a check whose match was `moment` for `mo+ment`, and a hidden `'moment'` does not block a check whose match was `"moment"` for `["']moment["']`. A new or changed hidden blob that contains that exact text is not a pass. A hidden blob that was already there, and did not change, is not a new copy, so it does not block a fix of a different file. A new or changed hidden file over 64 KB, past 1 MB of such files, or one this scan cannot read, is not a pass: the replay could not tell whether it holds that text. The same blob id still blocks. SC011 is "Not verified: the check did not read <path> in <sha>", and the lesson stays a draft. Deleting that file can pass. A passing replay is a guarantee of what that check could read, not proof the semantic bug is gone.

**Accepted limits of repo files.**

- A `.scarcheck` folder or lesson file kept as a link (a monorepo that shares one `.scarcheck`, say) no longer works: scar refuses it and names the link.
- An absolute link is refused even when it points inside the repo. The reason says to make it relative.
- A `core.hooksPath` inside the repo whose folders hold a link is refused, as a link at `pre-commit` is.
- In CI, a changed file that is a tracked absolute link, a link out of the repo, or over 64 MB fails the check wherever a grep lesson has no path filter, until `--allow-skip` is given.
- A folder with search but no read permission cannot be walked: it is refused with "cannot be opened: permission denied".
- A repo whose top level is the home folder, or a folder above it, holds your own `~/.claude` and `~/.codex`: its rules files can link to them. scar does not refuse such a repo; home files there are still home files.
- On Linux, a person who set `XDG_CONFIG_HOME` elsewhere logs in again and gets a new allowance key, which voids earlier grants, trusted commands and hook backups.
- A JSONL state file over 64 MB is not read.
- A repo with more than 4 GB of text in the files a check reads fails `scar check --all` with SC002, and `scar compile` holds no lesson back as failing there. A work-tree run that stops at the cap has read up to 4 GB first: it cannot sum sizes it has not seen without a walk of every file.
- A check reads git's listings (`ls-tree -r`, `ls-files -s`, and the file lists of `scar check`) as a stream, record by record, and keeps at most 1000000 entries and 100 MB of paths per listing, so `scar` stays under 200 MB. Past the entry cap it stops with SC002, exit 3, "Scarcheck stopped this check: git listed more than 1000000 entries"; past the path cap, with "Scarcheck stopped this check: git listed more than 100 MB of paths". Git's own memory on a big index is the index's, and `scar` cannot lower it: about 435 MB at 2^20 entries, up to the 1 GB guard; `scar` stops reading at a cap only after git has loaded the index. A repo with more than 1000000 files, or with more than 100 MB of paths, cannot use `scar check --all`, `scar check <paths>` or `scar check --staged` (the index is listed whole, so staged links resolve); plain `scar check` and `--base` list only the files a change touched.
- A repo with more than 1000 lesson files or 8 MB of lessons has none of them read until some are deleted; archived lessons count. A folder with more than 10000 entries is not read.
- The agent's transcript is read line by line with no total limit: it is outside the repo, and the agent writes it.
- An edit made through a link gets no post-tool-use feedback; the check at commit still reads it.
- `$GITHUB_STEP_SUMMARY` is not judged beyond its open: the runner sets it.
- Home files follow links: they are your own folders.
- A blob over the limit still stops the batch reader, which starts again on the next read: one extra git process per such blob.
- A forged `user-prompt-submit` call can record a grant on this machine; the trust model's guarantee G5 covers it.

**Accepted limits of replays.**

- The command sees the commit's files, not a git repo. Anything that needs one fails or acts differently in a replay: git against history (`git diff --check HEAD~1`), `git ls-files`, `git rev-parse --show-toplevel`, tools that call git while installing (`husky install`, `setuptools_scm`, `pre-commit`), and searches that read `.gitignore` only inside a repo. It is reported as the command's own result.
- The trusted command still runs code from the fill when it asks for it: `npm test` runs the commit's scripts, `make` its Makefile, `node` its modules, `python3 -m <name>` a `<name>` module the commit holds, pytest its `conftest.py`.
- `scar lessons verify` replays the command of a lesson file with no trust check; trust is recorded only after the run. "The command is trusted" holds for `scar learn` (you typed it) and for commands trusted on this machine, not for a lesson file a repo brings. The trust model owns that gate.
- Git's checkout conversions do not happen: `eol=crlf` and `core.autocrlf`, `ident` and `working-tree-encoding` (a UTF-16 file arrives as stored). LFS and git-crypt files are their pointer or encrypted text.
- Sparse checkout patterns are not used: every file is written, so a sparse repo can hit the limits.
- A commit over 200000 files and folders, 1 GB of files, 64 path parts or a 1024-byte path (counted with the temp folder's `<tmp>/wt/` in front) cannot be replayed. Files over 50 MB, links over 1023 bytes and `.hg` folders are missing from the replay, which can change what the command finds.
- On a disk that ignores letter case or Unicode form (the macOS default), a commit with two names the disk merges, files, folders or links, cannot be replayed.
- Folders shaped like bare repos lose their `HEAD`; a test that opens such a fixture fails in a replay.
- `scar lessons verify` and `scar learn` replay each lesson in its own run, so N lessons can read the tree up to 2N times; each run has its own 4 GB read cap.
- Each `command` check gets its own fill, so a lesson with many command checks on a big repo pays that many times. Fills that run at the same time each check free space on their own.
- A command's process left running after scar dies: macOS has no parent-death signal, so it runs with no time limit; on Linux the signal reaches only the direct process. The fill's lock lives while a process that holds it lives: children started by Python's `subprocess` or Java do not inherit it, and a daemon that keeps it holds the fill until it ends. scar and the command each hold their own shared lock on it, so the command cannot release scar's (`flock -u`); the sweep needs an exclusive one.
- A fill can be left behind when a signal comes while it is being written and the writer does not stop within the handler's 1 s; a later fill's sweep removes it once it is over 10 minutes old.
- A second signal right after the first quits at once: the commands' groups are killed, and the fill stays until a later fill's sweep removes it. Two different signals microseconds apart (a SIGINT, then a SIGTERM) count as a second one.
- A relative path in your own `NODE_OPTIONS`, `RUBYOPT`, `PERL5OPT` or `JAVA_TOOL_OPTIONS` loads the commit's file: these option strings are passed on as they are (`NODE_OPTIONS=--require ./x` too), unless the value or a `:` entry of it starts with `.` or `~`, which drops the whole variable.
- Lua's default path, which `;;` in `LUA_PATH` or an unset `LUA_PATH` brings in, holds `./?.lua`, so a `require` of a module the commit holds loads the commit's file.
- A bare relative value (no leading `.`, `~` or `/`) in a variable scar does not list reaches the command as it is, so a tool that reads a path from it (`FOO_CONFIG=conf/x`) reads the commit's file.
- Cleanup leaves what it cannot remove: a mount point or a folder on another disk inside the fill (never crossed), an ACL that denies delete, and a file held by flags it does not clear (it clears only `uchg` and `uappnd`, and never on a file with more than one hard link). The sweep tries again each time and leaves it.
- Only a `.git` or `.hg` entry and a bare repo's `HEAD`, `objects` and `refs` mark a repository in `TMPDIR` or above it, checked once as each fill starts: a `TMPDIR` inside a Subversion, Bazaar or Fossil checkout is not refused, though `go build` also stops at `.bzr`, `.svn`, `.fslckout` and `_FOSSIL_` (no code is known to run from their config). On a shared Linux `/tmp`, any user can make `/tmp/.git` and so stop other users' replays; the message names that entry, `/tmp/.git`. A repository at `/` itself stops every replay on the machine until its entry is gone. Where `/tmp` is in memory (Fedora, Arch, Debian 13), a 1 GB fill takes 1 GB of memory.
- The command's output is not shown. A failing command reports its exit code.
- Only a crash signal that ends `sh` itself (`SIGSEGV`, `SIGBUS`, `SIGILL`, `SIGFPE`, `SIGTRAP`, `SIGSYS` or `SIGABRT`) is a failing check; any other (`SIGKILL`, `SIGTERM`, `SIGHUP`, `SIGINT`, `SIGQUIT` and the rest) is SC015 "could not run". A signal that ends a child of `sh` instead (an out-of-memory kill of the test runner) makes `sh` exit 128 plus the signal, 137 for `SIGKILL`, which reads as a failing check.
- On macOS a tool whose library is missing aborts (dyld raises `SIGABRT`) and reads as a failing check that names the signal. On Linux a seccomp filter that kills a process (systemd's `SystemCallFilter=`) raises `SIGSYS` and reads as a failing check too.
- An error that comes back from the batch reader after the fill's 60 s reads as SC015.
- A partial clone with git older than 2.44: listing the commit starts one refused `git fetch` per missing file and can end as SC002 "took longer" instead of SC012.
- Only SIGINT and SIGHUP stay ignored when scar was started with them ignored (Go keeps only those two), so under `nohup` a SIGHUP does not cancel, while a SIGTERM, SIGQUIT or SIGPIPE the parent ignored still does. A SIGPIPE cancels only when scar's own stdout or stderr is a pipe or socket nobody reads: on Linux a git that died under the batch reader raises it too.
- Building scar needs Go 1.25 (`os.Root.Symlink`).

**Drafting.** Local and deterministic by default: the rule comes from the correction text, checks come from the diff (a deleted file becomes `file-absent`, a removed call becomes a `grep` or `ast-grep` pattern, a replaced shell command becomes a `block-command` guard). `learn.drafter = "claude-code"` or `"codex"` asks your own agent CLI on your machine to word the rule; nothing goes to Scarcheck servers either way.

**Interactive mode.** `scar learn` without flags picks up the newest candidate recorded by your agent hooks; with several, it shows a picker (`↑` `↓`, `enter` pick, `d` dismiss). With none, it asks for the rule and the fix commit.

```text
$ scar learn --help
scar learn - turn a correction or a fix into a verified lesson

Usage
  scar learn [evidence] [flags]

A lesson needs evidence and a check. Scarcheck drafts both,
then replays history: the check must fail on the commit before
the fix and pass on the fix. If not, the lesson stays a draft
and never reaches your rules files.

Evidence (default: newest candidate from your agent hooks)
  --from-session [<id>]   A correction your agent hooks recorded
  --from-commit <sha>     The commit that fixed the mistake
  --from-pr <url|number>  A merged PR and its review comments
  --test "<cmd>"          A test that failed before and passes now

Lesson
  --rule "<text>"         Rule text (default: drafted, you confirm)
  --check <kind>:<arg>    file-absent, grep, ast-grep, semgrep,
                          command (repeatable)
  --guard "<regex>"       Block matching shell commands in agents
  --scope <scope>         repo (default), org, personal
  --review-after <days>   Default 90

Review (with --from-commit)
  --finding "<text>"      The review finding's one-line title; the
                          rule when --rule is not given
  --verified-by "<text>"  The test that failed on the old code and
                          passes on the fix; scar never runs it

Flags
  --draft                 Save without verifying
  --compile               Compile rules files once verified
  --dismiss [<id>]        Drop a candidate for good
  -y, --yes               Accept the drafted rule and checks

Examples
  scar learn
  scar learn --from-commit a41f9e2
  scar learn --from-pr 812 --scope org
  scar learn --from-commit 3c9d1e0 --test "pnpm vitest tz.spec.ts"

Exit codes: 0 verified · 1 not verified, saved as draft
            2 usage · 3 not initialized
```

`scar learn --from-session` does not verify a code check from HEAD movement. With a commit after the correction it is SC014, exit 1, "This session did not record <sha>", and it writes nothing. The person names the commit. A guard is separate: `scar learn --from-session --guard '<regex>'` checks that pattern against the command the hook recorded, writes no before/after proof, and does not claim the commit. A code check on the same command is still SC014.

Success, when you name the commit (Oct 21):

```text
$ scar learn --from-commit a41f9e2 --rule "Use pnpm. Never npm or yarn in this repo."
● Fix         a41f9e2 fix: use pnpm, drop package-lock.json
✓ Rule        Use pnpm. Never npm or yarn in this repo.
✓ Check       file-absent package-lock.json, yarn.lock
✓ Fix text    use pnpm, drop package-lock.json
? Save as a repo lesson for acme/web? [Y/n] y
  Verifying without touching your working tree
  ✗ a41f9e2^  check fails, as it should · package-lock.json exists
  ✓ a41f9e2   check passes
  ✓ HEAD      check passes · 0 existing violations
✓ L-142 verified · .scarcheck/lessons/L-142.md
› scar compile to write it into 5 rules files
```

While it reads the session and commit, the first line is a spinner:

```text
$ scar learn --from-commit a41f9e2
⠋ Reading commit a41f9e2
```

Error, the check does not fail before the fix (today):

```text
$ scar learn --from-commit 5be07c1 --scope personal
● Fix         5be07c1 chore: drop comments that restate the code
✓ Rule        Don't add comments that restate the code.
✓ Check       grep //\s*(set|get|return|increment)\b in src/**/*.ts
  Verifying without touching your working tree
  ✗ 5be07c1^  check passes, but it must fail here
  ✓ 5be07c1   check passes
✗ Not verified: the check does not catch the mistake
  Before the fix it finds nothing. The removed comments were
  "// loop over the items" and "// call the api", and the pattern
  matches neither, so it would miss a repeat too.
› Saved as draft L-145. Drafts stay out of rules files and never block.
› Fix the check: scar lessons edit L-145, then scar lessons verify L-145
  SC010 · exit 1
```

The draft keeps the failed check as `proposed_checks`, which never runs, so `scar lessons ls` shows L-145 as a draft that needs a check.

The other replay failure, the check fails on the fix too. Alex widens the L-145 check and tries again (SC011, exit 1):

```text
$ scar lessons verify L-145
● Fix         5be07c1 chore: drop comments that restate the code
✓ Check       grep ^\s*// in src/**/*.ts
  ✗ 5be07c1^  check fails, as it should
  ✗ 5be07c1   check fails, but it must pass here
✗ Not verified: the check also flags the fixed code
  It matches 41 comments the fix kept, like "// Retry once: the API
  drops the first request after a deploy" in src/api/client.ts:22.
  A check that fails on good code would block your team for nothing.
› Some rules have no reliable check. L-145 stays a draft: out of rules
  files, never blocks. Or archive it: scar lessons archive L-145
  SC011 · exit 1
```

Fix not committed yet (SC014, exit 1):

```text
$ scar learn --from-session
● Correction  Claude Code 9b21, turn 4: "don't hand-roll retries, use p-retry"
✗ The fix is not committed yet
  Verification compares the commit before the fix with the fix, and
  apps/web/src/sync/queue.ts still has uncommitted changes.
› Commit the fix, then name it: scar learn --from-commit <sha> --rule "<text>"
  The candidate is kept for 14 days · SC014 · exit 1
```

`scar learn --dismiss 9b21` drops a candidate; similar corrections are not suggested again.

At a workspace root, from a lane's review finding (exit 0):

```text
$ scar learn --from-commit a41f9e2c7d01 --check "grep:new Date\(" --finding "Due dates parse API strings with new Date" --verified-by "TestDueDateUTC" --yes
✓ Found a41f9e2 in acme-storefront
● Fix         a41f9e2 fix: parse API dates with parseISO
✓ Rule        Due dates parse API strings with new Date.
✓ Fix text    parse API dates with parseISO
✓ Finding     Due dates parse API strings with new Date
✓ Verified by TestDueDateUTC
✓ Check       grep new Date\(
  Verifying without touching your working tree
  ✗ a41f9e2^  check fails, as it should · src/invoices/due-date.ts:14
  ✓ a41f9e2   check passes
  ✓ HEAD      check passes · 0 existing violations
✓ L-007 verified · .scarcheck/lessons/L-007.md
```

The commit is in two repos below the root (exit 2):

```text
$ scar learn --from-commit a41f9e2c7d01 --rule "Parse API dates with parseISO" --check "grep:new Date\("
✗ a41f9e2 is in 2 repos here
  Pick the repo whose history holds the fix:
  acme-storefront
  quasar
› scar -C acme-storefront learn --from-commit a41f9e2c7d01 --rule 'Parse API dates with parseISO' --check 'grep:new Date\('
› scar -C quasar learn --from-commit a41f9e2c7d01 --rule 'Parse API dates with parseISO' --check 'grep:new Date\('
  SC070 · exit 2
```

---

### scar check

Catch repeats in code. Runs the checks of every lesson whose triggers match the files in scope, and prints each repeat with the location, the lesson and the fix.

**Synopsis** `scar check [<paths>...] [--staged [--skip-unset] | --all | --base <ref>] [--lesson <id>...] [--fix] [--ci] [--format text|json|github|sarif|junit] [--timeout <ms>]`

**Behaviour**

- Scope: changed files against `HEAD` by default; `--staged` reads staged content from the index (so a half-staged file is checked as it will be committed); `--base <ref>` checks files changed since the merge base with `<ref>`; `--all` checks every tracked file.
- Budget: under 300 ms p95 for 50 lessons and up to 20 staged files. `command` checks (test runs) are slow, so pre-commit skips them unless `check.precommit_commands = true`; CI always runs them.
- A `command` check fails when it exits non-zero or crashes ("<command> was killed by <signal>" for `SIGSEGV`, `SIGBUS`, `SIGILL`, `SIGFPE`, `SIGTRAP`, `SIGSYS` or `SIGABRT`), in `scar check` and in a replay alike. It could not run (SC015) when its tool is missing, it ran past its timeout, or any other signal ended it (a `SIGKILL` from an out-of-memory kill, earlyoom's `SIGTERM`, a kill from outside).
- Allowing a line on purpose: `// scar:allow L-131 <reason>` (comment syntax of the file's language) on the line or the line above. A `//` language also accepts a one-line `/* */` comment. A marker inside quotes, a JS template, a Go raw string, a Python triple-quoted string, or a backslash-continued `"` or `'` string is not a comment, including when that string opened at the top of the file. The check names the marker and still reports the line. This is not a language parser. A delimiter inside a comment does not open a string, so a later real comment still waives. A `${` closed by another backtick keeps every later waiver checked. So does a YAML block header (`|` or `>`, then an optional chomp `+` or `-` and an optional indent digit 1-9, in either order: `|2`, `|-2`, `|2-`). A backslash inside a JS template escapes the next character, so a backslash before a backtick does not close it, and a backslash at the end of the line keeps it open. An ordinary `"` or `'` with an even run of trailing backslashes is not treated as closed, and later waivers stay checked. An odd trailing backslash still continues that string. A quote with no trailing backslash still ends at the line, so an apostrophe does not poison the rest of the file. Each of these is a false report, not a silent pass. This is not a YAML parser and not a JavaScript parser. The reason is required; an allow without one is itself reported. Allows are counted per lesson; three in 30 days put the lesson in the review queue as noisy. `SCAR_ALLOW=L-131 git commit` skips a lesson for one run and logs it.
- `--fix` applies the lesson's rewrite where it has one (`ast-grep` rewrites, file removals), then checks again.
- `--ci`: no prompts, strict (a check that cannot run fails, and so does a file that could not be checked, unless `--allow-skip` is given), all check kinds, GitHub annotations when `GITHUB_ACTIONS=true` and the format is `text` (`--format json` keeps stdout one JSON document), and a summary table appended to `$GITHUB_STEP_SUMMARY` when GitHub sets it.
- Trust on first use: a `command` check runs on a machine only after a person there said yes to it at the terminal (`scar learn`, or `scar lessons verify <id>`, records an HMAC of the command, keyed with the local allow key, in `.scarcheck/state/trusted.jsonl`, so a committed file trusts nothing; see the trust question under [scar learn](#scar-learn)). A new command that arrives with a pull is skipped with a warning that prints the command. `--ci` runs untrusted commands only from lessons committed at `HEAD` and unchanged since. In a linked worktree that borrows its main checkout's home, `--ci` counts every lesson as unreviewed, so untrusted command checks never run there.
- `--skip-unset`, only with `--staged`: in a repo with no home it prints one stderr line, `scarcheck: <repo> is not set up, lesson checks skipped`, and exits 0 instead of SC003, with no root scan. Every other failure keeps its exit: SC002 (a refused repo, a custom index, the git deadline, an output cap, the memory stop), SC009 and the rest. The pre-commit script uses it only in a global hooks folder ([section 8](#8-pre-commit-and-ci)). Without `--staged` it is SC001, exit 2, "--skip-unset only goes with --staged".
- **At a workspace root** (a folder with no home, [section 2](#2-install-files-and-state)), with no `--staged`, `--base`, `--lesson` or CI mode:
  - With no paths, each set-up repo the scan finds is checked as `scar -C <repo> check <same flags>` would check it, in path order.
  - With paths, each path goes to its own repo, and each repo checks only its paths. A folder with no home is scanned as the root is. A file with no home is skipped with one warning, `! 1 file skipped (in no set-up repo): README.md`. When nothing is left to check, it is the root's error.
  - Text output: one block per repo, headed by its path from the root, holding that repo's usual lines, then one line for all: `1 repeat in 1 repo · 2 repos checked`, `No repeats · 3 repos checked · 1 repo failed` or `✓ No repeats · 2 repos checked`. A repo that fails prints its error in its block, and the others are still checked.
  - `--format github`: each file is prefixed with the repo's path, so annotations land on the right file.
  - `--format json`: `data.scope` is `changed`, or `paths` when paths are named; `data.repos` lists one entry per repo, `{"repo": "<path from the root>", "error": {"code", "message"} or null}` with the fields of a one-repo `data`; `data.totals` sums their counts and gives `repos`, and skipped paths are in `data.skipped_files`. The top-level `error` is the first failing repo's whenever the exit is neither 0 nor 1.
  - Exit: 1 when any repo found a repeat; otherwise the highest exit of a repo that failed; otherwise 0. Ctrl-C stops all of them, exit 130.
  - `--staged`, `--base`, `--lesson` and CI mode (`--ci`, or `CI` set) work in one repo only: at a root they are the root's error (SC003, or SC002 in a plain folder), and CI mode would run the command checks of every nested clone, which nobody reviewed for this root. A folder of a set-up outer repo that its index does not track counts as a root too.
- `--timeout <ms>` takes a whole number of milliseconds.
- A file `scar check` could not read is skipped and counted, never read: one that is not a regular file (a FIFO, a device), a link that leaves the repo, goes into the repo's git folder or into `.scarcheck`, an absolute link, a link scar cannot read or one with too many parts or links, a file the system will not open (permission denied, an I/O error), and a staged or committed file over 64 MB. A link that stays inside the repo is followed. Three more kinds of file are skipped and are counted only for a grep lesson whose `paths` match them (next item): a binary file, a file under `.scarcheck/` and a link into `.scarcheck`.
- **Counted skips.** A grep lesson with `paths` that match a file scar would otherwise skip counts that file as skipped, as it counts a FIFO, with one of three reasons: `is a binary file` (the file holds a NUL byte; cause "a binary file"), `is in .scarcheck` (a file under `.scarcheck/` that is not one of Scarcheck's own; it is counted unread; cause "in .scarcheck") and `links into .scarcheck` (cause "a link into .scarcheck"; the link's own path is matched, in the work tree and in a tree). A binary file is counted wherever the paths match it, `src/**` included. Each file counts once per run, and the lesson's `data.skipped` entry reads `<file> <reason>, so it was not read`. A grep lesson with no `paths` skips all three with no count, so a lesson for `console.log` does not fail CI on every image. The other check kinds do not change.
- **Scarcheck's own files** are never counted, for any lesson: the rules files scar compiles, `.scarcheck/.gitignore`, `.scarcheck/config.toml`, `.scarcheck/config.local.toml`, `.scarcheck/lessons/L-*.md`, `.scarcheck/lessons/.gitkeep`, and everything under `.scarcheck/state/` and `.scarcheck/cache/`. So a lesson with `paths: ["**/*.md"]` does not fail CI on `CLAUDE.md` or on a lesson file. The price: a lesson cannot check its own rules files or lesson files.
- **Accepted limits of counted skips.** A grep lesson with no `paths` still skips binary files, files in `.scarcheck` and links into it with no count. A lesson with broad paths (`src/**`) fails `--ci` on every binary file they match until its paths are narrowed or `--allow-skip` is given.
- One warning names the skipped files, in place of one warning per file: `! 2 files skipped (a link out of the repo, over 64 MB): a.js, dist/app.js`. The causes in brackets are the ones present, each once; the three above read `a binary file`, `in .scarcheck` and `a link into .scarcheck`. It names at most 5 files, then "and <n> more". With `--json`, `data.skipped_files` is a list of `{path, reason}` (the reason as scar words it, such as "is a link that leaves the repo" or "is over 64 MB"), and each lesson's `data.skipped` entries stay, one per lesson and file. `scar learn` and `scar lessons verify` keep their own warning, one per file a replay's check did not read: `<path> was not checked: it <reason>`. The three counted skips above show the same way (`run.sh was not checked: it is a binary file`), each with its own Why. For a binary file: "Scarcheck checks text files only; this one holds a NUL byte, and the lesson's paths name it." For a file in `.scarcheck`: "Scarcheck does not check files in .scarcheck; the lesson's paths name this one." A link into `.scarcheck` keeps the Why it has today.
- One check run reads each file once and runs every grep lesson that applies to it on that read. A file known by its content (a blob id in a tree, the device and inode in the work tree) is read once however many paths or links lead to it, and its findings go to every path.
- **Read cap.** A run reads at most 4 GB of distinct content. A tree run sums the blob sizes (link texts too) before any read and stops before the first one; a work-tree run stops before the read that would pass the cap. Either way it stops with SC002, exit 3, "Scarcheck stopped this check: it would read more than 4 GB", and shows no findings. A blob over 64 MB is skipped and counted from its size, without being read.
- **Findings cap.** A run keeps at most 100000 findings and 64 MB of their text, a line shared by findings counted once. Past either cap the rest are counted, not kept. Text output adds one line after the findings: "<N> more repeats not shown: Scarcheck keeps at most 100000 repeats and 64 MB of their lines per check". `--json` has `data.repeats_not_shown` (0 when none), and `--format github` annotates the kept findings. The count in the result line includes the ones not shown, and the exit code is 1 as for any finding. Allowed lines and `data.skipped` entries have caps of their own, 100000 of each and 64 MB of the allowed lines' reasons, the rest counted in `data.allowed_not_shown` and `data.skipped_not_shown` (0 when none).
- **Entry cap.** A run reads git's listings as a stream and keeps at most 1000000 entries and 100 MB of paths per listing, a tree's, the index's or a file list's, with `scar` under 200 MB. Past the entry cap, before the next entry is kept, it stops with SC002, exit 3, "Scarcheck stopped this check: git listed more than 1000000 entries", and shows no findings; past the path cap it stops the same way with "Scarcheck stopped this check: git listed more than 100 MB of paths". A repo with more than 1000000 files, or with more than 100 MB of paths, cannot use `--all`, `<paths>` or `--staged`; plain `scar check` and `--base` list only what a change touched. Git's own memory on a big index (about 435 MB at 2^20 entries, up to the 1 GB guard) is not `scar`'s to lower.
- In CI (`--ci`, or `CI` set), and when the command names a path, a counted skip fails the check unless `--allow-skip` is given: after the findings, one error, SC016, exit 1, "<n> files could not be checked", with the skip line as its cause. A run that names no path still only warns. When a counted file has one of the three reasons above, the Fix has the line "Narrow the paths of the lessons that name them, or allow skips: --allow-skip"; today's line stays for today's reasons. With a check that could not run (SC015), that error is the one shown and the skip line stays a warning.
- The CI step summary ends with one line for each note. A skip that fails the job reads "Failed: <skip line>"; the plain skip line is there when it does not (a warning, or `--allow-skip`). A check that cannot run reads "Failed: <lesson> could not run its <kind> check", or without "Failed: " under `--allow-skip`. Markdown in file names, rules and notes is escaped, so a name cannot add a link or a table cell of its own.
- If the index or a tree cannot be read, `scar check` stops with SC002, never a crash report: "git cannot read this repo's index" (Why "git says: <message>") or "git cannot list this repo's files". `scar check --staged` with a staged file whose object this clone lacks stops with SC012 "A staged file is not in this clone: <path>".
- A typed command that meets a state file or rules file the file layer refuses reads it as missing and warns once: "<file> was not read: it <reason>", with the line "Scarcheck read it as missing. Delete it or make it a regular file inside the repo." For a link the line is "Scarcheck read it as missing. Delete the link, then run this again." and the file named is the link part.
- `-q` prints only what needs you: repeats, and the warnings above.

```text
$ scar check --help
scar check - catch repeats of your lessons in code

Usage
  scar check [paths...] [flags]

Scope (default: files changed against HEAD)
  --staged            Staged content only, as pre-commit sees it
  --skip-unset        Only with --staged: in a repo that is not set
                      up, say so and exit 0 (a shared hooks folder)
  --base <ref>        Files changed since the merge base with <ref>
  --all               Every tracked file

Flags
  --lesson <id>       Only these lessons (repeatable)
  --fix               Apply the lesson's rewrite where it has one
  --ci                Strict: no prompts, every check kind, a check
                      that cannot run or a file that could not be
                      checked fails, annotations on GitHub
  --allow-skip        Warn instead of failing when a file was not
                      checked (a path you named, or any file in
                      CI) or, in CI, when a check cannot run
  --format <fmt>      text, json, github, sarif, junit
  --timeout <ms>      Per check (default 3000)

Allow one line on purpose
  // scar:allow L-131 <reason>      on the line or the line above

Examples
  scar check --staged
  scar check --ci --base origin/main
  scar check --lesson L-131 apps/web/src

Exit codes: 0 no repeats · 1 repeats found · 2 usage
            3 not initialized
```

Success:

```text
$ scar check --staged
✓ No repeats · 18 lessons · 6 staged files · 41ms
```

Repeat found (exit 1):

```text
$ scar check --staged
✗ L-131  API dates are UTC ISO strings. Parse with parseISO, never new Date(str).
  apps/web/src/invoices/due-date.ts:14:15
     13 │ export function dueLabel(invoice: Invoice) {
     14 │   const due = new Date(invoice.dueAt);
        │               ^^^^^^^^^^^^^^^^^^^^^^^
     15 │   return format(due, "d MMM");
  fix   parseISO(invoice.dueAt) · import { parseISO } from "date-fns"

✗ L-142  Use pnpm. Never npm or yarn in this repo.
  package-lock.json is staged, and this repo must not have it
  fix   git rm --cached package-lock.json && pnpm install

2 repeats in 2 files · 18 lessons · 6 staged files · 63ms
› Meant it? Put // scar:allow L-131 <reason> on the line above
```

At a workspace root, two set-up repos (exit 1):

```text
$ scar check
acme-storefront
✗ L-131  API dates are UTC ISO strings. Parse with parseISO, never new Date(str).
  src/invoices/due-date.ts:14:15
     14 │   const due = new Date(invoice.dueAt);
        │               ^^^^^^^^^^^^^^^^^^^^^^^
  fix   parseISO(invoice.dueAt)

1 repeat in 1 file · 18 lessons · 6 changed files · 63ms
› Meant it? Put // scar:allow L-131 <reason> on the line above
quasar
✓ No repeats · 4 lessons · 2 changed files · 29ms
1 repeat in 1 repo · 2 repos checked
```

At a workspace root, `--ci` is the root's error, with a line per set-up repo (exit 3):

```text
$ scar check --ci
✗ This repo is not set up for Scarcheck
  There is no .scarcheck/ in ~/dev/acmeco.
› scar -C acme-storefront check --ci
› scar -C quasar check --ci
  SC003 · exit 3
```

Large scope, while it runs:

```text
$ scar check --all
⠋ Checking 1,284 files against 18 lessons · 795 / 1,284
```

Error, shallow clone in CI:

```text
$ scar check --ci --base origin/main
✗ Cannot find origin/main in this clone
  The checkout is shallow (depth 1), so Scarcheck cannot work out
  which files this pull request changed.
› Set fetch-depth: 0 on actions/checkout, or run scar check --ci --all
  SC012 · exit 2
```

Error, a check cannot run (exit 1 in CI, a warning locally):

```text
$ scar check --ci --all
✗ L-097 could not run its command check
  "semgrep --error .": command not found
  In CI a check that cannot run counts as a failure.
› Install the tool or raise check.timeout_ms in .scarcheck/config.toml
› or allow skips: --allow-skip
  SC015 · exit 1
```

Error, files could not be checked in CI (exit 1):

```text
$ scar check --ci --base origin/main
✗ 2 files could not be checked
  2 files skipped (an absolute link, over 64 MB): a.js, big.js
› Make them regular files inside the repo, or allow skips: --allow-skip
  SC016 · exit 1
```

---

### scar compile

Write verified lessons into each agent's native rules file, inside a block Scarcheck owns, under a token budget.

**Synopsis** `scar compile [--target <name>...] [--dry-run] [--budget <tokens>] [--check] [--force]`

**Behaviour**

- Targets and their blocks:

  | Target | File | Block |
  |---|---|---|
  | claude-code | `CLAUDE.md` | `<!-- scarcheck:start v1 sha=… -->` to `<!-- scarcheck:end -->` |
  | codex | `AGENTS.md` | same markers |
  | cursor | `.cursor/rules/scarcheck.mdc` | whole file, front matter `alwaysApply: true`, scoped lessons get `globs` |
  | cline | `.clinerules/scarcheck.md` | whole file |
  | copilot | `.github/copilot-instructions.md` | same markers as CLAUDE.md |

- In: verified lessons whose scope covers this repo (repo, org, your personal ones). Held back: drafts, conflicts, lessons with a failing check, and stale lessons whose premise changed (L-088 says Node 18; `.nvmrc` now says 22). Stale lessons that are only inactive stay until their review date.
- Budget: default 1,500 tokens per file, counted with a BPE tokenizer (within 5% across vendors). Over budget, lessons are ranked by repeats caught in 90 days, then scope (repo before org before personal), then age; the lowest leave the text but keep their checks and guards.
- Each block carries the SHA of what Scarcheck wrote. If the block changed since, compile skips that file and says why (SC020); `--force` overwrites.
- A symlinked rules file (one file shared by two agents) is written once.
- A rules file that cannot be read is left alone (SC020). CRLF files are written back as CRLF. Markers count only at the start of a line; a file with two blocks (a bad merge) or an end marker without a start is a hand edit, and `--force` leaves exactly one block.
- `--check` writes nothing and exits 1 if any target is out of date; use it in CI.
- A hidden character in the config's `repo` value, which goes into the repo's own block, is SC001, exit 2, "The repo name in .scarcheck/config.toml holds a hidden character (<where>)", Fix "Set repo in .scarcheck/config.toml to plain text, then scar compile". Config and lesson text pass through one line each, so no value can end a block or add a line outside it.

**Into a workspace.** This holds for `scar compile`, `scar compile --check`, and `scar learn --compile`.

- The workspace of a repo is the git work tree that holds the repo's home: the walk of [section 2](#2-install-files-and-state) from the folder above the home (for a worktree, above its main checkout). `~/dev/acmeco` for `~/dev/acmeco/acme-storefront`. A repo whose home is in no other work tree has none.
- Only a local-only repo writes into its workspace: git ignores its `.scarcheck/config.toml` (`scar init --local`, or `.scarcheck/` in `.git/info/exclude`) and tracks no file under `.scarcheck/`. A repo that tracks or shares its config, even one not committed yet, writes its own files, as before, so a cloned repo someone else controls cannot write into the workspace's files.
- A local-only repo in a workspace `W` writes `W/CLAUDE.md`, `W/AGENTS.md` and the other targets under `W`, never its own; its own `CLAUDE.md` and `AGENTS.md` stay byte for byte.
- Each repo writes its own block, marked `<!-- scarcheck:start v1 sha=<12 hex> repo=<rel> -->` and `<!-- scarcheck:end repo=<rel> -->`, where `<rel>` is the home's path from `W`. Its first line says `Scarcheck lessons for <rel>/. Their paths are inside that folder.` A compile replaces only its own block: `W`'s own unnamed block (when `W` is set up too) and other repos' blocks stay byte for byte. A hand-edited named block is SC020 for that block only, and the other files are still written. A marker counts only when its whole line is one.
- A `<rel>` that holds anything but ASCII letters, digits, `.`, `_`, `-` and `/`, or holds `--`, is SC001, exit 2, "The repo's path cannot name a block: <rel>", Fix "Set compile.targets = [] or move the repo", and nothing is written.
- The budget is per repo, as before.
- Workspace files are named by their full path, so a write there is never a surprise; a repo that writes its own files names them relative to the repo. `scar hooks status` names them the same way.

```text
$ scar compile --help
scar compile - write lessons into every agent's rules file

Usage
  scar compile [flags]

Writes verified lessons into each target, inside a block that
Scarcheck owns. Text outside the block is never touched. Drafts,
conflicts and failing lessons are held back. Over budget, the
lowest-ranked lessons leave the text but keep their checks.

Flags
  --target <name>     Only this target (repeatable): claude-code,
                      codex, cursor, cline, copilot
  --dry-run           Show what would change, write nothing
  --budget <tokens>   Per file (default 1500)
  --check             Exit 1 if a rules file is out of date (CI)
  --force             Overwrite hand edits inside the block

Examples
  scar compile
  scar compile --dry-run --budget 1000
  scar compile --check

Exit codes: 0 ok · 1 out of date or a hand edit · 2 usage
            3 not initialized
```

Success, after a `git pull` brought Sam Chen's edit to L-131 and Taylor Kim's new L-140:

```text
$ scar compile
  target                           lessons  change   tokens
✓ CLAUDE.md                        18       ~1        1,212
✓ AGENTS.md                        18       ~1        1,212
✓ .cursor/rules/scarcheck.mdc       18       ~1        1,240
✓ .clinerules/scarcheck.md          18       ~1        1,212
✓ .github/copilot-instructions.md  18       ~1        1,198
! Held back L-140 conflicts with L-142 · scar review
5 files written · budget 1,212 / 1,500 · 38ms
```

`+` added, `~` changed, `-` removed, per file.

A local-only repo in the workspace `~/dev/acmeco`:

```text
$ scar compile
  target                           lessons  change   tokens
✓ ~/dev/acmeco/CLAUDE.md           1        +1           76
✓ ~/dev/acmeco/AGENTS.md           1        +1           76
2 files written · budget 76 / 1,500 · 42ms
```

Its block in `~/dev/acmeco/CLAUDE.md`, next to the workspace's own text and other repos' blocks:

```markdown
<!-- scarcheck:start v1 sha=c988304b0df0 repo=acme-storefront -->
Scarcheck lessons for acme-storefront/. Their paths are inside that folder.
<!-- Managed by scar compile. Edit acme-storefront/.scarcheck/lessons/, not this block. -->
Each one has a check that runs in pre-commit and CI.

- **L-001** Parse API dates with parseISO, never new Date(str). Fix: parseISO(str)
<!-- scarcheck:end repo=acme-storefront -->
```

Dry run:

```text
$ scar compile --dry-run
~ L-131  in 5 files   fix text edited by Sam Chen, 2 h ago
⇄ L-140  held back    conflicts with L-142 · scar review
Nothing written (dry run) · 5 files would change · 1,212 / 1,500 tokens
```

Over budget:

```text
$ scar compile --dry-run --budget 1000
! Over budget: 18 lessons need 1,212 tokens, the budget is 1,000
  Kept 15 by rank. These leave the text and keep their checks:
  L-104  Run tests with TZ=UTC.  4 caught · org
  +2 with no repeats in 90 days (-v lists them)
Nothing written (dry run)
```

Error, the block was edited by hand (exit 1):

```text
$ scar compile
✓ AGENTS.md                        18       ~1        1,212
✓ .cursor/rules/scarcheck.mdc       18       ~1        1,240
✓ .clinerules/scarcheck.md          18       ~1        1,212
✓ .github/copilot-instructions.md  18       ~1        1,198
✗ CLAUDE.md: the Scarcheck block was edited by hand
  Lines 41-43 changed after the last compile on Oct 23. Compiling
  would overwrite that edit, so CLAUDE.md was skipped.
› Move your text above the scarcheck:start line, then scar compile
› Make it a lesson: scar learn --rule "..." · drop it: scar compile --force
  SC020 · exit 1
```

---

### scar lessons

List, inspect and manage lessons.

**Synopsis** `scar lessons ls [filters]`, `scar lessons show <id>`, `scar lessons edit <id>`, `scar lessons verify <id> [--commit <sha> | --search-history]`, `scar lessons archive <id> --reason "<text>"`, `scar lessons restore <id>`, `scar lessons export [--format json|jsonl|md]`, `scar lessons import <file> [--scope <scope>]`

**Behaviour**

- `ls` lists lessons that apply in this repo: needs-attention first (conflict, failing, stale, draft), then by repeats caught. Filters: `--state`, `--scope`, `--repo`, `--by`, `--sort caught|recent|id`, `--all` for the whole workspace.
- `show` prints rule, why, fix, checks with where they run, proof, evidence, catches and provenance.
- `edit` copies the lesson to a temp file and opens `$VISUAL`, then `$EDITOR`, then `git config core.editor`, then `vi`. GUI editors need a wait flag (`code --wait`); scar adds it for known editors. On save it validates the front matter; the real file changes only if valid. If checks changed it verifies again; a lesson that no longer verifies becomes a draft, after asking.
- `verify` repeats the replay. It prints each check before the replay, a `command` check with its command (`✓ Check       command pnpm test`), so you see what runs; after a passing replay it asks the trust question of [scar learn](#scar-learn) for a command not trusted on this machine yet, and only a yes at the terminal, outside an agent shell, records it. `--search-history` walks up to 500 commits back for a pair where the check failed and then passed, so a draft (or an imported lesson) can earn evidence from history you already have.
- `archive` takes a lesson out of rules files and stops its checks. Nothing is deleted. `restore` undoes it.
- `export` writes to stdout. `import` reads an export or a lesson pack URL. Imports always arrive as drafts: evidence from another repo does not prove anything here.
- **Lesson caps.** Scarcheck reads at most 1000 lesson files and 8 MB of lessons from `.scarcheck/lessons`, and each lesson file keeps its 256 KB limit. Archived lessons are files there and count. Past either cap it reads none (SC020, exit 1; a hook run treats it as a broken lesson file: it checks nothing and exits 0, or 2 for `pre-tool-use` with `guards.fail = "closed"`). The count and the sizes come from the folder listing, so a folder past a cap is refused before any lesson is read; the bytes actually read are summed too, so a file that grows after the listing cannot pass 8 MB. Everything that adds a lesson file checks for room first and writes nothing when there is none: `scar learn` before its prompt, the draft import of `scar init` (all found rules or none), and a sync pull (no lesson file is written when the pull would pass a cap). Saving a lesson that replaces its file checks only the 8 MB. Personal lessons in the home folder are outside the caps.
- **Listing cap.** A folder with more than 10000 entries is refused with "<folder> cannot be read: holds more than 10000 entries", without reading the rest. This covers `.scarcheck/lessons`, `.github/workflows` in `scar hooks status`, and the workspace scan, which skips such a folder as it skips one it cannot read.

```text
$ scar lessons --help
scar lessons - list, show and manage lessons

Usage
  scar lessons <subcommand> [flags]

Subcommands
  ls                  Lessons that apply here
  show <id>           Rule, checks, proof, evidence, catches
  edit <id>           Open in $EDITOR, validate, verify again
  verify <id>         Replay the check against history
  archive <id>        Out of rules files, checks stop
  restore <id>        Undo an archive
  export              JSON, JSONL or Markdown on stdout
  import <file>       From an export or a lesson pack, as drafts

ls filters
  --state <state>     verified, draft, stale, conflict, failing,
                      archived (repeatable)
  --scope <scope>     repo, org, personal
  --by <email>        Learned by
  --sort <key>        caught (default), recent, id

Examples
  scar lessons ls --state stale --state conflict
  scar lessons show L-142
  scar lessons verify L-145 --search-history
  scar lessons export --format json > lessons.json

Exit codes: 0 ok · 1 verify failed · 2 usage or unknown id
            3 not initialized
```

Success, `ls`:

```text
$ scar lessons ls
ID     STATE       SCOPE     CAUGHT  RULE
L-140  ⇄ conflict  acme/web       0  Use yarn workspaces for new packages.
L-145  ○ draft     personal       -  Don't add comments that restate the code.
L-131  ✓ verified  org           14  API dates are UTC ISO strings. Parse with…
L-142  ✓ verified  acme/web       7  Use pnpm. Never npm or yarn in this repo.
L-119  ✓ verified  org            6  Read feature flags through flags.get()…
L-104  ✓ verified  org            4  Run tests with TZ=UTC. Local timezone…
…      14 more verified
20 apply here · 18 verified · 1 conflict · 1 draft
› scar lessons ls --all for every repo in Acme
```

`show`:

```text
$ scar lessons show L-142
L-142 · ✓ verified · repo acme/web
Use pnpm. Never npm or yarn in this repo.

why       The repo is a pnpm workspace. npm writes a lockfile
          pnpm ignores, so CI installs different versions.
fix       pnpm add <pkg> --filter <app>
checks    file-absent    package-lock.json, yarn.lock  pre-commit, CI
guard     block-command  ^(npm (i|install)|yarn add)\b  Claude Code, Codex
proof     ✗ a41f9e2^ fails · ✓ a41f9e2 passes · verified Oct 21
evidence  commit a41f9e2 fix: use pnpm, drop package-lock.json
          Claude Code session 7f3c, turn 12
caught    7 repeats · last 1 h ago, Codex on laptop-2
by        Alex Rivera, Oct 21 · review after 2027-01-23
file      .scarcheck/lessons/L-142.md
```

`edit`:

```text
$ scar lessons edit L-142
› Opening L-142 in code --wait. Close the tab to continue.
✓ Saved L-142 · changed: fix
✓ Checks unchanged, still verified
› scar compile to update 5 rules files
```

`edit` with invalid front matter:

```text
$ scar lessons edit L-142
✗ L-142 has invalid front matter, so the lesson was not changed
  Line 12: file-absent needs a list of paths, it got a single string.
  Your edit is kept in .scarcheck/state/edits/L-142.md.
? Open it again to fix? [Y/n]
```

`archive`, `export`, `import`:

```text
$ scar lessons archive L-088 --reason ".nvmrc is 22 now"
✓ Archived L-088 Only use Node 18 APIs. No fetch duplex streams.
  Leaves rules files at the next compile, checks stop.
› Undo: scar lessons restore L-088
$ scar lessons export --format json > acme-api-lessons.json
✓ Exported 9 lessons · 7 verified, 1 draft, 1 archived · 6.4 KB
$ scar lessons import prisma-lessons.json
✓ Read pack prisma · 4 lessons
✓ 1 already covered here by L-138, skipped
✓ 3 imported as drafts · drafts never reach rules files
› Find evidence in your history: scar lessons verify --state draft --search-history
```

Error, unknown id:

```text
$ scar lessons show L-412
✗ No lesson L-412 in acme/web
  The highest id is L-145. Archived lessons need --state archived.
› Did you mean L-142? scar lessons show L-142
  SC013 · exit 2
```

---

### scar review

Work through the queue: conflicts, stale lessons, drafts and failing checks. Full-screen in an interactive terminal (alternate screen, restored on quit). Without one, `--list` prints the queue and `scar review resolve` acts on one item.

**Synopsis** `scar review [<id>] [--kind conflict|stale|draft|failing]`, `scar review --list`, `scar review resolve <id> (--keep <id> | --scope-both | --merge | --renew | --archive) [--reason "<text>"]`

**Behaviour**

- Queue order: conflicts, failing, stale, drafts; oldest first within a kind. Default scope: this repo; `--all` for every set-up repo in the workspace.
- Conflict detection is static and local: two lessons conflict when one check requires what another forbids on overlapping paths (L-140 needs `yarn.lock`, L-142 forbids it), or when their rules name the same tool with opposite verbs. Until resolved, the established lesson stays in force and the newer one is held back.
- Conflict actions: keep one (the other is archived with your reason), scope both (narrow each by path or repo so they no longer overlap; both verify again), merge (one lesson with both evidence sets; it verifies again and stays a draft until it does).
- Stale actions: renew (review date +90 days), edit, archive. Draft actions: verify (pick a commit or search history), edit, archive.
- Every decision can be undone: `u` in the queue for 10 seconds, later with `scar lessons restore`.
- After each decision: recompile affected targets.

```text
$ scar review --help
scar review - work through conflicts, stale lessons and drafts

Usage
  scar review [<id>] [flags]
  scar review resolve <id> <action> [--reason "<text>"]

Opens a full-screen queue in an interactive terminal. Without
one, use --list and resolve.

Flags
  --kind <kind>    conflict, stale, draft, failing (repeatable)
  --list           Print the queue and exit

Actions (resolve)
  --keep <id>  --scope-both  --merge  --renew  --archive

Keys
  ↑ ↓ j k   move             enter   details
  1 2       keep 1 or 2      s       scope both
  m         merge            e       edit in $EDITOR
  r         renew 90 days    a       archive
  v         verify           n       skip
  u         undo             ?       all keys      q  quit

Exit codes: 0 ok · 2 usage or no terminal
```

Success, the queue (full screen, 3 items):

```text
 Review · 3 in acme/web              ⇄ 1 conflict  ! 1 stale  ○ 1 draft
 ──────────────────────────────────────────────────────────────────────
 ▸ ⇄ L-140 vs L-142    conflict   Taylor Kim · 12 min ago
   ! L-088             stale      acme/api · .nvmrc is now 22
   ○ L-145             draft      acme/web · needs a check
 ──────────────────────────────────────────────────────────────────────
 1  L-142  Use pnpm. Never npm or yarn in this repo.
           Alex Rivera · Oct 21 · ✓ verified · 7 caught
 2  L-140  Use yarn workspaces for new packages.
           Taylor Kim · 12 min ago · ✗ check failing on HEAD, no yarn.lock
 Why: L-140 needs yarn.lock, L-142 forbids it. Both cover acme/web.
 Until you decide, L-142 stays in force and L-140 is held back.

 1 keep L-142  2 keep L-140  s scope both  m merge  e edit  n skip
 ↑↓ move · enter details · u undo · ? keys · q quit
```

After pressing `1`, the status line in the queue reads `✓ Kept L-142. Archived L-140: "conflicts with L-142, the repo uses pnpm" · u undoes it for 10 s`. On `q` the screen closes and this stays in the scrollback:

```text
$ scar review
✓ Reviewed 1 of 3 · kept L-142, archived L-140 · 2 left
  5 rules files recompiled
› Undo: scar lessons restore L-140
```

No interactive terminal (exit 2): `✗ scar review needs an interactive terminal` / `stdin is not a TTY (CI or a pipe).` / `› scar review --list, then scar review resolve <id> --keep <id>`.

---

### scar hooks

Install, inspect and remove the hooks that make lessons enforceable: agent hooks for Claude Code and Codex, a pre-commit hook and a CI workflow. Details of what each agent hook does: [section 7](#7-agent-hooks-claude-code-and-codex). Pre-commit and CI files: [section 8](#8-pre-commit-and-ci).

**Synopsis** `scar hooks install [claude-code|codex|pre-commit|ci|all]... [--scope project|user|local] [--dry-run] [--statusline] [--absolute-path]`, `scar hooks status`, `scar hooks uninstall [<target>...]`, `scar hooks test <target> [--event <event>] [--command "<cmd>"] [--file <path>]`

**Behaviour**

- `claude-code` writes to `.claude/settings.json` (project, committed, default), `~/.claude/settings.json` (`--scope user`) or `.claude/settings.local.json` (`--scope local`). Existing hooks are kept. Entries are recognised on uninstall by their `scar hook claude-code` command.
- `codex` writes `~/.codex/hooks.json` (`--scope user`, default) or `<repo>/.codex/hooks.json` (`--scope project`), same shape as Claude Code's hooks; see [section 7](#codex-codexhooksjson). Existing hooks are kept.
- `ci` is not built yet: `scar hooks install ci` says so and exits 2, and `scar init --hooks` skips it with a warning. Add `scar check --ci` to your workflow by hand (section 8).
- Uninstall restores a file byte for byte when it is unchanged since install (deleting it if install created it); otherwise it removes only Scarcheck's entries, recognised by their exact `scar hook <agent> <event>` command. In `.husky/pre-commit` only the exact line scar added is removed.
- `pre-commit` detects husky, lefthook and the pre-commit framework and writes to whichever is in use; otherwise `.git/hooks/pre-commit`, chaining an existing hook. In a global `core.hooksPath` (one folder for many repos) the script runs `scar check --staged --skip-unset`, so a repo with no Scarcheck commits; in a repo's own hooks folder it keeps `scar check --staged` ([section 8](#8-pre-commit-and-ci)). Install replaces an older script of its own (found by its mark) with the right one.
- **At a workspace root** (a folder with no home where the scan finds a set-up repo), `scar hooks install claude-code --scope local` and `scar hooks uninstall claude-code --scope local` work on the root's `.claude/settings.local.json`, the file Claude Code reads for a session started there (the git top's, or the folder's own outside git). The file is written only when git ignores it (`git check-ignore`); otherwise nothing is written, SC041, exit 1, "git does not ignore .claude/settings.local.json here, so Scarcheck would add a file your team sees", Fix "Add .claude/settings.local.json to .git/info/exclude, then run this again". A `.claude` that is a link is refused. The signed backup goes to `hook-backups/` in the config folder, since the root has no `.scarcheck/state`. The self-test sends one allowed command with the root as `cwd`. Every other target, scope or subcommand at a root keeps the root's error ([section 2](#2-install-files-and-state)).
- **In a linked worktree**, `--scope local` for `claude-code` (install, status and uninstall) uses the main checkout's `.claude/settings.local.json`, the file worktree sessions run, with the same `check-ignore` test there; `--scope project` stays the worktree's own tracked file. Worktree sessions need no install of their own, and install never writes a worktree's own local file: Claude Code runs it as well as the main checkout's, so the hooks would run twice.
- `status` names the rules files of a local-only repo in a workspace by their full path, as `scar compile` does.
- `status` shows one more line when the logs hold `hook_error` events from the last 7 days: `hook errors  <n> in the last 7 days · last <ago> (<agent>): <detail>`, the detail through `visible`. With none, there is no line. In `--json`, `data.hook_errors` is `{"count": <n>}`, with a `last` object (`at`, `agent`, `detail`) when `n` is over 0.
- `ci` writes `.github/workflows/scarcheck.yml` on GitHub, otherwise prints a shell snippet.
- After installing, a self-test sends a fake event through the hook and reports the result and latency.
- `--absolute-path` pins the full path of `scar` in the hook command, for agents started from GUI apps whose `PATH` lacks it.
- `test` is not built yet: `scar hooks test` says so and exits 2. The sample under "Trying it without an agent" is the intended output, not what the command prints today.

```text
$ scar hooks --help
scar hooks - install agent, pre-commit and CI hooks

Usage
  scar hooks install [targets...] [flags]
  scar hooks status
  scar hooks uninstall [targets...]
  scar hooks test <target>   Not built yet

Targets
  claude-code   .claude/settings.json: SessionStart, UserPromptSubmit,
                PreToolUse, PostToolUse, Stop
  codex         ~/.codex/hooks.json: the same five events;
                trust them once in Codex with /hooks
  pre-commit    husky, lefthook, pre-commit or .git/hooks
  ci            .github/workflows/scarcheck.yml, or a snippet

Flags
  --scope <s>        claude-code: project (default), user, local
                     codex: user (default), project
  --dry-run          Print the change, write nothing
  --statusline       claude-code: caught repeats in the status line
  --absolute-path    Pin the full path of scar in hook commands

Examples
  scar hooks install claude-code codex
  scar hooks install ci --dry-run

Exit codes: 0 ok · 1 could not write safely · 2 usage
```

Success:

```text
$ scar hooks install claude-code
✓ .claude/settings.json · added 5 hooks, kept your 2
  SessionStart, UserPromptSubmit, PreToolUse, PostToolUse, Stop
✓ Self-test · blocks "SCAR_ALLOW=L-000 git commit" in 9ms · allows "echo scarcheck" in 6ms
! Open Claude Code sessions load hooks at start. Restart them, or run /hooks.
› Commit .claude/settings.json so your team gets the same hooks
```

At a workspace root, local hooks for sessions started there:

```text
$ scar -C ~/dev/acmeco hooks install claude-code --scope local
✓ .claude/settings.local.json · added 5 hooks, kept your 0
  SessionStart, UserPromptSubmit, PreToolUse, PostToolUse, Stop
✓ Self-test · allows "echo scarcheck" in 6ms
! Open Claude Code sessions load hooks at start. Restart them, or run /hooks.
```

`status`:

```text
$ scar hooks status
claude-code  ✓ on   .claude/settings.json · 5 hooks · last ran 3 min ago
codex        ✓ on   ~/.codex/hooks.json · 5 hooks · last ran 1 h ago
pre-commit   ✓ on   .husky/pre-commit
ci           ! off  no workflow runs scar check · scar hooks install ci
cursor       - n/a  rules file only, no tool hooks yet
p95, last 200 calls: PreToolUse 11ms · UserPromptSubmit 7ms · SessionStart 18ms
```

Error, the settings file does not parse (exit 1):

```text
$ scar hooks install claude-code
✗ .claude/settings.json is not valid JSON, so it was not changed
  Line 14, column 5: a trailing comma after the "PostToolUse" array.
› Remove the comma and run this again, or paste the block by hand:
  scar hooks install claude-code --dry-run
  SC041 · exit 1
```

---

### scar doctor

Find setup problems and say how to fix each one. Changes nothing unless `--fix`, which applies only the fixes it lists as safe.

**Synopsis** `scar doctor [--fix [-y]] [--report]`

> As built (v0.1): `--fix` applies two fixes, then runs the checks again and prints them. Rules files behind the lessons: it runs `scar compile`. No agent or commit hook: it runs `scar hooks install claude-code --scope project` after a yes at a terminal, or with `--yes`; otherwise it prints that command and installs nothing. Every other finding keeps its fix line for you to run. It never edits a lesson. `--report` is not built yet (SC001, exit 2).

**Checks** install and version; `scar` on `PATH` as agents see it (a non-login shell with the minimal environment GUI apps get); git version and history depth; config validity; lessons parse and ids are unique; rules files match the last compile; hooks installed per agent and their p95 latency; check tools present (`semgrep` when a lesson needs it).

`--report` writes a redacted report (home folder replaced with `~`, no lesson text, no file contents) to `~/.cache/scarcheck/` for a bug report. Nothing is uploaded.

```text
$ scar doctor --help
scar doctor - find setup problems and fix them

Usage
  scar doctor [flags]

Checks the binary, PATH as your agents see it, git, config,
lessons, rules files, hooks and their latency and check tools.
Changes nothing unless --fix.

Flags
  --fix        Apply the safe fixes, then check again: compile
               stale rules files; install the Claude Code hooks
               in the project after a yes. Never edits lessons.
  -y, --yes    With --fix: install the hooks without asking
  --report     Write a redacted report file for a bug report.
               Nothing is uploaded. Not built yet

Exit codes: 0 no problems · 1 problems found · 3 not initialized
```

Success:

```text
$ scar doctor
scarcheck 0.9.2 · macOS 15.1 arm64 · ~/acme/web
✓ install    /opt/homebrew/bin/scar · on PATH in non-login shells
✓ git        2.47.1 · full history
✓ config     .scarcheck/config.toml valid
✓ lessons    20 parsed · ids unique · 21 checks compile
✓ rules      5 files match the last compile
✓ hooks      Claude Code 5/5 · Codex 4/4 · pre-commit · CI
✓ latency    PreToolUse p95 11ms (budget 50ms)
No problems · 7 checks · 0.4s
```

Problems found (exit 1):

```text
$ scar doctor
scarcheck 0.9.2 · macOS 15.1 arm64 · ~/acme/web
✗ codex      Codex cannot find scar: its PATH has no /opt/homebrew/bin
             Codex hooks fail open, so nothing is blocked there.
! rules      AGENTS.md is 1 lesson behind the last compile
✓ 5 more checks passed
1 problem, 1 warning. 2 safe fixes, applied by scar doctor --fix:
› scar hooks install codex --absolute-path  pins /opt/homebrew/bin/scar
› scar compile --target codex               rewrites the AGENTS.md block
```

---

### scar status

One screen: what applies here, what was caught, what needs you. `scar status -q` prints only the items that need you, and nothing when there are none, so it fits a shell prompt or a `cd` hook.

**Synopsis** `scar status [-q] [--json]`

> As built (v0.1): offline only, see `cli/README.md`. No branch on the first line, catches are this repo's total, and the rules line has no token budget.

```text
$ scar status --help
scar status - what applies here, what was caught, what needs you

Usage
  scar status [flags]

Flags
  -q, --quiet    Only items that need you; nothing if none
  --json         Machine-readable

Exit codes: 0 ok · 3 not initialized
```

Success:

```text
$ scar status
acme/web · main
lessons  20 apply here · ✓ 18 verified · ⇄ 1 conflict · ○ 1 draft
caught   12 repeats here in 30 days
rules    5 files up to date · 1,212 / 1,500 tokens
hooks    ✓ Claude Code · ✓ Codex · ✓ pre-commit · ! CI off
! 1 needs you: L-140 conflicts with L-142 · scar review
```

Error, not set up (exit 3):

```text
$ scar status
✗ This repo is not set up for Scarcheck
  There is no .scarcheck/ in ~/dotfiles.
› scar init, or -C <dir> to a repo that is set up
  SC003 · exit 3
```

---

### scar config

Read and change settings in three files.

**Synopsis** `scar config list [--scope <s>] [--all]`, `scar config get <key>`, `scar config set <key> <value> [--scope <s>]`, `scar config unset <key> [--scope <s>]`, `scar config edit [--scope <s>]`, `scar config path`

| Key | Default | Does |
|---|---|---|
| `compile.targets` | detected | Rules files to write |
| `compile.budget` | `1500` | Tokens per rules file |
| `check.timeout_ms` | `3000` | Per check, per file set |
| `check.precommit_commands` | `false` | Run `command` checks in pre-commit too |
| `hooks.suggest` | `"on"` | Lesson suggestions from agent hooks; `"off"` |
| `hooks.quiet` | `false` | Blocks only: no suggestions, no edit feedback (not built yet) |
| `hooks.digest_budget` | `400` | Tokens for the SessionStart digest (not built yet; fixed at 400) |
| `hooks.notify` | `"none"` | `"os"` adds a desktop notification for suggestions (not built yet) |
| `guards.fail` | `"open"` | `"closed"` blocks on internal errors |
| `guards.agent_allow` | `false` | Let agents name `SCAR_ALLOW` and drop the agent markers in their own commands. Honored only when `.scarcheck/config.toml` sets it, git tracks that file at `HEAD` in the repo's own work tree, and the file is byte for byte that blob (read from the object database, so an index bit cannot hide an edit). `config.local.toml`, an untracked or changed `config.toml` (so every local-only repo) and a worktree's borrowed home never turn it on |
| `learn.drafter` | `"heuristic"` | `"claude-code"` or `"codex"` words rules with your local agent |
| `review.after_days` | `90` | Default review date for new lessons |

```text
$ scar config --help
scar config - read and change settings

Usage
  scar config list [--scope <s>] [--all]
  scar config get <key>
  scar config set <key> <value> [--scope <s>]
  scar config unset <key> [--scope <s>]
  scar config edit [--scope <s>]
  scar config path

Scopes, lowest priority first
  user    ~/.config/scarcheck/config.toml
  repo    .scarcheck/config.toml (default, committed)
  local   .scarcheck/config.local.toml (git-ignored)
Environment variables and flags override all three.

Examples
  scar config set compile.budget 1200
  scar config set hooks.quiet true --scope local
  scar config get compile.targets

Exit codes: 0 ok · 2 unknown key or bad value · 3 not initialized
```

Success:

```text
$ scar config set compile.budget 1200
✓ compile.budget = 1200 in .scarcheck/config.toml · was 1500
! L-104 would leave the rules text at the next compile · its checks stay
› scar compile to apply
```

Error, unknown key (exit 2):

```text
$ scar config set hooks.sugest off
✗ Unknown setting hooks.sugest
› Did you mean hooks.suggest? It takes "on" or "off".
› Every setting: scar config list --all
  SC001 · exit 2
```

The repo config file, `.scarcheck/config.toml`, as `scar init` writes it (`repo` is the origin's slug, or the folder's name):

```toml
# Scarcheck config. Docs: scar config --help
version = 1
repo = "acme/web"

[compile]
targets = ["claude-code", "codex", "cursor", "cline", "copilot"]
budget = 1500          # tokens for the lessons block in each rules file

[check]
timeout_ms = 3000      # per command check
precommit_commands = false

[hooks]
suggest = "on"         # "off" stops lesson suggestions at the end of agent turns

[guards]
fail = "open"          # "closed" blocks agent commands when scar cannot check them
agent_allow = false
```

`scar init --local` writes the same file, with `targets` set to the detected targets inside a workspace and `[]` outside one, and git ignores it. Which config a command reads: the home's ([section 2](#2-install-files-and-state)), `config.toml` and then `config.local.toml` over it; a linked worktree reads its main checkout's. Agents cannot change either file with their file tools ([section 7](#protections)).

---

### Small commands

| Command | Does |
|---|---|
| `scar completion <shell>` | Shell completion script for zsh, bash, fish, powershell |
| `scar version` | Same as `-V`, plus build date and commit |
| `scar hook <agent> <event>` | Called by agents, not people. Reads the event on stdin, speaks the agent's protocol. See section 7 |
| `scar statusline claude-code` | One line for the Claude Code status line: `scar 18 lessons · 1 caught this session` |

## 7. Agent hooks: Claude Code and Codex

Rules files are advisory: agents read them, then forget them after compaction or ignore them. Hooks are where a lesson stops being advice. Scarcheck uses them for five jobs:

| Job | Claude Code event | Codex | Who sees it |
|---|---|---|---|
| Inject a short digest of lessons after compaction, or when no rules file the agent loads holds them | `SessionStart` | `SessionStart` | Agent |
| Honour `scar:allow` typed by the human, restate a lesson the human repeats | `UserPromptSubmit` | `UserPromptSubmit` | Agent, only when it matters |
| Block a guarded command or a forbidden file before it runs; refuse edits of `.scarcheck/state/` and of Scarcheck's config | `PreToolUse` on `Bash`, `Write`, `Edit`, `MultiEdit` | `PreToolUse` on `Bash`, `apply_patch` | Agent and human |
| Feed back a repeat right after an edit, remember which files the session edited | `PostToolUse` on `Edit`, `MultiEdit`, `Write` | `PostToolUse` on `apply_patch` | Agent and human |
| Find corrections in the transcript, offer one lesson candidate when the session has evidence | `Stop` | `Stop` | Human |

### Which repo judges a call

A session can start at a workspace root, inside a nested repo, or in a worktree, and edit files anywhere. A call reads the input; a `PreToolUse` call then runs the [protections](#protections) (no git process, no lesson read); then the call looks up the repos and loads their lessons.

| Event, tool | Judged by |
|---|---|
| `PreToolUse` and `PostToolUse`, file tools | Each named path's own repo ([section 2](#2-install-files-and-state)), with paths relative to that repo, wherever the session started. At most 8 work trees per call get lessons; the protections run on every path |
| `PreToolUse`, shell tools | The `cwd`'s repo |
| `UserPromptSubmit` | The `cwd`'s repo; `scar:allow` also reaches the repos where this session was blocked |
| `Stop` | The `cwd`'s repo only; at a `cwd` with no home, nothing |
| `SessionStart` | The `cwd`'s repo; at a `cwd` with no home, see [Session start](#session-start-sessionstart) |

A relative tool path is joined to the `cwd`, then resolved. Each repo judged gets the run in its `state/hooks.jsonl`, and the files a session edits go to that work tree's session folder. A repo's broken lesson file or config is that repo's hook error: it is logged there, fails closed only when that repo sets `guards.fail = "closed"`, and never switches off the protections or another repo's lessons. A call where no path and no `cwd` has a home starts no git process and reads no lesson.

The session record in the config folder ([section 2](#2-install-files-and-state)) notes the work trees a session edited and the lessons that blocked it, each line signed with the allow key. It is never a grant: each home it names is opened with the full repo check, at most 8 per call.

### The block (PreToolUse)

The agent asks to run `npm install dayjs` in acme/web. The hook matches L-142's guard, exits 2, and writes this to stderr. Claude Code cancels the call and hands the text to the agent. The text is for the agent: imperative, six lines, the exact command to run instead, and the only legitimate way past it.

```text
Scarcheck blocked this command. Lesson L-142 (verified, acme/web):
Use pnpm. Never npm or yarn in this repo.
Blocked: npm install dayjs
Instead: pnpm add dayjs
Why: npm writes package-lock.json, which pnpm ignores, so CI installs different versions.
Do not retry it another way. If the user wants an exception, they can reply: scar:allow L-142 <reason>
```

`Instead` comes from the guard's `instead` template; `{args}` is the rest of the command after the match. The second block of the same lesson in a session is one line: `Scarcheck blocked this again: L-142. Use pnpm add dayjs.`

When the lesson's repo is not the `cwd`'s (a session at a workspace root writes into a nested repo), the block names the repo by its path from the `cwd`, and the allow line gives the form that names it:

```text
Scarcheck blocked this file write. Lesson L-142 (acme-storefront):
Use pnpm. Never npm or yarn in this repo.
Blocked: write package-lock.json
Why: npm writes package-lock.json, which pnpm ignores, so CI installs different versions.
Do not retry it another way. If the user wants an exception, they can reply: scar:allow acme-storefront/L-142 <reason>
```

Its second block reads `Scarcheck blocked this again: L-142 (acme-storefront). Use pnpm. Never npm or yarn in this repo.` A repo path that holds a blank cannot be typed in `scar:allow`, so that block says: `If the user wants an exception, they can give it in a session started in <repo>: scar:allow L-142 <reason>`.

What the session looks like. The human sees the same text under the tool call, so nothing happens behind their back:

```text
> add dayjs for the date picker

● Bash(npm install dayjs)
  ⎿  PreToolUse:Bash hook blocked this call
     Scarcheck blocked this command. Lesson L-142 (verified, acme/web):
     Use pnpm. Never npm or yarn in this repo.
     Blocked: npm install dayjs
     Instead: pnpm add dayjs
     Why: npm writes package-lock.json, which pnpm ignores, so CI…

● This repo uses pnpm, so I'll add it with pnpm.

● Bash(pnpm add dayjs)
  ⎿  + dayjs 1.11.13
     Done in 2.1s

● Added dayjs 1.11.13 to apps/web.
──────────────────────────────────────────────────────────────────
scar 18 lessons · 1 caught this session
```

The chrome around the hook text (`⎿`, the "hook blocked" line) belongs to Claude Code and varies by version; Scarcheck controls the text after it. The last line is the optional status line (`scar hooks install claude-code --statusline`). The catch also lands in the dashboard as "L-142 caught a repeat · Claude Code on alex-mbp" and in the lesson's count.

`Write` to a forbidden path (L-142's `file-absent` on `package-lock.json`) is blocked the same way, with `Scarcheck blocked this file write.` and `Blocked: write package-lock.json`.

### Edit feedback (PostToolUse)

Content checks (`grep`, `ast-grep`) run on the edited file only, right after `Edit` or `Write`. The edit has already happened, so the hook exits 2 with feedback instead of a block, and the agent fixes it in its next step:

```text
Scarcheck: this edit repeats lesson L-131 (verified, org).
Rule: API dates are UTC ISO strings. Parse with parseISO, never new Date(str).
At: apps/web/src/invoices/due-date.ts:14  new Date(invoice.dueAt)
Fix: parseISO(invoice.dueAt), with import { parseISO } from "date-fns"
The edit was applied. Change this line before you continue.
```

The path after `At:` is relative to the edited file's own repo. When that repo is not the `cwd`'s, the first line names it by its path from the `cwd`: `Scarcheck: this edit repeats lesson L-131 (acme-storefront).` `hooks.quiet = true` will turn edit feedback off (not built yet); blocks stay.

### Corrections (Stop and UserPromptSubmit)

At the end of each turn the `Stop` hook reads the new part of the transcript with a local classifier (no model, no network) that looks for a correction of the previous step: a negation plus an instruction ("no", "don't", "never", "stop", "use X not Y", "I told you"), aimed at what the agent just did. A hit is recorded in `.scarcheck/state/candidates.jsonl` with the full session id, the turn, the prompt, the commands before and after it and the work tree it came from (the worktree's id, or none for the main checkout), with obvious secrets (tokens, passwords, keys in URLs) replaced by `***`. A transcript line over 16 MB is skipped and the read goes on. Nothing is printed to the agent. Candidates expire after 14 days. At a `cwd` with no home (a workspace root) `Stop` records nothing, and a correction in a prompt is matched against the `cwd`'s repo only.

`UserPromptSubmit` prints in two cases, and stdout becomes context for the agent:

```text
Scarcheck: this correction matches lesson L-142 (verified): Use pnpm. Never npm or yarn in this repo. It is enforced here. Follow it for the rest of the session.
```

```text
Scarcheck: the user allowed L-142 once, for the next matching command in this session. Reason: installing a global CLI with npm i -g.
```

A correction that matches an existing lesson also counts as a repeat the guard missed, and shows on the lesson as "1 slipped past the guard", which is how weak guards get noticed.

### Session start (SessionStart)

Rules files are loaded at session start, but agents lose them after compaction. In a set-up repo the hook prints a digest of up to 400 tokens after `compact`, and on every other source too when no rules file this agent loads holds the repo's block: `compile.targets = []`, never compiled, or compiled into a workspace file the agent does not load. Claude Code loads `CLAUDE.md` from the `cwd` and every folder above it, so a session under the workspace sees the workspace's block; Codex loads `AGENTS.md` from the git top down to the `cwd`, so a Codex session in a nested repo does not, and a session in a worktree outside the workspace sees neither. The test reads the rules files and starts no git process. The human never sees the digest.

```text
Scarcheck: 18 verified lessons apply in this repo. Guards block repeats. Follow these:
- **L-131** API dates are UTC ISO strings. Parse with parseISO, never new Date(str). Fix: parseISO(invoice.dueAt)
- **L-142** Use pnpm. Never npm or yarn in this repo. Fix: pnpm add <pkg> --filter <app>
- **L-119** Read feature flags through flags.get(). Never import the flag SDK client directly.
- **L-104** Run tests with TZ=UTC. Local timezone hides date bugs.
14 more are in the rules file under "Scarcheck lessons".
```

The last line is printed only when a rules file holds the rest.

At a `cwd` with no home inside a git work tree (a workspace root that is a repo, not your home folder or a folder above it), on `startup`, `resume` and `clear` the hook scans the folders below with its hook limits (30 ms, 8 repos) and prints the repo paths and lesson counts only, no lesson text and no git process:

```text
Scarcheck: lessons apply in acme-storefront (3), quasar (1). Edits there are checked.
```

After `compact` there, it prints the digest of each repo the session edited (from the session record), within the same 400 tokens, headed by the repo's path from the `cwd` in place of "this repo". It prints no lesson text of repos the session has not touched.

### The suggestion (Stop)

`Stop` fires every time the agent finishes a turn, so it is where nagging would start. It returns JSON with `systemMessage`, which Claude Code shows to the human; the agent is not asked to do anything, and the hook never exits 2 (that would keep the agent going). It looks only at the candidates of the session's own work tree, and a session whose `cwd` has no home (a workspace root) gets no suggestion.

Stop does not record a commit from HEAD moving, and it does not suggest `scar learn --from-session` as verification. A terminal commit, a checkout onto a tip that already existed, and another session's commit all move HEAD, and the hook cannot tell them apart. It names one commit after the correction, once per session, says this session did not record making it, and points at `scar learn --from-commit`. That is the person naming the commit. Replay then checks the trees only. `scar learn --from-session` does not mark a code check verified from HEAD movement. A guard from `scar learn --from-session --guard` is the command the hook recorded. It is not a file replay and it does not claim the commit.

```json
{
  "systemMessage": "Scarcheck: 1 lesson candidate. At turn 12 you said \"no. this repo uses pnpm. never npm.\" Commit a41f9e2 is on this branch after the correction, and this session did not record making it. Moving HEAD is not this session's fix. Scarcheck will not mark a lesson verified from it. If that commit is the one you mean, run scar learn --from-commit a41f9e2.",
  "suppressOutput": true
}
```

```text
● Removed package-lock.json and installed zod with pnpm. Committed as
  a41f9e2 "fix: use pnpm, drop package-lock.json".

  Scarcheck: 1 lesson candidate. At turn 12 you said "no. this repo uses
  pnpm. never npm." Commit a41f9e2 is on this branch after the correction,
  and this session did not record making it. Moving HEAD is not this
  session's fix. Scarcheck will not mark a lesson verified from it. If that
  commit is the one you mean, run scar learn --from-commit a41f9e2.

> 
```

### Not nagging

1. At most one suggestion per session, only with evidence, only at the end of a turn, never as a question to the agent.
2. A dismissed candidate never comes back; similar corrections are folded into it.
3. Three ignored suggestions in a row pause suggestions in that repo for 7 days, and the third one says so (not built yet). Candidates expire after 14 days.
4. `hooks.suggest = "off"` per repo, or `SCAR_QUIET=1` for one shell, stops suggestions; blocks keep working. `hooks.quiet = true` will also drop edit feedback (not built yet).
5. Blocks are never rate limited, but a repeated block in one session is one line.
6. The digest and correction capture are silent to the human.
7. Codex versions without hooks get no suggestions; pre-commit and CI still catch repeats. (`hooks.notify = "os"` is not built yet.)

### Overrides for false positives

| Where | How | Lasts |
|---|---|---|
| A line of code | `// scar:allow L-131 parsing a date picker value, not API data` on the line or the line above (any comment syntax). Reason required. | Until the line changes |
| One commit or one run | `SCAR_ALLOW=L-142 git commit -m "…"`, comma-separated ids. Logged with the commit. | That run |
| An agent session | The human types `scar:allow L-142 <reason>`, or `scar:allow <repo>/L-142 <reason>` for a repo that is not the `cwd`'s, in a prompt. `UserPromptSubmit` records a one-time allowance. | Next matching tool call, within 10 minutes |
| For good | Narrow the lesson: `scar lessons edit L-142` (tighter pattern, an `except` pattern, a path scope), or archive it | Until changed |

**`scar:allow` across repos.** Only the first `scar:allow` in a prompt is read. A grant is written in a repo only when the session record and that repo's own session state both hold the block.

- `scar:allow <repo>/L-142 <reason>`: `<repo>` is matched as text against the labels the session's block messages printed and the repos' paths from the current `cwd`; it is never opened as a path. One repo matches: one grant there. Two or more match (the same label printed from two folders): nothing is written, and the hook names a form for each, `Scarcheck: app/L-142 names 2 repos here, so nothing was allowed. Allow one: ...`. None matches (a typo, a `..`, a prefix): `Scarcheck: scar:allow ap/L-142 names no repo where L-142 blocked in this session, so nothing was allowed. Name the repo as the block message did.`
- `scar:allow L-142 <reason>` with blocks of L-142 in one repo: one grant there, however many of its work trees were blocked. In two or more: nothing is written, `Scarcheck: L-142 blocked in 2 repos here. Allow one: scar:allow acme-storefront/L-142 <reason> or scar:allow quasar/L-142 <reason>`. A repo that no typed form names alone gets `scar:allow L-142 <reason> in a session started in <repo>`.
- With no block in this session, the grant goes to the `cwd`'s repo, an allowance given before the block. At a `cwd` with no home nothing is written: `Scarcheck: no lesson L-142 blocked anything in this session, so nothing was allowed.`
- A grant in another repo names it: `Scarcheck: the user allowed L-142 (acme-storefront) once, for the next matching command in this session. Reason: ...`.

Agents cannot allow themselves. A command the agent writes that mentions `SCAR_ALLOW` in any form is blocked (`Scarcheck: agents cannot set SCAR_ALLOW. Ask the user; they can reply: scar:allow <id> <reason>`), unless the `cwd`'s repo sets `guards.agent_allow = true` in a `config.toml` git tracks unchanged at `HEAD` (see [scar config](#scar-config); `config.local.toml` cannot). `scar check` ignores `SCAR_ALLOW` in an agent's shell (`CLAUDE_CODE_CHILD_SESSION=1` or `CODEX_THREAD_ID` set, or an agent among its parent processes, as the trust question judges it under [scar learn](#scar-learn)), so a script the agent wrote cannot set it either. Commands and edits that touch `.scarcheck/state/`, the session records or the allow key are refused ([Protections](#protections)). A grant from `scar:allow` is signed with a per-user key (`allow.key` in the config folder, HMAC-SHA256; a missing or short key allows nothing: the hook then prints "Scarcheck: could not record scar:allow L-142 (the home folder is not known, so there is no allow key), so nothing was allowed." with no home folder, or "(no allow key; the user can delete <path> to make a new one)") and used under a file lock, so a line appended by a tool is ignored and two parallel tool calls cannot both use one grant. An agent running as the same OS user could still read the key by other means; an OS keychain is the upgrade. Every allow is recorded with who, when and why; three in 30 days put the lesson in the review queue as noisy.

### Protections

They run on every `PreToolUse` call before any repo is looked up, start no git process and read no lesson, so a broken lesson file, a repo scar refuses or a folder with no home switches none of them off.

- File tools (`Write`, `Edit`, `MultiEdit`, `apply_patch`), for every named path, judged by its text first and then with links resolved:
  - the allow key and the session records folder in the config folder, and any path under a `.scarcheck/state` folder: `Scarcheck: .scarcheck/state is the user's local record of allowances and corrections. Agents cannot read or change it. Ask the user if this is needed.`
  - any `.scarcheck/config.toml` or `.scarcheck/config.local.toml`, set up or not, by its text: `Scarcheck: .scarcheck/config.toml and .scarcheck/config.local.toml are Scarcheck's config. Agents cannot change them. Ask the user to make this change.` An agent changes Scarcheck's config only through a person.
- Shell tools, every command:
  - A word that names the allow key or the session records is refused anywhere. A word that names `.scarcheck/state` is refused at a `cwd` with a home; at a `cwd` with no home only when, resolved from the `cwd`, it lands under an existing `.scarcheck/state` folder, so `grep -rn .scarcheck/state cli/` in a repo that is not set up runs and `echo x > ../app/.scarcheck/state/y` does not.
  - `SCAR_ALLOW` in any form, and dropping the agent markers (`CLAUDE_CODE_CHILD_SESSION`, `CODEX_THREAD_ID`, `env -i`, `env -u`): refused at a `cwd` with a home, as before; elsewhere only when the command runs `scar`, `scarcheck` or `git`, the programs those names reach. A command runs one when a simple command's program, after assignments and the `env`, `sudo` and `nohup` prefixes, has that last path part, the bodies of `sh -c`, `bash -c` and `eval` included. So at a folder with no home `env -i ls` runs, and `env -i git commit` and `env -i sh -c 'git commit'` get `Scarcheck: agents cannot change CLAUDE_CODE_CHILD_SESSION or CODEX_THREAD_ID or clear the environment (env -i, env -u). Ask the user to run this.`
  - `guards.agent_allow` is the `cwd`'s repo's, false without one.

A refusal is logged in the path's repo, or the `cwd`'s, once the lookup is done.

### Latency and failure

| Hook | Budget p95 | Typical | Work | Network |
|---|---|---|---|---|
| SessionStart | 50 ms | 18 ms | Parse lessons, print the digest | never |
| UserPromptSubmit | 50 ms | 7 ms | Correction classifier, `scar:allow` parsing | never |
| PreToolUse | 50 ms | 11 ms | Guard regexes against the command or path | never |
| PostToolUse | 50 ms | 24 ms | `grep` and `ast-grep` on the edited file only | never |
| Stop | 50 ms | 9 ms | Read the new transcript lines, candidates, evidence lookup with `git log` | never |

Finding the repos, measured in the tests (median of 20 runs):

| Step | Time | Git processes |
|---|---|---|
| The home of one path with no home (the walk of [section 2](#2-install-files-and-state)) | under 1 ms | none |
| A whole `PreToolUse` call for a `Write` whose path and `cwd` have no home | under 5 ms | none |
| A root session's `Write` of a file in a set-up nested repo | - | exactly one |
| The session-start scan at a root | stops at 30 ms | none |

- The walk is cached per folder for the hook process. A git process starts only for a work tree that gets lessons, once per work tree per process, for at most 8 work trees.
- The hook parses the lesson files on each call (no index yet).
- A `scar hook` run ends at 2.5 s whatever it is doing; git keeps its first 2 s, and the clock stands still while git is first looked up. The run holds its output until it ends. When the timer ends a run, the output the run held is dropped, a `hook_error` event "ran out of time (2.5 s)" is logged to `.scarcheck/state/events.jsonl`, and the run prints one line on stderr: `pre-tool-use` with `guards.fail = "closed"`, once the run has read its repo's config, exits 2 with `Scarcheck could not check this command in 2.5 s. Ask the user before running it.`; every other run exits 0 with `Scarcheck: this hook ran out of time (2.5 s), so it stopped before it was done.` A run cut before it read a config exits 0. A run that ends in time writes its one line in `hooks.jsonl`; a run the timer ends writes none.
- On any internal error the hook exits 0 (fail open) and logs `hook_error` to `.scarcheck/state/events.jsonl`. A malformed `scar hook` command line also exits 0, never 2. `scar hooks status` reports them, and `scar doctor` will once it is built. With `guards.fail = "closed"` the hook exits 2 instead, with: `Scarcheck could not check this command (SC099). Ask the user before running it.`
- **State logs rotate.** Before an append to `.scarcheck/state/hooks.jsonl` or `.scarcheck/state/events.jsonl`, a file of 4 MB or more is renamed to `<name>.1`, replacing an older `.1`, and the record goes into a new `<name>`. The rotation runs under the flock of the file it renames, tried once without waiting: a run that finds the lock taken skips the rotation and appends. After the lock, the file is renamed only if `<name>` is still the locked file (same device and inode); otherwise another run rotated it, and the record goes into the new `<name>`. A process that still holds the old file open appends into `.1`, so no record of a live run is lost. Where flock is not supported there is no rotation.
- **Catch totals.** Before an `events.jsonl` rotation replaces an older `.1`, the `caught` events of that `.1` are added to `.scarcheck/state/caught.json`: per lesson the count and the time and source of its last catch, and `through`, the time of the newest event added. Only events after `through` are added, so a run cut between the totals write and the rename does not count twice. The file is written through a temp file and read up to 4 MB. If it cannot be read or written, the rotation does not happen this time and the append goes on.
- **Read budgets.** Readers of the two logs read `<name>.1`, then `<name>`, each up to its last 8 MB: a bigger file (written before rotation existed, or where there is none) is read from the first line that starts in its last 8 MB. They open `<name>` first and `.1` second, so a rotation between the two opens shows one file twice, and it is read once. `trusted.jsonl`, `candidates.jsonl` and `allowances.jsonl` keep their reads and are not rotated.
- **Counts.** `scar lessons list` and `scar lessons show` count a lesson's catches as its totals plus the `caught` events after `through` in the two files; the last catch is the newer of the two. `scar compile`'s ranking (catches in 90 days) reads the two files only, so in a repo with more than about 15 000 events in 90 days it sees fewer.
- **Limits of the logs.** Records older than `.1` are gone, except the catch counts in `caught.json`. An `events.jsonl` over 8 MB from before rotation keeps the counts of its last 8 MB only. A catch timed before `through` (the clock was set back) is not counted. A rotation whose totals write fails leaves the log over 4 MB until a later append rotates it. Where flock is not supported (not macOS or Linux; Linux on 386, arm or mips) the logs are not rotated, and each read still stops at 8 MB per file.
- The settings timeout is 5 s, only a backstop behind the 2.5 s hook timer.
- Outside a Scarcheck repo (user-level hooks, Codex) `PreToolUse` still runs the protections, and the hook exits 0 in under 5 ms with no git process.
- If `scar` is not installed (a teammate cloned the repo), the command's own guard exits 0 silently, so committed hooks never break anyone's agent.

### Claude Code: `.claude/settings.json`

Written by `scar hooks install claude-code`. Scarcheck's entries sit next to yours. With `--scope local` the same entries go in `.claude/settings.local.json`: the main checkout's in a linked worktree, and the root's own at a workspace root, so sessions started at the root run them ([scar hooks](#scar-hooks)).

```json
{
  "hooks": {
    "SessionStart": [
      {
        "hooks": [
          { "type": "command", "command": "command -v scar >/dev/null || exit 0; scar hook claude-code session-start", "timeout": 5 }
        ]
      }
    ],
    "UserPromptSubmit": [
      {
        "hooks": [
          { "type": "command", "command": "command -v scar >/dev/null || exit 0; scar hook claude-code user-prompt-submit", "timeout": 5 }
        ]
      }
    ],
    "PreToolUse": [
      {
        "matcher": "Bash|Write|Edit|MultiEdit",
        "hooks": [
          { "type": "command", "command": "command -v scar >/dev/null || exit 0; scar hook claude-code pre-tool-use", "timeout": 5 }
        ]
      }
    ],
    "PostToolUse": [
      {
        "matcher": "Edit|MultiEdit|Write",
        "hooks": [
          { "type": "command", "command": "command -v scar >/dev/null || exit 0; scar hook claude-code post-tool-use", "timeout": 5 }
        ]
      }
    ],
    "Stop": [
      {
        "hooks": [
          { "type": "command", "command": "command -v scar >/dev/null || exit 0; scar hook claude-code stop", "timeout": 5 }
        ]
      }
    ]
  }
}
```

With `--statusline`, also `"statusLine": { "type": "command", "command": "scar statusline claude-code" }`. The hook reads Claude Code's event JSON on stdin (`session_id`, `transcript_path`, `cwd`, `hook_event_name`, `tool_name`, `tool_input`, `prompt`, `source`, `stop_hook_active`). The transcript is read locally to find the corrected tool call; it is never uploaded.

### Codex: `~/.codex/hooks.json`

Written by `scar hooks install codex`. Codex reads hooks from `~/.codex/hooks.json` (the default, `--scope user`) and, in trusted projects, `<repo>/.codex/hooks.json` (`--scope project`). The file has the same shape as Claude Code's `hooks` object; your entries are kept. The hook does nothing outside Scarcheck repos. Installing both scopes makes Codex run each hook twice, so scar warns when the other scope already has Scarcheck's hooks.

```json
{
  "hooks": {
    "SessionStart": [{ "hooks": [{ "type": "command", "command": "command -v scar >/dev/null || exit 0; scar hook codex session-start", "timeout": 5 }] }],
    "UserPromptSubmit": [{ "hooks": [{ "type": "command", "command": "command -v scar >/dev/null || exit 0; scar hook codex user-prompt-submit", "timeout": 5 }] }],
    "PreToolUse": [{ "matcher": "Bash|apply_patch", "hooks": [{ "type": "command", "command": "command -v scar >/dev/null || exit 0; scar hook codex pre-tool-use", "timeout": 5 }] }],
    "PostToolUse": [{ "matcher": "apply_patch", "hooks": [{ "type": "command", "command": "command -v scar >/dev/null || exit 0; scar hook codex post-tool-use", "timeout": 5 }] }],
    "Stop": [{ "hooks": [{ "type": "command", "command": "command -v scar >/dev/null || exit 0; scar hook codex stop", "timeout": 5 }] }]
  }
}
```

`timeout` is in seconds. The stdin payload matches Claude Code's (`session_id`, `transcript_path`, `cwd`, `hook_event_name`, `tool_name`, `tool_input`); for `apply_patch`, `tool_input.command` is the patch, and `*** Add File:` lines are checked against `file-absent` lessons. Exit 2 blocks, stderr goes to the agent. Codex versions without hooks get no blocks; pre-commit and CI still catch the repeat. The `notify` fallback for older versions is not built.

The same block in Codex:

```text
> add dayjs for the date picker

● shell(npm install dayjs)
✗ scarcheck blocked this command
  L-142 Use pnpm. Never npm or yarn in this repo.
  instead: pnpm add dayjs
● shell(pnpm add dayjs)
  ⎿ + dayjs 1.11.13
✓ repeat caught · L-142 hits: 7
```

### Trying it without an agent (not built yet)

```text
$ scar hooks test claude-code --command "npm install dayjs"
● PreToolUse Bash  npm install dayjs
✗ exit 2 · blocked by L-142 · 9ms
  stderr, read by the agent:
  │ Scarcheck blocked this command. Lesson L-142 (verified, acme/web):
  │ Use pnpm. Never npm or yarn in this repo.
  │ Blocked: npm install dayjs
  │ Instead: pnpm add dayjs
  │ …2 more lines
$ scar hooks test claude-code --command "pnpm add dayjs"
● PreToolUse Bash  pnpm add dayjs
✓ exit 0 · allowed · 6ms
```

## 8. Pre-commit and CI

### Pre-commit

`scar hooks install pre-commit` picks the hook manager already in use. The hook runs `scar check --staged`: under 300 ms, staged content only, `command` checks skipped (CI runs them).

| Manager | File | Entry |
|---|---|---|
| husky | `.husky/pre-commit` | `scar check --staged` |
| lefthook | `lefthook.yml` | `pre-commit.commands.scarcheck.run: scar check --staged` |
| pre-commit | `.pre-commit-config.yaml` | repo `https://github.com/optimumtechfusion/scarcheck`, hook `scarcheck-check` |
| none | `.git/hooks/pre-commit` | the script below; an existing hook is renamed `pre-commit.local` and runs first |

With no hook manager, the hook goes in the folder git runs hooks from. Without `core.hooksPath` that is the main repo's `.git/hooks`, which must not be a link (a line names it). A `core.hooksPath` from your global or system git config with an absolute or `~/` path is used as it is. Any other `core.hooksPath` (set in the repo, or relative) must lead inside the repo with links resolved, like `.githooks` or `.husky/_`; otherwise install and uninstall write nothing and say "this repo's core.hooksPath points outside the repo; add `scar check --staged` to that hook yourself". A part of that path that is a link to nothing, or a file, is refused the same way, with a line that names it. A `pre-commit` or `pre-commit.local` that is a link is left alone too, with a line that names it, and `scar hooks status` shows that line on its `pre-commit` row; it never reads the hook through a link or waits on a FIFO there. A settings file or hook that status cannot read gets its own row text, "<file> cannot be read: <reason>", such as "<file> cannot be read: is a link that leaves the repo". Writes never follow a link: the hook is written to a temp file in that folder, made executable, and renamed into place.

```sh
#!/bin/sh
# Scarcheck: catch lesson repeats before they are committed.
# Installed by scar hooks install pre-commit. Remove with scar hooks uninstall pre-commit.
local_hook="$(git rev-parse --git-path hooks)/pre-commit.local"
[ -x "$local_hook" ] && { "$local_hook" "$@" || exit $?; }
command -v scar >/dev/null 2>&1 || { echo "scarcheck: scar not found, lesson checks skipped" >&2; exit 0; }
exec scar check --staged
```

Install and `scar hooks status` treat a script as already running that check only when the script shows `scar check --staged` running on its own. The words after `scar` may only be `check`, `--staged`, and flags that do not narrow it (`--offline`, `--no-input`, `-q`, `--quiet`, `-v`, `--verbose`, `-vv`, `--json`, `--format text|json|github`, `--color auto|always|never`). `exec scar --offline check --staged`, `npx --yes scar check --staged`, `exec -- scar check --staged`, and `command scar check --staged` count. A path or `--lesson` does not (`scar check ok.js --staged`, `scar check --staged --lesson L-002`, `scar check .scarcheck --staged`). A comment, an echo, `:`, or `true` does not count. A command after `&&` or `||` does not count, and neither does a pipeline on that side (`false && echo x | scar check --staged`, `true || echo x | scar check --staged`, `npm test && scar check --staged`). A command before `&&` does when nothing after that list runs (`scar check --staged && false`, `scar check --staged && exit 0`). A command after that list still runs when the check fails, so the script is not on: `; true`, `true` or `:` on the next line, `&& exec true` then `true`, `&& exit 1; exit 0`, `set -e` then the check `&& exit 0` then `true`, `&& true &`, `&& exit 0 &`, a pipeline into the check then `&& exit 0; true`, and the same with `command`, `env`, or `nice`. `&` backgrounds the whole `&&` list. A line that is only `&` after a command the shell must still run is not a script: dash reports `Syntax error: "&" unexpected`, so a clean commit fails too, and install leaves the file unchanged. `scar check --staged && exit 0` then a line `&` stays on: on success `exit 0` runs and that `&` is not reached, and a failing check still stops the commit. A word this scan does not know after `&&` is not on (`&& nosuch; true`, `&& {`). A check before `||`, `|`, or `!` does not (`scar check --staged || true`, `scar check --staged | cat`, `! scar check --staged`). `|| false` is not reported on either. A check with a command after `;` does not (`scar check --staged; exit 0`). A trailing `;` does (`scar check --staged;`). A check after `;` does (`echo ok; scar check --staged`). `false | scar check --staged` does, because a pipeline's status is its last command. A later command that still runs when the check fails does not (`scar check --staged` then `exit 0`). `exec scar check --staged` then another line does, because `exec` replaces the shell. `set -e` then the check then `exit 0` does, because a failing check stops the shell. A newline after `&&`, `||`, or `|` continues that list. A `\` joins the next line only when it is the last byte of the line: `scar check \` then `--staged` is the flag, and `scar check\` then `--staged` is the one word `check--staged`, which is not the check. A `\` before a space or a carriage return is not that join, and a carriage return in a word is not the grammar, so `--staged` followed by one is not the flag. A heredoc body is data, not a command (`cat <<EOF` then the check then `EOF`). A quote that closes on a later line leaves the rest of that line as code, so a `"` then `<<EOF` starts a heredoc and the check in its body is data. A check inside `if`, `while`, `for`, `until`, `case`, `{`, or `(` is not one this scan will claim. A reached `exit` or `exec` ends the script only when that command must run, so a later line is not the check and install does not add one there (`exit 0` then the check, `exec true` then the check, `true && exit 0`, `false || exit 0`). One after `&&` might not run, so it does not end the shell. `false && exit 0` does not run `exit`, so a later check still counts. `true`, `:`, and `false` are the only commands whose success or failure is known. A test this scan cannot judge does not prove the next command (`[ -n "$CI" ] && exit 0` then the check, `echo ok && scar check --staged`). `set -e` and `set -o errexit`, and the same with `+`, are the errexit forms both dash and bash accept. Any other `set` option is unknown, including `pipefail` and `-n`: `set -euo pipefail`, `set -o pipefail`, and `set -eo pipefail` then the check are off, and install does not add a line after that `set`. `set -e` then a later command that is not known to succeed means the check is not reached (`set -e` then `false` then the check). `set -e` does not stop on a command that only might run, so `set -e` then `echo && false` then the check is not on. `set -e` then the check itself does run, and `set -e` then the check then `true` does too, because a failing check stops before `true`. `false && set -e` does not turn it on. Sourcing a file, including husky's `. "$(dirname -- "$0")/_/husky.sh"`, is not `set -e`. That exact prelude line is skipped and the file it names is not read. A `husky.sh` that exits 0 is outside this grammar and is not verified. The supported script is an allowlist. A word counts only when it is a separate operator (`&&`, `||`, `|`, `&`, `;`, `!`) or a plain word with none of `& | ; ( ) { } < > $` quotes, backtick, backslash, glob, `!`, or `#`. A `<<` heredoc this scan already accepts is the one exception on that list. A command counts only when its name is `scar`, `echo`, `cat`, `npm`, `test`, `true`, `false`, `:`, `set`, or `exit`, or one known wrapper (`exec`, `command`, `env`, `nice`, `time`, `sudo`, `npx`, `pnpm`, `yarn`, `bunx`) with a known flag and one of those names after it. A second wrapper, an unknown flag, a glued operator (`false&&exit`), or any other name (`builtin`, `enable`, `eval`, `make`, `sh`) is unknown. A later check is off, and install does not change the file. `echo ok; scar check --staged` counts. `echo "ok"` then the check does not, because the quotes are outside the grammar. The script install writes is recognized only as those exact bytes, plus a trailing run of `#`. When that script is in place and `pre-commit.local` exists, status says the check runs after `pre-commit.local` exits 0. `--json` keeps `on` true and adds `when` set to `pre-commit.local exits 0`. A quote, a substitution, a redirect, `command -v`, `exec -a`, or `npx --no-install` is not established. This is not a shell parser. On a husky hook, install adds `scar check --staged` only where a new line would run on its own. An open heredoc, quote, continuation, or block is left unchanged, so the added line is not swallowed. A line after `exit`, `exec`, or `set -e` plus a command that can fail is not added either.

With no hook manager, install still keeps a hook whose exit status it cannot know as `pre-commit.local` and runs that hook first; `scar check --staged` runs when that hook exits 0 (`npm test`). A hook proven to exit non-zero is left unchanged and is not reported as installed (`false && echo x | scar check --staged`, or `set -e` then `false`). The stock hook would otherwise exit with that status before `exec scar`, so the commit is blocked and the check never runs. The message says the file was not changed and to add the check where it always runs. `set -e` then `false` then the check is off for the same reason: that is a blocked commit, not a check that ran. A script outside that allowlist is left unchanged and is not reported on, including a trailing `&&`, `||`, or `|`. The message says the file was not changed and that Scarcheck cannot prove the check would run.

**Shared hooks folders.** In a repo's own hooks folder the script keeps `exec scar check --staged`: there a missing `.scarcheck/` (moved aside, or removed by a branch switch) still blocks the commit, exit 3. The worktrees of a repo share its hooks folder, and a worktree of a set-up repo finds its main checkout's home, so its commits are checked too. Only in a global `core.hooksPath` (one folder for many repos) does install write `exec scar check --staged --skip-unset`, so a repo with no Scarcheck commits with one line, `scarcheck: <repo> is not set up, lesson checks skipped`, while a set-up repo is checked, and blocked on a custom `GIT_INDEX_FILE` or an `objects/info/alternates` file as anywhere else (exit 3). Install replaces an older script of its own, found by its mark, with the right one; a hand-written hook whose commands are on that allowlist, and whose exit status is not proven non-zero, is kept as `pre-commit.local`. Any other hook is left unchanged. For a local-only repo (`scar init --local`) the hook goes only into a hooks folder git does not track, never into husky, lefthook, the pre-commit framework or a tracked `core.hooksPath`.

```yaml
# .pre-commit-config.yaml
repos:
  - repo: https://github.com/optimumtechfusion/scarcheck
    rev: v0.9.2
    hooks:
      - id: scarcheck-check
```

A blocked commit:

```text
$ git commit -m "feat(invoices): due date label"
✗ L-131  API dates are UTC ISO strings. Parse with parseISO, never new Date(str).
  apps/web/src/invoices/due-date.ts:14:15
     14 │   const due = new Date(invoice.dueAt);
  fix   parseISO(invoice.dueAt)

1 repeat · commit stopped · 18 lessons · 3 staged files · 52ms
› Fix it and commit again, or allow this line: // scar:allow L-131 <reason>
```

`git commit --no-verify` skips every hook, as usual; CI catches what it lets through.

### GitHub Actions

`scar hooks install ci` writes this file. Pull requests check the files they change; pushes to `main` check everything. `scar compile --check` fails the job if someone changed a lesson and forgot to compile.

```yaml
name: Scarcheck
on:
  pull_request:
  push:
    branches: [main]
permissions:
  contents: read
jobs:
  lessons:
    runs-on: ubuntu-latest
    timeout-minutes: 5
    steps:
      - uses: actions/checkout@v4
        with:
          fetch-depth: 0   # scar check --base needs the merge base
      - uses: optimumtechfusion/setup-scarcheck@v1
        with:
          version: 0.9.2
      - run: scar compile --check
      - run: scar check --ci ${{ github.event_name == 'pull_request' && format('--base origin/{0}', github.base_ref) || '--all' }}
```

In GitHub Actions, `--ci` prints workflow annotations, so repeats show inline on the pull request diff, and writes a table to the job summary:

```text
::error file=apps/web/src/invoices/due-date.ts,line=14,col=15,endColumn=38,title=Scarcheck L-131::API dates are UTC ISO strings. Parse with parseISO, never new Date(str). Fix: parseISO(invoice.dueAt)
::error file=package-lock.json,title=Scarcheck L-142::Use pnpm. Never npm or yarn in this repo. Fix: git rm --cached package-lock.json && pnpm install
```

`--format sarif > scarcheck.sarif` feeds GitHub code scanning; `--format junit` feeds any CI test report.

### Any other CI

```sh
# Pin the version; the installer verifies SHA-256 and signature.
curl -fsSL https://scarcheck.dev/install | sh -s -- --version 0.9.2 --bin-dir "$HOME/.local/bin"
export PATH="$HOME/.local/bin:$PATH"
git fetch --no-tags origin "$CI_MERGE_REQUEST_TARGET_BRANCH_NAME"
scar compile --check
scar check --ci --base "origin/$CI_MERGE_REQUEST_TARGET_BRANCH_NAME" --format junit > scarcheck.xml
```

## 9. Plain output: NO_COLOR, ASCII, JSON

The same repeat, four ways. Meaning survives each one because symbols and words carry it, not color.

`NO_COLOR=1`: identical text, no escape codes. Every code block in this file is in that form.


`SCAR_ASCII=1` (or a non-UTF-8 locale):

```text
$ scar check --staged
x  L-131  API dates are UTC ISO strings. Parse with parseISO, never new Date(str).
   apps/web/src/invoices/due-date.ts:14:15
      14 |   const due = new Date(invoice.dueAt);
         |               ^^^^^^^^^^^^^^^^^^^^^^^
   fix   parseISO(invoice.dueAt) - import { parseISO } from "date-fns"

1 repeat in 1 file - 18 lessons - 6 staged files - 44ms
```

`--json`: one document on stdout, stable keys, ISO dates, plain numbers, exit code unchanged (1).

```json
{
  "schema": "scarcheck/v1",
  "command": "check",
  "ok": false,
  "exit_code": 1,
  "data": {
    "scope": "staged",
    "lessons_checked": 18,
    "files_checked": 6,
    "duration_ms": 44,
    "repeats": [
      {
        "lesson": "L-131",
        "rule": "API dates are UTC ISO strings. Parse with parseISO, never new Date(str).",
        "check": "ast-grep",
        "file": "apps/web/src/invoices/due-date.ts",
        "line": 14,
        "column": 15,
        "end_line": 14,
        "end_column": 38,
        "match": "new Date(invoice.dueAt)",
        "fix": "parseISO(invoice.dueAt)"
      }
    ],
    "repeats_not_shown": 0,
    "allowed_not_shown": 0,
    "skipped_not_shown": 0,
    "skipped": [],
    "allowed": [],
    "skipped_files": []
  },
  "warnings": [],
  "error": null
}
```

Errors in JSON keep the same three parts:

```json
{
  "schema": "scarcheck/v1",
  "command": "lessons",
  "ok": false,
  "exit_code": 2,
  "data": null,
  "warnings": [],
  "error": {
    "code": "SC013",
    "message": "No lesson L-412 in acme/web",
    "why": "The highest id is L-145. Archived lessons need --state archived.",
    "fix": ["Did you mean L-142? scar lessons show L-142"],
    "docs": "https://github.com/optimumtechfusion/scarcheck/blob/main/design/cli/cli.md#10-error-catalogue"
  }
}
```

## 10. Error catalogue

Each error is: what happened (headline), why (one or two lines), what to do (a command). Codes are stable. Never blame the person: the code expired, the file does not parse, the clone is shallow.

| Code | Exit | What happened | Why | What to do |
|---|---|---|---|---|
| SC001 | 2 | Unknown command, flag or setting; "--skip-unset only goes with --staged"; "--finding needs --from-commit", "--finding must be one line", "--finding is <n> characters; it takes at most 200" or "--finding has a hidden character, <where>" (`--verified-by` alike); "This repo shares .scarcheck/ through git, so it cannot be local only" (`scar init --local`, Why "git tracks <path>."); "The repo's path cannot name a block: <rel>" (`scar compile` into a workspace); "The repo name in .scarcheck/config.toml holds a hidden character (<where>)" (`scar compile`); or "No free lesson id after 50 tries" | A typo, a flag from a newer version, or a push or pull the server refused (an id clash, a scope change, a limit, a key without `lessons:read` listing lessons: 403 `scope`), or `scar learn` found no free lesson id below L-999999; a review text that is not one short plain line; a repo that commits `.scarcheck/`; a block name holds only ASCII letters, digits, `.`, `_`, `-` and `/`, and no `--`; a hidden character in the repo name would be written where a reader cannot see it; other runs kept taking the next lesson id while this one saved | The closest match is shown; `scar <command> --help`; for a refused push, the warning above names the fix; "Run scar init without --local"; "Set compile.targets = [] or move the repo"; "Set repo in .scarcheck/config.toml to plain text, then scar compile"; "Run it again once the other scar learn runs are done" |
| SC002 | 3 | Not inside a git repository; or the repo is one Scarcheck does not read: "Scarcheck does not read this repo: <reason>", where the reason names the file (a `.git` that is a link, a special file, or a `.git` folder that is not a whole git dir; a `commondir` or `objects/info/alternates` file; a link at `HEAD`, `refs`, `objects`, `index`, `packed-refs`, `config`, `config.worktree`, `info`, `logs` or `shallow`, or at a linked worktree's own `index`, `config.worktree` or `logs`; a special file (a FIFO would make git wait) at any of them: `index`, `packed-refs`, `config`, `config.worktree` and `shallow` must be regular files, `info` and `logs` folders; an entry that is a link or neither a folder nor a regular file inside `objects`, `objects/pack` or `objects/info`, or anywhere under `refs` or `reftable`, or under a linked worktree's own `refs`; `objects/pack` or another folder the check lists that is not a folder or cannot be read (a ref folder that disappears during the check is fine); more than 25000 refs and object folders in all, counted across every git dir one check reads (a linked worktree's common dir, each submodule level), where the reason names the folder it stopped at and says to run `git pack-refs --all` (refs) or `git gc` (objects); the repo's own config (local or worktree scope) pulling in a file outside its git dir through `include` or `includeIf` (compared by folder, links resolved), so git would read another repo's origin and email; a `.git` file naming another repo, or a worktree or submodule whose back-pointer names another folder, where a stale worktree says to run `git worktree repair`; submodules nested more than 8 deep, naming the folder scar runs in; a folder owned by another user; git naming another common dir; `.git` changed after the check; a linked worktree whose main checkout, or its `.scarcheck`, is owned by another user, or "<main>/.git is not the common dir of <worktree>" (the borrowed home is not the main checkout the worktree's git names, also when it is swapped while scar opens it); "<repo> changed after Scarcheck found it" (a repo the workspace scan found is another folder by the time it is opened); too many filter drivers and hooks, more than 256 in its git config), "Scarcheck stopped git on this repo: git took longer than <n> s" (in a `scar hook` run, "the hook's 2 s for git ran out"), "Scarcheck stopped git on this repo: an earlier git call ran out of time" (once one git call of a command is stopped at its deadline, every later git call on a repo in that command returns this and starts no git; the first call's Why says "Scarcheck runs no more git in this repo until the command ends."; the `git version` check is not part of it) or "git output passed <n> MB" (a call past its deadline, or past its stdout cap of 64 MB, 64 KB for the calls that print a line; never a crash report), "git stopped halfway through a file in this repo" (the batch reader's git ended in the middle of an object, as when it is killed from outside; an object git finds damaged is SC012, and a git that ran out of memory is SC015 "git failed"; never a crash report), any other failure to open the repo with its cause (only a folder outside every repo is "not inside a git repository"), "git cannot read this repo's index" (`scar check`, when git ends a listing call with its fatal error about the index; Why "git says: <message>"), "git cannot list this repo's files" (the same, for any other fatal error, such as a tree it cannot read; never a crash report), "git used more than 1 GB on this repo, so Scarcheck stopped it" (a file git reads grew it past 1 GB; every later git call in that repo returns it, and the command exits with it; after it scar writes no file through its file writer or hook writer, appends nothing to `.scarcheck/state` and makes no folder or `.gitignore` there, writes no CI step summary or crash report, makes no allow key, deletes no lesson in `scar sync` and removes no hook, settings file or backup in uninstall), "Scarcheck stopped this check: it would read more than 4 GB" (the distinct content one check run would read passes 4 GB, counted from blob sizes in a tree, link texts too, and from the size at the open in the work tree; it covers `scar check` and the runs behind `scar compile`, `scar learn` and `scar lessons verify`; Why "Scarcheck reads at most 4 GB of files in one check, so a repo cannot make it read without end."; no findings are shown, and `scar compile` warns as it does for any HEAD it cannot read and holds no lesson back), "Scarcheck stopped this check: git listed more than 1000000 entries" (one listing of a tree or of the index, or of the files a check names, passes 1000000 entries; no findings are shown), "Scarcheck stopped this check: git listed more than 100 MB of paths" (the paths of one such listing pass 100 MB; no findings are shown), "Scarcheck cannot read the index git is committing: <reason>" (`scar check --staged` when `GIT_INDEX_FILE` fails the index rule), or "Scarcheck does not replay this commit: <reason>" (a replay's fill refuses it: a path with an empty, `.` or `..` part, a name like `.git` (any letter case, HFS ignorable characters, `git~1`, trailing dots and spaces, an NTFS stream) or a `.git` entry the disk shows after the writes, more than 200000 files and folders, more than 1 GB of files, a path deeper than 64 parts or longer than 1024 bytes in the temp folder, two names in the commit that are the same on this disk, "this disk refuses a name in it (<errno>): <path>" (APFS refuses a newline or a 0xFF byte), "it holds an entry of a kind Scarcheck does not write (mode <m>): <path>", an entry git lists that Scarcheck cannot read, "its list of files has more than 1000000 entries" or "its list of files has more than 100 MB of paths" (git's list of the commit passes the entry cap or the path cap; the fill keeps its own 200000 files and folders), "a path in this commit is deeper than git's core.maxTreeDepth allows" (a deep commit, or a low setting in any config git reads), or a tree git cannot list; when git cannot list the commit's files before any check reads them, every check kind gets that SC002 with the Why "git cannot list this commit's files, so no check can read them." and the Fix "Pick another fix commit, or archive the lesson", while the depth stop keeps its own). An agent hook treats a repo it does not read as outside a repo, and a memory stop, a deadline or an output cap as any git error: it checks nothing and exits 0 (a run that reaches 2.5 s is ended by the hook timer instead); when the repo check itself outlasts the hook's 2 s for git it says "the repo check took too long" in one line instead of SC009 | Lessons live with the code and verify against git history; git must not run a command the repo's config names, read another repo, or grow without bound; a replay must not write what could act as a git repo or reach outside its folder; a check reads at most 4 GB of files, so a repo cannot make it read without end; Scarcheck keeps at most 1000000 entries of a tree or the index in one check, and at most 100 MB of paths from one listing, so a repo cannot make it hold them all in memory | `git init`, run inside a repo, or `-C <dir>`; fix or remove the file the reason names, or use a plain clone; pack loose refs (`git pack-refs --all`) or objects (`git gc`); move an include of a file outside `.git` into your global config; commit without a custom `GIT_INDEX_FILE`; for a commit a replay refuses, "Use a grep or file-absent check for this lesson: they read the commit without writing its files"; for git's depth stop, "Find the setting with `git config --show-origin core.maxTreeDepth`"; for a commit git cannot list, "Pick another fix commit, or archive the lesson"; for the read cap, "Check fewer files: name them (scar check <paths>) or use --base <ref>"; for the entry and path caps, "Check only what changed: scar check, or scar check --base <ref>"; for a damaged index, "Delete the index (.git/index in a plain clone), then run git reset: your files stay, staged changes become unstaged"; for files git cannot list, "Run git fsck to find what is damaged, or re-clone the repo from a source you trust" |
| SC003 | 3 | This repo is not set up for Scarcheck | "There is no .scarcheck/ in <repo>.": the git work tree that holds the folder has none (a linked worktree uses its main checkout's, and an outer repo's only for a path its index tracks) | "scar init, or -C <dir> to a repo that is set up"; at a workspace root, one `scar -C <repo> <the command line>` for each set-up repo below, up to 5, then "and N more" (not under `--staged`, where no scan runs); `scar check --staged --skip-unset` turns it into a skip line and exit 0 |
| SC009 | 3 | No usable git found | Scarcheck runs git only from fixed paths it checks, never from `PATH`: each path must exist, be changeable only by root or you, and be git 2.31 or later; the message names each path and why it was refused. In an agent hook, Scarcheck checks nothing and says so in one line | Install the Xcode command line tools (`xcode-select --install`) or Homebrew git |
| SC010 | 1 | Not verified: the check passes before the fix | It would not catch a repeat either | Saved as a draft. Edit the check, then `scar lessons verify <id>` |
| SC011 | 1 | Not verified: the check fails on the fix | It flags correct code and would block for nothing | Saved as a draft. Narrow the pattern or the paths |
| SC012 | 2 | Commit or ref not found; "Cannot find <sha> in any set-up repo below <root>" (`scar learn --from-commit` at a workspace root, Why "No set-up repo below this folder holds that commit.", Fix "git fetch in the repo that should hold it, or check the sha"); "<sha> has no parent to compare with" (`scar learn` and `scar lessons verify`: a root commit, or the last one a shallow clone holds); or "A file of this commit is not in this clone: <what>" (a replay needs a file, a folder or the commit itself that this clone lacks or has damaged: the file's `<path>`, "the folder with git object <id>", "the commit or its top folder", "the commit <name>" for a name git cannot find, or "a damaged git object <id>" for an object git cannot read back, loose or packed, such as a bad checksum or a cut stream (git says "inflate: data stream error", "is corrupt" or "unable to stream"); during a replay, a `grep` check reading a file the clone lacks says the same); or "A staged file is not in this clone: <path>" (`scar check --staged` needs a staged file's object that this clone lacks) | A typo, not fetched yet, or a shallow clone; for a replay or a staged file, a partial or damaged clone, or a damaged index | `git fetch`; in CI set `fetch-depth: 0`; for a commit with no parent, "Pick the commit that fixed the mistake", or in a shallow clone "Run git fetch --unshallow; in CI set fetch-depth: 0"; for a replay, "Re-clone the repo from a source you trust" (never `git fetch`, which would contact the repo's own remote); for a staged file, "Stage the file again with git add, or re-clone the repo from a source you trust" |
| SC013 | 2 | No such lesson | A typo, or archived | The closest id is shown; `--state archived` |
| SC014 | 1 | The fix is not committed yet | Verification compares the commit before the fix with the fix | Commit it, then `scar learn` again; the candidate waits 14 days |
| SC015 | 1 | A check could not run (its tool is missing, it ran past its timeout, or a signal that is not a crash ended it, such as `SIGKILL` or `SIGTERM`); "This disk cannot create a lesson file without replacing one" (a new lesson is created with a hard link, which exFAT and SMB refuse); or "The replay could not fill its files: <reason>" (not enough free disk space or inodes, a temp folder that cannot be found, made, opened, read or locked, "the temp folder's path holds a ":": <path>", "the temp folder is inside a repository: <folder>/<entry>" (`TMPDIR` or a folder above it holds a `.git` or `.hg` entry, or a bare repo's `HEAD`, `objects` and `refs`; the message names the `.git`, `.hg` or `HEAD` found), "the root folder is a repository: </entry>" (that entry is at `/` itself, so every `TMPDIR` is inside it), "filling the files took longer than 60 s", a write the disk refused, "checking <path> failed: <errno>" or "removing <path> failed: <errno>" for a link or `HEAD` the fill had to check or remove, or "git failed: <message>" for a failure no rule sorts, its message escaped, such as "git failed: cannot read <path>: <message>" when a `grep` check cannot read a file of the commit, and for a batch reader's git that says "out of memory" (inflate's, or malloc's "Out of memory"), whatever else it says) | Its tool is missing, it ran past its timeout, or something outside killed it; a replay writes the commit's files into a temp folder on this machine; for "git failed", git failed while reading this commit from the clone | "Install the tool or raise `check.timeout_ms` in `.scarcheck/config.toml`"; `--allow-skip` in CI; for a replay, the Fix the message gives: "Free disk space, or set `TMPDIR` to a folder on a disk with more room"; "Remove files from that disk, or set `TMPDIR` to a folder on another disk" (inodes); "Free some disk space, or set `TMPDIR` to a folder you can write to" (a write); "Set `TMPDIR` to a folder you can write to" (a temp folder that cannot be made, opened or read, its free space or real path that cannot be read, its lock that cannot be made or passed to the command, a link or `HEAD` that cannot be checked or removed); "Set `TMPDIR` to an absolute path" (a temp folder that cannot be found: only a relative one needs the working folder); "Set `TMPDIR` to a folder whose path has no ":""; "Set `TMPDIR` to a folder outside any repository"; "Replays cannot run on this machine until that entry is gone" (a repository at `/`); "Set `TMPDIR` to a folder on a disk that supports file locks"; "Use a smaller commit, or set `TMPDIR` to a folder on a faster disk" (the 60 s); "Run it again; if git fails the same way, re-clone the repo from a source you trust" (git failed). A draft that `scar learn` saves after a replay error or a check that could not run keeps that Fix and adds ", then scar lessons verify <id>"; for a disk without hard links, "Keep the repo on a disk that takes hard links (APFS, ext4), then run this again" |
| SC016 | 1 | `scar check --ci`, or `scar check` with a path named, skipped files: "<n> files could not be checked", with the skip line (see `scar check`) as its cause | A file nobody read must not pass as a clean run: in CI, or when that path was named. A link that leaves the repo, an absolute link, a file that is not a regular file or cannot be opened, one over 64 MB, or a binary file, a file in `.scarcheck` or a link into it that a lesson's `paths` name. A run that names no path only warns | "Make them regular files inside the repo, or allow skips: --allow-skip"; for a binary file, a file in `.scarcheck` or a link into it: "Narrow the paths of the lessons that name them, or allow skips: --allow-skip" |
| SC020 | 1 | A rules file block was edited by hand; or a file scar reads or writes in the repo is refused. A link that leaves the repo, goes into its git folder or into `.scarcheck` reads "<file> links outside this repo, so it was not changed" (or "links into the repo's git folder", "links into .scarcheck"), with the reason in Why ("<file> is a link that leaves the repo."). Any other refusal of a lesson, a state file, a rules file or `.husky/pre-commit` reads "<file> cannot be read: <reason>". A failed write reads "<file> cannot be written: <reason>". Past a lesson cap it reads ".scarcheck/lessons cannot be read: it holds more than 1000 lessons" or ".scarcheck/lessons cannot be read: it holds more than 8 MB of lessons"; a command that would add a lesson reads "No room for another lesson: .scarcheck/lessons holds 1000 lessons" or "No room for this lesson: .scarcheck/lessons would pass 8 MB" | Compiling would overwrite that edit; a link could send a local write anywhere. The reasons: "is not a regular file", "is an absolute link; make it relative", "is a link scar cannot read", "is a link" and "is a link, and scar reads and writes .scarcheck files only where they are" (`.scarcheck` or a file in it; when the link is a folder on the way, the reason starts with the link part: "<link> is a link, and scar reads and writes .scarcheck files only where they are"), "has more than one name (a hard link)" (appends), "is over <size>", "has too many parts or links", "changed while scar opened it", "cannot be opened: <errno text>", "holds more than 10000 entries" (a folder). A link is judged where the OS resolves it. For a lesson cap: "Scarcheck reads at most 1000 lesson files and 8 MB of lessons, so a repo cannot slow every hook or turn lessons off in secret. Past either, it reads none." | Move the text out of the block, make it a lesson, or `--force`; for a link out of the repo, "Replace the link with a file, or point it inside the repo" (into git's folder or `.scarcheck`: "Replace the link with a file, or point it at a file in the work tree"); for a linked `sync.json`, which names the part that is the link, "Delete the link, then run scar sync again"; for a read, "Delete or replace it, then run this again"; for a lesson cap, "Delete lesson files you no longer need from .scarcheck/lessons (archived lessons count too), then run this again"; for a write, "Free some space on its disk, or make its folder writable for you, then run this again" |
| SC021 | 0 | Over the token budget (warning; printed without the code for now) | The verified lessons need more tokens than the budget | Lowest-ranked lessons leave the text and keep their checks; raise `compile.budget` |
| SC030 | 2 | A config or lesson file does not parse; ".scarcheck/<file> is nested too deeply" (`config.toml` or `config.local.toml`); a config file scar refuses to read, "<file> cannot be read: <reason>" (the reasons are the SC020 list; a hook run says it on one line and checks nothing); a write that failed, "<file> cannot be written: <reason>" (never a crash report) | TOML or YAML error at the line shown; for a deep file, "Line <n> nests more than 4 deep (brackets, braces and the dots of a key), and scar does not read a config that deep."; a file scar will not follow or open | Fix that line, then run this again; `scar config edit`; for a write, "Free some space on its disk, or make its folder writable for you, then run this again" |
| SC040 | 0 | Two lessons conflict (warning; shown as `⇄ conflict` without the code for now) | One requires what the other forbids | The newer one is held back; `scar review` |
| SC041 | 1 | An agent settings file does not parse ("<file> is not valid JSON, so it was not changed", also when it nests more than 64 deep) or cannot be read ("<file> cannot be read, so it was not changed: <reason>", for a file that is not a regular file, is over 1 MB or cannot be opened; a user-scope file with no home folder says "the home folder is not known"); a failed write reads "<file> cannot be written: <reason>". A link is SC020, and so is every refusal of `.husky/pre-commit`. "git does not ignore .claude/settings.local.json here, so Scarcheck would add a file your team sees" (`scar hooks install claude-code --scope local` at a workspace root or in a linked worktree, and `scar init --local`; nothing is written) | Scarcheck will not rewrite a file it cannot read; for a deep file, "it nests more than 64 deep."; a local install must not add a file the team sees | Fix the file and run this again, or paste the block by hand: `scar hooks install <target> --dry-run`; for a write, "Free some space on its disk, or make its folder writable for you, then run this again"; for the ignore check, "Add .claude/settings.local.json to .git/info/exclude, then run this again" |
| SC043 | 1 | Both `pre-commit` and `pre-commit.local` exist | scar moves your hook to `pre-commit.local` and will not overwrite an older one | Merge or remove `.git/hooks/pre-commit.local`, then `scar hooks install pre-commit` |
| SC060 | 2 | No editor found | `VISUAL`, `EDITOR` and `core.editor` are empty and `vi` is missing | `export EDITOR="code --wait"` |
| SC070 | 2 | This needs an interactive terminal, or a candidate was not found or is ambiguous; "At a workspace root, pass at least 12 characters of the commit's sha, or run it with -C <repo>" (`scar learn` at a root with a ref name, a shorter id, or `--test` alone); "<sha> is in <n> repos here" (at a root, several repos hold the commit; nothing is written); "This candidate came from <worktree>; run scar learn --from-session there" (`worktree <id>`, or `the main checkout`) | A prompt was needed under `--no-input`, a pipe or CI; or a session prefix matches candidates from several sessions; at a root, "A ref name such as HEAD or a branch names a commit in every repo below <root>, and a shorter id can match a commit in a repo someone else controls."; for several repos, "Pick the repo whose history holds the fix:" and the repo paths; for a candidate, "Its fix commit is on that work tree's branch, and its edited files are that work tree's." | Pass the answer as a flag (named in the message), more of the session id, or a candidate id; at a root, one `scar -C <repo> <the command line>` per set-up repo (up to 5 for a short id, then "and N more"), every argument quoted; for a candidate, "cd to that work tree, then scar learn --from-session <id>" |
| SC099 | 10 | Something broke inside scar | A bug, not something you did | A local crash report path is printed; nothing was sent. Attach it to an issue |

An internal error looks like this:

```text
$ scar compile
✗ Something broke inside scar. This is a bug, not something you did.
  compile/cursor: index out of range [3] with length 3
  A report is at ~/.cache/scarcheck/crash-2026-10-25T140311.txt. Nothing was sent.
› Attach it to an issue: github.com/optimumtechfusion/scarcheck/issues/new
  SC099 · exit 10
```

## 11. Copy style

1. **Lead with the outcome.** `✓ L-142 verified`, not "Verification process completed".
2. **Numbers and states, not adjectives.** "2 repeats in 2 files", "check fails on a41f9e2^, passes on a41f9e2", "Sent 2.1 KB".
3. **Errors in three parts**: what happened, why, what to do. Headline under 70 characters. Never blame: "The code expired", not "You took too long".
4. **One idea per line**, 80 columns as the target, wrapped to the terminal with a two-space indent.
5. **Name lessons by id and rule** in anything a person reads once ("L-142 Use pnpm. Never npm or yarn in this repo."). The id alone is fine in tables and repeats.
6. **Commands are pasteable as printed**, in bold, placeholders in `<angle brackets>`. At most two `›` hints per output, only when there is a next step.
7. **Sentence case.** No exclamation marks. No "please", "oops", "simply", "just", "successfully". No "Error:" or "Warning:" prefixes: the symbol says it.
8. **Tense**: past for what was done ("Created", "Pushed 1"), present for state ("1 needs you").
9. **Time**: relative under 7 days ("12 min ago", "4 days ago"), then a date ("Oct 21"). JSON uses RFC 3339 in UTC.
10. **Units**: ms under one second, then seconds with one decimal ("0.4s"); KB and MB with one decimal; thousands separators in text, never in JSON.
11. **Separators**: ` · ` between facts on one line, `→` for "becomes", `:` before a list. No long dashes.
12. **Agent-facing text** is imperative and plain, at most six lines, gives the exact command to run instead, has no capitals or threats, and never asks the agent to run `scar learn` or edit lessons. Lesson decisions belong to people.
13. **Privacy claims are specific**: "lesson text and metadata, no transcripts or repo files", with the byte count. The lesson text can contain code. The line does not say the repository was uploaded.
14. **Names**: "Scarcheck" in prose, `scar` in commands, `scarcheck` in machine strings. No emoji. No "AI-powered".

## 12. Open questions

1. **Codex hook schema.** Settled: Codex reads `hooks.json` (user and project) with the same events, matchers and exit-2 contract as Claude Code; see section 7. Still open: the minimum `codex-cli` version with hooks, and whether a `notify` fallback is worth building for older ones.
2. **Claude Code hook chrome.** The "hook blocked this call" line in the mockups is Claude Code's and changes by version. Recheck the exit-2 and `systemMessage` behaviour against current docs at build time.
3. **Cursor hooks.** Cursor exposes hooks in recent versions. Decide whether `scar hooks install cursor` ships in v1 or later; until then Cursor gets the rules file only.
4. **Token counting.** Pick the tokenizer per target (one BPE for all, or per vendor) and measure the error against real counts.
5. **Install names.** `scarcheck.dev/install`, the `scarcheck-cli` npm package and the `optimumtechfusion/setup-scarcheck` action are placeholders until the first release.
