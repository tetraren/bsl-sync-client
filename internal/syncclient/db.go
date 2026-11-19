package syncclient

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"path/filepath"

	_ "modernc.org/sqlite"
)

type Database struct{ db *sql.DB }

func OpenDatabase(name string) (*Database, error) {
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(name)}
	if filepath.VolumeName(name) != "" && len(u.Path) > 1 && u.Path[1] == ':' {
		u.Path = "/" + u.Path
	}
	query := url.Values{"_pragma": {"busy_timeout(5000)", "journal_mode(WAL)", "synchronous(FULL)"}}
	u.RawQuery = query.Encode()
	store, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	store.SetMaxOpenConns(1)
	if _, err := store.Exec(`
CREATE TABLE IF NOT EXISTS binding (
	id TEXT PRIMARY KEY, owner TEXT NOT NULL, root_id TEXT NOT NULL,
	revision INTEGER NOT NULL, pending_id TEXT NOT NULL DEFAULT '', pending TEXT NOT NULL DEFAULT '[]'
);
CREATE TABLE IF NOT EXISTS acknowledged (
	binding TEXT NOT NULL, path TEXT NOT NULL, size INTEGER NOT NULL,
	mtime INTEGER NOT NULL, hash TEXT NOT NULL, PRIMARY KEY(binding, path)
);
CREATE TABLE IF NOT EXISTS sync_status (
	binding TEXT PRIMARY KEY, body TEXT NOT NULL
);`); err != nil {
		store.Close()
		return nil, err
	}
	return &Database{store}, nil
}

func (d *Database) Close() error { return d.db.Close() }

func bindingID(c Config, p Project) string {
	bytes, _ := json.Marshal([]string{c.Hub, c.Issuer, c.ClientID, p.Name})
	checksum := sha256.Sum256(bytes)
	return hex.EncodeToString(checksum[:])
}

type repositoryState struct {
	owner, rootID string
	revision      int64
	pendingID     string
	pending       []batchChange
	files         map[string]fileState
	observed      status
}

func (d *Database) read(ctx context.Context, id string) (repositoryState, error) {
	state := repositoryState{files: make(map[string]fileState)}
	var pending string
	var observation sql.NullString
	err := d.db.QueryRowContext(ctx, `SELECT owner, root_id, revision, pending_id, pending, body
FROM binding LEFT JOIN sync_status ON sync_status.binding = binding.id WHERE id = ?`, id).
		Scan(&state.owner, &state.rootID, &state.revision, &state.pendingID, &pending, &observation)
	if err != nil {
		return state, err
	}
	if err := json.Unmarshal([]byte(pending), &state.pending); err != nil {
		return state, err
	}
	if observation.Valid {
		_ = json.Unmarshal([]byte(observation.String), &state.observed)
	}
	rows, err := d.db.QueryContext(ctx, `SELECT path, size, mtime, hash FROM acknowledged WHERE binding = ?`, id)
	if err != nil {
		return state, err
	}
	defer rows.Close()
	for rows.Next() {
		var path string
		var file fileState
		if err := rows.Scan(&path, &file.Size, &file.Mtime, &file.Hash); err != nil {
			return state, err
		}
		state.files[path] = file
	}
	return state, rows.Err()
}

func (d *Database) rememberStatus(ctx context.Context, id string, observation status) error {
	raw, err := json.Marshal(observation)
	if err != nil {
		return err
	}
	_, err = d.db.ExecContext(ctx, `INSERT INTO sync_status(binding, body) VALUES (?, ?)
ON CONFLICT(binding) DO UPDATE SET body = excluded.body`, id, string(raw))
	return err
}

func (d *Database) CachedProgress(ctx context.Context, config Config, project Project) (Progress, error) {
	var revision int64
	var raw sql.NullString
	err := d.db.QueryRowContext(ctx, `SELECT revision, body
FROM binding LEFT JOIN sync_status ON sync_status.binding = binding.id WHERE id = ?`,
		bindingID(config, project)).Scan(&revision, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return Progress{}, nil
	}
	if err != nil {
		return Progress{}, err
	}
	var saved status
	if raw.Valid {
		_ = json.Unmarshal([]byte(raw.String), &saved)
	}
	if saved.Revision != revision {
		saved = status{Revision: revision, IndexedAt: saved.IndexedAt}
	}
	return progressFrom(saved), nil
}

func (d *Database) forget(ctx context.Context, id string) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, stmt := range []string{
		`DELETE FROM acknowledged WHERE binding = ?`,
		`DELETE FROM sync_status WHERE binding = ?`,
		`DELETE FROM binding WHERE id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, stmt, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (d *Database) bind(ctx context.Context, id, owner, rootID string) error {
	_, err := d.db.ExecContext(ctx, `INSERT INTO binding(id, owner, root_id, revision) VALUES (?, ?, ?, 0)`, id, owner, rootID)
	return err
}

func (d *Database) rebindFolder(ctx context.Context, id, previous, current string) error {
	result, err := d.db.ExecContext(ctx, `UPDATE binding SET root_id = ? WHERE id = ? AND root_id = ?`, current, id, previous)
	return requireRow(result, err)
}

func (d *Database) prepare(ctx context.Context, id, plan string, revision int64, changes []batchChange) error {
	raw, err := json.Marshal(changes)
	if err != nil {
		return err
	}
	result, err := d.db.ExecContext(ctx, `UPDATE binding SET pending_id = ?, pending = ? WHERE id = ? AND revision = ?`,
		plan, string(raw), id, revision)
	return requireRow(result, err)
}

func (d *Database) acknowledge(ctx context.Context, id string, state *repositoryState, next status) error {
	if next.Owner != state.owner || next.Revision != state.revision+1 || next.LastPlanID != state.pendingID || state.pendingID == "" {
		return errors.New("Hub вернул другую ревизию или пакет")
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE binding SET revision = ?, pending_id = '', pending = '[]'
WHERE id = ? AND revision = ? AND pending_id = ?`, next.Revision, id, state.revision, state.pendingID)
	if err := requireRow(result, err); err != nil {
		return err
	}
	for _, change := range state.pending {
		if change.Action == "delete" {
			_, err = tx.ExecContext(ctx, `DELETE FROM acknowledged WHERE binding = ? AND path = ?`, id, change.Path)
		} else {
			_, err = tx.ExecContext(ctx, `INSERT INTO acknowledged(binding, path, size, mtime, hash) VALUES (?, ?, ?, ?, ?)
ON CONFLICT(binding, path) DO UPDATE SET size=excluded.size, mtime=excluded.mtime, hash=excluded.hash`,
				id, change.Path, change.Size, change.Mtime, change.SHA256)
		}
		if err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, change := range state.pending {
		if change.Action == "delete" {
			delete(state.files, change.Path)
		} else {
			state.files[change.Path] = fileState{change.Size, change.Mtime, change.SHA256}
		}
	}
	state.revision = next.Revision
	state.pendingID, state.pending = "", nil
	return nil
}

func requireRow(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		return errors.New("локальная ревизия уже изменилась")
	}
	return err
}
