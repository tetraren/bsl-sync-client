package syncclient

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
)

var ErrLoginRequired = errors.New("войдите через OAuth")

// Vault encrypts token data with the Windows user account.
type Vault interface {
	Load() ([]byte, error)
	Save([]byte) error
	Clear() error
}

type oauthToken struct {
	Access  string    `json:"access"`
	Refresh string    `json:"refresh"`
	Expiry  time.Time `json:"expiry"`
}

type discovery struct {
	Issuer     string   `json:"issuer"`
	Authorize  string   `json:"authorization_endpoint"`
	Token      string   `json:"token_endpoint"`
	Challenges []string `json:"code_challenge_methods_supported"`
}

type OAuth struct {
	config   Config
	vault    Vault
	http     *http.Client
	mu       sync.Mutex
	token    oauthToken
	metadata discovery
}

func NewOAuth(config Config, vault Vault) (*OAuth, error) {
	if err := validateOAuthConnection(config); err != nil {
		return nil, err
	}
	return &OAuth{config: config, vault: vault, http: newHTTP(15 * time.Second)}, nil
}

func validateOAuthConnection(config Config) error {
	if err := ValidateConnection(config); err != nil {
		return err
	}
	if _, err := httpsURL(config.Issuer); err != nil {
		return errors.New("BSL Hub указал некорректный адрес провайдера OAuth")
	}
	if config.ClientID == "" || len(config.ClientID) > 128 ||
		strings.ContainsAny(config.ClientID, " :/\r\n\t") || strings.IndexFunc(config.ClientID, unicode.IsControl) >= 0 {
		return errors.New("BSL Hub указал некорректный идентификатор приложения OAuth")
	}
	return nil
}

// DiscoverConnection resolves public login parameters using only the Hub address.
func DiscoverConnection(ctx context.Context, config Config) (Config, error) {
	return discoverConnection(ctx, newHTTP(15*time.Second), config)
}

func discoverConnection(ctx context.Context, client *http.Client, config Config) (Config, error) {
	if err := ValidateConnection(config); err != nil {
		return config, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, config.Hub, nil)
	if err != nil {
		return config, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return config, fmt.Errorf("BSL Hub недоступен: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return config, fmt.Errorf("BSL Hub не вернул настройки входа: %w", responseError(resp, ""))
	}
	var metadata struct {
		Resource   string   `json:"resource"`
		Issuers    []string `json:"authorization_servers"`
		Scopes     []string `json:"scopes_supported"`
		ClientID   string   `json:"client_id"`
		HubVersion string   `json:"hub_version"`
	}
	decoder := json.NewDecoder(io.LimitReader(resp.Body, 16<<10))
	if decoder.Decode(&metadata) != nil || metadata.Resource != config.Hub ||
		len(metadata.Issuers) != 1 || !slices.Contains(metadata.Scopes, Scope) {
		return config, errors.New("BSL Hub вернул некорректные настройки входа")
	}
	config.Issuer, config.ClientID = metadata.Issuers[0], metadata.ClientID
	config.HubVersion = strings.TrimSpace(metadata.HubVersion)
	return config, validateOAuthConnection(config)
}

func (o *OAuth) Restore() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	data, err := o.vault.Load()
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var token oauthToken
	if err := json.Unmarshal(data, &token); err != nil {
		return errors.New("не удалось прочитать сохранённый вход")
	}
	o.token = token
	return nil
}

func (o *OAuth) SignedIn() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.token.Refresh != ""
}

func (o *OAuth) metadataLocked(ctx context.Context) (discovery, error) {
	if o.metadata.Issuer != "" {
		return o.metadata, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, o.config.Issuer+"/.well-known/openid-configuration", nil)
	if err != nil {
		return discovery{}, err
	}
	resp, err := o.http.Do(req)
	if err != nil {
		return discovery{}, errors.New("Провайдер OAuth недоступен")
	}
	defer resp.Body.Close()
	var result discovery
	if resp.StatusCode != http.StatusOK ||
		json.NewDecoder(io.LimitReader(resp.Body, 256<<10)).Decode(&result) != nil ||
		result.Issuer != o.config.Issuer || !slices.Contains(result.Challenges, "S256") {
		return discovery{}, errors.New("Провайдер OAuth не подтвердил issuer и PKCE S256")
	}
	issuer, _ := httpsURL(o.config.Issuer)
	for _, endpoint := range []string{result.Authorize, result.Token} {
		target, err := httpsURL(endpoint)
		if err != nil || !strings.EqualFold(target.Host, issuer.Host) {
			return discovery{}, errors.New("некорректный адрес входа через OAuth")
		}
	}
	o.metadata = result
	return result, nil
}

func (o *OAuth) SignIn(ctx context.Context, openBrowser func(string) error) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	o.mu.Lock()
	metadata, err := o.metadataLocked(ctx)
	o.mu.Unlock()
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("не удалось открыть локальный адрес входа: %w", err)
	}
	defer listener.Close()
	host := listener.Addr().String()
	redirect := "http://" + host + "/callback"
	state := rand.Text()
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return err
	}
	verifier := base64.RawURLEncoding.EncodeToString(secret)
	challenge := sha256.Sum256([]byte(verifier))

	type response struct{ code, denied string }
	results := make(chan response, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /callback", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Host != host || subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(state)) != 1 {
			http.Error(w, "Неверный ответ авторизации.", http.StatusBadRequest)
			return
		}
		result := response{q.Get("code"), q.Get("error")}
		if (result.code == "" && result.denied == "") || len(result.code) > 4096 {
			http.Error(w, "Неверный ответ авторизации.", http.StatusBadRequest)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "Ответ получен. Вернитесь в BSL Sync Client.")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case results <- result:
		default:
		}
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 5 * time.Second,
		WriteTimeout: 5 * time.Second, IdleTimeout: 5 * time.Second, MaxHeaderBytes: 8192}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()
	authorize, _ := url.Parse(metadata.Authorize)
	authorize.RawQuery = url.Values{
		"client_id": {o.config.ClientID}, "redirect_uri": {redirect},
		"scope": {"openid " + Scope}, "response_type": {"code"}, "state": {state},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(challenge[:])},
		"code_challenge_method": {"S256"},
	}.Encode()
	if err := openBrowser(authorize.String()); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return fmt.Errorf("Вход через OAuth прерван: %w", ctx.Err())
	case result := <-results:
		if result.denied != "" {
			return errors.New("Вход через OAuth отменён")
		}
		o.mu.Lock()
		defer o.mu.Unlock()
		return o.exchange(ctx, metadata.Token, url.Values{
			"grant_type": {"authorization_code"}, "code": {result.code},
			"redirect_uri": {redirect}, "code_verifier": {verifier},
		})
	}
}

func (o *OAuth) exchange(ctx context.Context, endpoint string, form url.Values) error {
	form.Set("client_id", o.config.ClientID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := o.http.Do(req)
	if err != nil {
		return errors.New("не удалось связаться с провайдером OAuth")
	}
	defer resp.Body.Close()
	var reply struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
		Type    string `json:"token_type"`
		Scope   string `json:"scope"`
		TTL     int64  `json:"expires_in"`
		Error   string `json:"error"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 256<<10)).Decode(&reply) != nil {
		return errors.New("Провайдер OAuth вернул некорректный ответ")
	}
	switch reply.Error {
	case "invalid_grant", "invalid_client", "unauthorized_client", "access_denied":
		return ErrLoginRequired
	}
	if resp.StatusCode != http.StatusOK || reply.Error != "" || !strings.EqualFold(reply.Type, "bearer") ||
		reply.Access == "" || reply.TTL <= 0 || reply.TTL > 365*24*3600 {
		return errors.New("Провайдер OAuth не выдал токен синхронизации")
	}
	if reply.Scope != "" && !slices.Contains(strings.Fields(reply.Scope), Scope) {
		return errors.New("Провайдер OAuth не выдал право sync:write")
	}
	if reply.Refresh == "" && form.Get("grant_type") == "refresh_token" {
		reply.Refresh = o.token.Refresh
	}
	if reply.Refresh == "" {
		return errors.New("Провайдер OAuth не выдал токен обновления")
	}
	token := oauthToken{reply.Access, reply.Refresh, time.Now().Add(time.Duration(reply.TTL) * time.Second)}
	raw, err := json.Marshal(token)
	if err != nil {
		return err
	}
	// Keep a rotated token in memory even if the disk is temporarily unavailable.
	o.token = token
	if err := o.vault.Save(raw); err != nil {
		return fmt.Errorf("не удалось сохранить вход: %w", err)
	}
	return nil
}

func (o *OAuth) Access(ctx context.Context) (string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.token.Access != "" && time.Until(o.token.Expiry) > 10*time.Second {
		return o.token.Access, nil
	}
	if o.token.Refresh == "" {
		return "", ErrLoginRequired
	}
	metadata, err := o.metadataLocked(ctx)
	if err != nil {
		return "", err
	}
	err = o.exchange(ctx, metadata.Token, url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {o.token.Refresh},
	})
	if errors.Is(err, ErrLoginRequired) {
		o.token = oauthToken{}
		_ = o.vault.Clear()
	}
	if err != nil {
		return "", err
	}
	return o.token.Access, nil
}

func (o *OAuth) Invalidate(access string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.token.Access == access {
		o.token.Expiry = time.Time{}
	}
}

func (o *OAuth) SignOut() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.token = oauthToken{}
	return o.vault.Clear()
}
