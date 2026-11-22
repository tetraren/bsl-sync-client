package syncclient

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const fixtureOwner = "54efe865-c7b1-4285-85ca-9a83ac24022f"

func TestMissingRootAndRelocationKeepTheAcknowledgedRevision(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	original := Project{Name: "sample", Folder: filepath.Join(dir, "old")}
	newFolder := filepath.Join(dir, "new")
	contents := []byte("Процедура Проверка()\nКонецПроцедуры\n")
	if err := os.Mkdir(newFolder, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(newFolder, "Module.bsl"), contents, 0600); err != nil {
		t.Fatal(err)
	}

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		t.Errorf("unexpected Hub request: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	config := Config{Hub: server.URL + "/sync"}
	db, err := OpenDatabase(filepath.Join(dir, "sync.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id := bindingID(config, original)
	if err := db.bind(ctx, id, fixtureOwner, "original-folder"); err != nil {
		t.Fatal(err)
	}
	changes := []batchChange{{fileChange: fileChange{Path: "Module.bsl", Action: "add",
		Size: int64(len(contents)), SHA256: fmt.Sprintf("%x", sha256.Sum256(contents))}}}
	if err := db.prepare(ctx, id, "published", 0, changes); err != nil {
		t.Fatal(err)
	}
	indexedAt := time.Now().UTC().Truncate(time.Second)
	remote := status{Project: original.Name, Owner: fixtureOwner, Revision: 1, LastPlanID: "published",
		SyncState: "ready", IndexState: "ready", IndexedRevision: 1, IndexedAt: &indexedAt}
	state, err := db.read(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.acknowledge(ctx, id, &state, remote); err != nil {
		t.Fatal(err)
	}
	if err := db.rememberStatus(ctx, id, remote); err != nil {
		t.Fatal(err)
	}
	identify := func(*os.Root) (string, error) { return "new-folder", nil }
	engine := NewEngine(config, db, nil, identify, nil)
	engine.hub = api{config.Hub, server.Client(), fixtureToken{}}
	_, missing := compare(nil, state.files)
	progress, _, _, err := engine.cycle(ctx, original, &scanState{}, nil, nil, true, deletionFingerprint(missing), t.Logf, nil)
	if !errors.Is(err, ErrFolderNotFound) || progress.Revision != remote.Revision || progress.DeleteCount != 0 {
		t.Fatalf("missing root must keep its revision without deletions: %+v, %v", progress, err)
	}

	unconfirmed := original
	unconfirmed.Folder = newFolder
	if _, _, _, err := engine.cycle(ctx, unconfirmed, &scanState{}, nil, nil, true, "", t.Logf, nil); err == nil {
		t.Fatal("a different directory was accepted without explicit relocation")
	}
	moved, err := RelocateProject(original, newFolder, identify)
	if err != nil {
		t.Fatal(err)
	}
	progress, _, _, err = engine.cycle(ctx, moved, &scanState{}, nil, nil, true, "", t.Logf, nil)
	if err != nil || progress.Revision != 1 || progress.IndexedAt == nil || !progress.IndexedAt.Equal(indexedAt) {
		t.Fatalf("relocation changed the published state: %+v, %v", progress, err)
	}
	state, err = db.read(ctx, id)
	if err != nil || state.rootID != moved.FolderID || state.owner != fixtureOwner || len(state.files) != 1 || requests.Load() != 0 {
		t.Fatalf("relocation did not preserve the original binding: %+v, %v", state, err)
	}
}

func TestDeletionDoesNotCommitIfTheRootDisappearsAfterPlanning(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	project := Project{Name: "sample", Folder: filepath.Join(dir, "source")}
	if err := os.Mkdir(project.Folder, 0700); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(project.Folder)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/sync/v1/plan" {
			t.Errorf("unexpected request after the directory disappeared: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		// Windows blocks renames while the scan handle is open. Simulate a lost volume by closing it first.
		if err := root.Close(); err != nil {
			t.Errorf("could not close fixture directory: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if err := os.Rename(project.Folder, filepath.Join(dir, "detached")); err != nil {
			t.Errorf("could not detach fixture directory: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(plan{ID: strings.Repeat("c", 64)})
	}))
	defer server.Close()
	config := Config{Hub: server.URL + "/sync"}
	db, err := OpenDatabase(filepath.Join(dir, "sync.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id := bindingID(config, project)
	if err := db.bind(ctx, id, fixtureOwner, "source-folder"); err != nil {
		t.Fatal(err)
	}
	state, err := db.read(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(config, db, nil, func(*os.Root) (string, error) { return "source-folder", nil }, nil)
	engine.hub = api{config.Hub, server.Client(), fixtureToken{}}
	changes := []batchChange{{fileChange: fileChange{Path: "Module.bsl", Action: "delete", PreviousSHA256: strings.Repeat("b", 64)}}}
	if _, err := engine.transfer(ctx, root, project, "source-folder", id, &state, changes, false, &uploadStats{}); !errors.Is(err, ErrFolderNotFound) {
		t.Fatalf("deletion must stop with a missing root error: %v", err)
	}
}

func TestRemovingProjectDoesNotRequireItsLocalFolder(t *testing.T) {
	project := Project{Name: "sample", Folder: filepath.Join(t.TempDir(), "missing")}
	version := strings.Repeat("a", 64)
	var removed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture" || r.URL.Query().Get("project") != project.Name {
			t.Error("missing project or authorization")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /sync/v1/status":
			_ = json.NewEncoder(w).Encode(status{Project: project.Name, Owner: fixtureOwner, Version: version})
		case "DELETE /sync/v1/projects":
			if r.URL.Query().Get("version") != version || r.URL.Query().Get("owner") != fixtureOwner {
				t.Error("missing owner or version precondition")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			removed.Store(true)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	config := Config{Hub: server.URL + "/sync"}
	auth := &OAuth{token: oauthToken{Access: "fixture", Expiry: time.Now().Add(time.Hour)}}
	db, err := OpenDatabase(filepath.Join(t.TempDir(), "sync.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	id := bindingID(config, project)
	if err := db.bind(ctx, id, fixtureOwner, "missing-folder"); err != nil {
		t.Fatal(err)
	}
	marker, err := PrepareRemoval(ctx, config, auth, db, project)
	if err != nil {
		t.Fatal(err)
	}
	project.Removal = &marker
	if err := RemoveProject(ctx, config, auth, db, project); err != nil {
		t.Fatal(err)
	}
	if _, err := db.read(ctx, id); !removed.Load() || !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected removal on the Hub and local binding cleanup: %v", err)
	}
}
