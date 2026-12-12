package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"bsl-sync-client/internal/syncclient"
	"github.com/lxn/walk"
	d "github.com/lxn/walk/declarative"
)

type activeRemoval struct {
	cancel      context.CancelFunc
	startedAt   time.Time
	inProgress  bool
	interactive bool
	loggedStart bool
}

type removalErrorChoice int

const (
	removalChoiceCancel removalErrorChoice = iota
	removalChoiceRetry
	removalChoiceLocalOnly
)

func (a *application) reindexSelected() {
	index, _ := a.selected()
	if index < 0 {
		return
	}
	a.reindexProject(index)
}

func (a *application) reindexProject(index int) {
	if index < 0 || index >= len(a.config.Projects) || !a.available() {
		return
	}
	project := a.config.Projects[index]
	if project.Removal != nil || a.isRemoving(project.Name) {
		return
	}
	a.resetReplacedFolders(index)
	project = a.config.Projects[index]
	var job *task
	if !a.config.Paused {
		job = a.tasks[project.Name]
	}
	if project.EnableLocal && project.DisableRemote {
		if err := a.db.RequestFullCheck(a.ctx, a.config, project); err != nil {
			a.showError(err)
			return
		}
		if a.local != nil {
			a.local.check(project.LocalProjectID)
		}
		a.recordEvent(time.Now(), "Полная проверка изменений ["+project.Name+"]")
		return
	}
	if err := a.db.RequestFullCheck(a.ctx, a.config, project); err != nil {
		a.showError(err)
		return
	}
	a.recordEvent(time.Now(), "Полная проверка изменений ["+project.Name+"]")
	if job != nil {
		sendCheck(job, syncclient.Check{})
		return
	}
	a.reindexing = project.Name
	a.refreshList()
	engine := syncclient.NewEngine(a.config, a.db, nil, folderIdentity, a.errors)
	previous := a.stopProject(project.Name)
	a.operations.Go(func() {
		if previous != nil {
			<-previous
		}
		count, err := engine.VerifyLocalIndex(a.ctx, project)
		if a.ctx.Err() != nil {
			return
		}
		a.runOnUI(func() {
			a.reindexing = ""
			a.startProject(project)
			a.refreshList()
			if err != nil {
				a.showError(err)
				return
			}
			a.recordEvent(time.Now(), fmt.Sprintf("Проверка [%s] завершена. Файлов в индексе: %d", project.Name, count))
		})
	})
}

func canonicalFolderKey(folder string) string {
	clean := filepath.Clean(folder)
	if resolved, err := syncclient.ResolveWindowsPath(clean); err == nil {
		return filepath.Clean(resolved)
	}
	return clean
}

func (a *application) findProjectByFolder(folder string) (int, bool) {
	target := canonicalFolderKey(folder)
	idx := slices.IndexFunc(a.config.Projects, func(project syncclient.Project) bool {
		return strings.EqualFold(canonicalFolderKey(project.Folder), target)
	})
	return idx, idx >= 0
}

func (a *application) folderUsed(folder, except string) bool {
	target := canonicalFolderKey(folder)
	return slices.ContainsFunc(a.config.Projects, func(project syncclient.Project) bool {
		return project.Name != except && strings.EqualFold(canonicalFolderKey(project.Folder), target)
	})
}

func (a *application) saveProject(index int, project syncclient.Project) error {
	next := a.config
	next.Projects = slices.Clone(next.Projects)
	next.Projects[index] = project
	if err := saveConfig(a.dir, next); err != nil {
		return err
	}
	a.config = next
	return nil
}

func (a *application) relocate() {
	index, _ := a.selected()
	if index < 0 || a.isRemoving(a.config.Projects[index].Name) || a.config.Projects[index].Removal != nil {
		return
	}
	project := a.config.Projects[index]
	folder, err := openDirectory(a.window.Handle())
	if err != nil {
		a.showError(err)
		return
	}
	if folder == "" {
		return
	}
	folder = filepath.Clean(folder)
	if a.folderUsed(folder, project.Name) {
		a.showError(errors.New("эта папка уже добавлена"))
		return
	}
	next, err := syncclient.RelocateProject(project, folder, folderIdentity)
	if err == nil {
		err = a.saveProject(index, next)
	}
	if err != nil {
		a.showError(err)
		return
	}
	progress := a.progress[project.Name]
	progress.FolderMissing = false
	progress.FolderReplaced = false
	a.progress[project.Name] = progress
	a.refreshPartialErrors(project.Name, next.Folder)
	a.recordEvent(time.Now(), fmt.Sprintf("Новая папка репозитория [%s] → %s", project.Name, next.Folder))
	a.restartWorkers()
	a.refreshLocalProjects()
	a.refreshPatchState(next.Name)
}

func (a *application) projectFolderReplaced(name string) bool {
	if a.tasks != nil {
		if job := a.tasks[name]; job != nil && job.progress.FolderReplaced {
			return true
		}
	}
	return a.progress != nil && a.progress[name].FolderReplaced
}

// reconcileReplacedFoldersOnStartup resets stale folder identity bindings when a previously
// removed repository directory has been restored at the same path before client startup.
func (a *application) reconcileReplacedFoldersOnStartup() {
	if len(a.config.Projects) == 0 {
		return
	}
	next := a.config
	next.Projects = slices.Clone(a.config.Projects)
	var recovered []string
	for i, project := range next.Projects {
		updated, changed, err := syncclient.ReconcileReplacedFolder(a.ctx, a.db, a.config, project, folderIdentity)
		if err != nil {
			if a.errors != nil {
				a.errors.Error("Не удалось проверить идентификатор папки репозитория при запуске", "project", project.Name, "error", err)
			}
			continue
		}
		if changed {
			next.Projects[i] = updated
			recovered = append(recovered, updated.Name)
		}
	}
	if len(recovered) == 0 {
		return
	}
	if err := saveConfig(a.dir, next); err != nil {
		if a.errors != nil {
			a.errors.Error("Не удалось сохранить обновлённые идентификаторы папок при запуске", "error", err)
		}
		return
	}
	a.config = next
	now := time.Now()
	for _, name := range recovered {
		a.recordEvent(now, fmt.Sprintf("Папка репозитория [%s] обнаружена заново — статус замены сброшен", name))
	}
}

// resetReplacedFolders checks projects currently in the "folder replaced" state and, if their
// directory exists again at the configured path, rebinds them to the current folder identity.
func (a *application) resetReplacedFolders(indices ...int) bool {
	if len(indices) == 0 {
		return false
	}
	next := a.config
	next.Projects = slices.Clone(a.config.Projects)
	var recovered []syncclient.Project
	var hasLocal bool
	for _, idx := range indices {
		if idx < 0 || idx >= len(next.Projects) {
			continue
		}
		project := next.Projects[idx]
		if project.Removal != nil || a.isRemoving(project.Name) || !a.projectFolderReplaced(project.Name) {
			continue
		}
		updated, err := syncclient.RelocateProject(project, project.Folder, folderIdentity)
		if err != nil {
			if !errors.Is(err, syncclient.ErrFolderNotFound) && a.errors != nil {
				a.errors.Error("Не удалось сбросить статус замены папки", "project", project.Name, "error", err)
			}
			continue
		}
		next.Projects[idx] = updated
		recovered = append(recovered, updated)
		if updated.EnableLocal {
			hasLocal = true
		}
	}
	if len(recovered) == 0 {
		return false
	}
	if err := saveConfig(a.dir, next); err != nil {
		a.showError(err)
		return false
	}
	a.config = next
	now := time.Now()
	for _, p := range recovered {
		if a.progress != nil {
			progress := a.progress[p.Name]
			progress.FolderMissing = false
			progress.FolderReplaced = false
			progress.Message = "ожидание проверки"
			a.progress[p.Name] = progress
		}
		a.refreshPartialErrors(p.Name, p.Folder)
		a.recordEvent(now, fmt.Sprintf("Папка репозитория [%s] восстановлена — выполняется проверка", p.Name))
	}
	a.restartWorkers()
	if hasLocal && a.local != nil {
		a.refreshLocalProjects()
	}
	for _, p := range recovered {
		a.refreshPatchState(p.Name)
	}
	return true
}

// Active workers check their roots on startup. Check here if syncing is inactive.
func (a *application) checkInactiveFolders() {
	if a.signed && !a.config.Paused {
		return
	}
	projects, generation := a.config.Projects, a.generation
	a.operations.Go(func() {
		for _, project := range projects {
			if a.ctx.Err() != nil {
				return
			}
			if project.Removal != nil {
				continue
			}
			err := syncclient.CheckFolder(project.Folder)
			if err == nil {
				continue
			}
			a.runOnUI(func() {
				if a.generation != generation {
					return
				}
				progress := a.progress[project.Name]
				progress.FolderMissing = errors.Is(err, syncclient.ErrFolderNotFound)
				a.progress[project.Name] = progress
				a.errors.Error("Ошибка папки репозитория", "project", project.Name, "error", err)
				a.recordEvent(time.Now(), fmt.Sprintf("Ошибка [%s]: %s", project.Name, err))
				a.refreshList()
			})
		}
	})
}

func (a *application) projectIndex(name string) int {
	return slices.IndexFunc(a.config.Projects, func(project syncclient.Project) bool { return project.Name == name })
}

func (a *application) isRemoving(name string) bool {
	return name != "" && a.removals != nil && a.removals[name] != nil
}

func (a *application) cancelRemoval(name string) {
	if a.removals == nil {
		return
	}
	if rem := a.removals[name]; rem != nil {
		delete(a.removals, name)
		rem.cancel()
	}
}

func (a *application) cancelRemovals() {
	if a.removals == nil {
		return
	}
	for name, rem := range a.removals {
		delete(a.removals, name)
		rem.cancel()
	}
}

func (a *application) resumePendingRemovals() {
	if !a.signed || a.oauth == nil || a.config.Import != nil {
		return
	}
	for _, project := range a.config.Projects {
		if project.Removal == nil || project.DisableRemote || a.isRemoving(project.Name) {
			continue
		}
		if project.Removal.Hub != a.config.Hub || project.Removal.Version == "" {
			continue
		}
		a.startRemoval(project, nil, false)
	}
}

func (a *application) remove() {
	index, _ := a.selected()
	if index < 0 || !a.available() {
		return
	}
	project := a.config.Projects[index]
	if project.EnableLocal && project.DisableRemote {
		if walk.MsgBox(a.window, title, fmt.Sprintf("Убрать локальный проект «%s» из MCP? Исходные файлы на диске сохранятся.", project.Name), walk.MsgBoxYesNo|walk.MsgBoxIconWarning|walk.MsgBoxDefButton2) != walk.DlgCmdYes {
			return
		}
		next := a.config
		next.Projects = slices.Delete(slices.Clone(next.Projects), index, index+1)
		enqueueLocalRemoval(&next, project)
		if err := saveConfig(a.dir, next); err != nil {
			a.showError(err)
			return
		}
		a.config = next
		delete(a.progress, project.Name)
		delete(a.partialErrors, project.Name)
		delete(a.localProgress, project.LocalProjectID)
		delete(a.localTrackers, project.LocalProjectID)
		a.forgetPatchState(project)
		a.refreshLocalProjects()
		a.recordEvent(time.Now(), fmt.Sprintf("Локальный проект [%s] отключён", project.Name))
		return
	}
	if !project.EnableLocal && project.DisableRemote {
		if walk.MsgBox(a.window, title, fmt.Sprintf("Убрать «%s» из списка? Локальные файлы сохранятся.", project.Name), walk.MsgBoxYesNo|walk.MsgBoxIconWarning|walk.MsgBoxDefButton2) != walk.DlgCmdYes {
			return
		}
		next := a.config
		next.Projects = slices.Delete(slices.Clone(next.Projects), index, index+1)
		if err := saveConfig(a.dir, next); err != nil {
			a.showError(err)
			return
		}
		a.config = next
		delete(a.progress, project.Name)
		delete(a.partialErrors, project.Name)
		a.forgetPatchState(project)
		a.refreshList()
		a.recordEvent(time.Now(), fmt.Sprintf("Репозиторий [%s] убран из списка", project.Name))
		return
	}
	if a.isRemoving(project.Name) {
		if a.confirmAbortInProgressRemoval(project) {
			a.removeProjectLocalOnly(project, true)
		}
		return
	}
	if project.Removal != nil {
		if !a.signed || a.oauth == nil {
			if a.showRemovalErrorDialog(project, syncclient.ErrLoginRequired, false, true) == removalChoiceLocalOnly {
				a.removeProjectLocalOnly(project, false)
			}
			return
		}
		if lastErr := a.removalErrors[project.Name]; lastErr != "" {
			conflict := project.Removal.Version == ""
			switch a.showRemovalErrorDialog(project, errors.New(lastErr), conflict, false) {
			case removalChoiceRetry:
				a.startRemoval(project, nil, true)
			case removalChoiceLocalOnly:
				a.removeProjectLocalOnly(project, false)
			}
			return
		}
		a.startRemoval(project, nil, true)
		return
	}
	message := fmt.Sprintf("Репозиторий «%s» будет исключён из списка. Его копия на BSL Hub будет удалена целиком. Локальные файлы сохранятся.\r\n\r\nПродолжить?", project.Name)
	if project.EnableLocal {
		message = fmt.Sprintf("Репозиторий «%s» будет отключён от локального MCP, а его копия на BSL Hub будет удалена целиком. Локальные файлы сохранятся.\r\n\r\nПродолжить?", project.Name)
	}
	if walk.MsgBox(a.window, title, message, walk.MsgBoxYesNo|walk.MsgBoxIconWarning|walk.MsgBoxDefButton2) != walk.DlgCmdYes {
		return
	}
	previous := a.stopProject(project.Name)
	a.startRemoval(project, previous, true)
}

func (a *application) startRemoval(project syncclient.Project, previous <-chan struct{}, interactive bool) {
	if a.removals == nil {
		a.removals = make(map[string]*activeRemoval)
	}
	if a.removalErrors == nil {
		a.removalErrors = make(map[string]string)
	}
	a.cancelRemoval(project.Name)
	delete(a.removalErrors, project.Name)

	remCtx, cancel := context.WithCancel(a.ctx)
	rem := &activeRemoval{
		cancel:      cancel,
		startedAt:   time.Now(),
		interactive: interactive,
	}
	a.removals[project.Name] = rem
	if interactive {
		rem.loggedStart = true
		a.recordEvent(time.Now(), fmt.Sprintf("[%s] Сервер: удаление репозитория из кэша…", project.Name))
	}
	a.refreshList()

	config, auth := a.config, a.oauth
	signed := a.signed && auth != nil
	a.operations.Go(func() {
		if previous != nil {
			select {
			case <-previous:
			case <-remCtx.Done():
				cancel()
				return
			}
		}
		var marker syncclient.Removal
		var err error
		if signed {
			marker, err = syncclient.PrepareRemoval(remCtx, config, auth, a.db, project)
		} else {
			err = syncclient.ErrLoginRequired
		}
		if remCtx.Err() != nil {
			cancel()
			return
		}
		// runOnUI posts asynchronously to the Windows message queue, so remCtx
		// must stay alive until the UI callback hands off or finishes removal.
		if !a.runOnUI(func() {
			if remCtx.Err() != nil || a.removals[project.Name] != rem {
				cancel()
				return
			}
			if err != nil {
				a.finishRemoval(project, rem, err)
				return
			}
			index := a.projectIndex(project.Name)
			if index < 0 {
				delete(a.removals, project.Name)
				cancel()
				return
			}
			project = a.config.Projects[index]
			if project.Removal == nil || *project.Removal != marker {
				project.Removal = &marker
				// Persist before the request so a lost response or restart cannot restart uploads.
				if err := a.saveProject(index, project); err != nil {
					a.finishRemoval(project, rem, err)
					return
				}
			}
			a.operations.Go(func() {
				defer cancel()
				err := syncclient.RemoveProjectWithProgress(remCtx, config, auth, a.db, project, func(progress syncclient.RemovalProgress) {
					if remCtx.Err() != nil {
						return
					}
					a.runOnUI(func() {
						if a.removals[project.Name] != rem {
							return
						}
						if !rem.inProgress && !progress.StartedAt.IsZero() {
							rem.startedAt = progress.StartedAt
						}
						rem.inProgress = progress.InProgress
						if !rem.loggedStart {
							rem.loggedStart = true
							a.recordEvent(time.Now(), fmt.Sprintf("[%s] Сервер: удаление репозитория из кэша…", project.Name))
						}
						a.refreshList()
					})
				})
				if remCtx.Err() != nil {
					return
				}
				a.runOnUI(func() { a.finishRemoval(project, rem, err) })
			})
		}) {
			cancel()
		}
	})
}

func (a *application) finishRemoval(project syncclient.Project, rem *activeRemoval, err error) {
	if a.removals[project.Name] != rem {
		return
	}
	delete(a.removals, project.Name)
	rem.cancel()

	if err == nil {
		index := a.projectIndex(project.Name)
		if index >= 0 {
			next := a.config
			next.Projects = slices.Delete(slices.Clone(next.Projects), index, index+1)
			enqueueLocalRemoval(&next, project)
			if saveErr := saveConfig(a.dir, next); saveErr != nil {
				a.showError(saveErr)
				a.refreshList()
				return
			}
			a.config = next
		}
		delete(a.progress, project.Name)
		delete(a.partialErrors, project.Name)
		delete(a.localProgress, project.LocalProjectID)
		delete(a.localTrackers, project.LocalProjectID)
		delete(a.removalErrors, project.Name)
		a.forgetPatchState(project)
		if elapsed := time.Since(rem.startedAt); elapsed >= 2*time.Second {
			a.recordEvent(time.Now(), fmt.Sprintf("[%s] Сервер: репозиторий удалён за %s", project.Name, syncclient.FormatDuration(elapsed)))
		} else {
			a.recordEvent(time.Now(), fmt.Sprintf("[%s] Сервер: репозиторий удалён", project.Name))
		}
		if a.local != nil {
			a.refreshLocalProjects()
		}
		a.refreshList()
		return
	}

	loginRequired := errors.Is(err, syncclient.ErrLoginRequired)
	conflict := project.Removal != nil && errors.Is(err, syncclient.ErrRemovalConflict)
	a.errors.Error("Не удалось удалить репозиторий на сервере", "project", project.Name, "error", syncclient.ErrorForLog(err))
	a.recordEvent(time.Now(), fmt.Sprintf("Ошибка [%s]: не удалось удалить на сервере — %s", project.Name, err))
	if a.removalErrors == nil {
		a.removalErrors = make(map[string]string)
	}
	a.removalErrors[project.Name] = err.Error()

	if conflict {
		if index := a.projectIndex(project.Name); index >= 0 && a.config.Projects[index].Removal != nil {
			updated := a.config.Projects[index]
			marker := *updated.Removal
			marker.Version = ""
			updated.Removal = &marker
			if saveErr := a.saveProject(index, updated); saveErr != nil {
				a.errors.Error("Не удалось обновить маркер удаления", "project", project.Name, "error", saveErr)
			} else {
				project = updated
			}
		}
	}

	if loginRequired {
		a.signed = false
		a.updateSession("Сервер BSL Hub: требуется повторный вход (OAuth)")
		a.restartWorkers()
	} else {
		a.refreshList()
	}

	if !rem.interactive {
		return
	}
	if a.window != nil && !a.window.Visible() {
		a.show()
	}
	switch a.showRemovalErrorDialog(project, err, conflict, loginRequired) {
	case removalChoiceRetry:
		if index := a.projectIndex(project.Name); index >= 0 {
			a.startRemoval(a.config.Projects[index], nil, true)
		}
	case removalChoiceLocalOnly:
		a.removeProjectLocalOnly(project, false)
	case removalChoiceCancel:
		if index := a.projectIndex(project.Name); index >= 0 && a.config.Projects[index].Removal == nil {
			delete(a.removalErrors, project.Name)
			a.startProject(a.config.Projects[index])
			a.refreshList()
		}
	}
}

func (a *application) removeProjectLocalOnly(project syncclient.Project, serverStillDeleting bool) {
	a.cancelRemoval(project.Name)
	index := a.projectIndex(project.Name)
	if index < 0 {
		return
	}
	current := a.config.Projects[index]
	next := a.config
	next.Projects = slices.Delete(slices.Clone(next.Projects), index, index+1)
	enqueueLocalRemoval(&next, current)
	if err := saveConfig(a.dir, next); err != nil {
		a.showError(err)
		return
	}
	a.config = next
	delete(a.progress, current.Name)
	delete(a.partialErrors, current.Name)
	delete(a.localProgress, current.LocalProjectID)
	delete(a.localTrackers, current.LocalProjectID)
	delete(a.removalErrors, current.Name)
	a.forgetPatchState(current)

	forgetErr := a.db.ForgetProject(a.ctx, a.config, current)
	if serverStillDeleting {
		a.recordEvent(time.Now(), fmt.Sprintf("[%s] Сервер: запись удалена только на клиенте (удаление на сервере продолжается в фоне)", current.Name))
	} else {
		a.recordEvent(time.Now(), fmt.Sprintf("[%s] Сервер: запись удалена только на клиенте (очистите копию на сервере вручную)", current.Name))
	}
	if a.local != nil {
		a.refreshLocalProjects()
	}
	a.refreshList()
	if forgetErr != nil {
		a.showError(forgetErr)
	}
}

func (a *application) confirmAbortInProgressRemoval(project syncclient.Project) bool {
	var dialog *walk.Dialog
	var removeLocal, keepWaiting *walk.PushButton
	confirmed := false
	prompt := d.Dialog{
		AssignTo:      &dialog,
		Title:         "Удаление репозитория",
		Icon:          a.window.Icon(),
		MinSize:       d.Size{Width: 480},
		Layout:        d.VBox{Margins: d.Margins{Left: 16, Top: 14, Right: 16, Bottom: 14}, Spacing: 10},
		DefaultButton: &keepWaiting,
		CancelButton:  &keepWaiting,
		Children: []d.Widget{
			d.TextLabel{
				Text:    fmt.Sprintf("Удаление «%s» из кэша сервера ещё выполняется.", project.Name),
				MinSize: d.Size{Width: 440},
			},
			d.TextLabel{
				Text:    "Убрать запись из клиента сейчас? Сервер продолжит очистку в фоне; при необходимости копию на сервере можно почистить вручную.",
				MinSize: d.Size{Width: 440},
			},
			d.Composite{Layout: d.HBox{MarginsZero: true, Spacing: 8}, Children: []d.Widget{
				d.HSpacer{},
				d.PushButton{
					AssignTo: &removeLocal,
					Text:     "Удалить только на клиенте",
					MinSize:  d.Size{Width: 170},
					OnClicked: func() {
						confirmed = true
						dialog.Accept()
					},
				},
				d.PushButton{
					AssignTo:  &keepWaiting,
					Text:      "Продолжить ожидание",
					MinSize:   d.Size{Width: 150},
					OnClicked: func() { dialog.Cancel() },
				},
			}},
		},
	}
	if _, err := prompt.Run(a.window); err != nil {
		a.showError(err)
		return false
	}
	return confirmed
}

func (a *application) showRemovalErrorDialog(project syncclient.Project, err error, conflict, loginRequired bool) removalErrorChoice {
	var dialog *walk.Dialog
	var retryBtn, localBtn, cancelBtn *walk.PushButton
	choice := removalChoiceCancel

	detail := err.Error()
	if loginRequired {
		detail = "требуется вход на сервер BSL Hub (OAuth)"
	}
	hint := "Вы можете повторить попытку или удалить запись только на клиенте (копию на сервере в этом случае потребуется очистить вручную)."
	if loginRequired {
		hint = "Вы можете выполнить вход в BSL Hub и повторить удаление позже, либо удалить запись только на клиенте (копию на сервере потребуется очистить вручную)."
	} else if conflict {
		hint = "Версия репозитория на сервере изменилась. Можно запросить актуальную версию и повторить удаление, либо удалить запись только на клиенте (очистив копию на сервере вручную)."
	}

	buttons := []d.Widget{d.HSpacer{}}
	if !loginRequired {
		buttons = append(buttons, d.PushButton{
			AssignTo: &retryBtn,
			Text:     "Повторить",
			MinSize:  d.Size{Width: 100},
			OnClicked: func() {
				choice = removalChoiceRetry
				dialog.Accept()
			},
		})
	}
	buttons = append(buttons,
		d.PushButton{
			AssignTo: &localBtn,
			Text:     "Удалить только на клиенте",
			MinSize:  d.Size{Width: 175},
			OnClicked: func() {
				choice = removalChoiceLocalOnly
				dialog.Accept()
			},
		},
		d.PushButton{
			AssignTo:  &cancelBtn,
			Text:      "Отмена",
			MinSize:   d.Size{Width: 92},
			OnClicked: func() { dialog.Cancel() },
		},
	)

	defaultBtn := &cancelBtn
	if !loginRequired {
		defaultBtn = &retryBtn
	}

	prompt := d.Dialog{
		AssignTo:      &dialog,
		Title:         "Ошибка удаления репозитория",
		Icon:          a.window.Icon(),
		MinSize:       d.Size{Width: 500},
		Layout:        d.VBox{Margins: d.Margins{Left: 16, Top: 14, Right: 16, Bottom: 14}, Spacing: 10},
		DefaultButton: defaultBtn,
		CancelButton:  &cancelBtn,
		Children: []d.Widget{
			d.TextLabel{
				Text:    fmt.Sprintf("Не удалось удалить «%s» на сервере BSL Hub.", project.Name),
				MinSize: d.Size{Width: 460},
			},
			d.TextLabel{
				Text:    "Причина: " + detail,
				MinSize: d.Size{Width: 460},
			},
			d.TextLabel{
				Text:    hint,
				MinSize: d.Size{Width: 460},
			},
			d.Composite{Layout: d.HBox{MarginsZero: true, Spacing: 8}, Children: buttons},
		},
	}
	if _, runErr := prompt.Run(a.window); runErr != nil {
		a.errors.Error("Не удалось показать диалог ошибки удаления", "error", runErr)
		return removalChoiceCancel
	}
	return choice
}
