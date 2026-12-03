package syncclient

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRemovalErrorsKeepBindingUntilLocalConfirmation(t *testing.T) {
	for _, code := range []int{409, 403, 503} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			ctx := t.Context()
			p := Project{Name: "sample", Folder: filepath.Join(t.TempDir(), "missing")}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /sync/v1/status":
					if r.URL.Query().Get("intent") != "remove" {
						t.Error("missing removal intent")
					}
					http.Error(w, "unknown sync project", 404)
				case "DELETE /sync/v1/projects":
					if r.URL.Query().Get("version") != "absent" || r.URL.Query().Get("owner") != fixtureOwner {
						t.Error("missing precondition")
					}
					http.Error(w, http.StatusText(code), code)
				default:
					t.Errorf("unexpected request %v", r.URL)
					w.WriteHeader(500)
				}
			}))
			defer server.Close()
			cfg := Config{Hub: server.URL + "/sync"}
			id := bindingID(cfg, p)
			db, err := OpenDatabase(filepath.Join(t.TempDir(), "sync.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err = db.bind(ctx, id, fixtureOwner, "old-folder"); err != nil {
				t.Fatal(err)
			}
			auth := &OAuth{token: oauthToken{Access: "fixture", Expiry: time.Now().Add(time.Hour)}}
			marker, err := PrepareRemoval(ctx, cfg, auth, db, p)
			if err != nil {
				t.Fatal(err)
			}
			p.Removal = &marker
			if err = RemoveProject(ctx, cfg, auth, db, p); !hasCode(err, code) {
				t.Fatalf("lost server error: %v", err)
			}
			if _, err = db.read(ctx, id); err != nil {
				t.Fatal("binding lost before confirmation", err)
			}
			fresh := Project{Name: p.Name, Folder: p.Folder, Registration: "new-registration"}
			if _, err = db.read(ctx, bindingID(cfg, fresh)); !errors.Is(err, sql.ErrNoRows) {
				t.Fatal("re-added name inherited old binding", err)
			}
			if err = db.ForgetProject(ctx, cfg, p); err != nil {
				t.Fatal(err)
			}
			if _, err = db.read(ctx, id); !errors.Is(err, sql.ErrNoRows) {
				t.Fatal("binding survived local removal", err)
			}
		})
	}
}

func TestRemovalWaitsForInProgressDeletionAndCleansBinding(t *testing.T) {
	prevPoll := removalPollInterval
	removalPollInterval = 10 * time.Millisecond
	t.Cleanup(func() { removalPollInterval = prevPoll })

	ctx := t.Context()
	version := strings.Repeat("b", 64)
	p := Project{Name: "erp-srv", Folder: filepath.Join(t.TempDir(), "erp")}
	var statusPolls atomic.Int32
	var deleteCalls atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /sync/v1/status":
			n := statusPolls.Add(1)
			if n == 1 {
				// PrepareRemoval
				_ = json.NewEncoder(w).Encode(status{
					Project: p.Name, Owner: fixtureOwner, Version: version,
					SyncState: "ready", PublicationState: "ready", IndexState: "ready",
				})
				return
			}
			if n <= 3 {
				// Background removal still running on server
				_ = json.NewEncoder(w).Encode(status{
					Project: p.Name, Owner: fixtureOwner, Version: version,
					SyncState: "deleting", PublicationState: "deleting", IndexState: "empty",
				})
				return
			}
			// Deletion completed on server
			http.Error(w, "unknown sync project", http.StatusNotFound)
		case "DELETE /sync/v1/projects":
			n := deleteCalls.Add(1)
			if n == 1 {
				http.Error(w, "project deletion is in progress", http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer server.Close()

	cfg := Config{Hub: server.URL + "/sync"}
	id := bindingID(cfg, p)
	db, err := OpenDatabase(filepath.Join(t.TempDir(), "sync.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.bind(ctx, id, fixtureOwner, "folder-id"); err != nil {
		t.Fatal(err)
	}
	auth := &OAuth{token: oauthToken{Access: "fixture", Expiry: time.Now().Add(time.Hour)}}
	marker, err := PrepareRemoval(ctx, cfg, auth, db, p)
	if err != nil {
		t.Fatal(err)
	}
	p.Removal = &marker

	var progressUpdates atomic.Int32
	err = RemoveProjectWithProgress(ctx, cfg, auth, db, p, func(progress RemovalProgress) {
		if progress.InProgress {
			progressUpdates.Add(1)
		}
	})
	if err != nil {
		t.Fatalf("expected clean completion after in-progress deletion, got: %v", err)
	}
	if progressUpdates.Load() == 0 {
		t.Fatal("expected at least one in-progress callback")
	}
	if deleteCalls.Load() != 2 {
		t.Fatalf("deleteCalls = %d, want 2", deleteCalls.Load())
	}
	if _, err := db.read(ctx, id); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("binding survived completed removal: %v", err)
	}
}

func TestRemovalToleratesBriefTransientPollErrorThenCompletes(t *testing.T) {
	prevPoll := removalPollInterval
	removalPollInterval = 10 * time.Millisecond
	t.Cleanup(func() { removalPollInterval = prevPoll })

	ctx := t.Context()
	version := strings.Repeat("c", 64)
	p := Project{
		Name:    "erp-srv",
		Folder:  filepath.Join(t.TempDir(), "erp"),
		Removal: &Removal{Version: version, Owner: fixtureOwner},
	}
	var statusPolls atomic.Int32
	var deleteCalls atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /sync/v1/status":
			n := statusPolls.Add(1)
			switch n {
			case 1:
				http.Error(w, "Bad Gateway", http.StatusBadGateway)
			case 2:
				_ = json.NewEncoder(w).Encode(status{
					Project: p.Name, Owner: fixtureOwner, Version: version,
					SyncState: "deleting", PublicationState: "deleting", IndexState: "empty",
				})
			default:
				http.Error(w, "unknown sync project", http.StatusNotFound)
			}
		case "DELETE /sync/v1/projects":
			if deleteCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer server.Close()

	cfg := Config{Hub: server.URL + "/sync"}
	p.Removal.Hub = cfg.Hub
	id := bindingID(cfg, p)
	db, err := OpenDatabase(filepath.Join(t.TempDir(), "sync.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.bind(ctx, id, fixtureOwner, "folder-id"); err != nil {
		t.Fatal(err)
	}
	auth := &OAuth{token: oauthToken{Access: "fixture", Expiry: time.Now().Add(time.Hour)}}

	if err := RemoveProject(ctx, cfg, auth, db, p); err != nil {
		t.Fatalf("expected recovery after transient 502, got: %v", err)
	}
	if _, err := db.read(ctx, id); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("binding survived completed removal: %v", err)
	}
}

func TestRemovalSurfacesRealErrorDuringInProgressWait(t *testing.T) {
	prevPoll := removalPollInterval
	removalPollInterval = 10 * time.Millisecond
	t.Cleanup(func() { removalPollInterval = prevPoll })

	ctx := t.Context()
	version := strings.Repeat("d", 64)
	p := Project{
		Name:    "erp-srv",
		Folder:  filepath.Join(t.TempDir(), "erp"),
		Removal: &Removal{Version: version, Owner: fixtureOwner},
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "DELETE /sync/v1/projects":
			http.Error(w, "project deletion is in progress", http.StatusServiceUnavailable)
		case "GET /sync/v1/status":
			http.Error(w, "forbidden", http.StatusForbidden)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer server.Close()

	cfg := Config{Hub: server.URL + "/sync"}
	p.Removal.Hub = cfg.Hub
	id := bindingID(cfg, p)
	db, err := OpenDatabase(filepath.Join(t.TempDir(), "sync.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.bind(ctx, id, fixtureOwner, "folder-id"); err != nil {
		t.Fatal(err)
	}
	auth := &OAuth{token: oauthToken{Access: "fixture", Expiry: time.Now().Add(time.Hour)}}

	err = RemoveProject(ctx, cfg, auth, db, p)
	if !hasCode(err, http.StatusForbidden) {
		t.Fatalf("expected 403 error, got: %v", err)
	}
	if _, err := db.read(ctx, id); err != nil {
		t.Fatalf("binding must be kept on real error until explicit local cleanup: %v", err)
	}
}

func TestRemovalTimeoutDuringStuckDeletion(t *testing.T) {
	prevPoll := removalPollInterval
	prevTimeout := removalWaitTimeout
	removalPollInterval = 10 * time.Millisecond
	removalWaitTimeout = 45 * time.Millisecond
	t.Cleanup(func() {
		removalPollInterval = prevPoll
		removalWaitTimeout = prevTimeout
	})

	ctx := t.Context()
	version := strings.Repeat("e", 64)
	p := Project{
		Name:    "erp-srv",
		Folder:  filepath.Join(t.TempDir(), "erp"),
		Removal: &Removal{Version: version, Owner: fixtureOwner},
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "DELETE /sync/v1/projects":
			http.Error(w, "project deletion is in progress", http.StatusServiceUnavailable)
		case "GET /sync/v1/status":
			_ = json.NewEncoder(w).Encode(status{
				Project: p.Name, Owner: fixtureOwner, Version: version,
				SyncState: "deleting", PublicationState: "deleting", IndexState: "empty",
			})
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer server.Close()

	cfg := Config{Hub: server.URL + "/sync"}
	p.Removal.Hub = cfg.Hub
	id := bindingID(cfg, p)
	db, err := OpenDatabase(filepath.Join(t.TempDir(), "sync.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.bind(ctx, id, fixtureOwner, "folder-id"); err != nil {
		t.Fatal(err)
	}
	auth := &OAuth{token: oauthToken{Access: "fixture", Expiry: time.Now().Add(time.Hour)}}

	err = RemoveProject(ctx, cfg, auth, db, p)
	if !errors.Is(err, ErrRemovalTimeout) {
		t.Fatalf("expected ErrRemovalTimeout, got: %v", err)
	}
	if _, err := db.read(ctx, id); err != nil {
		t.Fatalf("binding must be kept on timeout: %v", err)
	}
}
