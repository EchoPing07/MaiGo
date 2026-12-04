//go:build cgo && sqlite_fts5

package memory

import (
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func newSQLiteDialector(conn gorm.ConnPool) gorm.Dialector {
	return sqlite.Dialector{Conn: conn}
}
