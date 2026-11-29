# Scarline memory test

A repeatable test of one claim: once a mistake is a lesson, `scar` catches it when it comes back. It runs offline with the real CLI and real git, and writes the numbers the root README quotes.

```sh
cd bench
go run .          # all cases + timing; writes results.json, results.md, charts/*.svg (about 90 s)
go run . -check   # cases only, for CI; exit 1 if a repeat is missed or a clean change is flagged (about 20 s)
```

Needs Go 1.25 and git. The runner is stdlib only. It builds `scar` from `../cli` into a temp folder and does every step in throwaway repos there, then deletes them. Like any first `scar` run, it may create your allow key in your user config folder. It stops if the temp disk has under 2 GB free.

## What is measured

**Catches.** There are 24 cases in `cases/<id>/`, 4 in each of 6 groups: dependencies, deprecated APIs, security, style, tests and config. They are written in TypeScript and JavaScript, Python, Go, YAML and Dockerfiles. For each case the runner does what a user does:

1. It commits `before/`, then commits `repeat.patch` as the agent's mistake, then commits the fix (the same patch reversed, with the `fix:` message).
2. `scar init --targets claude-code --no-hooks --yes`, then `scar learn --from-commit HEAD --rule ... --check ... --yes`. The lesson has to verify: the check fails on the mistake and passes on the fix. If it does not, the run stops with an error, so a broken case cannot score.
3. It commits `.scarline/`, then stages each patch in turn, runs `scar check --staged --format json` and resets:
   - `repeat.patch`: the same mistake again. It must be caught.
   - `variant.patch`: the same mistake written another way (another file, other syntax or spacing). A well-written check should catch it.
   - `clean.patch`: a normal change near the same code, often with bait such as the word "moment" in a comment or `@pytest.mark.skipif`. It must not be caught.

"Caught" means `scar check` exits 1 and names the lesson.

**Baseline: the rule only in CLAUDE.md.** It catches 0 of these patches, because nothing runs a CLAUDE.md line when you commit. It is advice for the agent, not a check. This test does not run a model, so it does not measure how often an agent follows the advice. That would cost tokens and give noisy results.

**Speed.** One repo holds 40 TypeScript files and 10, 100 or 1000 synthetic lessons. Each synthetic lesson has one grep check on `src/**/*.ts` and one `block-command` guard. The runner writes them as lesson files (state `verified`, no proof) because 1000 replays would only slow the setup. The timings:

- `scar hook claude-code pre-tool-use`, sent a Claude Code PreToolUse JSON for a Bash call that no guard matches. 300 timed runs per lesson count, after 5 warm-up runs. Before timing, the runner checks that the hook blocks a guarded command, so the lessons really are loaded.
- `scar check --staged` with 5 staged files. 40 timed runs per count.

Each timing is the whole process, start to exit, which is what the agent or git waits for. `results.md` gives p50 and p95 (nearest rank), plus the machine and its load average.

## Output

- `results.json`: every case, each patch's result, the group totals, timings and the machine.
- `results.md`: the same, as tables.
- `charts/catch-by-group.svg` and `charts/hook-latency.svg`, each with a `-dark.svg` twin:

```html
<picture>
  <source media="(prefers-color-scheme: dark)" srcset="bench/charts/catch-by-group-dark.svg">
  <img alt="Mistakes caught at commit, by group" src="bench/charts/catch-by-group.svg">
</picture>
```

`-check` writes nothing. The committed numbers stay the ones from a deliberate run.

## Add a case

1. Make `cases/<id>/before/`, a small project that looks real and is already fixed. Go code in it needs its own `go.mod` (so it is not part of this module) and has to pass `gofmt`.
2. Write `cases/<id>/lesson.md`:

   ```text
   ---
   group: dependencies | apis | security | style | tests | config
   rule: The rule, one line, as you would pass it to --rule.
   check: grep:<regex>@<glob>,<glob>       (or file-absent:<path>,<path>; repeat the line for more checks)
   fix: Subject of the fix commit
   mistake: Subject of the agent's commit
   variant: What the variant does differently, in a few words
   ---
   Why the rule exists (for people; the runner does not read it).
   ```

   The `check:` value goes to `scar learn --check` exactly as written. The regex is Go RE2, matched one line at a time. `@` starts the globs, so write a literal `@` in the regex as `\x40`.
3. Make the three patches: copy `before/` into a scratch git repo and commit it, change the files, then run `git add -A && git diff --cached > repeat.patch` and `git reset --hard`. Do the same for `variant.patch` and `clean.patch`. Every check must fail on `repeat.patch`, or `scar learn` will not verify the lesson.
4. Run `go run . -check`.

## Honest limits

- Every case and patch was written by hand for this test, the variants included. They show what a well-written check catches. They do not measure how often real agents repeat mistakes.
- The repeat is the exact patch that taught the lesson. It shows that a verified lesson blocks the mistake it was verified on. The variants are the harder test.
- A variant is "caught" only if the lesson's check was written to cover it. The test measures scar together with the check, and the checks were written knowing the variants. A check that is too broad would fail its clean patch.
- Known gap, kept as a miss: `sec-yaml-load`. The unsafe call `yaml.load(x)` differs from the safe `yaml.load(x, Loader=yaml.CSafeLoader)` only in a later argument. A `grep` check reads one line at a time, and Go's RE2 has no lookahead. So when the argument goes on the next line (black's style for long calls), no `grep` check can tell the two calls apart. A rule that bans `yaml.load` outright would catch it, at the cost of banning the safe form too. Closing the gap needs a check kind that understands syntax (`ast-grep` or `semgrep`, which are not built yet).
- The timings come from one machine on one run. Other work on the machine moves p95 a lot, so the load average is recorded. The synthetic lessons are small and alike. Hook time grows with the lesson count because the hook parses every lesson file on every call (there is no index yet, see `cli/README.md`).
- Pre-commit timing covers grep and file-absent checks. `command` checks, such as test runs, are not timed.
