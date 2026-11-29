# CLAUDE.md

Lessons with checks for AI coding agents. `cli/` is the Go `scar` CLI. `web/` is the website and docs (its own notes: `web/CLAUDE.md`). `design/cli/cli.md` is the CLI spec.

## Rules
- Privacy is a hard rule. Session transcripts and repository files never leave the machine. The CLI and all hooks work offline and make no network calls.
- `cli/` is Go with the stdlib, plus yaml.v3 and BurntSushi/toml. Do not add a dependency without a reason that fits in one line.
- Help text, errors and exit codes must match `design/cli/cli.md`. Note any deviation in `docs/ARCHITECTURE.md` or `cli/README.md`.
- Hooks run on every agent tool call. Keep `scar hook` fast (a few ms).

## Check before you commit
`cd cli && gofmt -l . && go vet ./... && go vet -tags scartest ./... && go test -tags scartest -timeout 30m ./...`

- The suite takes about 10 minutes.
- Tests need `-tags scartest` (the `SCAR_TEST_HOME` seam). Without it `go test` stops at once.
