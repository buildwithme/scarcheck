package main

// Help texts, verbatim from design/cli/cli.md section 6.

var helpTexts = map[string]string{
	"root": `hindsight %VERSION% - lessons, not memories, for AI coding agents

Usage
  hs <command> [flags]

Start
  init        Set up Hindsight in this repo
  learn       Turn a correction or a fix into a verified lesson
  check       Catch repeats of your lessons in code
  compile     Write lessons into every agent's rules file

Lessons
  lessons     List, show, edit, verify, archive, export, import
  review      Work through conflicts, stale lessons and drafts

Machines and team
  sync        Sync lessons with your workspace
  login       Sign in with a device code
  logout      Sign out on this machine
  whoami      Show account, workspace, plan and device

Setup and health
  hooks       Install agent, pre-commit and CI hooks
  status      What applies here, what was caught, what needs you
  doctor      Find setup problems and fix them
  config      Read and change settings
  upgrade     Update hs to the latest version

Global flags
  -C <dir>          Run as if started in <dir>
  --json            Machine-readable output on stdout
  --color <when>    auto, always or never (NO_COLOR works too)
  --no-input        Never prompt; on by default in CI
  --offline         Never use the network
  -q, --quiet       Errors only
  -v, --verbose     More detail; -vv adds timings
  -h, --help        Help for any command
  -V, --version     Print the version

Docs: hindsight.dev/docs/cli · Bug report: hs doctor --report
`,
	"init": `hs init - set up Hindsight in this repo

Usage
  hs init [flags]

Creates .hindsight/ with a config and an empty lessons folder,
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
                     .hindsight/, hooks are local only; in a
                     workspace, lessons compile into its files
  --import           Import existing rules as drafts, no prompt
  --no-import        Skip the import question
  --link             Link the repo to your workspace (signed in)
  -y, --yes          Accept every default

Examples
  hs init
  hs init --yes --no-import
  hs init --targets claude-code,codex --hooks claude-code,pre-commit

Exit codes: 0 ok · 2 usage · 3 not a git repository
`,
	"learn": `hs learn - turn a correction or a fix into a verified lesson

Usage
  hs learn [evidence] [flags]

A lesson needs evidence and a check. Hindsight drafts both,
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
                          passes on the fix; hs never runs it

Flags
  --draft                 Save without verifying
  --compile               Compile rules files once verified
  --dismiss [<id>]        Drop a candidate for good
  -y, --yes               Accept the drafted rule and checks

Examples
  hs learn
  hs learn --from-commit a41f9e2
  hs learn --from-pr 812 --scope org
  hs learn --from-commit 3c9d1e0 --test "pnpm vitest tz.spec.ts"

Exit codes: 0 verified · 1 not verified, saved as draft
            2 usage · 3 not initialized
`,
	"check": `hs check - catch repeats of your lessons in code

Usage
  hs check [paths...] [flags]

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
  // hs:allow L-131 <reason>      on the line or the line above

Examples
  hs check --staged
  hs check --ci --base origin/main
  hs check --lesson L-131 apps/web/src

Exit codes: 0 no repeats · 1 repeats found · 2 usage
            3 not initialized
`,
	"compile": `hs compile - write lessons into every agent's rules file

Usage
  hs compile [flags]

Writes verified lessons into each target, inside a block that
Hindsight owns. Text outside the block is never touched. Drafts,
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
  hs compile
  hs compile --dry-run --budget 1000
  hs compile --check

Exit codes: 0 ok · 1 out of date or a hand edit · 2 usage
            3 not initialized
`,
	"lessons": `hs lessons - list, show and manage lessons

Usage
  hs lessons <subcommand> [flags]

Subcommands
  ls                  Lessons that apply here
  show <id>           Rule, checks, proof, evidence, catches
  edit <id>           Open in $EDITOR, validate, verify again
  verify <id>         Replay the check against history
  archive <id>        Out of rules files, checks stop
  restore <id>        Undo an archive
  export              JSON, JSONL or Markdown on stdout
  import <file|url>   From an export or a lesson pack, as drafts

ls filters
  --state <state>     verified, draft, stale, conflict, failing,
                      archived (repeatable)
  --scope <scope>     repo, org, personal
  --repo <name>       Another repo in your workspace
  --by <email>        Learned by
  --sort <key>        caught (default), recent, id
  --all               Every lesson in the workspace

Examples
  hs lessons ls --state stale --state conflict
  hs lessons show L-142
  hs lessons verify L-145 --search-history
  hs lessons export --format json > lessons.json

Exit codes: 0 ok · 1 verify failed · 2 usage or unknown id
            3 not initialized
`,
	"review": `hs review - work through conflicts, stale lessons and drafts

Usage
  hs review [<id>] [flags]
  hs review resolve <id> <action> [--reason "<text>"]

Opens a full-screen queue in an interactive terminal. Without
one, use --list and resolve.

Flags
  --kind <kind>    conflict, stale, draft, failing (repeatable)
  --mine           Only lessons you learned or were assigned
  --all            Every repo in the workspace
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

Exit codes: 0 ok · 2 usage or no terminal · 4 not allowed
`,
	"sync": `hs sync - sync lessons with your workspace

Usage
  hs sync [status | pull | push] [flags]

With no subcommand, pulls then pushes. Sends approved lesson
text and metadata: the rule, why, fix text and checks, and
commits by sha only. That text can contain code. The rule is
sent as you approved it. Without --rule, hs learn --from-commit
makes it from the commit subject. It does not send transcripts
or repository files. Needs an origin remote on a host like GitHub.

Subcommands
  status                 Not built yet
  pull                   Fetch changes, recompile if they apply
  push                   Send local lesson changes

Flags
  --dry-run              Print exactly what would be sent
  --prefer <side> <id>   Settle a same-field edit, a first-sync copy of the
                         same lesson, or a server delete: local, remote
  --no-compile           Do not recompile after pulling

Examples
  hs sync
  hs sync --dry-run
  hs sync --prefer local L-142

Exit codes: 0 ok · 1 local state is a link (HS020)
            2 usage, a lesson was not pushed, or the server refused the pull
            3 not initialized · 4 sign in or plan needed
            5 network, rate limit, no Hindsight API at HINDSIGHT_API,
              or sync conflict (HS031: edited or deleted on the server;
              hs sync push: keep it with hs sync push --prefer local <id>)
`,
	"hooks": `hs hooks - install agent, pre-commit and CI hooks

Usage
  hs hooks install [targets...] [flags]
  hs hooks status
  hs hooks uninstall [targets...]
  hs hooks test <target>   Not built yet

Targets
  claude-code   .claude/settings.json: SessionStart, UserPromptSubmit,
                PreToolUse, PostToolUse, Stop
  codex         ~/.codex/hooks.json: the same five events;
                trust them once in Codex with /hooks
  pre-commit    husky, lefthook, pre-commit or .git/hooks
  ci            .github/workflows/hindsight.yml, or a snippet

Flags
  --scope <s>        claude-code: project (default), user, local
                     codex: user (default), project
  --dry-run          Print the change, write nothing
  --statusline       claude-code: caught repeats in the status line
  --absolute-path    Pin the full path of hs in hook commands

Examples
  hs hooks install claude-code codex
  hs hooks install ci --dry-run

Exit codes: 0 ok · 1 could not write safely · 2 usage
`,
	"doctor": `hs doctor - find setup problems and fix them

Usage
  hs doctor [flags]

Checks the binary, PATH as your agents see it, git, config,
lessons, rules files, hooks and their latency, check tools,
sign-in and the connection. Changes nothing unless --fix.

Flags
  --fix        Apply the safe fixes it lists
  --offline    Skip the network checks
  --report     Write a redacted report file for a bug report.
               Nothing is uploaded.

Exit codes: 0 no problems · 1 problems found · 3 not initialized
`,
	"login": `hs login - sign in with a device code

Usage
  hs login [flags]

Shows a one-time code and opens the server's device page. Approve
it in the browser where you are signed in. The server is the
HINDSIGHT_API URL (no default yet). The token is stored in
~/Library/Application Support/hindsight/credentials on macOS and
~/.config/hindsight/credentials on Linux (mode 600), and is only
sent to that server. Nothing from your repos is sent. Agents
cannot run hs login or hs logout.

Flags
  --no-browser          Print the link, do not open a browser
  --token-stdin         Read a CI token from stdin instead

Related
  hs logout             Sign out, revoke this device's token
                        (an API key is only forgotten here)
  hs logout --all-devices
  hs whoami             Account, workspace, plan and device

Examples
  hs login
  HINDSIGHT_API=http://127.0.0.1:8788/api/v1 hs login
  hs login --token-stdin < token.txt

Exit codes: 0 ok · 2 agent shell, empty stdin, or signed in to another server
            4 code expired or denied, bad token, unknown workspace
            5 network, rate limit, or no API at HINDSIGHT_API
`,
	"status": `hs status - what applies here, what was caught, what needs you

Usage
  hs status [flags]

Flags
  -q, --quiet    Only items that need you; nothing if none
  --json         Machine-readable

Exit codes: 0 ok · 3 not initialized
`,
	"upgrade": `hs upgrade - update hs to the latest version

Usage
  hs upgrade [flags]

Downloads the release for this platform, checks its SHA-256 and
signature, and swaps the binary. Installed with Homebrew or npm?
It prints the command to run instead.

Flags
  --check           Only report whether an update exists
  --version <v>     Install a specific version
  --channel <c>     stable (default) or beta

Exit codes: 0 updated or up to date · 1 could not replace
            the binary · 5 network
`,
	"config": `hs config - read and change settings

Usage
  hs config list [--scope <s>] [--all]
  hs config get <key>
  hs config set <key> <value> [--scope <s>]
  hs config unset <key> [--scope <s>]
  hs config edit [--scope <s>]
  hs config path

Scopes, lowest priority first
  user    ~/.config/hindsight/config.toml
  repo    .hindsight/config.toml (default, committed)
  local   .hindsight/config.local.toml (git-ignored)
Environment variables and flags override all three.

Examples
  hs config set compile.budget 1200
  hs config set hooks.quiet true --scope local
  hs config get compile.targets

Exit codes: 0 ok · 2 unknown key or bad value · 3 not initialized
`,
}

func init() { helpTexts["logout"], helpTexts["whoami"] = helpTexts["login"], helpTexts["login"] }
