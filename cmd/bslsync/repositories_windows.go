package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"bsl-sync-client/internal/syncclient"
	"github.com/lxn/walk"
)

func (a *application) reindexSelected() {
	index, job := a.selected()
	if index < 0 || !a.available() || a.config.Projects[index].Removal != nil {
		return
	}
	project := a.config.Projects[index]
	if project.EnableLocal && project.DisableRemote {
		if err := a.db.RequestFullCheck(a.ctx, a.config, project); err != nil {
			a.showError(err)
			return
		}
		a.local.check(project.LocalProjectID)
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
	if index < 0 || a.removing != "" || a.config.Projects[index].Removal != nil {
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
	a.progress[project.Name] = progress
	a.recordEvent(time.Now(), fmt.Sprintf("Новая папка репозитория [%s] → %s", project.Name, next.Folder))
	a.restartWorkers()
	a.refreshLocalProjects()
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
		delete(a.localProgress, project.LocalProjectID)
		delete(a.localTrackers, project.LocalProjectID)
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
		a.refreshList()
		a.recordEvent(time.Now(), fmt.Sprintf("Репозиторий [%s] убран из списка", project.Name))
		return
	}
	message := fmt.Sprintf("Репозиторий «%s» будет исключён из списка. Его копия на BSL Hub будет удалена целиком. Локальные файлы сохранятся.\r\n\r\nПродолжить?", project.Name)
	if project.EnableLocal {
		message = fmt.Sprintf("Репозиторий «%s» будет отключён от локального MCP, а его копия на BSL Hub будет удалена целиком. Локальные файлы сохранятся.\r\n\r\nПродолжить?", project.Name)
	}
	if walk.MsgBox(a.window, title, message, walk.MsgBoxYesNo|walk.MsgBoxIconWarning|walk.MsgBoxDefButton2) != walk.DlgCmdYes {
		return
	}
	a.removing = project.Name
	previous := a.stopProject(project.Name)
	a.updateConnectionControls()
	a.refreshList()
	a.attemptRemoval(project, previous)
}

func (a *application) attemptRemoval(project syncclient.Project, previous <-chan struct{}) {
	config, auth := a.config, a.oauth
	signed := a.signed && auth != nil
	a.operations.Go(func() {
		if previous != nil {
			select {
			case <-previous:
			case <-a.ctx.Done():
				return
			}
		}
		var marker syncclient.Removal
		var err error
		if signed {
			marker, err = syncclient.PrepareRemoval(a.ctx, config, auth, a.db, project)
		} else {
			err = syncclient.ErrLoginRequired
		}
		if a.ctx.Err() != nil {
			return
		}
		a.runOnUI(func() {
			if err != nil {
				a.finishRemoval(project, err)
				return
			}
			project.Removal = &marker
			// Persist before the request so a lost response or restart cannot restart uploads.
			if err := a.saveProject(a.projectIndex(project.Name), project); err != nil {
				a.finishRemoval(project, err)
				return
			}
			a.operations.Go(func() {
				err := syncclient.RemoveProject(a.ctx, config, auth, a.db, project)
				if a.ctx.Err() == nil {
					a.runOnUI(func() { a.finishRemoval(project, err) })
				}
			})
		})
	})
}

func (a *application) finishRemoval(project syncclient.Project, err error) {
	loginRequired := errors.Is(err, syncclient.ErrLoginRequired)
	localOnly := false
	if err != nil {
		a.errors.Error("Не удалось убрать репозиторий", "project", project.Name, "error", syncclient.ErrorForLog(err))
		a.recordEvent(time.Now(), fmt.Sprintf("Ошибка [%s]: %s", project.Name, err))
		const options = walk.MsgBoxYesNo | walk.MsgBoxIconWarning | walk.MsgBoxDefButton2
		question := "Повторить удаление на BSL Hub?"
		conflict := project.Removal != nil && errors.Is(err, syncclient.ErrRemovalConflict)
		if conflict {
			question = "Запросить текущую версию репозитория на BSL Hub и повторить удаление?"
		}
		msg := fmt.Sprintf("Не удалось удалить «%s».\r\n%s\r\n\r\n%s", project.Name, err, question)
		if walk.MsgBox(a.window, "Ошибка удаления", msg, options) == walk.DlgCmdYes {
			if conflict {
				marker := *project.Removal
				marker.Version = ""
				project.Removal = &marker
			}
			a.attemptRemoval(project, nil)
			return
		}
		msg = fmt.Sprintf("BSL Hub не подтвердил удаление.\r\n\r\nУбрать «%s» из списка?", project.Name)
		localOnly = walk.MsgBox(a.window, "Список репозиториев", msg, options) == walk.DlgCmdYes
	}
	if err == nil || localOnly {
		next := a.config
		index := a.projectIndex(project.Name)
		next.Projects = slices.Delete(slices.Clone(next.Projects), index, index+1)
		enqueueLocalRemoval(&next, project)
		if err = saveConfig(a.dir, next); err == nil {
			a.config = next
			delete(a.progress, project.Name)
			delete(a.localProgress, project.LocalProjectID)
			delete(a.localTrackers, project.LocalProjectID)
			a.recordEvent(time.Now(), fmt.Sprintf("Репозиторий [%s] убран из списка", project.Name))
			if localOnly {
				// The durable settings no longer schedule uploads or retries.
				err = a.db.ForgetProject(a.ctx, a.config, project)
			}
		}
	} else if project.Removal != nil && errors.Is(err, syncclient.ErrRemovalConflict) {
		marker := *project.Removal
		marker.Version = ""
		project.Removal = &marker
		err = a.saveProject(a.projectIndex(project.Name), project)
	} else {
		err = nil
	}
	a.removing = ""
	a.refreshLocalProjects()
	if loginRequired {
		a.signed = false
		a.updateSession("BSL Hub: требуется повторный вход (OAuth)")
		a.restartWorkers()
	} else {
		a.updateConnectionControls()
		if index := a.projectIndex(project.Name); index >= 0 {
			a.startProject(a.config.Projects[index])
		}
		a.refreshList()
	}
	if err != nil {
		a.showError(err)
	}
}
