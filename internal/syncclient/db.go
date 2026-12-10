package syncclient

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"

	"bsl-sync-client/projectindex"
)

type Database struct {
	db       *sql.DB
	exchange sync.RWMutex
}

// PauseExchange drains active exchanges while directory watchers continue collecting events.
func (d *Database) PauseExchange() func() {
	d.exchange.Lock()
	return d.exchange.Unlock
}

func (d *Database) exchangeGuard(ctx context.Context) (func(), error) {
	d.exchange.RLock()
	release, err := projectindex.Guard(ctx, d.db, false)
	if err != nil {
		d.exchange.RUnlock()
		return nil, err
	}
	return func() { release(); d.exchange.RUnlock() }, nil
}

func (d *Database) CheckResume(ctx context.Context) error {
	release, err := projectindex.Guard(ctx, d.db, false)
	if err == nil {
		release()
	}
	return err
}

func (d *Database) HasPendingUnpack(ctx context.Context) bool {
	var pending bool
	return d.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM unpack_project WHERE pending<>'')").Scan(&pending) == nil && pending
}

func (d *Database) ClearPendingUnpack(ctx context.Context) error {
	_, err := d.db.ExecContext(ctx, "UPDATE unpack_project SET pending='' WHERE pending<>''")
	return err
}

// ReadUnpackFiles returns the relative path -> sha256 map saved during CF/CFE
// unpack/update for rootID in sync.db.
func (d *Database) ReadUnpackFiles(ctx context.Context, rootID string) (map[string]string, error) {
	if d == nil || d.db == nil || rootID == "" {
		return nil, nil
	}
	rows, err := d.db.QueryContext(ctx, "SELECT path, sha256 FROM unpack_files WHERE root_id = ?", rootID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	files := make(map[string]string)
	for rows.Next() {
		var rel, hash string
		if err := rows.Scan(&rel, &hash); err != nil {
			return nil, err
		}
		files[rel] = hash
	}
	return files, rows.Err()
}

// ReadObservations loads cached file metadata and SHA-256 hashes from sync.db
// fs_observations for rootID so directory diff scans can skip unchanged files.
func (d *Database) ReadObservations(ctx context.Context, rootID string) (map[string]projectindex.File, error) {
	if d == nil || d.db == nil || rootID == "" {
		return nil, nil
	}
	rows, err := d.db.QueryContext(ctx, "SELECT path, size, mtime_ns, sha256, stamp FROM fs_observations WHERE root_id = ?", rootID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	known := make(map[string]projectindex.File)
	for rows.Next() {
		var rel string
		var f projectindex.File
		if err := rows.Scan(&rel, &f.Size, &f.MtimeNS, &f.SHA256, &f.Stamp); err != nil {
			return nil, err
		}
		known[rel] = f
	}
	return known, rows.Err()
}

func OpenDatabase(name string) (*Database, error) {
	store, err := projectindex.Open(name)
	if err != nil {
		return nil, err
	}
	// Client manifests are independent of upload plans and BSL Unpack generations.
	if _, err := store.Exec(`CREATE TABLE IF NOT EXISTS sync_local_cache(
binding TEXT NOT NULL, root_id TEXT NOT NULL, path TEXT NOT NULL, size INTEGER NOT NULL,
mtime INTEGER NOT NULL, hash TEXT NOT NULL, stamp TEXT NOT NULL,
PRIMARY KEY(binding, path)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS sync_local_state(
binding TEXT PRIMARY KEY, root_id TEXT NOT NULL, epoch INTEGER NOT NULL,
ready INTEGER NOT NULL, verify INTEGER NOT NULL) WITHOUT ROWID`); err != nil {
		store.Close()
		return nil, err
	}
	return &Database{db: store}, nil
}

func (d *Database) Close() error { return d.db.Close() }

func bindingID(c Config, p Project) string {
	parts := []string{c.Hub, c.Issuer, c.ClientID, p.Name}
	// Keep the original key for settings saved before registration IDs existed.
	if p.Registration != "" {
		parts = append(parts, p.Registration)
	}
	bytes, _ := json.Marshal(parts)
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

func (d *Database) ForgetProject(ctx context.Context, c Config, p Project) error {
	return d.forget(ctx, bindingID(c, p))
}

func (d *Database) BoundRootID(ctx context.Context, c Config, p Project) (string, error) {
	if d == nil || d.db == nil {
		return "", nil
	}
	var rootID string
	err := d.db.QueryRowContext(ctx, `SELECT root_id FROM binding WHERE id = ?`, bindingID(c, p)).Scan(&rootID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return rootID, err
}

func (d *Database) forget(ctx context.Context, id string) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, stmt := range []string{
		`DELETE FROM acknowledged WHERE binding = ?`,
		`DELETE FROM sync_local_cache WHERE binding = ?`,
		`DELETE FROM sync_local_state WHERE binding = ?`,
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

func (d *Database) discardPending(ctx context.Context, id string, state *repositoryState) error {
	result, err := d.db.ExecContext(ctx, `UPDATE binding SET pending_id='', pending='[]'
WHERE id=? AND revision=? AND pending_id=?`, id, state.revision, state.pendingID)
	if err := requireRow(result, err); err != nil {
		return err
	}
	state.pendingID, state.pending = "", nil
	return nil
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
			state.files[change.Path] = fileState{Size: change.Size, Mtime: change.Mtime, Hash: change.SHA256}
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
