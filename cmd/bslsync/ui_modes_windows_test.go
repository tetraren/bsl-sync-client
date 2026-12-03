package main

import (
	"strings"
	"testing"
	"time"

	"bsl-sync-client/internal/syncclient"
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
