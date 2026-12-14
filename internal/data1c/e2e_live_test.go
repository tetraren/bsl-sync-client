//go:build windows

package data1c

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestLiveE2EMCPFourBases runs a full end-to-end verification across:
//   MCP client -> real bsl-sync-hub.exe (/mcp) -> WebSocket ReverseRelay (/local/v1/data-relay)
//   -> data1c.RelayClient -> data1c.PublicationManager (lite-apache + JobObject) -> 4 live 1C DBs.
//
// Gated by BSL_DATA_E2E=1 so normal unit tests run fast without 1C installed.
func TestLiveE2EMCPFourBases(t *testing.T) {
	if os.Getenv("BSL_DATA_E2E") != "1" {
		t.Skip("set BSL_DATA_E2E=1 to run live 4-DB E2E test")
	}

	root := os.Getenv("BSL_DATA_E2E_ROOT")
	if root == "" {
		t.Skip("set BSL_DATA_E2E_ROOT to workspace root containing BSLHub and BSLSyncClient")
	}
	hubExe := filepath.Join(root, "BSLHub", "dist", "bsl-sync-hub.exe")
	apacheDir := filepath.Join(root, "BSLSyncClient", "dist", "lite-apache")
	credsPath := os.Getenv("BSL_DATA_E2E_CREDS")
	if credsPath == "" {
		t.Skip("set BSL_DATA_E2E_CREDS to path of credentials file (line 1: user, line 2: password)")
	}
	credBytes, err := os.ReadFile(credsPath)
	if err != nil {
		t.Fatalf("read credentials: %v", err)
	}
	lines := strings.Split(strings.ReplaceAll(string(credBytes), "\r\n", "\n"), "\n")
	if len(lines) < 2 {
		t.Fatalf("invalid credentials file")
	}
	user := strings.TrimSpace(lines[0])
	pwd := strings.TrimSpace(lines[1])

	// 1. Minimal mock upstream BSLLSmod (serves /_hub/v1/capabilities and /mcp tools/list)
	controlToken := "e2e-control-token-0123456789abcdef"
	mockBSL := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/_hub/v1/capabilities":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"analyzerVersion":"0.2.31-e2e","snapshotFormat":8,"indexModes":["full","delta"]}`))
		case "/mcp":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"document_symbols","description":"BSL symbols"}]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockBSL.Close()

	// 2. Start real compiled bsl-sync-hub.exe in BSL_HUB_LOCAL=1 mode
	tmpDir := t.TempDir()
	tokenFile := filepath.Join(tmpDir, "control.token")
	if err := os.WriteFile(tokenFile, []byte(controlToken), 0600); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	hubDataDir := filepath.Join(tmpDir, "hub-data")
	if err := os.MkdirAll(hubDataDir, 0700); err != nil {
		t.Fatalf("mkdir hub-data: %v", err)
	}
	hubPort, err := pickFreeLoopbackPort()
	if err != nil {
		t.Fatalf("pickFreeLoopbackPort: %v", err)
	}
	hubAddr := fmt.Sprintf("127.0.0.1:%d", hubPort)

	hubCtx, hubCancel := context.WithCancel(context.Background())
	defer hubCancel()
	hubCmd := exec.CommandContext(hubCtx, hubExe)
	hubCmd.Env = append(os.Environ(),
		"BSL_HUB_LOCAL=1",
		"HUB_ADDR="+hubAddr,
		"BSL_ENDPOINT="+mockBSL.URL+"/mcp",
		"BSL_HUB_CONTROL_URL="+mockBSL.URL+"/_hub/v1",
		"BSL_HUB_CONTROL_TOKEN_FILE="+tokenFile,
		"BSL_LOCAL_DATA_DIR="+hubDataDir,
	)
	var hubOut bytes.Buffer
	hubCmd.Stdout = &hubOut
	hubCmd.Stderr = &hubOut
	if err := hubCmd.Start(); err != nil {
		t.Fatalf("start bsl-sync-hub.exe: %v", err)
	}
	defer func() {
		hubCancel()
		_ = hubCmd.Process.Kill()
		_ = hubCmd.Wait()
	}()

	// Wait for /healthz
	healthDeadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(healthDeadline) {
		conn, err := net.DialTimeout("tcp", hubAddr, 200*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	// 3. Start PublicationManager + RelayClient connected to real bsl-sync-hub.exe
	pm := NewPublicationManager(apacheDir, filepath.Join(tmpDir, "client-data"), func(id, msg string) {
		t.Logf("[event %s] %s", id, msg)
	}, nil)
	defer pm.StopAll()

	sources := []DataSourceConfig{
		{
			ID:               "file85",
			Name:             "dbTestBSL-file (8.5.1)",
			Mode:             ModeLiteApache,
			Kind:             KindFile,
			ConnectionString: fmt.Sprintf(`File="%s";`, filepath.Join(root, "examples", "dbTestBSL-file")),
			PlatformBinDir:   `C:\Program Files\1cv8\8.5.1.1343\bin`,
			Username:         user,
			Repositories:     []string{"TestBSL"},
			ReuseSessions:    ReuseAutoUse,
			TimeoutSeconds:   30,
			EnableLocal:      true,
		},
		{
			ID:               "file83",
			Name:             "dbTestBSL-file-8.3.27",
			Mode:             ModeLiteApache,
			Kind:             KindFile,
			ConnectionString: fmt.Sprintf(`File="%s";`, filepath.Join(root, "examples", "dbTestBSL-file-8.3.27")),
			PlatformBinDir:   `C:\Program Files\1cv8\8.3.27.2490\bin`,
			Username:         user,
			ReuseSessions:    ReuseAutoUse,
			TimeoutSeconds:   30,
			EnableLocal:      true,
		},
		{
			ID:               "sql85",
			Name:             "dbTestBSL-sql (localhost)",
			Mode:             ModeLiteApache,
			Kind:             KindServer,
			ConnectionString: `Srvr="localhost";Ref="dbTestBSL-sql";`,
			PlatformBinDir:   `C:\Program Files\1cv8\8.5.1.1343\bin`,
			Username:         user,
			ReuseSessions:    ReuseAutoUse,
			TimeoutSeconds:   30,
			EnableLocal:      true,
		},
		{
			ID:               "remote85",
			Name:             "dbTestBSL-remote",
			Mode:             ModeLiteApache,
			Kind:             KindServer,
			ConnectionString: fmt.Sprintf(`Srvr="%s";Ref="dbTestBSL-remote";`, func() string {
				if h := os.Getenv("BSL_DATA_E2E_REMOTE_SERVER"); h != "" {
					return h
				}
				return "db.example.com"
			}()),
			PlatformBinDir:   `C:\Program Files\1cv8\8.5.1.1343\bin`,
			Username:         user,
			ReuseSessions:    ReuseAutoUse,
			TimeoutSeconds:   30,
			EnableLocal:      true,
		},
	}
	for _, s := range sources {
		if err := pm.Vault().Save(s.ID, pwd); err != nil {
			t.Fatalf("vault save %s: %v", s.ID, err)
		}
	}
	pm.SyncConfigs(sources)

	relayCtx, relayCancel := context.WithCancel(context.Background())
	defer relayCancel()
	relay := NewRelayClient(
		"e2e-local",
		"e2e-client",
		pm,
		func(c DataSourceConfig) bool { return c.EnableLocal },
		func(ctx context.Context) (string, http.Header, bool, error) {
			h := http.Header{}
			h.Set("X-BSL-Hub-Token", controlToken)
			return "ws://" + hubAddr + "/local/v1/data-relay", h, true, nil
		},
		nil,
	)
	go relay.Run(relayCtx)

	mcpURL := "http://" + hubAddr + "/mcp"
	callMCP := func(payload map[string]any) map[string]any {
		raw, _ := json.Marshal(payload)
		req, _ := http.NewRequest(http.MethodPost, mcpURL, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("MCP POST failed: %v (hubOut=%s)", err, hubOut.String())
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("MCP HTTP %d: %s", resp.StatusCode, string(body))
		}
		var out map[string]any
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("decode MCP JSON: %v body=%s", err, string(body))
		}
		return out
	}

	callDataTool := func(id int, name string, args map[string]any) (map[string]any, bool) {
		resp := callMCP(map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      name,
				"arguments": args,
			},
		})
		res := resp["result"].(map[string]any)
		isErr, _ := res["isError"].(bool)
		content := res["content"].([]any)
		txt := content[0].(map[string]any)["text"].(string)
		var parsed map[string]any
		if err := json.Unmarshal([]byte(txt), &parsed); err != nil {
			t.Fatalf("tool %s returned non-JSON text: %s", name, txt)
		}
		return parsed, isErr
	}

	// Wait until relay registers all 4 sources with bsl-sync-hub.exe
	regDeadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(regDeadline) {
		listObj, _ := callDataTool(1, "bsl_data_list", map[string]any{})
		if srcs, ok := listObj["sources"].([]any); ok && len(srcs) == 4 {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}

	// Check 1: tools/list includes upstream document_symbols AND injected bsl_data_*
	tl := callMCP(map[string]any{"jsonrpc": "2.0", "id": 10, "method": "tools/list"})
	toolsJSON, _ := json.Marshal(tl)
	for _, want := range []string{"document_symbols", "bsl_data_list", "bsl_data_info", "bsl_data_query"} {
		if !strings.Contains(string(toolsJSON), want) {
			t.Fatalf("tools/list missing %q: %s", want, string(toolsJSON))
		}
	}

	// Check 2: bsl_data_list shows all 4 stopped (lazy startup!)
	listObj, isErr := callDataTool(11, "bsl_data_list", map[string]any{})
	if isErr {
		t.Fatalf("bsl_data_list error: %+v", listObj)
	}
	if srcs := listObj["sources"].([]any); len(srcs) != 4 {
		t.Fatalf("expected 4 sources, got %d: %+v", len(srcs), listObj)
	}

	// Check 3: bsl_data_info + bsl_data_query across ALL 4 LIVE 1C BASES
	wantPlat := map[string]string{
		"file85":   "8.5.1.1343",
		"file83":   "8.3.27.2490",
		"sql85":    "8.5.1.1343",
		"remote85": "8.5.1.1343",
	}
	for i, s := range sources {
		info, errFlag := callDataTool(20+i, "bsl_data_info", map[string]any{"data_source_id": s.ID})
		if errFlag || info["ok"] != true {
			t.Fatalf("bsl_data_info(%s) failed: %+v", s.ID, info)
		}
		if info["platform_version"] != wantPlat[s.ID] {
			t.Fatalf("bsl_data_info(%s) platform_version=%v want=%s", s.ID, info["platform_version"], wantPlat[s.ID])
		}
		if info["safe_mode"] != true {
			t.Fatalf("bsl_data_info(%s) safe_mode=%v want=true", s.ID, info["safe_mode"])
		}

		qRes, qErr := callDataTool(30+i, "bsl_data_query", map[string]any{
			"data_source_id": s.ID,
			"text": "ВЫБРАТЬ Ссылка, Наименование ПОМЕСТИТЬ ВТ_Н ИЗ Справочник.Номенклатура; " +
				"ВЫБРАТЬ ПЕРВЫЕ 2 Ссылка, ПРЕДСТАВЛЕНИЕ(Ссылка) КАК Предст, &ПДата КАК Дата ИЗ ВТ_Н",
			"params":   map[string]any{"ПДата": map[string]any{"type": "date", "value": "2026-12-14T00:00:00"}},
			"max_rows": 2,
		})
		if qErr || qRes["ok"] != true {
			t.Fatalf("bsl_data_query(%s) failed: %+v", s.ID, qRes)
		}
		t.Logf("LIVE OK %s: platform=%v rows=%v ms=%v", s.ID, info["platform_version"], qRes["returned_rows"], qRes["duration_ms"])
	}

	// Check 4: Maintenance on file85 blocks ONLY file85 while file83 and sql85 keep working!
	if err := pm.SetMaintenance("file85", true); err != nil {
		t.Fatalf("SetMaintenance(file85, true): %v", err)
	}
	mRes, mErr := callDataTool(40, "bsl_data_query", map[string]any{
		"data_source_id": "file85",
		"text":           "ВЫБРАТЬ 1 КАК N",
	})
	if !mErr || mRes["error_code"] != "maintenance" {
		t.Fatalf("expected maintenance error on file85, got err=%v res=%+v", mErr, mRes)
	}
	for _, other := range []string{"file83", "sql85"} {
		oRes, oErr := callDataTool(41, "bsl_data_query", map[string]any{
			"data_source_id": other,
			"text":           "ВЫБРАТЬ 1 КАК N",
		})
		if oErr || oRes["ok"] != true {
			t.Fatalf("other DB %s broken during file85 maintenance: %+v", other, oRes)
		}
	}
	// Release maintenance -> lazy restart works again
	_ = pm.SetMaintenance("file85", false)
	recRes, recErr := callDataTool(42, "bsl_data_query", map[string]any{
		"data_source_id": "file85",
		"text":           "ВЫБРАТЬ 1 КАК N",
	})
	if recErr || recRes["ok"] != true {
		t.Fatalf("file85 did not recover after maintenance: %+v", recRes)
	}
}
