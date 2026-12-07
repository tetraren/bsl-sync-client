package main

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"bsl-sync-client/internal/patchdiff"
	"bsl-sync-client/internal/syncclient"
	"github.com/lxn/walk"
	"github.com/lxn/win"
	"golang.org/x/sys/windows"
)

//go:embed how-to-patch.html
var howToPatchHTML []byte

type repoPatchState struct {
	loaded       bool
	scanning     bool
	isMD         bool
	ext          string // ".cf" or ".cfe"
	configUUID   string
	platform     string
	hasBaseline  bool
	objectCount  int
	fileCount    int
	deletedCount int
	pending      *patchdiff.SnapshotInfo
}

func newDiffID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (a *application) ensureProjectDiffID(projectName string) (syncclient.Project, error) {
	idx := a.projectIndex(projectName)
	if idx < 0 {
		return syncclient.Project{}, errors.New("репозиторий не найден")
	}
	p := a.config.Projects[idx]
	if p.DiffID != "" {
		return p, nil
	}
	p.DiffID = newDiffID()
	if err := a.saveProject(idx, p); err != nil {
		return syncclient.Project{}, err
	}
	return p, nil
}

func (a *application) refreshAllPatchStates() {
	for _, p := range a.config.Projects {
		if p.Removal == nil {
			a.refreshPatchState(p.Name)
		}
	}
}

func (a *application) refreshPatchState(projectName string) {
	if a.diff == nil || projectName == "" {
		return
	}
	idx := a.projectIndex(projectName)
	if idx < 0 {
		return
	}
	project := a.config.Projects[idx]
	if project.Removal != nil || a.isRemoving(project.Name) {
		delete(a.patchStates, project.Name)
		a.updatePatchButton()
		return
	}
	if isEDTProject(project.Folder) || project.IsPlatformHelp() {
		a.patchStates[project.Name] = repoPatchState{loaded: true, isMD: false}
		a.updatePatchButton()
		return
	}

	cur := a.patchStates[project.Name]
	if cur.scanning {
		return
	}
	cur.scanning = true
	a.patchStates[project.Name] = cur

	if project.DiffID == "" {
		if updated, err := a.ensureProjectDiffID(project.Name); err == nil {
			project = updated
		}
	}

	a.operations.Go(func() {
		if a.patchSem != nil {
			select {
			case a.patchSem <- struct{}{}:
				defer func() { <-a.patchSem }()
			case <-a.ctx.Done():
				return
			}
		}
		st, err := a.computeRepoPatchState(a.ctx, project)
		if a.ctx.Err() != nil {
			return
		}
		a.runOnUI(func() {
			if err != nil {
				a.errors.Error("Не удалось проверить изменения для патча", "project", project.Name, "error", err)
				prev := a.patchStates[project.Name]
				prev.scanning = false
				a.patchStates[project.Name] = prev
				a.updatePatchButton()
				return
			}
			a.patchStates[project.Name] = st
			a.refreshList()
		})
	})
}

func (a *application) computeRepoPatchState(ctx context.Context, project syncclient.Project) (repoPatchState, error) {
	info, err := patchdiff.ReadConfigInfo(project.Folder)
	if err != nil {
		return repoPatchState{loaded: true, isMD: false}, nil
	}
	st := repoPatchState{
		loaded:     true,
		isMD:       true,
		ext:        info.Ext,
		configUUID: info.UUID,
		platform:   info.Platform,
	}
	if project.DiffID == "" || a.diff == nil {
		return st, nil
	}

	hasBase, err := a.diff.HasBaseline(ctx, project.DiffID)
	if err != nil {
		return st, err
	}
	if !hasBase && project.FolderID != "" {
		unpackFiles, err := a.db.ReadUnpackFiles(ctx, project.FolderID)
		if err != nil {
			return st, err
		}
		if len(unpackFiles) > 0 {
			if _, err := a.diff.RecordBaseline(ctx, project.DiffID, info.UUID, info.Ext, patchdiff.KindImport, unpackFiles); err != nil {
				return st, err
			}
			hasBase = true
		}
	}
	st.hasBaseline = hasBase

	pending, err := a.diff.PendingPatch(ctx, project.DiffID)
	if err != nil {
		return st, err
	}
	st.pending = pending

	if !hasBase {
		return st, nil
	}

	baseline, ok, err := a.diff.EffectiveBaseline(ctx, project.DiffID)
	if err != nil || !ok {
		return st, err
	}
	known, _ := a.db.ReadObservations(ctx, project.FolderID)
	current, err := patchdiff.ScanDirectory(ctx, project.Folder, known)
	if err != nil {
		return st, err
	}
	changes, deleted, objCount := patchdiff.ComputeDiff(baseline, current)
	st.objectCount = objCount
	st.fileCount = len(changes)
	st.deletedCount = len(deleted)
	return st, nil
}

// recordPatchImportBaseline updates diff.db after CF/CFE import or update.
func (a *application) recordPatchImportBaseline(project syncclient.Project) {
	if a.diff == nil || isEDTProject(project.Folder) || project.IsPlatformHelp() {
		return
	}
	if project.DiffID == "" {
		if updated, err := a.ensureProjectDiffID(project.Name); err == nil {
			project = updated
		}
	}
	if project.DiffID == "" {
		return
	}
	a.operations.Go(func() {
		info, err := patchdiff.ReadConfigInfo(project.Folder)
		if err != nil {
			return
		}
		files, err := a.db.ReadUnpackFiles(a.ctx, project.FolderID)
		if err != nil || len(files) == 0 {
			known, _ := a.db.ReadObservations(a.ctx, project.FolderID)
			files, err = patchdiff.ScanDirectory(a.ctx, project.Folder, known)
			if err != nil {
				a.errors.Error("Не удалось зафиксировать базовую точку патча", "project", project.Name, "error", err)
				return
			}
		}
		if _, err := a.diff.RecordBaseline(a.ctx, project.DiffID, info.UUID, info.Ext, patchdiff.KindImport, files); err != nil {
			a.errors.Error("Не удалось сохранить базовую точку в diff.db", "project", project.Name, "error", err)
			return
		}
		if a.ctx.Err() != nil {
			return
		}
		a.runOnUI(func() {
			a.refreshPatchState(project.Name)
		})
	})
}

func (a *application) updatePatchButton() {
	if a.patchButton == nil {
		return
	}
	setVis := func(v bool) {
		if a.patchButton.Visible() != v {
			a.patchButton.SetVisible(v)
		}
	}
	setText := func(t string) {
		if a.patchButton.Text() != t {
			_ = a.patchButton.SetText(t)
		}
	}
	setEnabled := func(e bool) {
		if a.patchButton.Enabled() != e {
			a.patchButton.SetEnabled(e)
		}
	}

	idx, _ := a.selected()
	if idx < 0 {
		setVis(false)
		return
	}
	project := a.config.Projects[idx]
	if project.Removal != nil || a.isRemoving(project.Name) || isEDTProject(project.Folder) || project.IsPlatformHelp() {
		setVis(false)
		return
	}

	st, exists := a.patchStates[project.Name]
	if !exists {
		setVis(false)
		a.refreshPatchState(project.Name)
		return
	}
	if !st.isMD {
		setVis(false)
		return
	}

	caps := a.detectLocalCapabilities()
	ready := a.available() && a.config.Import == nil
	setVis(true)

	switch {
	case st.pending != nil:
		setText("Патч готов ▾")
		setEnabled(ready)
		a.patchButton.SetToolTipText(fmt.Sprintf("Подготовлен патч %s (%d ф.). Нажмите, чтобы подтвердить применение в 1С, открыть файл или отменить.", filepath.Base(st.pending.PatchFile), st.pending.FileCount))
	case !st.hasBaseline:
		setText("Патч" + st.ext)
		setEnabled(ready && caps.UnpackAvailable)
		if !caps.UnpackAvailable {
			a.patchButton.SetToolTipText("Недоступно: рядом с программой не найден bslunpack.exe.")
		} else {
			a.patchButton.SetToolTipText("Для этой папки ещё не задана точка отсчёта. Нажмите, чтобы зафиксировать текущее состояние.")
		}
	case st.objectCount > 0:
		setText(fmt.Sprintf("Патч%s (%d)", st.ext, st.objectCount))
		setEnabled(ready && caps.UnpackAvailable)
		if !caps.UnpackAvailable {
			a.patchButton.SetToolTipText("Недоступно: рядом с программой не найден bslunpack.exe.")
		} else {
			a.patchButton.SetToolTipText(fmt.Sprintf("Изменено объектов: %d (файлов: %d). Подготовить патч %s для переноса в 1С.", st.objectCount, st.fileCount, st.ext))
		}
	default:
		setText("Патч" + st.ext)
		setEnabled(false)
		a.patchButton.SetToolTipText("Нет изменений с последнего импорта/патча. Для отмены ранее применённого патча используйте «Действия → История патчей…».")
	}
}

func (a *application) onPatchButtonClicked() {
	idx, _ := a.selected()
	if idx < 0 || !a.available() {
		return
	}
	project := a.config.Projects[idx]
	st := a.patchStates[project.Name]
	if st.pending != nil {
		a.showPatchReadyDropdown(project, st.pending)
		return
	}
	a.openPatchFlow(project)
}

func (a *application) showPatchReadyDropdown(project syncclient.Project, pending *patchdiff.SnapshotInfo) {
	caps := a.detectLocalCapabilities()
	ready := a.available() && a.config.Import == nil
	items := []menuCommand{
		{
			label:   "✓ Патч применён в 1С",
			hint:    "Подтвердить перенос патча в конфигурацию 1С и сдвинуть точку отсчёта для объектов патча.",
			enabled: ready,
			run:     func() { a.confirmPendingPatch(project, pending) },
		},
		{},
		{
			label:   "Показать файл патча в проводнике",
			hint:    "Открыть папку с подготовленным файлом патча и настройками объединения.",
			enabled: pending.PatchFile != "",
			run:     func() { a.revealFileInExplorer(pending.PatchFile) },
		},
		{
			label:   "Пересобрать патч…",
			hint:    "Заново выбрать объекты и пересобрать файл патча.",
			enabled: ready && caps.UnpackAvailable,
			run:     func() { a.openPatchFlow(project) },
		},
		{
			label:   "Как применить патч…",
			hint:    "Открыть инструкцию how-to-patch.html в браузере по умолчанию.",
			enabled: true,
			run:     func() { a.openHowToPatch(filepath.Ext(pending.PatchFile)) },
		},
		{},
		{
			label:   "× Отменить патч",
			hint:    "Снять статус ожидания без изменения точки отсчёта (файлы на диске не удаляются).",
			enabled: ready,
			run:     func() { a.cancelPendingPatch(project, pending) },
		},
	}
	var rect win.RECT
	win.GetWindowRect(a.patchButton.Handle(), &rect)
	a.popupMenu(items, rect.Left, rect.Bottom)
}

func (a *application) confirmPendingPatch(project syncclient.Project, pending *patchdiff.SnapshotInfo) {
	if a.diff == nil || pending == nil {
		return
	}
	if err := a.diff.ConfirmPatch(a.ctx, pending.ID); err != nil {
		a.showError(err)
		return
	}
	a.recordEvent(time.Now(), fmt.Sprintf("[%s] Патч %s подтверждён как применённый (файлов: %d)", project.Name, filepath.Base(pending.PatchFile), pending.FileCount))
	a.refreshPatchState(project.Name)
}

func (a *application) cancelPendingPatch(project syncclient.Project, pending *patchdiff.SnapshotInfo) {
	if a.diff == nil || pending == nil {
		return
	}
	if err := a.diff.CancelPatch(a.ctx, pending.ID); err != nil {
		a.showError(err)
		return
	}
	a.recordEvent(time.Now(), fmt.Sprintf("[%s] Ожидание патча %s отменено — точка отсчёта не изменилась", project.Name, filepath.Base(pending.PatchFile)))
	a.refreshPatchState(project.Name)
}

func (a *application) openPatchFlow(project syncclient.Project) {
	if a.diff == nil {
		return
	}
	if isEDTProject(project.Folder) || project.IsPlatformHelp() {
		walk.MsgBox(a.window, title, "Патчи поддерживаются только для XML-репозиториев CF/CFE. Для проектов EDT перенос выполняется через 1C:EDT.", walk.MsgBoxIconInformation)
		return
	}
	info, err := patchdiff.ReadConfigInfo(project.Folder)
	if err != nil {
		a.showError(err)
		return
	}
	if project.DiffID == "" {
		updated, err := a.ensureProjectDiffID(project.Name)
		if err != nil {
			a.showError(err)
			return
		}
		project = updated
	}

	hasBase, err := a.diff.HasBaseline(a.ctx, project.DiffID)
	if err != nil {
		a.showError(err)
		return
	}
	if !hasBase && project.FolderID != "" {
		if unpackFiles, err := a.db.ReadUnpackFiles(a.ctx, project.FolderID); err == nil && len(unpackFiles) > 0 {
			if _, err := a.diff.RecordBaseline(a.ctx, project.DiffID, info.UUID, info.Ext, patchdiff.KindImport, unpackFiles); err != nil {
				a.showError(err)
				return
			}
			hasBase = true
		}
	}
	if !hasBase {
		msg := fmt.Sprintf("Для репозитория «%s» ещё нет точки отсчёта (папка подключена без импорта CF/CFE).\r\n\r\nЗафиксировать текущее состояние файлов как точку отсчёта для будущих патчей?", project.Name)
		if walk.MsgBox(a.window, title, msg, walk.MsgBoxYesNo|walk.MsgBoxIconQuestion) != walk.DlgCmdYes {
			return
		}
		known, _ := a.db.ReadObservations(a.ctx, project.FolderID)
		files, err := patchdiff.ScanDirectory(a.ctx, project.Folder, known)
		if err != nil {
			a.showError(err)
			return
		}
		if _, err := a.diff.RecordBaseline(a.ctx, project.DiffID, info.UUID, info.Ext, patchdiff.KindManual, files); err != nil {
			a.showError(err)
			return
		}
		a.recordEvent(time.Now(), fmt.Sprintf("[%s] Зафиксирована базовая точка отсчёта для патчей (файлов: %d)", project.Name, len(files)))
		a.refreshPatchState(project.Name)
		return
	}

	baseline, ok, err := a.diff.EffectiveBaseline(a.ctx, project.DiffID)
	if err != nil || !ok {
		if err != nil {
			a.showError(err)
		}
		return
	}
	known, _ := a.db.ReadObservations(a.ctx, project.FolderID)
	current, err := patchdiff.ScanDirectory(a.ctx, project.Folder, known)
	if err != nil {
		a.showError(err)
		return
	}
	changes, deleted, objCount := patchdiff.ComputeDiff(baseline, current)
	applied, _ := a.diff.AppliedPatches(a.ctx, project.DiffID, 1)
	hasHistory := len(applied) > 0

	if len(changes) == 0 {
		msg := "Изменённых или новых файлов для включения в патч не обнаружено."
		if len(deleted) > 0 {
			msg += fmt.Sprintf("\r\n\r\nОбнаружены только удалённые файлы (%d) — удаления не включаются в патч и выполняются в Конфигураторе вручную.", len(deleted))
		}
		walk.MsgBox(a.window, title, msg, walk.MsgBoxIconInformation)
		a.refreshPatchState(project.Name)
		return
	}

	diffRes := patchdiff.DiffResult{
		HasBaseline: true,
		Changes:     changes,
		Deleted:     deleted,
		ObjectCount: objCount,
	}
	res, ok := a.runPatchSelectionDialog(project, info, diffRes, hasHistory)
	if !ok || res == nil {
		return
	}
	a.startPatchBuild(project, res)
}

func (a *application) startPatchBuild(project syncclient.Project, res *patchDialogResult) {
	tmpList, err := os.CreateTemp(a.dir, "patch-files-*.txt")
	if err != nil {
		a.showError(err)
		return
	}
	listPath := tmpList.Name()
	var sb strings.Builder
	patchHashes := make(map[string]string, len(res.selected))
	for _, f := range res.selected {
		sb.WriteString(f.Path)
		sb.WriteString("\n")
		patchHashes[f.Path] = f.SHA256
	}
	if _, err := tmpList.WriteString(sb.String()); err != nil {
		tmpList.Close()
		os.Remove(listPath)
		a.showError(err)
		return
	}
	if err := tmpList.Close(); err != nil {
		os.Remove(listPath)
		a.showError(err)
		return
	}

	now := time.Now()
	for _, line := range formatPatchFilesEvents(project.Name, res.selected) {
		a.recordEvent(now, line)
	}
	if res.partialFormModuleOnly && res.mergePath != "" {
		a.recordEvent(now, fmt.Sprintf("[%s] Для выборочного переноса только модуля формы обязательно загрузите %s в Конфигураторе", project.Name, filepath.Base(res.mergePath)))
	}

	a.startConversion(&conversion{
		kind:          "patch",
		project:       project.Name,
		folder:        project.Folder,
		container:     res.outputPath,
		mergeSettings: res.mergePath,
		listFile:      listPath,
		platform:      res.platform,
		patchHashes:   patchHashes,
		overwrite:     true,
		stage:         "Сборка патча…",
		started:       time.Now(),
	})
}

func (a *application) openHowToPatch(ext string) {
	guidePath := filepath.Join(filepath.Dir(a.exe), "how-to-patch.html")
	if _, err := os.Stat(guidePath); err != nil {
		fallback := filepath.Join(a.dir, "how-to-patch.html")
		if writeErr := os.WriteFile(fallback, howToPatchHTML, 0600); writeErr != nil {
			a.showError(fmt.Errorf("не удалось открыть инструкцию how-to-patch.html: %w", writeErr))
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

func formatPatchFilesEvents(projectName string, selected []patchdiff.FileChange) []string {
	if len(selected) == 0 {
		return nil
	}
	const maxListed = 10
	limit := min(len(selected), maxListed)
	lines := make([]string, 0, limit+2)
	lines = append(lines, fmt.Sprintf("[%s] Файлы патча (%d):", projectName, len(selected)))
	for i := 0; i < limit; i++ {
		lines = append(lines, "  "+selected[i].Path)
	}
	if rest := len(selected) - limit; rest > 0 {
		lines = append(lines, fmt.Sprintf("  …и ещё %d %s", rest, pluralRuFiles(rest)))
	}
	return lines
}

func pluralRuFiles(n int) string {
	mod100 := n % 100
	if mod100 >= 11 && mod100 <= 14 {
		return "файлов"
	}
	switch n % 10 {
	case 1:
		return "файл"
	case 2, 3, 4:
		return "файла"
	default:
		return "файлов"
	}
}

func (a *application) forgetPatchState(project syncclient.Project) {
	delete(a.patchStates, project.Name)
	if a.diff != nil && project.DiffID != "" {
		if err := a.diff.DeleteRepo(a.ctx, project.DiffID); err != nil {
			a.errors.Error("Не удалось удалить историю патчей репозитория из diff.db", "project", project.Name, "error", err)
		}
	}
}

func (a *application) revealFileInExplorer(filePath string) {
	if filePath == "" {
		return
	}
	if _, err := os.Stat(filePath); err == nil {
		_ = exec.Command("explorer.exe", "/select,"+filePath).Start()
		return
	}
	dir := filepath.Dir(filePath)
	a.openFolderInExplorer(dir)
}
