//go:build windows

package data1c

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestEffectivePrivacyModeDefaultAndOff(t *testing.T) {
	if got := (DataSourceConfig{}).EffectivePrivacyMode(); got != PrivacyModeMasked {
		t.Fatalf("default privacy mode must be masked, got %q", got)
	}
	if got := (DataSourceConfig{PrivacyMode: "OFF"}).EffectivePrivacyMode(); got != PrivacyModeOff {
		t.Fatalf("expected off, got %q", got)
	}
}

func TestServerDirectClientListWithPolicy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/data-sources" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"direct_enabled": true,
			"privacy_policy": "enforced",
			"privacy_enforced": true,
			"sources": [
				{"data_source_id":"d1","name":"ERP","transport":"direct","privacy_mode":"masked","privacy_enforced":true,"protocol_version":2,"extension_version":"0.2.0","state":"ready"},
				{"data_source_id":"r1","name":"Local","transport":"relay","state":"ready"}
			]
		}`))
	}))
	defer srv.Close()

	cli := NewServerDirectClient()
	enabled, sources, policy, enforced, err := cli.ListWithPolicy(context.Background(), srv.URL, "tok")
	if err != nil {
		t.Fatalf("ListWithPolicy: %v", err)
	}
	if !enabled || policy != "enforced" || !enforced {
		t.Fatalf("unexpected policy flags: enabled=%v policy=%q enforced=%v", enabled, policy, enforced)
	}
	if len(sources) != 1 || sources[0].ID != "d1" || sources[0].ProtocolVersion != 2 || sources[0].PrivacyMode != "masked" {
		t.Fatalf("unexpected direct sources: %+v", sources)
	}
}

func TestPublicationManagerForwardsProtocolVersion2(t *testing.T) {
	var seenProto int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ProtocolVersion int `json:"protocol_version"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		seenProto = body.ProtocolVersion
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"protocol_version":2,"extension_version":"0.2.0","columns":["Код"],"column_meta":[{"safe_string":true}],"rows":[["001"]],"returned_rows":1}`))
	}))
	defer srv.Close()

	pm := NewPublicationManager("", t.TempDir(), nil, nil)
	defer pm.StopAll()
	cfg := DataSourceConfig{
		ID:          "ext1",
		Name:        "Ext",
		Mode:        ModeExternalURL,
		Kind:        KindServer,
		ExternalURL: srv.URL,
	}
	ms := &managedSource{cfg: cfg}
	res, _, okReply := pm.doHTTP(context.Background(), ms, cfg, srv.URL, "", "", "query", &QueryInput{
		DataSourceID: "ext1",
		Text:         "ВЫБРАТЬ 1",
	})
	if !okReply || !res.OK {
		t.Fatalf("doHTTP query failed: %+v", res)
	}
	if seenProto != RequiredProtocolV2 {
		t.Fatalf("expected protocol_version=%d, got %d", RequiredProtocolV2, seenProto)
	}
	if ms.protocolVersion != 2 || ms.extensionVersion != "0.2.0" {
		t.Fatalf("expected cached protocol/ext version (2, 0.2.0), got (%d, %q)", ms.protocolVersion, ms.extensionVersion)
	}
}
