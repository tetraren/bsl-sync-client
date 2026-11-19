package syncclient

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type labVault struct{ raw []byte }

func (v *labVault) Load() ([]byte, error) { return v.raw, nil }
func (v *labVault) Save(buf []byte) error { v.raw = append([]byte(nil), buf...); return nil }
func (v *labVault) Clear() error          { v.raw = nil; return nil }

func TestLocalCasdoorSyncWatcher(t *testing.T) {
	lab := os.Getenv("BSL_SYNC_LAB")
	if lab == "" {
		t.Skip("requires the isolated local Casdoor, Hub and BSL LS")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 95*time.Second)
	defer cancel()
	readJSON := func(name string, result any) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(lab, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, result); err != nil {
			t.Fatal(err)
		}
	}
	var cfg Config
	readJSON("sync-test.json", &cfg)
	var users []struct{ Name, Password, Subject string }
	readJSON("live-accounts.json", &users)
	pem, err := os.ReadFile(filepath.Join(lab, "cert.pem"))
	if err != nil {
		t.Fatal(err)
	}
	ca := x509.NewCertPool()
	if !ca.AppendCertsFromPEM(pem) {
		t.Fatal("invalid local TLS certificate")
	}
	client := newHTTP(25 * time.Second)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.TLSClientConfig = &tls.Config{RootCAs: ca, MinVersion: tls.VersionTLS12}
	client.Transport = transport
	defer transport.CloseIdleConnections()

	v := &labVault{}
	auth, err := NewOAuth(cfg, v)
	if err != nil {
		t.Fatal(err)
	}
	auth.http = client
	// Drive the same Casdoor requests as its browser UI. The loopback callback
	// and the client's provider discovery and token exchange are real.
	open := func(address string) error {
		authorize, err := url.Parse(address)
		if err != nil {
			return err
		}
		googleStyle := authorize.Query()
		callback := googleStyle.Get("redirect_uri")
		query := url.Values{
			"clientId": {googleStyle.Get("client_id")}, "redirectUri": {callback},
			"responseType": {"code"}, "scope": {googleStyle.Get("scope")}, "organization": {"bsl"},
			"type": {"code"}, "state": {googleStyle.Get("state")},
			"code_challenge": {googleStyle.Get("code_challenge")}, "code_challenge_method": {"S256"},
		}
		api := "https://" + authorize.Host + "/bsl/auth/api/"
		var app struct {
			Status string
			Data   struct{ Name string }
		}
		lookup, err := client.Get(api + "get-app-login?" + query.Encode())
		if err != nil {
			return err
		}
		defer lookup.Body.Close()
		if json.NewDecoder(lookup.Body).Decode(&app) != nil || app.Status != "ok" {
			return fmt.Errorf("Casdoor lookup HTTP %d", lookup.StatusCode)
		}
		body, _ := json.Marshal(map[string]string{"application": app.Data.Name, "organization": "bsl",
			"username": users[0].Name, "password": users[0].Password, "type": "code", "signinMethod": "Password"})
		resp, err := client.Post(api+"login?"+query.Encode(), "application/json", strings.NewReader(string(body)))
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		var reply struct{ Status, Data string }
		if json.NewDecoder(resp.Body).Decode(&reply) != nil || reply.Status != "ok" {
			return fmt.Errorf("Casdoor sign-in HTTP %d", resp.StatusCode)
		}
		q := url.Values{"state": {googleStyle.Get("state")}, "code": {reply.Data}}
		final, err := client.Get(callback + "?" + q.Encode())
		if err != nil {
			return err
		}
		_, _ = io.Copy(io.Discard, final.Body)
		final.Body.Close()
		if final.StatusCode != http.StatusOK {
			return fmt.Errorf("loopback response HTTP %d", final.StatusCode)
		}
		return nil
	}
	if err := auth.SignIn(ctx, open); err != nil {
		t.Fatal(err)
	}
	auth, err = NewOAuth(cfg, v)
	if err != nil {
		t.Fatal(err)
	}
	auth.http = client
	if err := auth.Restore(); err != nil {
		t.Fatal(err)
	}
	initial, err := auth.Access(ctx)
	if err != nil {
		t.Fatal(err)
	}
	auth.Invalidate(initial)
	if _, err := auth.Access(ctx); err != nil {
		t.Fatal(err)
	}

	base := t.TempDir()
	folder := filepath.Join(base, "source")
	if err := os.Mkdir(folder, 0700); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(lab, "..", "..", "build", "TestBSL")
	if err := filepath.WalkDir(source, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(source, name)
		if err != nil {
			return err
		}
		target := filepath.Join(folder, rel)
		if entry.IsDir() {
			return os.MkdirAll(target, 0700)
		}
		raw, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		return os.WriteFile(target, raw, 0600)
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "backup.DT"), []byte("excluded test .dt"), 0600); err != nil {
		t.Fatal(err)
	}
	project := Project{Name: "win-" + strings.ToLower(rand.Text()[:8]), Folder: folder}
	db, err := OpenDatabase(filepath.Join(base, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	engine := NewEngine(cfg, db, auth, func(root *os.Root) (string, error) {
		raw, err := root.ReadFile(".lab-id")
		return string(raw), err
	}, nil)
	engine.hub.http = client
	if err := os.WriteFile(filepath.Join(folder, ".lab-id"), []byte(rand.Text()), 0600); err != nil {
		t.Fatal(err)
	}
	events := make(chan Progress, 64)
	checks := make(chan Check, 1)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		engine.RunProject(ctx, project, checks, func(p Progress) {
			events <- p
		}, nil)
	}()
	defer func() { cancel(); <-stopped }()
	wait := func(label string, ready func(Progress) bool) Progress {
		t.Helper()
		deadline := time.NewTimer(25 * time.Second)
		defer deadline.Stop()
		var last Progress
		for {
			select {
			case last = <-events:
				if ready(last) {
					return last
				}
			case <-deadline.C:
				t.Fatalf("%s: last progress %+v", label, last)
			}
		}
	}
	first := wait("initial TestBSL upload", func(p Progress) bool { return p.Revision > 0 && p.IndexState == "ready" })
	replica := filepath.Join(lab, "workspaces", users[0].Subject, project.Name)
	binding, err := db.read(ctx, bindingID(cfg, project))
	if err != nil || len(binding.files) != 16 {
		t.Fatalf("TestBSL manifest: %d files, %v", len(binding.files), err)
	}
	if _, err := os.Stat(filepath.Join(replica, "backup.DT")); !os.IsNotExist(err) {
		t.Fatal("the DT dump reached the server")
	}
	t.Log("TestBSL copied 16 source files with no .DT; CAS login, refresh, SQLite, zstd and BSL LS are ready")

	add := filepath.Join("CommonModules", "Добавленный", "Ext", "Module.bsl")
	if err := os.MkdirAll(filepath.Dir(filepath.Join(folder, add)), 0700); err != nil {
		t.Fatal(err)
	}
	newCode := "Процедура НоваяПапка() Экспорт\nКонецПроцедуры\n"
	if err := os.WriteFile(filepath.Join(folder, add), []byte(newCode), 0600); err != nil {
		t.Fatal(err)
	}
	added := wait("recursive watcher picked up new tree", func(p Progress) bool {
		data, _ := os.ReadFile(filepath.Join(replica, add))
		return p.Revision > first.Revision && string(data) == newCode && p.IndexState == "ready"
	})
	if err := os.Remove(filepath.Join(folder, add)); err != nil {
		t.Fatal(err)
	}
	wait("watcher and two scans confirmed deletion", func(p Progress) bool {
		_, err := os.Stat(filepath.Join(replica, add))
		return p.Revision > added.Revision && os.IsNotExist(err)
	})
	t.Log("new nested directories and an acknowledged deletion synchronized from Windows filesystem events")
}
