package syncclient

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path"
	"slices"
	"strings"

	"bsl-sync-client/projectindex"
)

type localIndexState struct {
	rootID        string
	epoch         int64
	ready, verify bool
}

func (d *Database) indexState(ctx context.Context, id string) (localIndexState, error) {
	var s localIndexState
	err := d.db.QueryRowContext(ctx, `SELECT root_id,epoch,ready,verify FROM sync_local_state WHERE binding=?`, id).
		Scan(&s.rootID, &s.epoch, &s.ready, &s.verify)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return s, err
}

// Invalidate once per notification batch. A verification requested by the user
// survives a restart even if another scan or upload is already running.
func (d *Database) invalidateIndex(ctx context.Context, id string, verify bool) error {
	_, err := d.db.ExecContext(ctx, `INSERT INTO sync_local_state(binding,root_id,epoch,ready,verify) VALUES (?,'',1,0,?)
ON CONFLICT(binding) DO UPDATE SET epoch=epoch+1,ready=0,verify=max(verify,excluded.verify)`, id, verify)
	return err
}

func (d *Database) RequestFullCheck(ctx context.Context, c Config, p Project) error {
	return d.invalidateIndex(ctx, bindingID(c, p), true)
}

func rememberParents(dirs map[string]bool, name string) {
	for dir := path.Dir(name); !dirs[dir]; dir = path.Dir(dir) {
		dirs[dir] = true
	}
}

func (d *Database) localIndex(ctx context.Context, binding, rootID string) (map[string]fileState, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT path,size,mtime,hash,stamp
FROM sync_local_cache WHERE binding=? AND root_id=?`, binding, rootID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	files := make(map[string]fileState)
	for rows.Next() {
		var name string
		var file fileState
		if err := rows.Scan(&name, &file.Size, &file.Mtime, &file.Hash, &file.Stamp); err != nil {
			return nil, err
		}
		files[name] = file
	}
	return files, rows.Err()
}

// Commit the manifest and its completion marker together before any network
// operation. A notification arriving after take keeps the next epoch dirty.
func (d *Database) commitIndex(ctx context.Context, binding, rootID string, epoch int64, before, current map[string]fileState) error {
	var changed, removed []string
	for name, file := range current {
		if old, ok := before[name]; !ok || file != old {
			changed = append(changed, name)
		}
	}
	for name := range before {
		if _, found := current[name]; !found {
			removed = append(removed, name)
		}
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	const batchSize = 128
	for names := range slices.Chunk(removed, batchSize) {
		args := make([]any, 0, len(names)+2)
		args = append(args, binding, rootID)
		for _, name := range names {
			args = append(args, name)
		}
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(names)), ",")
		if _, err := tx.ExecContext(ctx, `DELETE FROM sync_local_cache WHERE binding=? AND root_id=? AND path IN (`+placeholders+`)`, args...); err != nil {
			return err
		}
	}
	for names := range slices.Chunk(changed, batchSize) {
		args := make([]any, 0, len(names)*7)
		for _, name := range names {
			f := current[name]
			args = append(args, binding, rootID, name, f.Size, f.Mtime, f.Hash, f.Stamp)
		}
		placeholders := strings.TrimSuffix(strings.Repeat("(?,?,?,?,?,?,?),", len(names)), ",")
		if _, err := tx.ExecContext(ctx, `INSERT INTO sync_local_cache VALUES `+placeholders+`
ON CONFLICT(binding,path) DO UPDATE SET root_id=excluded.root_id,size=excluded.size,mtime=excluded.mtime,hash=excluded.hash,stamp=excluded.stamp`, args...); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO sync_local_state(binding,root_id,epoch,ready,verify) VALUES (?,?,?,1,0)
ON CONFLICT(binding) DO UPDATE SET root_id=excluded.root_id,ready=1,verify=0 WHERE epoch=excluded.epoch`, binding, rootID, epoch)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (f fileState) observation() projectindex.File {
	return projectindex.File{Size: f.Size, MtimeNS: f.Mtime, SHA256: f.Hash, Stamp: f.Stamp}
}

func (e *Engine) scanLocal(ctx context.Context, rootID string, root *os.Root, kind string, prior map[string]fileState,
	touches map[string]bool, stage func(string)) (map[string]fileState, map[string]bool, error) {
	filter := selectedFile
	if kind == ProjectKindPlatformHelp {
		filter = IsPlatformHelpFile
	}
	known, err := projectindex.Snapshot(ctx, e.db.db, rootID, filter)
	if err != nil {
		return nil, nil, err
	}
	for name, file := range prior {
		if file.Stamp != "" {
			known[name] = file.observation()
		}
	}
	for name := range touches {
		delete(known, name)
	}
	if len(known) > 0 {
		stage("Сверка локального индекса…")
	} else {
		stage("Индексация файлов…")
	}
	return scanFolderForKind(ctx, root, known, kind)
}

func compareTouched(local, acknowledged map[string]fileState, touched map[string]bool) []batchChange {
	var updates []batchChange
	for name := range touched {
		if f, ok := local[name]; ok {
			updates = appendUpdate(updates, name, f, acknowledged)
		}
	}
	sortChanges(updates)
	return updates
}
