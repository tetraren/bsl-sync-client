package main

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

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
	ctx         context.Context
	dir         string
	exe         string
	config      syncclient.Config
	db          *syncclient.Database
	errors      *slog.Logger
	oauth       *syncclient.OAuth
	signed      bool
	stopVersion context.CancelFunc
	busy        bool
	cancelAuth  context.CancelFunc
	operations  sync.WaitGroup

	tasks       map[string]*task
	generation  int
	workers     *projectWorkers
	workersDone <-chan struct{}
	removing    string
	reindexing  string
	progress    map[string]syncclient.Progress
	listRows    []string
	listNames   []string

	window                          *walk.MainWindow
	tray                            *walk.NotifyIcon
	exit                            bool
	hub                             *walk.LineEdit
	session                         *walk.Label
	sign, pause                     *walk.PushButton
	list                            *walk.ListBox
	repoLocation                    *walk.Label
	journal                         *walk.TextEdit
	events                          []string
	lastJournalError                string
	addButton, actionsButton, check *walk.PushButton
	menuHint                        *walk.Label
	conversion                      *conversion
}

func main() {
	runtime.LockOSThread()
	startInTray := flag.Bool("tray", false, "start with settings hidden")
	flag.Parse()
	if err := run(*startInTray); err != nil {
		walk.MsgBox(nil, title, err.Error(), walk.MsgBoxIconError)
	}
}

func run(startInTray bool) (runErr error) {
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
	db, err := syncclient.OpenDatabase(filepath.Join(dir, "sync.db"))
	if err != nil {
		return fmt.Errorf("не удалось открыть локальную базу: %w", err)
	}
	defer db.Close()
	// rsrc assigns ID 1 to the manifest and ID 2 to the icon group.
	icon, err := walk.NewIconFromResourceId(2)
	if err != nil {
		return fmt.Errorf("не удалось загрузить значок приложения: %w", err)
	}
	defer icon.Dispose()
	a := &application{ctx: ctx, dir: dir, exe: exe, config: config, db: db, errors: logger}
	if err := a.createWindow(icon); err != nil {
		return err
	}
	defer a.window.Dispose()
	if err := a.createTray(icon); err != nil {
		return err
	}
	defer a.tray.Dispose()
	a.restoreSession()
	a.loadProgress()
	a.updatePauseButton()
	a.restartWorkers()
	a.checkInactiveFolders()
	if !startInTray {
		a.show()
	}
	a.window.Run()
	stop()
	if a.cancelAuth != nil {
		a.cancelAuth()
	}
	if a.workersDone != nil {
		<-a.workersDone
	}
	a.operations.Wait()
	return nil
}

func (a *application) createWindow(icon *walk.Icon) error {
	window := d.MainWindow{
		AssignTo: &a.window, Title: title, Icon: icon, Visible: false, MinSize: d.Size{Width: 715, Height: 430},
		Size: d.Size{Width: 820, Height: 565}, Layout: d.VBox{Margins: d.Margins{Left: 14, Top: 12, Right: 14, Bottom: 12}},
		Children: []d.Widget{
			d.Composite{Layout: d.HBox{MarginsZero: true}, Children: []d.Widget{
				d.Label{Text: "Адрес"},
				d.LineEdit{AssignTo: &a.hub, Text: a.config.Hub, OnEditingFinished: func() { a.saveConnection(false) }},
				d.PushButton{AssignTo: &a.sign, Text: "Войти", OnClicked: a.toggleSignIn},
				d.PushButton{Text: "Настройки", ToolTipText: "Изменить интервал проверки и настроить запуск клиента при входе в Windows.", OnClicked: a.openSettings},
			}},
			d.Composite{Layout: d.HBox{MarginsZero: true}, Children: []d.Widget{
				d.Label{AssignTo: &a.session, Text: "BSL Hub: вход не выполнен (OAuth)"},
			}},
			d.VSplitter{HandleWidth: 7, Children: []d.Widget{
				d.GroupBox{Title: "Репозитории", Layout: d.VBox{}, Children: []d.Widget{
					d.ListBox{AssignTo: &a.list, Model: []string{}, MinSize: d.Size{Height: 84}},
					d.Label{AssignTo: &a.repoLocation},
					d.Composite{Layout: d.HBox{MarginsZero: true}, Children: []d.Widget{
						d.PushButton{AssignTo: &a.addButton, Text: "Добавить ▾", ToolTipText: "Подключить готовую папку или создать репозиторий из файла CF/CFE.", OnClicked: func() { a.buttonMenu(true) }},
						d.PushButton{AssignTo: &a.actionsButton, Text: "Действия ▾", ToolTipText: "Сборка CF/CFE, проверка изменений, перенос и удаление выбранного репозитория.", OnClicked: func() { a.buttonMenu(false) }},
						d.PushButton{AssignTo: &a.check, Text: "Проверить сейчас", OnClicked: a.requestCheck},
						d.PushButton{AssignTo: &a.pause, Text: "Пауза", OnClicked: a.togglePause},

						d.HSpacer{},
					}},
				}},
				d.GroupBox{Title: "События", Layout: d.VBox{}, Children: []d.Widget{
					d.TextEdit{AssignTo: &a.journal, ReadOnly: true, VScroll: true, MinSize: d.Size{Height: 100}},
				}},
			}},
			d.Label{AssignTo: &a.menuHint},
		},
	}
	if err := window.Create(); err != nil {
		return err
	}
	a.installContextMenu()
	a.list.CurrentIndexChanged().Attach(a.showSelection)
	a.list.MouseUp().Attach(func(_, _ int, _ walk.MouseButton) { a.showSelection() })
	a.list.KeyUp().Attach(func(_ walk.Key) { a.showSelection() })
	a.window.Closing().Attach(func(cancel *bool, reason walk.CloseReason) {
		a.saveConnection(false)
		if !a.exit && reason == walk.CloseReasonUser {
			*cancel = true
			a.window.Hide()
		}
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
		{"Настройки", a.show},
		{"Проверить все репозитории", func() {
			for _, job := range a.tasks {
				sendCheck(job, syncclient.Check{})
			}
		}},
		{"Выход", func() {
			if a.conversion != nil {
				a.show()
				return
			}
			a.exit = true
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

func (a *application) restoreSession() {
	a.oauth, a.signed = nil, false
	a.watchHubVersion()
	if a.config.Issuer == "" || a.config.ClientID == "" {
		a.updateSession("")
		return
	}
	auth, err := syncclient.NewOAuth(a.config, newVault(a.dir, a.config))
	if err == nil {
		err = auth.Restore()
	}
	if err != nil {
		a.errors.Error("Не удалось восстановить вход", "error", err)
		a.updateSession("Не удалось восстановить вход: " + err.Error())
		return
	}
	a.oauth, a.signed = auth, auth.SignedIn()
	a.updateSession("")
}

func (a *application) watchHubVersion() {
	if a.stopVersion != nil {
		a.stopVersion()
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
				a.window.Synchronize(func() {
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

func (a *application) saveConnection(showInvalid bool) bool {
	if a.busy || a.removing != "" {
		return false
	}
	next := a.config
	next.Hub = strings.TrimSpace(a.hub.Text())
	if err := syncclient.ValidateConnection(next); err != nil {
		if showInvalid {
			a.showError(err)
		}
		return false
	}
	if next.Hub == a.config.Hub {
		return true
	}
	next.Issuer, next.ClientID, next.HubVersion = "", "", ""
	if err := saveConfig(a.dir, next); err != nil {
		a.showError(err)
		return false
	}
	a.config = next
	a.loadProgress()
	a.recordEvent(time.Now(), "Адрес BSL Hub сохранён")
	a.restoreSession()
	a.restartWorkers()
	return true
}

func (a *application) signedInMessage() string {
	return strings.TrimSpace("BSL Hub "+a.config.HubVersion) + ", вход выполнен"
}

func (a *application) updateSession(message string) {
	button := "Войти"
	a.sign.SetToolTipText("Открыть вход в BSL Hub в браузере. Можно использовать сохранённый сеанс.")
	if a.signed {
		button = "Выйти"
		a.sign.SetToolTipText("Завершить сеанс BSL Hub. Список репозиториев сохранится.")
	}
	if message == "" {
		message = "BSL Hub: вход не выполнен (OAuth)"
		if a.signed {
			message = a.signedInMessage()
		}
	}
	_ = a.sign.SetText(button)
	_ = a.session.SetText(message)
	a.updateConnectionControls()
}

func (a *application) updateConnectionControls() {
	a.hub.SetEnabled(!a.busy && a.removing == "" && a.conversion == nil)
	a.sign.SetEnabled(a.removing == "" && a.conversion == nil)
}

func (a *application) toggleSignIn() {
	if a.removing != "" {
		return
	}
	if a.busy {
		if a.cancelAuth != nil {
			a.cancelAuth()
		}
		return
	}
	if !a.saveConnection(true) {
		return
	}
	login := !a.signed
	auth, connection := a.oauth, a.config
	ctx, cancel := context.WithCancel(a.ctx)
	a.busy, a.cancelAuth = true, cancel
	a.hub.SetEnabled(false)
	if login {
		_ = a.sign.SetText("Отменить вход")
		a.sign.SetToolTipText("Прекратить ожидание авторизации. Вход можно начать снова.")
		_ = a.session.SetText("Подключение к BSL Hub…")
	} else {
		_ = a.session.SetText("Завершение сеанса")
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
					a.window.Synchronize(func() {
						_ = a.session.SetText("Подтвердите вход через OAuth в браузере")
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
		a.window.Synchronize(func() {
			a.busy, a.cancelAuth, a.signed = false, nil, login && err == nil
			message := ""
			if err != nil && !canceled {
				message = "Не удалось завершить сеанс: " + err.Error()
				if login {
					message = "Не удалось войти в BSL Hub: " + err.Error()
				}
				a.recordEvent(time.Now(), message)
			}
			if a.signed {
				a.oauth, a.config.HubVersion = auth, connection.HubVersion
				a.config.Issuer, a.config.ClientID = connection.Issuer, connection.ClientID
				a.loadProgress()
				if err := saveConfig(a.dir, a.config); err != nil {
					a.errors.Error("Не удалось сохранить параметры входа", "error", err)
					message = a.signedInMessage() + ". Не удалось сохранить настройки"
				}
			}
			a.updateSession(message)
			a.restartWorkers()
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
		workers := &projectWorkers{ctx: ctx, stop: cancel, previous: a.workersDone,
			engine: syncclient.NewEngine(a.config, a.db, a.oauth, folderIdentity, a.errors)}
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
	if workers == nil || project.Removal != nil || project.Name == a.removing || project.Name == a.reindexing || a.tasks[project.Name] != nil {
		return
	}
	ctx, cancel := context.WithCancel(workers.ctx)
	job := &task{project: project, checks: make(chan syncclient.Check, 1), cancel: cancel,
		done: make(chan struct{}), progress: syncclient.Progress{Message: "Ожидание проверки"}}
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
			a.window.Synchronize(func() {
				if a.tasks[project.Name] != job {
					return
				}
				job.progress = progress
				a.progress[project.Name] = progress
				if progress.LoginRequired && a.signed && !a.busy {
					a.signed = false
					a.updateSession("BSL Hub: требуется повторный вход (OAuth)")
					a.restartWorkers()
					return
				}
				a.refreshList()
			})
		}, func(at time.Time, message string) {
			if ctx.Err() == nil {
				a.window.Synchronize(func() {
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

func (a *application) selected() (int, *task) {
	index := a.list.CurrentIndex()
	if index < 0 || index >= len(a.config.Projects) {
		return -1, nil
	}
	if a.config.Paused {
		return index, nil
	}
	return index, a.tasks[a.config.Projects[index].Name]
}

func (a *application) refreshList() {
	selected := a.list.CurrentIndex()
	selectedName := ""
	if selected >= 0 && selected < len(a.listNames) {
		selectedName = a.listNames[selected]
	}
	rows := make([]string, 0, len(a.config.Projects))
	names := make([]string, 0, len(a.config.Projects))
	for _, project := range a.config.Projects {
		message := "Ожидает входа через OAuth"
		switch {
		case project.Name == a.removing:
			message = "Удаление с BSL Hub…"
		case project.Removal != nil:
			message = "Удаление не завершено"
		case project.Name == a.reindexing:
			message = "Сверка локального индекса…"
		case a.conversion != nil && project.Name == a.conversion.project:
			message = a.conversion.stage
		case a.config.Import != nil || a.conversion != nil || a.config.Paused:
			message = "На паузе"
		default:
			if job := a.tasks[project.Name]; job != nil {
				message = job.progress.Message
			} else if a.progress[project.Name].FolderMissing {
				message = syncclient.ErrFolderNotFound.Error()
			}
		}
		row := project.Name
		if message != "" {
			row += "  ·  " + message
		}
		rows = append(rows, row)
		names = append(names, project.Name)
	}
	if a.conversion != nil && a.conversion.kind != "pack" {
		rows = append(rows, filepath.Base(a.conversion.folder)+"  ·  "+a.conversion.stage)
		names = append(names, "")
	}
	if !slices.Equal(rows, a.listRows) {
		a.listRows, a.listNames = rows, names
		_ = a.list.SetModel(rows)
		if len(rows) > 0 {
			if index := slices.Index(names, selectedName); index >= 0 {
				selected = index
			}
			_ = a.list.SetCurrentIndex(max(0, min(selected, len(rows)-1)))
		}
	}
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
	index, job := a.selected()
	a.actionsButton.SetEnabled(index >= 0 && a.conversion == nil)
	a.addButton.SetEnabled(a.available() && len(a.config.Projects) < 32)
	a.check.SetEnabled(job != nil && a.conversion == nil)
	a.check.SetToolTipText("Проверить выбранный репозиторий вне очереди и отправить изменения (если есть) на BSL Hub.")
	if job != nil && job.progress.DeleteCount > 0 {
		a.check.SetToolTipText(fmt.Sprintf("В папке отсутствуют файлы (%d). Проверить изменения и решить, удалять ли их с BSL Hub.", job.progress.DeleteCount))
	}
	if index < 0 {
		_ = a.repoLocation.SetText("")
		a.repoLocation.SetToolTipText("")
		return
	}
	project := a.config.Projects[index]
	value := project.Folder
	progress := a.progress[project.Name]
	if progress.Revision > 0 {
		value += fmt.Sprintf("  ·  Ревизия: %d", progress.Revision)
	}
	if progress.IndexedAt != nil {
		value += "  ·  Индекс: " + progress.IndexedAt.Local().Format("02.01 15:04")
	}
	if a.config.Paused && progress.FolderMissing && project.Removal == nil {
		value += "  ·  " + syncclient.ErrFolderNotFound.Error()
	}
	_ = a.repoLocation.SetText(value)
	a.repoLocation.SetToolTipText(value)
	_ = a.repoLocation.Invalidate()
}

func (a *application) add() {
	if len(a.config.Projects) >= 32 {
		a.showError(fmt.Errorf("можно добавить до 32 репозиториев"))
		return
	}
	folder, err := openDirectory(a.window.Handle())
	if err != nil {
		a.showError(err)
		return
	}
	if folder == "" {
		return
	}
	a.addFolder(folder)
}

func (a *application) addFolder(folder string) {
	folder = filepath.Clean(folder)
	if a.folderUsed(folder, "") {
		a.showError(errors.New("эта папка уже добавлена"))
		return
	}
	var dialog *walk.Dialog
	var name *walk.LineEdit
	var accept, cancel *walk.PushButton
	prompt := d.Dialog{
		AssignTo: &dialog, Title: "Новый репозиторий", Icon: a.window.Icon(), MinSize: d.Size{Width: 425},
		Layout: d.VBox{}, DefaultButton: &accept, CancelButton: &cancel,
		Children: []d.Widget{
			d.Label{Text: folder, ToolTipText: folder},
			d.Label{Text: "Имя проекта на Hub"},
			d.LineEdit{AssignTo: &name, Text: strings.ToLower(filepath.Base(folder))},
			d.Composite{Layout: d.HBox{MarginsZero: true}, Children: []d.Widget{
				d.HSpacer{},
				d.PushButton{AssignTo: &accept, Text: "Добавить", ToolTipText: "Подключить эту папку к синхронизации под указанным именем на BSL Hub.", OnClicked: func() {
					project := syncclient.Project{Name: strings.TrimSpace(name.Text()), Folder: folder, Registration: rand.Text()}
					if err := syncclient.ValidateProject(project); err != nil {
						walk.MsgBox(dialog, title, err.Error(), walk.MsgBoxIconWarning)
						return
					}
					for _, previous := range a.config.Projects {
						if previous.Name == project.Name {
							walk.MsgBox(dialog, title, "Имя проекта уже используется.", walk.MsgBoxIconWarning)
							return
						}
					}
					next := a.config
					next.Projects = append(slices.Clone(next.Projects), project)
					if err := saveConfig(a.dir, next); err != nil {
						a.errors.Error("Не удалось добавить репозиторий", "error", err)
						walk.MsgBox(dialog, title, err.Error(), walk.MsgBoxIconError)
						return
					}
					a.config = next
					dialog.Accept()
				}},
				d.PushButton{AssignTo: &cancel, Text: "Отмена", ToolTipText: "Закрыть окно без добавления репозитория. Исходники останутся на диске.", OnClicked: func() { dialog.Cancel() }},
			}},
		},
	}
	code, err := prompt.Run(a.window)
	if err != nil {
		a.showError(err)
	} else if code == walk.DlgCmdOK {
		added := a.config.Projects[len(a.config.Projects)-1]
		a.recordEvent(time.Now(), fmt.Sprintf("Добавлен репозиторий [%s] -> %s", added.Folder, added.Name))
		a.startProject(added)
		a.refreshList()
		_ = a.list.SetCurrentIndex(len(a.config.Projects) - 1)
	}
}

func (a *application) requestCheck() {
	_, job := a.selected()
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
}

func sendCheck(job *task, check syncclient.Check) {
	select {
	case <-job.checks:
	default:
	}
	job.checks <- check
}
