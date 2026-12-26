# Using rewindly-go

Start a matching daemon (for example, `rewindlyd --db-type mysql`) and prepare a disposable database and schema before running these examples.

## Starting a local daemon

`Daemon.Start()` resolves the executable in this order.

1. `DaemonConfig.BinaryPath`.
2. `REWINDLYD_PATH`.
3. `rewindlyd` on `PATH`.
4. The pinned release in the user cache, downloaded from
   [GitHub Releases](https://github.com/rewindly-dev/rewindly-core/releases)
   if missing or corrupt.

An explicit path is authoritative. If it fails, startup returns an error.
For machines without outbound network access, set `REWINDLYD_PATH` to a
provisioned executable. Setting it to `rewindlyd` requires a local command
on `PATH` and disables the download fallback.

The cache lives under `os.UserCacheDir()/rewindly/<version>/<asset>`.
Only downloaded binaries are checked against the module's embedded
[`rewindly-core.json`](../rewindly-core.json) before every launch.
Downloads have a two-minute timeout, separate from `WaitTimeout`. The
client prints the version, URL and destination to stderr before downloading.
Use `go test -v` to see this message on successful runs. Installing or
building the Go module and connecting to an existing daemon need no
release download.

Before checking `/healthz`, `Daemon.Start` waits for the child process to
print `HTTP API listening on <address>` to standard output. A custom
launcher must pass that output through. The client enables the daemon's
info messages for this check even at quieter log levels. When the health
response includes `Rewindly-DB-Type`, it must match the requested engine.

When writing a shell launcher, prefer `exec /path/to/rewindlyd "$@"`.
On Linux and macOS, a small `/bin/sh` process monitors a pipe from the test
runner. When the runner exits, including after Ctrl-C, the monitor terminates
the daemon group. Without `/bin/sh` the daemon inherits the terminal's
process group and `Stop` signals only the directly launched process.

With the monitor, `Stop` signals the launcher's process group. It allows
five seconds for shutdown before forcing termination. After the launcher
exits, the client waits at most one second for inherited stdout to close.
A launcher that creates a separate process group must manage its own children.

## With `testing` package

```go
package myapp_test

import (
    "database/sql"
    "log"
    "os"
    "testing"

    _ "github.com/go-sql-driver/mysql"
    "github.com/rewindly-dev/rewindly-go"
)

var session *rewindly.Session
var db *sql.DB

func TestMain(m *testing.M) {
    var err error

    // Create a session with the control plane
    session, err = rewindly.NewSession(rewindly.Config{
        DBType:   rewindly.MySQL,
        Database: "myapp_test",
        User:     "root",
        Password: "root",
    })
    if err != nil {
        log.Fatal(err)
    }
    // Connect through the proxy
    db, err = sql.Open("mysql", session.DSN("root", "root"))
    if err != nil {
        log.Fatal(err)
    }
    // Establish the proxy connection, then complete setup after seed data is loaded.
    if err := db.Ping(); err != nil {
        log.Fatal(err)
    }
    if err := session.Setup(); err != nil {
        log.Fatal(err)
    }

    code := m.Run()
    if err := db.Close(); err != nil {
        log.Printf("close database: %v", err)
        code = 1
    }
    if err := session.Close(); err != nil {
        log.Printf("close Rewindly session: %v", err)
        code = 1
    }
    os.Exit(code)
}

func TestCreateUser(t *testing.T) {
    // Start tracking and register cleanup with t.Cleanup.
    if err := session.TrackTest(t); err != nil {
        t.Fatal(err)
    }

    // Insert data - will be cleaned up automatically
    _, err := db.Exec("INSERT INTO users (name) VALUES (?)", "Alice")
    if err != nil {
        t.Fatal(err)
    }

    // Your assertions here
}
```

## With Ginkgo (parallel testing)

```go
package myapp_test

import (
    "database/sql"
    "fmt"
    "testing"

    _ "github.com/go-sql-driver/mysql"
    . "github.com/onsi/ginkgo/v2"
    . "github.com/onsi/gomega"
    "github.com/rewindly-dev/rewindly-go"
)

var session *rewindly.Session
var db *sql.DB

func TestSuite(t *testing.T) {
    RegisterFailHandler(Fail)
    RunSpecs(t, "MyApp Suite")
}

var _ = BeforeSuite(func() {
    var err error
    workerID := GinkgoParallelProcess() - 1
    session, err = rewindly.NewSession(rewindly.Config{
        DBType:   rewindly.MySQL,
        Database: fmt.Sprintf("myapp_test_%d", workerID),
        User:     "root",
        Password: "root",
        WorkerID: workerID,
    })
    Expect(err).NotTo(HaveOccurred())

    db, err = sql.Open("mysql", session.DSN("root", "root"))
    Expect(err).NotTo(HaveOccurred())

    Expect(db.Ping()).To(Succeed())
    Expect(session.Setup()).To(Succeed())
})

var _ = AfterSuite(func() {
    db.Close()
    session.Close()
})

var _ = BeforeEach(func() {
    err := session.StartTest(CurrentSpecReport().FullText())
    Expect(err).NotTo(HaveOccurred())
})

var _ = AfterEach(func() {
    _, err := session.EndTest()
    Expect(err).NotTo(HaveOccurred())
})
```

## With testify Suite

```go
package myapp_test

import (
    "database/sql"
    "testing"

    _ "github.com/go-sql-driver/mysql"
    "github.com/stretchr/testify/suite"
    "github.com/rewindly-dev/rewindly-go"
)

type MySuite struct {
    suite.Suite
    session *rewindly.Session
    db      *sql.DB
}

func (s *MySuite) SetupSuite() {
    var err error
    s.session, err = rewindly.NewSession(rewindly.Config{
        DBType:   rewindly.MySQL,
        Database: "myapp_test",
        User:     "root",
        Password: "root",
    })
    s.Require().NoError(err)

    s.db, err = sql.Open("mysql", s.session.DSN("root", "root"))
    s.Require().NoError(err)
    s.Require().NoError(s.db.Ping())
    s.Require().NoError(s.session.Setup())
}

func (s *MySuite) TearDownSuite() {
    s.db.Close()
    s.session.Close()
}

func (s *MySuite) SetupTest() {
    err := s.session.StartTest(s.T().Name())
    s.Require().NoError(err)
}

func (s *MySuite) TearDownTest() {
    _, err := s.session.EndTest()
    s.Require().NoError(err)
}

func (s *MySuite) TestCreateUser() {
    _, err := s.db.Exec("INSERT INTO users (name) VALUES (?)", "Alice")
    s.Require().NoError(err)
}

func TestMySuite(t *testing.T) {
    suite.Run(t, new(MySuite))
}
```

## Configuration

| Field | Default | Description |
|-------|---------|-------------|
| `DBType` | **(required)** | Database type (`MySQL`, `PostgreSQL` or `SQLite`) |
| `Database` | **(required)** | Database name, or existing absolute SQLite file path |
| `ControlPlane` | `"http://127.0.0.1:13000"` | Control plane HTTP address |
| `Upstream` | `"127.0.0.1:3306"` (MySQL) / `"127.0.0.1:5432"` (PostgreSQL) | Upstream database address; unsupported for SQLite |
| `User` | `""` | Database user |
| `Password` | `""` | Database password |
| `SearchPath` | `""` | PostgreSQL search path used for cleanup |
| `ExceptTables` | `nil` | Tables to exclude or clean using cached seed primary keys |
| `Passthrough` | `false` | Set to `true` to proxy bytes without SQL tracking or cleanup |
| `WorkerID` | `0` | Worker ID for proxy port or SQLite session ID calculation |
| `WorkerSlots` | `0` | Number of consecutive worker IDs to try starting at `WorkerID`. Set to 2 or more for automatic allocation with MySQL or PostgreSQL. |
| `BasePort` | `13306` (MySQL) / `15432` (PostgreSQL) / `16300` (SQLite) | Proxy port or session ID = BasePort + WorkerID |
| `Disconnect` | `nil` | Required SQLite hook to stop DB users and close every connection |
| `Reconnect` | `nil` | Required SQLite hook to reopen pools after successful setup/end |
| `HTTPClient` | session-owned client | Optional custom HTTP client |

For MySQL/PostgreSQL, `User` and `Password` are used by the control plane for setup and cleanup, so
set them even when the database driver also receives credentials through `DSN`.

Call `Setup` after loading seed data and before the first test. Tables configured
with `Cached: true` preserve the rows present when `Setup` runs.

```go
session, err := rewindly.NewSession(rewindly.Config{
    DBType:    rewindly.PostgreSQL,
    Database:  "myapp_test",
    User:      "postgres",
    Password:  "postgres",
    SearchPath: "core,public",
    ExceptTables: map[string]rewindly.ExceptTableConfig{
        "countries": {Cached: true},
        "audit_logs": {Cached: false},
    },
})
if err != nil {
    log.Fatal(err)
}

// Load seed data here.
if err := session.Setup(); err != nil {
    log.Fatal(err)
}
```

## Database Types

The `rewindly` package imports only the Go standard library. Choose and import
only the driver your application uses; no database driver is registered by this
client. The drivers listed in this repository's `go.mod` are used by integration
tests, not by the client package. Neither SQLite nor CGO is required to build or
use `rewindly`.

Minimal imports with a normal `database/sql` pool:

```go
// MySQL
import (
    "database/sql"
    _ "github.com/go-sql-driver/mysql"
    "github.com/rewindly-dev/rewindly-go"
)
```

```go
// PostgreSQL
import (
    "database/sql"
    _ "github.com/lib/pq"
    "github.com/rewindly-dev/rewindly-go"
)
```

```go
// SQLite: this example driver uses CGO; another database/sql driver also works.
import (
    "database/sql"
    _ "github.com/mattn/go-sqlite3"
    "github.com/rewindly-dev/rewindly-go"
)
```

```go
// MySQL
session, _ := rewindly.NewSession(rewindly.Config{
    Database: "myapp_test",
    DBType:   rewindly.MySQL,
    User:     "root",
    Password: "root",
})
db, _ := sql.Open("mysql", session.DSN("root", "root"))

// PostgreSQL
session, _ := rewindly.NewSession(rewindly.Config{
    Database: "myapp_test",
    DBType:   rewindly.PostgreSQL,
    User:     "postgres",
    Password: "postgres",
})
db, _ := sql.Open("postgres", session.DSN("postgres", "postgres"))
```

### Using `sql.OpenDB` with MySQL

If your application builds a `driver.Connector`, keep the same factory and
point it at the session proxy. Import `github.com/go-sql-driver/mysql` as
`mysql` alongside `database/sql`. Pass the application's MySQL configuration
by value so the original upstream settings remain available.

```go
func openSessionDB(session *rewindly.Session, cfg mysql.Config) (*sql.DB, error) {
    cfg.Net, cfg.Addr = "tcp", session.ProxyAddr()
    connector, err := mysql.NewConnector(&cfg)
    if err != nil {
        return nil, err
    }
    return sql.OpenDB(connector), nil
}
```

Use the same database name and credentials as the session. Apply any
connector decorators before calling `sql.OpenDB`. Call `db.Ping()`, load
the baseline and call `session.Setup()` before tracking tests. Close the
pool before the session. See the [application factory](../example/internal/infrastructure/repository/database.go)
and [shared worker example](parallel.md#sharing-a-bounded-worker-pool-across-packages).

### SQLite snapshots

Run a daemon with `rewindlyd --db-type sqlite`. Initialize an existing disposable
file with your normal driver, load schema and seed data, and register its
absolute path on the daemon's filesystem. SQLite has no TCP proxy: the driver
continues to open that file directly. `SessionID()` (default `16300 + WorkerID`)
is an HTTP resource identifier; `ProxyAddr()` returns an empty string.

Provide mandatory `Disconnect` and `Reconnect` hooks. The first must stop all
database users and background work, finalize statements and close every pool
and connection, including connections in other processes. The second must
rebuild pools using your normal opener, including logging decorators such as
sqldb-logger, and reapply connection PRAGMAs. Code holding a pool or prepared
statement must obtain the new instance after reconnection.

For a file whose schema and seeds have already been initialized:

```go
var db *sql.DB
open := func() error {
    next, err := sql.Open("sqlite3", path) // path is an existing absolute file path
    if err != nil {
        return err
    }
    if err := next.Ping(); err != nil {
        _ = next.Close()
        return err
    }
    db = next
    return nil
}
if err := open(); err != nil {
    return err
}

session, err := rewindly.NewSession(rewindly.Config{
    DBType:   rewindly.SQLite,
    Database: path,
    Disconnect: func() error {
        // This example has no background work, outstanding statements or other pools.
        if db == nil {
            return nil
        }
        if err := db.Close(); err != nil {
            return err
        }
        db = nil
        return nil
    },
    Reconnect: open,
})
if err != nil {
    _ = db.Close()
    return err
}
if err := session.Setup(); err != nil { // disconnect -> snapshot -> reconnect
    _ = session.Close()
    return err
}
// Each serial test uses session.TrackTest(t) and the current db instance.
// Its cleanup disconnects, restores the full baseline, then reconnects.
// After the suite, session.Close() disconnects and deletes the session.
```

`Setup` succeeds once per session. `EndTest` restores all baseline rows, schema
and AUTOINCREMENT sequences, including committed changes and WAL data. It
returns empty restoration metadata; no fixture restoration callback is needed.
`Close` also restores an active test before deleting the session, without
reconnecting. The application database file is never deleted by the client.

If snapshot, restoration or deletion returns an error, the client does not
reconnect. When the daemon reports that restoration failed, it retains the
active test and baseline: fix the cause (for example an open connection holding
a lock) and retry `EndTest` or `Close`. Disconnect hooks must tolerate being
called again on already closed pools. A successful daemon operation followed by a failed reconnect returns a
`*rewindly.ReconnectError` (supports `errors.As`/`errors.Is`). In this case retry
your `Reconnect` hook, not `Setup` or `EndTest`; `EndTest` also returns its
non-nil result so it is clear that restoration completed.

If an end response is lost or cannot be decoded, the daemon may already have
restored the file. Keep connections closed and check `Status` before retrying:
`testing` means cleanup remains active; `connected` means end completed and
only your reconnect hook is needed. After a lost delete response, confirm an
HTTP 404 from the control plane before treating deletion as complete; a generic
`Status` error could also be a network failure. Do not retry a completed `Setup`
to replace its baseline.

Each parallel worker needs its own initialized file and distinct `WorkerID` or
`BasePort`. Sharing a session between overlapping tests is unsupported. Only
file-backed `main` is supported: `:memory:`, SQLite URI paths, ATTACHed files,
TEMP objects and connection-local state are outside the snapshot contract.
`Upstream`, credentials, `SearchPath`, nonempty `ExceptTables` and `Passthrough`
are rejected for SQLite. `DSN("", "")` returns the raw file path;
`ConnectionOptions("", "")` returns only `database`. Add driver-specific
connection options in your opener, without changing the registered file path.

## Baseline restoration

The following adapter contract applies to MySQL and PostgreSQL. SQLite restores
the complete snapshot in core.

`EndTest` returns `EndTestResult`. `RestoreTables` identifies tables where a test
may have changed or deleted rows that existed before the test;
`RestoreAllDependents` indicates that dependency traversal must be conservative.

The Go client deliberately does not assume a fixture library or ORM. An adapter
that preloads fixtures or preserves mutable seed rows should snapshot those rows
during setup and restore the indicated tables after `EndTest`. INSERT-only test
data is cleaned by the daemon and needs no adapter-specific restoration.

`TrackTestWithRestore` connects that adapter to `testing.T.Cleanup` without
making the base client depend on an ORM:

```go
err := session.TrackTestWithRestore(t, func(result *rewindly.EndTestResult) error {
    return fixtures.Restore(result.RestoreTables, result.RestoreAllDependents)
})
```

## API Reference

### Session

```go
// Create a new session
session, err := rewindly.NewSession(config)

// Session methods
session.Setup() error                              // Cache seed PKs or snapshot SQLite
session.StartTest(testName string) error           // Start tracking for a test
session.EndTest() (*EndTestResult, error)          // End cleanup and return restoration metadata
session.TrackTest(t) error                         // Start and register cleanup with testing.T
session.TrackTestWithRestore(t, restore) error     // Also run adapter baseline restoration
session.Status() (*SessionState, error)            // Get session status
session.Close() error                              // Close session

// Connection helpers
session.DBType() DBType                            // Get the database type
session.SessionID() int                            // Control-plane identifier
session.ProxyPort() int                            // Proxy port, or SQLite session ID
session.ProxyAddr() string                         // Proxy address; empty for SQLite
session.DSN(user, password string) string          // Get connection string
session.ConnectionOptions(user, password string) map[string]interface{}
```
