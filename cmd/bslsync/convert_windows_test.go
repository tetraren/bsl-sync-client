package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"bsl-sync-client/internal/syncclient"
	"bsl-sync-client/projectindex"
)

func TestConversionCommandArgs(t *testing.T) {
	db := `C:\data\sync.db`
	cases := []struct {
		name string
		op   conversion
		want []string
	}{
		{
			name: "update_with_cache",
			op:   conversion{kind: "update", container: `C:\in\app.cf`, folder: `C:\repo`, cache: true},
			want: []string{"unpack", `C:\in\app.cf`, `C:\repo`, "--use-cache", "--db", db, "--json-progress"},
		},
		{
			name: "update_without_cache",
			op:   conversion{kind: "update", container: `C:\in\app.cf`, folder: `C:\repo`, cache: false},
			want: []string{"unpack", `C:\in\app.cf`, `C:\repo`, "--db", db, "--json-progress"},
		},
		{
			name: "update_with_ignore_errors",
			op:   conversion{kind: "update", container: `C:\in\app.cf`, folder: `C:\repo`, cache: true, ignoreErrors: true},
			want: []string{"unpack", `C:\in\app.cf`, `C:\repo`, "--use-cache", "--ignore-errors", "--db", db, "--json-progress"},
		},
		{
			name: "pack_overwrite",
			op:   conversion{kind: "pack", container: `C:\out\app.cf`, folder: `C:\repo`, overwrite: true},
			want: []string{"pack", `C:\repo`, `C:\out\app.cf`, "--force", "--db", db, "--json-progress"},
		},
		{
			name: "export_xml",
			op:   conversion{kind: "export-xml", container: `C:\in\app.cf`, folder: `C:\tmp\xml`, cache: true},
			want: []string{"export-xml", `C:\in\app.cf`, `C:\tmp\xml`, "--json-progress"},
		},
		{
			name: "export_xml_with_ignore_errors",
			op:   conversion{kind: "export-xml", container: `C:\in\app.cf`, folder: `C:\tmp\xml`, ignoreErrors: true},
			want: []string{"export-xml", `C:\in\app.cf`, `C:\tmp\xml`, "--ignore-errors", "--json-progress"},
		},
		{
			name: "patch_with_merge_settings_and_cyrillic_paths",
			op: conversion{
				kind:          "patch",
				folder:        `C:\dev\Мой проект`,
				container:     `C:\out\патч конфы.cf`,
				listFile:      `C:\tmp\список файлов.txt`,
				mergeSettings: `C:\out\патч конфы.merge.xml`,
				platform:      "8.3.27",
				overwrite:     true,
			},
			want: []string{
				"patch", `C:\dev\Мой проект`, `C:\out\патч конфы.cf`,
				"--list-file", `C:\tmp\список файлов.txt`,
				"--merge-settings", `C:\out\патч конфы.merge.xml`,
				"--platform", "8.3.27",
				"--force",
				"--json-progress",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.op.commandArgs(db)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("commandArgs() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestValidateUpdateSource(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	cfgXML := `<MetaDataObject><Configuration uuid="11111111-1111-1111-1111-111111111111"><Properties/></Configuration></MetaDataObject>`
	if err := os.WriteFile(filepath.Join(repo, "Configuration.xml"), []byte(cfgXML), 0600); err != nil {
		t.Fatal(err)
	}

	validCF := filepath.Join(base, "next.cf")
	if err := os.WriteFile(validCF, []byte("cf"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := validateUpdateSource(repo, validCF); err != nil {
		t.Fatalf("valid .cf rejected: %v", err)
	}

	wrongExt := filepath.Join(base, "ext.cfe")
	if err := os.WriteFile(wrongExt, []byte("cfe"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := validateUpdateSource(repo, wrongExt); err == nil || !strings.Contains(err.Error(), ".cf") {
		t.Fatalf("expected .cf mismatch error, got: %v", err)
	}

	insideCF := filepath.Join(repo, "inside.cf")
	if err := os.WriteFile(insideCF, []byte("cf"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := validateUpdateSource(repo, insideCF); err == nil || !strings.Contains(err.Error(), "за пределами") {
		t.Fatalf("expected inside-repo error, got: %v", err)
	}

	otherFile := filepath.Join(base, "readme.txt")
	if err := os.WriteFile(otherFile, []byte("txt"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := validateUpdateSource(repo, otherFile); err == nil {
		t.Fatal("expected error for .txt file")
	}
}

func TestFormatUpdateResult(t *testing.T) {
	noChanges := formatUpdateResult("demo", 1500*time.Millisecond, &unpackStats{Skipped: 120, Cached: 120})
	if !strings.Contains(noChanges, "изменений нет") || !strings.Contains(noChanges, "из кэша 120") {
		t.Fatalf("unexpected no-changes message: %q", noChanges)
	}

	withChanges := formatUpdateResult("demo", 2*time.Second, &unpackStats{Created: 1, Changed: 2, Removed: 1, Skipped: 50, Cached: 50, Kept: 3})
	for _, want := range []string{"новых 1", "изменено 2", "удалено 1", "пропущено 50", "из кэша 50", "сохранено локальных 3"} {
		if !strings.Contains(withChanges, want) {
			t.Fatalf("missing %q in %q", want, withChanges)
		}
	}
	withSkippedErrors := formatUpdateResult("demo", time.Second, &unpackStats{Created: 5, SkippedErrors: 2})
	if !strings.Contains(withSkippedErrors, "пропущено ошибок 2") || !strings.Contains(withSkippedErrors, "часть метаданных может отсутствовать") {
		t.Fatalf("unexpected skipped-errors message: %q", withSkippedErrors)
	}
}

func TestTranslateMetadataPathToRussian(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{
			in:   `DataProcessors\КонтурЛогистика_Аутентификатор\Templates\QrLib\Ext\Template.bin`,
			want: `Обработки\КонтурЛогистика_Аутентификатор\Макеты\QrLib\Ext\Template.bin`,
		},
		{
			in:   `Catalogs/Номенклатура/Forms/ФормаЭлемента/Ext/Form/Module.bsl`,
			want: `Справочники\Номенклатура\Формы\ФормаЭлемента\Ext\Form\Module.bsl`,
		},
		{
			in:   `Subsystems\Продажи\Subsystems\Опт\Ext\CommandInterface.xml`,
			want: `Подсистемы\Продажи\Подсистемы\Опт\Ext\CommandInterface.xml`,
		},
		{
			// Object literally named "Templates" at odd index must NOT be translated.
			in:   `Catalogs\Templates\Ext\ObjectModule.bsl`,
			want: `Справочники\Templates\Ext\ObjectModule.bsl`,
		},
		{
			in:   `CommonModules\ОбщийМодуль\Ext\Module.bsl`,
			want: `ОбщиеМодули\ОбщийМодуль\Ext\Module.bsl`,
		},
		{
			in:   `Configuration.xml`,
			want: `Configuration.xml`,
		},
	}
	for _, tc := range cases {
		if got := translateMetadataPathToRussian(tc.in); got != tc.want {
			t.Errorf("translateMetadataPathToRussian(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestFormatCorruptEntriesPrompt(t *testing.T) {
	stderr := strings.Join([]string{
		`failed to inflate source asset DataProcessors\КонтурЛогистика_Аутентификатор\Templates\QrLib\Ext\Template.bin: failed to inflate raw deflate blob: corrupt deflate stream; 1 CF storage entries could not be exported`,
		`Можно повторить с ключом --ignore-errors для пропуска повреждённых записей (часть метаданных может отсутствовать).`,
	}, "\n")

	got := formatCorruptEntriesPrompt(stderr)
	for _, want := range []string{
		`- Обработки\КонтурЛогистика_Аутентификатор\Макеты\QrLib\Ext\Template.bin`,
		`  failed to inflate raw deflate blob: corrupt deflate stream`,
		`failed to inflate source asset; 1 CF storage entries could not be exported`,
		`--ignore-errors`,
		`Повторить распаковку с игнорированием ошибок?`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in prompt:\n%s", want, got)
		}
	}

	// Multiple corrupt entries should each be bulleted and translated.
	multi := `failed to inflate source asset Catalogs\Товары\Templates\Макет1\Ext\Template.bin: corrupt deflate stream; failed to inflate source asset Documents\Заказ\Forms\ФормаДокумента\Ext\Form\Module.bsl: invalid utf-8; 2 CF storage entries could not be exported` + "\nМожно повторить с ключом --ignore-errors"
	gotMulti := formatCorruptEntriesPrompt(multi)
	for _, want := range []string{
		`- Справочники\Товары\Макеты\Макет1\Ext\Template.bin`,
		`- Документы\Заказ\Формы\ФормаДокумента\Ext\Form\Module.bsl`,
		`2 CF storage entries could not be exported`,
	} {
		if !strings.Contains(gotMulti, want) {
			t.Fatalf("missing %q in multi prompt:\n%s", want, gotMulti)
		}
	}
}

func TestFormatRepoLocation(t *testing.T) {
	if got := formatRepoLocation(`C:\repo\app`, 0, false); got != `C:\repo\app` {
		t.Fatalf("plain location = %q", got)
	}
	if got := formatRepoLocation(`C:\repo\app`, 1, false); got != `C:\repo\app  ·  неполная распаковка (пропущено ошибок: 1)` {
		t.Fatalf("partial location = %q", got)
	}
	gotBoth := formatRepoLocation(`C:\repo\app`, 2, true)
	if !strings.Contains(gotBoth, "неполная распаковка (пропущено ошибок: 2)") || !strings.Contains(gotBoth, syncclient.ErrFolderNotFound.Error()) {
		t.Fatalf("partial+missing location = %q", gotBoth)
	}
}

func TestFormatSkippedUnpackEvents(t *testing.T) {
	if got := formatSkippedUnpackEvents(nil); len(got) != 0 {
		t.Fatalf("nil stats = %v, want empty", got)
	}
	if got := formatSkippedUnpackEvents(&unpackStats{Created: 10}); len(got) != 0 {
		t.Fatalf("clean stats = %v, want empty", got)
	}
	got := formatSkippedUnpackEvents(&unpackStats{
		SkippedErrors: 2,
		ErrorDetails: []string{
			`failed to inflate source asset DataProcessors\КонтурЛогистика_Аутентификатор\Templates\QrLib\Ext\Template.bin: failed to inflate raw deflate blob: corrupt deflate stream`,
		},
	})
	if len(got) != 2 {
		t.Fatalf("got %d events, want 2: %v", len(got), got)
	}
	wantFirst := `Ошибка при распаковке: Обработки\КонтурЛогистика_Аутентификатор\Макеты\QrLib\Ext\Template.bin — failed to inflate raw deflate blob: corrupt deflate stream. Файл пропущен.`
	if got[0] != wantFirst {
		t.Fatalf("got[0] = %q, want %q", got[0], wantFirst)
	}
	if !strings.Contains(got[1], "и ещё 1") {
		t.Fatalf("got[1] = %q, want overflow summary", got[1])
	}
}

func TestReconcileStaleImportOnStartup(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sync.db")

	rawDB, err := projectindex.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`INSERT INTO unpack_project(root_id,identity,pending) VALUES('root-1','id-1','stream:abc')`); err != nil {
		rawDB.Close()
		t.Fatal(err)
	}
	rawDB.Close()

	db, err := syncclient.OpenDatabase(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	cfg := syncclient.Config{}
	cfg.Import = &syncclient.ImportLocation{Source: `C:\in\app.cf`, Folder: `C:\out\app`, FolderID: "root-1"}
	if err := saveConfig(dir, cfg); err != nil {
		t.Fatal(err)
	}

	origCheck := isUnpackProcessRunning
	t.Cleanup(func() { isUnpackProcessRunning = origCheck })

	// 1. When bslunpack.exe is running, stale import flag and pending DB state must remain intact.
	isUnpackProcessRunning = func() bool { return true }
	app := &application{
		ctx:    context.Background(),
		dir:    dir,
		config: cfg,
		db:     db,
		errors: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	app.reconcileStaleImportOnStartup()
	if app.config.Import == nil {
		t.Fatal("config.Import was cleared while bslunpack.exe is running")
	}
	if !db.HasPendingUnpack(context.Background()) {
		t.Fatal("DB pending unpack was cleared while bslunpack.exe is running")
	}

	// 2. When bslunpack.exe is NOT running, both config.Import and DB pending must be cleared silently.
	isUnpackProcessRunning = func() bool { return false }
	app.reconcileStaleImportOnStartup()
	if app.config.Import != nil {
		t.Fatal("config.Import was not cleared when bslunpack.exe is absent")
	}
	if db.HasPendingUnpack(context.Background()) {
		t.Fatal("DB pending unpack was not cleared when bslunpack.exe is absent")
	}
	reloaded, err := loadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Import != nil {
		t.Fatal("saved config.json still has Import marker after reconciliation")
	}
}
