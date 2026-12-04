package syncclient

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestHubAddressResolvesBrowserLogin(t *testing.T) {
	const clientID = "registered-windows-client"
	challenges := make(chan string, 1)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := "https://" + r.Host
		issuer := origin + "/casdoor"
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /bsl/sync":
			if r.Header.Get("Authorization") != "" {
				t.Error("public metadata request contained an authorization header")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resource": origin + "/bsl/sync", "authorization_servers": []string{issuer},
				"scopes_supported": []string{Scope}, "client_id": clientID, "hub_version": "0.3.7",
			})
		case "GET /casdoor/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(discovery{issuer, issuer + "/authorize", issuer + "/token", []string{"S256"}})
		case "POST /casdoor/token":
			if err := r.ParseForm(); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			digest := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
			challenge := ""
			select {
			case challenge = <-challenges:
			default:
			}
			if r.Form.Get("client_id") != clientID || r.Form.Get("client_secret") != "" ||
				r.Form.Get("code") != "test-code" || base64.RawURLEncoding.EncodeToString(digest[:]) != challenge {
				t.Error("token request did not use the advertised OAuth client and matching PKCE verifier")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "test-access", "refresh_token": "test-refresh", "token_type": "Bearer",
				"scope": Scope, "expires_in": 600,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	config, err := discoverConnection(ctx, server.Client(), Config{Hub: server.URL + "/bsl/sync"})
	if err != nil || config.Issuer != server.URL+"/casdoor" || config.ClientID != clientID || config.HubVersion != "0.3.7" {
		t.Fatalf("could not resolve settings from the Hub address: %v", err)
	}
	vault := &labVault{}
	auth, err := NewOAuth(config, vault)
	if err != nil {
		t.Fatal(err)
	}
	auth.http = server.Client()
	err = auth.SignIn(ctx, func(address string) error {
		target, err := url.Parse(address)
		if err != nil {
			return err
		}
		query := target.Query()
		if target.Path != "/casdoor/authorize" || query.Get("client_id") != clientID ||
			query.Get("code_challenge_method") != "S256" || query.Get("state") == "" ||
			query.Get("scope") != "openid "+Scope || query.Get("password") != "" {
			return fmt.Errorf("browser was not directed to the configured Casdoor login")
		}
		challenges <- query.Get("code_challenge")
		callback := url.Values{"state": {query.Get("state")}, "code": {"test-code"}}
		resp, err := server.Client().Get(query.Get("redirect_uri") + "?" + callback.Encode())
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("loopback callback returned HTTP %d", resp.StatusCode)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	restored, err := NewOAuth(config, vault)
	if err != nil {
		t.Fatal(err)
	}
	if err := restored.Restore(); err != nil {
		t.Fatal(err)
	}
	if token, err := restored.Access(ctx); err != nil || token != "test-access" {
		t.Fatalf("saved session did not resume without opening the browser: %v", err)
	}
}
