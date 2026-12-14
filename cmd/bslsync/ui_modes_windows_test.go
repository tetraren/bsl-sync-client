package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"bsl-sync-client/internal/syncclient"
	"bsl-sync-client/projectindex"
)

func TestLocalOnlyRowHasNoOAuthNoise(t *testing.T) {
	a := &application{
		config: syncclient.Config{},
		tasks:  make(map[string]*task),
		progress: map[string]syncclient.Progress{},
		localProgress: map[string]syncclient.ProjectStatus{
			"11111111-1111-4111-8111-111111111111": {State: "ready", Documents: 12},
		},
	}
	p := syncclient.Project{
		Name:           "testbsl",
		Folder:         `C:\Projects\TestBSL`,
		LocalProjectID: "11111111-1111-4111-8111-111111111111",
		EnableLocal:    true,
		DisableRemote:  true,
	}
	row := a.buildRepoRow(p)
	if row.Mode != "Локальный MCP" {
		t.Fatalf("mode = %q", row.Mode)
	}
	if row.Status != "готов" {
		t.Fatalf("status = %q, want %q", row.Status, "готов")
	}
	if strings.Contains(strings.ToLower(row.Status), "oauth") {
		t.Fatalf("local-only row leaked OAuth status: %q", row.Status)
	}
}

func TestValidateNewProjectModesAndDuplicates(t *testing.T) {
	a := &application{
		config: syncclient.Config{
			Projects: []syncclient.Project{
				{Name: "existing", Folder: `C:\Projects\Existing`, EnableLocal: true, DisableRemote: true, LocalProjectID: newLocalProjectID()},
			},
		},
	}
	if _, err := a.validateNewProject("demo", `C:\Projects\Demo`, false, false); err == nil {
		t.Fatal("expected error when neither mode selected")
	}
	if _, err := a.validateNewProject("demo", `C:\Projects\Demo`, true, true); err == nil {
		t.Fatal("expected error when both modes selected simultaneously")
	}
	if _, err := a.validateNewProject("existing", `C:\Projects\Other`, true, false); err == nil {
		t.Fatal("expected error on duplicate name")
	}
	if _, err := a.validateNewProject("other", `C:\Projects\Existing`, true, false); err == nil {
		t.Fatal("expected error on duplicate folder")
	}
	p, err := a.validateNewProject("demo", `C:\Projects\Demo`, true, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !p.EnableLocal || !p.DisableRemote || !syncclient.ValidLocalProjectID(p.LocalProjectID) {
		t.Fatalf("unexpected project: %+v", p)
	}
}

func TestFormatLocalIndexingProgress(t *testing.T) {
	started := time.Now().Add(-65 * time.Second)
	a := &application{localTrackers: map[string]*localEventTracker{}}
	p := syncclient.Project{LocalProjectID: "11111111-1111-4111-8111-111111111111"}

	cases := []struct {
		name   string
		status syncclient.ProjectStatus
		want   string
	}{
		{"prepare", syncclient.ProjectStatus{State: "indexing", ProgressStage: "prepare", IndexingStartedAt: &started}, "подготовка индекса (1:05)"},
		{"delta", syncclient.ProjectStatus{State: "indexing", ProgressStage: "delta"}, "обновление индекса"},
		{"metadata", syncclient.ProjectStatus{State: "indexing", ProgressStage: "metadata", IndexingStartedAt: &started}, "метаданные 1С (1:05)"},
		{"scan", syncclient.ProjectStatus{State: "indexing", ProgressStage: "scan"}, "поиск файлов"},
		{"populate", syncclient.ProjectStatus{State: "indexing", ProgressStage: "populate", ProgressCurrent: 500, ProgressTotal: 1000}, "индексация: 500 / 1000 (50%)"},
		{"finalize", syncclient.ProjectStatus{State: "indexing", ProgressStage: "finalize"}, "финализация индекса"},
		{"fallback", syncclient.ProjectStatus{State: "indexing"}, "подготовка индекса…"},
	}
	for _, tc := range cases {
		got := a.formatLocalIndexingProgress(p, tc.status)
		if got != tc.want {
			t.Fatalf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestVerifyOnStartupDefaultAndRuntimeConfig(t *testing.T) {
	var cfg syncclient.Config
	if cfg.VerifyOnStartup {
		t.Fatal("VerifyOnStartup must default to false")
	}
	rcFalse := runtimeConfigFrom(`C:\app`, `C:\data`, cfg)
	if rcFalse.VerifyOnStartup {
		t.Fatal("expected RuntimeConfig.VerifyOnStartup=false by default")
	}
	cfg.VerifyOnStartup = true
	rcTrue := runtimeConfigFrom(`C:\app`, `C:\data`, cfg)
	if !rcTrue.VerifyOnStartup {
		t.Fatal("expected RuntimeConfig.VerifyOnStartup=true when enabled")
	}
	if !sameRuntimeConfig(rcFalse, rcTrue) {
		t.Fatal("changing VerifyOnStartup should not force a live local runtime restart")
	}
}

func TestRemoteRowMatchesLocalStyle(t *testing.T) {
	ts := time.Date(2026, 12, 3, 11, 37, 36, 0, time.Local)
	p := syncclient.Project{Name: "erp-srv", Folder: `C:\Projects\ERP`}
	a := &application{
		config: syncclient.Config{Hub: "https://example.org/sync", Projects: []syncclient.Project{p}},
		tasks: map[string]*task{
			"erp-srv": {progress: syncclient.Progress{
				Message:    "готов",
				Revision:   826,
				IndexState: "ready",
				IndexedAt:  &ts,
				Documents:  25779,
			}},
		},
		progress: map[string]syncclient.Progress{
			"erp-srv": {
				Message:    "готов",
				Revision:   826,
				IndexState: "ready",
				IndexedAt:  &ts,
				Documents:  25779,
			},
		},
	}
	row := a.buildRepoRow(p)
	if row.Status != "готов" {
		t.Fatalf("status = %q, want %q", row.Status, "готов")
	}
	if row.Index != "11:37:36 (25779 мод.)" {
		t.Fatalf("index = %q, want %q", row.Index, "11:37:36 (25779 мод.)")
	}
}

func TestRemovalRowStatusesAndNonBlockingAvailability(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 15, 0, time.Local)
	if got := formatRemovalStatus(&activeRemoval{startedAt: now.Add(-500 * time.Millisecond), inProgress: false}, now); got != "удаление из кэша сервера…" {
		t.Fatalf("initial removal status = %q", got)
	}
	if got := formatRemovalStatus(&activeRemoval{startedAt: now.Add(-15 * time.Second), inProgress: true}, now); got != "удаление из кэша сервера (0:15)" {
		t.Fatalf("elapsed removal status = %q", got)
	}

	ts := now.Add(-time.Minute)
	deleting := syncclient.Project{
		Name:    "erp-deleting",
		Folder:  `C:\Projects\ERP`,
		Removal: &syncclient.Removal{Hub: "https://example.org/sync", Version: "absent"},
	}
	failed := syncclient.Project{
		Name:    "erp-failed",
		Folder:  `C:\Projects\ERP2`,
		Removal: &syncclient.Removal{Hub: "https://example.org/sync", Version: "absent"},
	}
	unsigned := syncclient.Project{
		Name:    "erp-unsigned",
		Folder:  `C:\Projects\ERP3`,
		Removal: &syncclient.Removal{Hub: "https://example.org/sync", Version: "absent"},
	}
	a := &application{
		signed: true,
		config: syncclient.Config{
			Hub:      "https://example.org/sync",
			Projects: []syncclient.Project{deleting, failed, unsigned},
		},
		tasks: make(map[string]*task),
		progress: map[string]syncclient.Progress{
			"erp-deleting": {Message: "готов", IndexedAt: &ts, Documents: 25779},
		},
		removals: map[string]*activeRemoval{
			"erp-deleting": {startedAt: time.Now(), inProgress: true},
		},
		removalErrors: map[string]string{
			"erp-failed": "Hub: HTTP 500",
		},
	}

	if !a.available() {
		t.Fatal("background removal of one repository must not lock unrelated UI actions")
	}
	if row := a.buildRepoRow(deleting); row.Status != "удаление из кэша сервера…" || row.Index != "—" {
		t.Fatalf("deleting row = %+v", row)
	}
	if row := a.buildRepoRow(failed); row.Status != "ошибка удаления с сервера" || row.Index != "—" {
		t.Fatalf("failed row = %+v", row)
	}
	a.signed = false
	if row := a.buildRepoRow(unsigned); row.Status != "удаление ожидает входа (OAuth)" || row.Index != "—" {
		t.Fatalf("unsigned pending row = %+v", row)
	}
}

func TestReconcileReplacedFoldersOnStartupAndResetOnCheck(t *testing.T) {
	dataDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "restored")
	if err := os.Mkdir(repoDir, 0700); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	actualID, err := projectindex.FolderID(root)
	root.Close()
	if err != nil {
		t.Fatal(err)
	}

	db, err := syncclient.OpenDatabase(filepath.Join(dataDir, "sync.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	cfg := syncclient.Config{
		Projects: []syncclient.Project{
			{Name: "restored", Folder: repoDir, FolderID: "00000000:0000000000000001"},
		},
	}
	if err := saveConfig(dataDir, cfg); err != nil {
		t.Fatal(err)
	}

	a := &application{
		ctx:           context.Background(),
		dir:           dataDir,
		config:        cfg,
		db:            db,
		errors:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		tasks:         make(map[string]*task),
		progress:      make(map[string]syncclient.Progress),
		partialErrors: make(map[string]int),
		patchStates:   make(map[string]repoPatchState),
	}

	// Startup reconciliation should reset stale FolderID and save settings.json.
	a.reconcileReplacedFoldersOnStartup()
	if a.config.Projects[0].FolderID != actualID {
		t.Fatalf("startup FolderID = %q, want %q", a.config.Projects[0].FolderID, actualID)
	}
	loaded, err := loadConfig(dataDir)
	if err != nil || loaded.Projects[0].FolderID != actualID {
		t.Fatalf("persisted FolderID = %+v, err=%v", loaded.Projects, err)
	}
	if len(a.events) == 0 || !strings.Contains(a.events[0], "статус замены сброшен") {
		t.Fatalf("expected startup recovery event, got: %v", a.events)
	}

	// Simulate manual check reset when FolderReplaced is set and directory disappears then returns.
	missingDir := filepath.Join(t.TempDir(), "toggle")
	a.config.Projects = []syncclient.Project{
		{Name: "toggle", Folder: missingDir, FolderID: "stale-id"},
	}
	a.progress["toggle"] = syncclient.Progress{FolderReplaced: true, Message: "ошибка: " + syncclient.ErrFolderReplaced.Error()}
	if a.resetReplacedFolders(0) {
		t.Fatal("resetReplacedFolders must return false while folder is still absent")
	}

	if err := os.Mkdir(missingDir, 0700); err != nil {
		t.Fatal(err)
	}
	root2, err := os.OpenRoot(missingDir)
	if err != nil {
		t.Fatal(err)
	}
	actualID2, err := projectindex.FolderID(root2)
	root2.Close()
	if err != nil {
		t.Fatal(err)
	}

	if !a.resetReplacedFolders(0) {
		t.Fatal("resetReplacedFolders must return true once folder is restored")
	}
	if a.config.Projects[0].FolderID != actualID2 {
		t.Fatalf("reset FolderID = %q, want %q", a.config.Projects[0].FolderID, actualID2)
	}
	if a.progress["toggle"].FolderReplaced {
		t.Fatal("FolderReplaced flag was not cleared")
	}
}

func TestClassifyDroppedPaths(t *testing.T) {
	base := t.TempDir()
	subDir := filepath.Join(base, "my-repo")
	if err := os.Mkdir(subDir, 0700); err != nil {
		t.Fatal(err)
	}
	cfPath := filepath.Join(base, "Config.CF")
	cfePath := filepath.Join(base, "Ext.cfe")
	hbk1 := filepath.Join(base, "shcntx_ru.hbk")
	hbk2 := filepath.Join(base, "shlang_ru.hbk")
	txtPath := filepath.Join(base, "notes.txt")
	for _, p := range []string{cfPath, cfePath, hbk1, hbk2, txtPath} {
		if err := os.WriteFile(p, []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	cases := []struct {
		name     string
		paths    []string
		wantKind dropKind
	}{
		{"empty", nil, dropNone},
		{"folder", []string{subDir}, dropFolder},
		{"cf", []string{cfPath}, dropContainer},
		{"cfe", []string{cfePath}, dropContainer},
		{"hbk", []string{hbk1}, dropPlatformHelp},
		{"multi_hbk_same_dir", []string{hbk1, hbk2}, dropPlatformHelp},
		{"multi_mixed", []string{subDir, cfPath}, dropMultiple},
		{"unsupported", []string{txtPath}, dropUnsupported},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := classifyDroppedPaths(tc.paths)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.kind != tc.wantKind {
				t.Fatalf("kind = %v, want %v", got.kind, tc.wantKind)
			}
		})
	}
}

func TestAddCommandsUnifiedCFEntry(t *testing.T) {
	a := &application{exe: filepath.Join(t.TempDir(), "BSLSyncClient.exe")}
	cmds := a.commands(true)
	if len(cmds) != 5 {
		t.Fatalf("len(add commands) = %d, want 5: %+v", len(cmds), cmds)
	}
	if cmds[0].label != "Добавить папку…" || cmds[1].label != "Добавить CF/CFE…" || cmds[2].label != "Добавить справку платформы 1С…" || cmds[3].label != "" || cmds[4].label != "Добавить базу 1С…" {
		t.Fatalf("unexpected add commands: %+v", cmds)
	}
}

func TestChoiceTileGroupSelectionAndGeometry(t *testing.T) {
	rects := tileRects(600, 56, 3, 8)
	if len(rects) != 3 {
		t.Fatalf("len(rects) = %d, want 3", len(rects))
	}
	if rects[0].X != 0 || rects[2].X+rects[2].Width != 600 {
		t.Fatalf("tiles do not span full width: %+v", rects)
	}
	if got := tileIndexAt(rects, 10, 20); got != 0 {
		t.Fatalf("hit test first tile = %d, want 0", got)
	}
	if got := tileIndexAt(rects, rects[0].Width+2, 20); got != -1 {
		t.Fatalf("hit test gap = %d, want -1", got)
	}
	if got := tileIndexAt(rects, rects[2].X+10, 20); got != 2 {
		t.Fatalf("hit test last tile = %d, want 2", got)
	}

	var changedTo string
	g := newChoiceTileGroup([]choiceTileOption{
		{ID: "local", Title: "Локальный MCP", Enabled: false},
		{ID: "remote", Title: "Сервер BSL Hub", Enabled: true},
		{ID: "disk", Title: "Только на диск", Enabled: true},
	}, "local", func(id string) { changedTo = id })

	if g.Selected() != "remote" {
		t.Fatalf("disabled initial selection should fall back to first enabled, got %q", g.Selected())
	}
	g.SetSelected("local")
	if g.Selected() != "remote" || changedTo != "" {
		t.Fatalf("disabled option must not be selectable: selected=%q changedTo=%q", g.Selected(), changedTo)
	}
	g.SetSelected("disk")
	if g.Selected() != "disk" || changedTo != "disk" {
		t.Fatalf("SetSelected(disk) failed: selected=%q changedTo=%q", g.Selected(), changedTo)
	}
	g.moveSelection(1)
	if g.Selected() != "remote" {
		t.Fatalf("moveSelection should skip disabled options and wrap to remote, got %q", g.Selected())
	}
}

func TestChoiceTileIconsRenderNonEmpty(t *testing.T) {
	for _, kind := range []tileIconKind{tileIconXML, tileIconEDT, tileIconLocal, tileIconServer, tileIconDisk} {
		for _, enabled := range []bool{true, false} {
			img := renderTileIconImage(kind, 32, enabled, enabled)
			if img.Bounds().Dx() != 32 || img.Bounds().Dy() != 32 {
				t.Fatalf("icon %v unexpected bounds: %v", kind, img.Bounds())
			}
			opaque := 0
			for i := 3; i < len(img.Pix); i += 4 {
				if img.Pix[i] > 0 {
					opaque++
				}
			}
			if opaque < 200 {
				t.Fatalf("icon %v (enabled=%v) rendered too few pixels: %d", kind, enabled, opaque)
			}
		}
	}
	for _, checked := range []bool{true, false} {
		badge := renderCheckBadgeImage(16, checked)
		if badge.Bounds().Dx() != 16 || badge.Bounds().Dy() != 16 {
			t.Fatalf("check badge unexpected bounds: %v", badge.Bounds())
		}
	}
}

func TestVersionLinkFormattingAndState(t *testing.T) {
	if got := versionLinkText("0.2.13", false); got != "v0.2.13" {
		t.Fatalf("default text = %q, want %q", got, "v0.2.13")
	}
	if got := versionLinkText("0.2.13", true); got != "v0.2.13 (доступно обновление)" {
		t.Fatalf("update text = %q, want %q", got, "v0.2.13 (доступно обновление)")
	}
	if got := versionLinkText("", false); got != "BSLSuite" {
		t.Fatalf("empty version text = %q, want %q", got, "BSLSuite")
	}
	if tip := versionLinkTooltip("0.2.13", "0.2.14", true); !strings.Contains(tip, "v0.2.13") || !strings.Contains(tip, "v0.2.14") {
		t.Fatalf("update tooltip = %q", tip)
	}

	w := newVersionLinkWidget("0.2.13", nil)
	w.SetUpdate("0.2.14", true)
	if !w.updateAvailable || w.latestVersion != "0.2.14" {
		t.Fatalf("SetUpdate(true) state = (%v, %q)", w.updateAvailable, w.latestVersion)
	}
	w.SetUpdate("", false)
	if w.updateAvailable || w.latestVersion != "" {
		t.Fatalf("SetUpdate(false) state = (%v, %q)", w.updateAvailable, w.latestVersion)
	}

	empty := newVersionLinkWidget("", nil)
	empty.SetUpdate("0.2.14", true)
	if empty.updateAvailable {
		t.Fatal("empty currentVersion must never enter updateAvailable state")
	}

	shortSize, err := measureSegoeUITextPixels(96, 9, false, versionLinkText("0.2.13", false))
	if err != nil {
		t.Fatalf("measure short: %v", err)
	}
	updateSize, err := measureSegoeUITextPixels(96, 9, true, versionLinkText("0.2.13", true))
	if err != nil {
		t.Fatalf("measure update: %v", err)
	}
	if shortSize.Width < 30 || shortSize.Width > 120 {
		t.Fatalf("short version link width = %d px, expected compact width in [30, 120]", shortSize.Width)
	}
	if updateSize.Width <= shortSize.Width+60 || updateSize.Width > 360 {
		t.Fatalf("update version link width = %d px (short=%d px), expected compact width in (%d, 360]", updateSize.Width, shortSize.Width, shortSize.Width+60)
	}
}

func TestDataSourceModeTileOptionsNoCopyTextAndExclusive(t *testing.T) {
	modes := projectModesChoice{
		localAvail:  true,
		remoteAvail: true,
		localLabel:  "Локальный MCP",
		remoteLabel: "На сервере (BSL Hub)",
		defaultLoc:  true,
	}
	opts := dataSourceModeTileOptions(modes, false, false)
	if len(opts) != 2 {
		t.Fatalf("len(opts) = %d, want 2", len(opts))
	}
	for _, opt := range opts {
		combined := strings.ToLower(opt.Title + " " + opt.Subtitle + " " + opt.Tooltip)
		if strings.Contains(combined, "копир") {
			t.Fatalf("data source tile %q must not mention copying: %+v", opt.ID, opt)
		}
		if !opt.Enabled {
			t.Fatalf("expected tile %q enabled", opt.ID)
		}
	}
	if got := defaultDataSourceModeTileID(modes, false, true, false); got != "remote" {
		t.Fatalf("editing remote DB default tile = %q, want remote", got)
	}
	if got := defaultDataSourceModeTileID(modes, true, false, false); got != "local" {
		t.Fatalf("editing local DB default tile = %q, want local", got)
	}
	// Editing a remote DB while remote is temporarily unavailable keeps remote selectable.
	modes.remoteAvail = false
	optsEdit := dataSourceModeTileOptions(modes, false, true)
	if !optsEdit[1].Enabled {
		t.Fatal("expected existing remote tile to remain enabled when editing")
	}

	names, checked := collectDialogRepoNames(
		[]syncclient.Project{{Name: "erp"}, {Name: "zup"}},
		[]string{"zup", "legacy-repo"},
	)
	if strings.Join(names, ",") != "erp,zup,legacy-repo" {
		t.Fatalf("collectDialogRepoNames = %v", names)
	}
	if checked["erp"] || !checked["zup"] || !checked["legacy-repo"] {
		t.Fatalf("checked map = %v", checked)
	}
}
