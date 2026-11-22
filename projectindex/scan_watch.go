package projectindex

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type scanWatch struct {
	register func(string) error
	drain    func() error
	close    func()
}

func (w *scanWatch) addDirectory(prefix string) error {
	if w.register != nil {
		return w.register(strings.TrimSuffix(prefix, "/"))
	}
	return nil
}

func (w *scanWatch) check() error {
	if w.drain != nil {
		return w.drain()
	}
	return nil
}

func scanExclusions(folder, dbPath string) func(string) bool {
	dbName, err := filepath.Rel(folder, dbPath)
	if err != nil || !filepath.IsLocal(dbName) {
		dbName = ""
	}
	var dbFiles []string
	if dbName != "" {
		dbName = filepath.ToSlash(dbName)
		dbFiles = []string{dbName, dbName + "-wal", dbName + "-shm", dbName + "-journal"}
	}
	return func(name string) bool {
		top, _, _ := strings.Cut(name, "/")
		if strings.EqualFold(top, ".deleted") || strings.EqualFold(top, ".git") || strings.EqualFold(top, "bsl-sync-data") {
			return true
		}
		for _, file := range dbFiles {
			if strings.EqualFold(name, file) {
				return true
			}
		}
		const tempPrefix = ".bslunpack-tmp-"
		for part := range strings.SplitSeq(name, "/") {
			if len(part) >= len(tempPrefix) && strings.EqualFold(part[:len(tempPrefix)], tempPrefix) {
				return true
			}
		}
		return false
	}
}

func changedDuringScan(root *os.Root, name string, modified bool, exclude func(string) bool) error {
	if exclude(name) {
		return nil
	}
	if modified {
		// In particular, Windows can send a directory timestamp update when
		// a handle to a recently created directory closes.
		if info, err := root.Lstat(name); err == nil && info.IsDir() && !isLink(info) {
			return nil
		}
	}
	return fmt.Errorf("%w: %s", errProjectChanged, name)
}
