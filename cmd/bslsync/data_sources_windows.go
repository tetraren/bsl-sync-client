//go:build windows

package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/lxn/walk"
	d "github.com/lxn/walk/declarative"
	"github.com/lxn/win"
	"golang.org/x/sys/windows"

	"bsl-sync-client/internal/data1c"
	"bsl-sync-client/internal/syncclient"
)

//go:embed how-to-connect-db.html
var howToConnectDBHTML []byte

type dataAppLayer struct {
	app             *application
	pm              *data1c.PublicationManager
	localRelay      *data1c.RelayClient
	remoteRelay     *data1c.RelayClient
	serverDirectCli *data1c.ServerDirectClient
	cancel          context.CancelFunc
	wg              sync.WaitGroup

	mu                   sync.Mutex
	localRelayConnected  bool
	remoteRelayConnected bool
	checking             map[string]bool
	configGen            map[string]int
	serverDirect          []data1c.ServerDirectSource
	serverDirectEnabled   bool
	serverDirectErr       string
	serverDirectChecking  map[string]bool
	serverDirectFetching  bool
	serverPrivacyPolicy   string
	serverPrivacyEnforced bool
}

func (a *application) startDataLayer() {
	if a.dataLayer != nil {
		return
	}
	apacheDir := data1c.FindLiteApacheDir(filepath.Dir(a.exe))
	layer := &dataAppLayer{
		app:                  a,
		serverDirectCli:      data1c.NewServerDirectClient(),
		checking:             make(map[string]bool),
		configGen:            make(map[string]int),
		serverDirectChecking: make(map[string]bool),
	}
	ctx, cancel := context.WithCancel(a.ctx)
	layer.cancel = cancel

	layer.pm = data1c.NewPublicationManager(
		apacheDir,
		a.dir,
		func(sourceID, message string) {
			a.runOnUI(func() {
				a.recordEvent(time.Now(), fmt.Sprintf("База %s: %s", sourceID, message))
			})
		},
		func() {
			layer.notifyChanged()
		},
	)
	layer.pm.SyncConfigs(a.config.DataSources)

	clientID := "bslsync-" + filepath.Base(a.dir)
	layer.localRelay = data1c.NewRelayClient(
		"local",
		clientID+"-local",
		layer.pm,
		func(c data1c.DataSourceConfig) bool { return c.EnableLocal },
		func(c context.Context) (string, http.Header, bool, error) {
			if a.local == nil {
				return "", nil, false, nil
			}
			wsURL, tok, ok := a.local.dataRelayEndpoint()
			if !ok {
				return "", nil, false, nil
			}
			h := http.Header{}
			h.Set("X-BSL-Hub-Token", tok)
			return wsURL, h, true, nil
		},
		func(connected bool, _ string) {
			layer.mu.Lock()
			changed := layer.localRelayConnected != connected
			layer.localRelayConnected = connected
			layer.mu.Unlock()
			if changed {
				a.runOnUI(a.refreshList)
			}
		},
	)

	layer.remoteRelay = data1c.NewRelayClient(
		"remote",
		clientID+"-remote",
		layer.pm,
		func(c data1c.DataSourceConfig) bool { return c.EnableRemote },
		func(c context.Context) (string, http.Header, bool, error) {
			if !a.remoteAvailable() || a.oauth == nil {
				return "", nil, false, nil
			}
			tok, err := a.oauth.Access(c)
			if err != nil || tok == "" {
				return "", nil, false, err
			}
			base := strings.TrimRight(strings.TrimSpace(a.config.Hub), "/")
			wsURL := "wss" + strings.TrimPrefix(base, "https") + "/v1/data-relay"
			h := http.Header{}
			h.Set("Authorization", "Bearer "+tok)
			return wsURL, h, true, nil
		},
		func(connected bool, _ string) {
			layer.mu.Lock()
			changed := layer.remoteRelayConnected != connected
			layer.remoteRelayConnected = connected
			layer.mu.Unlock()
			if changed {
				if connected {
					a.refreshServerDirectSources()
				}
				a.runOnUI(a.refreshList)
			}
		},
	)

	if a.local != nil {
		a.local.onRuntimeOpen = func() {
			layer.localRelay.NotifyStateChanged()
		}
	}

	layer.wg.Add(2)
	go func() {
		defer layer.wg.Done()
		layer.localRelay.Run(ctx)
	}()
	go func() {
		defer layer.wg.Done()
		layer.remoteRelay.Run(ctx)
	}()

	a.dataLayer = layer
	if a.remoteAvailable() {
		a.refreshServerDirectSources()
	}
	a.refreshList()
}

// --- Server-managed direct 1C data sources (Hub is source of truth) ---

func (a *application) snapshotServerDirectSources() []data1c.ServerDirectSource {
	if a.dataLayer == nil {
		return nil
	}
	a.dataLayer.mu.Lock()
	defer a.dataLayer.mu.Unlock()
	out := make([]data1c.ServerDirectSource, len(a.dataLayer.serverDirect))
	copy(out, a.dataLayer.serverDirect)
	return out
}

func (a *application) serverDirectCount() int {
	if a.dataLayer == nil {
		return 0
	}
	a.dataLayer.mu.Lock()
	defer a.dataLayer.mu.Unlock()
	return len(a.dataLayer.serverDirect)
}

func (a *application) clearServerDirectSources() {
	if a.dataLayer == nil {
		return
	}
	a.dataLayer.mu.Lock()
	had := len(a.dataLayer.serverDirect) > 0 || a.dataLayer.serverDirectErr != ""
	a.dataLayer.serverDirect = nil
	a.dataLayer.serverDirectEnabled = false
	a.dataLayer.serverDirectErr = ""
	a.dataLayer.serverPrivacyPolicy = ""
	a.dataLayer.serverPrivacyEnforced = false
	a.dataLayer.mu.Unlock()
	if had {
		a.runOnUI(a.refreshList)
	}
}

func (a *application) refreshServerDirectSources() {
	if a.dataLayer == nil || !a.remoteAvailable() || a.oauth == nil {
		return
	}
	a.dataLayer.mu.Lock()
	if a.dataLayer.serverDirectFetching {
		a.dataLayer.mu.Unlock()
		return
	}
	a.dataLayer.serverDirectFetching = true
	a.dataLayer.mu.Unlock()

	hubURL := strings.TrimSpace(a.config.Hub)
	go func() {
		defer func() {
			a.dataLayer.mu.Lock()
			a.dataLayer.serverDirectFetching = false
			a.dataLayer.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
		defer cancel()
		tok, err := a.oauth.Access(ctx)
		if err != nil || tok == "" {
			a.dataLayer.mu.Lock()
			if err != nil {
				a.dataLayer.serverDirectErr = err.Error()
			}
			a.dataLayer.mu.Unlock()
			a.runOnUI(a.refreshList)
			return
		}
		enabled, list, privPolicy, privEnforced, err := a.dataLayer.serverDirectCli.ListWithPolicy(ctx, hubURL, tok)
		a.dataLayer.mu.Lock()
		if err != nil {
			a.dataLayer.serverDirectErr = err.Error()
		} else {
			a.dataLayer.serverDirectEnabled = enabled
			a.dataLayer.serverDirect = list
			a.dataLayer.serverPrivacyPolicy = privPolicy
			a.dataLayer.serverPrivacyEnforced = privEnforced
			a.dataLayer.serverDirectErr = ""
		}
		a.dataLayer.mu.Unlock()
		a.runOnUI(a.refreshList)
	}()
}

func (a *application) selectedServerDirect() (data1c.ServerDirectSource, bool) {
	key, ok := a.selectedRow()
	if !ok || key.Kind != rowServerDirect || key.ID == "" {
		return data1c.ServerDirectSource{}, false
	}
	for _, src := range a.snapshotServerDirectSources() {
		if src.ID == key.ID {
			return src, true
		}
	}
	return data1c.ServerDirectSource{}, false
}

func (a *application) selectServerDirectByID(id string) {
	if a.table == nil || id == "" {
		return
	}
	for i, row := range a.model.rows {
		if row.Key.Kind == rowServerDirect && row.Key.ID == id {
			_ = a.table.SetCurrentIndex(i)
			a.showSelection()
			return
		}
	}
}

func (a *application) serverDirectLocationText(src data1c.ServerDirectSource) (string, string) {
	target := src.URL
	if target == "" {
		target = "настроена на сервере BSL Hub"
	}
	if src.LastError != "" {
		shortErr := compactText(src.LastError, 110)
		full := fmt.Sprintf("База 1С [%s] (напрямую с сервера): %s | Ошибка: %s", src.ID, target, src.LastError)
		return fmt.Sprintf("%s  —  Ошибка: %s", target, shortErr), full
	}
	if src.PlatformVersion != "" {
		full := fmt.Sprintf("База 1С [%s] (напрямую с сервера): %s (1С %s)", src.ID, target, src.PlatformVersion)
		return full, full
	}
	full := fmt.Sprintf("База 1С [%s] (напрямую с сервера): %s", src.ID, target)
	return full, full
}

func (a *application) buildServerDirectRow(src data1c.ServerDirectSource) repoRow {
	var checking bool
	var hubErr string
	if a.dataLayer != nil {
		a.dataLayer.mu.Lock()
		checking = a.dataLayer.serverDirectChecking[src.ID]
		hubErr = a.dataLayer.serverDirectErr
		a.dataLayer.mu.Unlock()
	}

	mode := "База 1С · Сервер (напрямую)"
	if src.ReadOnly {
		mode = "База 1С · Сервер (админ)"
	}

	var status string
	switch {
	case !a.remoteAvailable():
		status = "Нет входа на сервер (статус неизвестен)"
	case hubErr != "":
		status = "Нет связи с Hub (статус неизвестен)"
	case checking:
		status = "Проверка с сервера…"
	case src.Paused || src.State == "maintenance":
		status = "Обслуживание (пауза)"
	case src.State == "blocked":
		status = "Заблокирована (нужен сброс)"
	case src.State == "busy":
		status = "Выполняется запрос"
	case src.State == "unavailable":
		if src.RetryAfterSeconds > 0 {
			status = fmt.Sprintf("Карантин (%d с)", src.RetryAfterSeconds)
		} else {
			status = "Временно недоступна"
		}
	case src.LastError != "":
		status = "Ошибка: " + compactText(src.LastError, 48)
	case src.PlatformVersion != "" && src.ProtocolVersion > 0 && src.ProtocolVersion < data1c.RequiredProtocolV2 && src.PrivacyMode != data1c.PrivacyModeOff:
		status = "Обновите расширение BSLDataMCP"
	case src.PlatformVersion != "":
		status = "Подключена"
	default:
		status = "Доступна"
	}

	indexCol := "—"
	if src.PlatformVersion != "" {
		indexCol = "1С " + shortPlatformVer(src.PlatformVersion)
	}
	return repoRow{
		Key:          rowKey{Kind: rowServerDirect, ID: src.ID},
		DataSourceID: src.ID,
		Display:      src.Name,
		Mode:         mode,
		Status:       status,
		Index:        indexCol,
	}
}

func (a *application) serverDirectCommands(src data1c.ServerDirectSource, ready bool) []menuCommand {
	id := src.ID
	online := ready && a.remoteAvailable()
	writable := online && !src.ReadOnly

	pauseLabel := "Отпустить базу (пауза)"
	pauseHint := "Приостановить приём запросов ИИ к базе на сервере BSL Hub."
	if src.Paused {
		pauseLabel = "Вернуть в работу"
		pauseHint = "Возобновить выполнение запросов ИИ к базе на сервере BSL Hub."
	}
	canReset := writable && (src.State == "blocked" || src.State == "unavailable" || src.LastError != "")

	return []menuCommand{
		{"Скопировать имя", fmt.Sprintf("Скопировать идентификатор базы (%s) в буфер обмена для указания ИИ-агенту.", id), true, func() {
			a.copyToClipboard(id, "Имя базы скопировано: "+id)
		}},
		{"Изменить…", "Изменить параметры прямого подключения на сервере BSL Hub.", writable, func() { a.editServerDirectByID(id) }},
		{pauseLabel, pauseHint, writable, func() { a.toggleServerDirectPause(id) }},
		{"Проверить", "Выполнить живой ping этой базы с сервера BSL Hub.", writable && !src.Paused, func() { a.pingServerDirectByID(id) }},
		{"Сброс", "Сбросить блокировку/карантин базы на сервере BSL Hub.", canReset, func() { a.resetServerDirectByID(id) }},
		{},
		{"Обновить список с сервера", "Запросить актуальный список серверных баз с BSL Hub.", online, a.refreshServerDirectSources},
		{"Показать BSLDataMCP.cfe в проводнике", "Открыть Проводник и выделить файл универсального расширения BSLDataMCP.cfe.", true, a.revealDataExtensionInExplorer},
		{"Как подключить базу…", "Открыть офлайн-инструкцию how-to-connect-db.html в браузере.", true, a.openHowToConnectDB},
		{},
		{"Удалить с сервера…", "Удалить базу с сервера BSL Hub. Сама база 1С и её данные не затрагиваются.", writable, func() { a.removeServerDirectByID(id) }},
	}
}

func (a *application) findServerDirectByID(id string) (data1c.ServerDirectSource, bool) {
	for _, src := range a.snapshotServerDirectSources() {
		if src.ID == id {
			return src, true
		}
	}
	return data1c.ServerDirectSource{}, false
}

func (a *application) hubBearerToken(ctx context.Context) (string, error) {
	if !a.remoteAvailable() || a.oauth == nil {
		return "", fmt.Errorf("не выполнен вход на сервер BSL Hub")
	}
	tok, err := a.oauth.Access(ctx)
	if err != nil || tok == "" {
		if err == nil {
			err = fmt.Errorf("не удалось получить OAuth-токен для BSL Hub")
		}
		return "", err
	}
	return tok, nil
}

func (a *application) editServerDirectByID(id string) {
	if a.dataLayer == nil {
		a.startDataLayer()
	}
	src, ok := a.findServerDirectByID(id)
	if !ok || src.ReadOnly {
		return
	}
	initial := data1c.DataSourceConfig{
		ID:             src.ID,
		Name:           src.Name,
		Mode:           data1c.ModeExternalURL,
		Kind:           data1c.KindServer,
		ExternalURL:    src.URL,
		Username:       src.Username,
		Repositories:   src.Repositories,
		TimeoutSeconds: src.TimeoutSeconds,
		Maintenance:    src.Paused,
		EnableRemote:   true,
		PrivacyMode:    src.PrivacyMode,
		MaskColumns:    src.MaskColumns,
	}
	updated, pwd, _, _, accepted := a.editDataSourceDialog(a.window, initial, false, true, src.HasPassword)
	if !accepted {
		return
	}
	ctx, cancel := context.WithTimeout(a.ctx, 20*time.Second)
	defer cancel()
	tok, err := a.hubBearerToken(ctx)
	if err != nil {
		walk.MsgBox(a.window, title, err.Error(), walk.MsgBoxIconError)
		return
	}
	req := data1c.ServerDirectPutRequest{
		Create:         false,
		Name:           updated.Name,
		URL:            updated.ExternalURL,
		Username:       updated.Username,
		Password:       pwd,
		Repositories:   updated.Repositories,
		TimeoutSeconds: updated.TimeoutSeconds,
		Paused:         src.Paused,
		PrivacyMode:    updated.PrivacyMode,
		MaskColumns:    updated.MaskColumns,
	}
	if _, err := a.dataLayer.serverDirectCli.Put(ctx, a.config.Hub, tok, id, req); err != nil {
		walk.MsgBox(a.window, title, "Не удалось обновить базу на сервере BSL Hub: "+err.Error(), walk.MsgBoxIconError)
		return
	}
	a.recordEvent(time.Now(), fmt.Sprintf("Обновлена серверная база 1С [%s]", updated.Name))
	a.refreshServerDirectSources()
}

func (a *application) toggleServerDirectPause(id string) {
	if a.dataLayer == nil {
		return
	}
	src, ok := a.findServerDirectByID(id)
	if !ok || src.ReadOnly {
		return
	}
	ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
	defer cancel()
	tok, err := a.hubBearerToken(ctx)
	if err != nil {
		walk.MsgBox(a.window, title, err.Error(), walk.MsgBoxIconError)
		return
	}
	nextPaused := !src.Paused
	req := data1c.ServerDirectPutRequest{
		Create:         false,
		Name:           src.Name,
		URL:            src.URL,
		Username:       src.Username,
		Repositories:   src.Repositories,
		TimeoutSeconds: src.TimeoutSeconds,
		Paused:         nextPaused,
		PrivacyMode:    src.PrivacyMode,
		MaskColumns:    src.MaskColumns,
	}
	if _, err := a.dataLayer.serverDirectCli.Put(ctx, a.config.Hub, tok, id, req); err != nil {
		walk.MsgBox(a.window, title, "Не удалось изменить режим обслуживания на сервере: "+err.Error(), walk.MsgBoxIconError)
		return
	}
	if nextPaused {
		a.recordEvent(time.Now(), fmt.Sprintf("База [%s] (сервер): поставлена на паузу", src.Name))
	} else {
		a.recordEvent(time.Now(), fmt.Sprintf("База [%s] (сервер): возвращена в работу", src.Name))
	}
	a.refreshServerDirectSources()
}

func (a *application) resetServerDirectByID(id string) {
	if a.dataLayer == nil {
		return
	}
	src, ok := a.findServerDirectByID(id)
	if !ok || src.ReadOnly {
		return
	}
	ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
	defer cancel()
	tok, err := a.hubBearerToken(ctx)
	if err != nil {
		walk.MsgBox(a.window, title, err.Error(), walk.MsgBoxIconError)
		return
	}
	req := data1c.ServerDirectPutRequest{
		Create:         false,
		Name:           src.Name,
		URL:            src.URL,
		Username:       src.Username,
		Repositories:   src.Repositories,
		TimeoutSeconds: src.TimeoutSeconds,
		Paused:         src.Paused,
		Reset:          true,
		PrivacyMode:    src.PrivacyMode,
		MaskColumns:    src.MaskColumns,
	}
	if _, err := a.dataLayer.serverDirectCli.Put(ctx, a.config.Hub, tok, id, req); err != nil {
		walk.MsgBox(a.window, title, "Не удалось сбросить статус базы на сервере: "+err.Error(), walk.MsgBoxIconError)
		return
	}
	a.recordEvent(time.Now(), fmt.Sprintf("База [%s] (сервер): статус блокировки/ошибки сброшен", src.Name))
	a.refreshServerDirectSources()
}

func (a *application) pingServerDirectByID(id string) {
	if a.dataLayer == nil {
		return
	}
	src, ok := a.findServerDirectByID(id)
	if !ok || src.ReadOnly {
		return
	}
	a.dataLayer.mu.Lock()
	if a.dataLayer.serverDirectChecking[id] {
		a.dataLayer.mu.Unlock()
		return
	}
	a.dataLayer.serverDirectChecking[id] = true
	a.dataLayer.mu.Unlock()
	a.refreshList()

	go func(item data1c.ServerDirectSource) {
		defer func() {
			a.dataLayer.mu.Lock()
			delete(a.dataLayer.serverDirectChecking, item.ID)
			a.dataLayer.mu.Unlock()
			a.refreshServerDirectSources()
		}()
		ctx, cancel := context.WithTimeout(a.ctx, 25*time.Second)
		defer cancel()
		tok, err := a.hubBearerToken(ctx)
		if err != nil {
			a.runOnUI(func() {
				a.recordEvent(time.Now(), fmt.Sprintf("База [%s] (сервер): %s", item.Name, err.Error()))
			})
			return
		}
		res, err := a.dataLayer.serverDirectCli.Test(ctx, a.config.Hub, tok, data1c.ServerDirectTestRequest{
			ID:       item.ID,
			URL:      item.URL,
			Username: item.Username,
		})
		a.runOnUI(func() {
			if err != nil {
				a.recordEvent(time.Now(), fmt.Sprintf("База [%s] (сервер): ошибка проверки — %s", item.Name, compactText(err.Error(), 160)))
			} else if res.OK {
				var info map[string]any
				_ = json.Unmarshal(res.Payload, &info)
				a.recordEvent(time.Now(), fmt.Sprintf("База [%s] (сервер): подключена (1С %v, конф. %v, safe_mode=%v)",
					item.Name, info["platform_version"], info["config_name"], info["safe_mode"]))
			} else {
				a.recordEvent(time.Now(), fmt.Sprintf("База [%s] (сервер): ошибка проверки (%s): %s", item.Name, res.ErrorCode, compactText(res.Error, 160)))
			}
		})
	}(src)
}

func (a *application) removeServerDirectByID(id string) {
	if a.dataLayer == nil {
		return
	}
	src, ok := a.findServerDirectByID(id)
	if !ok || src.ReadOnly {
		return
	}
	msg := fmt.Sprintf("Удалить базу «%s» с сервера BSL Hub?\r\n\r\nОна перестанет быть доступна в серверном MCP. Сама база 1С и её данные не затрагиваются.", src.Name)
	if walk.MsgBox(a.window, title, msg, walk.MsgBoxYesNo|walk.MsgBoxIconQuestion) != walk.DlgCmdYes {
		return
	}
	ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
	defer cancel()
	tok, err := a.hubBearerToken(ctx)
	if err != nil {
		walk.MsgBox(a.window, title, err.Error(), walk.MsgBoxIconError)
		return
	}
	if err := a.dataLayer.serverDirectCli.Delete(ctx, a.config.Hub, tok, id); err != nil {
		walk.MsgBox(a.window, title, "Не удалось удалить базу с сервера BSL Hub: "+err.Error(), walk.MsgBoxIconError)
		return
	}
	a.recordEvent(time.Now(), fmt.Sprintf("База [%s] удалена с сервера BSL Hub", src.Name))
	a.refreshServerDirectSources()
}

func (l *dataAppLayer) notifyChanged() {
	if l == nil {
		return
	}
	if l.localRelay != nil {
		l.localRelay.NotifyStateChanged()
	}
	if l.remoteRelay != nil {
		l.remoteRelay.NotifyStateChanged()
	}
	l.app.runOnUI(l.app.refreshList)
}

func (l *dataAppLayer) syncFromConfig(cfg syncclient.Config) {
	if l == nil || l.pm == nil {
		return
	}
	l.pm.SyncConfigs(cfg.DataSources)
	l.notifyChanged()
}

func (l *dataAppLayer) stopAll() {
	if l == nil {
		return
	}
	if l.cancel != nil {
		l.cancel()
	}
	if l.pm != nil {
		l.pm.StopAll()
	}
	done := make(chan struct{})
	go func() {
		l.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}
}

// --- Selection & unified table row building ---

func (a *application) dataSourceIndexByID(id string) int {
	for i, ds := range a.config.DataSources {
		if ds.ID == id {
			return i
		}
	}
	return -1
}

func (a *application) selectedDataSource() (int, data1c.DataSourceConfig, bool) {
	key, ok := a.selectedRow()
	if !ok || key.Kind != rowDataSource || key.ID == "" {
		return -1, data1c.DataSourceConfig{}, false
	}
	idx := a.dataSourceIndexByID(key.ID)
	if idx < 0 || idx >= len(a.config.DataSources) {
		return -1, data1c.DataSourceConfig{}, false
	}
	return idx, a.config.DataSources[idx], true
}

func (a *application) selectDataSourceByID(id string) {
	if a.table == nil || id == "" {
		return
	}
	for i, row := range a.model.rows {
		if row.Key.Kind == rowDataSource && row.Key.ID == id {
			_ = a.table.SetCurrentIndex(i)
			a.showSelection()
			return
		}
	}
}

func (a *application) dataSourceLocalFolder(ds data1c.DataSourceConfig) string {
	if ds.Mode == data1c.ModeExternalURL || ds.Kind != data1c.KindFile {
		return ""
	}
	return data1c.ExtractFileDirFromConn(ds.ConnectionString)
}

func (a *application) dataSourceInfoSnapshot(id string) (data1c.SourceInfo, bool) {
	if a.dataLayer == nil || a.dataLayer.pm == nil {
		return data1c.SourceInfo{}, false
	}
	for _, info := range a.dataLayer.pm.ListInfos(nil) {
		if info.ID == id {
			return info, true
		}
	}
	return data1c.SourceInfo{}, false
}

func (a *application) dataSourceLocationText(ds data1c.DataSourceConfig) (string, string) {
	target := ds.ConnectionString
	if ds.Mode == data1c.ModeExternalURL {
		target = ds.ExternalURL
	} else if dir := a.dataSourceLocalFolder(ds); dir != "" {
		target = dir
	}
	info, hasInfo := a.dataSourceInfoSnapshot(ds.ID)
	if hasInfo && info.LastError != "" {
		shortErr := compactText(info.LastError, 110)
		full := fmt.Sprintf("База 1С [%s]: %s | Ошибка: %s", ds.ID, target, info.LastError)
		return fmt.Sprintf("%s  —  Ошибка: %s", target, shortErr), full
	}
	if hasInfo && info.PlatformVersion != "" {
		full := fmt.Sprintf("База 1С [%s]: %s (1С %s)", ds.ID, target, info.PlatformVersion)
		return full, full
	}
	full := fmt.Sprintf("База 1С [%s]: %s", ds.ID, target)
	return full, full
}

func dataSourceModeLabel(ds data1c.DataSourceConfig) string {
	switch {
	case ds.EnableLocal && ds.EnableRemote:
		return "База 1С · Локальный + Сервер"
	case ds.EnableLocal:
		return "База 1С · Локальный MCP"
	case ds.EnableRemote:
		return "База 1С · Сервер (релей)"
	default:
		return "База 1С · Отключена"
	}
}

func (a *application) buildDataSourceRow(ds data1c.DataSourceConfig) repoRow {
	info, hasInfo := a.dataSourceInfoSnapshot(ds.ID)
	var checking, localUp, remoteUp bool
	if a.dataLayer != nil {
		a.dataLayer.mu.Lock()
		checking = a.dataLayer.checking[ds.ID]
		localUp = a.dataLayer.localRelayConnected
		remoteUp = a.dataLayer.remoteRelayConnected
		a.dataLayer.mu.Unlock()
	}

	status := a.computeDataSourceStatus(ds, info, hasInfo, checking, localUp, remoteUp)
	indexCol := "—"
	if hasInfo && info.LastCheckedAt != "" {
		if info.PlatformVersion != "" {
			indexCol = fmt.Sprintf("%s (%s)", info.LastCheckedAt, shortPlatformVer(info.PlatformVersion))
		} else {
			indexCol = info.LastCheckedAt
		}
	}

	return repoRow{
		Key:          rowKey{Kind: rowDataSource, ID: ds.ID},
		DataSourceID: ds.ID,
		Display:      ds.Name,
		Mode:         dataSourceModeLabel(ds),
		Status:       status,
		Index:        indexCol,
		Folder:       a.dataSourceLocalFolder(ds),
	}
}

func (a *application) computeDataSourceStatus(ds data1c.DataSourceConfig, info data1c.SourceInfo, hasInfo, checking, localUp, remoteUp bool) string {
	if !ds.EnableLocal && !ds.EnableRemote {
		return "Отключена"
	}
	if ds.Maintenance || (hasInfo && info.State == "maintenance") {
		return "Обслуживание (отпущена)"
	}
	if checking {
		return "Проверка…"
	}
	if hasInfo {
		switch info.State {
		case "failed":
			return "Ошибка: " + compactText(info.LastError, 48)
		case "blocked":
			return "Заблокирована (нужен сброс)"
		case "unavailable":
			if info.RetryAfterSeconds > 0 {
				return fmt.Sprintf("Карантин (%d с)", info.RetryAfterSeconds)
			}
			return "Временно недоступна"
		case "busy":
			return "Выполняется запрос"
		}
		if info.LastError != "" && !info.Verified {
			return "Ошибка: " + compactText(info.LastError, 48)
		}
		if info.Verified && info.ProtocolVersion < data1c.RequiredProtocolV2 && ds.EffectivePrivacyMode() == data1c.PrivacyModeMasked {
			return "Обновите расширение BSLDataMCP"
		}
	}

	// Check relay connectivity for enabled MCP channels.
	wantLocal, wantRemote := ds.EnableLocal, ds.EnableRemote
	localOK := !wantLocal || localUp
	remoteOK := !wantRemote || remoteUp
	if !localOK && !remoteOK {
		return "Нет связи с MCP"
	}
	if (wantLocal && wantRemote) && (!localOK || !remoteOK) {
		if !localOK {
			return "Частично (нет локального MCP)"
		}
		return "Частично (нет серверного Hub)"
	}
	if !localOK {
		return "Нет связи с локальным MCP"
	}
	if !remoteOK {
		return "Нет связи с сервером"
	}

	if hasInfo && info.Verified {
		return "Подключена"
	}
	if ds.Mode == data1c.ModeExternalURL {
		return "Готова, ожидает запросы"
	}
	return "Приостановлена, ожидает запросы"
}

func shortPlatformVer(v string) string {
	parts := strings.Split(strings.TrimSpace(v), ".")
	if len(parts) >= 3 {
		return strings.Join(parts[:3], ".")
	}
	return v
}

func compactText(s string, maxRunes int) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " "))
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "…"
}

// --- Unified menu commands for 1C data sources ---

func (a *application) dataSourceCommands(ds data1c.DataSourceConfig, ready bool) []menuCommand {
	id := ds.ID
	maintLabel := "Отпустить базу"
	maintHint := "Остановить lite-apache и освободить базу 1С (например, для реструктуризации в Конфигураторе)."
	if ds.Maintenance {
		maintLabel = "Вернуть в работу"
		maintHint = "Снять режим обслуживания и снова разрешить запросы ИИ к базе."
	}

	info, hasInfo := a.dataSourceInfoSnapshot(id)
	canReset := ready && hasInfo && (info.State == "blocked" || info.State == "failed" || info.State == "unavailable" || info.LastError != "")

	cmds := []menuCommand{
		{"Скопировать имя", fmt.Sprintf("Скопировать идентификатор базы (%s) в буфер обмена для указания ИИ-агенту.", id), true, func() {
			a.copyToClipboard(id, "Имя базы скопировано: "+id)
		}},
		{"Изменить…", "Изменить параметры подключения, платформу 1С, логин/пароль или режимы MCP.", ready, func() { a.editDataSourceByID(id) }},
		{maintLabel, maintHint, ready, func() { a.toggleDataSourceMaintenance(id) }},
		{"Проверить", "Выполнить живой ping базы 1С и проверить доступность расширения BSLDataMCP.", ready && !ds.Maintenance, func() { a.pingDataSourceByID(id) }},
		{"Сброс", "Сбросить состояние блокировки/карантина или ошибки базы.", canReset, func() { a.resetDataSourceByID(id) }},
		{},
	}
	if dir := a.dataSourceLocalFolder(ds); dir != "" {
		cmds = append(cmds, menuCommand{
			"Открыть папку базы в проводнике",
			"Открыть каталог файловой базы 1С в Проводнике Windows.",
			true,
			func() { a.openFolderInExplorer(dir) },
		})
	}
	cmds = append(cmds,
		menuCommand{"Показать BSLDataMCP.cfe в проводнике", "Открыть Проводник и выделить файл универсального расширения BSLDataMCP.cfe.", true, a.revealDataExtensionInExplorer},
		menuCommand{"Как подключить базу…", "Открыть офлайн-инструкцию how-to-connect-db.html в браузере.", true, a.openHowToConnectDB},
		menuCommand{},
		menuCommand{"Убрать из списка…", "Убрать базу из списка клиента. Сама база 1С и её файлы не затрагиваются.", ready, func() { a.removeDataSourceByID(id) }},
	)
	return cmds
}

// --- CRUD & actions ---

func (a *application) persistDataSourcesConfig() bool {
	if err := saveConfig(a.dir, a.config); err != nil {
		walk.MsgBox(a.window, title, "Не удалось сохранить настройки: "+err.Error(), walk.MsgBoxIconError)
		return false
	}
	if a.dataLayer != nil {
		a.dataLayer.syncFromConfig(a.config)
	}
	if a.local != nil {
		a.local.update(a.config)
	}
	a.refreshList()
	return true
}

func (a *application) addDataSource() {
	if a.dataLayer == nil {
		a.startDataLayer()
	}
	defMode := data1c.ModeLiteApache
	defKind := data1c.KindFile
	if a.dataLayer == nil || a.dataLayer.pm == nil || a.dataLayer.pm.ApacheDir() == "" {
		defMode = data1c.ModeExternalURL
		defKind = data1c.KindServer
	} else {
		hasCompat := false
		for _, p := range data1c.Discover1CPlatforms() {
			if p.Compatible64 {
				hasCompat = true
				break
			}
		}
		if !hasCompat {
			defMode = data1c.ModeExternalURL
			defKind = data1c.KindServer
		}
	}
	def := data1c.DataSourceConfig{
		Mode:           defMode,
		Kind:           defKind,
		ReuseSessions:  data1c.ReuseAutoUse,
		TimeoutSeconds: data1c.DefaultT1Seconds,
		EnableLocal:    true,
	}
	created, pwd, _, useServerDirect, accepted := a.editDataSourceDialog(a.window, def, true, false, false)
	if !accepted {
		return
	}
	if useServerDirect {
		ctx, cancel := context.WithTimeout(a.ctx, 20*time.Second)
		defer cancel()
		tok, err := a.hubBearerToken(ctx)
		if err != nil {
			walk.MsgBox(a.window, title, err.Error(), walk.MsgBoxIconError)
			return
		}
		req := data1c.ServerDirectPutRequest{
			Create:         true,
			Name:           created.Name,
			URL:            created.ExternalURL,
			Username:       created.Username,
			Password:       pwd,
			Repositories:   created.Repositories,
			TimeoutSeconds: created.TimeoutSeconds,
			PrivacyMode:    created.PrivacyMode,
			MaskColumns:    created.MaskColumns,
		}
		saved, err := a.dataLayer.serverDirectCli.Put(ctx, a.config.Hub, tok, created.ID, req)
		if err != nil {
			walk.MsgBox(a.window, title, "Не удалось сохранить базу на сервере BSL Hub: "+err.Error(), walk.MsgBoxIconError)
			return
		}
		a.dataLayer.mu.Lock()
		a.dataLayer.serverDirect = append(a.dataLayer.serverDirect, saved)
		a.dataLayer.mu.Unlock()
		a.refreshList()
		a.selectServerDirectByID(saved.ID)
		a.recordEvent(time.Now(), fmt.Sprintf("Добавлена серверная база 1С [%s] (напрямую с сервера)", saved.Name))
		a.pingServerDirectByID(saved.ID)
		return
	}
	for _, ex := range a.config.DataSources {
		if strings.EqualFold(ex.ID, created.ID) {
			walk.MsgBox(a.window, title, fmt.Sprintf("База с ID %q уже есть в списке.", created.ID), walk.MsgBoxIconWarning)
			return
		}
	}
	if _, existsOnServer := a.findServerDirectByID(created.ID); existsOnServer {
		walk.MsgBox(a.window, title, fmt.Sprintf("База с ID %q уже зарегистрирована напрямую на сервере BSL Hub. Выберите другой ID.", created.ID), walk.MsgBoxIconWarning)
		return
	}
	if pwd != "" {
		if err := a.dataLayer.pm.Vault().Save(created.ID, pwd); err != nil {
			walk.MsgBox(a.window, title, "Не удалось сохранить пароль: "+err.Error(), walk.MsgBoxIconError)
			return
		}
	}
	a.config.DataSources = append(a.config.DataSources, created)
	if !a.persistDataSourcesConfig() {
		return
	}
	a.selectDataSourceByID(created.ID)
	a.recordEvent(time.Now(), fmt.Sprintf("Добавлена база 1С [%s]", created.Name))
	if !created.Maintenance && (created.EnableLocal || created.EnableRemote) {
		a.pingDataSourceByID(created.ID)
	}
}

func (a *application) editDataSourceByID(id string) {
	if a.dataLayer == nil {
		a.startDataLayer()
	}
	idx := a.dataSourceIndexByID(id)
	if idx < 0 {
		return
	}
	updated, pwd, pwdChanged, _, accepted := a.editDataSourceDialog(a.window, a.config.DataSources[idx], false, false, false)
	if !accepted {
		return
	}
	// Re-resolve index after modal dialog in case list changed.
	idx = a.dataSourceIndexByID(id)
	if idx < 0 {
		return
	}
	if pwdChanged {
		if err := a.dataLayer.pm.Vault().Save(updated.ID, pwd); err != nil {
			walk.MsgBox(a.window, title, "Не удалось сохранить пароль: "+err.Error(), walk.MsgBoxIconError)
			return
		}
	}
	a.dataLayer.mu.Lock()
	a.dataLayer.configGen[id]++
	a.dataLayer.mu.Unlock()
	a.config.DataSources[idx] = updated
	a.persistDataSourcesConfig()
	a.selectDataSourceByID(updated.ID)
}

func (a *application) toggleDataSourceMaintenance(id string) {
	if a.dataLayer == nil {
		return
	}
	idx := a.dataSourceIndexByID(id)
	if idx < 0 {
		return
	}
	next := !a.config.DataSources[idx].Maintenance
	if err := a.dataLayer.pm.SetMaintenance(id, next); err != nil {
		walk.MsgBox(a.window, title, "Не удалось остановить публикацию базы: "+err.Error(), walk.MsgBoxIconError)
		a.refreshList()
		return
	}
	a.config.DataSources[idx].Maintenance = next
	a.persistDataSourcesConfig()
}

func (a *application) pingDataSourceByID(id string) {
	if a.dataLayer == nil {
		return
	}
	idx := a.dataSourceIndexByID(id)
	if idx < 0 {
		return
	}
	ds := a.config.DataSources[idx]
	a.dataLayer.mu.Lock()
	if a.dataLayer.checking[id] {
		a.dataLayer.mu.Unlock()
		return
	}
	a.dataLayer.checking[id] = true
	gen := a.dataLayer.configGen[id]
	a.dataLayer.mu.Unlock()
	a.refreshList()

	go func(sourceID, sourceName string, startGen int) {
		ctx, cancel := context.WithTimeout(a.ctx, 25*time.Second)
		defer cancel()
		res := a.dataLayer.pm.Execute(ctx, sourceID, "ping", nil)

		a.dataLayer.mu.Lock()
		delete(a.dataLayer.checking, sourceID)
		stale := a.dataLayer.configGen[sourceID] != startGen
		a.dataLayer.mu.Unlock()
		if stale {
			a.runOnUI(a.refreshList)
			return
		}
		a.runOnUI(func() {
			if res.OK {
				var info map[string]any
				_ = json.Unmarshal(res.Payload, &info)
				protoVer := 0
				if pv, ok := info["protocol_version"].(float64); ok {
					protoVer = int(pv)
				}
				if protoVer < data1c.RequiredProtocolV2 && ds.EffectivePrivacyMode() == data1c.PrivacyModeMasked {
					a.recordEvent(time.Now(), fmt.Sprintf("База [%s]: подключена, но требуется обновить расширение BSLDataMCP до версии 0.2.0+ (текущая: %v)",
						sourceName, info["extension_version"]))
				} else {
					a.recordEvent(time.Now(), fmt.Sprintf("База [%s]: подключена (1С %v, конф. %v, safe_mode=%v)",
						sourceName, info["platform_version"], info["config_name"], info["safe_mode"]))
				}
			} else {
				a.recordEvent(time.Now(), fmt.Sprintf("База [%s]: ошибка проверки (%s): %s", sourceName, res.ErrorCode, compactText(res.Error, 160)))
			}
			a.refreshList()
		})
	}(ds.ID, ds.Name, gen)
}

func (a *application) resetDataSourceByID(id string) {
	if a.dataLayer == nil {
		return
	}
	_ = a.dataLayer.pm.ResetBlocked(id)
	a.refreshList()
}

func (a *application) removeDataSourceByID(id string) {
	idx := a.dataSourceIndexByID(id)
	if idx < 0 {
		return
	}
	ds := a.config.DataSources[idx]
	msg := fmt.Sprintf("Убрать базу «%s» из списка BSL Sync Client?\r\n\r\nСама база 1С, её данные и файлы на диске не затрагиваются.", ds.Name)
	if walk.MsgBox(a.window, title, msg, walk.MsgBoxYesNo|walk.MsgBoxIconQuestion) != walk.DlgCmdYes {
		return
	}
	idx = a.dataSourceIndexByID(id)
	if idx < 0 {
		return
	}
	if a.dataLayer != nil {
		a.dataLayer.mu.Lock()
		a.dataLayer.configGen[id]++
		delete(a.dataLayer.checking, id)
		a.dataLayer.mu.Unlock()
		_ = a.dataLayer.pm.Vault().Delete(id)
	}
	a.config.DataSources = append(a.config.DataSources[:idx], a.config.DataSources[idx+1:]...)
	a.persistDataSourcesConfig()
	a.recordEvent(time.Now(), fmt.Sprintf("База [%s] убрана из списка", ds.Name))
}

// --- Links: reveal BSLDataMCP.cfe in Explorer & open how-to-connect-db.html ---

func (a *application) revealDataExtensionInExplorer() {
	cfePath := filepath.Join(filepath.Dir(a.exe), "BSLDataMCP.cfe")
	st, err := os.Stat(cfePath)
	if err != nil || st.IsDir() {
		walk.MsgBox(a.window, title, fmt.Sprintf("Файл расширения не найден рядом с программой:\r\n%s", cfePath), walk.MsgBoxIconWarning)
		return
	}
	absPath, err := filepath.Abs(cfePath)
	if err != nil {
		absPath = cfePath
	}
	winDir := os.Getenv("SystemRoot")
	if winDir == "" {
		winDir = `C:\Windows`
	}
	explorerExe := filepath.Join(winDir, "explorer.exe")
	cmd := exec.Command(explorerExe)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CmdLine: fmt.Sprintf(`"%s" /select,"%s"`, explorerExe, absPath),
	}
	if err := cmd.Start(); err != nil {
		walk.MsgBox(a.window, title, "Не удалось открыть Проводник: "+err.Error(), walk.MsgBoxIconError)
	}
}

func (a *application) openHowToConnectDB() {
	guidePath := filepath.Join(filepath.Dir(a.exe), "how-to-connect-db.html")
	if st, err := os.Stat(guidePath); err != nil || st.IsDir() {
		fallback := filepath.Join(a.dir, "how-to-connect-db.html")
		if writeErr := os.WriteFile(fallback, howToConnectDBHTML, 0600); writeErr != nil {
			a.showError(fmt.Errorf("не удалось открыть инструкцию how-to-connect-db.html: %w", writeErr))
			return
		}
		guidePath = fallback
	}
	verb, _ := windows.UTF16PtrFromString("open")
	target, _ := windows.UTF16PtrFromString(guidePath)
	if err := windows.ShellExecute(windows.Handle(a.window.Handle()), verb, target, nil, nil, windows.SW_SHOWNORMAL); err != nil {
		a.showError(fmt.Errorf("не удалось открыть инструкцию в браузере: %w", err))
	}
}

func setLineEditCueBannerAlways(le *walk.LineEdit, text string) {
	if le == nil {
		return
	}
	if ptr, err := syscall.UTF16PtrFromString(text); err == nil {
		// wParam = TRUE keeps the grey placeholder visible even while the input has focus.
		le.SendMessage(win.EM_SETCUEBANNER, win.TRUE, uintptr(unsafe.Pointer(ptr)))
	}
}

func isHTTPURLText(s string) bool {
	lower := strings.ToLower(strings.TrimSpace(s))
	return strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://")
}

// --- Add / Edit 1C data source dialog (tabbed, ibases.v8i autofill, live connection test) ---

func formatProbeResult(res data1c.CallResult) (short string, full string) {
	if res.OK {
		var info map[string]any
		_ = json.Unmarshal(res.Payload, &info)
		ver := fmt.Sprint(info["platform_version"])
		cfgName := fmt.Sprint(info["config_name"])
		safeMode := info["safe_mode"]
		var parts []string
		if ver != "" && ver != "<nil>" {
			parts = append(parts, "1С "+ver)
		}
		if cfgName != "" && cfgName != "<nil>" {
			parts = append(parts, cfgName)
		}
		if safeMode != nil {
			parts = append(parts, fmt.Sprintf("safe_mode=%v", safeMode))
		}
		protoVer := 0
		if pv, ok := info["protocol_version"].(float64); ok {
			protoVer = int(pv)
		}
		extVer := fmt.Sprint(info["extension_version"])
		msg := "Подключено"
		if len(parts) > 0 {
			msg = "Подключено · " + strings.Join(parts, " · ")
		}
		if protoVer < data1c.RequiredProtocolV2 {
			if extVer == "" || extVer == "<nil>" {
				extVer = "0.1.0"
			}
			warn := fmt.Sprintf("Обновите расширение BSLDataMCP в базе до 0.2.0+ (текущая: %s)", extVer)
			return "Внимание: " + warn, msg + " — " + warn
		}
		return "OK: " + msg, msg
	}
	errText := strings.TrimSpace(res.Error)
	if errText == "" {
		errText = res.ErrorCode
	}
	full = fmt.Sprintf("Ошибка (%s): %s", res.ErrorCode, errText)
	return "Ошибка: " + compactText(errText, 85), full
}

func collectDialogRepoNames(projects []syncclient.Project, selected []string) ([]string, map[string]bool) {
	checked := make(map[string]bool, len(selected))
	for _, s := range selected {
		if t := strings.TrimSpace(s); t != "" {
			checked[t] = true
		}
	}
	seen := make(map[string]bool, len(projects)+len(selected))
	var names []string
	for _, p := range projects {
		name := strings.TrimSpace(p.Name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	for _, s := range selected {
		name := strings.TrimSpace(s)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	return names, checked
}

func (a *application) editDataSourceDialog(owner walk.Form, initial data1c.DataSourceConfig, isNew bool, isServerDirect bool, serverHasPwd bool) (data1c.DataSourceConfig, string, bool, bool, bool) {
	platforms := data1c.Discover1CPlatforms()
	platLabels := make([]string, 0, len(platforms)+1)
	platDirs := make([]string, 0, len(platforms))
	for _, p := range platforms {
		if !p.Compatible64 {
			continue
		}
		platLabels = append(platLabels, p.Version)
		platDirs = append(platDirs, p.BinDir)
	}
	manualPlatIdx := len(platDirs)
	platLabels = append(platLabels, "Указать папку вручную…")

	if isNew && initial.PlatformBinDir == "" && len(platDirs) > 0 {
		initial.PlatformBinDir = platDirs[0]
	}

	// Load ibases.v8i entries for quick autofill when adding a new DB.
	var ibases []data1c.IBaseEntry
	var ibaseLabels []string
	if isNew {
		loaded, _ := data1c.LoadDefaultIBases()
		existingConns := make(map[string]bool, len(a.config.DataSources))
		for _, ex := range a.config.DataSources {
			if ex.ConnectionString != "" {
				existingConns[strings.ToLower(strings.TrimSpace(ex.ConnectionString))] = true
			}
			if ex.ExternalURL != "" {
				existingConns[strings.ToLower(strings.TrimSpace(ex.ExternalURL))] = true
			}
		}
		ibaseLabels = append(ibaseLabels, "— выбрать базу из списка 1С (ibases.v8i) —")
		for _, e := range loaded {
			ibases = append(ibases, e)
			lbl := e.DisplayLabel
			key := strings.ToLower(strings.TrimSpace(e.ConnectionString))
			if e.Mode == data1c.ModeExternalURL {
				key = strings.ToLower(strings.TrimSpace(e.ExternalURL))
			}
			if existingConns[key] {
				lbl += " (уже добавлена)"
			}
			ibaseLabels = append(ibaseLabels, lbl)
		}
	}

	repoNames, repoCheckedMap := collectDialogRepoNames(a.config.Projects, initial.Repositories)
	repoChks := make([]*walk.CheckBox, len(repoNames))

	var dlg *walk.Dialog
	var ibaseCombo, modeCombo, reuseCombo, platCombo *walk.ComboBox
	var nameEdit, idEdit, connEdit, platEdit, userEdit, pwdEdit, t1Edit, maskColsEdit *walk.LineEdit
	var connLbl, platLbl, platDirLbl, reuseLbl, t1Lbl, platWarnLbl, routeHintLbl, testStatusLbl *walk.Label
	var privacyChk *walk.CheckBox
	var routeBox *walk.Composite
	var directRadio, relayRadio *walk.RadioButton
	var platBrowseBtn, testBtn, saveBtn, cancelBtn *walk.PushButton

	localPrivacyEnforced := strings.EqualFold(strings.TrimSpace(a.config.DataPrivacyPolicy), "enforced") ||
		strings.EqualFold(strings.TrimSpace(os.Getenv("BSL_DATA_PRIVACY_POLICY")), "enforced")
	serverPrivacyEnforced := false
	if a.dataLayer != nil {
		a.dataLayer.mu.Lock()
		serverPrivacyEnforced = a.dataLayer.serverPrivacyEnforced
		a.dataLayer.mu.Unlock()
	}
	privacyInitialChecked := initial.EffectivePrivacyMode() != data1c.PrivacyModeOff
	if (isServerDirect && serverPrivacyEnforced) || (!isServerDirect && localPrivacyEnforced) {
		privacyInitialChecked = true
	}

	modesChoice := a.currentModesChoice()
	allowLocal := !isNew && initial.EnableLocal && !isServerDirect
	allowRemote := !isNew && (initial.EnableRemote || isServerDirect)
	tileOpts := dataSourceModeTileOptions(modesChoice, allowLocal, allowRemote)
	if !isNew && isServerDirect {
		// Server-direct route is immutable after creation; keep Server tile locked.
		for i := range tileOpts {
			if tileOpts[i].ID == "local" {
				tileOpts[i].Enabled = false
				tileOpts[i].Subtitle = "Недоступно для direct"
			}
		}
	}
	var updateRouteUI func(autoSuggest bool)
	initialTileID := defaultDataSourceModeTileID(modesChoice, initial.EnableLocal, initial.EnableRemote || isServerDirect, isNew)
	modeTiles := newChoiceTileGroup(
		tileOpts,
		initialTileID,
		func(_ string) {
			if updateRouteUI != nil {
				updateRouteUI(false)
			}
		},
	)
	defer modeTiles.Dispose()
	canSaveMode := modesChoice.localAvail || modesChoice.remoteAvail || allowLocal || allowRemote
	if !isNew && isServerDirect {
		canSaveMode = a.remoteAvailable()
	}

	modes := []string{"Встроенный lite-apache (локальная публикация)", "Внешний URL публикации (HTTPS)"}
	modeIdx := 0
	connInitial := initial.ConnectionString
	if initial.Mode == data1c.ModeExternalURL || isServerDirect {
		modeIdx = 1
		connInitial = initial.ExternalURL
	}
	reuses := []string{"autouse (рекомендуется)", "dontuse"}
	reuseIdx := 0
	if initial.EffectiveReuseSessions() == data1c.ReuseDontUse {
		reuseIdx = 1
	}
	t1Val := initial.TimeoutSeconds
	if t1Val <= 0 {
		t1Val = data1c.DefaultT1Seconds
	}

	var outCfg data1c.DataSourceConfig
	var outPwd string
	var pwdChanged bool
	var outServerDirect bool
	var accepted bool

	suppressManualBrowse := true
	platComboShowingExternal := false
	lastPlatIdx := -1
	savedLocalConn := initial.ConnectionString
	savedExternalURL := initial.ExternalURL
	userPickedRoute := false

	probeCtx, cancelProbe := context.WithCancel(a.ctx)
	defer cancelProbe()
	var probeMu sync.Mutex
	var probeCancel context.CancelFunc
	probeRunning := false

	pwdPlaceholder := "Пароль (DPAPI)"
	if isServerDirect {
		if serverHasPwd {
			pwdPlaceholder = "Сохранён на сервере"
		} else {
			pwdPlaceholder = "Пароль (на сервере)"
		}
	} else if !isNew {
		pwdPlaceholder = "Не менять пароль"
	}

	isWantServerDirect := func(mode string) bool {
		if !isNew {
			return isServerDirect
		}
		return modeTiles.Selected() == "remote" && mode == data1c.ModeExternalURL && directRadio != nil && directRadio.Checked()
	}

	updateRouteUI = func(autoSuggest bool) {
		isServer := modeTiles.Selected() == "remote"
		if privacyChk != nil {
			enforced := (isServer && serverPrivacyEnforced) || (!isServer && localPrivacyEnforced)
			privacyChk.SetEnabled(!enforced)
			if enforced {
				privacyChk.SetChecked(true)
				if isServer {
					_ = privacyChk.SetText("Обфусцировать строковые данные (принудительно политикой сервера)")
				} else {
					_ = privacyChk.SetText("Обфусцировать строковые данные (принудительно политикой запуска)")
				}
			} else {
				_ = privacyChk.SetText("Обфусцировать строковые данные (рекомендуется)")
			}
		}
		if routeBox != nil {
			routeBox.SetVisible(isServer)
		}
		if !isNew {
			if routeHintLbl != nil {
				if isServerDirect {
					_ = routeHintLbl.SetText("Маршрут: Напрямую с сервера (логин и пароль хранятся на сервере; для смены маршрута удалите и добавьте базу заново).")
				} else {
					_ = routeHintLbl.SetText("Маршрут: Через этот ПК (релей) (для смены маршрута удалите и добавьте базу заново).")
				}
			}
			return
		}
		isExternal := modeCombo != nil && modeCombo.CurrentIndex() == 1
		curConn := ""
		if connEdit != nil {
			curConn = strings.TrimSpace(connEdit.Text())
		}
		if directRadio != nil && relayRadio != nil {
			if !isExternal {
				directRadio.SetEnabled(false)
				directRadio.SetChecked(false)
				relayRadio.SetChecked(true)
			} else {
				directRadio.SetEnabled(true)
				if autoSuggest && !userPickedRoute {
					if data1c.SuggestServerDirectRoute(data1c.ModeExternalURL, curConn) {
						directRadio.SetChecked(true)
						relayRadio.SetChecked(false)
					} else {
						directRadio.SetChecked(false)
						relayRadio.SetChecked(true)
					}
				} else if !directRadio.Checked() && !relayRadio.Checked() {
					directRadio.SetChecked(true)
				}
			}
		}
		if routeHintLbl != nil {
			switch {
			case !isExternal:
				_ = routeHintLbl.SetText("Для встроенного lite-apache доступно только подключение через этот ПК (релей).")
			case directRadio != nil && directRadio.Checked():
				_ = routeHintLbl.SetText("Клиент можно выключить. Логин и пароль 1С хранятся на сервере в зашифрованном виде.")
			default:
				_ = routeHintLbl.SetText("Для локальной сети, localhost и VPN. Клиент должен быть запущен.")
			}
		}
		if pwdEdit != nil {
			if isServer && isExternal && directRadio != nil && directRadio.Checked() {
				setLineEditCueBannerAlways(pwdEdit, "Пароль (шифруется на сервере)")
			} else {
				setLineEditCueBannerAlways(pwdEdit, pwdPlaceholder)
			}
		}
	}

	selectPlatComboForDir := func(dir string) {
		if platCombo == nil || platComboShowingExternal {
			return
		}
		suppressManualBrowse = true
		defer func() { suppressManualBrowse = false }()
		target := strings.TrimSpace(dir)
		for pi, pd := range platDirs {
			if strings.EqualFold(pd, target) {
				_ = platCombo.SetCurrentIndex(pi)
				lastPlatIdx = pi
				return
			}
		}
		_ = platCombo.SetCurrentIndex(manualPlatIdx)
		lastPlatIdx = manualPlatIdx
	}

	applyPublicationModeUI := func(preserveWarn bool) {
		isExternal := modeCombo != nil && modeCombo.CurrentIndex() == 1
		if connLbl != nil {
			if isExternal {
				_ = connLbl.SetText("URL публикации:")
			} else {
				_ = connLbl.SetText("Строка подключения ИБ:")
			}
		}
		if connEdit != nil {
			curText := strings.TrimSpace(connEdit.Text())
			if isExternal {
				if curText != "" && !isHTTPURLText(curText) {
					savedLocalConn = curText
					_ = connEdit.SetText(savedExternalURL)
				}
				setLineEditCueBannerAlways(connEdit, "https://example.com/base1c/")
			} else {
				if curText != "" && isHTTPURLText(curText) {
					savedExternalURL = curText
					_ = connEdit.SetText(savedLocalConn)
				}
				setLineEditCueBannerAlways(connEdit, `File="C:\Base";  или  Srvr="host";Ref="db";`)
			}
		}
		if platLbl != nil {
			platLbl.SetEnabled(!isExternal)
		}
		if platCombo != nil {
			if isExternal {
				if !platComboShowingExternal {
					suppressManualBrowse = true
					platComboShowingExternal = true
					_ = platCombo.SetModel([]string{"Локальная платформа не требуется"})
					_ = platCombo.SetCurrentIndex(0)
					suppressManualBrowse = false
				}
				platCombo.SetEnabled(false)
			} else {
				if platComboShowingExternal {
					suppressManualBrowse = true
					platComboShowingExternal = false
					_ = platCombo.SetModel(platLabels)
					suppressManualBrowse = false
					if platEdit != nil {
						selectPlatComboForDir(platEdit.Text())
					}
				}
				platCombo.SetEnabled(true)
			}
		}
		if platDirLbl != nil {
			platDirLbl.SetEnabled(!isExternal)
		}
		if platEdit != nil {
			platEdit.SetEnabled(!isExternal)
		}
		if platBrowseBtn != nil {
			platBrowseBtn.SetEnabled(!isExternal)
		}
		if reuseLbl != nil {
			reuseLbl.SetEnabled(!isExternal)
		}
		if reuseCombo != nil {
			reuseCombo.SetEnabled(!isExternal)
		}
		if t1Lbl != nil {
			t1Lbl.SetEnabled(!isExternal)
		}
		if t1Edit != nil {
			t1Edit.SetEnabled(!isExternal)
		}
		if !preserveWarn && platWarnLbl != nil {
			if isExternal {
				_ = platWarnLbl.SetText("")
			} else if platEdit != nil && strings.TrimSpace(platEdit.Text()) != "" {
				curDir := strings.TrimSpace(platEdit.Text())
				if platCombo != nil && platCombo.CurrentIndex() == manualPlatIdx {
					_ = platWarnLbl.SetText("Каталог платформы: " + curDir)
				} else {
					_ = platWarnLbl.SetText("")
				}
			} else if len(platDirs) == 0 {
				_ = platWarnLbl.SetText("64-битная платформа 1С не найдена — выберите папку вручную или «Внешний URL».")
			} else {
				_ = platWarnLbl.SetText("")
			}
		}
		if updateRouteUI != nil {
			updateRouteUI(true)
		}
	}

	pickPlatformFolder := func() bool {
		if dlg == nil {
			return false
		}
		chosen, err := openDirectory(dlg.Handle())
		if err != nil {
			walk.MsgBox(dlg, title, err.Error(), walk.MsgBoxIconError)
			return false
		}
		chosen = strings.TrimSpace(chosen)
		if chosen == "" {
			return false
		}
		// If user picked version root (e.g. C:\Program Files\1cv8\8.5.1.1343), auto-descend to \bin when wsap24.dll is there.
		if _, err := os.Stat(filepath.Join(chosen, "wsap24.dll")); err != nil {
			if _, binErr := os.Stat(filepath.Join(chosen, "bin", "wsap24.dll")); binErr == nil {
				chosen = filepath.Join(chosen, "bin")
			}
		}
		_ = platEdit.SetText(chosen)
		selectPlatComboForDir(chosen)
		if _, err := data1c.ValidateWsap64(chosen); err != nil {
			_ = platWarnLbl.SetText("Внимание: " + err.Error())
		} else {
			_ = platWarnLbl.SetText("Каталог платформы: " + chosen)
		}
		return true
	}

	buildCandidateConfig := func(requireTargetMode bool) (data1c.DataSourceConfig, error) {
		name := strings.TrimSpace(nameEdit.Text())
		id := strings.TrimSpace(idEdit.Text())
		if id == "" && name != "" {
			id = slugifyDataSourceID(name)
		}
		if requireTargetMode && id == "" {
			return data1c.DataSourceConfig{}, fmt.Errorf("Укажите название или ID базы.")
		}
		if name == "" {
			name = id
		}
		rawConn := strings.TrimSpace(connEdit.Text())
		if rawConn == "" {
			if modeCombo.CurrentIndex() == 1 {
				return data1c.DataSourceConfig{}, fmt.Errorf("Укажите внешний URL публикации (например, https://example.com/base1c/).")
			}
			return data1c.DataSourceConfig{}, fmt.Errorf(`Укажите строку подключения ИБ (File="..."; или Srvr="...";Ref="...";) либо внешний URL.`)
		}

		selectedTarget := modeTiles.Selected()
		if requireTargetMode && selectedTarget != "local" && selectedTarget != "remote" {
			return data1c.DataSourceConfig{}, fmt.Errorf("Выберите режим подключения: Локальный MCP или Сервер BSL Hub.")
		}

		mode := data1c.ModeLiteApache
		if modeCombo.CurrentIndex() == 1 {
			mode = data1c.ModeExternalURL
		}
		inferredMode, kind := data1c.DetectKindFromConn(rawConn)
		if mode == data1c.ModeLiteApache && inferredMode == data1c.ModeExternalURL &&
			(strings.HasPrefix(strings.ToLower(rawConn), "http://") || strings.HasPrefix(strings.ToLower(rawConn), "https://")) {
			mode = data1c.ModeExternalURL
		}

		var platBin, connStr, extURL string
		if mode == data1c.ModeLiteApache {
			platBin = strings.TrimSpace(platEdit.Text())
			connStr = rawConn
			if _, err := data1c.ValidateWsap64(platBin); err != nil {
				return data1c.DataSourceConfig{}, err
			}
		} else {
			if isWantServerDirect(mode) {
				if !isHTTPURLText(rawConn) {
					return data1c.DataSourceConfig{}, fmt.Errorf("некорректный внешний URL публикации (ожидается https://...)")
				}
			} else {
				if _, err := data1c.ResolveExternalEndpoint(rawConn); err != nil {
					return data1c.DataSourceConfig{}, err
				}
			}
			extURL = rawConn
			kind = data1c.KindServer
		}

		reuse := data1c.ReuseAutoUse
		if reuseCombo != nil && reuseCombo.CurrentIndex() == 1 {
			reuse = data1c.ReuseDontUse
		}
		t1Parsed, _ := strconv.Atoi(strings.TrimSpace(t1Edit.Text()))
		if t1Parsed <= 0 {
			t1Parsed = data1c.DefaultT1Seconds
		}

		var repos []string
		for i, name := range repoNames {
			if repoChks[i] != nil && repoChks[i].Checked() {
				repos = append(repos, name)
			}
		}

		privacyMode := data1c.PrivacyModeMasked
		if privacyChk != nil && !privacyChk.Checked() {
			privacyMode = data1c.PrivacyModeOff
		}
		var maskCols []string
		if maskColsEdit != nil {
			for _, part := range strings.Split(maskColsEdit.Text(), ",") {
				if s := strings.TrimSpace(part); s != "" {
					maskCols = append(maskCols, s)
				}
			}
		}

		return data1c.DataSourceConfig{
			ID:                 id,
			Name:               name,
			Mode:               mode,
			Kind:               kind,
			ConnectionString:   connStr,
			ExternalURL:        extURL,
			PlatformBinDir:     platBin,
			Username:           strings.TrimSpace(userEdit.Text()),
			Repositories:       repos,
			ReuseSessions:      reuse,
			TimeoutSeconds:     t1Parsed,
			IdleStopSeconds:    initial.IdleStopSeconds,
			Maintenance:        initial.Maintenance,
			EnableLocal:        selectedTarget == "local",
			EnableRemote:       selectedTarget == "remote",
			ExpectedInfobaseID: initial.ExpectedInfobaseID,
			PrivacyMode:        privacyMode,
			MaskColumns:        maskCols,
		}, nil
	}

	runConnectionTest := func() {
		if a.dataLayer == nil || a.dataLayer.pm == nil {
			return
		}
		cfg, err := buildCandidateConfig(false)
		if err != nil {
			if testStatusLbl != nil {
				_ = testStatusLbl.SetText("Ошибка: " + compactText(err.Error(), 85))
				testStatusLbl.SetToolTipText(err.Error())
			}
			return
		}
		wantDirect := isWantServerDirect(cfg.Mode)
		pwd := pwdEdit.Text()
		if !wantDirect && !isNew && pwd == "" && initial.ID != "" {
			if saved, loadErr := a.dataLayer.pm.Vault().Load(initial.ID); loadErr == nil {
				pwd = saved
			}
		}
		if !isNew && cfg.ID == "" {
			cfg.ID = initial.ID
		}
		if wantDirect && !isNew && serverHasPwd && pwd == "" {
			if strings.TrimRight(strings.TrimSpace(cfg.ExternalURL), "/") != strings.TrimRight(strings.TrimSpace(initial.ExternalURL), "/") ||
				strings.TrimSpace(cfg.Username) != strings.TrimSpace(initial.Username) {
				msg := "URL или логин изменились — введите пароль заново"
				if testStatusLbl != nil {
					_ = testStatusLbl.SetText("Ошибка: " + msg)
					testStatusLbl.SetToolTipText(msg)
				}
				return
			}
		}

		probeMu.Lock()
		if probeRunning {
			probeMu.Unlock()
			return
		}
		probeRunning = true
		callCtx, callCancel := context.WithTimeout(probeCtx, 25*time.Second)
		probeCancel = callCancel
		probeMu.Unlock()

		if testBtn != nil {
			testBtn.SetEnabled(false)
		}
		if testStatusLbl != nil {
			if wantDirect {
				_ = testStatusLbl.SetText("Проверка подключения с сервера BSL Hub…")
			} else {
				_ = testStatusLbl.SetText("Проверка подключения…")
			}
			testStatusLbl.SetToolTipText("")
		}

		go func() {
			defer callCancel()
			var res data1c.CallResult
			if wantDirect {
				tok, tokErr := a.hubBearerToken(callCtx)
				if tokErr != nil {
					res = data1c.CallResult{OK: false, ErrorCode: "auth_error", Error: tokErr.Error()}
				} else {
					testID := ""
					if !isNew {
						testID = initial.ID
					}
					probeRes, apiErr := a.dataLayer.serverDirectCli.Test(callCtx, a.config.Hub, tok, data1c.ServerDirectTestRequest{
						ID:       testID,
						URL:      cfg.ExternalURL,
						Username: cfg.Username,
						Password: pwd,
					})
					if apiErr != nil {
						res = data1c.CallResult{OK: false, ErrorCode: "hub_error", Error: apiErr.Error()}
					} else {
						res = probeRes
					}
				}
			} else {
				res = a.dataLayer.pm.TestConnection(callCtx, cfg, pwd)
			}

			probeMu.Lock()
			probeRunning = false
			probeCancel = nil
			probeMu.Unlock()

			if dlg == nil || dlg.IsDisposed() || probeCtx.Err() != nil {
				return
			}
			shortMsg, fullMsg := formatProbeResult(res)
			if wantDirect && !res.OK {
				if data1c.IsDirectURLForbiddenByPolicy(res.Error) {
					shortMsg = data1c.DirectURLForbiddenMessage
					fullMsg = data1c.DirectURLForbiddenMessage + " (либо выберите «Через этот ПК (релей)»)."
				} else if res.ErrorCode != "password_required" && res.ErrorCode != "unauthorized" && res.ErrorCode != "forbidden" {
					hint := " Если база в локальной сети или VPN, выберите «Через этот ПК (релей)»."
					fullMsg += hint
					shortMsg = "Сервер не видит этот адрес — для локальной сети/VPN выберите «Через этот ПК»"
				}
			}
			dlg.Synchronize(func() {
				if dlg == nil || dlg.IsDisposed() {
					return
				}
				if testBtn != nil {
					testBtn.SetEnabled(true)
				}
				if testStatusLbl != nil {
					_ = testStatusLbl.SetText(shortMsg)
					testStatusLbl.SetToolTipText(fullMsg)
				}
			})
		}()
	}

	const labelW = 152
	initialConnLabel := "Строка подключения ИБ:"
	initialConnCue := `File="C:\Base";  или  Srvr="host";Ref="db";`
	if modeIdx == 1 {
		initialConnLabel = "URL публикации:"
		initialConnCue = "https://example.com/base1c/"
	}

	var mainTabChildren []d.Widget
	if isNew && len(ibases) > 0 {
		mainTabChildren = append(mainTabChildren, d.Composite{
			Layout: d.HBox{MarginsZero: true, Spacing: 8},
			Children: []d.Widget{
				d.Label{Text: "Из списка 1С (ibases.v8i):", MinSize: d.Size{Width: labelW + 10}},
				d.ComboBox{
					AssignTo:      &ibaseCombo,
					Model:         ibaseLabels,
					CurrentIndex:  0,
					StretchFactor: 1,
					OnCurrentIndexChanged: func() {
						if ibaseCombo == nil {
							return
						}
						idx := ibaseCombo.CurrentIndex() - 1
						if idx < 0 || idx >= len(ibases) {
							return
						}
						entry := ibases[idx]
						_ = nameEdit.SetText(entry.Name)
						_ = idEdit.SetText(slugifyDataSourceID(entry.Name))
						if entry.Mode == data1c.ModeExternalURL {
							_ = modeCombo.SetCurrentIndex(1)
							_ = connEdit.SetText(entry.ExternalURL)
							applyPublicationModeUI(false)
						} else {
							_ = modeCombo.SetCurrentIndex(0)
							_ = connEdit.SetText(entry.ConnectionString)
							applyPublicationModeUI(true)
							matched, warn, ok := data1c.MatchPlatformVersion(entry.Version, platforms)
							if ok {
								_ = platEdit.SetText(matched.BinDir)
								selectPlatComboForDir(matched.BinDir)
								if entry.Version != "" {
									_ = platWarnLbl.SetText(fmt.Sprintf("Подобрана 64-bit платформа %s (по Version=%s из ibases.v8i).", matched.Version, entry.Version))
								} else {
									_ = platWarnLbl.SetText(fmt.Sprintf("Выбрана новейшая 64-bit платформа %s.", matched.Version))
								}
							} else {
								_ = platEdit.SetText("")
								selectPlatComboForDir("")
								_ = platWarnLbl.SetText("Внимание: " + warn)
							}
						}
					},
				},
			},
		})
	}

	mainTabChildren = append(mainTabChildren,
		d.LinkLabel{
			Text: `В базу нужно загрузить расширение <a id="cfe">BSLDataMCP.cfe</a> · <a id="guide">Как правильно подключить базу</a>`,
			OnLinkActivated: func(link *walk.LinkLabelLink) {
				switch link.Id() {
				case "cfe":
					a.revealDataExtensionInExplorer()
				case "guide":
					a.openHowToConnectDB()
				}
			},
		},
		d.GroupBox{
			Title:  "Подключение",
			Layout: d.VBox{Margins: d.Margins{Left: 10, Top: 6, Right: 10, Bottom: 8}, Spacing: 6},
			Children: []d.Widget{
				d.Composite{
					Layout: d.Grid{Columns: 2, Spacing: 6, MarginsZero: true},
					Children: []d.Widget{
						d.Label{Text: "Название:", MinSize: d.Size{Width: labelW}},
						d.LineEdit{AssignTo: &nameEdit, Text: initial.Name},

						d.Label{Text: "Способ публикации:", MinSize: d.Size{Width: labelW}},
						d.ComboBox{
							AssignTo:     &modeCombo,
							Model:        modes,
							CurrentIndex: modeIdx,
							OnCurrentIndexChanged: func() {
								applyPublicationModeUI(false)
							},
						},

						d.Label{AssignTo: &connLbl, Text: initialConnLabel, MinSize: d.Size{Width: labelW}},
						d.LineEdit{
							AssignTo:  &connEdit,
							Text:      connInitial,
							CueBanner: initialConnCue,
							OnTextChanged: func() {
								if isNew && !userPickedRoute && updateRouteUI != nil {
									updateRouteUI(true)
								}
							},
						},

						d.Label{AssignTo: &platLbl, Text: "Платформа 1С (64-bit):", MinSize: d.Size{Width: labelW}},
						d.ComboBox{
							AssignTo: &platCombo,
							Model:    platLabels,
							OnCurrentIndexChanged: func() {
								if platCombo == nil || platEdit == nil || platComboShowingExternal {
									return
								}
								idx := platCombo.CurrentIndex()
								if idx >= 0 && idx < len(platDirs) {
									lastPlatIdx = idx
									_ = platEdit.SetText(platDirs[idx])
									if platWarnLbl != nil && (modeCombo == nil || modeCombo.CurrentIndex() == 0) {
										_ = platWarnLbl.SetText("")
									}
									return
								}
								if idx == manualPlatIdx && !suppressManualBrowse {
									if !pickPlatformFolder() && lastPlatIdx >= 0 && lastPlatIdx < len(platDirs) {
										suppressManualBrowse = true
										_ = platCombo.SetCurrentIndex(lastPlatIdx)
										suppressManualBrowse = false
									}
								}
							},
						},
					},
				},
				d.Label{AssignTo: &platWarnLbl, Text: "", EllipsisMode: d.EllipsisEnd},
			},
		},
		d.GroupBox{
			Title:  "Учётные данные",
			Layout: d.HBox{Margins: d.Margins{Left: 10, Top: 6, Right: 10, Bottom: 8}, Spacing: 8},
			Children: []d.Widget{
				d.Label{Text: "Пользователь:"},
				d.LineEdit{AssignTo: &userEdit, Text: initial.Username, StretchFactor: 1, CueBanner: "ai_reader"},
				d.Label{Text: "Пароль:"},
				d.LineEdit{AssignTo: &pwdEdit, PasswordMode: true, StretchFactor: 1, CueBanner: pwdPlaceholder},
			},
		},
		d.Label{Text: "Куда подключить", Font: d.Font{Family: "Segoe UI", PointSize: 9, Bold: true}},
		modeTiles.widgetDecl(),
		leftCheckBox(d.CheckBox{
			AssignTo:    &privacyChk,
			Text:        "Обфусцировать строковые данные (рекомендуется)",
			Checked:     privacyInitialChecked,
			ToolTipText: "Скрывать наименования, ПДн, комментарии и строки регистров сведений детерминированными токенами «str:...» на уровне BSL Hub (требует расширение BSLDataMCP 0.2.0+).",
		}),
	)

	if isNew {
		mainTabChildren = append(mainTabChildren, d.Composite{
			AssignTo: &routeBox,
			Visible:  initialTileID == "remote",
			Layout:   d.VBox{MarginsZero: true, Spacing: 4},
			Children: []d.Widget{
				d.Label{Text: "Как подключаться к базе", Font: d.Font{Family: "Segoe UI", PointSize: 9, Bold: true}},
				d.Composite{
					Layout: d.HBox{MarginsZero: true, Spacing: 18},
					Children: []d.Widget{
						d.RadioButton{
							AssignTo: &directRadio,
							Text:     "Напрямую с сервера",
							OnClicked: func() {
								userPickedRoute = true
								if relayRadio != nil {
									relayRadio.SetChecked(false)
								}
								updateRouteUI(false)
							},
						},
						d.RadioButton{
							AssignTo: &relayRadio,
							Text:     "Через этот ПК (релей)",
							OnClicked: func() {
								userPickedRoute = true
								if directRadio != nil {
									directRadio.SetChecked(false)
								}
								updateRouteUI(false)
							},
						},
						d.HSpacer{},
					},
				},
				d.Label{AssignTo: &routeHintLbl, Text: "", EllipsisMode: d.EllipsisEnd},
			},
		})
	} else {
		mainTabChildren = append(mainTabChildren, d.Composite{
			AssignTo: &routeBox,
			Visible:  initialTileID == "remote",
			Layout:   d.VBox{MarginsZero: true, Spacing: 2},
			Children: []d.Widget{
				d.Label{AssignTo: &routeHintLbl, Text: "", EllipsisMode: d.EllipsisEnd},
			},
		})
	}
	if !canSaveMode {
		mainTabChildren = append(mainTabChildren, d.Label{
			Text: "Сейчас недоступны оба режима: добавьте компоненты локального MCP рядом с программой или войдите на сервер в Настройках.",
		})
	}
	mainTabChildren = append(mainTabChildren, d.VSpacer{})

	var reposSectionWidget d.Widget
	if len(repoNames) > 0 {
		chkWidgets := make([]d.Widget, 0, len(repoNames))
		for i, name := range repoNames {
			idx := i
			chkWidgets = append(chkWidgets, leftCheckBox(d.CheckBox{
				AssignTo: &repoChks[idx],
				Text:     name,
				Checked:  repoCheckedMap[name],
			}))
		}
		reposSectionWidget = d.ScrollView{
			MinSize:  d.Size{Height: 84},
			MaxSize:  d.Size{Height: 132},
			Layout:   d.VBox{Margins: d.Margins{Left: 6, Top: 4, Right: 6, Bottom: 4}, Spacing: 4},
			Children: chkWidgets,
		}
	} else {
		reposSectionWidget = d.Label{Text: "Добавленных репозиториев пока нет — привязку можно задать позже."}
	}

	advTabChildren := []d.Widget{
		d.GroupBox{
			Title:  "Публикация (lite-apache)",
			Layout: d.Grid{Columns: 2, Spacing: 6, Margins: d.Margins{Left: 10, Top: 6, Right: 10, Bottom: 8}},
			Children: []d.Widget{
				d.Label{AssignTo: &platDirLbl, Text: "Каталог bin платформы:", MinSize: d.Size{Width: labelW}},
				d.Composite{
					Layout: d.HBox{MarginsZero: true, Spacing: 6},
					Children: []d.Widget{
						d.LineEdit{
							AssignTo:      &platEdit,
							Text:          initial.PlatformBinDir,
							StretchFactor: 1,
							CueBanner:     `C:\Program Files\1cv8\8.5.1.xxxx\bin`,
						},
						d.PushButton{
							AssignTo:  &platBrowseBtn,
							Text:      "Обзор…",
							MinSize:   d.Size{Width: 74},
							MaxSize:   d.Size{Width: 74},
							OnClicked: func() { _ = pickPlatformFolder() },
						},
					},
				},

				d.Label{AssignTo: &reuseLbl, Text: "Режим сеансов:", MinSize: d.Size{Width: labelW}},
				d.ComboBox{AssignTo: &reuseCombo, Model: reuses, CurrentIndex: reuseIdx},

				d.Label{AssignTo: &t1Lbl, Text: "Таймаут запроса T1 (сек):", MinSize: d.Size{Width: labelW}},
				d.Composite{
					Layout: d.HBox{MarginsZero: true, Spacing: 8},
					Children: []d.Widget{
						d.LineEdit{
							AssignTo:    &t1Edit,
							Text:        strconv.Itoa(t1Val),
							MinSize:     d.Size{Width: 72},
							MaxSize:     d.Size{Width: 72},
							ToolTipText: "Максимальное время ожидания ответа MCP (для файловой ИБ по T1 процесс lite-apache завершается принудительно).",
						},
						d.HSpacer{},
					},
				},
			},
		},
		d.GroupBox{
			Title:  "Метаданные MCP",
			Layout: d.VBox{Margins: d.Margins{Left: 10, Top: 6, Right: 10, Bottom: 8}, Spacing: 8},
			Children: []d.Widget{
				d.Composite{
					Layout: d.HBox{MarginsZero: true, Spacing: 8},
					Children: []d.Widget{
						d.Label{Text: "ID источника:", MinSize: d.Size{Width: labelW}},
						d.LineEdit{
							AssignTo:      &idEdit,
							Text:          initial.ID,
							ReadOnly:      !isNew,
							StretchFactor: 1,
							CueBanner:     "Заполняется автоматически из названия",
						},
					},
				},
				d.Composite{
					Layout: d.HBox{MarginsZero: true, Spacing: 8},
					Children: []d.Widget{
						d.Label{Text: "Доп. скрытые колонки:", MinSize: d.Size{Width: labelW}},
						d.LineEdit{
							AssignTo:      &maskColsEdit,
							Text:          strings.Join(initial.MaskColumns, ", "),
							StretchFactor: 1,
							CueBanner:     "через запятую, например: Код, Артикул",
							ToolTipText:   "Колонки, которые нужно принудительно обфусцировать даже если они относятся к стандартным Код/Номер/Артикул.",
						},
					},
				},
				d.Label{Text: "Привязанные репозитории (подсказка для ИИ, какие конфигурации относятся к этой базе):"},
				reposSectionWidget,
			},
		},
		d.VSpacer{},
	}

	var dlgIcon walk.Image
	if a.window != nil {
		dlgIcon = a.window.Icon()
	}

	err := d.Dialog{
		AssignTo:      &dlg,
		Title:         ternaryStr(isNew, "Добавить базу 1С", "Настройки базы 1С"),
		Icon:          dlgIcon,
		MinSize:       d.Size{Width: 620, Height: 530},
		Layout:        d.VBox{Margins: d.Margins{Left: 14, Top: 12, Right: 14, Bottom: 12}, Spacing: 8},
		DefaultButton: &saveBtn,
		CancelButton:  &cancelBtn,
		Children: []d.Widget{
			d.TabWidget{
				Pages: []d.TabPage{
					{
						Title:    "Основные",
						Layout:   d.VBox{Margins: d.Margins{Left: 10, Top: 10, Right: 10, Bottom: 10}, Spacing: 8},
						Children: mainTabChildren,
					},
					{
						Title:    "Дополнительно",
						Layout:   d.VBox{Margins: d.Margins{Left: 10, Top: 10, Right: 10, Bottom: 10}, Spacing: 10},
						Children: advTabChildren,
					},
				},
			},
			d.Label{AssignTo: &testStatusLbl, Text: "", EllipsisMode: d.EllipsisEnd},
			d.Composite{
				Layout: d.HBox{MarginsZero: true, Spacing: 8},
				Children: []d.Widget{
					d.PushButton{
						AssignTo:    &testBtn,
						Text:        "Проверить подключение",
						MinSize:     d.Size{Width: 158},
						ToolTipText: "Выполнить пробный ping базы 1С с текущими параметрами, не закрывая окно.",
						OnClicked:   runConnectionTest,
					},
					d.HSpacer{},
					d.PushButton{
						AssignTo: &saveBtn,
						Text:     "Сохранить",
						Enabled:  canSaveMode,
						MinSize:  d.Size{Width: 96},
						OnClicked: func() {
							cfg, err := buildCandidateConfig(true)
							if err != nil {
								walk.MsgBox(dlg, title, err.Error(), walk.MsgBoxIconWarning)
								return
							}
							wantDirect := isWantServerDirect(cfg.Mode)
							pwd := pwdEdit.Text()
							if wantDirect && !isNew && serverHasPwd && pwd == "" {
								if strings.TrimRight(strings.TrimSpace(cfg.ExternalURL), "/") != strings.TrimRight(strings.TrimSpace(initial.ExternalURL), "/") ||
									strings.TrimSpace(cfg.Username) != strings.TrimSpace(initial.Username) {
									walk.MsgBox(dlg, title, "URL или логин изменились — введите пароль заново.", walk.MsgBoxIconWarning)
									return
								}
							}
							outCfg = cfg
							outPwd = pwd
							pwdChanged = isNew || outPwd != ""
							outServerDirect = wantDirect
							accepted = true
							dlg.Accept()
						},
					},
					d.PushButton{
						AssignTo:  &cancelBtn,
						Text:      "Отмена",
						MinSize:   d.Size{Width: 96},
						OnClicked: func() { dlg.Cancel() },
					},
				},
			},
		},
	}.Create(owner)
	if err != nil {
		walk.MsgBox(owner, title, err.Error(), walk.MsgBoxIconError)
		return initial, "", false, false, false
	}

	if !isNew && isServerDirect && modeCombo != nil {
		modeCombo.SetEnabled(false)
	}
	// Pre-select current platform in combo if matching (without opening folder browser).
	selectPlatComboForDir(initial.PlatformBinDir)
	suppressManualBrowse = false
	applyPublicationModeUI(false)
	updateRouteUI(true)

	dlg.Run()

	probeMu.Lock()
	if probeCancel != nil {
		probeCancel()
	}
	probeMu.Unlock()
	cancelProbe()
	return outCfg, outPwd, pwdChanged, outServerDirect, accepted
}

func slugifyDataSourceID(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else if r == ' ' || r == '.' || r == '/' || r == '\\' {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" {
		out = fmt.Sprintf("db-%d", time.Now().Unix())
	}
	return out
}

func ternaryStr(cond bool, a, b string) string {
	if cond {
		return a
	}
	return b
}
