# Changelog

## Unreleased: Scarline is now Scarcheck

- New name, new site: https://scarcheck.tech. The `scar` command stays. The long binary name is now `scarcheck`.
- A repo set up with Scarline keeps its lessons: the first `scar` run moves `.scarline/` to `.scarcheck/` in one rename and says so. Commit the move.
- `scar compile` reads the old `scarline:start` and `scarline:end` markers as its own, writes the new ones, and moves `.cursor/rules/scarline.mdc` and `.clinerules/scarline.md` to their new names.
- Your user folder (`~/.config/scarline`, or `~/Library/Application Support/scarline` on macOS) stays in use while there is no `scarcheck` folder, so your allow key and personal lessons keep working.
- The `--json` schema is now `scarcheck/v1`.
- The repo moved to https://github.com/optimumtechfusion/scarcheck. Old links and clones redirect. The Go module path is now `github.com/optimumtechfusion/scarcheck/cli`, and a fresh clone builds from `scarcheck/cli`. The website is served by Cloudflare Pages instead of GitHub Pages; the address stays https://scarcheck.tech.
- `scar --help` lists only what is built: `review`, `config`, `--from-pr`, `--format sarif` and the other planned parts are gone from help until they ship.
- Docs match the code: the Codex section shows `~/.codex/hooks.json` (it named an old `config.toml` setup), the Claude Code `PreToolUse` matcher is `Bash|Write|Edit|MultiEdit`, the GitLab example no longer uses `--format junit` (not built), and CI checks are shown as working today, with only the workflow installer planned.

## 0.1.x

First public version.

- `scar learn`: turn a fix commit or a correction into a lesson with a check, verified against history.
- `scar check`: catch a repeat in staged changes, in pre-commit, CI and agent hooks.
- `scar compile`: write lessons into the rules files of Claude Code, Codex, Cursor, Cline and Copilot.
- `scar hooks`: hooks for Claude Code and Codex, pre-commit and CI.
- `scar doctor --fix`: find setup problems and apply the safe fixes.
- A memory test in `bench/` with real catch rates and hook speed.
