package syncclient

import (
	"context"
	"os"
	"strings"

	"bsl-sync-client/projectindex"
)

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

func (d *Database) rememberFiles(ctx context.Context, binding, rootID string, before, current map[string]fileState, full bool) error {
	var changed, removed []string
	for name, file := range current {
		if file != before[name] {
			if file.Stamp != "" {
				changed = append(changed, name)
			} else if before[name].Stamp != "" {
				removed = append(removed, name)
			}
		}
	}
	if full {
		for name := range before {
			if _, found := current[name]; !found {
				removed = append(removed, name)
			}
		}
	}
	if len(changed)+len(removed) == 0 {
		return nil
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, name := range removed {
		if _, err := tx.ExecContext(ctx, `DELETE FROM sync_local_cache WHERE binding=? AND root_id=? AND path=?`, binding, rootID, name); err != nil {
			return err
		}
	}
	const batchSize = 128
	for start := 0; start < len(changed); start += batchSize {
		names := changed[start:min(start+batchSize, len(changed))]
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
	return tx.Commit()
}

func (f fileState) observation() projectindex.File {
	return projectindex.File{Size: f.Size, MtimeNS: f.Mtime, SHA256: f.Hash, Stamp: f.Stamp}
}

func (e *Engine) scanLocal(ctx context.Context, binding, rootID string, root *os.Root, prior map[string]fileState,
	touches map[string]bool, stage func(string)) (map[string]fileState, map[string]bool, error) {
	if prior == nil {
		var err error
		prior, err = e.db.localIndex(ctx, binding, rootID)
		if err != nil {
			return nil, nil, err
		}
	}
	known, err := projectindex.Snapshot(ctx, e.db.db, rootID, selectedFile)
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
	files, dirs, err := scanFolderUsing(ctx, root, known)
	if err != nil {
		return nil, nil, err
	}
	if err := e.db.rememberFiles(ctx, binding, rootID, prior, files, true); err != nil {
		return nil, nil, err
	}
	return files, dirs, nil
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
