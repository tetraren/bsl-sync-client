package projectindex

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/fsnotify/fsnotify"
)

type File struct {
	Size    int64
	MtimeNS int64
	SHA256  string
	Stamp   string
}

type Stats struct {
	Files   int   `json:"files"`
	Bytes   int64 `json:"bytes_read"`
	Updated int   `json:"updated"`
	Removed int   `json:"removed"`
}

func reserved(name, folder, dbPath string) bool {
	top, _, _ := strings.Cut(name, "/")
	if strings.EqualFold(top, ".deleted") || strings.EqualFold(top, ".git") || strings.EqualFold(top, "bsl-sync-data") {
		return true
	}
	abs := filepath.Join(folder, filepath.FromSlash(name))
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if strings.EqualFold(abs, dbPath+suffix) {
			return true
		}
	}
	return strings.HasPrefix(strings.ToLower(path.Base(name)), ".bslunpack-tmp-")
}

func readFile(ctx context.Context, root *os.Root, name string, before fs.FileInfo, buffer []byte) (File, error) {
	f, err := root.Open(name)
	if err != nil {
		return File{}, err
	}
	defer f.Close()
	same := func(i fs.FileInfo) bool {
		return !isLink(i) && i.Mode().IsRegular() && os.SameFile(before, i) && before.Size() == i.Size() && before.ModTime().Equal(i.ModTime())
	}
	opened, err := f.Stat()
	if err != nil {
		return File{}, err
	}
	if !same(opened) {
		return File{}, fmt.Errorf("файл изменился: %s", name)
	}
	stamp := fileStamp(f)
	digest := sha256.New()
	var size int64
	for {
		if err := ctx.Err(); err != nil {
			return File{}, err
		}
		n, err := f.Read(buffer)
		size += int64(n)
		if size > before.Size() {
			return File{}, fmt.Errorf("файл вырос: %s", name)
		}
		digest.Write(buffer[:n])
		if err == io.EOF {
			break
		}
		if err != nil {
			return File{}, err
		}
	}
	after, err := root.Lstat(name)
	if err != nil {
		return File{}, err
	}
	if !same(after) || size != before.Size() || fileStamp(f) != stamp {
		return File{}, fmt.Errorf("файл изменился: %s", name)
	}
	return File{size, after.ModTime().UnixNano(), hex.EncodeToString(digest.Sum(nil)), stamp}, nil
}

// Observe hashes one regular file. Callers must supply a normalized project-relative path.
func Observe(ctx context.Context, root *os.Root, name string, buffer []byte) (File, error) {
	if len(buffer) == 0 {
		return File{}, errors.New("отсутствует буфер чтения")
	}
	info, err := root.Lstat(name)
	if err != nil {
		return File{}, err
	}
	if isLink(info) || !info.Mode().IsRegular() {
		return File{}, fmt.Errorf("ожидался обычный файл: %s", name)
	}
	return readFile(ctx, root, name, info, buffer)
}

// Reindex publishes only a complete scan. The generation check also fences an
// older invocation that was interrupted while another process restarted the scan.
func Reindex(ctx context.Context, db *sql.DB, folder, dbPath string) (Stats, error) {
	release, err := Guard(ctx, db, true)
	if err != nil {
		return Stats{}, err
	}
	defer release()
	return ReindexLocked(ctx, db, folder, dbPath)
}

// ReindexLocked runs inside an existing exclusive Guard.
func ReindexLocked(ctx context.Context, db *sql.DB, folder, dbPath string) (Stats, error) {
	for attempt := 1; ; attempt++ {
		stats, err := reindexOnce(ctx, db, folder, dbPath)
		if !errors.Is(err, errProjectChanged) || attempt >= 3 {
			return stats, err
		}
	}
}

var errProjectChanged = errors.New("проект изменился во время пересчёта")

func reindexOnce(ctx context.Context, db *sql.DB, folder, dbPath string) (Stats, error) {
	var stats Stats
	folder, err := filepath.Abs(folder)
	if err != nil {
		return stats, err
	}
	dir, err := os.Lstat(folder)
	if err != nil {
		return stats, err
	}
	if !dir.IsDir() || isLink(dir) {
		return stats, errors.New("нужен обычный каталог проекта")
	}
	root, err := os.OpenRoot(folder)
	if err != nil {
		return stats, err
	}
	defer root.Close()
	id, err := FolderID(root)
	if err != nil {
		return stats, err
	}
	dbPath, err = filepath.Abs(dbPath)
	if err != nil {
		return stats, err
	}
	var generation int64
	err = db.QueryRowContext(ctx, `INSERT INTO local_project(root_id,generation,complete) VALUES(?,1,0)
        ON CONFLICT(root_id) DO UPDATE SET generation=generation+1,complete=0 RETURNING generation`, id).Scan(&generation)
	if err != nil {
		return stats, err
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return stats, err
	}
	defer watcher.Close()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case event, ok := <-watcher.Events:
				if !ok {
					return
				}
				name, err := filepath.Rel(folder, event.Name)
				if err != nil || !reserved(filepath.ToSlash(name), folder, dbPath) {
					cancel(fmt.Errorf("%w: %s", errProjectChanged, event.Name))
					return
				}
			case err, ok := <-watcher.Errors:
				if ok {
					cancel(fmt.Errorf("потеря наблюдения за проектом: %w", err))
				}
				return
			}
		}
	}()
	conn, err := db.Conn(ctx)
	if err != nil {
		return stats, err
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, "CREATE TEMP TABLE IF NOT EXISTS scan_files(path TEXT PRIMARY KEY,size INTEGER,mtime_ns INTEGER,sha256 TEXT,stamp TEXT) WITHOUT ROWID"); err != nil {
		return stats, err
	}
	if _, err = conn.ExecContext(ctx, "DELETE FROM temp.scan_files"); err != nil {
		return stats, err
	}
	defer conn.ExecContext(context.Background(), "DROP TABLE IF EXISTS temp.scan_files")
	stmt, err := conn.PrepareContext(ctx, "INSERT INTO temp.scan_files VALUES (?,?,?,?,?)")
	if err != nil {
		return stats, err
	}
	defer stmt.Close()
	buffer := make([]byte, 256*1024)
	folded := map[string]string{}
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if name == "." {
			return watcher.AddWith(folder, fsnotify.WithBufferSize(64<<10))
		}
		if reserved(name, folder, dbPath) {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		key := strings.ToUpper(name)
		if other, ok := folded[key]; ok {
			return fmt.Errorf("совпадение имён %s и %s", name, other)
		}
		folded[key] = name
		info, err := root.Lstat(name)
		if err != nil {
			return err
		}
		if isLink(info) {
			return fmt.Errorf("ссылка в проекте: %s", name)
		}
		if info.IsDir() {
			return watcher.AddWith(filepath.Join(folder, filepath.FromSlash(name)), fsnotify.WithBufferSize(64<<10))
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("неподдерживаемый тип файла: %s", name)
		}
		file, err := readFile(ctx, root, name, info, buffer)
		if err != nil {
			return err
		}
		if _, err = stmt.ExecContext(ctx, name, file.Size, file.MtimeNS, file.SHA256, file.Stamp); err != nil {
			return err
		}
		stats.Files++
		stats.Bytes += file.Size
		return nil
	})
	if cause := context.Cause(ctx); cause != nil {
		return stats, cause
	}
	if err != nil {
		return stats, err
	}
	current, err := os.Lstat(folder)
	if err != nil {
		return stats, err
	}
	if isLink(current) || !os.SameFile(dir, current) {
		return stats, errors.New("каталог проекта был заменён")
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return stats, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, "UPDATE local_project SET complete=1 WHERE root_id=? AND generation=?", id, generation)
	if err != nil {
		return stats, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return stats, errors.New("во время сверки началась другая операция проекта")
	}
	res, err = tx.ExecContext(ctx, `INSERT INTO fs_observations(root_id,path,size,mtime_ns,sha256,stamp)
        SELECT ?,path,size,mtime_ns,sha256,stamp FROM temp.scan_files WHERE true
        ON CONFLICT(root_id,path) DO UPDATE SET size=excluded.size,mtime_ns=excluded.mtime_ns,sha256=excluded.sha256,stamp=excluded.stamp
        WHERE fs_observations.size<>excluded.size OR fs_observations.mtime_ns<>excluded.mtime_ns OR fs_observations.sha256<>excluded.sha256 OR fs_observations.stamp<>excluded.stamp`, id)
	if err != nil {
		return stats, err
	}
	updated, err := res.RowsAffected()
	if err != nil {
		return stats, err
	}
	res, err = tx.ExecContext(ctx, "DELETE FROM fs_observations WHERE root_id=? AND path NOT IN (SELECT path FROM temp.scan_files)", id)
	if err != nil {
		return stats, err
	}
	removed, err := res.RowsAffected()
	if err != nil {
		return stats, err
	}
	if err = tx.Commit(); err != nil {
		return stats, err
	}
	stats.Updated, stats.Removed = int(updated), int(removed)
	return stats, nil
}
