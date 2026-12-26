package repository_test

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/rewindly-dev/rewindly-go/example/internal/domain/model"
	"github.com/rewindly-dev/rewindly-go/example/internal/infrastructure/repository"
)

func TestRewindlyRepository(t *testing.T) {
	env := newTestEnvironment(t)
	posts := repository.NewPostRepository(env.database)

	// One session belongs to one test boundary at a time. These subtests are
	// serial; each t.Run returns only after TrackTest's cleanup has run.
	t.Run("read fixtures", func(t *testing.T) {
		assertReadPostFixtures(t, env, posts)
	})
	env.assertBaseline(t)

	t.Run("create and delete disposable rows", func(t *testing.T) {
		assertDisposablePostLifecycle(t, env, posts)
	})
	env.assertBaseline(t)

	t.Run("real transactions and multiple pooled connections", func(t *testing.T) {
		assertPostTransactionsAndConnections(t, env, posts)
	})
	env.assertBaseline(t)

	t.Run("restore updated and deleted fixtures", func(t *testing.T) {
		exercisePostFixtureChanges(t, env, posts)
	})
	env.assertBaseline(t)
}

func exercisePostFixtureChanges(t *testing.T, env *testEnvironment, posts *repository.PostRepository) {
	t.Helper()

	if err := env.session.TrackTestWithRestore(t, env.restoreFixtures); err != nil {
		t.Fatal(err)
	}

	post, err := posts.Update(1, "Changed fixture")
	if err != nil {
		t.Fatal(err)
	}
	if post.Title != "Changed fixture" {
		t.Fatalf("updated post = %#v", post)
	}

	if err := posts.Delete(2); err != nil {
		t.Fatal(err)
	}

	if _, err := posts.Create("Also cleaned during fixture restoration"); err != nil {
		t.Fatal(err)
	}
}

func assertReadPostFixtures(t *testing.T, env *testEnvironment, posts *repository.PostRepository) {
	t.Helper()

	if err := env.session.TrackTest(t); err != nil {
		t.Fatal(err)
	}

	post, err := posts.Find(1)
	if err != nil {
		t.Fatal(err)
	}
	if want := (model.Post{ID: 1, Title: "A fixture post"}); post != want {
		t.Fatalf("Find(1) = %#v, want %#v", post, want)
	}

	if _, err := posts.Find(0); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("Find(0) error = %v, want sql.ErrNoRows", err)
	}
}

func assertDisposablePostLifecycle(t *testing.T, env *testEnvironment, posts *repository.PostRepository) {
	t.Helper()

	if err := env.session.TrackTest(t); err != nil {
		t.Fatal(err)
	}

	post, err := posts.Create("Created in the test")
	if err != nil {
		t.Fatal(err)
	}
	if !post.IsValid() || post.Title != "Created in the test" {
		t.Fatalf("Create returned %#v", post)
	}

	if _, err := posts.Create("Removed automatically by Rewindly"); err != nil {
		t.Fatal(err)
	}

	if err := posts.Delete(post.ID); err != nil {
		t.Fatal(err)
	}

	if _, err := posts.Find(post.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("deleted post error = %v, want sql.ErrNoRows", err)
	}
}

func assertPostTransactionsAndConnections(t *testing.T, env *testEnvironment, posts *repository.PostRepository) {
	t.Helper()

	if err := env.session.TrackTest(t); err != nil {
		t.Fatal(err)
	}

	exercisePostTransactions(t, env.database)

	first, err := env.database.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := first.Close(); err != nil {
			t.Errorf("close first pooled connection: %v", err)
		}
	}()

	second, err := env.database.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := second.Close(); err != nil {
			t.Errorf("close second pooled connection: %v", err)
		}
	}()

	for _, conn := range []*sql.Conn{first, second} {
		if _, err := conn.ExecContext(t.Context(), "INSERT INTO posts (title) VALUES (?)", "Pooled connection"); err != nil {
			t.Fatal(err)
		}
	}

	actual, err := posts.FindAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(actual) != 5 {
		t.Fatalf("rows in test = %d, want 2 fixtures + 1 committed + 2 pooled", len(actual))
	}
}

func exercisePostTransactions(t *testing.T, db *sql.DB) {
	t.Helper()

	committed, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackIfOpen(t, committed)

	if _, err := committed.Exec("INSERT INTO posts (title) VALUES (?)", "Committed"); err != nil {
		t.Fatal(err)
	}

	if err := committed.Commit(); err != nil {
		t.Fatal(err)
	}

	rolledBack, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackIfOpen(t, rolledBack)

	if _, err := rolledBack.Exec("INSERT INTO posts (title) VALUES (?)", "Rolled back"); err != nil {
		t.Fatal(err)
	}

	if err := rolledBack.Rollback(); err != nil {
		t.Fatal(err)
	}
}

func rollbackIfOpen(t *testing.T, tx *sql.Tx) {
	t.Helper()
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		t.Errorf("rollback transaction: %v", err)
	}
}
