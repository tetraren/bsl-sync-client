package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lxn/walk"
)

type dropKind int

const (
	dropNone dropKind = iota
	dropUnsupported
	dropMultiple
	dropFolder
	dropContainer
	dropPlatformHelp
)

type dropTarget struct {
	kind dropKind
	path string
}

func classifyDroppedPaths(paths []string) (dropTarget, error) {
	cleaned := make([]string, 0, len(paths))
	for _, raw := range paths {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		cleaned = append(cleaned, filepath.Clean(trimmed))
	}
	if len(cleaned) == 0 {
		return dropTarget{kind: dropNone}, nil
	}
	if len(cleaned) > 1 {
		firstDir := filepath.Dir(cleaned[0])
		allSameDirHBK := true
		for _, p := range cleaned {
			info, err := os.Stat(p)
			if err != nil || info.IsDir() || !strings.EqualFold(filepath.Ext(p), ".hbk") || !strings.EqualFold(filepath.Dir(p), firstDir) {
				allSameDirHBK = false
				break
			}
		}
		if allSameDirHBK {
			return dropTarget{kind: dropPlatformHelp, path: cleaned[0]}, nil
		}
		return dropTarget{kind: dropMultiple}, nil
	}

	target := cleaned[0]
	info, err := os.Stat(target)
	if err != nil {
		return dropTarget{}, err
	}
	if info.IsDir() {
		return dropTarget{kind: dropFolder, path: target}, nil
	}
	switch strings.ToLower(filepath.Ext(target)) {
	case ".cf", ".cfe":
		return dropTarget{kind: dropContainer, path: target}, nil
	case ".hbk":
		return dropTarget{kind: dropPlatformHelp, path: target}, nil
	default:
		return dropTarget{kind: dropUnsupported, path: target}, nil
	}
}

func (a *application) onDropFiles(files []string) {
	if len(files) == 0 {
		return
	}
	copied := slices.Clone(files)
	// Defer past WM_DROPFILES so Windows Explorer does not wait while a modal dialog is open.
	a.runOnUI(func() {
		a.handleDroppedPaths(copied)
	})
}

func (a *application) handleDroppedPaths(paths []string) {
	if a.dropHandling || len(paths) == 0 {
		return
	}
	a.dropHandling = true
	defer func() { a.dropHandling = false }()

	a.show()
	if !a.available() {
		walk.MsgBox(a.window, title, "Сейчас выполняется другая операция. Повторите перетаскивание после её завершения.", walk.MsgBoxIconInformation)
		return
	}

	target, err := classifyDroppedPaths(paths)
	if err != nil {
		a.showError(err)
		return
	}

	switch target.kind {
	case dropNone:
		return
	case dropMultiple:
		walk.MsgBox(a.window, title, "Перетащите одну папку, один файл CF/CFE или файл справки платформы 1С (.hbk).", walk.MsgBoxIconInformation)
	case dropUnsupported:
		walk.MsgBox(a.window, title, "Неподдерживаемый файл. Перетащите папку репозитория, файл конфигурации/расширения (.cf, .cfe) или файл справки платформы 1С (.hbk).", walk.MsgBoxIconInformation)
	case dropFolder:
		if idx, found := a.findProjectByFolder(target.path); found {
			project := a.config.Projects[idx]
			a.selectProjectByName(project.Name)
			if project.Removal != nil || a.isRemoving(project.Name) {
				walk.MsgBox(a.window, title, fmt.Sprintf("Репозиторий «%s» сейчас находится в процессе удаления.", project.Name), walk.MsgBoxIconInformation)
				return
			}
			prompt := fmt.Sprintf("Папка уже добавлена как репозиторий «%s».\r\n\r\nПровести полную проверку файлов?", project.Name)
			if walk.MsgBox(a.window, title, prompt, walk.MsgBoxYesNo|walk.MsgBoxIconQuestion) == walk.DlgCmdYes {
				a.reindexProject(idx)
			}
			return
		}
		a.addFolder(target.path)
	case dropContainer:
		a.importContainerFile(target.path)
	case dropPlatformHelp:
		a.addPlatformHelpFile(target.path)
	}
}
