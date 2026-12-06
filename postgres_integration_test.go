package rewindly

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/lib/pq"
)

func TestPostgreSQLDatabaseSQLIntegration(t *testing.T) {
	if os.Getenv("REWINDLY_GO_TEST_POSTGRES") == "" {
		t.Skip("set REWINDLY_GO_TEST_POSTGRES=1 to run")
	}

	config := postgresTestConfig(t)
	table := "rewindly_go_integration"
	direct := openPostgreSQL(t, config.databaseDSN(config.database))
	t.Cleanup(func() { _, _ = direct.Exec("DROP TABLE IF EXISTS " + pq.QuoteIdentifier(table)) })

	mustExec(t, direct, "DROP TABLE IF EXISTS "+pq.QuoteIdentifier(table))
	mustExec(t, direct, "CREATE TABLE "+pq.QuoteIdentifier(table)+" (id BIGINT PRIMARY KEY, name TEXT NOT NULL)")
	mustExec(t, direct, "INSERT INTO "+pq.QuoteIdentifier(table)+" (id, name) VALUES (1, 'seed')")

	daemon := startPostgreSQLDaemon(t, "127.0.0.1:13101")
	session := newPostgreSQLSession(t, daemon, config, config.database, 15480, 0, map[string]ExceptTableConfig{
		table: {Cached: true},
	})

	proxy := openPostgreSQL(t, session.DSN(config.user, config.password))
	proxy.SetMaxOpenConns(5)
	proxy.SetMaxIdleConns(5)

	if err := session.Setup(); err != nil {
		t.Fatalf("setup session: %v", err)
	}
	if err := session.StartTest(t.Name()); err != nil {
		t.Fatalf("start test: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	first := dedicatedConnection(t, proxy, ctx)
	defer closeSQLConnection(t, first)
	second := dedicatedConnection(t, proxy, ctx)
	defer closeSQLConnection(t, second)

	mustExecContext(t, first, ctx, "UPDATE "+pq.QuoteIdentifier(table)+" SET name = 'changed' WHERE id = 1")
	mustExecContext(t, second, ctx, "INSERT INTO "+pq.QuoteIdentifier(table)+" (id, name) VALUES (2, 'second connection')")

	rolledBack := beginTransaction(t, proxy, ctx)
	mustExecContext(t, rolledBack, ctx, "INSERT INTO "+pq.QuoteIdentifier(table)+" (id, name) VALUES (3, 'rolled back')")
	if err := rolledBack.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	committed := beginTransaction(t, proxy, ctx)
	mustExecContext(t, committed, ctx, "INSERT INTO "+pq.QuoteIdentifier(table)+" (id, name) VALUES (4, 'committed')")
	if err := committed.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}

	result, err := session.EndTest()
	if err != nil {
		t.Fatalf("end test: %v", err)
	}
	if !containsSQLIdentifier(result.RestoreTables, table) {
		t.Fatalf("restore tables = %v, want %s", result.RestoreTables, table)
	}

	assertRowCount(t, direct, table, 1)
	var name string
	if err := direct.QueryRow("SELECT name FROM " + pq.QuoteIdentifier(table) + " WHERE id = 1").Scan(&name); err != nil {
		t.Fatalf("read baseline row: %v", err)
	}
	if name != "changed" {
		t.Fatalf("baseline name = %q, want changed before adapter restore", name)
	}
}

func TestPostgreSQLConcurrentSessionsIntegration(t *testing.T) {
	if os.Getenv("REWINDLY_GO_TEST_POSTGRES") == "" {
		t.Skip("set REWINDLY_GO_TEST_POSTGRES=1 to run")
	}

	config := postgresTestConfig(t)
	admin := openPostgreSQL(t, config.databaseDSN(config.adminDatabase))
	databases := []string{
		fmt.Sprintf("rewindly_go_%d_0", os.Getpid()),
		fmt.Sprintf("rewindly_go_%d_1", os.Getpid()),
	}
	createPostgreSQLDatabases(t, admin, databases)
	t.Cleanup(func() { dropPostgreSQLDatabases(t, admin, databases) })

	const table = "rewindly_concurrent_events"
	for _, database := range databases {
		direct := openPostgreSQL(t, config.databaseDSN(database))
		mustExec(t, direct, "CREATE TABLE "+pq.QuoteIdentifier(table)+" (id BIGSERIAL PRIMARY KEY, payload TEXT NOT NULL)")
	}

	daemon := startPostgreSQLDaemon(t, "127.0.0.1:13102")
	sessions := make([]*Session, len(databases))
	proxies := make([]*sql.DB, len(databases))
	for worker, database := range databases {
		sessions[worker] = newPostgreSQLSession(t, daemon, config, database, 15500, len(databases), nil)
		proxies[worker] = openPostgreSQL(t, sessions[worker].DSN(config.user, config.password))
		if err := sessions[worker].Setup(); err != nil {
			t.Fatalf("worker %d setup: %v", worker, err)
		}
		if err := sessions[worker].StartTest(fmt.Sprintf("worker %d", worker)); err != nil {
			t.Fatalf("worker %d start: %v", worker, err)
		}
	}

	runConcurrently(t, len(sessions), func(worker int) error {
		_, err := proxies[worker].Exec("INSERT INTO "+pq.QuoteIdentifier(table)+" (payload) VALUES ($1)", fmt.Sprintf("worker %d", worker))
		return err
	})

	for worker, session := range sessions {
		status, err := session.Status()
		if err != nil {
			t.Fatalf("worker %d status: %v", worker, err)
		}
		if status.State != "testing" || status.ConnectedConnections != 1 {
			t.Fatalf("worker %d state = %q, connections = %d", worker, status.State, status.ConnectedConnections)
		}
		if session.ProxyPort() != 15500+worker {
			t.Fatalf("worker %d proxy port = %d", worker, session.ProxyPort())
		}
	}

	runConcurrently(t, len(sessions), func(worker int) error {
		_, err := sessions[worker].EndTest()
		return err
	})
	for _, database := range databases {
		direct := openPostgreSQL(t, config.databaseDSN(database))
		assertRowCount(t, direct, table, 0)
	}
}

type postgresConfig struct {
	host          string
	port          int
	user          string
	password      string
	database      string
	adminDatabase string
}

func postgresTestConfig(t *testing.T) postgresConfig {
	t.Helper()
	return postgresConfig{
		host:          envOr("REWINDLY_TEST_POSTGRES_HOST", "127.0.0.1"),
		port:          envInt(t, "REWINDLY_TEST_POSTGRES_PORT", 5432),
		user:          envOr("REWINDLY_TEST_POSTGRES_USER", "postgres"),
		password:      envOr("REWINDLY_TEST_POSTGRES_PASSWORD", "postgres"),
		database:      envOr("REWINDLY_TEST_POSTGRES_DATABASE", "rewindly_test"),
		adminDatabase: envOr("REWINDLY_TEST_POSTGRES_ADMIN_DATABASE", "postgres"),
	}
}

func (c postgresConfig) databaseDSN(database string) string {
	return fmt.Sprintf(
		"host=%s port=%d user=%s password=%s dbname=%s sslmode=disable",
		c.host, c.port, c.user, c.password, database,
	)
}

func startPostgreSQLDaemon(t *testing.T, httpAddr string) *Daemon {
	t.Helper()
	daemon := NewDaemon(DaemonConfig{HTTPAddr: httpAddr, DBType: "postgres", LogLevel: "warn"})
	if err := daemon.Start(); err != nil {
		t.Fatalf("start daemon: %v", err)
	}
	t.Cleanup(func() {
		if err := daemon.Stop(); err != nil {
			t.Errorf("stop daemon: %v", err)
		}
	})
	return daemon
}

func newPostgreSQLSession(
	t *testing.T,
	daemon *Daemon,
	config postgresConfig,
	database string,
	basePort int,
	workerSlots int,
	exceptTables map[string]ExceptTableConfig,
) *Session {
	t.Helper()
	session, err := NewSession(Config{
		DBType: PostgreSQL, ControlPlane: daemon.ControlPlaneURL(),
		Upstream: fmt.Sprintf("%s:%d", config.host, config.port), Database: database,
		User: config.user, Password: config.password, BasePort: basePort, WorkerSlots: workerSlots,
		ExceptTables: exceptTables,
	})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	t.Cleanup(func() {
		if err := session.Close(); err != nil {
			t.Errorf("close session: %v", err)
		}
	})
	return session
}

func openPostgreSQL(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	database, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open PostgreSQL: %v", err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close PostgreSQL: %v", err)
		}
	})
	if err := database.Ping(); err != nil {
		t.Fatalf("ping PostgreSQL: %v", err)
	}
	return database
}

func createPostgreSQLDatabases(t *testing.T, admin *sql.DB, databases []string) {
	t.Helper()
	for _, database := range databases {
		mustExec(t, admin, "DROP DATABASE IF EXISTS "+pq.QuoteIdentifier(database)+" WITH (FORCE)")
		mustExec(t, admin, "CREATE DATABASE "+pq.QuoteIdentifier(database))
	}
}

func dropPostgreSQLDatabases(t *testing.T, admin *sql.DB, databases []string) {
	t.Helper()
	for _, database := range databases {
		if _, err := admin.Exec("DROP DATABASE IF EXISTS " + pq.QuoteIdentifier(database) + " WITH (FORCE)"); err != nil {
			t.Errorf("drop database %s: %v", database, err)
		}
	}
}

func dedicatedConnection(t *testing.T, database *sql.DB, ctx context.Context) *sql.Conn {
	t.Helper()
	connection, err := database.Conn(ctx)
	if err != nil {
		t.Fatalf("dedicated connection: %v", err)
	}
	return connection
}

func beginTransaction(t *testing.T, database *sql.DB, ctx context.Context) *sql.Tx {
	t.Helper()
	transaction, err := database.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin transaction: %v", err)
	}
	return transaction
}

type contextExecutor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func mustExecContext(t *testing.T, executor contextExecutor, ctx context.Context, query string, args ...any) {
	t.Helper()
	if _, err := executor.ExecContext(ctx, query, args...); err != nil {
		t.Fatalf("execute %q: %v", query, err)
	}
}

func mustExec(t *testing.T, database *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := database.Exec(query, args...); err != nil {
		t.Fatalf("execute %q: %v", query, err)
	}
}

func assertRowCount(t *testing.T, database *sql.DB, table string, want int) {
	t.Helper()
	var count int
	if err := database.QueryRow("SELECT COUNT(*) FROM " + pq.QuoteIdentifier(table)).Scan(&count); err != nil {
		t.Fatalf("count rows in %s: %v", table, err)
	}
	if count != want {
		t.Fatalf("row count in %s = %d, want %d", table, count, want)
	}
}

func runConcurrently(t *testing.T, count int, operation func(int) error) {
	t.Helper()
	errors := make(chan error, count)
	var workers sync.WaitGroup
	for worker := range count {
		workers.Add(1)
		go func() {
			defer workers.Done()
			errors <- operation(worker)
		}()
	}
	workers.Wait()
	close(errors)
	for err := range errors {
		if err != nil {
			t.Fatalf("concurrent operation: %v", err)
		}
	}
}
