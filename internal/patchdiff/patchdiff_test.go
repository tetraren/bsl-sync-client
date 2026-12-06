package patchdiff

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestStoreLifecycleAndUndo(t *testing.T) {
	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), "diff.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	repoID := "repo-1"
	// 1. Record import baseline
	baseFiles := map[string]string{
		"Configuration.xml":                                    "h0",
		"Documents/Поступление/Ext/ObjectModule.bsl":           "h1",
		"Documents/Поступление/Forms/ФормаДокумента/Ext/Form/Module.bsl": "h2",
		"CommonModules/Общий/Ext/Module.bsl":                   "h3",
	}
	if _, err := store.RecordBaseline(ctx, repoID, "uuid-1", ".cf", KindImport, baseFiles); err != nil {
		t.Fatal(err)
	}

	// Simulate edits on disk
	disk := map[string]string{
		"Configuration.xml":                                    "h0",
		"Documents/Поступление/Ext/ObjectModule.bsl":           "h1-new",
		"Documents/Поступление/Forms/ФормаДокумента/Ext/Form/Module.bsl": "h2-new",
		"CommonModules/Общий/Ext/Module.bsl":                   "h3-new",
	}

	base, ok, err := store.EffectiveBaseline(ctx, repoID)
	if err != nil || !ok {
		t.Fatalf("EffectiveBaseline: ok=%v err=%v", ok, err)
	}
	changes, deleted, objCount := ComputeDiff(base, disk)
	if len(changes) != 3 || len(deleted) != 0 || objCount != 2 {
		t.Fatalf("initial diff: changes=%d deleted=%d objs=%d", len(changes), len(deleted), objCount)
	}

	// 2. Create pending patch for Document only
	patchID, err := store.CreatePendingPatch(ctx, repoID, `C:\tmp\p1.cf`, `C:\tmp\p1.merge.xml`, Platform8327, map[string]string{
		"Documents/Поступление/Ext/ObjectModule.bsl":                     "h1-new",
		"Documents/Поступление/Forms/ФормаДокумента/Ext/Form/Module.bsl": "h2-new",
	})
	if err != nil {
		t.Fatal(err)
	}
	pending, err := store.PendingPatch(ctx, repoID)
	if err != nil || pending == nil || pending.ID != patchID || pending.FileCount != 2 {
		t.Fatalf("unexpected pending: %+v err=%v", pending, err)
	}

	// Simulate agent editing ObjectModule AGAIN while patch is pending!
	disk["Documents/Поступление/Ext/ObjectModule.bsl"] = "h1-newer"

	// 3. Confirm patch -> baseline shifts to patch hashes (h1-new, h2-new)
	if err := store.ConfirmPatch(ctx, patchID); err != nil {
		t.Fatal(err)
	}
	pending, err = store.PendingPatch(ctx, repoID)
	if err != nil || pending != nil {
		t.Fatalf("expected no pending after confirm, got %+v err=%v", pending, err)
	}

	base, _, err = store.EffectiveBaseline(ctx, repoID)
	if err != nil {
		t.Fatal(err)
	}
	changes, _, objCount = ComputeDiff(base, disk)
	// Expected: CommonModules/Общий (unpatched) + Documents/Поступление/ObjectModule (edited after patch build)
	if len(changes) != 2 || objCount != 2 {
		t.Fatalf("after confirm: changes=%+v objs=%d", changes, objCount)
	}

	// 4. Undo (Revert) confirmed patch -> Form module returns to diff too!
	applied, err := store.AppliedPatches(ctx, repoID, 10)
	if err != nil || len(applied) != 1 || applied[0].ID != patchID {
		t.Fatalf("AppliedPatches: %+v err=%v", applied, err)
	}
	if err := store.RevertPatch(ctx, patchID); err != nil {
		t.Fatal(err)
	}
	base, _, err = store.EffectiveBaseline(ctx, repoID)
	if err != nil {
		t.Fatal(err)
	}
	changes, _, objCount = ComputeDiff(base, disk)
	if len(changes) != 3 || objCount != 2 {
		t.Fatalf("after revert: changes=%d objs=%d", len(changes), objCount)
	}

	// 5. DeleteRepo cleans everything
	if err := store.DeleteRepo(ctx, repoID); err != nil {
		t.Fatal(err)
	}
	has, err := store.HasBaseline(ctx, repoID)
	if err != nil || has {
		t.Fatalf("expected empty after DeleteRepo: has=%v err=%v", has, err)
	}
}

func TestMetadataTreeAndThreeStateCheck(t *testing.T) {
	changes := []FileChange{
		{Path: "Documents/Поступление/Forms/ФормаДокумента.xml", SHA256: "a", Kind: ChangeModified},
		{Path: "Documents/Поступление/Forms/ФормаДокумента/Ext/Form.xml", SHA256: "b", Kind: ChangeModified},
		{Path: "Documents/Поступление/Forms/ФормаДокумента/Ext/Form/Module.bsl", SHA256: "c", Kind: ChangeAdded},
		{Path: "CommonModules/МойМодуль/Ext/Module.bsl", SHA256: "d", Kind: ChangeModified},
	}
	root := BuildMetadataTree(changes)

	// Canonical order: Общие before Документы
	if len(root.Children) != 2 || root.Children[0].Label != "Общие" || root.Children[1].Label != "Документы" {
		t.Fatalf("unexpected top branches: %+v", root.Children)
	}

	// Verify Documents / Поступление / Формы / ФормаДокумента / (Форма, Модуль)
	docs := root.Children[1]
	docObj := docs.Children[0]
	if docObj.Label != "Поступление" {
		t.Fatalf("expected Поступление, got %q", docObj.Label)
	}
	forms := docObj.Children[0]
	if forms.Label != "Формы" {
		t.Fatalf("expected Формы, got %q", forms.Label)
	}
	formNode := forms.Children[0]
	if formNode.Label != "ФормаДокумента" || len(formNode.Children) != 2 {
		t.Fatalf("expected ФормаДокумента with 2 leaves (Форма, Модуль), got %q children=%d", formNode.Label, len(formNode.Children))
	}
	leafForm := formNode.Children[0]
	leafMod := formNode.Children[1]
	if leafForm.Label != "Форма" || len(leafForm.Files) != 2 {
		t.Fatalf("expected Форма with 2 files, got %q files=%d", leafForm.Label, len(leafForm.Files))
	}
	if leafMod.Label != "Модуль" || len(leafMod.Files) != 1 || leafMod.DisplayLabel() != "Модуль [новый]" {
		t.Fatalf("expected Модуль [новый], got %q display=%q files=%d", leafMod.Label, leafMod.DisplayLabel(), len(leafMod.Files))
	}

	// 3-state checkbox propagation: uncheck Модуль -> Form, Формы, Поступление, Документы, Root become Indeterminate
	leafMod.Toggle()
	if leafMod.Check != CheckUnchecked {
		t.Fatalf("leafMod should be unchecked")
	}
	if formNode.Check != CheckIndeterminate || forms.Check != CheckIndeterminate || docObj.Check != CheckIndeterminate || docs.Check != CheckIndeterminate || root.Check != CheckIndeterminate {
		t.Fatalf("ancestors should be indeterminate: form=%v docs=%v root=%v", formNode.Check, docs.Check, root.Check)
	}
	// Общие stays Checked
	if root.Children[0].Check != CheckChecked {
		t.Fatalf("Общие should remain checked")
	}

	objs, files := root.SelectedStats()
	if objs != 2 || files != 3 {
		t.Fatalf("SelectedStats: objs=%d files=%d, want 2, 3", objs, files)
	}

	// Uncheck Форма too -> Документы becomes Unchecked, Root stays Indeterminate
	leafForm.Toggle()
	if docs.Check != CheckUnchecked || root.Check != CheckIndeterminate {
		t.Fatalf("expected docs=Unchecked root=Indeterminate, got docs=%v root=%v", docs.Check, root.Check)
	}
	objs, files = root.SelectedStats()
	if objs != 1 || files != 1 {
		t.Fatalf("SelectedStats: objs=%d files=%d, want 1, 1", objs, files)
	}
}

func TestIgnoreParentConfigurations(t *testing.T) {
	ignored := []string{
		"Ext/ParentConfigurations/Vendor.cf",
		"ext/parentconfigurations/nested/sub.bin",
		"Ext/ParentConfigurations",
		"Ext/ParentConfigurations.bin",
		"EXT/PARENTCONFIGURATIONS.BIN",
		"ConfigDumpInfo.xml",
	}
	for _, p := range ignored {
		if !IsIgnoredDiffPath(p) {
			t.Fatalf("expected IsIgnoredDiffPath(%q) == true", p)
		}
	}
	if IsIgnoredDiffPath("Ext/ManagedApplicationModule.bsl") {
		t.Fatalf("Ext/ManagedApplicationModule.bsl must not be ignored")
	}

	dir := t.TempDir()
	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("Configuration.xml", `<MetaDataObject version="2.20"><Configuration uuid="11111111-1111-1111-1111-111111111111"/></MetaDataObject>`)
	mustWrite("CommonModules/Модуль1/Ext/Module.bsl", "Процедура Тест() КонецПроцедуры")
	mustWrite("Ext/ParentConfigurations/Vendor.cf", "huge-vendor-binary")
	mustWrite("Ext/ParentConfigurations.bin", "vendor-bin")
	mustWrite("ConfigDumpInfo.xml", "<ConfigDumpInfo/>")

	scanned, err := ScanDirectory(context.Background(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := scanned["Ext/ParentConfigurations/Vendor.cf"]; ok {
		t.Fatalf("Ext/ParentConfigurations/Vendor.cf must be skipped during ScanDirectory")
	}
	if _, ok := scanned["Ext/ParentConfigurations.bin"]; ok {
		t.Fatalf("Ext/ParentConfigurations.bin must be skipped during ScanDirectory")
	}
	if _, ok := scanned["ConfigDumpInfo.xml"]; ok {
		t.Fatalf("ConfigDumpInfo.xml must be skipped during ScanDirectory")
	}
	if _, ok := scanned["CommonModules/Модуль1/Ext/Module.bsl"]; !ok {
		t.Fatalf("expected CommonModules/Модуль1/Ext/Module.bsl in ScanDirectory result")
	}
}

func TestConfigXMLDefaultCheckState(t *testing.T) {
	// Case 1: Configuration.xml changed alongside a new object -> unchecked by default.
	treeMixed := BuildMetadataTree([]FileChange{
		{Path: "Configuration.xml", SHA256: "h0", Kind: ChangeModified},
		{Path: "CommonModules/НовыйМодуль/Ext/Module.bsl", SHA256: "h1", Kind: ChangeAdded},
	})
	if !treeMixed.HasConfigXML() {
		t.Fatalf("expected HasConfigXML() == true")
	}
	if treeMixed.IsConfigXMLSelected() {
		t.Fatalf("Configuration.xml must be unchecked by default when other files changed")
	}
	if treeMixed.Check != CheckIndeterminate {
		t.Fatalf("expected root CheckIndeterminate, got %v", treeMixed.Check)
	}
	sel := treeMixed.SelectedFiles()
	if len(sel) != 1 || sel[0].Path != "CommonModules/НовыйМодуль/Ext/Module.bsl" {
		t.Fatalf("unexpected selected files: %+v", sel)
	}

	// Case 2: Only Configuration.xml changed -> checked by default.
	treeOnly := BuildMetadataTree([]FileChange{
		{Path: "Configuration.xml", SHA256: "h0", Kind: ChangeModified},
	})
	if !treeOnly.IsConfigXMLSelected() || treeOnly.Check != CheckChecked {
		t.Fatalf("Configuration.xml must stay checked when it is the only changed file")
	}
	selOnly := treeOnly.SelectedFiles()
	if len(selOnly) != 1 || selOnly[0].Path != "Configuration.xml" {
		t.Fatalf("unexpected selected files for config-only: %+v", selOnly)
	}
}

func TestHasPartialFormModuleOnly(t *testing.T) {
	root := BuildMetadataTree([]FileChange{
		{Path: "Documents/Поступление/Forms/ФормаДокумента/Ext/Form.xml", SHA256: "a", Kind: ChangeModified},
		{Path: "Documents/Поступление/Forms/ФормаДокумента/Ext/Form/Module.bsl", SHA256: "b", Kind: ChangeModified},
	})
	if root.HasPartialFormModuleOnly() {
		t.Fatalf("expected false when both Form and Module are checked")
	}
	formNode := root.Children[0].Children[0].Children[0].Children[0]
	leafForm := formNode.Children[0]
	leafMod := formNode.Children[1]

	// Uncheck Form, leave Module checked -> warning active
	leafForm.SetChecked(false)
	if !root.HasPartialFormModuleOnly() {
		t.Fatalf("expected true when Module is checked and modified sibling Form is unchecked")
	}

	// Uncheck Module too -> warning inactive
	leafMod.SetChecked(false)
	if root.HasPartialFormModuleOnly() {
		t.Fatalf("expected false when both are unchecked")
	}
}
