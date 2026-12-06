// Package patchdiff tracks configuration file baselines, diffs, and patch
// history in a standalone SQLite database (diff.db) using relative paths.
package patchdiff

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const SchemaVersion = 1

const (
	KindImport = "import"
	KindPatch  = "patch"
	KindManual = "manual"

	StatusPending   = "pending"
	StatusApplied   = "applied"
	StatusReverted  = "reverted"
	StatusCancelled = "cancelled"
)

const diffSchema = `
CREATE TABLE IF NOT EXISTS diff_repo (
	repo_id TEXT PRIMARY KEY,
	config_uuid TEXT NOT NULL DEFAULT '',
	container_ext TEXT NOT NULL DEFAULT '.cf',
	created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS diff_snapshot (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	repo_id TEXT NOT NULL REFERENCES diff_repo(repo_id) ON DELETE CASCADE,
	kind TEXT NOT NULL CHECK (kind IN ('import', 'patch', 'manual')),
	status TEXT NOT NULL CHECK (status IN ('pending', 'applied', 'reverted', 'cancelled')),
	patch_file TEXT NOT NULL DEFAULT '',
	merge_file TEXT NOT NULL DEFAULT '',
	platform TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	applied_at INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_diff_snapshot_repo ON diff_snapshot(repo_id, id);

CREATE TABLE IF NOT EXISTS diff_snapshot_file (
	snapshot_id INTEGER NOT NULL REFERENCES diff_snapshot(id) ON DELETE CASCADE,
	path TEXT NOT NULL,
	sha256 TEXT NOT NULL,
	PRIMARY KEY (snapshot_id, path)
) WITHOUT ROWID;

PRAGMA user_version = 1;
`

// Store manages the diff.db SQLite database.
type Store struct {
	db *sql.DB
}

// SnapshotInfo describes a pending or applied patch snapshot.
type SnapshotInfo struct {
	ID        int64
	RepoID    string
	Kind      string
	Status    string
	PatchFile string
	MergeFile string
	Platform  string
	CreatedAt time.Time
	AppliedAt time.Time
	FileCount int
	Files     []string
}

// Open opens or initializes diff.db at the given path.
func Open(name string) (*Store, error) {
	abs, err := filepath.Abs(name)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0700); err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(abs)}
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
	return &Store{db: db}, nil
}

// Close closes the underlying SQLite connection.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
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
		if _, err := tx.Exec(diffSchema); err != nil {
			return err
		}
		return tx.Commit()
	case SchemaVersion:
		return tx.Commit()
	default:
		return fmt.Errorf("неподдерживаемая версия схемы diff.db: %d", version)
	}
}

func normalizeRelPath(p string) string {
	p = strings.ReplaceAll(strings.TrimSpace(p), `\`, "/")
	p = strings.TrimPrefix(p, "./")
	p = path.Clean(p)
	if p == "." || p == "/" {
		return ""
	}
	return p
}

// EnsureRepo creates or updates the repository header row.
func (s *Store) EnsureRepo(ctx context.Context, repoID, configUUID, containerExt string) error {
	if repoID == "" {
		return errors.New("пустой идентификатор репозитория diff.db")
	}
	if containerExt == "" {
		containerExt = ".cf"
	}
	now := time.Now().Unix()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO diff_repo(repo_id, config_uuid, container_ext, created_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(repo_id) DO UPDATE SET
			config_uuid = CASE WHEN excluded.config_uuid <> '' THEN excluded.config_uuid ELSE diff_repo.config_uuid END,
			container_ext = CASE WHEN excluded.container_ext <> '' THEN excluded.container_ext ELSE diff_repo.container_ext END
	`, repoID, configUUID, containerExt, now)
	return err
}

// HasBaseline reports whether repoID already has at least one full baseline
// snapshot (from CF/CFE import/update or manual baseline).
func (s *Store) HasBaseline(ctx context.Context, repoID string) (bool, error) {
	var exists int
	err := s.db.QueryRowContext(ctx, `
		SELECT 1 FROM diff_snapshot
		WHERE repo_id = ? AND kind IN ('import', 'manual') AND status = 'applied'
		LIMIT 1
	`, repoID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// SeedFromSyncDB imports the initial baseline from sync.db's unpack_files table
// for rootID if diff.db does not yet have a baseline for repoID.
// Returns true if a baseline exists (already existed or was seeded).
func (s *Store) SeedFromSyncDB(ctx context.Context, syncDB *sql.DB, rootID, repoID, configUUID, containerExt string) (bool, error) {
	has, err := s.HasBaseline(ctx, repoID)
	if err != nil || has {
		return has, err
	}
	if syncDB == nil || rootID == "" {
		return false, nil
	}
	files, err := loadUnpackFiles(ctx, syncDB, rootID)
	if err != nil {
		return false, err
	}
	if len(files) == 0 {
		return false, nil
	}
	if _, err := s.RecordBaseline(ctx, repoID, configUUID, containerExt, KindImport, files); err != nil {
		return false, err
	}
	return true, nil
}

// LoadUnpackFiles reads relative path -> sha256 pairs from sync.db unpack_files.
func LoadUnpackFiles(ctx context.Context, syncDB *sql.DB, rootID string) (map[string]string, error) {
	return loadUnpackFiles(ctx, syncDB, rootID)
}

func loadUnpackFiles(ctx context.Context, syncDB *sql.DB, rootID string) (map[string]string, error) {
	rows, err := syncDB.QueryContext(ctx, `SELECT path, sha256 FROM unpack_files WHERE root_id = ?`, rootID)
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
		rel = normalizeRelPath(rel)
		if rel != "" {
			files[rel] = hash
		}
	}
	return files, rows.Err()
}

// RecordBaseline stores a new full baseline snapshot (import or manual) and
// cancels any stale pending patch for the repository.
func (s *Store) RecordBaseline(ctx context.Context, repoID, configUUID, containerExt, kind string, files map[string]string) (int64, error) {
	if kind != KindImport && kind != KindManual {
		return 0, fmt.Errorf("недопустимый тип базового снимка: %s", kind)
	}
	if err := s.EnsureRepo(ctx, repoID, configUUID, containerExt); err != nil {
		return 0, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `
		UPDATE diff_snapshot SET status = 'cancelled'
		WHERE repo_id = ? AND status = 'pending'
	`, repoID); err != nil {
		return 0, err
	}

	now := time.Now().Unix()
	res, err := tx.ExecContext(ctx, `
		INSERT INTO diff_snapshot(repo_id, kind, status, created_at, applied_at)
		VALUES (?, ?, 'applied', ?, ?)
	`, repoID, kind, now, now)
	if err != nil {
		return 0, err
	}
	snapID, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO diff_snapshot_file(snapshot_id, path, sha256) VALUES (?, ?, ?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	for rawPath, hash := range files {
		rel := normalizeRelPath(rawPath)
		if rel == "" || IsIgnoredDiffPath(rel) {
			continue
		}
		if _, err := stmt.ExecContext(ctx, snapID, rel, hash); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return snapID, nil
}

// EffectiveBaseline computes the current baseline map (relative path -> sha256)
// by taking the latest applied full baseline (import/manual) and overlaying all
// subsequent applied patch snapshots in chronological order.
func (s *Store) EffectiveBaseline(ctx context.Context, repoID string) (map[string]string, bool, error) {
	var baseID int64
	err := s.db.QueryRowContext(ctx, `
		SELECT id FROM diff_snapshot
		WHERE repo_id = ? AND kind IN ('import', 'manual') AND status = 'applied'
		ORDER BY id DESC LIMIT 1
	`, repoID).Scan(&baseID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}

	baseline := make(map[string]string)
	if err := s.applySnapshotFiles(ctx, baseID, baseline); err != nil {
		return nil, false, err
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT id FROM diff_snapshot
		WHERE repo_id = ? AND kind = 'patch' AND status = 'applied' AND id > ?
		ORDER BY id ASC
	`, repoID, baseID)
	if err != nil {
		return nil, false, err
	}
	var patchIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, false, err
		}
		patchIDs = append(patchIDs, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, false, err
	}
	rows.Close()

	for _, id := range patchIDs {
		if err := s.applySnapshotFiles(ctx, id, baseline); err != nil {
			return nil, false, err
		}
	}
	return baseline, true, nil
}

func (s *Store) applySnapshotFiles(ctx context.Context, snapshotID int64, dst map[string]string) error {
	rows, err := s.db.QueryContext(ctx, `SELECT path, sha256 FROM diff_snapshot_file WHERE snapshot_id = ?`, snapshotID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var rel, hash string
		if err := rows.Scan(&rel, &hash); err != nil {
			return err
		}
		dst[rel] = hash
	}
	return rows.Err()
}

// CreatePendingPatch records a freshly built patch awaiting user confirmation.
// Any previously pending patch for this repo is marked cancelled.
func (s *Store) CreatePendingPatch(ctx context.Context, repoID, patchFile, mergeFile, platform string, files map[string]string) (int64, error) {
	if len(files) == 0 {
		return 0, errors.New("нельзя создать пустой патч")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `
		UPDATE diff_snapshot SET status = 'cancelled'
		WHERE repo_id = ? AND status = 'pending'
	`, repoID); err != nil {
		return 0, err
	}

	now := time.Now().Unix()
	res, err := tx.ExecContext(ctx, `
		INSERT INTO diff_snapshot(repo_id, kind, status, patch_file, merge_file, platform, created_at, applied_at)
		VALUES (?, 'patch', 'pending', ?, ?, ?, ?, 0)
	`, repoID, patchFile, mergeFile, platform, now)
	if err != nil {
		return 0, err
	}
	snapID, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO diff_snapshot_file(snapshot_id, path, sha256) VALUES (?, ?, ?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	for rawPath, hash := range files {
		rel := normalizeRelPath(rawPath)
		if rel == "" || IsIgnoredDiffPath(rel) {
			continue
		}
		if _, err := stmt.ExecContext(ctx, snapID, rel, hash); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return snapID, nil
}

// PendingPatch returns the active pending patch for repoID, or nil if none.
func (s *Store) PendingPatch(ctx context.Context, repoID string) (*SnapshotInfo, error) {
	var info SnapshotInfo
	var createdUnix, appliedUnix int64
	err := s.db.QueryRowContext(ctx, `
		SELECT id, repo_id, kind, status, patch_file, merge_file, platform, created_at, applied_at
		FROM diff_snapshot
		WHERE repo_id = ? AND kind = 'patch' AND status = 'pending'
		ORDER BY id DESC LIMIT 1
	`, repoID).Scan(&info.ID, &info.RepoID, &info.Kind, &info.Status, &info.PatchFile, &info.MergeFile, &info.Platform, &createdUnix, &appliedUnix)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	info.CreatedAt = time.Unix(createdUnix, 0)
	if appliedUnix > 0 {
		info.AppliedAt = time.Unix(appliedUnix, 0)
	}
	files, err := s.snapshotPaths(ctx, info.ID)
	if err != nil {
		return nil, err
	}
	info.Files = files
	info.FileCount = len(files)
	return &info, nil
}

func (s *Store) snapshotPaths(ctx context.Context, snapshotID int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT path FROM diff_snapshot_file WHERE snapshot_id = ? ORDER BY path`, snapshotID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ConfirmPatch marks a pending patch as applied, shifting the effective baseline
// for all files included in that patch.
func (s *Store) ConfirmPatch(ctx context.Context, snapshotID int64) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE diff_snapshot SET status = 'applied', applied_at = ?
		WHERE id = ? AND kind = 'patch' AND status = 'pending'
	`, time.Now().Unix(), snapshotID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return errors.New("ожидающий патч не найден")
	}
	return nil
}

// CancelPatch marks a pending patch as cancelled without changing the baseline.
func (s *Store) CancelPatch(ctx context.Context, snapshotID int64) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE diff_snapshot SET status = 'cancelled'
		WHERE id = ? AND kind = 'patch' AND status = 'pending'
	`, snapshotID)
	return err
}

// RevertPatch marks an applied patch as reverted so its files return to the diff.
func (s *Store) RevertPatch(ctx context.Context, snapshotID int64) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE diff_snapshot SET status = 'reverted'
		WHERE id = ? AND kind = 'patch' AND status = 'applied'
	`, snapshotID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return errors.New("применённый патч не найден")
	}
	return nil
}

// AppliedPatches returns applied patches created after the latest full baseline,
// ordered newest-first, so the user can review or undo a confirmed patch.
func (s *Store) AppliedPatches(ctx context.Context, repoID string, limit int) ([]SnapshotInfo, error) {
	if limit <= 0 {
		limit = 20
	}
	var baseID int64
	err := s.db.QueryRowContext(ctx, `
		SELECT id FROM diff_snapshot
		WHERE repo_id = ? AND kind IN ('import', 'manual') AND status = 'applied'
		ORDER BY id DESC LIMIT 1
	`, repoID).Scan(&baseID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, repo_id, kind, status, patch_file, merge_file, platform, created_at, applied_at
		FROM diff_snapshot
		WHERE repo_id = ? AND kind = 'patch' AND status = 'applied' AND id > ?
		ORDER BY id DESC LIMIT ?
	`, repoID, baseID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []SnapshotInfo
	for rows.Next() {
		var info SnapshotInfo
		var createdUnix, appliedUnix int64
		if err := rows.Scan(&info.ID, &info.RepoID, &info.Kind, &info.Status, &info.PatchFile, &info.MergeFile, &info.Platform, &createdUnix, &appliedUnix); err != nil {
			return nil, err
		}
		info.CreatedAt = time.Unix(createdUnix, 0)
		if appliedUnix > 0 {
			info.AppliedAt = time.Unix(appliedUnix, 0)
		}
		list = append(list, info)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range list {
		files, err := s.snapshotPaths(ctx, list[i].ID)
		if err != nil {
			return nil, err
		}
		list[i].Files = files
		list[i].FileCount = len(files)
	}
	return list, nil
}

// DeleteRepo removes all diff data for repoID (snapshots and files cascade).
func (s *Store) DeleteRepo(ctx context.Context, repoID string) error {
	if repoID == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM diff_repo WHERE repo_id = ?`, repoID)
	return err
}
