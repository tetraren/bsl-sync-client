package syncclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"bsl-sync-client/projectindex"
)

func TestSharedIndexValidatesObservedVersion(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	file := filepath.Join(dir, "module.bsl")
	if err := os.WriteFile(file, []byte("first"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "picture.png"), []byte("img"), 0600); err != nil {
		t.Fatal(err)
	}
	dbname := filepath.Join(t.TempDir(), "sync.db")
	db, err := projectindex.Open(dbname)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := projectindex.Reindex(ctx, db, dir, dbname); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	id, err := projectindex.FolderID(root)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := projectindex.Snapshot(ctx, db, id, selectedFile)
	if err != nil || len(snapshot) != 1 {
		t.Fatalf("Hub projection: %v %v", snapshot, err)
	}
	known := snapshot["module.bsl"]
	if known.Stamp == "" {
		t.Skip("файловая система не поддерживает идентификатор версии файла")
	}
	if !known.Matches(root, "module.bsl") {
		t.Fatal("свежий хеш не принят")
	}
	// A unique synthetic hash makes an accidental payload reread observable.
	marker := sha256.Sum256([]byte("sentinel"))
	known.SHA256 = hex.EncodeToString(marker[:])
	snapshot["module.bsl"] = known
	files, _, err := scanFolderUsing(ctx, root, snapshot)
	if err != nil || files["module.bsl"].Hash != known.SHA256 {
		t.Fatal("хеш не переиспользован", err)
	}
	before, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(file, []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Chtimes(file, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	files, _, err = scanFolderUsing(ctx, root, snapshot)
	sum := sha256.Sum256([]byte("other"))
	if err != nil || files["module.bsl"].Hash != hex.EncodeToString(sum[:]) {
		t.Fatal("правка с сохранением mtime пропущена", err)
	}
}
