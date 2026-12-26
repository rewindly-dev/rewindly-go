# rewindly-go

[Rewindly](https://github.com/rewindly-dev/rewindly-core) cleans up database
changes between Go tests. It tracks writes through a MySQL or PostgreSQL proxy
and restores a file snapshot for SQLite. The client uses only the Go standard
library. Bring your own database driver.

## Requirements

- Go 1.25 or later and a disposable test database.
- Automatic daemon downloads support macOS (Apple Silicon) and Linux
  (amd64 and arm64). Both Linux binaries require glibc 2.17 or later.
- For the SQLite example, enable CGO and install a C compiler.

## Installation

In your Go module, run this command. For a new project, start with
`go mod init example.com/demo`.

```sh
go get github.com/rewindly-dev/rewindly-go
```

On first use, `Daemon.Start()` downloads `rewindlyd` from GitHub Releases
if no local binary is available. It logs the download to stderr, verifies
SHA-512 and caches the binary for offline reuse. See [daemon resolution and
offline setup](docs/usage.md#starting-a-local-daemon) for overrides.

## Quick start

In an empty package directory, run `go get github.com/mattn/go-sqlite3` and save this as
`rewindly_test.go`. Leave port 13000 free for the daemon.

```go
package demo

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/rewindly-dev/rewindly-go"
)

func TestRestore(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	d := rewindly.NewDaemon(rewindly.DaemonConfig{DBType: "sqlite"})
	check(d.Start())
	t.Cleanup(func() { check(d.Stop()) })

	path := filepath.Join(t.TempDir(), "test.db")
	var db *sql.DB
	open := func() error {
		var err error
		db, err = sql.Open("sqlite3", path)
		return err
	}
	check(open())
	_, err := db.Exec("CREATE TABLE users (name TEXT)")
	check(err)

	s, err := rewindly.NewSession(rewindly.Config{
		DBType: rewindly.SQLite, Database: path,
		Disconnect: func() error { return db.Close() },
		Reconnect:  open,
	})
	check(err)
	t.Cleanup(func() { check(s.Close()) })
	check(s.Setup())

	t.Run("insert", func(t *testing.T) {
		if err := s.TrackTest(t); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("INSERT INTO users VALUES ('Alice')"); err != nil {
			t.Fatal(err)
		}
	})

	var count int
	check(db.QueryRow("SELECT COUNT(*) FROM users").Scan(&count))
	if count != 0 {
		t.Fatalf("got %d users after cleanup, want 0", count)
	}
}
```

Run `go test -count=1 -v .`. The subtest's cleanup restores the empty table
before the parent checks the row count.

## Documentation

- [Configuration, drivers, test frameworks and session API](docs/usage.md)
- [Development, integration tests and distribution](docs/development.md)
- [MySQL example application](example/README.md)
- [Parallel tests and shared worker pools](docs/parallel.md)

## License

[MIT](LICENSE)
