package syncclient

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type fixtureToken struct{}

func TestIndexBudgetStatusKeepsAcceptedRevision(t *testing.T) {
	for _, state := range []string{"waiting_memory", "insufficient_memory", "metrics_unavailable", "index_interrupted", "evicted"} {
		s := status{Revision: 2, IndexedRevision: 1, IndexState: state}
		p := progressFrom(s)
		if !needsIndexStatus(s) || p.Message == "Синхронизировано" || p.Revision != 2 || p.IndexState != state {
			t.Errorf("unexpected client status for %q: %+v", state, p)
		}
	}
}

func (fixtureToken) Access(context.Context) (string, error) { return "fixture", nil }
func (fixtureToken) Invalidate(string)                      {}

func TestWatcherSkipsUnchangedFilesAndReportsEachTransfer(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	temp := t.TempDir()
	repo := filepath.Join(temp, "src")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	module := filepath.Join(repo, "Module.bsl")
	content := []byte("Процедура Проба()\nКонецПроцедуры\n")
	if err := os.WriteFile(module, content, 0600); err != nil {
		t.Fatal(err)
	}

	var lock sync.Mutex
	var revision int64
	var planned, uploaded, calls, puts int
	var planID string
	owner := "54efe865-c7b1-4285-85ca-9a83ac24022f"
	project := Project{Name: "sample", Folder: repo}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lock.Lock()
		defer lock.Unlock()
		calls++
		jsonReply := func(data any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(data)
		}
		statusReply := func() {
			jsonReply(status{Project: project.Name, Owner: owner, Revision: revision, LastPlanID: planID,
				SyncState: "ready", IndexState: "ready", IndexedRevision: revision})
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /sync/v1/status":
			statusReply()
		case "POST /sync/v1/plan":
			var update struct {
				Base    int64        `json:"baseRevision"`
				Changes []fileChange `json:"changes"`
			}
			if err := json.NewDecoder(r.Body).Decode(&update); err != nil || update.Base != revision {
				t.Error("invalid plan request")
				w.WriteHeader(http.StatusConflict)
				return
			}
			planID = fmt.Sprintf("%064x", revision+1)
			planned, uploaded = len(update.Changes), 0
			batch := plan{ID: planID}
			for _, change := range update.Changes {
				batch.Upload = append(batch.Upload, change.Path)
			}
			jsonReply(batch)
		case "PUT /sync/v1/files":
			if _, err := io.Copy(io.Discard, r.Body); err != nil || r.Header.Get("Content-Encoding") != "zstd" {
				t.Error("expected compressed upload")
			}
			uploaded++
			puts++
			w.WriteHeader(http.StatusNoContent)
		case "POST /sync/v1/commit":
			if planned == 0 || uploaded != planned {
				t.Error("commit without its uploaded files")
			}
			// Revision 0 is the initial single file. Revisions 1 and 2 are the
			// first and last batches of the subsequent 130-file change.
			wantHint := ""
			if revision == 1 {
				wantHint = "1"
			}
			if got := r.URL.Query().Get("more"); got != wantHint {
				t.Errorf("commit after revision %d: more=%q, want %q", revision, got, wantHint)
			}
			revision++
			statusReply()
		default:
			t.Errorf("unexpected call: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()

	store, err := OpenDatabase(filepath.Join(temp, "sync.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := Config{Hub: server.URL + "/sync", CheckSeconds: 1}
	engine := NewEngine(cfg, store, nil, func(*os.Root) (string, error) { return "fixture-folder", nil }, nil)
	engine.hub = api{base: cfg.Hub, http: server.Client(), tokens: fixtureToken{}}
	events := make(chan string, 16)
	reports := make(chan Progress, 16)
	checks := make(chan Check, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		engine.RunProject(ctx, project, checks, func(p Progress) { reports <- p }, func(_ time.Time, message string) {
			events <- message
		})
	}()
	defer func() { cancel(); <-done }()

	wantEvent := func(want string) {
		t.Helper()
		select {
		case event := <-events:
			if event != want {
				t.Fatalf("got %q, want %q", event, want)
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %q", want)
		}
	}
	awaitReport := func() {
		t.Helper()
		select {
		case p := <-reports:
			if p.Message != "Синхронизировано" {
				t.Fatalf("unexpected progress: %+v", p)
			}
		case <-ctx.Done():
			t.Fatal("sync did not report its result")
		}
	}
	wantEvent("Начало синхронизации [sample] 1 файл...")
	wantEvent("Синхронизировано [sample] 1 файл")
	awaitReport()

	lock.Lock()
	initialCalls := calls
	lock.Unlock()
	if err := os.WriteFile(module, content, 0600); err != nil {
		t.Fatal(err)
	}
	// The manual control pass must also stay local for unchanged contents.
	checks <- Check{}
	awaitReport()
	lock.Lock()
	unchanged := calls == initialCalls
	lock.Unlock()
	if !unchanged {
		t.Fatal("the unchanged file triggered requests to the Hub")
	}

	added := filepath.Join(temp, "NewModules")
	if err := os.Mkdir(added, 0700); err != nil {
		t.Fatal(err)
	}
	for i := range 130 {
		if err := os.WriteFile(filepath.Join(added, fmt.Sprintf("Module%d.bsl", i)), content, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Rename(added, filepath.Join(repo, "NewModules")); err != nil {
		t.Fatal(err)
	}
	// The Windows notification should drive the bulk transfer without a manual check.
	wantEvent("Начало синхронизации [sample] 130 файлов...")
	wantEvent("Синхронизировано [sample] 130 файлов")
	lock.Lock()
	gotRevision, gotPuts := revision, puts
	lock.Unlock()
	if gotRevision != 3 || gotPuts != 131 {
		t.Fatalf("expected 3 revisions with 131 total uploads; got %d revisions, %d uploads", gotRevision, gotPuts)
	}
}
