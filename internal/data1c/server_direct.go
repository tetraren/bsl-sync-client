//go:build windows

package data1c

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

// ServerDirectSource represents a direct 1C data source stored on BSLHub (GET /sync/v1/data-sources).
type ServerDirectSource struct {
	ID                string   `json:"data_source_id"`
	Name              string   `json:"name"`
	Kind              string   `json:"kind"`
	Transport         string   `json:"transport"` // "direct" | "relay"
	URL               string   `json:"url,omitempty"`
	Username          string   `json:"username,omitempty"`
	HasPassword       bool     `json:"has_password,omitempty"`
	ReadOnly          bool     `json:"readonly,omitempty"`
	Paused            bool     `json:"paused,omitempty"`
	Repositories      []string `json:"repositories,omitempty"`
	TimeoutSeconds    int      `json:"timeout_seconds,omitempty"`
	PrivacyMode       string   `json:"privacy_mode,omitempty"`
	PrivacyEnforced   bool     `json:"privacy_enforced,omitempty"`
	MaskColumns       []string `json:"mask_columns,omitempty"`
	State             string   `json:"state"`
	InfobaseID        string   `json:"infobase_id,omitempty"`
	PlatformVersion   string   `json:"platform_version,omitempty"`
	ConfigName        string   `json:"config_name,omitempty"`
	ConfigVersion     string   `json:"config_version,omitempty"`
	ExtensionVersion  string   `json:"extension_version,omitempty"`
	ProtocolVersion   int      `json:"protocol_version,omitempty"`
	RetryAfterSeconds int      `json:"retry_after_seconds,omitempty"`
	LastError         string   `json:"last_error,omitempty"`
}

type ServerDirectPutRequest struct {
	Create         bool     `json:"create"`
	Name           string   `json:"name"`
	URL            string   `json:"url"`
	Username       string   `json:"username"`
	Password       string   `json:"password,omitempty"`
	Repositories   []string `json:"repositories,omitempty"`
	TimeoutSeconds int      `json:"timeout_seconds,omitempty"`
	Paused         bool     `json:"paused,omitempty"`
	Reset          bool     `json:"reset,omitempty"`
	PrivacyMode    string   `json:"privacy_mode,omitempty"`
	MaskColumns    []string `json:"mask_columns,omitempty"`
}

type ServerDirectTestRequest struct {
	ID       string `json:"id,omitempty"`
	URL      string `json:"url"`
	Username string `json:"username"`
	Password string `json:"password,omitempty"`
}

type ServerDirectClient struct {
	HTTP *http.Client
}

func NewServerDirectClient() *ServerDirectClient {
	return &ServerDirectClient{
		HTTP: &http.Client{Timeout: 30 * time.Second},
	}
}

func (c *ServerDirectClient) client() *http.Client {
	if c != nil && c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (c *ServerDirectClient) List(ctx context.Context, hubBaseURL, bearer string) (bool, []ServerDirectSource, error) {
	enabled, sources, _, _, err := c.ListWithPolicy(ctx, hubBaseURL, bearer)
	return enabled, sources, err
}

func (c *ServerDirectClient) ListWithPolicy(ctx context.Context, hubBaseURL, bearer string) (bool, []ServerDirectSource, string, bool, error) {
	endpoint := strings.TrimRight(strings.TrimSpace(hubBaseURL), "/") + "/v1/data-sources"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false, nil, "", false, err
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return false, nil, "", false, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode != http.StatusOK {
		return false, nil, "", false, parseHubAPIError(resp.StatusCode, raw)
	}
	var doc struct {
		DirectEnabled   bool                 `json:"direct_enabled"`
		PrivacyPolicy   string               `json:"privacy_policy"`
		PrivacyEnforced bool                 `json:"privacy_enforced"`
		Sources         []ServerDirectSource `json:"sources"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return false, nil, "", false, err
	}
	var onlyDirect []ServerDirectSource
	for _, s := range doc.Sources {
		if s.Transport == "direct" {
			onlyDirect = append(onlyDirect, s)
		}
	}
	return doc.DirectEnabled, onlyDirect, doc.PrivacyPolicy, doc.PrivacyEnforced, nil
}

func (c *ServerDirectClient) Put(ctx context.Context, hubBaseURL, bearer, id string, body ServerDirectPutRequest) (ServerDirectSource, error) {
	endpoint := strings.TrimRight(strings.TrimSpace(hubBaseURL), "/") + "/v1/data-sources/" + url.PathEscape(strings.TrimSpace(id))
	payload, err := json.Marshal(body)
	if err != nil {
		return ServerDirectSource{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, bytes.NewReader(payload))
	if err != nil {
		return ServerDirectSource{}, err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return ServerDirectSource{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return ServerDirectSource{}, parseHubAPIError(resp.StatusCode, raw)
	}
	var doc struct {
		OK     bool               `json:"ok"`
		Source ServerDirectSource `json:"source"`
		Error  string             `json:"error"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return ServerDirectSource{}, err
	}
	if !doc.OK && doc.Error != "" {
		return ServerDirectSource{}, errors.New(doc.Error)
	}
	return doc.Source, nil
}

func (c *ServerDirectClient) Delete(ctx context.Context, hubBaseURL, bearer, id string) error {
	endpoint := strings.TrimRight(strings.TrimSpace(hubBaseURL), "/") + "/v1/data-sources/" + url.PathEscape(strings.TrimSpace(id))
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return err
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		return parseHubAPIError(resp.StatusCode, raw)
	}
	return nil
}

func (c *ServerDirectClient) Test(ctx context.Context, hubBaseURL, bearer string, body ServerDirectTestRequest) (CallResult, error) {
	endpoint := strings.TrimRight(strings.TrimSpace(hubBaseURL), "/") + "/v1/data-sources/test"
	payload, err := json.Marshal(body)
	if err != nil {
		return CallResult{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return CallResult{}, err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return CallResult{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	var res CallResult
	if json.Unmarshal(raw, &res) == nil && (res.OK || res.ErrorCode != "" || res.Error != "") {
		return res, nil
	}
	if resp.StatusCode != http.StatusOK {
		return CallResult{}, parseHubAPIError(resp.StatusCode, raw)
	}
	return res, nil
}

const DirectURLForbiddenMessage = "URL запрещён. Попросите администратора обновить BSL_DATA_DIRECT_ALLOW_ORIGINS"

func IsDirectURLForbiddenByPolicy(errText string) bool {
	lower := strings.ToLower(strings.TrimSpace(errText))
	return strings.Contains(lower, "not a public https host") ||
		strings.Contains(lower, "must use https://") ||
		strings.Contains(lower, "bsl_data_direct_allow_origins")
}

func parseHubAPIError(status int, raw []byte) error {
	var doc struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &doc) == nil && strings.TrimSpace(doc.Error) != "" {
		switch {
		case doc.Error == "password_required":
			return errors.New("URL или логин изменились — введите пароль заново")
		case IsDirectURLForbiddenByPolicy(doc.Error):
			return errors.New(DirectURLForbiddenMessage + " (либо выберите «Через этот ПК (релей)»).")
		default:
			return fmt.Errorf("%s (HTTP %d)", doc.Error, status)
		}
	}
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return fmt.Errorf("HTTP %d", status)
	}
	if len(text) > 200 {
		text = text[:200] + "…"
	}
	return fmt.Errorf("%s (HTTP %d)", text, status)
}

var (
	clientCGNAT = netip.MustParsePrefix("100.64.0.0/10")
)

// SuggestServerDirectRoute returns true when an External URL looks like a public HTTPS host
// reachable directly from BSLHub, and false for lite-apache, localhost, private IPs, or local hostnames.
func SuggestServerDirectRoute(mode, rawConn string) bool {
	if mode != ModeExternalURL {
		return false
	}
	s := strings.TrimSpace(rawConn)
	if s == "" {
		return true // default to direct when External URL is selected before typing
	}
	if kv := parse1CConnectParams(s); kv["ws"] != "" {
		s = strings.TrimSpace(kv["ws"])
	}
	u, err := url.Parse(s)
	if err != nil || !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		addr, ok := netip.AddrFromSlice(ip)
		if !ok {
			return false
		}
		addr = addr.Unmap()
		if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsUnspecified() ||
			(addr.Is4() && clientCGNAT.Contains(addr)) {
			return false
		}
		return true
	}
	return strings.Contains(host, ".")
}
