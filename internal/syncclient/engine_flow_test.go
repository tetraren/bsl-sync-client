package syncclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

type fixtureToken struct{}

func TestIndexBudgetStatusKeepsAcceptedRevision(t *testing.T) {
	for _, state := range []string{"unknown", "waiting_memory", "insufficient_memory", "metrics_unavailable", "index_interrupted", "evicted"} {
		s := status{Revision: 2, IndexedRevision: 1, IndexState: state}
		p := progressFrom(s)
		if !needsIndexStatus(s) || p.Message == "" || p.Message == "Синхронизировано" || p.Revision != 2 || p.IndexState != state {
			t.Errorf("unexpected client status for %q: %+v", state, p)
		}
	}
}

func TestProgressShowsPublicationAndIndexSeparately(t *testing.T) {
	ready := status{Revision: 698, PublishedRevision: 698, IndexedRevision: 698, PublicationState: "ready", IndexState: "ready"}
	if p := progressFrom(ready); p.Message != "Синхронизировано" || p.Revision != 698 {
		t.Fatalf("unexpected completed status: %+v", p)
	}
	s := status{Revision: 698, PublishedRevision: 202, IndexedRevision: 202, PublicationState: "pending", IndexState: "pending"}
	p := progressFrom(s)
	if !strings.Contains(p.Message, "Ожидается публикация") || !strings.Contains(p.Message, "принято 698, опубликовано 202, индексировано 202") {
		t.Fatal(p.Message)
	}
	s.PublishedRevision, s.PublicationState, s.IndexState = 698, "ready", "waiting_memory"
	p = progressFrom(s)
	if p.indexError != "" || !strings.Contains(p.Message, "памяти") || !strings.Contains(p.Message, "опубликовано 698, индексировано 202") {
		t.Fatal(p.Message)
	}
	s.IndexState, s.Indexing = "pending", true
	if p := progressFrom(s); !strings.Contains(p.Message, "индексирует ревизию 698") || !needsIndexStatus(s) {
		t.Fatal(p)
	}
	s.IndexState, s.Indexing = "error", false
	s.IndexRetryAt = time.Now().Add(20 * time.Second)
	s.IndexFailures = []indexFailure{{ID: 2, Revision: 698, Reason: "out_of_memory"}}
	if p := progressFrom(s); p.indexError != "" || !strings.Contains(p.Message, "исчерпал память") || !strings.Contains(p.Message, "Следующая попытка") {
		t.Fatal(p)
	}
}

func (fixtureToken) Access(context.Context) (string, error) { return "fixture", nil }
func (fixtureToken) Invalidate(string)                      {}

func TestWatcherSkipsUnchangedFilesAndReportsEachTransfer(t *testing.T) {
	t.Run("old Hub", func(t *testing.T) { testWatcherTransfer(t, false, 0) })
	t.Run("batch Hub", func(t *testing.T) { testWatcherTransfer(t, true, 0) })
	t.Run("wider batch Hub", func(t *testing.T) { testWatcherTransfer(t, true, maxBatchFileSize) })
}

func testWatcherTransfer(t *testing.T, batchUpload bool, advertisedLimit int64) {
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
	var wireBytes int64
	var pending map[string]fileChange
	var planID string
	owner := "54efe865-c7b1-4285-85ca-9a83ac24022f"
	project := Project{Name: "sample", Folder: repo}
	bulkProgress := make(chan struct{}, 1)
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
			if revision == 2 {
				// Hold the last two files until a UI report arrives for the first 128.
				select {
				case <-bulkProgress:
				case <-r.Context().Done():
					return
				}
			}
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
			batch := plan{ID: planID, BatchUpload: batchUpload, BatchMaxFileBytes: advertisedLimit}
			pending = make(map[string]fileChange, len(update.Changes))
			for _, change := range update.Changes {
				batch.Upload = append(batch.Upload, change.Path)
				pending[change.Path] = change
			}
			jsonReply(batch)
		case "PUT /sync/v1/files":
			if _, err := io.Copy(io.Discard, r.Body); err != nil || r.Header.Get("Content-Encoding") != "zstd" {
				t.Error("expected compressed upload")
			}
			uploaded++
			puts++
			wireBytes += r.ContentLength
			w.WriteHeader(http.StatusNoContent)
		case "PUT /sync/v1/batch":
			if !batchUpload || r.Header.Get("Content-Encoding") != "zstd" || r.URL.Query().Get("planId") != planID {
				t.Error("unexpected batch upload")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			count, err := verifyBatch(r.Body, pending)
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			uploaded += count
			puts++
			wireBytes += r.ContentLength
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
		var started time.Time
		engine.RunProject(ctx, project, checks, func(p Progress) {
			switch p.Message {
			case "Выгрузка на BSL Hub [0/130]":
				started = time.Now()
			case "Выгрузка на BSL Hub [128/130]":
				if started.IsZero() || time.Since(started) < cfg.CheckInterval() {
					t.Error("upload counter updated before the check interval")
				}
				bulkProgress <- struct{}{}
			}
			reports <- p
		}, func(_ time.Time, message string) {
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
	awaitReport := func(doneRevision int64, stages ...string) {
		t.Helper()
		for {
			select {
			case p := <-reports:
				message := p.Message
				if message == "Сверка локального индекса…" {
					message = "Индексация файлов…"
				}
				if len(stages) > 0 && message == stages[0] {
					stages = stages[1:]
				}
				if p.Message == "Синхронизировано" && p.Revision == doneRevision {
					if len(stages) > 0 {
						t.Fatalf("missing progress stages: %v", stages)
					}
					return
				}
			case <-ctx.Done():
				t.Fatal("sync did not report its result")
			}
		}
	}
	wantEvent("Начало синхронизации [sample] 1 файл...")
	wantEvent("Синхронизировано [sample] 1 файл")
	awaitReport(1, "Индексация файлов…", "Выгрузка на BSL Hub [0/1]")

	lock.Lock()
	initialCalls := calls
	lock.Unlock()
	if err := os.WriteFile(module, content, 0600); err != nil {
		t.Fatal(err)
	}
	// The manual control pass must also stay local for unchanged contents.
	checks <- Check{}
	awaitReport(1)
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
	sourceBytes := len(content)
	largeModule := bytes.Repeat(content, 4096)
	for i := range 130 {
		moduleBytes := content
		if advertisedLimit > 0 && i < 2 {
			moduleBytes = largeModule
		}
		sourceBytes += len(moduleBytes)
		if err := os.WriteFile(filepath.Join(added, fmt.Sprintf("Module%d.bsl", i)), moduleBytes, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Rename(added, filepath.Join(repo, "NewModules")); err != nil {
		t.Fatal(err)
	}
	// The Windows notification should drive the bulk transfer without a manual check.
	wantEvent("Начало синхронизации [sample] 130 файлов...")
	if !batchUpload {
		wantEvent("Режим передачи [sample] — Hub не объявил поддержку пакетов, файлы отправляются по одному")
	}
	wantEvent("Синхронизировано [sample] 130 файлов")
	awaitReport(3, "Индексация файлов…", "Выгрузка на BSL Hub [0/130]", "Выгрузка на BSL Hub [128/130]")
	if batchUpload {
		wantEvent("Загрузки [sample] — пакетных 2, пофайловых 0")
	} else {
		wantEvent("Загрузки [sample] — пакетных 0, пофайловых 130")
	}
	lock.Lock()
	gotRevision, gotPuts, gotBytes := revision, puts, wireBytes
	lock.Unlock()
	wantPuts := 131
	if batchUpload {
		wantPuts = 3 // One single-file upload, then a group of 128 and a group of 2.
	}
	if gotRevision != 3 || gotPuts != wantPuts {
		t.Fatalf("expected 3 revisions with %d total uploads; got %d revisions, %d uploads", wantPuts, gotRevision, gotPuts)
	}
	t.Logf("%d upload requests, %d bytes of zstd bodies for %d uncompressed bytes", gotPuts, gotBytes, sourceBytes)
}

func verifyBatch(body io.Reader, pending map[string]fileChange) (int, error) {
	decoder, err := zstd.NewReader(body)
	if err != nil {
		return 0, err
	}
	defer decoder.Close()
	var header [6]byte
	if _, err := io.ReadFull(decoder, header[:]); err != nil || string(header[:4]) != "BSL1" {
		return 0, fmt.Errorf("invalid batch header: %v", err)
	}
	count := int(binary.BigEndian.Uint16(header[4:]))
	for range count {
		if _, err := io.ReadFull(decoder, header[:]); err != nil {
			return 0, err
		}
		name := make([]byte, binary.BigEndian.Uint16(header[:2]))
		size := int64(binary.BigEndian.Uint32(header[2:]))
		if _, err := io.ReadFull(decoder, name); err != nil {
			return 0, err
		}
		change, ok := pending[string(name)]
		if !ok || size != change.Size {
			return 0, fmt.Errorf("unexpected entry %s", name)
		}
		hash := sha256.New()
		if _, err := io.CopyN(hash, decoder, size); err != nil {
			return 0, err
		}
		if fmt.Sprintf("%x", hash.Sum(nil)) != change.SHA256 {
			return 0, fmt.Errorf("invalid content for %s", name)
		}
		delete(pending, string(name))
	}
	if _, err := io.ReadFull(decoder, header[:1]); err != io.EOF {
		return 0, fmt.Errorf("unexpected batch suffix: %v", err)
	}
	return count, nil
}

func TestIndexFailurePollsWithoutRescanningOrRepeatingError(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	folder := t.TempDir()
	dataDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(folder, "Module.bsl"), []byte("// source"), 0600); err != nil {
		t.Fatal(err)
	}
	project := Project{Name: "sample", Folder: folder}
	const owner = "54efe865-c7b1-4285-85ca-9a83ac24022f"
	planID := strings.Repeat("a", 64)
	var lock sync.Mutex
	var polls int
	var committed bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lock.Lock()
		defer lock.Unlock()
		w.Header().Set("Content-Type", "application/json")
		reply := func(s status) {
			s.Project, s.Owner, s.SyncState = project.Name, owner, "ready"
			_ = json.NewEncoder(w).Encode(s)
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /sync/v1/status":
			if !committed {
				w.WriteHeader(404)
				return
			}
			polls++
			state := "insufficient_memory"
			var history []indexFailure
			if polls >= 3 {
				// Both retries failed between polls. A later ready response repeats the receipts.
				at := time.Now().UTC()
				history = []indexFailure{{1, 1, at.Add(-time.Minute), "out_of_memory"}, {2, 1, at, "out_of_memory"}}
			}
			if polls == 2 {
				state = "pending"
			}
			if polls == 4 {
				reply(status{Revision: 1, IndexedRevision: 1, IndexState: "ready", IndexFailures: history})
				return
			}
			reply(status{Revision: 1, IndexState: state, AnalyzerMemoryLimitBytes: 1536 << 20, IndexFailures: history})
		case "POST /sync/v1/projects":
			reply(status{IndexState: "empty"})
		case "POST /sync/v1/plan":
			_ = json.NewEncoder(w).Encode(plan{ID: planID, Upload: []string{"Module.bsl"}})
		case "PUT /sync/v1/files":
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(204)
		case "POST /sync/v1/commit":
			committed = true
			reply(status{Revision: 1, LastPlanID: planID, IndexState: "metrics_unavailable"})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(400)
		}
	}))
	defer server.Close()

	db, err := OpenDatabase(filepath.Join(dataDir, "sync.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var log bytes.Buffer
	cfg := Config{Hub: server.URL + "/sync", CheckSeconds: 1}
	engine := NewEngine(cfg, db, nil, func(*os.Root) (string, error) { return "fixture-folder", nil }, slog.New(slog.NewTextHandler(&log, nil)))
	engine.hub = api{base: cfg.Hub, http: server.Client(), tokens: fixtureToken{}}
	reports := make(chan Progress, 32)
	var journal []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		engine.RunProject(ctx, project, nil, func(p Progress) { reports <- p }, func(_ time.Time, message string) {
			journal = append(journal, message)
		})
	}()
	defer func() { cancel(); <-done }()
	accepted := false
	for {
		select {
		case p := <-reports:
			if p.IndexState == "metrics_unavailable" && p.Message == "Файлы отправлены, Hub ожидает подтверждение от BSL LS" {
				accepted = true
			}
			if accepted && strings.Contains(p.Message, "локального индекса") {
				t.Fatalf("index polling unexpectedly began a local scan: %s", p.Message)
			}
			if p.IndexState == "ready" && p.Revision == 1 {
				cancel()
				<-done
				if !accepted {
					t.Fatal("new confirmation message was missing")
				}
				output := strings.Join(journal, " ")
				for _, got := range []string{output, log.String()} {
					if strings.Count(got, "исчерпал память") != 2 {
						t.Fatalf("missing or duplicated retry failures: %s", got)
					}
					if strings.Count(got, "недостаточно памяти") != 1 || !strings.Contains(got, "1,5 ГиБ") {
						t.Fatalf("unexpected error log: %s", got)
					}
				}
				return
			}
		case <-ctx.Done():
			t.Fatal("index did not recover")
		}
	}
}
