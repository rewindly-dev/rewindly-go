package repository

import (
	"database/sql"

	"github.com/go-sql-driver/mysql"
)

// OpenDatabase is shared by the application and its tests. Rewindly only
// changes config.Addr, so a driver decorator can stay in this factory.
func OpenDatabase(config mysql.Config) (*sql.DB, error) {
	connector, err := mysql.NewConnector(&config)
	if err != nil {
		return nil, err
	}

	return sql.OpenDB(connector), nil
}
