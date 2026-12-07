package syncclient

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestPlatformHelpFilesInDirAndScanFilter(t *testing.T) {
	dir := t.TempDir()
	if _, err := PlatformHelpFilesInDir(dir); err == nil {
		t.Fatal("expected error when shcntx_ru.hbk is missing")
	}

	// Simulate a 1C platform bin directory with executables, XMLs, subdirs, and HBK help files.
	want := []string{"shcntx_root.hbk", "shcntx_ru.hbk", "shlang_ru.hbk", "shquery_ru.hbk"}
	for _, name := range want {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("data-"+name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, noise := range []string{"1cv8.exe", "core83.dll", "conf.xml", "other.hbk"} {
		if err := os.WriteFile(filepath.Join(dir, noise), []byte("noise"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	nested := filepath.Join(dir, "sub")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, "shcntx_ru.hbk"), []byte("nested"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, "Module.bsl"), []byte("Процедура Т() КонецПроцедуры"), 0o644); err != nil {
		t.Fatal(err)
	}

	found, err := PlatformHelpFilesInDir(dir)
	if err != nil {
		t.Fatalf("PlatformHelpFilesInDir failed: %v", err)
	}
	if !slices.Equal(found, want) {
		t.Fatalf("expected %v, got %v", want, found)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	files, _, err := scanFolderForKind(t.Context(), root, nil, ProjectKindPlatformHelp)
	if err != nil {
		t.Fatalf("scanFolderForKind failed: %v", err)
	}
	var scanned []string
	for name := range files {
		scanned = append(scanned, name)
	}
	slices.Sort(scanned)
	if !slices.Equal(scanned, want) {
		t.Fatalf("expected only platform help files %v, got %v", want, scanned)
	}
}

func TestSuggestPlatformHelpName(t *testing.T) {
	got := SuggestPlatformHelpName(`C:\Program Files\1cv8\8.3.27.1786\bin`)
	if got != "platform-help-8-3-27-1786" {
		t.Fatalf("unexpected suggested name: %q", got)
	}
	if fallback := SuggestPlatformHelpName(`C:\Temp\bin`); fallback != "platform-help-temp" {
		t.Fatalf("unexpected fallback name: %q", fallback)
	}
}
