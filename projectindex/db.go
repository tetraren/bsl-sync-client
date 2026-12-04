// Package projectindex owns the shared SQLite schema used by the two executables.
package projectindex

import (
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schema string

const SchemaVersion = 4

func Open(name string) (*sql.DB, error) {
	name, err := filepath.Abs(name)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(name)}
	if len(u.Path) > 1 && u.Path[1] == ':' {
		u.Path = "/" + u.Path
	}
	opts := url.Values{"_pragma": {"busy_timeout(5000)", "foreign_keys(ON)", "synchronous(FULL)"}, "_txlock": {"immediate"}}
	u.RawQuery = opts.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func migrate(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	switch version {
	case 0:
		var tables, known int
		err := tx.QueryRow(`SELECT count(*),count(CASE WHEN name IN ('binding','acknowledged','sync_status') THEN 1 END)
            FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%'`).Scan(&tables, &known)
		if err != nil {
			return err
		}
		if tables != 0 && (tables != 3 || known != 3) {
			return errors.New("неизвестная схема SQLite версии 0")
		}
		if tables != 0 {
			for _, query := range []string{
				"SELECT id,owner,root_id,revision,pending_id,pending FROM binding LIMIT 0",
				"SELECT binding,path,size,mtime,hash FROM acknowledged LIMIT 0",
				"SELECT binding,body FROM sync_status LIMIT 0",
			} {
				rows, err := tx.Query(query)
				if err != nil {
					return err
				}
				if err := rows.Close(); err != nil {
					return err
				}
			}
		}
		if _, err := tx.Exec(schema); err != nil {
			return err
		}
	case SchemaVersion:
		// Both programs use the same migration.
		return tx.Commit()
	case 1:
		// A previously verified hash acquires a stamp on the next full reindex.
	case 2:
	case 3:
	default:
		return fmt.Errorf("неподдерживаемая версия SQLite Project Index %d", version)
	}
	if version < 2 {
		if _, err := tx.Exec("ALTER TABLE fs_observations ADD COLUMN stamp TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}
	if version < 3 {
		if _, err := tx.Exec(`CREATE TABLE unpack_project(
			root_id TEXT PRIMARY KEY,
			identity TEXT NOT NULL,
			pending TEXT NOT NULL DEFAULT '',
			partial_errors INTEGER NOT NULL DEFAULT 0,
			partial_summary TEXT NOT NULL DEFAULT ''
		);
		CREATE TABLE unpack_files(root_id TEXT NOT NULL REFERENCES unpack_project(root_id), path TEXT NOT NULL, sha256 TEXT NOT NULL, PRIMARY KEY(root_id,path)) WITHOUT ROWID;
		PRAGMA user_version=4`); err != nil {
			return err
		}
		return tx.Commit()
	}
	if _, err := tx.Exec(`ALTER TABLE unpack_project ADD COLUMN partial_errors INTEGER NOT NULL DEFAULT 0;
		ALTER TABLE unpack_project ADD COLUMN partial_summary TEXT NOT NULL DEFAULT '';
		PRAGMA user_version=4`); err != nil {
		return err
	}
	return tx.Commit()
}
