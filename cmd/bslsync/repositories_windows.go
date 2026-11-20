package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"bsl-sync-client/internal/syncclient"
	"bsl-sync-client/projectindex"
	"github.com/lxn/walk"
)

func (a *application) reindexSelected() {
	index, _ := a.selected()
	if index < 0 || a.reindexing != "" || a.removing != "" || a.config.Projects[index].Removal != nil {
		return
	}
	project := a.config.Projects[index]
	dbPath := filepath.Join(a.dir, "sync.db")
	a.reindexing = project.Name
	a.showSelection()
	a.recordEvent(time.Now(), "Пересчёт локального индекса ["+project.Name+"]")
	a.operations.Go(func() {
		db, err := projectindex.Open(dbPath)
		var stats projectindex.Stats
		if err == nil {
			stats, err = projectindex.Reindex(a.ctx, db, project.Folder, dbPath)
			db.Close()
		}
		if a.ctx.Err() != nil {
			return
		}
		a.window.Synchronize(func() {
			a.reindexing = ""
			a.showSelection()
			if err != nil {
				a.showError(err)
				return
			}
			a.recordEvent(time.Now(), fmt.Sprintf("Индекс [%s] пересчитан. Файлов: %d, обновлено: %d, пропало: %d", project.Name, stats.Files, stats.Updated, stats.Removed))
			if job := a.tasks[project.Name]; job != nil && job.project.Folder == project.Folder {
				sendCheck(job, syncclient.Check{})
			}
		})
	})
}

func (a *application) folderUsed(folder, except string) bool {
	return slices.ContainsFunc(a.config.Projects, func(project syncclient.Project) bool {
		return project.Name != except && strings.EqualFold(filepath.Clean(project.Folder), folder)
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
			a.window.Synchronize(func() {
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
	if index < 0 || !a.signed || a.busy || a.removing != "" {
		return
	}
	project := a.config.Projects[index]
	message := fmt.Sprintf("Репозиторий «%s» будет исключён из индекса. Его копия на BSL Hub будет удалена целиком. Локальные файлы сохранятся.\r\n\r\nПродолжить?", project.Name)
	if walk.MsgBox(a.window, title, message, walk.MsgBoxYesNo|walk.MsgBoxIconWarning|walk.MsgBoxDefButton2) != walk.DlgCmdYes {
		return
	}
	config, auth, previous := a.config, a.oauth, a.workersDone
	a.removing = project.Name
	a.updateConnectionControls()
	a.restartWorkers()
	a.operations.Go(func() {
		if previous != nil {
			select {
			case <-previous:
			case <-a.ctx.Done():
				return
			}
		}
		marker, err := syncclient.PrepareRemoval(a.ctx, config, auth, a.db, project)
		if a.ctx.Err() != nil {
			return
		}
		a.window.Synchronize(func() {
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
					a.window.Synchronize(func() { a.finishRemoval(project, err) })
				}
			})
		})
	})
}

func (a *application) finishRemoval(project syncclient.Project, err error) {
	if err == nil {
		next := a.config
		index := a.projectIndex(project.Name)
		next.Projects = slices.Delete(slices.Clone(next.Projects), index, index+1)
		if err = saveConfig(a.dir, next); err == nil {
			a.config = next
			delete(a.progress, project.Name)
			a.recordEvent(time.Now(), fmt.Sprintf("Репозиторий [%s] убран", project.Name))
		}
	} else if errors.Is(err, syncclient.ErrRemovalConflict) {
		marker := *project.Removal
		marker.Version = ""
		project.Removal = &marker
		err = errors.Join(err, a.saveProject(a.projectIndex(project.Name), project))
	}
	a.removing = ""
	if errors.Is(err, syncclient.ErrLoginRequired) {
		a.signed = false
		a.updateSession("Повторите вход через OAuth")
	} else {
		a.updateConnectionControls()
	}
	a.restartWorkers()
	if err != nil {
		a.showError(err)
	}
}
