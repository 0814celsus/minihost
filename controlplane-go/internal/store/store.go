// Package store keeps the platform's state in SQLite. See docs/admin.md for the
// overall data model.
//
// The database file is the one the Python control plane used: same schema, same
// value formats, same version table. Either program can open it.
package store

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/url"

	"github.com/jmoiron/sqlx"
	_ "modernc.org/sqlite" // the database driver
)

//go:embed schema.sql
var schema string

// baseRevision is the last Alembic revision of the Python control plane, which
// schema.sql describes.
const baseRevision = "0007"

// migrations are applied in order to databases at an earlier revision. Altering
// a table by copying it must happen with foreign keys off, or dropping the old
// table cascades to every row that references it.
var migrations []struct{ revision, sql string }

// extraTables are only of use to this program. They aren't a new revision, because
// the Python control plane refuses those; it doesn't mind a table it doesn't know.
const extraTables = `CREATE TABLE IF NOT EXISTS ended_sessions (id TEXT PRIMARY KEY, expires_at INTEGER NOT NULL) WITHOUT ROWID`

// Q runs queries: either the database itself or a transaction.
type Q interface {
	Get(dest any, query string, args ...any) error
	Select(dest any, query string, args ...any) error
	Exec(query string, args ...any) (sql.Result, error)
}

// DB is the database. Single statements run on it directly; use Tx for writes
// that belong together.
type DB struct{ *sqlx.DB }

// Open opens the database file, creating or migrating it as needed.
func Open(path string) (*DB, error) {
	params := url.Values{"_txlock": {"immediate"}, "_pragma": {
		"busy_timeout(30000)", "journal_mode(WAL)", "foreign_keys(1)"}}
	conn, err := sqlx.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+"?"+params.Encode())
	if err != nil {
		return nil, err
	}
	db := &DB{conn}
	if err := db.migrate(); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("database %s: %w", path, err)
	}
	return db, nil
}

func (db *DB) migrate() error {
	var tables int
	if err := db.Get(&tables, "SELECT count(*) FROM sqlite_master WHERE type = 'table'"); err != nil {
		return err
	}
	if tables == 0 {
		err := db.Tx(func(tx *sqlx.Tx) error {
			if _, err := tx.Exec(schema); err != nil {
				return err
			}
			_, err := tx.Exec("INSERT INTO alembic_version (version_num) VALUES (?)", baseRevision)
			return err
		})
		if err != nil {
			return err
		}
	}
	var revision string
	if err := db.Get(&revision, "SELECT version_num FROM alembic_version"); err != nil {
		return fmt.Errorf("reading the schema version: %w", err)
	}
	if revision < baseRevision {
		return fmt.Errorf("schema revision %s is too old: start the last Python version of miniHost once, "+
			"which upgrades it to %s", revision, baseRevision)
	}
	latest := baseRevision
	for _, m := range migrations {
		latest = m.revision
		if m.revision <= revision {
			continue
		}
		if err := db.apply(m.revision, m.sql); err != nil {
			return fmt.Errorf("migrating to %s: %w", m.revision, err)
		}
		revision = m.revision
	}
	if revision > latest {
		return fmt.Errorf("schema revision %s is newer than this version of miniHost (%s)", revision, latest)
	}
	return exec(db, extraTables)
}

func (db *DB) apply(revision, statements string) error {
	ctx := context.Background()
	conn, err := db.Connx(ctx) // the pragma is per connection and can't be set in a transaction
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
		return err
	}
	defer conn.ExecContext(ctx, "PRAGMA foreign_keys=ON") //nolint:errcheck // the connection is fine without it
	tx, err := conn.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after the commit
	if _, err := tx.Exec(statements); err != nil {
		return err
	}
	var broken []string
	if err := tx.Select(&broken, `SELECT "table" FROM pragma_foreign_key_check`); err != nil {
		return err
	}
	if len(broken) > 0 {
		return fmt.Errorf("migration left dangling foreign keys in %v", broken)
	}
	if _, err := tx.Exec("UPDATE alembic_version SET version_num = ?", revision); err != nil {
		return err
	}
	return tx.Commit()
}

// Tx runs fn in a write transaction and commits it unless fn fails. fn must not
// use the DB itself or call anything that does: the database has one writer.
func (db *DB) Tx(fn func(tx *sqlx.Tx) error) error {
	tx, err := db.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after the commit
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// Snapshot writes a consistent copy of the database to path.
func (db *DB) Snapshot(path string) error {
	_, err := db.Exec("VACUUM INTO ?", path)
	return err
}

// one loads a single row; nil without an error means there is none.
func one[T any](q Q, query string, args ...any) (*T, error) {
	var row T
	err := q.Get(&row, query, args...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

func all[T any](q Q, query string, args ...any) ([]T, error) {
	var rows []T
	err := q.Select(&rows, query, args...)
	return rows, err
}

func insert(q Q, query string, args ...any) (int64, error) {
	res, err := q.Exec(query, args...)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func exec(q Q, query string, args ...any) error {
	_, err := q.Exec(query, args...)
	return err
}
