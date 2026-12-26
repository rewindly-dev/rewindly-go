package migrate

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"strings"
)

//go:embed *.sql
var Migrations embed.FS

// Apply creates the sample schema before the Rewindly baseline is captured.
func Apply(ctx context.Context, database *sql.DB) error {
	data, err := Migrations.ReadFile("1_add_posts.sql")
	if err != nil {
		return fmt.Errorf("read migration: %w", err)
	}

	up, _, _ := strings.Cut(string(data), "-- +goose Down")
	if _, err := database.ExecContext(ctx, up); err != nil {
		return fmt.Errorf("apply migration: %w", err)
	}

	return nil
}
