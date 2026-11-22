package syncclient

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"bsl-sync-client/projectindex"
)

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
	files, _, err := before.scanLocal(ctx, id, rootID, root, nil, nil, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.bind(ctx, id, owner, rootID); err != nil {
		t.Fatal(err)
	}
	changes, _ := compare(files, nil)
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
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	// This new path sorts before the durable plan. It must not replace it.
	write("a.bsl")

	reopened, err := OpenDatabase(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	index, err := reopened.localIndex(ctx, id, rootID)
	if err != nil || len(index) != 3 || index["d.bsl"].Stamp == "" {
		t.Fatalf("local index after restart: %v, %v", index, err)
	}
	engine := NewEngine(config, reopened, nil, projectindex.FolderID, nil)
	engine.hub = api{base: config.Hub, http: server.Client(), tokens: fixtureToken{}}
	var messages []string
	progress, _, _, err := engine.cycle(ctx, project, &scanState{}, nil, nil, true, "", t.Logf, func(p Progress) {
		messages = append(messages, p.Message)
	})
	if err != nil || progress.Revision != 3 {
		t.Fatalf("resume: %+v, %v", progress, err)
	}
	if !slices.Contains(messages, "Сверка локального индекса…") || !slices.Contains(messages, "Выгрузка на BSL Hub [1/4]") {
		t.Fatalf("wrong startup progress: %v", messages)
	}
	// Reading handlers have returned by here; stop the server before inspecting
	// the captured requests.
	server.Close()
	if !slices.Equal(requests, []string{"d.bsl", "a.bsl"}) {
		t.Fatalf("replayed uploads = %v", requests)
	}
}
