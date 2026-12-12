package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"bsl-sync-client/internal/syncclient"
)

func TestStopProjectLeavesOtherWorkersRunning(t *testing.T) {
	first, stopFirst := context.WithCancel(t.Context())
	second, stopSecond := context.WithCancel(t.Context())
	defer stopSecond()
	removed := &task{cancel: stopFirst, done: make(chan struct{})}
	neighbor := &task{cancel: stopSecond, done: make(chan struct{})}
	app := application{tasks: map[string]*task{"removed": removed, "neighbor": neighbor}}
	if wait := app.stopProject("removed"); wait != removed.done {
		t.Fatal("removal must wait for the selected task")
	}
	if first.Err() == nil || second.Err() != nil || len(app.tasks) != 1 || app.tasks["neighbor"] != neighbor {
		t.Fatal("wrong workers after removal")
	}
}

func TestPauseAndIntervalSettingsSurviveReload(t *testing.T) {
	dir := t.TempDir()
	settings, err := loadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if settings.Paused || settings.CheckInterval() != 10*time.Second {
		t.Fatalf("unexpected first-run settings: %+v", settings)
	}
	settings.Projects = []syncclient.Project{{Name: "test", Folder: filepath.Join(dir, "code")}}
	settings.CheckSeconds = 17
	settings.HubVersion = "0.4.5"
	for _, paused := range []bool{true, false} {
		settings.Paused = paused
		if err := saveConfig(dir, settings); err != nil {
			t.Fatal(err)
		}
		loaded, err := loadConfig(dir)
		if err != nil || loaded.HubVersion != settings.HubVersion || loaded.Paused != paused || loaded.CheckInterval() != 17*time.Second ||
			len(loaded.Projects) != 1 || loaded.Projects[0] != settings.Projects[0] {
			t.Fatalf("settings changed while reloading: %+v, %v", loaded, err)
		}
	}
}

func TestPortableSettingsAndAppDataFallback(t *testing.T) {
	base, appdata := t.TempDir(), t.TempDir()
	t.Setenv("LOCALAPPDATA", appdata)
	exe := filepath.Join(base, "BSLSyncClient.exe")
	dir, err := dataDirectory(exe)
	if err != nil || dir != filepath.Join(base, portableFolder) {
		t.Fatalf("portable data directory: %q, %v", dir, err)
	}

	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, portableFolder), []byte("blocked"), 0600); err != nil {
		t.Fatal(err)
	}
	dir, err = dataDirectory(filepath.Join(other, "BSLSyncClient.exe"))
	if err != nil || dir != filepath.Join(appdata, "BSLSyncClient") {
		t.Fatalf("AppData fallback: %q, %v", dir, err)
	}
}

func TestWindowsVaultEncryptsSession(t *testing.T) {
	dir := t.TempDir()
	safe := newVault(dir, syncclient.Config{Issuer: "https://casdoor.invalid", ClientID: "local-test"})
	session := []byte("disposable test access and refresh")
	if err := safe.Save(session); err != nil {
		t.Fatal(err)
	}
	sealed, err := os.ReadFile(safe.name)
	if err != nil || bytes.Contains(sealed, session) {
		t.Fatal("session was not encrypted")
	}
	restored, err := safe.Load()
	if err != nil || !bytes.Equal(restored, session) {
		t.Fatalf("read encrypted session: %v", err)
	}
	if err := safe.Clear(); err != nil {
		t.Fatal(err)
	}
}

type memoryVault struct{ data []byte }

func (v memoryVault) Load() ([]byte, error) { return v.data, nil }
func (v memoryVault) Save([]byte) error     { return nil }
func (v memoryVault) Clear() error          { return nil }

func TestStartRemovalWithAsyncUI(t *testing.T) {
	dir := t.TempDir()
	owner := "fffa1230-7d90-4bf7-8185-c5636f1ea122"
	version := strings.Repeat("a", 64)
	var statusCalls, deleteCalls atomic.Int32

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /sync/v1/status":
			statusCalls.Add(1)
			if r.URL.Query().Get("intent") != "remove" {
				t.Errorf("missing intent=remove: %v", r.URL.RawQuery)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"project":   "demo-srv",
				"owner":     owner,
				"version":   version,
				"revision":  1,
				"syncState": "ready",
			})
		case "DELETE /sync/v1/projects":
			deleteCalls.Add(1)
			if r.URL.Query().Get("version") != version || r.URL.Query().Get("owner") != owner {
				t.Errorf("unexpected delete query: %v", r.URL.RawQuery)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer server.Close()

	prevTransport := http.DefaultTransport
	http.DefaultTransport = server.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = prevTransport })

	db, err := syncclient.OpenDatabase(filepath.Join(dir, "sync.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	proj := syncclient.Project{Name: "demo-srv", Folder: filepath.Join(dir, "repo")}
	cfg := syncclient.Config{
		Hub:      server.URL + "/sync",
		Issuer:   "https://auth.example.invalid/orgs/bsl",
		ClientID: "test-client",
		Projects: []syncclient.Project{proj},
	}
	if err := saveConfig(dir, cfg); err != nil {
		t.Fatal(err)
	}
	tokenJSON, _ := json.Marshal(map[string]any{
		"access":  "test-access",
		"refresh": "test-refresh",
		"expiry":  time.Now().Add(time.Hour),
	})
	auth, err := syncclient.NewOAuth(cfg, memoryVault{data: tokenJSON})
	if err != nil {
		t.Fatal(err)
	}
	if err := auth.Restore(); err != nil {
		t.Fatal(err)
	}

	uiQueue := make(chan func(), 16)
	uiDone := make(chan struct{})
	done := make(chan struct{})
	ctx, stop := context.WithCancel(t.Context())
	defer stop()

	app := &application{
		ctx:           ctx,
		stop:          stop,
		dir:           dir,
		config:        cfg,
		db:            db,
		errors:        slog.New(slog.DiscardHandler),
		oauth:         auth,
		signed:        true,
		removals:      make(map[string]*activeRemoval),
		removalErrors: make(map[string]string),
		progress:      make(map[string]syncclient.Progress),
		partialErrors: make(map[string]int),
		localProgress: make(map[string]syncclient.ProjectStatus),
		localTrackers: make(map[string]*localEventTracker),
		patchStates:   make(map[string]repoPatchState),
		uiDispatch: func(fn func()) {
			// Mimic walk.WindowBase.Synchronize: enqueue and return immediately.
			uiQueue <- fn
		},
	}

	go func() {
		defer close(uiDone)
		for fn := range uiQueue {
			// Ensure the caller goroutine exits before UI runs the posted callback.
			time.Sleep(15 * time.Millisecond)
			fn()
			if len(app.config.Projects) == 0 && !app.isRemoving(proj.Name) {
				select {
				case <-done:
				default:
					close(done)
				}
			}
		}
	}()

	previous := make(chan struct{})
	close(previous)
	app.startRemoval(proj, previous, true)

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("removal stuck: projects=%d removing=%v statusCalls=%d deleteCalls=%d",
			len(app.config.Projects), app.isRemoving(proj.Name), statusCalls.Load(), deleteCalls.Load())
	}

	app.operations.Wait()
	close(uiQueue)
	<-uiDone

	if statusCalls.Load() != 1 || deleteCalls.Load() != 1 {
		t.Fatalf("unexpected hub calls: status=%d delete=%d", statusCalls.Load(), deleteCalls.Load())
	}
	loaded, err := loadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Projects) != 0 {
		t.Fatalf("expected project removed from settings.json, got %+v", loaded.Projects)
	}
}
