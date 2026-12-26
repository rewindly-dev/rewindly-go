# Development

Use Go 1.25+ for the client and Go 1.26+ for the linter.

## Local checks

```shell
go test -cover ./...
CGO_ENABLED=0 go build ./... # Client does not require any database driver or CGO
go list -deps .             # Client dependencies are standard library only
go tool -modfile=golangci-lint.mod golangci-lint run
# Separate nested module:
cd example
go build ./...
go test -count=1 ./...
```

## Integration tests

The unit suite uses HTTP test servers and a synthetic daemon process. Database
integrations additionally run the real `rewindlyd` binary against MySQL and
PostgreSQL and temporary SQLite files. They cover normal `database/sql` pools, committed and rolled-back
transactions and atomic cleanup metadata. On MySQL and PostgreSQL, a child
process opens its own connection to the parent's proxy. The parent checks the
committed row directly before and after cleanup. Both engines also run two
concurrent sessions on independent databases and proxy ports.

```shell
REWINDLYD_PATH=/path/to/rewindlyd \
REWINDLY_GO_TEST_MYSQL=1 \
REWINDLY_GO_TEST_POSTGRES=1 \
REWINDLY_GO_TEST_SQLITE=1 \
go test -race -count=1 -v ./...
```

SQLite integration tests use `mattn/go-sqlite3` and require CGO and a C compiler;
they do not require a database server. They verify whole-file restoration,
connection hooks, worker separation and retry after a lock conflict. These
requirements apply to the integration driver, not to the Rewindly client.

Database host, port, user, password, and database names can be overridden with
the `REWINDLY_TEST_MYSQL_*` and `REWINDLY_TEST_POSTGRES_*` variables. Concurrent
sessions require permission to create and drop temporary databases. Set
`REWINDLY_TEST_MYSQL_ADMIN_USER` and `REWINDLY_TEST_MYSQL_ADMIN_PASSWORD` if
the normal MySQL test user lacks those privileges. CI runs
these integrations as a required job rather than allowing their environment
gates to skip silently.

The [example](../example/README.md) is a separate Go module and is not included in
the root `go test ./...`. It demonstrates migration/seed loading, real session
setup, `TrackTest`, mutable seed restoration and post-cleanup assertions.
Build and run its tests separately; CI also runs its real MySQL/daemon test.

```shell
cd example
go build ./...
go test -count=1 ./...
# Run the example's database test (requires CREATE/DROP DATABASE privileges):
REWINDLYD_PATH=/path/to/rewindlyd REWINDLY_GO_TEST_EXAMPLE=1 \
REWINDLY_TEST_MYSQL_USER=root REWINDLY_TEST_MYSQL_PASSWORD=root \
go test -count=1 ./...
```

## Distribution

The Go client ships as a source module. A reviewed `vMAJOR.MINOR.PATCH` tag
on the root repository identifies a Go version independently of the daemon.
Keep the existing tag protections and release approvals. No release step
needs to upload a daemon, publish the nested example, or run Rust at build time.

From the module root, run the following checks before tagging. Only the optional
standalone installer requires `curl`, `jq` and `shasum`.
The package check requires `zip` and the SQLite example's CGO toolchain.

```sh
sh scripts/test-install.sh
sh scripts/install-rewindlyd.sh "$PWD/bin/rewindlyd"
REWINDLY_GO_TEST_QUICK_START=1 sh scripts/check-package.sh
gh actions-lock --verify-local
```

The package check builds a temporary module ZIP and installs it in an isolated
module cache through a local file proxy. It compiles the README test and runs
it with a fresh daemon cache when `REWINDLY_GO_TEST_QUICK_START=1`.
Alternatively, set only `REWINDLYD_PATH` to test a local daemon offline.
The check creates no tag.
To try local edits in another module before release, run
`go mod edit -replace=github.com/rewindly-dev/rewindly-go=/absolute/path/to/rewindly-go`
there before following the installation steps.

### GitHub Actions builds

Pushes to main and pull requests targeting main build the module archive.
For a pre-tag build, select **Actions → CI → Run workflow** and choose a
branch. Database integrations are required on all three triggers. They
download the pinned asset from the public core release over HTTPS without
credentials. If the release is private or missing, integration fails. The
independent build job can still upload the verified source module.

Download `rewindly-go-<commit SHA>` from the run summary. It contains
`rewindly-go.zip`, the source module tested under the temporary version
`v0.0.0-local`. It includes the installer and manifest and excludes the
daemon. To produce the same archive locally, run
`sh scripts/check-package.sh bin/rewindly-go.zip` after creating `bin/`.

### Updating core

Update `version` (without the `v`) and all three SHA-512 digests together in
[`rewindly-core.json`](../rewindly-core.json). Review them against the trusted
core release. Verify every asset before merging the change.

```sh
for target in darwin/arm64 linux/amd64 linux/arm64; do
  sh scripts/install-rewindlyd.sh "$PWD/bin/$target/rewindlyd" "$target" || exit 1
done
```
