package main

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestErrorLogRetainsTwoDailyArchives(t *testing.T) {
	dir := t.TempDir()
	active := filepath.Join(dir, errorLogName)
	today := midnight(time.Now())
	writeDay := func(day time.Time, contents string) {
		t.Helper()
		if err := os.WriteFile(active, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
		timestamp := day.Add(time.Hour)
		if err := os.Chtimes(active, timestamp, timestamp); err != nil {
			t.Fatal(err)
		}
	}
	writeDay(today.AddDate(0, 0, -3), "discarded")
	logFile, err := openErrorLog(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, day := range []struct {
		offset int
		text   string
	}{{-2, "older"}, {-1, "previous"}} {
		when := today.AddDate(0, 0, day.offset)
		if err := logFile.rotate(when); err != nil {
			t.Fatal(err)
		}
		writeDay(when, day.text)
		if err := logFile.rotate(when.Add(2 * time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	// Restart after midnight. The first recorded error must roll yesterday's file.
	logFile, err = openErrorLog(dir)
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(logFile, nil))
	logger.Error("test error")
	for name, expected := range map[string]string{
		errorLogName: "test error", "error.1.log": "previous", "error.2.log": "older",
	} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || !strings.Contains(string(data), expected) {
			t.Fatalf("%s = %q (%v)", name, data, err)
		}
		if name != errorLogName && string(data) != expected {
			t.Fatalf("%s unexpectedly contains %q", name, data)
		}
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 3 {
		t.Fatalf("expected exactly 3 log files, got %d (%v)", len(files), err)
	}
}
