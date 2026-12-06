package main

import (
	"fmt"
	"testing"

	"bsl-sync-client/internal/patchdiff"
)

func TestFormatPatchFilesEvents(t *testing.T) {
	var small []patchdiff.FileChange
	for i := 1; i <= 3; i++ {
		small = append(small, patchdiff.FileChange{Path: fmt.Sprintf("CommonModules/M%d/Ext/Module.bsl", i)})
	}
	gotSmall := formatPatchFilesEvents("demo", small)
	if len(gotSmall) != 4 || gotSmall[0] != "[demo] Файлы патча (3):" {
		t.Fatalf("small: got %v", gotSmall)
	}

	var large []patchdiff.FileChange
	for i := 1; i <= 13; i++ {
		large = append(large, patchdiff.FileChange{Path: fmt.Sprintf("Documents/D%02d/Ext/ObjectModule.bsl", i)})
	}
	gotLarge := formatPatchFilesEvents("demo", large)
	if len(gotLarge) != 12 {
		t.Fatalf("large: expected 12 lines (header + 10 files + tail), got %d: %v", len(gotLarge), gotLarge)
	}
	if gotLarge[11] != "  …и ещё 3 файла" {
		t.Fatalf("unexpected tail: %q", gotLarge[11])
	}
}

func TestRepoTableModelSetRows(t *testing.T) {
	m := &repoTableModel{}
	resets, changedFrom, changedTo := 0, -1, -1
	m.RowsReset().Attach(func() { resets++ })
	m.RowsChanged().Attach(func(from, to int) { changedFrom, changedTo = from, to })

	initial := []repoRow{
		{ProjectName: "a", Status: "ожидание запуска"},
		{ProjectName: "b", Status: "ожидание проверки"},
		{ProjectName: "c", Status: "ожидание проверки"},
	}
	if !m.setRows(initial) {
		t.Fatalf("expected structural reset on initial populate")
	}
	if resets != 1 || changedFrom != 0 || changedTo != 2 {
		t.Fatalf("initial: resets=%d changed=(%d,%d)", resets, changedFrom, changedTo)
	}

	// Same count & order, only row 1 status changed -> RowsChanged(1,1), no RowsReset.
	resets, changedFrom, changedTo = 0, -1, -1
	updated := []repoRow{
		{ProjectName: "a", Status: "ожидание запуска"},
		{ProjectName: "b", Status: "готов"},
		{ProjectName: "c", Status: "ожидание проверки"},
	}
	if m.setRows(updated) {
		t.Fatalf("expected false (in-place update) when row structure unchanged")
	}
	if resets != 0 || changedFrom != 1 || changedTo != 1 {
		t.Fatalf("in-place update: resets=%d changed=(%d,%d), want resets=0 changed=(1,1)", resets, changedFrom, changedTo)
	}

	// Identical rows -> no events.
	resets, changedFrom, changedTo = 0, -1, -1
	if m.setRows(updated) {
		t.Fatalf("expected false for identical rows")
	}
	if resets != 0 || changedFrom != -1 {
		t.Fatalf("identical rows should emit nothing: resets=%d changed=(%d,%d)", resets, changedFrom, changedTo)
	}
}
