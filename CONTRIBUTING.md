# Contributing to Scarcheck

Thanks for helping. Scarcheck is small on purpose: a fast, offline CLI with few dependencies.

## Set up

```sh
git clone https://github.com/optimumtechfusion/scarcheck
cd scarcheck/cli
go build -o scar . && ./scar --help
bash demo.sh          # the whole loop in a throwaway repo
```

You need Go (see `cli/go.mod`) and git. The website lives in `web/` (Astro): `cd web && npm ci && npm run dev`.

## Before you open a pull request

```sh
cd cli && gofmt -l . && go vet ./... && go vet -tags scartest ./... && go test -tags scartest -timeout 30m ./...
```

The suite takes about 10 minutes. Tests need `-tags scartest`.

## Rules that keep Scarcheck trustworthy

- **Offline only.** The CLI and its hooks make no network calls. Session transcripts and repository files never leave the machine.
- **Fast hooks.** `scar hook` runs on every agent tool call. Keep it to a few milliseconds.
- **Few dependencies.** The standard library first. A new dependency needs a reason that fits in one line.
- **The spec is the contract.** Help text, errors and exit codes match `design/cli/cli.md`. Change both together.
- **Real numbers only.** The memory test in `bench/` measures; never edit its results by hand.

## Good first issues

Look for the `good first issue` label. New benchmark cases in `bench/cases/` are a great start: one real mistake an agent made, the lesson, and the patches.

By contributing you agree that your work is licensed under the Apache License 2.0.
