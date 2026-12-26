package repository_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/rewindly-dev/rewindly-go"
	"github.com/rewindly-dev/rewindly-go/example/config"
	"github.com/rewindly-dev/rewindly-go/example/db/migrate"
	"github.com/rewindly-dev/rewindly-go/example/internal/infrastructure/repository"
	"github.com/rewindly-dev/rewindly-go/example/testdata/fixtures"
)

func examplePool(t testing.TB, admin *sql.DB, cfg mysql.Config, control, prefix, owned string, size int) *rewindly.Pool {
	t.Helper()

	pool, err := rewindly.NewPool(rewindly.PoolConfig{
		Config: rewindly.Config{
			DBType: rewindly.MySQL, ControlPlane: control, Upstream: cfg.Addr,
			Database: prefix, User: cfg.User, Password: cfg.Passwd,
			ExceptTables: map[string]rewindly.ExceptTableConfig{"posts": {Cached: true}},
		},
		Name: prefix, Size: size, Version: "posts-v1",
		Prepare: func(ctx context.Context, name string) error {
			// Record only successful CREATEs, including those in the child process.
			if _, err := admin.ExecContext(ctx, "CREATE DATABASE `"+name+"`"); err != nil {
				return err
			}

			if err := os.WriteFile(filepath.Join(owned, name), nil, 0600); err != nil {
				_, dropErr := admin.Exec("DROP DATABASE `" + name + "`")
				return errors.Join(err, dropErr)
			}

			return nil
		},
		Open: func(addr, database string) (*sql.DB, error) {
			c := cfg
			c.Addr, c.DBName = addr, database

			return repository.OpenDatabase(c)
		},
		Setup: func(ctx context.Context, db *sql.DB) error {
			if err := migrate.Apply(ctx, db); err != nil {
				return err
			}

			return fixtures.LoadFixtures(db, "mysql")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	return pool
}

func ownPool(t testing.TB, size int) (*rewindly.Pool, string, string, string) {
	t.Helper()

	admin, cfg, daemon, prefix := startExample(t)
	owned := t.TempDir()

	pool := examplePool(t, admin, cfg, daemon.ControlPlaneURL(), prefix, owned, size)
	t.Cleanup(func() {
		for i := range pool.Size() {
			name := fmt.Sprintf("%s_%d", prefix, i)
			if _, err := os.Stat(filepath.Join(owned, name)); errors.Is(err, os.ErrNotExist) {
				continue
			} else if err != nil {
				t.Error(err)
				continue
			}

			if _, err := admin.Exec("DROP DATABASE `" + name + "`"); err != nil {
				t.Error(err)
			}
		}
	})

	t.Cleanup(func() {
		if err := pool.Destroy(context.Background()); err != nil {
			t.Error(err)
		}
	})

	return pool, daemon.ControlPlaneURL(), prefix, owned
}

func TestParallelPool(t *testing.T) {
	pool, control, prefix, owned := ownPool(t, 0)
	t.Logf("shared pool limit: %d", pool.Size())

	// Another package would construct the same handle in its own test binary.
	t.Run("two processes", func(t *testing.T) {
		t.Run("child", func(t *testing.T) {
			t.Parallel()

			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPoolChild$", "-test.parallel=4")
			cmd.Env = append(os.Environ(), "EXAMPLE_POOL_URL="+control, "EXAMPLE_POOL_NAME="+prefix, "EXAMPLE_POOL_OWNED="+owned, "REWINDLY_WORKERS="+strconv.Itoa(pool.Size()))
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("child process: %v\n%s", err, out)
			}
		})

		t.Run("local", func(t *testing.T) {
			t.Parallel()

			parallelPosts(t, pool)
		})
	})

	// Both processes have finished. Check the baseline on reuse.
	parallelPosts(t, pool)
}

func TestPoolChild(t *testing.T) {
	if os.Getenv("EXAMPLE_POOL_URL") == "" {
		t.Skip("started by TestParallelPool")
	}

	settings, err := config.NewConfig()
	if err != nil {
		t.Fatal(err)
	}

	prefix := os.Getenv("EXAMPLE_POOL_NAME")
	if !regexp.MustCompile("^rewindly_example_test_[a-f0-9]{16}$").MatchString(prefix) {
		t.Fatal("invalid prefix")
	}

	cfg := settings.MySQL.ToConfig()
	cfg.DBName = ""

	parallelPosts(t, examplePool(t, openDatabase(t, cfg), cfg, os.Getenv("EXAMPLE_POOL_URL"), prefix, os.Getenv("EXAMPLE_POOL_OWNED"), 0))
}

func parallelPosts(t *testing.T, pool *rewindly.Pool) {
	for i := range 6 {
		t.Run(fmt.Sprintf("post-%d", i), func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()

			worker, err := pool.AcquireContext(ctx, t)
			if err != nil {
				t.Fatal(err)
			}

			repo := repository.NewPostRepository(worker.DB)
			if _, err := repo.Create(t.Name()); err != nil {
				t.Fatal(err)
			}

			posts, err := repo.FindAll()
			if err != nil || len(posts) != 3 {
				t.Fatalf("worker %d: expected two fixtures and one isolated insert, got %v (%v)", worker.ID, posts, err)
			}
		})
	}
}

// Each benchmark iteration owns one cleanup, just like an individual test.
type iteration struct {
	*testing.B
	cleanup func()
}

func (i *iteration) Cleanup(f func()) { i.cleanup = f }

func BenchmarkWorker(b *testing.B) {
	b.Run("session", benchmarkSession)

	for _, n := range []int{1, 2, 4} {
		b.Run(fmt.Sprintf("pool-%d", n), func(b *testing.B) {
			benchmarkPool(b, n)
		})
	}
}

func benchmarkSession(b *testing.B) {
	env := newTestEnvironment(b)

	b.ResetTimer()

	for b.Loop() {
		if err := env.session.StartTest("post"); err != nil {
			b.Fatal(err)
		}

		if _, err := repository.NewPostRepository(env.database).Create("post"); err != nil {
			b.Fatal(err)
		}

		if _, err := env.session.EndTest(); err != nil {
			b.Fatal(err)
		}
	}
}

func benchmarkPool(b *testing.B, n int) {
	pool, _, _, _ := ownPool(b, 2)

	// Warm both workers, including migration and fixture load.
	start := time.Now()
	warm := []iteration{{B: b}, {B: b}}
	for i := range warm {
		if _, err := pool.Acquire(&warm[i]); err != nil {
			b.Fatal(err)
		}
	}
	cold := time.Since(start)

	for _, i := range warm {
		i.cleanup()
	}

	b.ResetTimer()

	var wg sync.WaitGroup
	for idx := range n {
		wg.Go(func() {
			runPoolIterations(b, pool, idx, n)
		})
	}

	wg.Wait()

	b.StopTimer()
	b.ReportMetric(float64(cold.Microseconds())/2000, "ms/cold-worker")
}

func runPoolIterations(b *testing.B, pool *rewindly.Pool, idx, n int) {
	for j := idx; j < b.N; j += n {
		it := &iteration{B: b}
		worker, err := pool.Acquire(it)
		if err != nil {
			b.Error(err)
			return
		}

		_, err = repository.NewPostRepository(worker.DB).Create("post")
		it.cleanup()
		if err != nil {
			b.Error(err)
			return
		}
	}
}
