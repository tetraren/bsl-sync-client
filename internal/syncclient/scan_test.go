package syncclient

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestScanOnlyPublishesSupportedFilesAndRejectsPartialResults(t *testing.T) {
	dir := t.TempDir()
	for name, data := range map[string]string{
		"Module.bsl":        "Процедура Проба()\nКонецПроцедуры\n",
		"Configuration.xml": "<Configuration/>",
		"FullBackup.DT":     "1C dump fixture", "credentials.xml": "<secret/>",
		"FullBackup.DT.xml": "double extension fixture",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	files, _, err := scanFolder(ctx, root)
	if err != nil || len(files) != 2 || files["Module.bsl"].Hash == "" || files["Configuration.xml"].Hash == "" {
		t.Fatalf("unexpected manifest: %+v, %v", files, err)
	}
	oversized := filepath.Join(dir, "RegularModule.bsl")
	f, err := os.Create(oversized)
	if err != nil {
		t.Fatal(err)
	}
	limit := fileLimit(oversized)
	if err := f.Truncate(limit); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	files, _, err = scanFolder(ctx, root)
	if err != nil || files["RegularModule.bsl"].Size != limit {
		t.Fatalf("file at the BSL limit was not accepted: %v", err)
	}
	if err := os.Truncate(oversized, limit+1); err != nil {
		t.Fatal(err)
	}
	if _, _, err := scanFolder(ctx, root); err == nil || !strings.Contains(err.Error(), "RegularModule.bsl") {
		t.Fatalf("partial scan was accepted: %v", err)
	}
}
