package rewindly

import (
	"fmt"
	"path/filepath"
	"strings"
)

type sqliteCreateSessionRequest struct {
	Port     int    `json:"port"`
	Database string `json:"database"`
}

// ReconnectError means a SQLite setup or end operation succeeded on the daemon,
// but the application's Reconnect hook failed. The snapshot or restoration is
// already complete. Fix the hook and call it again; do not repeat Setup/EndTest.
type ReconnectError struct {
	Operation string
	Err       error
}

func (e *ReconnectError) Error() string {
	return fmt.Sprintf("SQLite %s succeeded, but reconnect failed: %v", e.Operation, e.Err)
}

// Unwrap returns the connection hook's error.
func (e *ReconnectError) Unwrap() error { return e.Err }

func validateSQLiteConfig(config Config) error {
	if config.Database == ":memory:" || strings.HasPrefix(config.Database, "file:") || !filepath.IsAbs(config.Database) {
		return fmt.Errorf("SQLite database must be an absolute file path; memory databases and URIs are unsupported")
	}
	if config.Disconnect == nil || config.Reconnect == nil {
		return fmt.Errorf("SQLite requires Disconnect and Reconnect hooks")
	}
	if config.Upstream != "" || config.User != "" || config.Password != "" || config.SearchPath != "" ||
		len(config.ExceptTables) != 0 || config.Passthrough {
		return fmt.Errorf("SQLite snapshots do not support upstream, credentials, search_path, except_tables or passthrough")
	}

	// The daemon validates existence and file identity on its own filesystem.
	return nil
}

func (s *Session) sqliteConnectionBoundary(operation string, perform func() error) error {
	if s.config.DBType != SQLite {
		return perform()
	}

	if err := s.config.Disconnect(); err != nil {
		return fmt.Errorf("SQLite disconnect before %s: %w", operation, err)
	}

	if err := perform(); err != nil {
		return err
	}

	if err := s.config.Reconnect(); err != nil {
		return &ReconnectError{Operation: operation, Err: err}
	}

	return nil
}
