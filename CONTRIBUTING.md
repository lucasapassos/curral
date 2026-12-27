# Contributing to curral

Thanks for your interest. Bug reports, documentation fixes and pull requests
are welcome. For security issues, follow [SECURITY.md](SECURITY.md) instead
of opening an issue. Everyone taking part is expected to follow the
[Code of Conduct](CODE_OF_CONDUCT.md).

## Before you start

For anything larger than a small fix, open an issue first to discuss the
approach. curral's main promise is that the policy sees exactly what a
statement reads and writes, so changes to inspection, rewriting or
authorization get extra scrutiny and need tests that prove they fail closed.

## Development setup

Requirements: Go 1.27.5+ and a C compiler (cgo, for DuckDB).

```sh
go build -tags duckdb_arrow -o bin/curral ./cmd/curral
go test -race -tags duckdb_arrow ./...
```

The `duckdb_arrow` tag enables Arrow IPC output; CI also runs the server and
engine tests without it.

The built-in chat agent (`--agent`) is compiled in only with the `agent` tag;
the default build must not link any of it, which `TestDefaultBuildHasNoAgent`
and CI check. Build and test the agent variant with:

```sh
go build -tags "duckdb_arrow agent" -o bin/curral ./cmd/curral
go test -race -tags "duckdb_arrow agent" ./...
```

Agent code lives in files with `//go:build agent` (all of `internal/agent`
and `internal/agentapi`, and an `agent.go` in `cmd/curral`,
`internal/server` and `internal/auth`); each of those three packages has an
`agent_off.go` with the `!agent` stubs the shared code calls instead. Tests
of agent behavior carry the tag too; `CURRAL_E2E_AGENT=stub go test -tags
"duckdb_arrow agent" -run TestAgentE2E -v -timeout 30m ./cmd/curral` runs
the real Pi against a scripted local model (Pi on `PATH`: see
[docs/agent.md](docs/agent.md#requirements)). The Cloudflare R2 integration tests skip themselves
unless the `R2_*` variables are set (see `examples/r2.env.example`).
`TestJevEval` checks the question `/v1/docs/search` asks of TypeSafe's Jev
against the labeled cases in `internal/rerank/testdata/eval.json`, through
the real API; it skips itself unless `CURRAL_JEV_KEY` is set. Run it after
changing that question or the default threshold:
`go test ./internal/rerank -run JevEval -v`.

Fuzzers for the statement inspection (run them when touching
`internal/engine`):

```sh
go test ./internal/engine -run '^$' -fuzz FuzzWriteTargets -fuzztime 5m
go test ./internal/engine -run '^$' -fuzz FuzzWriteTargetsGrammar -fuzztime 5m
go test ./internal/engine -run '^$' -fuzz FuzzProtectDifferential -fuzztime 5m
```

The Python client lives in `clients/python` and is tested against a running
server (see the `python-client` job in `.github/workflows/ci.yml`).

## Pull requests

- Run `gofmt`, `go vet ./...` and the tests; CI checks all three.
- Add a test for every bug fix and behavior change.
- Add an entry to the `## [Unreleased]` section of [CHANGELOG.md](CHANGELOG.md)
  (create it if missing) describing the user-visible change.
- Update the docs under `docs/` when you change flags, API or behavior.
- Keep commits focused; write the message in the imperative
  ("Hide binder errors on denied objects").

By contributing you agree that your contributions are licensed under the
[Apache License 2.0](LICENSE).
