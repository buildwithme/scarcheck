#!/bin/bash
# The scar loop end to end in a throwaway repo: learn a lesson from a fix commit,
# catch the same mistake in a new commit, write the lesson into CLAUDE.md.
# Uses the installed scar, else builds one with Go. Installs no hooks and
# deletes the repo (and any binary it built) when it ends. scar still
# makes its allow key in your user config folder, as it does on any first run.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d "${TMPDIR:-/tmp}/scar-demo.XXXXXX")
trap 'rm -rf "$tmp"' EXIT
if command -v scar >/dev/null; then
  hs=$(command -v scar) # the installed release binary: no Go needed
else
  command -v go >/dev/null || { echo "Install scar first (see the README Quick start), or install Go 1.25+ to build it."; exit 1; }
  avail=$(df -Pk "$tmp" | awk 'NR==2{print int($4/1048576)}') # -Pk works on macOS and Linux
  [ "$avail" -ge 1 ] || { echo "Only ${avail} GiB free; need 1 GiB to build scar."; exit 1; }
  (cd "$here" && go build -o "$tmp/scar" .)
  hs="$tmp/scar"
fi
step() { [ -n "${SCAR_DEMO_PAUSE:-}" ] && sleep "$SCAR_DEMO_PAUSE"; printf '\n\033[1m== %s\033[0m\n' "$1"; }

mkdir -p "$tmp/repo/src" && cd "$tmp/repo"
git init -q -b main
git config user.email demo@example.test
git config user.name Demo

step "1. An agent calls fetch directly. You fix it to use the http wrapper."
printf 'export const get = () => fetch("/api/users");\n' > src/users.ts
git add -A && git commit -qm "Call the users API"
printf 'import { http } from "./http";\nexport const get = () => http("/api/users");\n' > src/users.ts
git add -A && git commit -qm "Use the http wrapper for the users API"
git log --oneline

step "2. scar init --no-hooks (installs no agent or git hooks)"
"$hs" init --targets claude-code --no-hooks --yes

step "3. scar learn: the fix commit becomes a lesson with a check"
"$hs" learn --from-commit HEAD --rule "Use the http wrapper, not raw fetch." --check 'grep:\bfetch\(@src/**/*.ts' --yes

step "4. scar lessons ls"
"$hs" lessons ls

step "5. A later session makes the same mistake. The pre-commit check catches it."
printf 'export const list = () => fetch("/api/teams");\n' > src/teams.ts
git add src/teams.ts
rc=0; "$hs" check --staged || rc=$?
echo "(exit $rc: 1 means a repeat was found, so the commit is blocked)"

step "6. scar compile: the lesson goes into CLAUDE.md for every future session"
"$hs" compile
cat CLAUDE.md
