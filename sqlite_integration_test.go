package rewindly

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

func TestSQLiteDatabaseSQLIntegration(t *testing.T) {
	requireSQLiteIntegration(t)

	daemon := startSQLiteDaemon(t)

	for _, journal := range []string{"DELETE", "WAL"} {
		t.Run(journal, func(t *testing.T) {
			exerciseSQLiteJournal(t, daemon, journal)
		})
	}
}

func exerciseSQLiteJournal(t *testing.T, daemon *Daemon, journal string) {
	t.Helper()

	h := newSQLiteIntegrationSession(t, daemon, 16300, 0, journal)
	original := h.pool.db

	if err := h.session.Setup(); err != nil {
		t.Fatalf("setup: %v", err)
	}
	if h.pool.db == original || original.Ping() == nil || h.pool.disconnects != 1 || h.pool.reconnects != 1 {
		t.Fatal("setup must close the original pool and reconnect after snapshot")
	}
	if h.session.DSN("", "") != h.pool.path || h.session.ProxyAddr() != "" || h.session.SessionID() != 16300 {
		t.Fatal("SQLite connection configuration must preserve the file path without a proxy")
	}

	if err := h.session.StartTest(t.Name()); err != nil {
		t.Fatalf("start: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	first := dedicatedConnection(t, h.pool.db, ctx)
	defer closeIfOpen(t, first)

	second := dedicatedConnection(t, h.pool.db, ctx)
	defer closeIfOpen(t, second)

	// Both physical connections belong to the same snapshot lifecycle.
	mustExecContext(t, first, ctx, "UPDATE parents SET name = 'changed' WHERE id = 1")
	mustExecContext(t, second, ctx, "DELETE FROM parents WHERE id = 2")

	if err := first.Close(); err != nil {
		t.Fatalf("close first connection: %v", err)
	}
	if err := second.Close(); err != nil {
		t.Fatalf("close second connection: %v", err)
	}

	committed := beginTransaction(t, h.pool.db, ctx)
	defer rollbackIfOpen(t, committed)

	mustExecContext(t, committed, ctx, "INSERT INTO parents (name) VALUES ('committed')")
	if err := committed.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}

	rolledBack := beginTransaction(t, h.pool.db, ctx)
	defer rollbackIfOpen(t, rolledBack)

	mustExecContext(t, rolledBack, ctx, "INSERT INTO parents (name) VALUES ('rolled back')")
	if err := rolledBack.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}

	mustExec(t, h.pool.db, "CREATE TABLE test_only (id INTEGER)")
	mustExec(t, h.pool.db, "DROP TABLE baseline_schema")
	mustExec(t, h.pool.db, "ALTER TABLE parents ADD COLUMN test_only TEXT")

	assertSQLiteJournalRestored(t, h, journal)
}

func assertSQLiteJournalRestored(t *testing.T, h *sqliteIntegrationSession, journal string) {
	t.Helper()

	result, err := h.session.EndTest()
	if err != nil {
		t.Fatalf("end: %v", err)
	}
	if len(result.RestoreTables) != 0 || result.RestoreAllDependents {
		t.Fatalf("snapshot restore must return empty adapter metadata, got %+v", result)
	}
	if h.pool.disconnects != 2 || h.pool.reconnects != 2 {
		t.Fatal("end must disconnect before restore and reconnect after success")
	}

	assertSQLiteBaseline(t, h.pool.db)
	assertSQLiteState(t, h.session, "connected")

	var mode string
	if err := h.pool.db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatalf("read journal mode: %v", err)
	}

	wantMode := "delete"
	if journal == "WAL" {
		wantMode = "wal"
	}

	if mode != wantMode {
		t.Fatalf("journal mode = %q, want %q", mode, wantMode)
	}
}

func TestSQLiteTrackTestAndCloseIntegration(t *testing.T) {
	requireSQLiteIntegration(t)

	daemon := startSQLiteDaemon(t)
	h := newSQLiteIntegrationSession(t, daemon, 16300, 0, "DELETE")
	if err := h.session.Setup(); err != nil {
		t.Fatalf("setup: %v", err)
	}

	t.Run("automatic cleanup", func(t *testing.T) {
		if err := h.session.TrackTest(t); err != nil {
			t.Fatalf("track test: %v", err)
		}

		mustExec(t, h.pool.db, "UPDATE parents SET name = 'test setup' WHERE id = 1")

		// Registered after TrackTest, so teardown writes execute before restore.
		t.Cleanup(func() {
			mustExec(t, h.pool.db, "INSERT INTO parents (name) VALUES ('test teardown')")
		})
	})
	assertSQLiteBaseline(t, h.pool.db)
	assertSQLiteState(t, h.session, "connected")

	if err := h.session.StartTest("close active test"); err != nil {
		t.Fatalf("start: %v", err)
	}

	mustExec(t, h.pool.db, "DELETE FROM parents")

	if err := h.close(); err != nil {
		t.Fatalf("close active session: %v", err)
	}
	if h.pool.db != nil || h.pool.reconnects != 2 {
		t.Fatal("close must leave application connections closed without reconnecting")
	}

	response, err := h.session.config.HTTPClient.Get(fmt.Sprintf("%s/sessions/%d", daemon.ControlPlaneURL(), h.session.SessionID()))
	if err != nil {
		t.Fatalf("inspect deleted session: %v", err)
	}
	closeResponseBody(response.Body)
	h.session.closeHTTP()

	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("deleted session HTTP status = %d, want 404", response.StatusCode)
	}

	if _, err := os.Stat(h.pool.path); err != nil {
		t.Fatalf("session close must preserve application file: %v", err)
	}

	if err := h.pool.open(); err != nil {
		t.Fatalf("inspect database after close: %v", err)
	}
	assertSQLiteBaseline(t, h.pool.db)
}

func TestSQLiteIndependentWorkersIntegration(t *testing.T) {
	requireSQLiteIntegration(t)

	daemon := startSQLiteDaemon(t)

	workers := make([]*sqliteIntegrationSession, 2)
	for worker := range workers {
		workers[worker] = newSQLiteIntegrationSession(t, daemon, 16300, worker, "WAL")
		if err := workers[worker].session.Setup(); err != nil {
			t.Fatalf("worker %d setup: %v", worker, err)
		}

		if err := workers[worker].session.StartTest(fmt.Sprintf("worker %d", worker)); err != nil {
			t.Fatalf("worker %d start: %v", worker, err)
		}
	}

	if workers[0].pool.path == workers[1].pool.path || workers[0].session.SessionID() == workers[1].session.SessionID() {
		t.Fatal("workers must have independent files and session identifiers")
	}

	runConcurrently(t, len(workers), func(worker int) error {
		_, err := workers[worker].pool.db.Exec("UPDATE parents SET name = ? WHERE id = 1", fmt.Sprintf("worker %d", worker))
		return err
	})

	if _, err := workers[0].session.EndTest(); err != nil {
		t.Fatalf("worker 0 end: %v", err)
	}
	assertSQLiteBaseline(t, workers[0].pool.db)
	assertSQLiteState(t, workers[1].session, "testing")

	var name string
	if err := workers[1].pool.db.QueryRow("SELECT name FROM parents WHERE id = 1").Scan(&name); err != nil {
		t.Fatalf("worker 1 row: %v", err)
	}
	if name != "worker 1" {
		t.Fatalf("worker 0 cleanup changed worker 1: %q", name)
	}

	if _, err := workers[1].session.EndTest(); err != nil {
		t.Fatalf("worker 1 end: %v", err)
	}
	assertSQLiteBaseline(t, workers[1].pool.db)
}

func TestSQLiteRestoreRetryIntegration(t *testing.T) {
	requireSQLiteIntegration(t)

	daemon := startSQLiteDaemon(t)
	h := newSQLiteIntegrationSession(t, daemon, 16300, 0, "DELETE")
	if err := h.session.Setup(); err != nil {
		t.Fatalf("setup: %v", err)
	}

	if err := h.session.StartTest(t.Name()); err != nil {
		t.Fatalf("start: %v", err)
	}

	mustExec(t, h.pool.db, "UPDATE parents SET name = 'dirty' WHERE id = 1")

	exerciseSQLiteWriteLock(t, h)

	if _, err := h.session.EndTest(); err != nil {
		t.Fatalf("retry end: %v", err)
	}
	assertSQLiteBaseline(t, h.pool.db)
	assertSQLiteState(t, h.session, "connected")
	if h.pool.reconnects != 2 {
		t.Fatal("successful retry must reconnect exactly once")
	}
}

func exerciseSQLiteWriteLock(t *testing.T, h *sqliteIntegrationSession) {
	t.Helper()

	// Simulate an application process that has not yet stopped. Its write lock
	// must fail restoration promptly while preserving the active test for retry.
	blocker, err := sql.Open("sqlite3", h.pool.path+"?_busy_timeout=100")
	if err != nil {
		t.Fatalf("open blocking connection: %v", err)
	}
	defer closeIfOpen(t, blocker)
	blocker.SetMaxOpenConns(1)

	mustExec(t, blocker, "BEGIN IMMEDIATE")
	committed := false
	defer func() {
		if !committed {
			if _, err := blocker.Exec("ROLLBACK"); err != nil {
				t.Errorf("rollback blocking transaction: %v", err)
			}
		}
	}()

	mustExec(t, blocker, "DELETE FROM parents WHERE id = 2")

	started := time.Now()
	if _, err := h.session.EndTest(); err == nil {
		t.Fatal("end must fail while another database user holds a write lock")
	}
	if time.Since(started) > 3*time.Second {
		t.Fatal("lock conflict must fail promptly")
	}
	if h.pool.db != nil || h.pool.reconnects != 1 {
		t.Fatal("failed restore must leave application connections closed")
	}
	assertSQLiteState(t, h.session, "testing")

	if err := h.session.StartTest("too soon"); err == nil {
		t.Fatal("new test must be rejected until restoration succeeds")
	}
	if err := h.close(); err == nil {
		t.Fatal("session deletion must fail while restoration is locked")
	}
	assertSQLiteState(t, h.session, "testing")
	if h.pool.db != nil || h.pool.reconnects != 1 {
		t.Fatal("failed deletion must leave application connections closed")
	}

	mustExec(t, blocker, "COMMIT")
	committed = true
}

func TestSQLiteOccupiedDaemonIntegration(t *testing.T) {
	requireSQLiteIntegration(t)
	first := startSQLiteDaemon(t)
	second := NewDaemon(DaemonConfig{HTTPAddr: first.config.HTTPAddr, DBType: "sqlite"})
	if err := second.Start(); err == nil {
		t.Errorf("second daemon accepted the first daemon's health response")
		if err := second.Stop(); err != nil {
			t.Error(err)
		}
	}
	if second.Running() || !first.Running() {
		t.Fatal("only the original daemon should be running")
	}
}

func requireSQLiteIntegration(t *testing.T) {
	t.Helper()

	if os.Getenv("REWINDLY_GO_TEST_SQLITE") == "" {
		t.Skip("set REWINDLY_GO_TEST_SQLITE=1 to run")
	}
}

func freeDaemonAddress(t *testing.T) string {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate daemon address: %v", err)
	}

	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatalf("release daemon address: %v", err)
	}

	return address
}

func startSQLiteDaemon(t *testing.T) *Daemon {
	t.Helper()

	daemon := NewDaemon(DaemonConfig{HTTPAddr: freeDaemonAddress(t), DBType: "sqlite", LogLevel: "warn"})
	if err := daemon.Start(); err != nil {
		t.Fatalf("start SQLite daemon: %v", err)
	}
	t.Cleanup(func() {
		if err := daemon.Stop(); err != nil {
			t.Errorf("stop SQLite daemon: %v", err)
		}
	})

	return daemon
}

type sqliteIntegrationPool struct {
	path        string
	journal     string
	db          *sql.DB
	disconnects int
	reconnects  int
}

func (p *sqliteIntegrationPool) open() error {
	database, err := sql.Open("sqlite3", p.path+"?_foreign_keys=on&_busy_timeout=100&_journal_mode="+p.journal)
	if err != nil {
		return err
	}

	database.SetMaxOpenConns(5)
	database.SetMaxIdleConns(5)

	if err := database.Ping(); err != nil {
		return errors.Join(err, database.Close())
	}

	p.db = database
	return nil
}

func (p *sqliteIntegrationPool) close() error {
	if p.db == nil {
		return nil
	}

	if err := p.db.Close(); err != nil {
		return err
	}

	p.db = nil
	return nil
}

type sqliteIntegrationSession struct {
	session *Session
	pool    *sqliteIntegrationPool
	closed  bool
}

func (h *sqliteIntegrationSession) close() error {
	if h.closed {
		return nil
	}

	if err := h.session.Close(); err != nil {
		return err
	}

	h.closed = true
	return nil
}

func newSQLiteIntegrationSession(t *testing.T, daemon *Daemon, basePort, worker int, journal string) *sqliteIntegrationSession {
	t.Helper()

	pool := &sqliteIntegrationPool{path: filepath.Join(t.TempDir(), "test.sqlite3"), journal: journal}
	if err := pool.open(); err != nil {
		// go-sqlite3 intentionally returns an error without CGO. Opting in must
		// fail here instead of silently claiming the integration suite passed.
		t.Fatalf("open SQLite (go-sqlite3 requires CGO_ENABLED=1): %v", err)
	}
	t.Cleanup(func() {
		if err := pool.close(); err != nil {
			t.Errorf("close SQLite pool: %v", err)
		}
	})

	mustExec(t, pool.db, "CREATE TABLE parents (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL)")
	mustExec(t, pool.db, "CREATE TABLE children (id INTEGER PRIMARY KEY, parent_id INTEGER NOT NULL REFERENCES parents(id) ON DELETE CASCADE)")
	mustExec(t, pool.db, "CREATE TABLE baseline_schema (value TEXT)")

	mustExec(t, pool.db, "INSERT INTO parents (name) VALUES ('seed one'), ('seed two')")
	mustExec(t, pool.db, "INSERT INTO children (id, parent_id) VALUES (1, 2)")

	session, err := NewSession(Config{
		DBType: SQLite, ControlPlane: daemon.ControlPlaneURL(), Database: pool.path,
		BasePort: basePort, WorkerID: worker,
		Disconnect: func() error {
			pool.disconnects++
			return pool.close()
		},
		Reconnect: func() error {
			pool.reconnects++
			return pool.open()
		},
	})
	if err != nil {
		t.Fatalf("create SQLite session: %v", err)
	}
	h := &sqliteIntegrationSession{session: session, pool: pool}
	t.Cleanup(func() {
		if err := h.close(); err != nil {
			t.Errorf("close SQLite session: %v", err)
		}
	})

	return h
}

func assertSQLiteBaseline(t *testing.T, database *sql.DB) {
	t.Helper()

	assertRowCount(t, database, "parents", 2)
	assertRowCount(t, database, "children", 1)

	var names string
	if err := database.QueryRow("SELECT group_concat(name, '|') FROM (SELECT name FROM parents ORDER BY id)").Scan(&names); err != nil {
		t.Fatalf("read baseline rows: %v", err)
	}
	if names != "seed one|seed two" {
		t.Fatalf("baseline rows = %q", names)
	}

	var matchingRows int
	if err := database.QueryRow("SELECT COUNT(*) FROM parents WHERE (id = 1 AND name = 'seed one') OR (id = 2 AND name = 'seed two')").Scan(&matchingRows); err != nil {
		t.Fatalf("read restored parent identities: %v", err)
	}
	if matchingRows != 2 {
		t.Fatalf("matching baseline parents = %d, want 2", matchingRows)
	}

	if err := database.QueryRow("SELECT COUNT(*) FROM children WHERE id = 1 AND parent_id = 2").Scan(&matchingRows); err != nil {
		t.Fatalf("read restored child relationship: %v", err)
	}
	if matchingRows != 1 {
		t.Fatal("deleted child and its baseline relationship must be restored")
	}

	var sequence int
	if err := database.QueryRow("SELECT seq FROM sqlite_sequence WHERE name = 'parents'").Scan(&sequence); err != nil {
		t.Fatalf("read baseline sequence: %v", err)
	}
	if sequence != 2 {
		t.Fatalf("baseline sequence = %d, want 2", sequence)
	}

	var columns, tables int
	if err := database.QueryRow("SELECT COUNT(*) FROM pragma_table_info('parents')").Scan(&columns); err != nil {
		t.Fatalf("read baseline columns: %v", err)
	}
	if columns != 2 {
		t.Fatalf("parents columns = %d, want 2", columns)
	}

	if err := database.QueryRow("SELECT COUNT(*) FROM sqlite_schema WHERE type = 'table' AND name = 'baseline_schema'").Scan(&tables); err != nil {
		t.Fatalf("read restored schema: %v", err)
	}
	if tables != 1 {
		t.Fatal("dropped baseline table must be restored")
	}

	if err := database.QueryRow("SELECT COUNT(*) FROM sqlite_schema WHERE name = 'test_only'").Scan(&tables); err != nil {
		t.Fatalf("read test schema: %v", err)
	}
	if tables != 0 {
		t.Fatal("test-created table must be removed")
	}
}

func assertSQLiteState(t *testing.T, session *Session, want string) {
	t.Helper()

	state, err := session.Status()
	if err != nil {
		t.Fatalf("SQLite status: %v", err)
	}
	if state.State != want || state.ConnectedConnections != 0 || len(state.Tables) != 0 {
		t.Fatalf("SQLite status = %+v, want state %q and no proxy tracking", state, want)
	}
}

func rollbackIfOpen(t *testing.T, tx *sql.Tx) {
	t.Helper()
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		t.Errorf("rollback transaction: %v", err)
	}
}

func closeIfOpen(t *testing.T, c io.Closer) {
	t.Helper()
	if err := c.Close(); err != nil && !errors.Is(err, sql.ErrConnDone) {
		t.Errorf("close database connection: %v", err)
	}
}
