package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"bsl-sync-client/projectindex"
)

func TestEDTTargetRejectsHashBeforeImport(t *testing.T) {
	op := &conversion{folder: filepath.Join(t.TempDir(), "project#edt")}
	if _, err := (&application{}).validateEDTTarget(op); err == nil || !strings.Contains(err.Error(), "#") {
		t.Fatalf("expected a path validation error for #: %v", err)
	}
}

func TestEDTTempRejectsHash(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tmp#edt")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveEDTTempDir(path); err == nil || !strings.Contains(err.Error(), "#") {
		t.Fatalf("expected a temporary path validation error for #: %v", err)
	}
}

func TestPublishEDTMovesProjectWithoutReplacingDestination(t *testing.T) {
	dir := t.TempDir()
	source, target := filepath.Join(dir, "source"), filepath.Join(dir, "target")
	for _, path := range []string{source, target} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(target, "keep"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := publishEDT(t.Context(), source, target, func(string) {}); err == nil {
		t.Fatal("published over an existing directory")
	}
	folderID := func(path string) string {
		t.Helper()
		root, err := os.OpenRoot(path)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		id, err := projectindex.FolderID(root)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	original := folderID(source)
	if body, err := os.ReadFile(filepath.Join(target, "keep")); err != nil || string(body) != "keep" {
		t.Fatalf("destination changed: %q, %v", body, err)
	}
	result := filepath.Join(dir, "result")
	if err := publishEDT(t.Context(), source, result, func(stage string) { t.Fatalf("unexpected stage %s", stage) }); err != nil {
		t.Fatal(err)
	}
	if moved := folderID(result); moved != original {
		t.Fatalf("the directory identity changed from %s to %s", original, moved)
	}
	if _, err := os.Stat(source); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("source still exists after publication: %v", err)
	}
}

// Use a fresh lab and target to retain the project, SQLite and timing for comparison.
func TestImportWithInstalledEDT(t *testing.T) {
	edt := os.Getenv("BSL_TEST_EDT_CLI")
	if edt == "" {
		t.Skip("BSL_TEST_EDT_CLI is unset")
	}
	cli := os.Getenv("BSL_TEST_UNPACK_CLI")
	lab := os.Getenv("BSL_TEST_EDT_LAB")
	target := os.Getenv("BSL_TEST_EDT_PROJECT")
	container := os.Getenv("BSL_TEST_CONTAINER")
	for _, path := range []string{edt, cli, lab, target, container} {
		if !filepath.IsAbs(path) {
			t.Fatalf("expected absolute test path, got %q", path)
		}
	}
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected fresh project path %s: %v", target, err)
	}
	op := &conversion{
		kind: "edt", edtCLI: edt, edtBase: os.Getenv("BSL_TEST_EDT_BASE"),
		edtTemp: lab, folder: target, container: container, cache: true,
	}
	if _, err := (&application{}).validateEDTTarget(op); err != nil {
		t.Fatal(err)
	}
	if op.folder != target {
		t.Fatalf("validation replaced the selected project path %q with %q", target, op.folder)
	}
	if _, err := resolveEDTTempDir(lab); err != nil {
		t.Fatal(err)
	}
	timing := newEDTTiming(op, func(stage string) { t.Log(stage) })
	err := op.runEDT(t.Context(), cli, filepath.Join(lab, "sync.db"), timing)
	if reportErr := timing.finish(lab, err); reportErr != nil {
		t.Error(reportErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	if timing.BeforeEDTMS == nil || timing.Index == nil || timing.Index.Files == 0 || !isEDTProject(target) {
		t.Fatalf("incomplete import or benchmark report: %+v", timing)
	}
}

func TestEDTTimingRecordsCancelledStage(t *testing.T) {
	timing := newEDTTiming(&conversion{}, nil)
	timing.next("xml_prepare")
	timing.next("edt")
	if err := timing.finish(t.TempDir(), context.Canceled); err != nil {
		t.Fatal(err)
	}
	if timing.Status != "cancelled" || timing.FailedStage != "edt" || timing.BeforeEDTMS == nil {
		t.Fatalf("unexpected report: %+v", timing)
	}
}
