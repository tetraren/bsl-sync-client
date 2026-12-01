package syncclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"bsl-sync-client/projectindex"
)

func TestTransferMismatchRequestsLocalReconciliation(t *testing.T) {
	for _, action := range []string{"add", "delete"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			project := Project{Name: "sample", Folder: t.TempDir()}
			config := Config{}
			db, err := OpenDatabase(filepath.Join(t.TempDir(), "sync.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			engine := NewEngine(config, db, nil, projectindex.FolderID, nil)
			name := filepath.Join(project.Folder, "module.bsl")
			if err := os.WriteFile(name, []byte("before"), 0600); err != nil {
				t.Fatal(err)
			}
			cache := scanState{localOnly: true}
			if _, _, _, err := engine.cycle(ctx, project, &cache, nil, nil, false, "", nil, nil); err != nil {
				t.Fatal(err)
			}
			id := bindingID(config, project)
			if err := db.bind(ctx, id, fixtureOwner, cache.rootID); err != nil {
				t.Fatal(err)
			}
			changes, _ := compare(cache.files, nil)
			if err := os.Remove(name); err != nil {
				t.Fatal(err)
			}
			remote := status{Project: project.Name, Owner: fixtureOwner, SyncState: "ready"}
			if action == "delete" {
				// Acknowledge the old file, observe its deletion, then restore
				// it behind the client's back before the delete can commit.
				remote.Revision, remote.LastPlanID = 1, strings.Repeat("a", 64)
				if err := db.prepare(ctx, id, remote.LastPlanID, 0, changes); err != nil {
					t.Fatal(err)
				}
				state, err := db.read(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				if err := db.acknowledge(ctx, id, &state, remote); err != nil {
					t.Fatal(err)
				}
				if _, _, _, err := engine.cycle(ctx, project, &cache, nil, nil, true, "", nil, nil); err != nil {
					t.Fatal(err)
				}
				_, missing := compare(cache.files, state.files)
				cache.missing, cache.since = deletionFingerprint(missing), time.Now().Add(-time.Minute)
				if err := os.WriteFile(name, []byte("back"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/status":
					_ = json.NewEncoder(w).Encode(remote)
				case "/v1/plan":
					p := plan{ID: strings.Repeat("b", 64)}
					if action == "add" {
						p.Upload = []string{"module.bsl"}
					}
					_ = json.NewEncoder(w).Encode(p)
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					w.WriteHeader(400)
				}
			}))
			defer server.Close()
			engine.hub = api{server.URL, server.Client(), fixtureToken{}}
			cache.binding, cache.localOnly = nil, false
			_, _, _, err = engine.cycle(ctx, project, &cache, nil, nil, false, cache.missing, t.Logf, nil)
			if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, errUnstable) {
				t.Fatalf("expected mismatch for %s: %v", action, err)
			}
			s, err := db.indexState(ctx, id)
			if err != nil || s.ready || !s.verify {
				t.Fatalf("mismatch did not persist: %+v, %v", s, err)
			}
		})
	}
}

func TestRestartReconcilesOnlyUnfinishedLocalWork(t *testing.T) {
	ctx := t.Context()
	project := Project{Name: "sample", Folder: t.TempDir()}
	config := Config{}
	db, err := OpenDatabase(filepath.Join(t.TempDir(), "sync.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	engine := NewEngine(config, db, nil, projectindex.FolderID, nil)
	id := bindingID(config, project)
	run := func(cache *scanState, wantScan bool) {
		t.Helper()
		scans := 0
		_, _, _, err := engine.cycle(ctx, project, cache, nil, nil, false, "", nil, func(p Progress) {
			if p.Message == "Подготовка локального индекса…" {
				scans++
			}
		})
		if err != nil || scans > 1 || (scans == 1) != wantScan {
			t.Fatalf("scan count %d, want scan %v: %v", scans, wantScan, err)
		}
	}
	fresh := func() *scanState { return &scanState{localOnly: true} }
	run(fresh(), true) // An empty repository also has a complete index.
	run(fresh(), false)

	// Deliver a Windows notification, then close before the debounce timer.
	watchCtx, cancel := context.WithCancel(ctx)
	notes := engine.projectChanges(watchCtx, project)
	_, stop, recursive := engine.watchProject(watchCtx, project, notes, make(chan struct{}, 1))
	if !recursive {
		cancel()
		stop()
		t.Fatal("recursive watcher unavailable")
	}
	err = os.WriteFile(filepath.Join(project.Folder, "a.bsl"), []byte("first"), 0600)
	cancel()
	stop()
	if err != nil {
		t.Fatal(err)
	}
	s, err := db.indexState(ctx, id)
	if err != nil || s.ready {
		t.Fatalf("notification lost at shutdown: %+v, %v", s, err)
	}
	cache := fresh()
	run(cache, true)
	if cache.files["a.bsl"].Size != 5 {
		t.Fatal("reconciliation did not register a.bsl")
	}
	run(fresh(), false)

	// Simulate an offline edit. A manual request survives restart and uses
	// exactly one pass, including deletion of stale cache rows.
	if err := os.Remove(filepath.Join(project.Folder, "a.bsl")); err != nil {
		t.Fatal(err)
	}
	if err := db.RequestFullCheck(ctx, config, project); err != nil {
		t.Fatal(err)
	}
	run(fresh(), true)
	cache = fresh()
	run(cache, false)
	if len(cache.files) != 0 {
		t.Fatalf("stale manifest after full check: %v", cache.files)
	}

	// A check requested during a scan must survive that scan's commit.
	notes = engine.projectChanges(ctx, project)
	notes.mark("pending.bsl")
	taken, _, _, err := notes.take(ctx, db, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.RequestFullCheck(ctx, config, project); err != nil {
		t.Fatal(err)
	}
	if err := db.commitIndex(ctx, id, cache.rootID, taken.epoch, nil, nil); err != nil {
		t.Fatal(err)
	}
	run(fresh(), true)
	run(fresh(), false)
}

func TestRestartReusesLocalIndexAndResumesOriginalPlan(t *testing.T) {
	ctx := t.Context()
	temp := t.TempDir()
	folder := filepath.Join(temp, "src")
	if err := os.Mkdir(folder, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(folder, name), []byte("// "+name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"b.bsl", "c.bsl", "d.bsl"} {
		write(name)
	}
	root, rootID, err := openFolder(folder, projectindex.FolderID)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	const owner = "54efe865-c7b1-4285-85ca-9a83ac24022f"
	project := Project{Name: "sample", Folder: folder}
	first := fmt.Sprintf("%064x", 1)
	pending := fmt.Sprintf("%064x", 2)
	var revision int64 = 1
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /sync/v1/status":
			_ = json.NewEncoder(w).Encode(status{Project: project.Name, Owner: owner, Revision: revision, LastPlanID: first,
				SyncState: "ready", IndexState: "ready", IndexedRevision: revision})
		case "POST /sync/v1/plan":
			var body struct {
				Base    int64        `json:"baseRevision"`
				Changes []fileChange `json:"changes"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Base != revision {
				t.Error("unexpected base revision")
			}
			var names []string
			for _, change := range body.Changes {
				names = append(names, change.Path)
			}
			want, missing := []string{"c.bsl", "d.bsl"}, "d.bsl"
			if revision == 2 {
				want, missing = []string{"a.bsl"}, "a.bsl"
			}
			if !slices.Equal(names, want) {
				t.Errorf("plan = %v, want %v", names, want)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(plan{ID: fmt.Sprintf("%064x", revision+1), Upload: []string{missing}, BatchUpload: true})
		case "PUT /sync/v1/files":
			requests = append(requests, r.URL.Query().Get("path"))
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusNoContent)
		case "POST /sync/v1/commit":
			revision++
			_ = json.NewEncoder(w).Encode(status{Project: project.Name, Owner: owner, Revision: revision,
				LastPlanID: fmt.Sprintf("%064x", revision), SyncState: "ready", IndexState: "ready", IndexedRevision: revision})
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	config := Config{Hub: server.URL + "/sync"}
	id := bindingID(config, project)
	dbPath := filepath.Join(temp, "sync.db")
	db, err := OpenDatabase(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	before := NewEngine(config, db, nil, projectindex.FolderID, nil)
	local := scanState{localOnly: true}
	if _, _, _, err := before.cycle(ctx, project, &local, nil, nil, false, "", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.bind(ctx, id, owner, rootID); err != nil {
		t.Fatal(err)
	}
	changes, _ := compare(local.files, nil)
	if err := db.prepare(ctx, id, first, 0, changes[:1]); err != nil {
		t.Fatal(err)
	}
	state, err := db.read(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.acknowledge(ctx, id, &state, status{Owner: owner, Revision: 1, LastPlanID: first}); err != nil {
		t.Fatal(err)
	}
	if err := db.prepare(ctx, id, pending, 1, changes[1:]); err != nil {
		t.Fatal(err)
	}
	// This new path sorts before the durable plan. Register the notification
	// locally, then quit before the file can be sent.
	write("a.bsl")
	local.notes = before.projectChanges(ctx, project)
	local.notes.mark("a.bsl")
	if _, _, _, err := before.cycle(ctx, project, &local, nil, nil, false, "", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := OpenDatabase(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	index, err := reopened.localIndex(ctx, id, rootID)
	if err != nil || len(index) != 4 || index["d.bsl"].Stamp == "" {
		t.Fatalf("local index after restart: %v, %v", index, err)
	}
	engine := NewEngine(config, reopened, nil, projectindex.FolderID, nil)
	engine.hub = api{base: config.Hub, http: server.Client(), tokens: fixtureToken{}}
	var messages []string
	progress, _, _, err := engine.cycle(ctx, project, &scanState{}, nil, nil, false, "", t.Logf, func(p Progress) {
		messages = append(messages, p.Message)
	})
	if err != nil || progress.Revision != 3 {
		t.Fatalf("resume: %+v, %v", progress, err)
	}
	if slices.Contains(messages, "Подготовка локального индекса…") || !slices.Contains(messages, "Выгрузка на BSL Hub [1/4]") {
		t.Fatalf("wrong startup progress: %v", messages)
	}
	// Reading handlers have returned by here; stop the server before inspecting
	// the captured requests.
	server.Close()
	if !slices.Equal(requests, []string{"d.bsl", "a.bsl"}) {
		t.Fatalf("replayed uploads = %v", requests)
	}
}
