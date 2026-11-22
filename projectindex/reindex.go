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
	"path/filepath"
	"strings"
	"time"
)

type File struct {
	Size    int64
	MtimeNS int64
	SHA256  string
	Stamp   string
}

type Stats struct {
	Files     int   `json:"files"`
	Bytes     int64 `json:"bytes_read"`
	Updated   int   `json:"updated"`
	Removed   int   `json:"removed"`
	Workers   int   `json:"workers"`
	Attempts  int   `json:"attempts"`
	ScanMS    int64 `json:"scan_ms"`
	PublishMS int64 `json:"publish_ms"`
}

var ErrFileChanged = errors.New("файл изменился во время чтения")

func readFile(ctx context.Context, root *os.Root, name string, before fs.FileInfo, buffer []byte) (File, error) {
	return ReadObserved(ctx, root, name, before, buffer, nil)
}

// ReadObserved hashes a version checked before and after the read. A writer can
// consume the same bytes, for example to compress a file for upload.
func ReadObserved(ctx context.Context, root *os.Root, name string, before fs.FileInfo, buffer []byte, destination io.Writer) (File, error) {
	if !before.Mode().IsRegular() || isLink(before) || len(buffer) == 0 {
		return File{}, errors.New("ожидался обычный файл и непустой буфер чтения")
	}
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
		return File{}, ErrFileChanged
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
			return File{}, ErrFileChanged
		}
		digest.Write(buffer[:n])
		if destination != nil && n > 0 {
			written, writeErr := destination.Write(buffer[:n])
			if writeErr != nil {
				return File{}, writeErr
			}
			if written != n {
				return File{}, io.ErrShortWrite
			}
		}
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
		return File{}, ErrFileChanged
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
	return ReindexWithWorkers(ctx, db, folder, dbPath, 1)
}

// ReindexWithWorkers bounds concurrent reads. A single writer publishes the index.
func ReindexWithWorkers(ctx context.Context, db *sql.DB, folder, dbPath string, workers int) (Stats, error) {
	if workers < 1 {
		return Stats{}, errors.New("требуется хотя бы один обработчик индекса")
	}
	release, err := Guard(ctx, db, true)
	if err != nil {
		return Stats{}, err
	}
	defer release()
	return reindexLocked(ctx, db, folder, dbPath, workers)
}

// ReindexLocked runs inside an existing exclusive Guard.
func ReindexLocked(ctx context.Context, db *sql.DB, folder, dbPath string) (Stats, error) {
	return reindexLocked(ctx, db, folder, dbPath, 1)
}

func reindexLocked(ctx context.Context, db *sql.DB, folder, dbPath string, workers int) (Stats, error) {
	var scanMS, publishMS int64
	for attempt := 1; ; attempt++ {
		stats, err := reindexOnce(ctx, db, folder, dbPath, workers)
		scanMS += stats.ScanMS
		publishMS += stats.PublishMS
		stats.Attempts, stats.ScanMS, stats.PublishMS = attempt, scanMS, publishMS
		if !errors.Is(err, errProjectChanged) || attempt >= 3 {
			return stats, err
		}
	}
}

var errProjectChanged = errors.New("проект изменился во время пересчёта")

func reindexOnce(ctx context.Context, db *sql.DB, folder, dbPath string, workers int) (stats Stats, err error) {
	stats.Workers = workers
	folder, err = filepath.Abs(folder)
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

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	exclude := scanExclusions(folder, dbPath)
	watch, err := newScanWatch(ctx, cancel, root, folder, id, exclude)
	if err != nil {
		return stats, err
	}
	defer func() {
		watch.close()
		if cause := context.Cause(ctx); err != nil && cause != nil && !errors.Is(err, cause) {
			err = errors.Join(cause, err)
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
	scanStart := time.Now()
	const batchSize = 128
	const columns = 5
	var args = make([]any, 0, batchSize*columns)
	flush := func() error {
		if len(args) == 0 {
			return nil
		}
		values := strings.TrimSuffix(strings.Repeat("(?,?,?,?,?),", len(args)/columns), ",")
		_, err := conn.ExecContext(ctx, "INSERT INTO temp.scan_files VALUES "+values, args...)
		args = args[:0]
		return err
	}
	err = scanFiles(ctx, root, watch, exclude, workers, func(name string, f File) error {
		args = append(args, name, f.Size, f.MtimeNS, f.SHA256, f.Stamp)
		stats.Files++
		stats.Bytes += f.Size
		if len(args) == cap(args) {
			return flush()
		}
		return nil
	})
	if err == nil {
		err = flush()
	}
	stats.ScanMS = time.Since(scanStart).Milliseconds()
	if cause := context.Cause(ctx); cause != nil {
		return stats, cause
	}
	if err != nil {
		return stats, err
	}
	publishStart := time.Now()
	defer func() { stats.PublishMS = time.Since(publishStart).Milliseconds() }()
	if err = confirmScanRoot(folder, id); err != nil {
		return stats, err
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
	if err = watch.check(); err != nil {
		return stats, err
	}
	if err = tx.Commit(); err != nil {
		return stats, err
	}
	if err = watch.check(); err != nil {
		// A notification delivered during commit must also invalidate the generation.
		_, invalidateErr := conn.ExecContext(context.WithoutCancel(ctx),
			"UPDATE local_project SET complete=0 WHERE root_id=? AND generation=?", id, generation)
		return stats, errors.Join(err, invalidateErr)
	}
	stats.Updated, stats.Removed = int(updated), int(removed)
	return stats, nil
}

// Windows subtree notifications describe children. Check the directory at the
// configured path against the identity captured from the original root handle.
func confirmScanRoot(folder, id string) error {
	info, err := os.Lstat(folder)
	if err != nil {
		return err
	}
	if !info.IsDir() || isLink(info) {
		return fmt.Errorf("%w: каталог проекта был заменён", errProjectChanged)
	}
	root, err := os.OpenRoot(folder)
	if err != nil {
		return err
	}
	defer root.Close()
	current, err := FolderID(root)
	if err != nil {
		return err
	}
	if current != id {
		return fmt.Errorf("%w: каталог проекта был заменён", errProjectChanged)
	}
	return nil
}
