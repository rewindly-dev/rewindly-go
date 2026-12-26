package rewindly

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lib/pq"
)

func TestPostgreSQLPoolIntegration(t *testing.T) {
	if os.Getenv("REWINDLY_GO_TEST_POSTGRES") == "" {
		t.Skip("set REWINDLY_GO_TEST_POSTGRES=1 to run")
	}

	cfg := postgresTestConfig(t)
	admin := openPostgreSQL(t, cfg.databaseDSN(cfg.adminDatabase))
	prefix := fmt.Sprintf("rewindly_pool_%d", os.Getpid())
	daemon := startIntegrationDaemon(t, PostgreSQL, "127.0.0.1:13104")

	var prepared, restored int
	var created []string
	t.Cleanup(func() { dropPostgreSQLDatabases(t, admin, created) })

	config := PoolConfig{
		Config: Config{
			DBType: PostgreSQL, Database: prefix, User: cfg.user, Password: cfg.password,
			Upstream: fmt.Sprintf("%s:%d", cfg.host, cfg.port), ControlPlane: daemon.ControlPlaneURL(),
			ExceptTables: map[string]ExceptTableConfig{"posts": {Cached: true}},
		},
		Name: prefix, Size: 1,
		Prepare: func(ctx context.Context, name string) error {
			if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+pq.QuoteIdentifier(name)); err != nil {
				return err
			}

			created = append(created, name)
			return nil
		},
		Open: func(addr, name string) (*sql.DB, error) {
			return sql.Open("postgres", fmt.Sprintf("postgres://%s:%s@%s/%s?sslmode=disable", cfg.user, cfg.password, addr, name))
		},
		Setup: func(ctx context.Context, db *sql.DB) error {
			prepared++
			_, err := db.ExecContext(ctx, "CREATE TABLE posts (id INT PRIMARY KEY, title TEXT); INSERT INTO posts VALUES (1,'seed')")
			return err
		},
		Restore: func(db *sql.DB, result *EndTestResult) error {
			if !containsSQLIdentifier(result.RestoreTables, "posts") {
				return fmt.Errorf("missing restoration metadata: %v", result)
			}

			restored++
			_, err := db.Exec("UPDATE posts SET title='seed' WHERE id=1")
			return err
		},
	}
	pool, err := NewPool(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	t.Cleanup(func() {
		if err := pool.Destroy(context.Background()); err != nil {
			t.Error(err)
		}
	})

	t.Run("initialize", func(t *testing.T) { exercisePostgreSQLWorker(t, pool) })
	t.Run("timeout during open", func(t *testing.T) { expireWorkerOpen(t, config) })
	t.Run("cancel during start", func(t *testing.T) { cancelWorkerStart(t, config) })
	t.Run("reuse", func(t *testing.T) { exercisePostgreSQLWorker(t, pool) })

	if prepared != 1 || restored != 2 {
		t.Fatalf("setup=%d restore=%d", prepared, restored)
	}
}

func expireWorkerOpen(t *testing.T, cfg PoolConfig) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()

	open := cfg.Open
	opened := false
	cfg.Open = func(addr, name string) (*sql.DB, error) {
		opened = true
		<-ctx.Done()
		return open(addr, name)
	}
	slow, err := NewPool(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer slow.Close()

	if _, err := slow.AcquireContext(ctx, t); !opened || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("opened=%v, acquire error=%v", opened, err)
	}
}

func cancelWorkerStart(t *testing.T, cfg PoolConfig) {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	cfg.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/start") {
			cancel()
		}
		return http.DefaultTransport.RoundTrip(r)
	})}
	pool, err := NewPool(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	if _, err := pool.AcquireContext(ctx, t); !errors.Is(err, context.Canceled) {
		t.Fatalf("acquire error=%v", err)
	}
}

func exercisePostgreSQLWorker(t *testing.T, pool *Pool) {
	t.Helper()

	w, err := pool.Acquire(t)
	if err != nil {
		t.Fatal(err)
	}

	var title string
	if err := w.DB.QueryRow("SELECT title FROM posts WHERE id=1").Scan(&title); err != nil || title != "seed" {
		t.Fatalf("title=%q err=%v", title, err)
	}

	mustExec(t, w.DB, "UPDATE posts SET title='updated' WHERE id=1")
	mustExec(t, w.DB, "INSERT INTO posts VALUES (2,'temporary')")
}
