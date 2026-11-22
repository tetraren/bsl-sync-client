package projectindex

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRecursiveScanWatchIgnoresServiceFilesAndDetectsNestedRename(t *testing.T) {
	dir := t.TempDir()
	for _, path := range []string{"src/Modules/Nested", ".deleted/operation", "src/.bslunpack-tmp-decode/private"} {
		if err := os.MkdirAll(filepath.Join(dir, path), 0700); err != nil {
			t.Fatal(err)
		}
	}
	from := filepath.Join(dir, "src/Modules/Nested/old.bsl")
	if err := os.WriteFile(from, []byte("before"), 0600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	id, err := FolderID(root)
	if err != nil {
		t.Fatal(err)
	}
	deadline, done := context.WithTimeout(t.Context(), 5*time.Second)
	defer done()
	ctx, cancel := context.WithCancelCause(deadline)
	defer cancel(nil)
	dbPath := filepath.Join(dir, "custom.db")
	watch, err := newScanWatch(ctx, cancel, root, dir, id, scanExclusions(dir, dbPath))
	if err != nil {
		t.Fatal(err)
	}
	defer watch.close()
	for _, path := range []string{".deleted/operation/copy.bsl", "src/.bslunpack-tmp-decode/private/module.bsl", "custom.db-wal"} {
		if err := os.WriteFile(filepath.Join(dir, path), []byte("ignored"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := watch.check(); err != nil {
		t.Fatalf("service change invalidated the scan: %v", err)
	}
	if err := os.Rename(from, filepath.Join(filepath.Dir(from), "new.bsl")); err != nil {
		t.Fatal(err)
	}
	<-ctx.Done()
	if err := context.Cause(ctx); !errors.Is(err, errProjectChanged) || !strings.Contains(err.Error(), "src/Modules/Nested/") {
		t.Fatalf("nested rename was not detected: %v", err)
	}
}
