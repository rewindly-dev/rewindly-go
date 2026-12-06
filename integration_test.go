package rewindly

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

func TestMySQLDatabaseSQLIntegration(t *testing.T) {
	if os.Getenv("REWINDLY_GO_TEST_MYSQL") == "" {
		t.Skip("set REWINDLY_GO_TEST_MYSQL=1 to run")
	}

	host := envOr("REWINDLY_TEST_MYSQL_HOST", "127.0.0.1")
	port := envInt(t, "REWINDLY_TEST_MYSQL_PORT", 3306)
	user := envOr("REWINDLY_TEST_MYSQL_USER", "rewindly")
	password := envOr("REWINDLY_TEST_MYSQL_PASSWORD", "rewindly")
	database := envOr("REWINDLY_TEST_MYSQL_DATABASE", "rewindly_test")
	table := "rewindly_go_integration"

	direct := openMySQL(t, mysql.Config{
		User: user, Passwd: password, Net: "tcp",
		Addr: fmt.Sprintf("%s:%d", host, port), DBName: database,
	})
	t.Cleanup(func() { _, _ = direct.Exec("DROP TABLE IF EXISTS " + table) })

	seedMySQLIntegrationTable(t, direct, table)

	daemon := NewDaemon(DaemonConfig{
		HTTPAddr: "127.0.0.1:13100", DBType: "mysql", LogLevel: "warn",
	})
	if err := daemon.Start(); err != nil {
		t.Fatalf("start daemon: %v", err)
	}
	t.Cleanup(func() {
		if err := daemon.Stop(); err != nil {
			t.Errorf("stop daemon: %v", err)
		}
	})

	session, err := NewSession(Config{
		DBType: MySQL, ControlPlane: daemon.ControlPlaneURL(),
		Upstream: fmt.Sprintf("%s:%d", host, port), Database: database,
		User: user, Password: password, BasePort: 13360,
		ExceptTables: map[string]ExceptTableConfig{table: {Cached: true}},
	})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	t.Cleanup(func() {
		if err := session.Close(); err != nil {
			t.Errorf("close session: %v", err)
		}
	})

	proxy := openMySQL(t, mysql.Config{
		User: user, Passwd: password, Net: "tcp",
		Addr: session.ProxyAddr(), DBName: database,
	})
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
	first, err := proxy.Conn(ctx)
	if err != nil {
		t.Fatalf("first pooled connection: %v", err)
	}
	defer closeSQLConnection(t, first)
	second, err := proxy.Conn(ctx)
	if err != nil {
		t.Fatalf("second pooled connection: %v", err)
	}
	defer closeSQLConnection(t, second)

	if _, err := first.ExecContext(ctx, "UPDATE "+table+" SET name = 'changed' WHERE id = 1"); err != nil {
		t.Fatalf("update baseline row: %v", err)
	}
	if _, err := second.ExecContext(ctx, "INSERT INTO "+table+" (id, name) VALUES (2, 'second connection')"); err != nil {
		t.Fatalf("insert from second connection: %v", err)
	}
	exerciseMySQLTransactions(t, ctx, proxy, table)

	result, err := session.EndTest()
	if err != nil {
		t.Fatalf("end test: %v", err)
	}
	if !containsSQLIdentifier(result.RestoreTables, table) {
		t.Fatalf("restore tables = %v, want %s", result.RestoreTables, table)
	}

	assertAndRestoreMySQLFixture(t, direct, table)
}

func seedMySQLIntegrationTable(t *testing.T, direct *sql.DB, table string) {
	t.Helper()
	if _, err := direct.Exec("DROP TABLE IF EXISTS " + table); err != nil {
		t.Fatalf("drop integration table: %v", err)
	}
	if _, err := direct.Exec("CREATE TABLE " + table + " (id BIGINT PRIMARY KEY, name VARCHAR(255) NOT NULL)"); err != nil {
		t.Fatalf("create integration table: %v", err)
	}
	if _, err := direct.Exec("INSERT INTO " + table + " (id, name) VALUES (1, 'seed')"); err != nil {
		t.Fatalf("insert seed: %v", err)
	}
}

func exerciseMySQLTransactions(t *testing.T, ctx context.Context, proxy *sql.DB, table string) {
	t.Helper()
	tx, err := proxy.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin rollback transaction: %v", err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO "+table+" (id, name) VALUES (3, 'rolled back')"); err != nil {
		t.Fatalf("insert rollback row: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	committed, err := proxy.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin commit transaction: %v", err)
	}
	if _, err := committed.ExecContext(ctx, "INSERT INTO "+table+" (id, name) VALUES (4, 'committed')"); err != nil {
		t.Fatalf("insert committed row: %v", err)
	}
	if err := committed.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

func assertAndRestoreMySQLFixture(t *testing.T, direct *sql.DB, table string) {
	t.Helper()
	var count int
	if err := direct.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&count); err != nil {
		t.Fatalf("count rows after cleanup: %v", err)
	}
	if count != 1 {
		t.Fatalf("row count after cleanup = %d, want baseline row only", count)
	}
	var name string
	if err := direct.QueryRow("SELECT name FROM " + table + " WHERE id = 1").Scan(&name); err != nil {
		t.Fatalf("read baseline row: %v", err)
	}
	if name != "changed" {
		t.Fatalf("baseline name = %q, want changed before adapter restore", name)
	}

	// A fixture/ORM adapter consumes EndTestResult and restores full baseline
	// values. The base Go client intentionally leaves this policy outside core.
	if _, err := direct.Exec("UPDATE " + table + " SET name = 'seed' WHERE id = 1"); err != nil {
		t.Fatalf("restore baseline row: %v", err)
	}
}

func containsSQLIdentifier(identifiers []string, want string) bool {
	for _, identifier := range identifiers {
		parts := strings.Split(identifier, ".")
		for index := range parts {
			parts[index] = strings.Trim(parts[index], "`\"")
		}
		if strings.Join(parts, ".") == want {
			return true
		}
	}
	return false
}

func closeSQLConnection(t *testing.T, connection *sql.Conn) {
	t.Helper()
	if err := connection.Close(); err != nil {
		t.Errorf("close database connection: %v", err)
	}
}

func openMySQL(t *testing.T, config mysql.Config) *sql.DB {
	t.Helper()
	config.AllowNativePasswords = true
	config.MaxAllowedPacket = 64 << 20
	db, err := sql.Open("mysql", config.FormatDSN())
	if err != nil {
		t.Fatalf("open MySQL: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close MySQL: %v", err)
		}
	})
	if err := db.Ping(); err != nil {
		t.Fatalf("ping MySQL: %v", err)
	}
	return db
}

func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func envInt(t *testing.T, name string, fallback int) int {
	t.Helper()
	value := os.Getenv(name)
	if value == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		t.Fatalf("%s must be an integer: %v", name, err)
	}
	return parsed
}
