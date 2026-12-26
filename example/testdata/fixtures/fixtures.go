package fixtures

import (
	"database/sql"
	_ "embed"
	"fmt"
)

//go:embed posts.sql
var postsSQL string

func LoadFixtures(database *sql.DB, dialect string) error {
	if dialect != "mysql" {
		return fmt.Errorf("sample fixtures require mysql, got %q", dialect)
	}

	if _, err := database.Exec(postsSQL); err != nil {
		return fmt.Errorf("load post fixtures: %w", err)
	}

	return nil
}
