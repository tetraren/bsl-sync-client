package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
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
