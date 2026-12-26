# Parallel testing

Normal `database/sql` pools are supported: every connection routed through the
same proxy participates in the same test lifecycle. Do not force
`SetMaxOpenConns(1)`.

Concurrent *tests* are different from concurrent database connections. Tests
that overlap in time must use independent Rewindly sessions and independent
databases. Use `WorkerID` if your runner assigns worker numbers, as in the
[Ginkgo example](usage.md#with-ginkgo-parallel-testing).

## Package-level parallelism with `go test`

Start one `rewindlyd` for the suite, with its database engine matching the test
configuration. In each package's `TestMain`, use the same control-plane URL and
port range. Give each package its own database. For example, pre-create and
initialize `myapp_test_orders` and `myapp_test_users` on the test server, then
pass the corresponding name in each package:

```go
session, err := rewindly.NewSession(rewindly.Config{
    DBType:       rewindly.MySQL,
    ControlPlane: "http://127.0.0.1:13000",
    Database:     "myapp_test_orders",
    User:         "rewindly",
    Password:     "test-password",
    WorkerSlots:  8,
})
```

Run `go test -p 8 ./...` for up to eight concurrent package binaries. The
client tries the ports in order, from `BasePort + WorkerID` through
`BasePort + WorkerID + WorkerSlots - 1`. The daemon binds the port
when it creates the session. If all candidates fail with a port conflict,
the error includes the port range and the daemon's last conflict message.
Leave room for other sessions or listeners using the range.
Use `session.DSN(...)` or `session.ProxyAddr()` to connect to the selected port.

For isolation across simultaneous suite runs, create a uniquely named database
per process and drop it afterward, as the [MySQL example](../example/README.md)
does. The database account needs CREATE and DROP privileges for that approach.
Close the application connections and the session before dropping the database.
With a daemon that issues session tokens, you can retry a failed `Close` even
after losing the delete response. The token ensures that a retry cannot close
a replacement session on the same port. With older daemons, automatic worker
slots cache the result of the first `Close` attempt. Use a daemon that issues
tokens when you need retryable cleanup.
If a package exits before closing its session, restart the suite's daemon
after the run to release abandoned slots. If packages share a database, use
`go test -p 1 ./...`.

Within one package, avoid `t.Parallel()` when tests share a session. Multiple
connections or goroutines inside a single test are supported.

## Sharing a bounded worker pool across packages

For MySQL and PostgreSQL, use one pool-capable daemon per test run. Construct
a handle in a common Go test helper with the same settings in each package.
Use a unique run name and database prefix shared by those packages. Keep
these databases separate from regular sessions and other runs.

```go
pool, err := rewindly.NewPool(rewindly.PoolConfig{
    Config: rewindly.Config{
        DBType: rewindly.MySQL, Database: "app_test",
        User: user, Password: password,
    },
    Name: "app", Version: "schema-v1",
    Open: func(addr, database string) (*sql.DB, error) {
        c := mysql.NewConfig()
        c.User, c.Passwd = user, password
        c.Net, c.Addr, c.DBName = "tcp", addr, database
        connector, err := mysql.NewConnector(c)
        if err != nil {
            return nil, err
        }
        return sql.OpenDB(connector), nil
    },
    Setup: migrateAndSeed,
})
if err != nil {
    return err
}
```

This example expects existing databases named `app_test_0`, `app_test_1`,
and so on. To create databases lazily, supply `Prepare(ctx, database)` using
a separate admin connection. The first borrower runs Prepare, opens a fresh
connection pool, runs Setup and captures the baseline. Later borrowers run
Open again and reuse the baseline. Hooks can run concurrently for different
workers. They must work in every package. Set Version to identify the same
schema and fixtures across processes.

```go
func TestCreateUser(t *testing.T) {
    t.Parallel()
    worker, err := pool.Acquire(t)
    if err != nil {
        t.Fatal(err)
    }
    repo := NewUserRepository(worker.DB)
    // ...
}
```

The limit is resolved once per handle. The first applicable setting wins.

1. A positive `PoolConfig.Size`.
2. `REWINDLY_WORKERS` (1 through 65535).
3. The parsed `go test -parallel` flag, which defaults to GOMAXPROCS.
   Before flag parsing the fallback is the current GOMAXPROCS. In TestMain
   call flag.Parse before the first Size or Acquire.

For example, `REWINDLY_WORKERS=2 go test -count=1 -p 8 -parallel 4 ./...`
allows two simultaneous database tests across all participating packages.
Only workers actually requested are initialized. Use AcquireContext for a
deadline. Acquire inside leaf tests after t.Parallel. Stop background SQL
and close transactions before test cleanup. Holding a worker while waiting
for child tests can exhaust the pool.

Cleanup calls EndTest, optional `Restore(db, result)`, DB.Close and release.
Use Restore to repair mutable fixture rows, as with TrackTestWithRestore.
Every lease has its own proxy listener and driver connections, so small
serial tests may be faster with an ordinary Session. Close releases local
idle HTTP connections. Only the suite owner calls Destroy after all packages
exit, then removes the databases it created. Destroy never drops databases.
Stopping a dedicated daemon also clears its registry.

If a deadline expires or the caller cancels while acquiring a ready worker,
the client allows up to two extra seconds for the connection ping and an
empty start/end/release cycle. No test code or fixture restoration hook runs.
If the worker cannot be returned safely, the client allows one more second
to request quarantine. These limits apply to context-aware operations.
The synchronous `Open` hook and driver calls that ignore cancellation can
still delay the return. Configure driver connection and I/O timeouts.

Failed initialization, cleanup, restoration or an expired lease quarantines
the worker. The client renews every 15 seconds and the daemon expires leases
after 60 seconds of inactivity. If all workers are quarantined, acquisition
fails. Rebuild the affected databases before a new run. The
[parallel example](../example/internal/infrastructure/repository/pool_test.go)
shows creation, migration, cross-process sharing and teardown.
