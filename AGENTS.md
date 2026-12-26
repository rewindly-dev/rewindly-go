# Agent Instructions for rewindly-go

Start with [README.md](README.md) for installation and a runnable example.
The root module provides the public Go client. The application in `example/`
has its own `go.mod`. Before changing shared behavior, read the relevant sections of
[architecture](https://github.com/rewindly-dev/rewindly-core/blob/main/docs/architecture.md)
and [testing strategy](https://github.com/rewindly-dev/rewindly-core/blob/main/docs/testing.md)
in core.

## Where to make changes

- Keep control-plane requests and driver configuration in `rewindly.go`,
  daemon management in `daemon.go`, and pool ownership in `pool.go`.
  For parallelism changes, check both concurrent tests in one process and
  separate package binaries. Verify release on failure.
- For SQLite, check `sqlite.go` and [SQLite snapshots](https://github.com/rewindly-dev/rewindly-core/blob/main/docs/sqlite.md).
  Test connection handling around snapshot and restore.
- Reproduce client bugs in the root module. Keep application migrations,
  seed data and repository-specific behavior in `example/`.
- Keep the client driver-independent. Use the same `rewindly-core.json` pins
  for automatic downloads in `daemon_download.go` and the standalone
  installer in `scripts/install-rewindlyd.sh`.
  Preserve explicit daemon paths and offline builds.

## Regression tests

Follow [Ownership](https://github.com/rewindly-dev/rewindly-core/blob/main/docs/testing.md#ownership)
and the [promotion rule](https://github.com/rewindly-dev/rewindly-core/blob/main/docs/testing.md#promotion-rule).
Reduce application failures to the smallest test in the owning layer.
Use HTTP test servers for Go request and response handling, and ordinary
driver pools for integration tests. SQL tracking and snapshot semantics
belong in core. Keep fixture restoration in the adapter.

## Coding style

- Group consecutive conditions that serve the same purpose.
- Keep closely related statements together, including function calls,
  immediate error checks, and associated `defer` statements.
- Keep functions within the configured cyclomatic complexity limit of 15.
- Prefer the Composed Method pattern. Keep each function or method at one
  level of abstraction so the caller reads as a sequence of steps. Extract
  details into clearly named helpers when doing so makes the flow easier to follow.
- Separate logical units of work with a single blank line.
- Use alphabetical order by default in code and documentation unless
  dependencies require a specific order.

## Verification

- Format changed Go files with `gofmt`. From the root run `go build ./...`,
  `CGO_ENABLED=0 go build ./...`, `go test -count=1 ./...`
  and `go tool -modfile=golangci-lint.mod golangci-lint run`.
- For example changes, also run `go test -count=1 ./...` from `example/`.
  Root tests skip this module.
- For integration coverage, set `REWINDLYD_PATH` to a compatible daemon,
  configure disposable databases as described in [development](docs/development.md),
  and enable the relevant flag (`REWINDLY_GO_TEST_MYSQL=1`, `REWINDLY_GO_TEST_POSTGRES=1`
  or `REWINDLY_GO_TEST_SQLITE=1`). Run `go test -race -count=1 -v ./...`
  and check for skipped cases. The example uses `REWINDLY_GO_TEST_EXAMPLE=1`.
- For distribution changes, run the [package checks](docs/development.md#distribution)
  and verify the workflow lock with `gh actions-lock --verify-local`.
