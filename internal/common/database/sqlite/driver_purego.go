//go:build !cgo || !sqlite_fts5

package sqlite

import (
	"database/sql/driver"
	"errors"

	gosqlite "github.com/glebarez/go-sqlite"
)

const Backend = "glebarez/go-sqlite"

func NewDriver() driver.Driver { return &gosqlite.Driver{} }

func IsConstraint(err error) bool {
	var sqliteErr *gosqlite.Error
	return errors.As(err, &sqliteErr) && sqliteErr.Code()&0xff == 19
}
