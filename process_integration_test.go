package rewindly

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

// Only the child writes during this test. A parent write could mask a failure
// to track the table on a connection opened by a separate process.
func exerciseChildWrite(t *testing.T, session *Session, direct *sql.DB) {
	t.Helper()

	if err := session.StartTest("child write"); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestProxyWriterProcess$")
	cmd.Env = append(os.Environ(), "REWINDLY_CHILD_DRIVER="+string(session.config.DBType),
		"REWINDLY_CHILD_DSN="+session.DSN(session.config.User, session.config.Password))
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child write: %v\n%s", err, output)
	}

	assertChildRows(t, direct, 1)

	if _, err := session.EndTest(); err != nil {
		t.Fatal(err)
	}
	assertChildRows(t, direct, 0)
}

func TestProxyWriterProcess(t *testing.T) {
	driver := os.Getenv("REWINDLY_CHILD_DRIVER")
	if driver == "" {
		t.Skip("run by exerciseChildWrite")
	}

	db, err := sql.Open(driver, os.Getenv("REWINDLY_CHILD_DSN"))
	if err != nil {
		t.Fatal(err)
	}

	mustExec(t, db, "INSERT INTO rewindly_go_integration (id,name) VALUES (5,'child')")

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func assertChildRows(t *testing.T, db *sql.DB, want int) {
	t.Helper()

	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM rewindly_go_integration WHERE id=5 AND name='child'").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != want {
		t.Fatalf("child rows = %d, want %d", count, want)
	}
}

func TestMySQLConcurrentSessionsIntegration(t *testing.T) {
	if os.Getenv("REWINDLY_GO_TEST_MYSQL") == "" {
		t.Skip("set REWINDLY_GO_TEST_MYSQL=1 to run")
	}

	addr := fmt.Sprintf("%s:%d", envOr("REWINDLY_TEST_MYSQL_HOST", "127.0.0.1"), envInt(t, "REWINDLY_TEST_MYSQL_PORT", 3306))
	user := envOr("REWINDLY_TEST_MYSQL_ADMIN_USER", envOr("REWINDLY_TEST_MYSQL_USER", "rewindly"))
	password := envOr("REWINDLY_TEST_MYSQL_ADMIN_PASSWORD", envOr("REWINDLY_TEST_MYSQL_PASSWORD", "rewindly"))

	admin := openMySQL(t, mysql.Config{User: user, Passwd: password, Net: "tcp", Addr: addr})
	daemon := startIntegrationDaemon(t, MySQL, "127.0.0.1:13103")

	sessions := make([]*Session, 2)
	proxies := make([]*sql.DB, 2)
	for worker := range sessions {
		database := fmt.Sprintf("rewindly_go_%d_%d", os.Getpid(), worker)
		mustExec(t, admin, "CREATE DATABASE "+database)
		t.Cleanup(func() {
			if _, err := admin.Exec("DROP DATABASE " + database); err != nil {
				t.Error(err)
			}
		})

		mustExec(t, admin, "CREATE TABLE "+database+".rewindly_concurrent_events (id BIGINT AUTO_INCREMENT PRIMARY KEY, payload TEXT NOT NULL)")

		sessions[worker] = newIntegrationSession(t, Config{
			DBType: MySQL, ControlPlane: daemon.ControlPlaneURL(),
			Upstream: addr, Database: database, User: user, Password: password,
			BasePort: 13370, WorkerSlots: len(sessions),
		})

		proxies[worker] = openMySQL(t, mysql.Config{
			User: user, Passwd: password, Net: "tcp",
			Addr: sessions[worker].ProxyAddr(), DBName: database,
		})
	}

	exerciseConcurrentSessions(t, sessions, proxies, 13370, "?")

	for worker, session := range sessions {
		var count int
		query := "SELECT COUNT(*) FROM " + session.config.Database + ".rewindly_concurrent_events"
		if err := admin.QueryRow(query).Scan(&count); err != nil || count != 0 {
			t.Fatalf("worker %d rows after cleanup = %d: %v", worker, count, err)
		}
	}
}

func exerciseConcurrentSessions(t *testing.T, sessions []*Session, proxies []*sql.DB, basePort int, placeholder string) {
	t.Helper()

	for worker, session := range sessions {
		if err := session.Setup(); err != nil {
			t.Fatalf("worker %d setup: %v", worker, err)
		}

		if err := session.StartTest(fmt.Sprintf("worker %d", worker)); err != nil {
			t.Fatalf("worker %d start: %v", worker, err)
		}
	}

	runConcurrently(t, len(sessions), func(worker int) error {
		_, err := proxies[worker].Exec("INSERT INTO rewindly_concurrent_events (payload) VALUES ("+placeholder+")", fmt.Sprintf("worker %d", worker))
		return err
	})

	for worker, session := range sessions {
		status, err := session.Status()
		if err != nil {
			t.Fatal(err)
		}
		if status.State != "testing" || status.ConnectedConnections != 1 || session.ProxyPort() != basePort+worker {
			t.Fatalf("worker %d: status %+v, port %d", worker, status, session.ProxyPort())
		}

		var payload string
		if err := proxies[worker].QueryRow("SELECT payload FROM rewindly_concurrent_events").Scan(&payload); err != nil || payload != fmt.Sprintf("worker %d", worker) {
			t.Fatalf("worker %d payload %q: %v", worker, payload, err)
		}
	}

	runConcurrently(t, len(sessions), func(worker int) error {
		_, err := sessions[worker].EndTest()
		return err
	})
}

func startIntegrationDaemon(t *testing.T, dbType DBType, httpAddr string) *Daemon {
	t.Helper()

	daemon := NewDaemon(DaemonConfig{HTTPAddr: httpAddr, DBType: string(dbType), LogLevel: "warn"})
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

func newIntegrationSession(t *testing.T, config Config) *Session {
	t.Helper()

	session, err := NewSession(config)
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
