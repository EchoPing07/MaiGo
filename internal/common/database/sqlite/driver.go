// Package sqlite selects the SQLite backend and applies per-connection settings.
package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
)

type connector struct {
	driver  driver.Driver
	dsn     string
	pragmas []string
}

func Open(dsn string, pragmas ...string) (*sql.DB, error) {
	return OpenWithDriver(dsn, NewDriver(), pragmas...)
}

func OpenWithDriver(dsn string, backend driver.Driver, pragmas ...string) (*sql.DB, error) {
	path, query, hasQuery := strings.Cut(dsn, "?")
	if hasQuery {
		values, err := url.ParseQuery(query)
		if err != nil {
			return nil, fmt.Errorf("SQLite DSN: %w", err)
		}
		if configured := values["_pragma"]; len(configured) > 0 {
			pragmas = append(configured, pragmas...)
			values.Del("_pragma")
			dsn = path
			if len(values) != 0 {
				dsn += "?" + values.Encode()
			}
		}
	}
	return sql.OpenDB(&connector{driver: backend, dsn: dsn, pragmas: pragmas}), nil
}

func (c *connector) Driver() driver.Driver { return c.driver }

func (c *connector) Connect(ctx context.Context) (driver.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	conn, err := c.driver.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	if len(c.pragmas) == 0 {
		return conn, nil
	}
	exec, ok := conn.(driver.ExecerContext)
	if !ok {
		_ = conn.Close()
		return nil, fmt.Errorf("SQLite backend %T does not support connection PRAGMAs", conn)
	}
	for _, pragma := range c.pragmas {
		if _, err := exec.ExecContext(ctx, "PRAGMA "+pragma, nil); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("SQLite PRAGMA %s: %w", pragma, err)
		}
	}
	return conn, nil
}

func FileURI(path, mode string) string {
	path = filepath.ToSlash(path)
	prefix := "file:"
	if strings.HasPrefix(path, "//") {
		prefix += "//"
	}
	uri := prefix + (&url.URL{Path: path}).EscapedPath()
	if mode != "" {
		uri += "?mode=" + url.QueryEscape(mode)
	}
	return uri
}
