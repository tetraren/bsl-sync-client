package syncclient

import (
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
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
