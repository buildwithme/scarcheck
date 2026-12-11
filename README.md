<p align="center">
  <img src="docs/assets/banner.png" alt="Scarcheck: your agent made that mistake once. Make it the last time." width="100%">
</p>

<p align="center">
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-Apache%202.0-FFB224" alt="License: Apache 2.0"></a>
  <img src="https://img.shields.io/badge/works-offline-13120F" alt="Works offline">
  <img src="https://img.shields.io/badge/agents-Claude%20Code%20%C2%B7%20Codex%20%C2%B7%20Cursor%20%C2%B7%20Cline%20%C2%B7%20Copilot-555" alt="Agents">
</p>

<p align="center">
  <b>Lessons with checks for AI coding agents.</b><br>
  You correct your agent once. Scarcheck turns the fix into a lesson with a check,<br>
  writes it into every agent's rules file, and catches the mistake if it ever comes back.
</p>

<p align="center">
  <a href="https://scarcheck.tech/">Website</a> ·
  <a href="https://scarcheck.tech/docs/quickstart/">Quickstart</a> ·
  <a href="bench/">Memory test</a> ·
  <a href="design/cli/cli.md">CLI spec</a>
</p>

---

<p align="center">
  <img src="docs/assets/demo.gif" alt="A terminal: scar learns a lesson from a fix commit, catches the same mistake in a new commit, and writes the lesson into CLAUDE.md" width="820">
</p>

## Why

Coding agents forget. Memory tools help them remember, but remembering is not the same as not doing it again. A rule in `CLAUDE.md` is advice: the agent can still miss it, and nothing stops the commit.

Scarcheck adds the missing half: **proof**. Every lesson carries a check. The check runs in your agent's hooks, in pre-commit and in CI, so a repeat is caught where it happens, not in review three days later.

<table>
<tr>
<th width="50%">Without Scarcheck</th>
<th width="50%">With Scarcheck</th>
</tr>
<tr>
<td>

```text
You:    Don't call fetch directly, use our http wrapper.
Agent:  Fixed!
        ... two weeks, new session ...
Agent:  export const list = () => fetch("/api/teams");
        ✓ committed
```

</td>
<td>

```text
$ git commit
✗ L-001  Use the http wrapper, not raw fetch.
  src/teams.ts:1:27
      1 │ export const list = () => fetch("/api/teams");
        │                           ^^^^^^
1 repeat in 1 file · 36ms   → commit blocked
```

</td>
</tr>
</table>

## How it works

```mermaid
flowchart LR
    A["You correct the agent<br/>or commit a fix"] --> B["scar learn<br/>lesson + check"]
    B --> C{"Replay on git history:<br/>fails before the fix,<br/>passes after?"}
    C -- no --> D["Stays a draft"]
    C -- yes --> E["Verified lesson<br/>.scarcheck/lessons/L-001.md"]
    E --> F["scar compile<br/>CLAUDE.md · AGENTS.md · Cursor · Cline · Copilot"]
    E --> G["scar check<br/>agent hooks · pre-commit · CI"]
    G --> H["Repeat caught<br/>before it lands"]
```

1. **Learn.** `scar learn --from-commit <fix>` (or from a correction the agent hook spotted) records the rule and a check: a `grep`, a `file-absent` or a `command`.
2. **Verify.** Scarcheck replays the check on your history. It must fail on the commit before the fix and pass after it. No proof, no lesson: unverified lessons stay drafts.
3. **Teach.** `scar compile` writes verified lessons into the rules file of every agent you use, inside a managed block. Your own text is never touched.
4. **Catch.** `scar check` runs the checks on staged changes, in CI, and in Claude Code and Codex hooks. A guard can stop a bad shell command before it runs.

Everything is plain Markdown in your repo, reviewed in pull requests like code. Commit `.scarcheck/` and your whole team gets the lessons through git.

## The memory test

Numbers, not promises. [`bench/`](bench/) holds 24 real kinds of agent mistakes in 6 groups. Each case learns one lesson by replay, then tries the same mistake again, the same mistake written differently, and a normal change nearby. Run it yourself in about 20 seconds: `cd bench && go run . -check`.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="bench/charts/catch-by-group-dark.svg">
    <img src="bench/charts/catch-by-group.svg" alt="Mistakes caught at commit, by group: repeats 24 of 24, variants 23 of 24, false alarms 0 of 24" width="760">
  </picture>
</p>

| | Caught by `scar check` | Rule only in `CLAUDE.md` |
|---|---|---|
| Repeats (same mistake) | **24 / 24** | 0 / 24 |
| Variants (written differently) | **23 / 24** | 0 / 24 |
| False alarms on clean changes | **0 / 24** | 0 / 24 |

The one miss is honest: `yaml.load(x)` versus `yaml.load(x, Loader=SafeLoader)` split over two lines cannot be told apart by a line-based grep. The `CLAUDE.md` column is not a model run: a rule there is advice the agent reads, and nothing runs it at commit time.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="bench/charts/hook-latency-dark.svg">
    <img src="bench/charts/hook-latency.svg" alt="Agent hook latency: about 20 ms with 10 lessons, 25 ms with 100, 87 ms with 1,000" width="760">
  </picture>
</p>

The agent hook adds about 20 to 25 ms per tool call with up to 100 lessons. At 1,000 lessons it passes its own 50 ms budget, because every call reads every lesson; an index is on the list. Full tables and the machine they ran on: [`bench/results.md`](bench/results.md).

## Quick start

**Install** (macOS and Linux; Windows through WSL):

```sh
# From a release
os=$(uname -s | tr A-Z a-z); arch=$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')
curl -fsSL "https://github.com/optimumtechfusion/scarcheck/releases/latest/download/scarcheck_${os}_${arch}.tar.gz" | tar xz
sudo mv "scarcheck_${os}_${arch}/scarcheck" /usr/local/bin/ && sudo ln -sf scarcheck /usr/local/bin/scar

# Or from source (Go 1.25+)
git clone https://github.com/optimumtechfusion/scarcheck && cd scarcheck/cli && go build -o ~/.local/bin/scar .
```

**See the whole loop** in a throwaway repo, with no hooks installed:

```sh
bash cli/demo.sh
```

**Use it in your repo:**

```sh
scar init                    # creates .scarcheck/, installs hooks for the agents it finds and pre-commit
scar learn --from-commit <fix-sha> --rule "Use the http wrapper, not raw fetch." \
           --check 'grep:\bfetch\(@src/**/*.ts'   # without --rule: the commit subject; without --check: drafted only when the fix deleted a file
scar compile                 # writes verified lessons into every agent's rules file
scar check --staged          # what the pre-commit hook runs
scar doctor --fix            # finds setup problems and applies the safe fixes
```

To undo everything: `scar hooks uninstall`, delete `.scarcheck/` and the `scarcheck:start` … `scarcheck:end` block in your rules files.

## Scarcheck and memory tools

Memory tools and Scarcheck do different jobs. Use both: memory for context, Scarcheck for proof.

| | Scarcheck | Claude Code auto memory | claude-mem | Vectorize Hindsight | Mem0 |
|---|---|---|---|---|---|
| Catches a repeat with a check at commit and in CI | ✓ | — | — | — | — |
| Needs no AI model to save or recall | ✓ | — | — | — | — |
| Lessons are plain files reviewed in pull requests | ✓ | — | — | — | — |
| Remembers broad project context and past work | — | ✓ | ✓ | ✓ | ✓ |
| Works with several agents | ✓ | — | ✓ | ✓ | ✓ |

Based on each project's public docs in November 2026. Corrections welcome in an issue.

## Privacy

Scarcheck makes no network calls. The CLI and its hooks run fully offline. Session transcripts and your repository's files never leave your machine. There is no account, no telemetry and no server.

## FAQ

<details>
<summary><b>Does it slow my agent down?</b></summary>

The hook adds about 20 ms per tool call with a normal number of lessons, measured in <a href="bench/">the memory test</a>. Every hook run has a hard 2.5 s timer. An internal error lets the tool call through, unless you set <code>guards.fail = "closed"</code>.
</details>

<details>
<summary><b>What can a check be?</b></summary>

A regex over path globs (<code>grep</code>), a path that must not exist (<code>file-absent</code>), or any shell <code>command</code>. A command check runs on your machine only after you trusted it once at a terminal, so a lesson pulled from git cannot run code you never saw.
</details>

<details>
<summary><b>Which agents does it support?</b></summary>

Rules files: Claude Code (<code>CLAUDE.md</code>), Codex (<code>AGENTS.md</code>), Cursor, Cline and GitHub Copilot. Hooks: Claude Code and Codex. Any agent is covered by pre-commit and CI.
</details>

<details>
<summary><b>What if a lesson is wrong for one line?</b></summary>

Allow that line with a <code>scar:allow L-001 &lt;reason&gt;</code> comment on it or the line above. The reason stays in the code for review. To retire a lesson, run <code>scar lessons archive L-001 --reason "..."</code>.
</details>

<details>
<summary><b>Isn't this just a regression test with extra steps?</b></summary>

The check often is one: a regex, a missing path, or any command, so your own test, linter or Semgrep rule works as a check. Scarcheck does the steps that usually get skipped after you correct an agent. It proves the check fails on the broken commit and passes on the fix. It writes the rule into each agent's rules file. It runs the check in agent hooks, pre-commit and CI, and keeps the reason, the proof and the check together in one reviewed file.
</details>

<details>
<summary><b>When should I not use Scarcheck?</b></summary>

When a mistake is already caught by your tests, a linter or an agent permission rule. When the correction is a matter of taste, like tone or code style a tool cannot check. Use your memory tool or rules file for those. Scarcheck is for mistakes a check can catch and that nothing catches yet.
</details>

<details>
<summary><b>I used Scarline. What changes?</b></summary>

Only the name. The `scar` command stays. The first run moves your repo's <code>.scarline/</code> to <code>.scarcheck/</code> with its lessons, and <code>scar compile</code> replaces the old blocks in your rules files. Commit both changes.
</details>

<details>
<summary><b>Is it free?</b></summary>

Yes. Apache 2.0, no paid plan, no account.
</details>

## Contributing

Bug reports, new [benchmark cases](bench/README.md) and real mistakes your agent repeats are all welcome. Start with [CONTRIBUTING.md](CONTRIBUTING.md). Architecture: [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md). The CLI spec, word for word: [design/cli/cli.md](design/cli/cli.md).

## License

[Apache License 2.0](LICENSE). Copyright 2026 OPTIMUMTECH FUSION SRL. See [NOTICE](NOTICE).
