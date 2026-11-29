package main

// Help texts, verbatim from design/cli/cli.md section 6.

var helpTexts = map[string]string{
	"root": `scarline %VERSION% - lessons, not memories, for AI coding agents

Usage
  scar <command> [flags]

Start
  init        Set up Scarline in this repo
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

Docs: buildwithme.github.io/scarline/docs/ · Bug report: scar doctor --report
`,
	"init": `scar init - set up Scarline in this repo

Usage
  scar init [flags]

Creates .scarline/ with a config and an empty lessons folder,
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
                     .scarline/, hooks are local only; in a
                     workspace, lessons compile into its files
  --import           Import existing rules as drafts, no prompt
  --no-import        Skip the import question
  -y, --yes          Accept every default

Examples
  scar init
  scar init --yes --no-import
  scar init --targets claude-code,codex --hooks claude-code,pre-commit

Exit codes: 0 ok · 2 usage · 3 not a git repository
`,
	"learn": `scar learn - turn a correction or a fix into a verified lesson

Usage
  scar learn [evidence] [flags]

A lesson needs evidence and a check. Scarline drafts both,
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
`,
	"check": `scar check - catch repeats of your lessons in code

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
`,
	"compile": `scar compile - write lessons into every agent's rules file

Usage
  scar compile [flags]

Writes verified lessons into each target, inside a block that
Scarline owns. Text outside the block is never touched. Drafts,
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
`,
	"lessons": `scar lessons - list, show and manage lessons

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
`,
	"review": `scar review - work through conflicts, stale lessons and drafts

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
`,
	"hooks": `scar hooks - install agent, pre-commit and CI hooks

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
  ci            .github/workflows/scarline.yml, or a snippet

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
`,
	"doctor": `scar doctor - find setup problems and fix them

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
`,
	"status": `scar status - what applies here, what was caught, what needs you

Usage
  scar status [flags]

Flags
  -q, --quiet    Only items that need you; nothing if none
  --json         Machine-readable

Exit codes: 0 ok · 3 not initialized
`,
	"config": `scar config - read and change settings

Usage
  scar config list [--scope <s>] [--all]
  scar config get <key>
  scar config set <key> <value> [--scope <s>]
  scar config unset <key> [--scope <s>]
  scar config edit [--scope <s>]
  scar config path

Scopes, lowest priority first
  user    ~/.config/scarline/config.toml
  repo    .scarline/config.toml (default, committed)
  local   .scarline/config.local.toml (git-ignored)
Environment variables and flags override all three.

Examples
  scar config set compile.budget 1200
  scar config set hooks.quiet true --scope local
  scar config get compile.targets

Exit codes: 0 ok · 2 unknown key or bad value · 3 not initialized
`,
}
