package projectindex

import (
	"context"
	"database/sql"
	"io/fs"
	"os"
)

// Recorded captures the current metadata of a handle whose content was just installed.
func Recorded(f *os.File, hash string) (File, error) {
	info, err := f.Stat()
	if err != nil {
		return File{}, err
	}
	return File{info.Size(), info.ModTime().UnixNano(), hash, fileStamp(f)}, nil
}

func IsLink(info fs.FileInfo) bool { return isLink(info) }

// Snapshot reads only observations from a complete generation in one SQLite snapshot.
func Snapshot(ctx context.Context, db *sql.DB, rootID string, accept func(string) bool) (map[string]File, error) {
	rows, err := db.QueryContext(ctx, `SELECT path,size,mtime_ns,sha256,stamp FROM fs_observations
        JOIN local_project USING(root_id) WHERE root_id=? AND complete=1`, rootID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string]File)
	for rows.Next() {
		var p string
		var f File
		if err := rows.Scan(&p, &f.Size, &f.MtimeNS, &f.SHA256, &f.Stamp); err != nil {
			return nil, err
		}
		if accept(p) {
			result[p] = f
		}
	}
	return result, rows.Err()
}

// Matches checks the file identity and OS change time without reading its payload.
func (f File) Matches(root *os.Root, name string) bool {
	if f.Stamp == "" {
		return false
	}
	before, err := root.Lstat(name)
	return err == nil && f.MatchesInfo(root, name, before)
}

// MatchesInfo reuses metadata already obtained from a directory listing.
func (f File) MatchesInfo(root *os.Root, name string, before fs.FileInfo) bool {
	if f.Stamp == "" || !before.Mode().IsRegular() || isLink(before) || f.Size != before.Size() || f.MtimeNS != before.ModTime().UnixNano() {
		return false
	}
	handle, err := root.Open(name)
	if err != nil {
		return false
	}
	defer handle.Close()
	return fileStamp(handle) == f.Stamp
}
