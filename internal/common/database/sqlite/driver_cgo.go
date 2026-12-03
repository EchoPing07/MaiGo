//go:build cgo && sqlite_fts5

package sqlite

import (
	"database/sql/driver"
	"errors"

	"github.com/mattn/go-sqlite3"
)

const Backend = "mattn/go-sqlite3"

func NewDriver() driver.Driver { return &sqlite3.SQLiteDriver{} }

func IsConstraint(err error) bool {
	var sqliteErr sqlite3.Error
	return errors.As(err, &sqliteErr) && sqliteErr.Code == sqlite3.ErrConstraint
}
