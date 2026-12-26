# MySQL repository example

This is a separate Go module. Run its build and tests from `example/`; the parent
module's `go test ./...` does not include it. The local `replace` in `go.mod`
uses the current Rewindly client from the parent directory.

```sh
go build ./...
go test -count=1 ./...
```

The database test skips unless `REWINDLY_GO_TEST_EXAMPLE=1`. To run the complete
example, use a dedicated local MySQL service. The first run downloads and
verifies `rewindlyd` if needed. Set `REWINDLYD_PATH` to use a local build.

```sh
docker compose up -d --wait mysql
REWINDLY_GO_TEST_EXAMPLE=1 \
REWINDLY_TEST_MYSQL_HOST=127.0.0.1 \
REWINDLY_TEST_MYSQL_PORT=13316 \
REWINDLY_TEST_MYSQL_USER=root \
REWINDLY_TEST_MYSQL_PASSWORD=root \
go test -count=1 -v ./...
docker compose down
```

The test creates a uniquely named `rewindly_example_test_*` database and drops
only that database afterward. Its account needs database CREATE/DROP privileges.
Use a dedicated test MySQL instance. The compose service also initializes
`rewindly_test` for the parent client's integration tests; the example does not
modify it.

The test starts its own MySQL daemon, creates a Rewindly `Session`, connects the
normal `database/sql` pool through `session.ProxyAddr()`, applies the sample
schema and loads two fixture posts. After that it calls `Setup` with `posts`
configured as `Cached: true`.

Serial `testing.T` subtests demonstrate:

- `TrackTest` and automatic cleanup after committed INSERTs;
- real COMMIT/ROLLBACK and multiple pooled connections;
- normal repository CREATE/READ/UPDATE/DELETE;
- `TrackTestWithRestore` and a small full-row fixture restoration callback.

After each subtest has completed its `t.Cleanup` callbacks, the suite reads the
upstream database directly and compares every post column with the original
baseline. That includes timestamps on updated/deleted fixture rows. Cached
primary keys alone preserve fixture identities; the explicit restoration
callback is what restores mutable fixture values. AUTO_INCREMENT can continue
to advance with MySQL and is not part of the row-baseline comparison.
The callback restores posts through the direct upstream connection in batches
of up to 500 rows. All batches share one transaction. The upsert uses row
aliases, which require MySQL 8.0.19 or later. The compose service uses MySQL 8.4.

`repository.OpenDatabase` is the shared application/test connection factory;
tests change only the configured address. Logging driver decorators can remain
in that factory. The command in `cmd/` reads and prints posts using this same
factory from an existing application database; it does not initialize a schema.
It uses `REWINDLY_TEST_MYSQL_DATABASE` (default `rewindly_example_test`) along
with the host/port/user/password settings above. The integration suite always
creates its own database regardless of that setting.

Tests sharing this session must remain serial. To run independent example
processes simultaneously, choose distinct `REWINDLY_EXAMPLE_HTTP_ADDR` and
`REWINDLY_EXAMPLE_PROXY_PORT` values (defaults `127.0.0.1:13110` and `13370`).
Each process already creates an independent database. CI runs this module's
build/tests separately and enables the real integration gate.

### Shared workers and t.Parallel

With the MySQL service and environment variables above active, run these
commands from the example module.

```sh
go test -v -count=1 -run '^TestParallelPool$' -parallel 4 ./internal/infrastructure/repository
REWINDLY_WORKERS=2 go test -count=1 -race -parallel 8 ./...
go test -run '^$' -bench BenchmarkWorker -benchtime=200x -count=3 ./internal/infrastructure/repository
```

TestParallelPool starts one daemon, runs parallel subtests in two processes,
then checks reuse in the parent. The first borrower creates a uniquely named
database, applies migrations and inserts two fixtures. Each test adds one
post and expects three posts before cleanup. The parent drops only databases
marked as created during this run.

BenchmarkWorker compares a persistent session with one, two or four callers
sharing two workers. Each operation inserts and reads one post and cleans up.
Pool timing includes acquisition, a new driver connection, cleanup and release.
The separate cold-worker metric averages the first two sequential acquisitions,
including CREATE DATABASE, migration and fixtures. The ns/op value measures
elapsed time divided by completed operations across callers.
