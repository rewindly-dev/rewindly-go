package repository_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/rewindly-dev/rewindly-go"
	"github.com/rewindly-dev/rewindly-go/example/config"
	"github.com/rewindly-dev/rewindly-go/example/db/migrate"
	"github.com/rewindly-dev/rewindly-go/example/internal/infrastructure/repository"
	"github.com/rewindly-dev/rewindly-go/example/testdata/fixtures"
)

type baselinePost struct {
	ID        int64
	Title     string
	CreatedAt time.Time
	UpdatedAt time.Time
}

type testEnvironment struct {
	database *sql.DB
	direct   *sql.DB
	session  *rewindly.Session
	baseline []baselinePost
}

func startExample(t testing.TB) (*sql.DB, mysql.Config, *rewindly.Daemon, string) {
	t.Helper()

	if os.Getenv("REWINDLY_GO_TEST_EXAMPLE") != "1" {
		t.Skip("set REWINDLY_GO_TEST_EXAMPLE=1 to run the real MySQL/rewindlyd example")
	}

	settings, err := config.NewConfig()
	if err != nil {
		t.Fatal(err)
	}

	connectionConfig := settings.MySQL.ToConfig()
	connectionConfig.DBName = ""
	admin := openDatabase(t, connectionConfig)

	// This suite creates and drops only its own uniquely named database.
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatal(err)
	}
	databaseName := "rewindly_example_test_" + hex.EncodeToString(suffix[:])

	daemon := rewindly.NewDaemon(rewindly.DaemonConfig{
		DBType:   string(rewindly.MySQL),
		HTTPAddr: envOr("REWINDLY_EXAMPLE_HTTP_ADDR", "127.0.0.1:13110"),
		LogLevel: "warn",
	})
	if err := daemon.Start(); err != nil {
		t.Fatalf("start rewindlyd: %v", err)
	}
	t.Cleanup(func() {
		if err := daemon.Stop(); err != nil {
			t.Errorf("stop rewindlyd: %v", err)
		}
	})

	return admin, connectionConfig, daemon, databaseName
}

func newTestEnvironment(t testing.TB) *testEnvironment {
	t.Helper()

	admin, connectionConfig, daemon, databaseName := startExample(t)

	if _, err := admin.Exec("CREATE DATABASE `" + databaseName + "` CHARACTER SET utf8mb4"); err != nil {
		t.Fatalf("create dedicated example database (account needs CREATE/DROP privileges): %v", err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP DATABASE `" + databaseName + "`"); err != nil {
			t.Errorf("drop dedicated example database: %v", err)
		}
	})

	session := startExampleSession(t, daemon, connectionConfig, databaseName)

	connectionConfig.DBName = databaseName
	direct := openDatabase(t, connectionConfig)

	// Use exactly the application's driver factory, changing only its address.
	connectionConfig.Addr = session.ProxyAddr()
	database := openDatabase(t, connectionConfig)
	database.SetMaxOpenConns(5)
	database.SetMaxIdleConns(5)

	if err := migrate.Apply(t.Context(), database); err != nil {
		t.Fatal(err)
	}

	if err := fixtures.LoadFixtures(database, "mysql"); err != nil {
		t.Fatal(err)
	}

	baseline := readPosts(t, direct)

	if err := session.Setup(); err != nil {
		t.Fatalf("capture fixture primary keys: %v", err)
	}

	return &testEnvironment{database: database, direct: direct, session: session, baseline: baseline}
}

func startExampleSession(t testing.TB, daemon *rewindly.Daemon, connectionConfig mysql.Config, databaseName string) *rewindly.Session {
	t.Helper()

	proxyPort, err := strconv.Atoi(envOr("REWINDLY_EXAMPLE_PROXY_PORT", "13370"))
	if err != nil {
		t.Fatalf("REWINDLY_EXAMPLE_PROXY_PORT must be an integer: %v", err)
	}

	session, err := rewindly.NewSession(rewindly.Config{
		DBType:       rewindly.MySQL,
		ControlPlane: daemon.ControlPlaneURL(),
		Upstream:     connectionConfig.Addr,
		Database:     databaseName,
		User:         connectionConfig.User,
		Password:     connectionConfig.Passwd,
		BasePort:     proxyPort,
		ExceptTables: map[string]rewindly.ExceptTableConfig{"posts": {Cached: true}},
	})
	if err != nil {
		t.Fatalf("create Rewindly session: %v", err)
	}
	t.Cleanup(func() {
		if err := session.Close(); err != nil {
			t.Errorf("close Rewindly session: %v", err)
		}
	})

	return session
}

func openDatabase(t testing.TB, config mysql.Config) *sql.DB {
	t.Helper()

	database, err := repository.OpenDatabase(config)
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close database: %v", err)
		}
	})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	if err := database.PingContext(ctx); err != nil {
		t.Fatalf("ping database: %v", err)
	}

	return database
}

func readPosts(t testing.TB, database *sql.DB) []baselinePost {
	t.Helper()

	rows, err := database.Query("SELECT id, title, created_at, updated_at FROM posts ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			t.Errorf("close fixture rows: %v", err)
		}
	}()

	posts := make([]baselinePost, 0)
	for rows.Next() {
		var post baselinePost
		if err := rows.Scan(&post.ID, &post.Title, &post.CreatedAt, &post.UpdatedAt); err != nil {
			t.Fatal(err)
		}
		posts = append(posts, post)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	return posts
}

func (env *testEnvironment) assertBaseline(t *testing.T) {
	t.Helper()

	if actual := readPosts(t, env.direct); !reflect.DeepEqual(actual, env.baseline) {
		t.Fatalf("database after cleanup = %#v; want fixture baseline %#v", actual, env.baseline)
	}
}

// This is a deliberately small fixture adapter for one table. The daemon
// deletes test-created rows; the adapter restores the full mutable fixture rows
// when atomic EndTest metadata asks for them.
func (env *testEnvironment) restoreFixtures(result *rewindly.EndTestResult) (err error) {
	if len(env.baseline) == 0 || (!result.RestoreAllDependents && !containsPosts(result.RestoreTables)) {
		return nil
	}

	tx, err := env.direct.Begin()
	if err != nil {
		return err
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			err = errors.Join(err, fmt.Errorf("rollback fixture restore: %w", rollbackErr))
		}
	}()

	const batchSize = 500
	for posts := range slices.Chunk(env.baseline, batchSize) {
		query, args := postUpsert(posts)
		if _, err := tx.Exec(query, args...); err != nil {
			return fmt.Errorf("restore fixture posts starting at ID %d: %w", posts[0].ID, err)
		}
	}

	return tx.Commit()
}

func postUpsert(posts []baselinePost) (string, []any) {
	args := make([]any, 0, len(posts)*4)
	for _, post := range posts {
		args = append(args, post.ID, post.Title, post.CreatedAt, post.UpdatedAt)
	}

	values := strings.Repeat("(?, ?, ?, ?), ", len(posts)-1) + "(?, ?, ?, ?)"
	query := `INSERT INTO posts (id, title, created_at, updated_at) VALUES ` + values + ` AS fixture
			ON DUPLICATE KEY UPDATE
			title = fixture.title, created_at = fixture.created_at, updated_at = fixture.updated_at`

	return query, args
}

func containsPosts(tables []string) bool {
	for _, table := range tables {
		parts := strings.Split(table, ".")
		if strings.Trim(parts[len(parts)-1], "`\"") == "posts" {
			return true
		}
	}

	return false
}

func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}

	return fallback
}
