//go:build windows

package data1c

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

type managedSource struct {
	cfg             DataSourceConfig
	mu              sync.Mutex
	runner          *apacheRunner
	generation      int64
	busy            bool
	maintenance     bool
	blocked         bool
	failed          bool
	trialPending    bool
	quarantineUntil time.Time
	lastUsed        time.Time
	lastError       string
	infobaseID      string
	platformVersion  string
	configName       string
	configVersion    string
	extensionVersion string
	protocolVersion  int
	verified         bool
	lastCheckedAt    time.Time
}

type PublicationManager struct {
	apacheDir string
	runsRoot  string
	vault     *PasswordVault
	httpCli   *http.Client
	maxActive int
	t2Timeout time.Duration

	mu       sync.RWMutex
	sources  map[string]*managedSource
	startSem chan struct{}

	onEvent       func(sourceID, message string)
	onStateChange func()

	stopOnce sync.Once
	stopCh   chan struct{}
}

func NewPublicationManager(apacheDir, dataDir string, onEvent func(string, string), onStateChange func()) *PublicationManager {
	runsRoot := filepath.Join(dataDir, "data-runs")
	_ = os.RemoveAll(runsRoot) // Clean leftover temp configs from any prior crash.
	_ = os.MkdirAll(runsRoot, 0700)

	pm := &PublicationManager{
		apacheDir: apacheDir,
		runsRoot:  runsRoot,
		vault:     NewPasswordVault(dataDir),
		httpCli: &http.Client{
			Transport: &http.Transport{
				MaxIdleConns:        16,
				IdleConnTimeout:     60 * time.Second,
				TLSHandshakeTimeout: 10 * time.Second,
			},
		},
		maxActive:     DefaultMaxActive,
		t2Timeout:     DefaultT2Duration,
		sources:       make(map[string]*managedSource),
		startSem:      make(chan struct{}, 2), // limit concurrent cold Apache startups
		onEvent:       onEvent,
		onStateChange: onStateChange,
		stopCh:        make(chan struct{}),
	}
	go pm.idleLoop()
	return pm
}

func (pm *PublicationManager) Vault() *PasswordVault {
	return pm.vault
}

func (pm *PublicationManager) ApacheDir() string {
	return pm.apacheDir
}

func (pm *PublicationManager) emitEvent(sourceID, msg string) {
	if pm.onEvent != nil {
		pm.onEvent(sourceID, msg)
	}
}

func (pm *PublicationManager) notifyChange() {
	if pm.onStateChange != nil {
		pm.onStateChange()
	}
}

// SyncConfigs updates the managed source table from settings.json without restarting unchanged sources.
func (pm *PublicationManager) SyncConfigs(cfgs []DataSourceConfig) {
	wanted := make(map[string]DataSourceConfig, len(cfgs))
	for _, c := range cfgs {
		id := strings.TrimSpace(c.ID)
		if id == "" {
			continue
		}
		c.ID = id
		if c.Name == "" {
			c.Name = id
		}
		wanted[id] = c
	}

	var toStop []*managedSource
	pm.mu.Lock()
	for id, ms := range pm.sources {
		if _, ok := wanted[id]; !ok {
			toStop = append(toStop, ms)
			delete(pm.sources, id)
		}
	}
	for id, cfg := range wanted {
		if existing, ok := pm.sources[id]; ok {
			existing.mu.Lock()
			needsRestart := existing.cfg.Mode != cfg.Mode ||
				existing.cfg.ConnectionString != cfg.ConnectionString ||
				existing.cfg.ExternalURL != cfg.ExternalURL ||
				existing.cfg.PlatformBinDir != cfg.PlatformBinDir ||
				existing.cfg.EffectiveReuseSessions() != cfg.EffectiveReuseSessions() ||
				existing.cfg.Username != cfg.Username
			existing.cfg = cfg
			existing.maintenance = cfg.Maintenance
			if needsRestart {
				existing.verified = false
				existing.lastCheckedAt = time.Time{}
				existing.lastError = ""
			}
			if needsRestart || cfg.Maintenance {
				toStop = append(toStop, existing)
			}
			existing.mu.Unlock()
		} else {
			pm.sources[id] = &managedSource{
				cfg:         cfg,
				maintenance: cfg.Maintenance,
			}
		}
	}
	pm.mu.Unlock()

	for _, ms := range toStop {
		ms.mu.Lock()
		if ms.runner != nil {
			_ = ms.runner.Stop()
			ms.runner = nil
		}
		ms.mu.Unlock()
	}
	pm.notifyChange()
}

func (pm *PublicationManager) SetMaintenance(id string, enabled bool) error {
	pm.mu.RLock()
	ms, ok := pm.sources[id]
	pm.mu.RUnlock()
	if !ok {
		return fmt.Errorf("источник данных %q не найден", id)
	}
	var stopErr error
	ms.mu.Lock()
	ms.maintenance = enabled
	ms.cfg.Maintenance = enabled
	if enabled && ms.runner != nil {
		stopErr = ms.runner.Stop()
		ms.runner = nil
		if stopErr != nil {
			ms.failed = true
			ms.lastError = stopErr.Error()
		}
	}
	ms.mu.Unlock()

	if enabled {
		pm.emitEvent(id, "Переведена в режим обслуживания (база отпущена)")
	} else {
		pm.emitEvent(id, "Выведена из режима обслуживания")
	}
	pm.notifyChange()
	return stopErr
}

func (pm *PublicationManager) ResetBlocked(id string) error {
	pm.mu.RLock()
	ms, ok := pm.sources[id]
	pm.mu.RUnlock()
	if !ok {
		return fmt.Errorf("источник данных %q не найден", id)
	}
	ms.mu.Lock()
	ms.blocked = false
	ms.failed = false
	ms.trialPending = false
	ms.quarantineUntil = time.Time{}
	ms.lastError = ""
	ms.mu.Unlock()
	pm.emitEvent(id, "Статус блокировки/карантина сброшен вручную")
	pm.notifyChange()
	return nil
}

func (pm *PublicationManager) ListInfos(filter func(DataSourceConfig) bool) []SourceInfo {
	pm.mu.RLock()
	list := make([]*managedSource, 0, len(pm.sources))
	for _, ms := range pm.sources {
		list = append(list, ms)
	}
	pm.mu.RUnlock()

	out := make([]SourceInfo, 0, len(list))
	for _, ms := range list {
		ms.mu.Lock()
		if filter != nil && !filter(ms.cfg) {
			ms.mu.Unlock()
			continue
		}
		info := ms.snapshotLocked()
		ms.mu.Unlock()
		out = append(out, info)
	}
	slices.SortFunc(out, func(a, b SourceInfo) int {
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

func (ms *managedSource) snapshotLocked() SourceInfo {
	state := "ready"
	retryAfter := 0
	now := time.Now()
	switch {
	case ms.maintenance:
		state = "maintenance"
	case ms.failed:
		state = "failed"
	case ms.blocked:
		state = "blocked"
	case ms.busy:
		state = "busy"
	case now.Before(ms.quarantineUntil):
		state = "unavailable"
		retryAfter = int(time.Until(ms.quarantineUntil).Seconds()) + 1
	default:
		// Both ExternalURL and lazy-started lite-apache (warm or idle-sleeping) are ready for calls.
		state = "ready"
	}
	kind := ms.cfg.Kind
	if ms.cfg.Mode == ModeExternalURL {
		kind = "external"
	}
	var checkedAt string
	if !ms.lastCheckedAt.IsZero() {
		checkedAt = ms.lastCheckedAt.Format("15:04:05")
	}
	return SourceInfo{
		ID:                ms.cfg.ID,
		Name:              ms.cfg.Name,
		Kind:              kind,
		Transport:         "relay",
		Repositories:      slices.Clone(ms.cfg.Repositories),
		State:             state,
		InfobaseID:        ms.infobaseID,
		PlatformVersion:   ms.platformVersion,
		ConfigName:        ms.configName,
		ConfigVersion:     ms.configVersion,
		ExtensionVersion:  ms.extensionVersion,
		ProtocolVersion:   ms.protocolVersion,
		PrivacyMode:       ms.cfg.PrivacyMode,
		MaskColumns:       slices.Clone(ms.cfg.MaskColumns),
		RetryAfterSeconds: retryAfter,
		LastError:         ms.lastError,
		Verified:          ms.verified,
		LastCheckedAt:     checkedAt,
	}
}

// TestConnection performs a one-shot ping against an unsaved or edited DataSourceConfig
// without mutating registered sources or leaving any background lite-apache process running.
func (pm *PublicationManager) TestConnection(ctx context.Context, cfg DataSourceConfig, password string) CallResult {
	probeSource := &managedSource{cfg: cfg}

	if cfg.Mode == ModeExternalURL {
		endpoint, err := ResolveExternalEndpoint(cfg.ExternalURL)
		if err != nil {
			return CallResult{OK: false, DataSourceID: cfg.ID, ErrorCode: "invalid_request", Error: err.Error()}
		}
		res, _, _ := pm.doHTTP(ctx, probeSource, cfg, endpoint, "", password, "ping", nil)
		return res
	}

	if pm.apacheDir == "" {
		return CallResult{OK: false, DataSourceID: cfg.ID, ErrorCode: "startup_failed", Error: "lite-apache не найден рядом с BSLSyncClient.exe"}
	}
	if _, err := ValidateWsap64(cfg.PlatformBinDir); err != nil {
		return CallResult{OK: false, DataSourceID: cfg.ID, ErrorCode: "startup_failed", Error: err.Error()}
	}

	// If probing an existing file DB with an idle runner, release it first to avoid lock contention.
	if cfg.ID != "" && cfg.Kind == KindFile {
		pm.mu.RLock()
		existing := pm.sources[cfg.ID]
		pm.mu.RUnlock()
		if existing != nil {
			existing.mu.Lock()
			if !existing.busy && existing.runner != nil {
				_ = existing.runner.Stop()
				existing.runner = nil
			}
			existing.mu.Unlock()
		}
	}

	select {
	case pm.startSem <- struct{}{}:
		defer func() { <-pm.startSem }()
	case <-ctx.Done():
		return CallResult{OK: false, DataSourceID: cfg.ID, ErrorCode: "cancelled", Error: ctx.Err().Error()}
	}

	probeCfg := cfg
	probeCfg.ID = fmt.Sprintf("probe-%d", time.Now().UnixNano())
	runner, err := startApacheRunner(pm.apacheDir, pm.runsRoot, probeCfg)
	if err != nil {
		return CallResult{OK: false, DataSourceID: cfg.ID, ErrorCode: "startup_failed", Error: err.Error()}
	}
	defer runner.Stop()

	res, _, _ := pm.doHTTP(ctx, probeSource, cfg, runner.BaseURL(), runner.Token(), password, "ping", nil)
	return res
}

func (pm *PublicationManager) Execute(ctx context.Context, sourceID, operation string, q *QueryInput) CallResult {
	pm.mu.RLock()
	ms, ok := pm.sources[sourceID]
	pm.mu.RUnlock()
	if !ok {
		return CallResult{OK: false, DataSourceID: sourceID, ErrorCode: "not_found", Error: fmt.Sprintf("data source %q not found", sourceID)}
	}

	// 1. Acquire per-source execution slot (concurrency = 1 per DB).
	ms.mu.Lock()
	now := time.Now()
	if ms.maintenance {
		ms.mu.Unlock()
		return CallResult{OK: false, DataSourceID: sourceID, ErrorCode: "maintenance", Error: "data source is in maintenance mode (released by user)"}
	}
	if ms.failed {
		errMsg := ms.lastError
		ms.mu.Unlock()
		return CallResult{OK: false, DataSourceID: sourceID, ErrorCode: "failed", Error: "data source failed and requires manual reset: " + errMsg}
	}
	if ms.blocked {
		ms.mu.Unlock()
		return CallResult{OK: false, DataSourceID: sourceID, ErrorCode: "blocked", Error: "data source is blocked after repeated execution_unknown; manual reset required"}
	}
	if ms.busy {
		ms.mu.Unlock()
		return CallResult{OK: false, DataSourceID: sourceID, ErrorCode: "busy", Error: "previous_query_running", RetryAfterSeconds: 5}
	}
	if now.Before(ms.quarantineUntil) {
		retry := int(time.Until(ms.quarantineUntil).Seconds()) + 1
		ms.mu.Unlock()
		return CallResult{OK: false, DataSourceID: sourceID, ErrorCode: "execution_unknown", Error: "data source is in quarantine after previous execution_unknown", RetryAfterSeconds: retry}
	}
	ms.busy = true
	cfg := ms.cfg
	ms.mu.Unlock()
	pm.notifyChange()

	// 2. Ensure target endpoint (lazy-start lite-apache if needed).
	baseURL, token, err := pm.ensureEndpoint(ctx, ms, cfg)
	if err != nil {
		ms.mu.Lock()
		ms.busy = false
		ms.lastError = err.Error()
		ms.mu.Unlock()
		pm.notifyChange()
		return CallResult{OK: false, DataSourceID: sourceID, ErrorCode: "startup_failed", Error: err.Error()}
	}

	password, err := pm.vault.Load(cfg.ID)
	if err != nil {
		ms.mu.Lock()
		ms.busy = false
		ms.lastError = err.Error()
		ms.mu.Unlock()
		pm.notifyChange()
		return CallResult{OK: false, DataSourceID: sourceID, ErrorCode: "secret_error", Error: err.Error()}
	}

	t1 := cfg.EffectiveT1()
	if q != nil && q.TimeoutSeconds > 0 {
		cand := time.Duration(q.TimeoutSeconds) * time.Second
		if cand < t1 || cfg.Kind == KindFile {
			t1 = cand
		}
	}
	t1Ctx, cancelT1 := context.WithTimeout(ctx, t1)
	defer cancelT1()

	isManagedFile := cfg.Mode == ModeLiteApache && cfg.Kind == KindFile
	isManagedServer := cfg.Mode == ModeLiteApache && cfg.Kind != KindFile

	if isManagedFile {
		// Managed file DB: on T1 we terminate the JobObject immediately (real local cancellation) + 5s quarantine.
		res, isUnknown, isHandlerReply := pm.doHTTP(t1Ctx, ms, cfg, baseURL, token, password, operation, q)
		ms.mu.Lock()
		ms.lastUsed = time.Now()
		if isHandlerReply {
			ms.busy = false
			if res.OK {
				ms.trialPending = false
				ms.quarantineUntil = time.Time{}
				ms.lastError = ""
				ms.verified = true
				ms.lastCheckedAt = time.Now()
			} else {
				ms.lastError = res.Error
			}
			ms.mu.Unlock()
			pm.notifyChange()
			pm.logExec(cfg.ID, operation, res)
			return res
		}
		if isUnknown {
			// Force-stop Apache JobObject to cancel file-DB execution immediately.
			var stopErr error
			if ms.runner != nil {
				stopErr = ms.runner.Stop()
				ms.runner = nil
			}
			ms.busy = false
			ms.lastError = res.Error
			if stopErr != nil {
				ms.failed = true
				ms.lastError = stopErr.Error()
			} else if ms.trialPending {
				ms.blocked = true
				ms.trialPending = false
			} else {
				ms.trialPending = true
				ms.quarantineUntil = time.Now().Add(FileQuarantineDur)
			}
			ms.mu.Unlock()
			pm.notifyChange()
			pm.emitEvent(cfg.ID, fmt.Sprintf("%s: execution_unknown (остановлен lite-apache, карантин 5 с)", operation))
			return res
		}
		ms.busy = false
		ms.lastError = res.Error
		ms.mu.Unlock()
		pm.notifyChange()
		pm.logExec(cfg.ID, operation, res)
		return res
	}

	// Managed server DB or External URL: T1 MCP deadline is decoupled from T2 HTTP execution context!
	done := make(chan CallResult, 1)
	go func() {
		httpCtx, cancelT2 := context.WithTimeout(context.Background(), pm.t2Timeout)
		defer cancelT2()
		res, isUnknown, isHandlerReply := pm.doHTTP(httpCtx, ms, cfg, baseURL, token, password, operation, q)
		ms.mu.Lock()
		ms.lastUsed = time.Now()
		if isHandlerReply {
			ms.busy = false
			if res.OK {
				ms.trialPending = false
				ms.quarantineUntil = time.Time{}
				ms.lastError = ""
				ms.verified = true
				ms.lastCheckedAt = time.Now()
			} else {
				ms.lastError = res.Error
			}
		} else if isUnknown {
			if isManagedServer && ms.runner != nil {
				_ = ms.runner.Stop()
				ms.runner = nil
			}
			ms.busy = false
			ms.lastError = res.Error
			if ms.trialPending {
				ms.blocked = true
				ms.trialPending = false
			} else {
				ms.trialPending = true
				ms.quarantineUntil = time.Now().Add(ServerQuarantineDur)
			}
		} else {
			ms.busy = false
			ms.lastError = res.Error
		}
		ms.mu.Unlock()
		pm.notifyChange()
		pm.logExec(cfg.ID, operation, res)
		done <- res
	}()

	select {
	case res := <-done:
		return res
	case <-t1Ctx.Done():
		pm.emitEvent(cfg.ID, fmt.Sprintf("%s: превышен T1 (%v), ожидаем завершения до T2", operation, t1))
		return CallResult{
			OK:             false,
			DataSourceID:   cfg.ID,
			ErrorCode:      "execution_unknown",
			Error:          "MCP deadline T1 reached; HTTP request kept open until T2",
			AutomaticRetry: false,
		}
	}
}

// ResolveExternalEndpoint validates and normalizes an external 1C web publication URL.
// Users may enter either the base publication URL (e.g. https://example.com/base1c/)
// or the full HTTP service root URL (e.g. https://example.com/base1c/hs/bsl-data).
func ResolveExternalEndpoint(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("укажите внешний URL публикации")
	}
	// Accept 1C Ws="https://..."; connection strings if pasted directly.
	if kv := parse1CConnectParams(s); kv["ws"] != "" {
		s = strings.TrimSpace(kv["ws"])
	}
	s = strings.TrimRight(s, "/")
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return "", errors.New("некорректный внешний URL публикации (ожидается https://example.com/base1c/)")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && !(scheme == "http" && isLoopbackHost(u.Host)) {
		return "", errors.New("внешняя публикация должна использовать HTTPS")
	}
	lowerPath := strings.ToLower(strings.TrimRight(u.Path, "/"))
	if !strings.Contains(lowerPath, "/hs/") && !strings.HasSuffix(lowerPath, "/bsl-data") {
		s += "/hs/bsl-data"
	}
	return s, nil
}

func (pm *PublicationManager) ensureEndpoint(ctx context.Context, ms *managedSource, cfg DataSourceConfig) (string, string, error) {
	if cfg.Mode == ModeExternalURL {
		endpoint, err := ResolveExternalEndpoint(cfg.ExternalURL)
		if err != nil {
			return "", "", err
		}
		return endpoint, "", nil
	}

	ms.mu.Lock()
	if ms.runner != nil && ms.runner.Alive() {
		u, tok := ms.runner.BaseURL(), ms.runner.Token()
		ms.mu.Unlock()
		return u, tok, nil
	}
	ms.mu.Unlock()

	if pm.apacheDir == "" {
		return "", "", errors.New("lite-apache не найден рядом с BSLSyncClient.exe")
	}

	// Enforce active publication limit (LRU eviction of idle runners only).
	pm.evictIdleIfNeeded(cfg.ID)

	select {
	case pm.startSem <- struct{}{}:
		defer func() { <-pm.startSem }()
	case <-ctx.Done():
		return "", "", ctx.Err()
	}

	runner, err := startApacheRunner(pm.apacheDir, pm.runsRoot, cfg)
	if err != nil {
		return "", "", err
	}

	ms.mu.Lock()
	if ms.maintenance {
		ms.mu.Unlock()
		_ = runner.Stop()
		return "", "", errors.New("источник переведён в режим обслуживания")
	}
	if ms.runner != nil {
		_ = ms.runner.Stop()
	}
	ms.runner = runner
	ms.generation++
	ms.lastUsed = time.Now()
	u, tok := runner.BaseURL(), runner.Token()
	ms.mu.Unlock()
	pm.emitEvent(cfg.ID, fmt.Sprintf("Запущен lite-apache на 127.0.0.1:%d", runner.port))
	pm.notifyChange()
	return u, tok, nil
}

func (pm *PublicationManager) evictIdleIfNeeded(excludeID string) {
	pm.mu.RLock()
	var active []*managedSource
	for id, ms := range pm.sources {
		if id == excludeID {
			continue
		}
		ms.mu.Lock()
		if ms.runner != nil && ms.runner.Alive() {
			active = append(active, ms)
		}
		ms.mu.Unlock()
	}
	pm.mu.RUnlock()

	if len(active) < pm.maxActive {
		return
	}
	// Evict least-recently-used non-busy runner.
	var victim *managedSource
	var oldest time.Time
	for _, ms := range active {
		ms.mu.Lock()
		if !ms.busy && ms.runner != nil {
			if victim == nil || ms.lastUsed.Before(oldest) {
				victim = ms
				oldest = ms.lastUsed
			}
		}
		ms.mu.Unlock()
	}
	if victim != nil {
		victim.mu.Lock()
		if !victim.busy && victim.runner != nil {
			_ = victim.runner.Stop()
			victim.runner = nil
			id := victim.cfg.ID
			victim.mu.Unlock()
			pm.emitEvent(id, "Остановлен по LRU-лимиту активных публикаций")
			pm.notifyChange()
			return
		}
		victim.mu.Unlock()
	}
}

func (pm *PublicationManager) doHTTP(ctx context.Context, ms *managedSource, cfg DataSourceConfig, baseURL, token, password, operation string, q *QueryInput) (res CallResult, isUnknown bool, isHandlerReply bool) {
	var endpoint, method string
	var bodyBytes []byte
	switch operation {
	case "ping":
		endpoint = baseURL + "/ping"
		method = http.MethodGet
	case "query":
		if q == nil || strings.TrimSpace(q.Text) == "" {
			return CallResult{OK: false, DataSourceID: cfg.ID, ErrorCode: "invalid_request", Error: "query text is required"}, false, false
		}
		maxRows := q.MaxRows
		if maxRows <= 0 {
			maxRows = DefaultMaxRows
		} else if maxRows > HardMaxRows {
			maxRows = HardMaxRows
		}
		maxBytes := q.MaxBytes
		if maxBytes <= 0 {
			maxBytes = DefaultMaxBytes
		} else if maxBytes > HardMaxBytes {
			maxBytes = HardMaxBytes
		}
		protoVer := q.ProtocolVersion
		if protoVer <= 0 {
			protoVer = RequiredProtocolV2
		}
		payload := map[string]any{
			"text":             q.Text,
			"max_rows":         maxRows,
			"max_bytes":        maxBytes,
			"protocol_version": protoVer,
		}
		if len(q.Params) > 0 {
			payload["params"] = q.Params
		}
		var err error
		bodyBytes, err = json.Marshal(payload)
		if err != nil {
			return CallResult{OK: false, DataSourceID: cfg.ID, ErrorCode: "invalid_request", Error: err.Error()}, false, false
		}
		endpoint = baseURL + "/query"
		method = http.MethodPost
	default:
		return CallResult{OK: false, DataSourceID: cfg.ID, ErrorCode: "invalid_request", Error: "unsupported operation"}, false, false
	}

	var bodyReader io.Reader
	if bodyBytes != nil {
		bodyReader = bytes.NewReader(bodyBytes)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return CallResult{OK: false, DataSourceID: cfg.ID, ErrorCode: "invalid_request", Error: err.Error()}, false, false
	}
	if token != "" {
		req.Header.Set("X-BSL-Token", token)
	}
	if cfg.Username != "" {
		cred := base64.StdEncoding.EncodeToString([]byte(cfg.Username + ":" + password))
		req.Header.Set("Authorization", "Basic "+cred)
	}
	if bodyBytes != nil {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}

	resp, err := pm.httpCli.Do(req)
	if err != nil {
		return CallResult{OK: false, DataSourceID: cfg.ID, ErrorCode: "execution_unknown", Error: err.Error()}, true, false
	}
	defer resp.Body.Close()

	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, HardMaxBytes+64*1024))
	if readErr != nil {
		return CallResult{OK: false, DataSourceID: cfg.ID, ErrorCode: "execution_unknown", Error: readErr.Error()}, true, false
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") && json.Valid(raw) {
		var env struct {
			OK               *bool  `json:"ok"`
			Error            string `json:"error"`
			InfobaseID       string `json:"infobase_id"`
			PlatformVersion  string `json:"platform_version"`
			ConfigName       string `json:"config_name"`
			ConfigVersion    string `json:"config_version"`
			ExtensionVersion string `json:"extension_version"`
			ProtocolVersion  int    `json:"protocol_version"`
		}
		if json.Unmarshal(raw, &env) == nil && env.OK != nil {
			if operation == "ping" && *env.OK {
				if cfg.ExpectedInfobaseID != "" && env.InfobaseID != "" && cfg.ExpectedInfobaseID != env.InfobaseID {
					return CallResult{
						OK:           false,
						StatusCode:   http.StatusConflict,
						DataSourceID: cfg.ID,
						ErrorCode:    "infobase_mismatch",
						Error:        fmt.Sprintf("infobase_id mismatch: expected %q, got %q", cfg.ExpectedInfobaseID, env.InfobaseID),
					}, false, true
				}
				ms.mu.Lock()
				ms.infobaseID = env.InfobaseID
				ms.platformVersion = env.PlatformVersion
				ms.configName = env.ConfigName
				ms.configVersion = env.ConfigVersion
				ms.extensionVersion = env.ExtensionVersion
				ms.protocolVersion = env.ProtocolVersion
				ms.mu.Unlock()
			} else if operation == "query" && *env.OK {
				ms.mu.Lock()
				if ms.infobaseID == "" && env.InfobaseID != "" {
					ms.infobaseID = env.InfobaseID
				}
				if env.ExtensionVersion != "" {
					ms.extensionVersion = env.ExtensionVersion
				}
				if env.ProtocolVersion > 0 {
					ms.protocolVersion = env.ProtocolVersion
				}
				ms.mu.Unlock()
			}
			errCode := ""
			if !*env.OK {
				errCode = "query_error"
			}
			return CallResult{
				OK:           *env.OK,
				StatusCode:   resp.StatusCode,
				DataSourceID: cfg.ID,
				Payload:      json.RawMessage(raw),
				ErrorCode:    errCode,
				Error:        env.Error,
			}, false, true
		}
	}

	text := strings.TrimSpace(string(raw))
	code := classify1CError(resp.StatusCode, text)
	if len(text) > 512 {
		text = text[:512]
	}
	return CallResult{
		OK:           false,
		StatusCode:   resp.StatusCode,
		DataSourceID: cfg.ID,
		ErrorCode:    code,
		Error:        text,
	}, code == "execution_unknown", false
}

func (pm *PublicationManager) logExec(sourceID, operation string, res CallResult) {
	if res.OK {
		pm.emitEvent(sourceID, fmt.Sprintf("bsl_data.%s: OK", operation))
	} else {
		pm.emitEvent(sourceID, fmt.Sprintf("bsl_data.%s: %s", operation, res.ErrorCode))
	}
}

func (pm *PublicationManager) idleLoop() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-pm.stopCh:
			return
		case <-ticker.C:
			pm.stopIdleRunners()
		}
	}
}

func (pm *PublicationManager) stopIdleRunners() {
	pm.mu.RLock()
	list := make([]*managedSource, 0, len(pm.sources))
	for _, ms := range pm.sources {
		list = append(list, ms)
	}
	pm.mu.RUnlock()

	now := time.Now()
	changed := false
	for _, ms := range list {
		ms.mu.Lock()
		if !ms.busy && ms.runner != nil && ms.runner.Alive() {
			idleLimit := ms.cfg.EffectiveIdleStop()
			if now.Sub(ms.lastUsed) >= idleLimit {
				_ = ms.runner.Stop()
				ms.runner = nil
				id := ms.cfg.ID
				ms.mu.Unlock()
				pm.emitEvent(id, fmt.Sprintf("Остановлен lite-apache по простою (%v)", idleLimit))
				changed = true
				continue
			}
		}
		ms.mu.Unlock()
	}
	if changed {
		pm.notifyChange()
	}
}

func (pm *PublicationManager) StopAll() {
	pm.stopOnce.Do(func() {
		close(pm.stopCh)
	})
	pm.mu.RLock()
	list := make([]*managedSource, 0, len(pm.sources))
	for _, ms := range pm.sources {
		list = append(list, ms)
	}
	pm.mu.RUnlock()
	for _, ms := range list {
		ms.mu.Lock()
		if ms.runner != nil {
			_ = ms.runner.Stop()
			ms.runner = nil
		}
		ms.mu.Unlock()
	}
	_ = os.RemoveAll(pm.runsRoot)
}

func classify1CError(statusCode int, body string) string {
	lower := strings.ToLower(body)
	switch {
	case strings.Contains(lower, "сеанс работы завершен администратором") ||
		strings.Contains(lower, "session terminated by administrator"):
		return "session_terminated"
	case strings.Contains(lower, "начало сеансов запрещено") ||
		strings.Contains(lower, "блокировка начала сеансов") ||
		strings.Contains(lower, "infobase sessions are locked"):
		return "locked"
	case statusCode == http.StatusUnauthorized:
		return "unauthorized"
	case statusCode == http.StatusForbidden:
		return "forbidden"
	case statusCode == http.StatusNotFound:
		return "not_found"
	case statusCode == http.StatusBadGateway || statusCode == http.StatusGatewayTimeout || statusCode == http.StatusServiceUnavailable:
		return "execution_unknown"
	default:
		return "platform_error"
	}
}

func isLoopbackHost(host string) bool {
	if h, _, err := strings.Cut(host, ":"); err {
		_ = h
	}
	h := host
	if strings.HasPrefix(h, "[") {
		if end := strings.Index(h, "]"); end > 0 {
			h = h[1:end]
		}
	} else if idx := strings.LastIndex(h, ":"); idx > 0 {
		h = h[:idx]
	}
	return h == "127.0.0.1" || h == "localhost" || h == "::1"
}
