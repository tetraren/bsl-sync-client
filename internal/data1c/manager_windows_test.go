//go:build windows

package data1c

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPasswordVaultDPAPI(t *testing.T) {
	dir := t.TempDir()
	v := NewPasswordVault(dir)

	if err := v.Save("db-test-1", "S3cr3t!Пароль"); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := v.Load("db-test-1")
	if err != nil || got != "S3cr3t!Пароль" {
		t.Fatalf("Load: got=%q err=%v", got, err)
	}
	// Ensure stored file is encrypted (not plaintext)
	raw, err := os.ReadFile(v.pathFor("db-test-1"))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if strings.Contains(string(raw), "S3cr3t") {
		t.Fatalf("password must not be stored in plaintext")
	}
	if err := v.Delete("db-test-1"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	got2, err := v.Load("db-test-1")
	if err != nil || got2 != "" {
		t.Fatalf("Load after Delete: got=%q err=%v", got2, err)
	}
}

func TestWriteApacheConfigsSecurityInvariants(t *testing.T) {
	dir := t.TempDir()
	apacheDir := filepath.Join(dir, "lite-apache")
	runDir := filepath.Join(dir, "run")

	cfg := DataSourceConfig{
		ID:               "db1",
		Name:             "Test DB",
		Mode:             ModeLiteApache,
		Kind:             KindFile,
		ConnectionString: `File="C:\Bases\Test";`,
		Username:         "ai_reader",
		ReuseSessions:    ReuseAutoUse,
	}
	confPath, err := writeApacheConfigs(apacheDir, runDir, 45123, "tok123456", `C:\1cv8\bin\wsap24.dll`, cfg)
	if err != nil {
		t.Fatalf("writeApacheConfigs: %v", err)
	}
	confRaw, _ := os.ReadFile(confPath)
	conf := string(confRaw)
	for _, mustContain := range []string{
		"Listen 127.0.0.1:45123",
		"mod_authz_core.so",
		"mod_authz_host.so",
		"mod_alias.so",
		"Require all denied",
		`<LocationMatch "^/db/hs/bsl-data(/|$)">`,
		"Require local",
		`Require expr "%{HTTP:X-BSL-Token} == 'tok123456'"`,
	} {
		if !strings.Contains(conf, mustContain) {
			t.Fatalf("httpd.conf missing %q:\n%s", mustContain, conf)
		}
	}
	if strings.Contains(conf, "mod_mime.so") {
		t.Fatalf("httpd.conf must not load mod_mime.so")
	}

	vrdRaw, _ := os.ReadFile(filepath.Join(runDir, "pub", "default.vrd"))
	vrd := string(vrdRaw)
	for _, mustContain := range []string{
		`enableStandardOData="false"`,
		`publishByDefault="false"`,
		`publishExtensionsByDefault="false"`,
		`name="bsldata_API"`,
		`reuseSessions="autouse"`,
		`poolSize="1"`,
	} {
		if !strings.Contains(vrd, mustContain) {
			t.Fatalf("default.vrd missing %q:\n%s", mustContain, vrd)
		}
	}
	if strings.Contains(vrd, "Pwd=") || strings.Contains(vrd, "ai_reader") {
		t.Fatalf("default.vrd must not contain credentials")
	}
}

func TestPublicationManagerExternalT1T2AndMaintenance(t *testing.T) {
	var mode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 0:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"infobase_id":"Cfg|Test","platform_version":"8.5.1.1343","config_name":"Cfg"}`))
		case 1:
			time.Sleep(250 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"returned_rows":1,"rows":[[1]]}`))
		case 2:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("Сеанс работы завершен администратором"))
		}
	}))
	defer srv.Close()

	pm := NewPublicationManager("", t.TempDir(), nil, nil)
	defer pm.StopAll()
	pm.t2Timeout = 600 * time.Millisecond

	pm.SyncConfigs([]DataSourceConfig{{
		ID:             "srv1",
		Name:           "Srv 1",
		Mode:           ModeExternalURL,
		Kind:           KindServer,
		ExternalURL:    srv.URL,
		TimeoutSeconds: 1,
		EnableLocal:    true,
	}})

	// 1. Ping OK
	res := pm.Execute(context.Background(), "srv1", "ping", nil)
	if !res.OK {
		t.Fatalf("ping failed: %+v", res)
	}

	// 2. Maintenance blocks all calls immediately
	if err := pm.SetMaintenance("srv1", true); err != nil {
		t.Fatalf("SetMaintenance: %v", err)
	}
	resM := pm.Execute(context.Background(), "srv1", "ping", nil)
	if resM.OK || resM.ErrorCode != "maintenance" {
		t.Fatalf("expected maintenance error, got %+v", resM)
	}
	_ = pm.SetMaintenance("srv1", false)

	// 3. Session terminated classification
	mode.Store(2)
	resTerm := pm.Execute(context.Background(), "srv1", "query", &QueryInput{DataSourceID: "srv1", Text: "ВЫБРАТЬ 1"})
	if resTerm.OK || resTerm.ErrorCode != "session_terminated" {
		t.Fatalf("expected session_terminated, got %+v", resTerm)
	}

	// 4. T1 fires before slow reply, slot stays busy until T2 finishes cleanly
	mode.Store(1)
	ctxShort, cancel := context.WithTimeout(context.Background(), 70*time.Millisecond)
	defer cancel()
	resT1 := pm.Execute(ctxShort, "srv1", "query", &QueryInput{DataSourceID: "srv1", Text: "ВЫБРАТЬ 1"})
	if resT1.OK || resT1.ErrorCode != "execution_unknown" {
		t.Fatalf("expected execution_unknown on T1, got %+v", resT1)
	}
	resBusy := pm.Execute(context.Background(), "srv1", "query", &QueryInput{DataSourceID: "srv1", Text: "ВЫБРАТЬ 1"})
	if resBusy.OK || resBusy.ErrorCode != "busy" {
		t.Fatalf("expected busy while T2 runs, got %+v", resBusy)
	}
	time.Sleep(260 * time.Millisecond)
	infos := pm.ListInfos(nil)
	if len(infos) != 1 || infos[0].State != "ready" {
		t.Fatalf("expected ready after late handler reply, got %+v", infos)
	}
}

func TestResolveExternalEndpointAndNoPlatformExecution(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{in: "https://example.com/base1c/", want: "https://example.com/base1c/hs/bsl-data"},
		{in: "https://example.com/base1c", want: "https://example.com/base1c/hs/bsl-data"},
		{in: "https://example.com/base1c/hs/bsl-data", want: "https://example.com/base1c/hs/bsl-data"},
		{in: "https://example.com/base1c/hs/bsl-data/", want: "https://example.com/base1c/hs/bsl-data"},
		{in: `Ws="https://example.com/base1c";`, want: "https://example.com/base1c/hs/bsl-data"},
		{in: "http://127.0.0.1:8080/base1c/", want: "http://127.0.0.1:8080/base1c/hs/bsl-data"},
		{in: "http://example.com/base1c/", wantErr: true},
		{in: `File="C:\Bases\Demo";`, wantErr: true},
		{in: "", wantErr: true},
	}
	for _, tc := range cases {
		got, err := ResolveExternalEndpoint(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("ResolveExternalEndpoint(%q) = %q, want error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Fatalf("ResolveExternalEndpoint(%q) unexpected error: %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("ResolveExternalEndpoint(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// Verify ModeExternalURL executes ping & query with base publication URL
	// when neither lite-apache nor any local 1C platform (PlatformBinDir) exists.
	var gotPaths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPaths = append(gotPaths, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/ping") {
			_, _ = w.Write([]byte(`{"ok":true,"infobase_id":"Cfg|Ext","platform_version":"8.5.1.1343","config_name":"Cfg"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"columns":["N"],"rows":[[1]],"returned_rows":1}`))
	}))
	defer srv.Close()

	pm := NewPublicationManager("", t.TempDir(), nil, nil)
	defer pm.StopAll()
	pm.SyncConfigs([]DataSourceConfig{{
		ID:             "ext-no-platform",
		Name:           "External Only",
		Mode:           ModeExternalURL,
		Kind:           KindServer,
		ExternalURL:    srv.URL + "/base1c/",
		PlatformBinDir: "",
		EnableLocal:    true,
	}})

	if res := pm.Execute(context.Background(), "ext-no-platform", "ping", nil); !res.OK {
		t.Fatalf("external ping without platform failed: %+v", res)
	}
	if res := pm.Execute(context.Background(), "ext-no-platform", "query", &QueryInput{DataSourceID: "ext-no-platform", Text: "ВЫБРАТЬ 1"}); !res.OK {
		t.Fatalf("external query without platform failed: %+v", res)
	}
	wantPaths := []string{"GET /base1c/hs/bsl-data/ping", "POST /base1c/hs/bsl-data/query"}
	if strings.Join(gotPaths, ",") != strings.Join(wantPaths, ",") {
		t.Fatalf("request paths = %v, want %v", gotPaths, wantPaths)
	}

	// Verify one-shot TestConnection works for unsaved external DB without platform/apache and passes Basic Auth.
	var gotUser, gotPass string
	srvAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUser, gotPass, _ = r.BasicAuth()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"platform_version":"8.5.1.1343","config_name":"TestCfg","safe_mode":true}`))
	}))
	defer srvAuth.Close()

	probeRes := pm.TestConnection(context.Background(), DataSourceConfig{
		Mode:        ModeExternalURL,
		ExternalURL: srvAuth.URL + "/pub/",
		Username:    "ai_reader",
	}, "s3cr3t")
	if !probeRes.OK {
		t.Fatalf("TestConnection failed: %+v", probeRes)
	}
	if gotUser != "ai_reader" || gotPass != "s3cr3t" {
		t.Fatalf("TestConnection BasicAuth = (%q, %q), want (ai_reader, s3cr3t)", gotUser, gotPass)
	}

	// Verify idle lazy-started lite-apache source reports "ready" (never confusing "stopped").
	pm.SyncConfigs([]DataSourceConfig{{
		ID:               "lazy-local",
		Name:             "Lazy Local",
		Mode:             ModeLiteApache,
		Kind:             KindFile,
		ConnectionString: `File="C:\Bases\Lazy";`,
		EnableLocal:      true,
	}})
	infos := pm.ListInfos(nil)
	if len(infos) != 1 || infos[0].State != "ready" {
		t.Fatalf("lazy lite-apache idle state = %+v, want ready", infos)
	}
}

func TestSuggestServerDirectRouteAndClientAPI(t *testing.T) {
	if !SuggestServerDirectRoute(ModeExternalURL, "https://example.com/base1c/") {
		t.Fatal("public HTTPS should suggest direct")
	}
	if !SuggestServerDirectRoute(ModeExternalURL, "https://example.com:8443/base1c") {
		t.Fatal("public HTTPS custom port should suggest direct")
	}
	for _, tc := range []struct {
		mode, conn string
	}{
		{ModeLiteApache, `File="C:\Bases\Demo";`},
		{ModeExternalURL, "http://127.0.0.1:8080/base1c"},
		{ModeExternalURL, "https://localhost/base1c"},
		{ModeExternalURL, "https://192.168.1.50/base1c"},
		{ModeExternalURL, "https://10.0.0.5/base1c"},
		{ModeExternalURL, "https://intranet/base1c"},
		{ModeExternalURL, "https://db.local/base1c"},
	} {
		if SuggestServerDirectRoute(tc.mode, tc.conn) {
			t.Fatalf("expected relay suggestion for (%q, %q)", tc.mode, tc.conn)
		}
	}

	// Verify ServerDirectClient List/Put/Test/Delete roundtrip.
	var lastMethod, lastPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastMethod, lastPath = r.Method, r.URL.Path
		if r.Header.Get("Authorization") != "Bearer tok123" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/sync/v1/data-sources":
			_, _ = w.Write([]byte(`{"direct_enabled":true,"sources":[{"data_source_id":"prod","name":"Prod","transport":"direct","url":"https://example.com/base1c","username":"ai","has_password":true,"state":"ready"},{"data_source_id":"rel","name":"Rel","transport":"relay","state":"ready"}]}`))
		case r.Method == http.MethodPut && r.URL.Path == "/sync/v1/data-sources/prod":
			_, _ = w.Write([]byte(`{"ok":true,"source":{"data_source_id":"prod","name":"Prod","transport":"direct","url":"https://example.com/base1c","has_password":true,"state":"ready"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/sync/v1/data-sources/test":
			_, _ = w.Write([]byte(`{"ok":true,"payload":{"ok":true,"platform_version":"8.5.1.1343"}}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/sync/v1/data-sources/prod":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewServerDirectClient()
	enabled, list, err := cli.List(context.Background(), srv.URL+"/sync", "tok123")
	if err != nil || !enabled || len(list) != 1 || list[0].ID != "prod" {
		t.Fatalf("List: enabled=%v list=%+v err=%v", enabled, list, err)
	}
	saved, err := cli.Put(context.Background(), srv.URL+"/sync", "tok123", "prod", ServerDirectPutRequest{Create: true, Name: "Prod", URL: "https://example.com/base1c"})
	if err != nil || saved.ID != "prod" {
		t.Fatalf("Put: saved=%+v err=%v", saved, err)
	}
	testRes, err := cli.Test(context.Background(), srv.URL+"/sync", "tok123", ServerDirectTestRequest{URL: "https://example.com/base1c"})
	if err != nil || !testRes.OK {
		t.Fatalf("Test: res=%+v err=%v", testRes, err)
	}
	if err := cli.Delete(context.Background(), srv.URL+"/sync", "tok123", "prod"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if lastMethod != http.MethodDelete || lastPath != "/sync/v1/data-sources/prod" {
		t.Fatalf("unexpected last call: %s %s", lastMethod, lastPath)
	}

	// Verify SSRF / policy rejection maps cleanly to BSL_DATA_DIRECT_ALLOW_ORIGINS message.
	for _, rawErr := range []string{
		`{"ok":false,"error":"direct URL target is not a public HTTPS host"}`,
		`{"ok":false,"error":"direct URL must use https://"}`,
	} {
		err := parseHubAPIError(http.StatusBadRequest, []byte(rawErr))
		if err == nil || !strings.Contains(err.Error(), "BSL_DATA_DIRECT_ALLOW_ORIGINS") {
			t.Fatalf("expected BSL_DATA_DIRECT_ALLOW_ORIGINS hint for %s, got %v", rawErr, err)
		}
	}
}
