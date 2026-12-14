package syncclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestIsNewerVersion(t *testing.T) {
	cases := []struct {
		remote  string
		current string
		want    bool
	}{
		{"0.2.14", "0.2.13", true},
		{"v0.2.14", "0.2.13", true},
		{"0.2.14", "v0.2.13", true},
		{"0.2.13", "0.2.9", true},
		{"0.10.0", "0.2.13", true},
		{"1.0.0", "0.99.99", true},
		{"0.2.13", "0.2.13", false},
		{"v0.2.13", "0.2.13", false},
		{"0.2.12", "0.2.13", false},
		{"0.2.9", "0.2.13", false},
		{"0.1.99", "0.2.0", false},
		{"0.2.13", "0.2.13-rc.1", true},
		{"0.2.13-rc.1", "0.2.13", false},
		{"0.2.14-rc.1", "0.2.13", true},
		{"0.2.13-rc.2", "0.2.13-rc.1", true},
		{"0.2.13-rc.1", "0.2.13-rc.2", false},
		{"0.2.13+build.2", "0.2.13+build.1", false},
		{"", "0.2.13", false},
		{"0.2.14", "", false},
		{"invalid", "0.2.13", false},
		{"0.2.14", "invalid", false},
		{"0.2", "0.2.13", false},
	}
	for _, tc := range cases {
		if got := IsNewerVersion(tc.remote, tc.current); got != tc.want {
			t.Errorf("IsNewerVersion(%q, %q) = %v, want %v", tc.remote, tc.current, got, tc.want)
		}
	}
}

func TestReadSuiteVersion(t *testing.T) {
	cases := []struct {
		name    string
		content []byte
		want    string
	}{
		{
			name:    "explicit version field",
			content: []byte(`{"suite":"BSLSuite","version":"0.2.13","package":"BSL-Desktop-AllInOne-0.2.13-windows-x64"}`),
			want:    "0.2.13",
		},
		{
			name:    "utf8 bom from powershell 5.1",
			content: append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{"version":"v0.2.14","package":"BSL-Desktop-AllInOne-0.2.14-windows-x64"}`)...),
			want:    "0.2.14",
		},
		{
			name:    "legacy package fallback allinone",
			content: []byte(`{"package":"BSL-Desktop-AllInOne-0.2.13-windows-x64","profile":"AllInOne"}`),
			want:    "0.2.13",
		},
		{
			name:    "legacy package fallback thin",
			content: []byte(`{"package":"BSL-Client-Thin-0.2.12-windows-x64","profile":"Thin"}`),
			want:    "0.2.12",
		},
		{
			name:    "legacy package fallback prerelease",
			content: []byte(`{"package":"BSL-Desktop-AllInOne-0.3.0-rc.1-windows-x64"}`),
			want:    "0.3.0-rc.1",
		},
		{
			name:    "invalid json",
			content: []byte(`{not-json`),
			want:    "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "versions.json"), tc.content, 0600); err != nil {
				t.Fatal(err)
			}
			if got := ReadSuiteVersion(dir); got != tc.want {
				t.Fatalf("ReadSuiteVersion() = %q, want %q", got, tc.want)
			}
		})
	}

	if got := ReadSuiteVersion(t.TempDir()); got != "" {
		t.Fatalf("missing versions.json returned %q, want empty", got)
	}
}

func TestCheckSuiteUpdateFromURL(t *testing.T) {
	var hits atomic.Int32
	var location string
	var statusCode int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if location != "" {
			w.Header().Set("Location", location)
		}
		w.WriteHeader(statusCode)
	}))
	defer srv.Close()

	// Newer version -> available=true.
	statusCode = http.StatusFound
	location = "https://github.com/tetraren/1c-bsl-mcp-suite/releases/tag/0.2.14"
	latest, available, err := checkSuiteUpdateFromURL(context.Background(), srv.Client().Transport, srv.URL+"/releases/latest", "0.2.13")
	if err != nil || !available || latest != "0.2.14" {
		t.Fatalf("newer: got (%q, %v, %v), want (0.2.14, true, nil)", latest, available, err)
	}

	// Equal version -> available=false.
	location = "https://github.com/tetraren/1c-bsl-mcp-suite/releases/tag/v0.2.13"
	latest, available, err = checkSuiteUpdateFromURL(context.Background(), srv.Client().Transport, srv.URL+"/releases/latest", "0.2.13")
	if err != nil || available || latest != "0.2.13" {
		t.Fatalf("equal: got (%q, %v, %v), want (0.2.13, false, nil)", latest, available, err)
	}

	// Older remote version (local dev build ahead of GitHub) -> available=false.
	location = "/tetraren/1c-bsl-mcp-suite/releases/tag/0.2.13"
	latest, available, err = checkSuiteUpdateFromURL(context.Background(), srv.Client().Transport, srv.URL+"/releases/latest", "0.2.14")
	if err != nil || available || latest != "0.2.13" {
		t.Fatalf("older: got (%q, %v, %v), want (0.2.13, false, nil)", latest, available, err)
	}

	// No releases yet -> redirect to /releases without /tag/.
	location = "https://github.com/tetraren/1c-bsl-mcp-suite/releases"
	latest, available, err = checkSuiteUpdateFromURL(context.Background(), srv.Client().Transport, srv.URL+"/releases/latest", "0.2.13")
	if err != nil || available || latest != "" {
		t.Fatalf("no releases: got (%q, %v, %v), want ('', false, nil)", latest, available, err)
	}

	// Server error -> returns error and available=false.
	statusCode = http.StatusInternalServerError
	location = ""
	_, available, err = checkSuiteUpdateFromURL(context.Background(), srv.Client().Transport, srv.URL+"/releases/latest", "0.2.13")
	if err == nil || available {
		t.Fatalf("http 500: got (available=%v, err=%v), want (false, non-nil)", available, err)
	}

	// Invalid/empty current version -> must NOT make any network call.
	before := hits.Load()
	_, available, err = checkSuiteUpdateFromURL(context.Background(), srv.Client().Transport, srv.URL+"/releases/latest", "")
	if err != nil || available || hits.Load() != before {
		t.Fatalf("empty current version should skip HTTP: available=%v err=%v hits=%d->%d", available, err, before, hits.Load())
	}
}

func TestConfigCheckUpdatesDefault(t *testing.T) {
	var cfg Config
	if !cfg.CheckUpdatesOnStartup() {
		t.Fatal("CheckUpdatesOnStartup must default to true")
	}
	cfg.DisableUpdateCheck = true
	if cfg.CheckUpdatesOnStartup() {
		t.Fatal("CheckUpdatesOnStartup must return false when DisableUpdateCheck is true")
	}
}
