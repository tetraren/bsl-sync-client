package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"bsl-sync-client/internal/patchdiff"
	"bsl-sync-client/internal/syncclient"
	"github.com/lxn/walk"
	d "github.com/lxn/walk/declarative"
	"github.com/lxn/win"
	"golang.org/x/sys/windows"
)

const title = "BSL Sync Client"

type task struct {
	cancel   context.CancelFunc
	done     chan struct{}
	project  syncclient.Project
	checks   chan syncclient.Check
	progress syncclient.Progress
}

type projectWorkers struct {
	ctx      context.Context
	stop     context.CancelFunc
	engine   *syncclient.Engine
	previous <-chan struct{}
	group    sync.WaitGroup
}

type application struct {
	ctx          context.Context
	stop         context.CancelFunc
	shuttingDown atomic.Bool
	dir          string
	exe         string
	config      syncclient.Config
	db          *syncclient.Database
	diff        *patchdiff.Store
	errors      *slog.Logger
	oauth       *syncclient.OAuth
	signed          bool
	stopVersion     context.CancelFunc
	stopUpdateCheck context.CancelFunc
	busy            bool
	dropHandling bool
	cancelAuth  context.CancelFunc
	operations  sync.WaitGroup

	tasks         map[string]*task
	generation    int
	workers       *projectWorkers
	workersDone   <-chan struct{}
	removals      map[string]*activeRemoval
	removalErrors map[string]string
	reindexing    string
	progress      map[string]syncclient.Progress
	partialErrors map[string]int
	patchStates   map[string]repoPatchState
	patchSem      chan struct{}
	model         *repoTableModel

	window                          *walk.MainWindow
	uiDispatch                      func(func()) // optional test hook mimicking walk's async Synchronize
	tray                            *walk.NotifyIcon
	exit                            bool
	session                         *walk.TextLabel
	localSession                    *walk.TextLabel
	sign, copyMCPButton, pause      *walk.PushButton
	openFolderButton                *walk.PushButton
	table                           *walk.TableView
	repoLocation                    *walk.Label
	journal                         *walk.TextEdit
	events                          []string
	lastJournalError                string
	addButton, actionsButton, check, patchButton *walk.PushButton
	versionLink                                  *versionLinkWidget
	statusLabel                                  *walk.Label
	statusHint                                   string
	conversion                      *conversion
	local                           *localClient
	localInfo                       localRuntimeInfo
	localProgress                   map[string]syncclient.ProjectStatus
	localTrackers                   map[string]*localEventTracker
	dataLayer                       *dataAppLayer
}

func main() {
	runtime.LockOSThread()
	startInTray := flag.Bool("tray", false, "start with settings hidden")
	dataPrivacy := flag.String("data-privacy", "", "override local BSL Hub data privacy policy: default_on, enforced, or default_off")
	dataPrivacySaltFile := flag.String("data-privacy-salt-file", "", "override local BSL Hub data privacy salt file path")
	codeRedact := flag.String("code-redact", "", "override local BSL Hub code secret redaction mode: on, enforced, or off")
	codeRedactRulesFile := flag.String("code-redact-rules-file", "", "override local BSL Hub code redaction rules JSON path")
	flag.Parse()
	if err := run(*startInTray, strings.TrimSpace(*dataPrivacy), strings.TrimSpace(*dataPrivacySaltFile), strings.TrimSpace(*codeRedact), strings.TrimSpace(*codeRedactRulesFile)); err != nil {
		walk.MsgBox(nil, title, err.Error(), walk.MsgBoxIconError)
	}
}

func run(startInTray bool, cliDataPrivacy, cliDataPrivacySaltFile, cliCodeRedact, cliCodeRedactRulesFile string) (runErr error) {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	dir, err := dataDirectory(exe)
	if err != nil {
		return err
	}
	lock, err := lockInstance(dir)
	if err != nil {
		return fmt.Errorf("не удалось открыть папку настроек. Возможно, клиент уже запущен: %w", err)
	}
	defer windows.CloseHandle(lock)
	errorLog, err := openErrorLog(dir)
	if err != nil {
		return fmt.Errorf("не удалось открыть журнал ошибок: %w", err)
	}
	logger := slog.New(slog.NewTextHandler(errorLog, &slog.HandlerOptions{Level: slog.LevelError}))
	ctx, stop := context.WithCancel(context.Background())
	logDone := make(chan struct{})
	go func() {
		defer close(logDone)
		errorLog.run(ctx)
	}()
	defer func() {
		stop()
		<-logDone
		if runErr != nil {
			logger.Error("Запуск клиента завершился ошибкой", "error", runErr)
		}
	}()
	config, err := loadConfig(dir)
	if err != nil {
		return fmt.Errorf("не удалось прочитать настройки: %w", err)
	}
	if cliDataPrivacy != "" {
		config.DataPrivacyPolicy = cliDataPrivacy
	}
	if cliDataPrivacySaltFile != "" {
		config.DataPrivacySaltFile = cliDataPrivacySaltFile
	}
	if cliCodeRedact != "" {
		config.CodeRedactMode = cliCodeRedact
	}
	if cliCodeRedactRulesFile != "" {
		config.CodeRedactRulesFile = cliCodeRedactRulesFile
	}
	db, err := syncclient.OpenDatabase(filepath.Join(dir, "sync.db"))
	if err != nil {
		return fmt.Errorf("не удалось открыть локальную базу: %w", err)
	}
	defer db.Close()
	diffStore, err := patchdiff.Open(filepath.Join(dir, "diff.db"))
	if err != nil {
		return fmt.Errorf("не удалось открыть базу изменений diff.db: %w", err)
	}
	defer diffStore.Close()
	// rsrc assigns ID 1 to the manifest and ID 2 to the icon group.
	icon, err := walk.NewIconFromResourceId(2)
	if err != nil {
		return fmt.Errorf("не удалось загрузить значок приложения: %w", err)
	}
	defer icon.Dispose()
	a := &application{
		ctx:           ctx,
		stop:          stop,
		dir:           dir,
		exe:           exe,
		config:        config,
		db:            db,
		diff:          diffStore,
		errors:        logger,
		removals:      make(map[string]*activeRemoval),
		removalErrors: make(map[string]string),
		partialErrors: make(map[string]int),
		patchStates:   make(map[string]repoPatchState),
		patchSem:      make(chan struct{}, 1),
		model:         &repoTableModel{},
	}
	a.versionLink = newVersionLinkWidget(syncclient.ReadSuiteVersion(filepath.Dir(exe)), func(target string) {
		if err := openBrowser(target); err != nil {
			a.showError(err)
		}
	})
	a.reconcileStaleImportOnStartup()
	if err := a.createWindow(icon); err != nil {
		a.versionLink.Dispose()
		return err
	}
	defer a.versionLink.Dispose()
	defer a.window.Dispose()
	if err := a.createTray(icon); err != nil {
		return err
	}
	defer a.tray.Dispose()
	a.startLocalMCP()
	a.restoreSession()
	a.reconcileReplacedFoldersOnStartup()
	a.loadProgress()
	a.loadPartialErrors()
	a.updateLocalHeader()
	a.updatePauseButton()
	a.restartWorkers()
	a.startDataLayer()
	a.resumePendingRemovals()
	a.checkInactiveFolders()
	a.refreshAllPatchStates()
	a.checkSuiteUpdateOnStartup()
	if !startInTray {
		a.show()
	}
	a.window.Run()
	a.beginShutdown()
	// Terminate local child processes (bsl-sync-hub.exe and java.exe) immediately and wait for exit
	// confirmation before finishing process teardown.
	if a.dataLayer != nil {
		a.dataLayer.stopAll()
	}
	if a.local != nil {
		a.local.stopRuntime()
	}
	waitDone := make(chan struct{})
	go func() {
		defer close(waitDone)
		if a.workersDone != nil {
			<-a.workersDone
		}
		a.operations.Wait()
	}()
	select {
	case <-waitDone:
	case <-time.After(6 * time.Second):
		a.errors.Error("Завершение фоновых операций при закрытии превысило таймаут")
		if a.local != nil {
			a.local.stopRuntime()
		}
		_ = a.tray.Dispose()
		_ = diffStore.Close()
		_ = db.Close()
		_ = windows.CloseHandle(lock)
		os.Exit(0)
	}
	return nil
}

func (a *application) runOnUI(fn func()) bool {
	if a.shuttingDown.Load() || a.ctx.Err() != nil {
		return false
	}
	if a.uiDispatch != nil {
		a.uiDispatch(func() {
			if a.shuttingDown.Load() || a.ctx.Err() != nil {
				return
			}
			fn()
		})
		return true
	}
	if a.window == nil || a.window.IsDisposed() {
		return false
	}
	a.window.Synchronize(func() {
		if a.shuttingDown.Load() || a.ctx.Err() != nil || a.window == nil || a.window.IsDisposed() {
			return
		}
		fn()
	})
	return true
}

func (a *application) beginShutdown() {
	a.shuttingDown.Store(true)
	if a.tray != nil {
		_ = a.tray.SetVisible(false)
	}
	if a.stop != nil {
		a.stop()
	}
	if a.cancelAuth != nil {
		a.cancelAuth()
	}
	if a.stopUpdateCheck != nil {
		a.stopUpdateCheck()
	}
	a.cancelRemovals()
	if a.local != nil {
		a.local.signal()
	}
	if a.dataLayer != nil {
		a.dataLayer.notifyChanged()
	}
}

func (a *application) detectLocalCapabilities() syncclient.LocalCapabilities {
	return syncclient.DetectLocalCapabilities(filepath.Dir(a.exe))
}

func (a *application) remoteAvailable() bool {
	return syncclient.ValidateConnection(a.config) == nil && a.signed
}

func (a *application) createWindow(icon *walk.Icon) error {
	window := d.MainWindow{
		AssignTo: &a.window,
		Title:    title,
		Icon:     icon,
		Visible:  false,
		MinSize:     d.Size{Width: 780, Height: 480},
		Size:        d.Size{Width: 900, Height: 600},
		Layout:      d.VBox{Margins: d.Margins{Left: 14, Top: 12, Right: 14, Bottom: 8}, Spacing: 8},
		OnDropFiles: a.onDropFiles,
		Children: []d.Widget{
			d.GroupBox{
				Title:   "Подключения",
				MaxSize: d.Size{Height: 88},
				Layout:  d.VBox{Margins: d.Margins{Left: 10, Top: 6, Right: 10, Bottom: 8}, Spacing: 6},
				Children: []d.Widget{
					d.Composite{MaxSize: d.Size{Height: 26}, Layout: d.HBox{MarginsZero: true, Spacing: 8}, Children: []d.Widget{
						d.TextLabel{
							AssignTo:      &a.localSession,
							Text:          "Локальный MCP: проверка…",
							MinSize:       d.Size{Width: 260},
							MaxSize:       d.Size{Height: 24},
							StretchFactor: 1000,
							NoPrefix:      true,
							TextAlignment: d.AlignHNearVCenter,
						},
						d.PushButton{
							AssignTo:    &a.copyMCPButton,
							Text:        "Копировать URL",
							MinSize:     d.Size{Width: 112},
							MaxSize:     d.Size{Width: 112},
							Alignment:   d.AlignHNearVCenter,
							ToolTipText: "Скопировать адрес локального MCP (Streamable HTTP) в буфер обмена.",
							OnClicked: func() {
								url := a.config.LocalMCPURL()
								if a.localInfo.mcpURL != "" {
									url = a.localInfo.mcpURL
								}
								a.copyToClipboard(url, "Адрес локального MCP скопирован: "+url)
							},
						},
						d.PushButton{
							Text:        "Настройки…",
							ToolTipText: "Настроить локальный MCP, адрес сервера BSL Hub, интервал проверки и импорт CF/CFE.",
							MinSize:     d.Size{Width: 96},
							MaxSize:     d.Size{Width: 96},
							Alignment:   d.AlignHNearVCenter,
							OnClicked:   a.openSettings,
						},
					}},
					d.Composite{MaxSize: d.Size{Height: 26}, Layout: d.HBox{MarginsZero: true, Spacing: 8}, Children: []d.Widget{
						d.TextLabel{
							AssignTo:      &a.session,
							Text:          "Сервер BSL Hub: проверка…",
							MinSize:       d.Size{Width: 260},
							MaxSize:       d.Size{Height: 24},
							StretchFactor: 1000,
							NoPrefix:      true,
							TextAlignment: d.AlignHNearVCenter,
						},
						d.PushButton{
							AssignTo:  &a.sign,
							Text:      "Войти",
							MinSize:   d.Size{Width: 96},
							MaxSize:   d.Size{Width: 96},
							Alignment: d.AlignHNearVCenter,
							OnClicked: a.toggleSignIn,
						},
					}},
				},
			},
			d.VSplitter{
				HandleWidth:   7,
				StretchFactor: 1000,
				Children: []d.Widget{
					d.GroupBox{
						Title:  "Репозитории",
						Layout: d.VBox{Margins: d.Margins{Left: 10, Top: 6, Right: 10, Bottom: 8}, Spacing: 8},
						Children: []d.Widget{
							d.TableView{
								AssignTo:         &a.table,
								Model:            a.model,
								AlternatingRowBG: true,
								ColumnsOrderable: false,
								MinSize:          d.Size{Height: 150},
								StretchFactor:    1000,
								Columns: []d.TableViewColumn{
									{Title: "Репозиторий", Width: 170},
									{Title: "Режим", Width: 145},
									{Title: "Статус", Width: 365},
									{Title: "Индекс", Width: 155},
								},
								OnCurrentIndexChanged: a.showSelection,
								OnItemActivated: func() {
									if _, ds, ok := a.selectedDataSource(); ok {
										a.editDataSourceByID(ds.ID)
										return
									}
									if src, ok := a.selectedServerDirect(); ok {
										if !src.ReadOnly {
											a.editServerDirectByID(src.ID)
										}
										return
									}
									a.editProjectModes()
								},
							},
							d.Composite{MinSize: d.Size{Height: 26}, MaxSize: d.Size{Height: 26}, Layout: d.HBox{MarginsZero: true, Spacing: 8}, Children: []d.Widget{
								d.Label{
									AssignTo:     &a.repoLocation,
									Text:         "Выберите репозиторий или базу 1С либо нажмите «Добавить ▾»",
									EllipsisMode: d.EllipsisEnd,
								},
								d.HSpacer{},
								d.PushButton{
									AssignTo:    &a.openFolderButton,
									Text:        "Открыть папку",
									MinSize:     d.Size{Width: 108},
									MaxSize:     d.Size{Width: 108},
									Enabled:     false,
									ToolTipText: "Открыть папку выбранного репозитория или файловой базы 1С в Проводнике Windows.",
									OnClicked: func() {
										if _, ds, ok := a.selectedDataSource(); ok {
											if dir := a.dataSourceLocalFolder(ds); dir != "" {
												a.openFolderInExplorer(dir)
											}
											return
										}
										if idx, _ := a.selected(); idx >= 0 {
											a.openFolderInExplorer(a.config.Projects[idx].Folder)
										}
									},
								},
							}},
							d.Composite{MaxSize: d.Size{Height: 28}, Layout: d.HBox{MarginsZero: true, Spacing: 8}, Children: []d.Widget{
								d.PushButton{
									AssignTo:    &a.addButton,
									Text:        "Добавить ▾",
									MinSize:     d.Size{Width: 108},
									ToolTipText: "Подключить готовую папку или создать репозиторий из файла CF/CFE.",
									OnClicked:   func() { a.buttonMenu(true) },
								},
								d.PushButton{
									AssignTo:    &a.actionsButton,
									Text:        "Действия ▾",
									MinSize:     d.Size{Width: 108},
									ToolTipText: "Режимы, полная проверка, сборка CF/CFE, перенос и удаление выбранного репозитория.",
									OnClicked:   func() { a.buttonMenu(false) },
								},
								d.PushButton{
									AssignTo:  &a.check,
									Text:      "Проверить сейчас",
									MinSize:   d.Size{Width: 118},
									OnClicked: a.requestCheck,
								},
								d.PushButton{
									AssignTo:  &a.patchButton,
									Text:      "Патч.cf",
									MinSize:   d.Size{Width: 108},
									Visible:   false,
									OnClicked: a.onPatchButtonClicked,
								},
								d.HSpacer{},
								d.PushButton{
									AssignTo:  &a.pause,
									Text:      "Пауза",
									MinSize:   d.Size{Width: 96},
									OnClicked: a.togglePause,
								},
							}},
						},
					},
					d.GroupBox{
						Title:  "События",
						Layout: d.VBox{Margins: d.Margins{Left: 10, Top: 6, Right: 10, Bottom: 8}, Spacing: 6},
						Children: []d.Widget{
							d.TextEdit{AssignTo: &a.journal, ReadOnly: true, VScroll: true, MinSize: d.Size{Height: 120}, StretchFactor: 1000},
							d.Composite{MaxSize: d.Size{Height: 28}, Layout: d.HBox{MarginsZero: true, Spacing: 8}, Children: []d.Widget{
								d.HSpacer{},
								d.PushButton{
									Text:        "Копировать",
									ToolTipText: "Скопировать журнал событий в буфер обмена.",
									OnClicked: func() {
										a.copyToClipboard(strings.Join(a.events, "\r\n"), "Журнал событий скопирован в буфер обмена")
									},
								},
								d.PushButton{
									Text:        "Очистить",
									ToolTipText: "Очистить отображаемый список событий (файлы логов на диске не удаляются).",
									OnClicked: func() {
										a.events = nil
										a.lastJournalError = ""
										_ = a.journal.SetText("")
									},
								},
								d.PushButton{
									Text:        "Папка логов",
									ToolTipText: "Открыть каталог логов локального MCP и ошибок клиента.",
									OnClicked:   a.openLogsFolder,
								},
							}},
						},
					},
				},
			},
			d.Composite{
				MinSize: d.Size{Height: 22},
				MaxSize: d.Size{Height: 22},
				Layout:  d.HBox{Margins: d.Margins{Top: 2}, Spacing: 12},
				Children: []d.Widget{
					a.versionLink.widgetDecl(),
					d.HSpacer{},
					d.Label{
						AssignTo:     &a.statusLabel,
						Text:         "Готово",
						EllipsisMode: d.EllipsisEnd,
					},
				},
			},
		},
	}
	if err := window.Create(); err != nil {
		return err
	}
	a.versionLink.syncWidget()
	a.installContextMenu()
	a.window.Closing().Attach(func(cancel *bool, reason walk.CloseReason) {
		if !a.exit && reason == walk.CloseReasonUser {
			*cancel = true
			a.window.Hide()
			return
		}
		a.beginShutdown()
	})
	a.window.SizeChanged().Attach(func() {
		if a.tray != nil && win.IsIconic(a.window.Handle()) {
			a.window.Hide()
		}
	})
	return nil
}

func (a *application) createTray(icon *walk.Icon) error {
	tray, err := walk.NewNotifyIcon(a.window)
	if err != nil {
		return err
	}
	a.tray = tray
	if err := tray.SetIcon(icon); err != nil {
		tray.Dispose()
		return err
	}
	_ = tray.SetToolTip(title)
	tray.MouseUp().Attach(func(_, _ int, button walk.MouseButton) {
		if button == walk.LeftButton {
			a.show()
		}
	})
	for _, item := range []struct {
		text string
		run  func()
	}{
		{"Открыть окно", a.show},
		{"Проверить все репозитории", func() {
			indices := make([]int, len(a.config.Projects))
			for i := range a.config.Projects {
				indices[i] = i
			}
			a.resetReplacedFolders(indices...)
			for _, job := range a.tasks {
				sendCheck(job, syncclient.Check{})
			}
			if a.local != nil {
				a.local.checkAll()
			}
		}},
		{"Выход", func() {
			if a.conversion != nil {
				a.show()
				return
			}
			a.exit = true
			a.beginShutdown()
			if err := a.window.Close(); err != nil {
				a.showError(err)
			}
		}},
	} {
		action := walk.NewAction()
		_ = action.SetText(item.text)
		action.Triggered().Attach(item.run)
		if err := tray.ContextMenu().Actions().Add(action); err != nil {
			tray.Dispose()
			return err
		}
	}
	if err := tray.SetVisible(true); err != nil {
		tray.Dispose()
		return err
	}
	return nil
}

func (a *application) show() {
	a.window.Show()
	win.ShowWindow(a.window.Handle(), win.SW_RESTORE)
	win.SetForegroundWindow(a.window.Handle())
}

func (a *application) showError(err error) {
	a.errors.Error("Операция клиента завершилась ошибкой", "error", syncclient.ErrorForLog(err))
	a.displayError(err)
}

func (a *application) displayError(err error) {
	a.recordEvent(time.Now(), "Ошибка: "+err.Error())
	walk.MsgBox(a.window, title, err.Error(), walk.MsgBoxIconError)
}

func (a *application) setStatusHint(text string) {
	a.statusHint = strings.TrimSpace(text)
	a.updateStatusBar()
}

func (a *application) updateStatusBar() {
	if a.statusLabel == nil {
		return
	}
	if a.statusHint != "" {
		_ = a.statusLabel.SetText(a.statusHint)
		return
	}
	var localCount, remoteCount int
	for _, p := range a.config.Projects {
		if p.EnableLocal {
			localCount++
		}
		if !p.DisableRemote {
			remoteCount++
		}
	}
	serverDirectCount := a.serverDirectCount()
	for _, ds := range a.config.DataSources {
		if ds.EnableLocal {
			localCount++
		}
		if ds.EnableRemote {
			remoteCount++
		}
	}
	remoteCount += serverDirectCount
	totalDBs := len(a.config.DataSources) + serverDirectCount
	summary := fmt.Sprintf("Репозиториев: %d", len(a.config.Projects))
	if totalDBs > 0 {
		summary += fmt.Sprintf("  ·  Баз 1С: %d", totalDBs)
	}
	summary += fmt.Sprintf("  ·  Локальный MCP: %d  ·  Сервер: %d", localCount, remoteCount)
	if a.config.Paused {
		summary += "  ·  На паузе"
	}
	_ = a.statusLabel.SetText(summary)
}

func (a *application) updateLocalHeader() {
	if a.localSession == nil {
		return
	}
	caps := a.detectLocalCapabilities()
	var text string
	switch {
	case a.localInfo.running:
		url := a.localInfo.mcpURL
		if url == "" {
			url = a.config.LocalMCPURL()
		}
		state := "работает"
		if a.config.Paused || a.config.Import != nil {
			state = "на паузе"
		}
		ver := ""
		if a.localInfo.analyzerVersion != "" {
			ver = " · bslls-sqlite " + a.localInfo.analyzerVersion
		}
		text = fmt.Sprintf("Локальный MCP: %s%s · %s", state, ver, url)
	case a.localInfo.message != "":
		text = "Локальный MCP: " + a.localInfo.message
	case !caps.Available:
		text = "Локальный MCP: недоступен (нет: " + strings.Join(caps.Missing, ", ") + ")"
	default:
		text = "Локальный MCP: доступен · " + a.config.LocalMCPURL()
	}
	_ = a.localSession.SetText(text)
	a.localSession.SetToolTipText(text)
	if a.copyMCPButton != nil {
		a.copyMCPButton.SetEnabled(caps.Available || a.localInfo.running)
	}
}

func hubDisplayHost(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err == nil && u.Host != "" {
		return u.Host
	}
	return strings.TrimSpace(raw)
}

func (a *application) restoreSession() {
	a.oauth, a.signed = nil, false
	a.watchHubVersion()
	if syncclient.ValidateConnection(a.config) != nil || a.config.Issuer == "" || a.config.ClientID == "" {
		a.updateSession("")
		return
	}
	auth, err := syncclient.NewOAuth(a.config, newVault(a.dir, a.config))
	if err == nil {
		err = auth.Restore()
	}
	if err != nil {
		a.errors.Error("Не удалось восстановить вход", "error", err)
		a.updateSession("Сервер BSL Hub: не удалось восстановить вход — " + err.Error())
		return
	}
	a.oauth, a.signed = auth, auth.SignedIn()
	a.updateSession("")
}

func (a *application) watchHubVersion() {
	if a.stopVersion != nil {
		a.stopVersion()
		a.stopVersion = nil
	}
	connection := a.config
	if syncclient.ValidateConnection(connection) != nil {
		return
	}
	ctx, cancel := context.WithCancel(a.ctx)
	a.stopVersion = cancel
	a.operations.Go(func() {
		for ctx.Err() == nil {
			discovered, err := syncclient.DiscoverConnection(ctx, connection)
			delay := 20 * time.Second
			if err == nil {
				delay = 2 * time.Minute
				a.runOnUI(func() {
					if ctx.Err() == nil && a.config.Hub == connection.Hub && a.config.HubVersion != discovered.HubVersion {
						a.config.HubVersion = discovered.HubVersion
						if a.signed && !a.busy {
							a.updateSession("")
						}
						if err := saveConfig(a.dir, a.config); err != nil {
							a.errors.Error("Не удалось сохранить версию Hub", "error", err)
						}
					}
				})
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
		}
	})
}

func (a *application) signedInMessage() string {
	host := hubDisplayHost(a.config.Hub)
	ver := strings.TrimSpace(a.config.HubVersion)
	if ver != "" {
		return fmt.Sprintf("Сервер BSL Hub: %s (v%s) — вход выполнен", host, ver)
	}
	return fmt.Sprintf("Сервер BSL Hub: %s — вход выполнен", host)
}

func (a *application) updateSession(message string) {
	configured := syncclient.ValidateConnection(a.config) == nil
	button := "Войти"
	a.sign.SetToolTipText("Открыть вход в BSL Hub в браузере (OAuth).")
	if !configured {
		button = "Настроить…"
		a.sign.SetToolTipText("Указать адрес сервера BSL Hub в Настройках.")
	} else if a.signed {
		button = "Выйти"
		a.sign.SetToolTipText("Завершить сеанс BSL Hub. Список репозиториев сохранится.")
	}
	if message == "" {
		if !configured {
			message = "Сервер BSL Hub: не настроен (доступен только локальный режим)"
		} else if a.signed {
			message = a.signedInMessage()
		} else {
			message = fmt.Sprintf("Сервер BSL Hub: %s — вход не выполнен (OAuth)", hubDisplayHost(a.config.Hub))
		}
	}
	_ = a.sign.SetText(button)
	_ = a.session.SetText(message)
	if a.dataLayer != nil {
		if a.remoteAvailable() {
			a.refreshServerDirectSources()
		} else {
			a.clearServerDirectSources()
		}
	}
	a.session.SetToolTipText(message)
	a.updateConnectionControls()
}

func (a *application) updateConnectionControls() {
	a.sign.SetEnabled(a.conversion == nil)
}

func (a *application) toggleSignIn() {
	if a.busy {
		if a.cancelAuth != nil {
			a.cancelAuth()
		}
		return
	}
	if syncclient.ValidateConnection(a.config) != nil {
		a.openSettings()
		return
	}
	login := !a.signed
	auth, connection := a.oauth, a.config
	ctx, cancel := context.WithCancel(a.ctx)
	a.busy, a.cancelAuth = true, cancel
	if login {
		_ = a.sign.SetText("Отменить вход")
		a.sign.SetToolTipText("Прекратить ожидание авторизации. Вход можно начать снова.")
		_ = a.session.SetText("Сервер BSL Hub: подключение…")
	} else {
		_ = a.session.SetText("Сервер BSL Hub: завершение сеанса…")
		a.cancelRemovals()
		a.signed = false
		a.restartWorkers()
	}
	previous := a.workersDone
	a.operations.Go(func() {
		defer cancel()
		var err error
		if login {
			connection, err = syncclient.DiscoverConnection(ctx, connection)
			if err == nil {
				auth, err = syncclient.NewOAuth(connection, newVault(a.dir, connection))
			}
			if err == nil {
				err = auth.SignIn(ctx, func(address string) error {
					if err := ctx.Err(); err != nil {
						return err
					}
					if err := openBrowser(address); err != nil {
						return err
					}
					a.runOnUI(func() {
						_ = a.session.SetText("Сервер BSL Hub: подтвердите вход через OAuth в браузере")
					})
					return nil
				})
			}
		} else {
			if previous != nil {
				<-previous
			}
			err = auth.SignOut()
		}
		canceled := errors.Is(ctx.Err(), context.Canceled)
		if err != nil && !canceled {
			operation := "Не удалось завершить сеанс"
			if login {
				operation = "Не удалось войти через OAuth"
			}
			a.errors.Error(operation, "error", syncclient.ErrorForLog(err))
		}
		if a.ctx.Err() != nil {
			return
		}
		a.runOnUI(func() {
			a.busy, a.cancelAuth, a.signed = false, nil, login && err == nil
			message := ""
			if err != nil && !canceled {
				message = "Сервер BSL Hub: не удалось завершить сеанс — " + err.Error()
				if login {
					message = "Сервер BSL Hub: не удалось войти — " + err.Error()
				}
				a.recordEvent(time.Now(), message)
			}
			if a.signed {
				a.oauth, a.config.HubVersion = auth, connection.HubVersion
				a.config.Issuer, a.config.ClientID = connection.Issuer, connection.ClientID
				a.loadProgress()
				a.recordEvent(time.Now(), "Выполнен вход на сервер BSL Hub ("+hubDisplayHost(a.config.Hub)+")")
				if err := saveConfig(a.dir, a.config); err != nil {
					a.errors.Error("Не удалось сохранить параметры входа", "error", err)
					message = a.signedInMessage() + ". Не удалось сохранить настройки"
				}
			} else if !login && err == nil {
				a.recordEvent(time.Now(), "Сеанс BSL Hub завершён")
			}
			a.updateSession(message)
			a.restartWorkers()
			if a.signed {
				a.resumePendingRemovals()
			}
		})
	})
}

func (a *application) restartWorkers() {
	if a.workers != nil {
		a.workers.stop()
		a.workers = nil
	}
	a.generation++
	a.tasks = make(map[string]*task)
	if (a.config.Import == nil || a.conversion != nil) && a.signed && a.oauth != nil {
		ctx, cancel := context.WithCancel(a.ctx)
		workers := &projectWorkers{
			ctx:      ctx,
			stop:     cancel,
			previous: a.workersDone,
			engine:   syncclient.NewEngine(a.config, a.db, a.oauth, folderIdentity, a.errors),
		}
		a.workers = workers
		done := make(chan struct{})
		a.workersDone = done
		for _, project := range a.config.Projects {
			a.startProject(project)
		}
		go func() {
			defer close(done)
			<-ctx.Done()
			if workers.previous != nil {
				<-workers.previous
			}
			workers.group.Wait()
		}()
	}
	a.refreshList()
}

func (a *application) startProject(project syncclient.Project) {
	workers := a.workers
	if workers == nil || project.DisableRemote || project.Removal != nil || a.isRemoving(project.Name) || project.Name == a.reindexing || a.tasks[project.Name] != nil {
		return
	}
	ctx, cancel := context.WithCancel(workers.ctx)
	job := &task{
		project:  project,
		checks:   make(chan syncclient.Check, 1),
		cancel:   cancel,
		done:     make(chan struct{}),
		progress: syncclient.Progress{Message: "ожидание проверки"},
	}
	a.tasks[project.Name] = job
	paused := a.config.Paused
	workers.group.Go(func() {
		defer close(job.done)
		if workers.previous != nil {
			<-workers.previous
		}
		if ctx.Err() != nil {
			return
		}
		if paused {
			workers.engine.WatchPaused(ctx, project)
			return
		}
		workers.engine.RunProject(ctx, project, job.checks, func(progress syncclient.Progress) {
			if ctx.Err() != nil {
				return
			}
			a.runOnUI(func() {
				if a.tasks[project.Name] != job {
					return
				}
				prevRev := job.progress.Revision
				job.progress = progress
				a.progress[project.Name] = progress
				if progress.LoginRequired && a.signed && !a.busy {
					a.signed = false
					a.updateSession("Сервер BSL Hub: требуется повторный вход (OAuth)")
					a.restartWorkers()
					return
				}
				if progress.Revision != prevRev {
					a.refreshPatchState(project.Name)
				}
				a.refreshList()
			})
		}, func(at time.Time, message string) {
			if ctx.Err() == nil {
				a.runOnUI(func() {
					if a.tasks[project.Name] == job {
						a.recordEvent(at, message)
					}
				})
			}
		})
	})
}

// Wait for this repository, including any worker from a retiring session.
func (a *application) stopProject(name string) <-chan struct{} {
	if job := a.tasks[name]; job != nil {
		delete(a.tasks, name)
		job.cancel()
		return job.done
	}
	if a.workers != nil {
		return a.workers.previous
	}
	return a.workersDone
}

func (a *application) selectedRow() (rowKey, bool) {
	if a.table == nil {
		return rowKey{}, false
	}
	row := a.table.CurrentIndex()
	if row < 0 || row >= len(a.model.rows) {
		return rowKey{}, false
	}
	key := a.model.rows[row].Key
	if key.Kind == rowNone {
		return rowKey{}, false
	}
	return key, true
}

func (a *application) selected() (int, *task) {
	key, ok := a.selectedRow()
	if !ok || key.Kind != rowProject || key.ID == "" {
		return -1, nil
	}
	index := a.projectIndex(key.ID)
	if index < 0 || index >= len(a.config.Projects) {
		return -1, nil
	}
	if a.config.Paused {
		return index, nil
	}
	return index, a.tasks[a.config.Projects[index].Name]
}

func (a *application) selectProjectByName(name string) {
	if a.table == nil || name == "" {
		return
	}
	for i, row := range a.model.rows {
		if row.ProjectName == name {
			_ = a.table.SetCurrentIndex(i)
			a.showSelection()
			return
		}
	}
}

func (a *application) refreshList() {
	if a.table == nil {
		return
	}
	selectedIdx := a.table.CurrentIndex()
	var selectedKey rowKey
	if selectedIdx >= 0 && selectedIdx < len(a.model.rows) {
		selectedKey = a.model.rows[selectedIdx].Key
	}

	rows := make([]repoRow, 0, len(a.config.Projects)+len(a.config.DataSources)+1)
	for _, project := range a.config.Projects {
		rows = append(rows, a.buildRepoRow(project))
	}
	if a.conversion != nil && a.conversion.kind != "pack" && a.conversion.kind != "update" && a.conversion.kind != "patch" {
		rows = append(rows, a.buildConversionRow())
	}
	for _, ds := range a.config.DataSources {
		rows = append(rows, a.buildDataSourceRow(ds))
	}
	for _, src := range a.snapshotServerDirectSources() {
		rows = append(rows, a.buildServerDirectRow(src))
	}

	if a.model.setRows(rows) && len(rows) > 0 {
		target := selectedIdx
		if selectedKey.Kind != rowNone {
			for i, r := range rows {
				if r.Key == selectedKey {
					target = i
					break
				}
			}
		}
		_ = a.table.SetCurrentIndex(max(0, min(target, len(rows)-1)))
	}
	a.updateStatusBar()
	a.showSelection()
}

func (a *application) loadProgress() {
	a.progress = make(map[string]syncclient.Progress, len(a.config.Projects))
	for _, project := range a.config.Projects {
		progress, err := a.db.CachedProgress(a.ctx, a.config, project)
		if err != nil {
			a.errors.Error("Не удалось прочитать сведения о репозитории", "project", project.Name, "error", err)
			continue
		}
		a.progress[project.Name] = progress
	}
}

func (a *application) showSelection() {
	a.addButton.SetEnabled(a.available())
	if _, ds, ok := a.selectedDataSource(); ok {
		a.actionsButton.SetEnabled(a.conversion == nil)
		dir := a.dataSourceLocalFolder(ds)
		a.openFolderButton.SetVisible(dir != "")
		a.openFolderButton.SetEnabled(dir != "")
		a.check.SetEnabled(a.conversion == nil && !ds.Maintenance)
		a.check.SetToolTipText("Проверить подключение к выбранной базе 1С (ping).")
		loc, tip := a.dataSourceLocationText(ds)
		_ = a.repoLocation.SetText(loc)
		a.repoLocation.SetToolTipText(tip)
		_ = a.repoLocation.Invalidate()
		a.updatePatchButton()
		return
	}
	if src, ok := a.selectedServerDirect(); ok {
		a.actionsButton.SetEnabled(a.conversion == nil)
		a.openFolderButton.SetVisible(false)
		a.openFolderButton.SetEnabled(false)
		a.check.SetEnabled(a.conversion == nil && !src.Paused && !src.ReadOnly && a.remoteAvailable())
		a.check.SetToolTipText("Проверить подключение к выбранной базе 1С с сервера BSL Hub.")
		loc, tip := a.serverDirectLocationText(src)
		_ = a.repoLocation.SetText(loc)
		a.repoLocation.SetToolTipText(tip)
		_ = a.repoLocation.Invalidate()
		a.updatePatchButton()
		return
	}

	a.openFolderButton.SetVisible(true)
	index, job := a.selected()
	a.actionsButton.SetEnabled(index >= 0 && a.conversion == nil)
	a.openFolderButton.SetEnabled(index >= 0)
	canCheck := job != nil && a.conversion == nil
	if index >= 0 && a.config.Projects[index].EnableLocal && !a.config.Paused && a.conversion == nil {
		canCheck = true
	}
	if index >= 0 && (a.config.Projects[index].Removal != nil || a.isRemoving(a.config.Projects[index].Name)) {
		canCheck = false
	}
	a.check.SetEnabled(canCheck)
	a.check.SetToolTipText("Проверить выбранный репозиторий вне очереди и обновить индекс.")
	if job != nil && job.progress.FolderReplaced {
		a.check.SetToolTipText("Папка была заменена. Проверить наличие папки, сбросить статус и возобновить синхронизацию.")
	} else if job != nil && job.progress.DeleteCount > 0 {
		a.check.SetToolTipText(fmt.Sprintf("В папке отсутствуют файлы (%d). Проверить изменения и решить, удалять ли их с BSL Hub.", job.progress.DeleteCount))
	}
	if index < 0 {
		msg := "Выберите репозиторий или базу 1С в списке"
		if len(a.config.Projects) == 0 && len(a.config.DataSources) == 0 {
			msg = "Нажмите «Добавить ▾» или перетащите папку, CF/CFE либо справку 1С в окно"
		}
		_ = a.repoLocation.SetText(msg)
		a.repoLocation.SetToolTipText("")
		a.updatePatchButton()
		return
	}
	project := a.config.Projects[index]
	progress := a.progress[project.Name]
	value := formatRepoLocation(project.Folder, a.partialErrors[project.Name], a.config.Paused && progress.FolderMissing && project.Removal == nil)
	_ = a.repoLocation.SetText(value)
	a.repoLocation.SetToolTipText(value)
	_ = a.repoLocation.Invalidate()
	a.updatePatchButton()
}

func (a *application) requestCheck() {
	if _, ds, ok := a.selectedDataSource(); ok {
		a.pingDataSourceByID(ds.ID)
		return
	}
	if src, ok := a.selectedServerDirect(); ok {
		if !src.ReadOnly {
			a.pingServerDirectByID(src.ID)
		}
		return
	}
	index, job := a.selected()
	if index < 0 {
		return
	}
	project := a.config.Projects[index]
	if a.resetReplacedFolders(index) {
		if project.EnableLocal && a.local != nil {
			a.local.check(project.LocalProjectID)
		}
		return
	}
	a.refreshPatchState(project.Name)
	if project.EnableLocal && job == nil {
		a.local.check(project.LocalProjectID)
		a.recordEvent(time.Now(), fmt.Sprintf("Запрошена проверка изменений [%s] (локальный MCP)", project.Name))
		return
	}
	if job == nil {
		return
	}
	check := syncclient.Check{}
	if progress := job.progress; progress.DeleteCount > 0 && syncclient.CheckFolder(job.project.Folder) == nil {
		message := fmt.Sprintf("В локальной папке репозитория «%s» пропали файлы (%d). Удалить их из серверной копии после повторной сверки?\r\n\r\n%s",
			job.project.Name, progress.DeleteCount, job.project.Folder)
		if walk.MsgBox(a.window, title, message, walk.MsgBoxYesNo|walk.MsgBoxIconWarning|walk.MsgBoxDefButton2) != walk.DlgCmdYes {
			return
		}
		check.Confirm = progress.Confirmation
	}
	sendCheck(job, check)
	if project.EnableLocal {
		a.local.check(project.LocalProjectID)
	}
}

func sendCheck(job *task, check syncclient.Check) {
	select {
	case <-job.checks:
	default:
	}
	job.checks <- check
}
