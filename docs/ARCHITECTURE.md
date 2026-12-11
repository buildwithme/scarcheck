# Scarcheck architecture

Short on purpose. The product spec is `design/cli/cli.md`.

## The rule everything follows

Session transcripts and the repository's files never leave the developer's machine. An approved lesson's rule, body and checks can contain code the person wrote into the lesson.

- The CLI reads agent transcripts locally, only to suggest lessons. Nothing is approved automatically.
- Lessons live in the repo, in a committed `.scarcheck/` folder. Teammates get them through git. A repo set up with `scar init --local` keeps them in a git-ignored `.scarcheck/` on that machine instead.
- The CLI never touches the network. Neither do the hooks.

## Monorepo layout

| Path | What | Status |
|---|---|---|
| `cli/` | `scar`, the local CLI: learn, check, compile, hooks | chunk 1, built |
| `web/` | Website and docs (Astro, static, on Cloudflare Pages) | built |
| `design/cli/`, `docs/` | CLI spec, architecture | |

## Tech choices

- **CLI in Go** (module `github.com/optimumtechfusion/scarcheck/cli`, package `main`). Agent hooks run on every tool call. The `scar` binary starts in about 2 ms and a PreToolUse hook takes about 3 ms (p50, measured on the box). A Node CLI would spend 40 ms or more just starting up. Go also ships one static binary per OS for brew, npm wrapper and curl installs, and its standard library covers regexp, JSON, exec, globs and timeouts.
- **Dependencies:** `gopkg.in/yaml.v3` for lesson front matter and `github.com/BurntSushi/toml` for `config.toml`. Both are stdlib-grade with no transitive dependencies. There is no CLI framework: flags are parsed by hand so they appear anywhere, as the spec requires.
- **Git through the `git` binary**, not a library. Every user has it, it handles worktrees and config correctly, and `git grep`, `git show` and `git log` give us history replay for free.
- **No database locally.** Lessons are Markdown files and runtime state is JSONL under `.scarcheck/state/` (gitignored). These are diffable, mergeable and reviewable in PRs.

## The `.scarcheck/` folder

```
.scarcheck/
  config.toml          committed: targets, budgets, check timeout, hook and guard policy
  lessons/L-001.md     committed: one lesson per file
  .gitignore           ignores state/, cache/, config.local.toml
  state/               local only, files 0600, its own .gitignore: candidates.jsonl, sessions/ (and
                       sessions/<w>/ for each worktree that borrows this folder),
                       events.jsonl, hooks.jsonl, allowances.jsonl (HMAC-signed, flock), trusted.jsonl, hook-backups/
```

Agent hooks are installed in each agent's own file: Claude Code in `.claude/settings.json` (or the user or local scope), Codex in `~/.codex/hooks.json` (user, the default) or `<repo>/.codex/hooks.json` (project). Codex's `hooks.json` has the same shape as Claude Code's `hooks` object: events `SessionStart`, `UserPromptSubmit`, `PreToolUse` (matcher `Bash|apply_patch`), `PostToolUse` (`apply_patch`) and `Stop`, timeouts in seconds, exit 2 blocks. Codex's older `config.toml` `notify` program is not used. The key that signs `scar:allow` grants lives outside the repo, in `os.UserConfigDir()/scarcheck/allow.key`.

A lesson is YAML front matter followed by a Markdown body (why and fix):

```markdown
---
id: L-002
rule: Use dayjs, not moment.
scope: repo                      # a label in chunk 1; checks carry their own paths
status: verified                 # draft | verified | archived (stale/expiring/conflict are derived)
evidence:
  - commit: bd367ac Replace moment with dayjs
    correction: Claude Code session 3f2a, turn 2   # a reference only; the transcript stays local
checks:
  - grep: from "moment"
    paths: ['*.js']
  # - file-absent: package-lock.json
  # - command: pnpm lint --rule no-moment
  # - block-command: '^npm (i|install)\b' # guard: the agent hook blocks it before it runs
proof:
  before: {commit: 8c1e0aa, result: fail}   # the check catches the mistake at the parent commit
  after: {commit: bd367ac, result: pass}
  verified_at: "2026-10-25T16:49:34Z"
  scar: 0.1.0
learned_by: alex@acme.dev
review_after: "2027-01-23"
---
Learned from bd367ac: Replace moment with dayjs
```

A lesson is verified only when its check fails before the fix and passes after it. Otherwise it stays a draft (SC010) and is never compiled into rules files.

Compiled output goes into a managed block in each agent's rules file: `CLAUDE.md`, `AGENTS.md`, `.cursor/rules/scarcheck.mdc`, `.clinerules/scarcheck.md` (or a block in a `.clinerules` file, if you have one), `.github/copilot-instructions.md`. The block sits between `<!-- scarcheck:start v1 sha=... -->` and `<!-- scarcheck:end -->`, and the sha is a hash of its content. `.cursor/rules/scarcheck.mdc` belongs entirely to Scarcheck. Text outside the block is never touched. A hand edit inside the block is detected (SC020) and kept unless you pass `--force`.

## Workspaces

A workspace is a folder with several independent git repos and their worktrees (`~/dev/acmeco`). Sessions start at its root, inside a nested repo, or in a worktree, so the lessons that judge a file come from the file, not from where the session started. Spec and acceptance checks: `docs/specs/workspace.md`. Code map and differences: `cli/README.md`, "Workspaces".

**The home of a path.** Every lookup starts from a path (an edited file, a hook's `cwd`, `-C`). Step 1 starts no git process: it walks up from the path to its git work tree `T` and gives `T` one home, the folder that holds `.scarcheck/`:

| Home | When | What it means |
|---|---|---|
| own | `T/.scarcheck/config.toml` exists | the repo's lessons, as before |
| borrowed | `T` is a linked worktree and its main checkout has `.scarcheck/config.toml` | the main checkout's lessons, found through the git common dir; a `.scarcheck/` in the worktree itself is ignored and warned about |
| outer | `T` has none, and a set-up work tree `O` sits above it | `O`'s lessons, only for the files `O`'s index tracks (step 2 asks with one `ls-files`); a real nested repo, whose files `O` does not track, is its own |
| none | nothing above is set up | not a set-up repo; no git process starts |

A nested repo, a submodule and a linked worktree are each their own repo, so the outer repo's lessons no longer judge a nested repo's files. Step 2 runs the full repo check on `T`; for a borrowed home it also requires the main checkout to be owned by you and its `.git` to be the very common dir step 1 saw, and `homeFiles()` opens the home by handles and checks that again, so a swap in between is SC002. `Repo.Root` stays the work tree (git calls, checked files, paths) and `Repo.Home` is the folder that holds `.scarcheck/`. A worktree that borrows keeps its session files in `state/sessions/<w>/`, where `<w>` comes from its worktree id; events, allowances, trust and lessons are shared by every work tree of the home. `agent_allow` is honored only for an own home whose `config.toml` is tracked at `HEAD` and is byte for byte that blob; a borrowed or untracked config never turns it on.

**The scan of set-up repos.** Typed commands at a folder with no home, and the session-start hook, find the set-up repos below a folder: breadth first, 3 levels, 2000 folders, by handles with no following of links, never entering a repo, a `.git`-like, `.scarcheck`-like or `node_modules` folder, or another device. A hook stops it at 30 ms and never scans from your user folder. Each result carries the folder's identity, and `openRepo` requires the same file, so a folder swapped after the scan is SC002.

**What the hooks do with it.** The protections run first and start no git process: file tools are refused for the allow key, the session records, `.scarcheck/state` and the two `config` files under any `.scarcheck/` on the way up (and by text for any path ending in `.scarcheck/config.toml`, set up or not); shell commands that name `.scarcheck/state`, `SCAR_ALLOW` or the agent markers are refused as before, and away from a home only when the command runs `scar` or `git`. Then each named path goes to its own repo (at most 8 work trees per hook call), and that repo's lessons judge it relative to its own root. A shell tool is judged by the `cwd`'s repo only. Stop and correction matching use the `cwd`'s repo; at a `cwd` with no home they do nothing. A root session's session start prints one line of repo paths and lesson counts.

**The session record.** A block in a repo that is not the `cwd`'s must still be allowable from the prompt. Each session has an append-only log in the config home folder, `sessions/<session>.jsonl` (0600, `flock` around each append), with two kinds of line: `touch` (the session edited a file in a work tree) and `block` (a lesson blocked, with the repo label the block message printed). Each line carries a MAC made with the allow key, so a forged or edited line is ignored. Nothing in it is a grant: `scar:allow L-001 <reason>` or `scar:allow <repo>/L-001 <reason>` writes an allowance only in a home that both the record and that home's own session state show as blocked, and a label that matches two homes writes nothing. Records older than 14 days are removed at session start.

**The trust gate.** A `command` check runs later in your own `scar check` and pre-commit hook, outside any agent's sandbox, so `scar learn` and `scar lessons verify` record trust only after a yes to "Trust this command on this machine? <command> [y/N]". The question goes to `/dev/tty` and only while `scar` holds the terminal's foreground group. It is not asked with `--yes`, `--no-input`, no terminal, or in an agent shell. An agent shell is the agent markers (`CLAUDE_CODE_CHILD_SESSION`, `CODEX_THREAD_ID`) or a parent process that is an agent: a short name `claude`, `Claude` or `codex`; a last path part or `argv[0]` of `claude` (the CLI started through its `.local/bin/claude` link); a path with `Claude.app` or `claude/versions`; an argument with `@anthropic-ai/claude-code`. An unreadable step, and a Linux step whose parent is 0 (outside the pid namespace), count as agents. It is a guard rail, not a wall: a process the agent detaches from itself has no agent parent.

**Compile in a workspace.** The workspace of a repo is the git work tree that holds its home. A repo whose `config.toml` git ignores and that tracks nothing under `.scarcheck/` (`scar init --local`, or a `.git/info/exclude` entry) compiles into its workspace's rules files, in its own block marked `<!-- scarcheck:start v1 sha=... repo=<rel> -->` and `<!-- scarcheck:end repo=<rel> -->`, where `<rel>` is its path from the workspace. A compile replaces only its own block. A repo that shares its config compiles into its own files, so a cloned repo someone else controls cannot write into the workspace's. A `<rel>` or a config value that could end a block is refused (SC001). `scar compile` names a workspace file by its full path.

**Differences from the spec.** The build follows it; the review runs changed or added: an agent is also a step whose executable path or `argv[0]` ends in `claude`; a Linux step with parent 0 counts as an agent; file tools are refused for any `.scarcheck/config.toml` and `config.local.toml` path by text; `scar check` and `scar learn` take the root path when step 2 rejects an outer candidate; `scar init --local`'s ignore check is SC041; `scar learn --from-commit` at a root takes 12 to 64 hex characters (SC070 otherwise); and the spec's accepted limits gained three: a fake `HEAD`, `objects` and `refs` folder ends the walk, a clone's committed `.gitignore` that lists `.scarcheck/` makes it local only, and new files in an agent-made repo are judged by the outer pre-commit, not at edit time.
