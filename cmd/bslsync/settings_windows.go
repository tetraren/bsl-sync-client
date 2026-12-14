package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"bsl-sync-client/internal/syncclient"
	"github.com/lxn/walk"
	d "github.com/lxn/walk/declarative"
	"github.com/lxn/win"
	"golang.org/x/sys/windows"
)

func (a *application) openSettings() {
	caps := a.detectLocalCapabilities()
	var dialog *walk.Dialog
	var hubEdit *walk.LineEdit
	var interval *walk.NumberEdit
	var localPort, localCPUs *walk.NumberEdit
	var localHeap *walk.ComboBox
	var mcpURLEdit *walk.LineEdit
	var startup, verifyOnStartup, checkUpdates *walk.CheckBox
	var edtCLI, edtTemp *walk.LineEdit
	var cache *walk.CheckBox
	var ok, cancel *walk.PushButton

	previousSeconds := int(a.config.CheckInterval() / time.Second)
	previousPort := a.config.EffectiveLocalPort()
	starts := startsAtLogin(a.exe)

	localStatus := "Доступен"
	if a.localInfo.running {
		localStatus = "Работает"
		if a.localInfo.analyzerVersion != "" || a.localInfo.hubVersion != "" {
			localStatus = fmt.Sprintf("Работает (bslls-sqlite %s, Hub %s)", a.localInfo.analyzerVersion, a.localInfo.hubVersion)
		}
	} else if !caps.Available {
		localStatus = "Недоступен (отсутствуют: " + strings.Join(caps.Missing, ", ") + ")"
	} else if caps.AnalyzerVersion != "" || caps.HubVersion != "" {
		localStatus = fmt.Sprintf("Доступен (bslls-sqlite %s, Hub %s)", caps.AnalyzerVersion, caps.HubVersion)
	}

	serverStatus := "Вход не выполнен"
	if syncclient.ValidateConnection(a.config) != nil {
		serverStatus = "Адрес сервера не задан"
	} else if a.signed {
		serverStatus = a.signedInMessage()
	}

	unpackStatus := "bslunpack.exe найден (импорт и сборка CF/CFE доступны)"
	if !caps.UnpackAvailable {
		unpackStatus = "bslunpack.exe не найден рядом с программой (операции с CF/CFE недоступны)"
	}

	heapPresets := []string{"", "2400m", "4096m", "6144m", "8192m"}
	currentHeap := strings.TrimSpace(a.config.LocalJavaHeap)

	prompt := d.Dialog{
		AssignTo:      &dialog,
		Title:         "Настройки",
		Icon:          a.window.Icon(),
		MinSize:       d.Size{Width: 560, Height: 410},
		Layout:        d.VBox{Margins: d.Margins{Left: 14, Top: 12, Right: 14, Bottom: 12}, Spacing: 10},
		DefaultButton: &ok,
		CancelButton:  &cancel,
		Children: []d.Widget{
			d.TabWidget{
				Pages: []d.TabPage{
					{
						Title:  "Общие",
						Layout: d.VBox{Margins: d.Margins{Left: 12, Top: 12, Right: 12, Bottom: 12}, Spacing: 10},
						Children: []d.Widget{
							d.GroupBox{Title: "Приложение", Layout: d.VBox{Spacing: 8}, Children: []d.Widget{
								leftCheckBox(d.CheckBox{AssignTo: &startup, Text: "Запускать при входе в Windows", Checked: starts}),
								leftCheckBox(d.CheckBox{
									AssignTo:    &verifyOnStartup,
									Text:        "Проверять файлы репозиториев при старте",
									Checked:     a.config.VerifyOnStartup,
									ToolTipText: "При запуске выполнять полный обход файлов для сверки с индексом. Если галка снята, при старте открывается сохранённый индекс, а полную проверку можно запустить вручную в меню «Действия».",
								}),
								leftCheckBox(d.CheckBox{
									AssignTo:    &checkUpdates,
									Text:        "Проверять обновления при старте",
									Checked:     a.config.CheckUpdatesOnStartup(),
									ToolTipText: "При запуске проверять наличие новой версии BSLSuite на GitHub Releases.",
								}),
								d.Label{Text: "Папка данных и настроек"},
								d.Composite{Layout: d.HBox{MarginsZero: true}, Children: []d.Widget{
									d.LineEdit{ReadOnly: true, Text: a.dir, ToolTipText: a.dir},
									d.PushButton{Text: "Открыть", OnClicked: func() { a.openFolderInExplorer(a.dir) }},
								}},
								d.Composite{Layout: d.HBox{MarginsZero: true}, Children: []d.Widget{
									d.PushButton{Text: "Открыть папку логов локального MCP", OnClicked: func() {
										a.openLogsFolder()
									}},
									d.HSpacer{},
								}},
							}},
							d.VSpacer{},
						},
					},
					{
						Title:  "Локальный MCP",
						Layout: d.VBox{Margins: d.Margins{Left: 12, Top: 12, Right: 12, Bottom: 12}, Spacing: 10},
						Children: []d.Widget{
							d.GroupBox{Title: "Состояние комплекта", Layout: d.VBox{Spacing: 6}, Children: []d.Widget{
								d.Label{Text: "Статус: " + localStatus, ToolTipText: localStatus},
								d.Label{Text: "Адрес MCP для ИИ-клиентов (Streamable HTTP)"},
								d.Composite{Layout: d.HBox{MarginsZero: true}, Children: []d.Widget{
									d.LineEdit{AssignTo: &mcpURLEdit, ReadOnly: true, Text: a.config.LocalMCPURL()},
									d.PushButton{Text: "Копировать", OnClicked: func() {
										a.copyToClipboard(mcpURLEdit.Text(), "Адрес локального MCP скопирован")
									}},
								}},
							}},
							d.GroupBox{Title: "Параметры запуска", Layout: d.VBox{Spacing: 8}, Children: []d.Widget{
								d.Composite{Layout: d.HBox{MarginsZero: true, Spacing: 8}, Children: []d.Widget{
									d.Label{Text: "Локальный порт (127.0.0.1)", MinSize: d.Size{Width: 180}},
									d.NumberEdit{
										AssignTo:           &localPort,
										MinSize:            d.Size{Width: 96},
										MaxSize:            d.Size{Width: 96},
										MinValue:           syncclient.MinLocalPort,
										MaxValue:           syncclient.MaxLocalPort,
										Value:              float64(previousPort),
										Increment:          1,
										SpinButtonsVisible: true,
										OnValueChanged: func() {
											if mcpURLEdit != nil {
												_ = mcpURLEdit.SetText(fmt.Sprintf("http://127.0.0.1:%d/mcp", int(localPort.Value())))
											}
										},
									},
									d.HSpacer{},
								}},
								d.Composite{Layout: d.HBox{MarginsZero: true, Spacing: 8}, Children: []d.Widget{
									d.Label{Text: "Память JVM (-Xmx)", MinSize: d.Size{Width: 180}},
									d.ComboBox{
										AssignTo:    &localHeap,
										Editable:    true,
										Model:       heapPresets,
										Value:       currentHeap,
										MinSize:     d.Size{Width: 120},
										MaxSize:     d.Size{Width: 140},
										ToolTipText: "Оставьте пустым для значения по умолчанию JVM, либо укажите например 2400m, 4096m, 6g.",
									},
									d.Label{Text: fmt.Sprintf("(пусто = авто, сейчас: %s)", syncclient.AutoJavaHeap())},
									d.HSpacer{},
								}},
								d.Composite{Layout: d.HBox{MarginsZero: true, Spacing: 8}, Children: []d.Widget{
									d.Label{Text: "Потоки JVM (ActiveProcessorCount)", MinSize: d.Size{Width: 180}},
									d.NumberEdit{
										AssignTo:           &localCPUs,
										MinSize:            d.Size{Width: 96},
										MaxSize:            d.Size{Width: 96},
										MinValue:           0,
										MaxValue:           syncclient.MaxLocalJavaCPUs,
										Value:              float64(a.config.LocalJavaCPUs),
										Increment:          1,
										SpinButtonsVisible: true,
									},
									d.Label{Text: fmt.Sprintf("(0 = авто, сейчас: %d)", syncclient.AutoJavaCPUs())},
									d.HSpacer{},
								}},
								d.Label{Text: "При изменении порта, памяти или потоков локальные службы перезапустятся автоматически."},
							}},
							d.VSpacer{},
						},
					},
					{
						Title:  "Сервер (BSL Hub)",
						Layout: d.VBox{Margins: d.Margins{Left: 12, Top: 12, Right: 12, Bottom: 12}, Spacing: 10},
						Children: []d.Widget{
							d.GroupBox{Title: "Подключение", Layout: d.VBox{Spacing: 8}, Children: []d.Widget{
								d.Label{Text: "Адрес BSL Hub (https://<remote BSL server>/bsl/sync, можно оставить пустым)"},
								d.LineEdit{AssignTo: &hubEdit, Text: a.config.Hub, CueBanner: "https://<remote BSL server>/bsl/sync"},
								d.Label{Text: "Сессия: " + serverStatus},
							}},
							d.GroupBox{Title: "Синхронизация", Layout: d.HBox{Spacing: 8}, Children: []d.Widget{
								d.Label{Text: "Интервал проверки"},
								d.NumberEdit{
									AssignTo:           &interval,
									MinSize:            d.Size{Width: 86},
									MaxSize:            d.Size{Width: 86},
									MinValue:           1,
									MaxValue:           syncclient.MaxCheckSeconds,
									Value:              float64(previousSeconds),
									Increment:          1,
									SpinButtonsVisible: true,
								},
								d.Label{Text: "сек."},
								d.HSpacer{},
							}},
							d.VSpacer{},
						},
					},
					{
						Title:  "Импорт CF/CFE",
						Layout: d.VBox{Margins: d.Margins{Left: 12, Top: 12, Right: 12, Bottom: 12}, Spacing: 10},
						Children: []d.Widget{
							d.GroupBox{Title: "Распаковка и 1C:EDT", Layout: d.VBox{Spacing: 8}, Children: []d.Widget{
								d.Label{Text: unpackStatus},
								leftCheckBox(d.CheckBox{
									AssignTo:    &cache,
									Text:        "Использовать локальный индекс при распаковке",
									Checked:     !a.config.DisableUnpackCache,
									ToolTipText: "Использовать сохранённые хеши при импорте CF/CFE. При выключенной настройке распаковщик пересчитывает хеши по файлам.",
								}),
								d.Label{Text: "Путь к 1cedtcli.exe"},
								edtCLIField(func() walk.Form { return dialog }, &edtCLI, a.config.EDTCLI),
								d.Label{Text: "Расположение временных файлов EDT"},
								edtDirectoryField(func() walk.Form { return dialog }, &edtTemp, a.config.EDTTempDir, edtTempHint, "%TEMP% (по умолчанию)"),
							}},
							d.VSpacer{},
						},
					},
				},
			},
			d.Composite{Layout: d.HBox{MarginsZero: true}, Children: []d.Widget{
				d.HSpacer{},
				d.PushButton{
					AssignTo:    &ok,
					Text:        "ОК",
					ToolTipText: "Сохранить настройки и применить их к работе клиента.",
					MinSize:     d.Size{Width: 96},
					OnClicked: func() {
						err := a.applySettings(
							strings.TrimSpace(hubEdit.Text()),
							int(interval.Value()),
							int(localPort.Value()),
							strings.TrimSpace(localHeap.Text()),
							int(localCPUs.Value()),
							startup.Checked(),
							starts,
							verifyOnStartup.Checked(),
							checkUpdates.Checked(),
							edtCLI.Text(),
							edtTemp.Text(),
							cache.Checked(),
						)
						if err != nil {
							a.errors.Error("Не удалось применить настройки", "error", err)
							a.recordEvent(time.Now(), "Ошибка настроек: "+err.Error())
							walk.MsgBox(dialog, title, err.Error(), walk.MsgBoxIconError)
							return
						}
						dialog.Accept()
					},
				},
				d.PushButton{
					AssignTo:    &cancel,
					Text:        "Отмена",
					ToolTipText: "Закрыть окно без сохранения изменений.",
					MinSize:     d.Size{Width: 96},
					OnClicked:   func() { dialog.Cancel() },
				},
			}},
		},
	}
	if _, err := prompt.Run(a.window); err != nil {
		a.showError(err)
	}
}

func (a *application) applySettings(hub string, seconds, localPort int, localHeap string, localCPUs int, startup, previousStartup, verifyOnStartup, checkUpdates bool, edtCLI, edtTemp string, cache bool) error {
	if hub != "" {
		probe := a.config
		probe.Hub = hub
		if err := syncclient.ValidateConnection(probe); err != nil {
			return err
		}
	}
	if seconds < 1 || seconds > syncclient.MaxCheckSeconds {
		return errors.New("укажите интервал от 1 до 3600 секунд")
	}
	if err := syncclient.ValidateLocalPort(localPort); err != nil {
		return err
	}
	if err := syncclient.ValidateLocalHeap(localHeap); err != nil {
		return err
	}
	if err := syncclient.ValidateLocalCPUs(localCPUs); err != nil {
		return err
	}
	edtCLI = strings.TrimSpace(edtCLI)
	if edtCLI != "" && edtCLI != a.config.EDTCLI {
		var err error
		if edtCLI, err = validateEDTCLI(edtCLI); err != nil {
			return err
		}
	}
	edtTemp = normalizeEDTTempDir(edtTemp)
	if edtTemp != "" && edtTemp != a.config.EDTTempDir {
		if _, err := resolveEDTTempDir(edtTemp); err != nil {
			return err
		}
	}
	if startup != previousStartup {
		if err := setStartup(a.exe, startup); err != nil {
			return err
		}
	}

	hubChanged := hub != a.config.Hub
	intervalChanged := time.Duration(seconds)*time.Second != a.config.CheckInterval()
	localChanged := localPort != a.config.EffectiveLocalPort() || localHeap != strings.TrimSpace(a.config.LocalJavaHeap) || localCPUs != a.config.LocalJavaCPUs
	updateCheckChanged := checkUpdates != a.config.CheckUpdatesOnStartup()
	if !hubChanged && !intervalChanged && !localChanged && !updateCheckChanged && verifyOnStartup == a.config.VerifyOnStartup && edtCLI == a.config.EDTCLI && edtTemp == a.config.EDTTempDir && cache == !a.config.DisableUnpackCache {
		return nil
	}

	next := a.config
	if hubChanged {
		next.Hub = hub
		next.Issuer, next.ClientID, next.HubVersion = "", "", ""
	}
	next.CheckSeconds = seconds
	next.LocalPort = localPort
	next.LocalJavaHeap = localHeap
	next.LocalJavaCPUs = localCPUs
	next.VerifyOnStartup = verifyOnStartup
	next.DisableUpdateCheck = !checkUpdates
	next.EDTCLI = edtCLI
	next.EDTTempDir = edtTemp
	next.DisableUnpackCache = !cache

	if err := saveConfig(a.dir, next); err != nil {
		if startup != previousStartup {
			err = errors.Join(err, setStartup(a.exe, previousStartup))
		}
		return err
	}
	a.config = next
	if hubChanged {
		a.cancelRemovals()
		a.loadProgress()
		if hub == "" {
			a.recordEvent(time.Now(), "Адрес BSL Hub очищен (серверный режим отключён)")
		} else {
			a.recordEvent(time.Now(), "Адрес BSL Hub обновлён: "+hub)
		}
		a.restoreSession()
		a.restartWorkers()
		a.resumePendingRemovals()
	} else if intervalChanged {
		a.restartWorkers()
	}
	if localChanged {
		a.recordEvent(time.Now(), fmt.Sprintf("Параметры локального MCP обновлены (порт %d)", localPort))
		a.refreshLocalProjects()
	}
	if updateCheckChanged {
		a.checkSuiteUpdateOnStartup()
	}
	a.updateSession("")
	a.updateLocalHeader()
	return nil
}

func (a *application) updatePauseButton() {
	label := "Пауза"
	a.pause.SetToolTipText("Приостановить синхронизацию и локальное наблюдение за всеми репозиториями до ручного возобновления.")
	if a.config.Paused || (a.config.Import != nil && a.conversion == nil) {
		a.pause.SetToolTipText("Возобновить работу всех репозиториев и проверить накопившиеся изменения.")
		label = "Продолжить"
	}
	_ = a.pause.SetText(label)
}

const unpackRunningResumeMessage = "Выполняется процесс распаковки (bslunpack.exe). Дождитесь его завершения или завершите процесс bslunpack.exe принудительно (например, через Диспетчер задач), после чего нажмите «Продолжить»."

var isUnpackProcessRunning = func() bool {
	return isWindowsProcessRunning("bslunpack.exe")
}

func isWindowsProcessRunning(exeName string) bool {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(snap)
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	if err := windows.Process32First(snap, &entry); err != nil {
		return false
	}
	for {
		if strings.EqualFold(windows.UTF16ToString(entry.ExeFile[:]), exeName) {
			return true
		}
		if err := windows.Process32Next(snap, &entry); err != nil {
			break
		}
	}
	return false
}

func (a *application) reconcileStaleImportOnStartup() {
	hasPendingDB := a.db != nil && a.db.HasPendingUnpack(a.ctx)
	if a.config.Import == nil && !hasPendingDB {
		return
	}
	if isUnpackProcessRunning() {
		return
	}
	if hasPendingDB {
		if err := a.db.ClearPendingUnpack(a.ctx); err != nil {
			a.errors.Error("Не удалось сбросить флаг прерванной распаковки в SQLite", "error", err)
			return
		}
	}
	if a.config.Import != nil {
		next := a.config
		next.Import = nil
		if err := saveConfig(a.dir, next); err != nil {
			a.errors.Error("Не удалось сбросить флаг ожидания распаковки", "error", err)
			return
		}
		a.config = next
	}
}

func (a *application) togglePause() {
	next := a.config
	hasPendingDB := a.db != nil && a.db.HasPendingUnpack(a.ctx)
	if (next.Import != nil || hasPendingDB) && a.conversion == nil {
		if isUnpackProcessRunning() {
			a.showError(errors.New(unpackRunningResumeMessage))
			return
		}
		if hasPendingDB {
			if err := a.db.ClearPendingUnpack(a.ctx); err != nil {
				a.showError(err)
				return
			}
		}
		if a.db != nil {
			if err := a.db.CheckResume(a.ctx); err != nil {
				a.showError(err)
				return
			}
		}
		next.Import = nil
		next.Paused = false
	} else {
		next.Paused = !next.Paused
	}
	if err := saveConfig(a.dir, next); err != nil {
		a.showError(err)
		return
	}
	a.config = next
	a.updatePauseButton()
	message := "Синхронизация и локальное наблюдение возобновлены"
	if next.Paused {
		message = "Синхронизация и локальное наблюдение приостановлены"
	}
	a.recordEvent(time.Now(), message)
	a.restartWorkers()
	a.refreshLocalProjects()
}

func (a *application) recordEvent(at time.Time, message string) {
	const maxEvents = 500
	message = strings.TrimSpace(strings.NewReplacer("\r", " ", "\n", " ").Replace(message))
	if message == "" {
		return
	}
	if strings.HasPrefix(message, "Ошибка") {
		if message == a.lastJournalError {
			return
		}
		a.lastJournalError = message
	}
	a.events = append(a.events, at.Local().Format("15:04:05")+"  "+message)
	if len(a.events) > maxEvents {
		a.events = a.events[len(a.events)-maxEvents:]
	}
	if a.journal == nil {
		return
	}
	_ = a.journal.SetText(strings.Join(a.events, "\r\n"))
	end := int(win.SendMessage(a.journal.Handle(), win.WM_GETTEXTLENGTH, 0, 0))
	a.journal.SetTextSelection(end, end)
	win.SendMessage(a.journal.Handle(), win.EM_SCROLLCARET, 0, 0)
}

func (a *application) copyToClipboard(text, feedback string) {
	if text == "" {
		return
	}
	if err := walk.Clipboard().SetText(text); err != nil {
		a.showError(err)
		return
	}
	if feedback != "" {
		a.setStatusHint(feedback)
	}
}

func (a *application) openFolderInExplorer(folder string) {
	if folder == "" {
		return
	}
	if _, err := os.Stat(folder); err != nil {
		a.showError(err)
		return
	}
	if err := exec.Command("explorer.exe", filepath.Clean(folder)).Start(); err != nil {
		a.showError(err)
	}
}

func (a *application) openLogsFolder() {
	logsDir := filepath.Join(a.dir, "local-mcp", "logs")
	if info, err := os.Stat(logsDir); err == nil && info.IsDir() {
		a.openFolderInExplorer(logsDir)
		return
	}
	a.openFolderInExplorer(a.dir)
}
