package main

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"bsl-sync-client/internal/syncclient"
	"github.com/lxn/walk"
	d "github.com/lxn/walk/declarative"
)

type projectModesChoice struct {
	localAvail  bool
	remoteAvail bool
	localLabel  string
	remoteLabel string
	defaultLoc  bool
	defaultRem  bool
}

func (a *application) currentModesChoice() projectModesChoice {
	caps := a.detectLocalCapabilities()
	localAvail := caps.Available
	remoteAvail := a.remoteAvailable()

	localLabel := "Локальный MCP (на месте — без копирования файлов)"
	if !localAvail {
		localLabel = "Локальный MCP — недоступен (нет: " + strings.Join(caps.Missing, ", ") + ")"
	}
	remoteLabel := "На сервере (BSL Hub)"
	if !remoteAvail {
		if syncclient.ValidateConnection(a.config) != nil {
			remoteLabel = "На сервере (BSL Hub) — недоступен (сервер не указан в Настройках)"
		} else {
			remoteLabel = "На сервере (BSL Hub) — недоступен (не выполнен вход OAuth)"
		}
	}
	return projectModesChoice{
		localAvail:  localAvail,
		remoteAvail: remoteAvail,
		localLabel:  localLabel,
		remoteLabel: remoteLabel,
		defaultLoc:  localAvail,
		defaultRem:  !localAvail && remoteAvail,
	}
}

type autoNameBinder struct {
	nameEdit      *walk.LineEdit
	manual        bool
	lastSuggested string
	updating      bool
}

func (b *autoNameBinder) attach(nameEdit *walk.LineEdit, initialFolder string) {
	b.nameEdit = nameEdit
	if initialFolder != "" {
		b.applyFolder(initialFolder)
	}
	nameEdit.TextChanged().Attach(func() {
		if b.updating {
			return
		}
		cur := strings.TrimSpace(nameEdit.Text())
		b.manual = cur != "" && cur != b.lastSuggested
	})
}

func (b *autoNameBinder) applyFolder(folder string) {
	if b.nameEdit == nil {
		return
	}
	suggested := syncclient.SuggestProjectName(folder)
	cur := strings.TrimSpace(b.nameEdit.Text())
	if !b.manual || cur == "" || cur == b.lastSuggested {
		b.updating = true
		_ = b.nameEdit.SetText(suggested)
		b.updating = false
		b.lastSuggested = suggested
		b.manual = false
	}
}

func leftCheckBox(cb d.CheckBox) d.Composite {
	cb.Alignment = d.AlignHNearVCenter
	return d.Composite{
		Layout:   d.HBox{MarginsZero: true},
		Children: []d.Widget{cb, d.HSpacer{}},
	}
}

func bindExclusiveCheckBoxes(first, second *walk.CheckBox) {
	if first == nil || second == nil {
		return
	}
	var updating bool
	first.CheckedChanged().Attach(func() {
		if updating || !first.Checked() {
			return
		}
		updating = true
		second.SetChecked(false)
		updating = false
	})
	second.CheckedChanged().Attach(func() {
		if updating || !second.Checked() {
			return
		}
		updating = true
		first.SetChecked(false)
		updating = false
	})
}

func (a *application) validateNewProject(name, folder string, enableLocal, enableRemote bool) (syncclient.Project, error) {
	name = strings.TrimSpace(name)
	folder = strings.TrimSpace(folder)
	if folder == "" {
		return syncclient.Project{}, errors.New("укажите путь к папке репозитория")
	}
	folder = filepath.Clean(folder)
	if a.folderUsed(folder, "") {
		return syncclient.Project{}, errors.New("эта папка уже добавлена")
	}
	if !enableLocal && !enableRemote {
		return syncclient.Project{}, errors.New("выберите режим работы: Локальный MCP или На сервере")
	}
	if enableLocal && enableRemote {
		return syncclient.Project{}, errors.New("выберите один режим работы: либо Локальный MCP, либо На сервере")
	}
	project := withProjectModes(syncclient.Project{
		Name:         name,
		Folder:       folder,
		Registration: rand.Text(),
	}, enableLocal, enableRemote)
	if err := syncclient.ValidateProject(project); err != nil {
		return syncclient.Project{}, err
	}
	for _, previous := range a.config.Projects {
		if strings.EqualFold(previous.Name, project.Name) {
			return syncclient.Project{}, errors.New("имя репозитория уже используется")
		}
	}
	return project, nil
}

func (a *application) registerProject(project syncclient.Project) error {
	next := a.config
	next.Projects = append(slices.Clone(next.Projects), project)
	if err := saveConfig(a.dir, next); err != nil {
		return err
	}
	a.config = next
	a.refreshPartialErrors(project.Name, project.Folder)
	a.recordEvent(time.Now(), fmt.Sprintf("Добавлен репозиторий [%s] (%s) — %s", project.Name, projectModeLabel(project), project.Folder))
	a.startProject(project)
	a.refreshLocalProjects()
	a.refreshList()
	a.selectProjectByName(project.Name)
	return nil
}

func (a *application) add() {
	a.addFolder("")
}

func (a *application) addFolder(initialFolder string) {
	if !a.available() {
		return
	}
	if a.config.Import != nil {
		a.showError(errors.New("Завершите или отмените прерванную распаковку CF/CFE перед добавлением нового репозитория."))
		return
	}
	if len(a.config.Projects) >= 32 {
		a.showError(errors.New("можно добавить до 32 репозиториев"))
		return
	}
	if strings.TrimSpace(initialFolder) != "" {
		initialFolder = filepath.Clean(strings.TrimSpace(initialFolder))
	} else {
		initialFolder = ""
	}
	modes := a.currentModesChoice()
	var dialog *walk.Dialog
	var folderEdit, nameEdit *walk.LineEdit
	var localCheck, remoteCheck *walk.CheckBox
	var accept, cancel *walk.PushButton
	binder := &autoNameBinder{}

	children := []d.Widget{
		d.Label{Text: "Папка исходников"},
		d.Composite{Layout: d.HBox{MarginsZero: true}, Children: []d.Widget{
			d.LineEdit{
				AssignTo:  &folderEdit,
				Text:      initialFolder,
				CueBanner: "Выберите или вставьте путь к папке проекта (XML или EDT)",
				OnTextChanged: func() {
					binder.applyFolder(folderEdit.Text())
				},
			},
			d.PushButton{Text: "Обзор…", OnClicked: func() {
				chosen, err := openDirectory(dialog.Handle())
				if err != nil {
					walk.MsgBox(dialog, title, err.Error(), walk.MsgBoxIconError)
					return
				}
				if chosen != "" {
					_ = folderEdit.SetText(filepath.Clean(chosen))
				}
			}},
		}},
		d.Label{Text: "Имя репозитория"},
		d.LineEdit{
			AssignTo:    &nameEdit,
			CueBanner:   "Заполняется автоматически из имени папки (a-z, 0-9, -, _)",
			ToolTipText: "До 63 строчных латинских букв, цифр, дефисов или подчёркиваний.",
		},
		d.GroupBox{Title: "Режим работы", Layout: d.VBox{Spacing: 6}, Children: []d.Widget{
			leftCheckBox(d.CheckBox{AssignTo: &localCheck, Text: modes.localLabel, Enabled: modes.localAvail, Checked: modes.defaultLoc}),
			leftCheckBox(d.CheckBox{AssignTo: &remoteCheck, Text: modes.remoteLabel, Enabled: modes.remoteAvail, Checked: modes.defaultRem}),
		}},
	}
	if !modes.localAvail && !modes.remoteAvail {
		children = append(children, d.Label{
			Text: "Сейчас недоступны оба режима: добавьте компоненты локального MCP рядом с программой или войдите на сервер в Настройках.",
		})
	}
	children = append(children, d.Composite{Layout: d.HBox{MarginsZero: true}, Children: []d.Widget{
		d.HSpacer{},
		d.PushButton{
			AssignTo: &accept,
			Text:     "Добавить",
			Enabled:  modes.localAvail || modes.remoteAvail,
			MinSize:  d.Size{Width: 96},
			OnClicked: func() {
				folder := filepath.Clean(strings.TrimSpace(folderEdit.Text()))
				if err := syncclient.CheckFolder(folder); err != nil {
					walk.MsgBox(dialog, title, err.Error(), walk.MsgBoxIconWarning)
					return
				}
				name := strings.TrimSpace(nameEdit.Text())
				if name == "" {
					name = syncclient.SuggestProjectName(folder)
				}
				project, err := a.validateNewProject(name, folder, localCheck.Checked(), remoteCheck.Checked())
				if err != nil {
					walk.MsgBox(dialog, title, err.Error(), walk.MsgBoxIconWarning)
					return
				}
				if err := a.registerProject(project); err != nil {
					a.errors.Error("Не удалось добавить репозиторий", "error", err)
					walk.MsgBox(dialog, title, err.Error(), walk.MsgBoxIconError)
					return
				}
				dialog.Accept()
			},
		},
		d.PushButton{AssignTo: &cancel, Text: "Отмена", MinSize: d.Size{Width: 96}, OnClicked: func() { dialog.Cancel() }},
	}})

	prompt := d.Dialog{
		AssignTo:      &dialog,
		Title:         "Добавить папку",
		Icon:          a.window.Icon(),
		MinSize:       d.Size{Width: 560},
		Layout:        d.VBox{Margins: d.Margins{Left: 16, Top: 14, Right: 16, Bottom: 14}, Spacing: 10},
		DefaultButton: &accept,
		CancelButton:  &cancel,
		Children:      children,
	}
	if err := prompt.Create(a.window); err != nil {
		a.showError(err)
		return
	}
	bindExclusiveCheckBoxes(localCheck, remoteCheck)
	binder.attach(nameEdit, initialFolder)
	dialog.Run()
}

func defaultPlatformHelpInitialDir() string {
	for _, base := range []string{
		filepath.Join(os.Getenv("ProgramFiles"), "1cv8"),
		filepath.Join(os.Getenv("ProgramFiles(x86)"), "1cv8"),
	} {
		if base == "1cv8" || base == "" {
			continue
		}
		entries, err := os.ReadDir(base)
		if err != nil {
			continue
		}
		var bestBin string
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			binDir := filepath.Join(base, entry.Name(), "bin")
			if _, err := os.Stat(filepath.Join(binDir, "shcntx_ru.hbk")); err == nil && binDir > bestBin {
				bestBin = binDir
			}
		}
		if bestBin != "" {
			return bestBin
		}
		return base
	}
	return ""
}

func pickPlatformHelpFile(owner walk.Form, initialDir string) (string, bool, error) {
	if initialDir == "" {
		initialDir = defaultPlatformHelpInitialDir()
	}
	dlg := walk.FileDialog{
		Title:          "Выберите файл справки платформы 1С (shcntx_ru.hbk)",
		Filter:         "Справка платформы 1С (shcntx_ru.hbk; *.hbk)|shcntx_ru.hbk;shcntx_*.hbk;shlang_*.hbk;shquery_*.hbk;*.hbk",
		InitialDirPath: initialDir,
	}
	ok, err := dlg.ShowOpen(owner)
	if err != nil || !ok {
		return "", false, err
	}
	return dlg.FilePath, true, nil
}

func (a *application) addPlatformHelp() {
	if !a.available() {
		return
	}
	if a.config.Import != nil {
		a.showError(errors.New("Завершите или отмените прерванную распаковку CF/CFE перед добавлением нового репозитория."))
		return
	}
	if len(a.config.Projects) >= 32 {
		a.showError(errors.New("можно добавить до 32 репозиториев"))
		return
	}
	selectedFile, ok, err := pickPlatformHelpFile(a.window, "")
	if err != nil {
		a.showError(err)
		return
	}
	if !ok || strings.TrimSpace(selectedFile) == "" {
		return
	}
	a.addPlatformHelpFile(selectedFile)
}

func (a *application) addPlatformHelpFile(selectedFile string) {
	if !a.available() {
		return
	}
	if a.config.Import != nil {
		a.showError(errors.New("Завершите или отмените прерванную распаковку CF/CFE перед добавлением нового репозитория."))
		return
	}
	if len(a.config.Projects) >= 32 {
		a.showError(errors.New("можно добавить до 32 репозиториев"))
		return
	}
	selectedFile = filepath.Clean(strings.TrimSpace(selectedFile))
	if selectedFile == "" {
		return
	}
	dir := filepath.Clean(filepath.Dir(selectedFile))
	foundFiles, err := syncclient.PlatformHelpFilesInDir(dir)
	if err != nil {
		walk.MsgBox(a.window, title, err.Error(), walk.MsgBoxIconWarning)
		return
	}

	modes := a.currentModesChoice()
	var dialog *walk.Dialog
	var folderEdit, nameEdit *walk.LineEdit
	var filesLabel *walk.Label
	var localCheck, remoteCheck *walk.CheckBox
	var accept, cancel *walk.PushButton

	formatFilesSummary := func(files []string) string {
		return fmt.Sprintf("Найдено файлов справки: %d (%s)", len(files), strings.Join(files, ", "))
	}

	suggestedName := syncclient.SuggestPlatformHelpName(dir)
	children := []d.Widget{
		d.Label{Text: "Папка справки платформы 1С (синхронизируются только файлы sh*.hbk)"},
		d.Composite{Layout: d.HBox{MarginsZero: true}, Children: []d.Widget{
			d.LineEdit{
				AssignTo: &folderEdit,
				Text:     dir,
				ReadOnly: true,
			},
			d.PushButton{Text: "Выбрать файл…", OnClicked: func() {
				chosen, picked, pickErr := pickPlatformHelpFile(dialog, folderEdit.Text())
				if pickErr != nil {
					walk.MsgBox(dialog, title, pickErr.Error(), walk.MsgBoxIconError)
					return
				}
				if !picked || strings.TrimSpace(chosen) == "" {
					return
				}
				nextDir := filepath.Clean(filepath.Dir(chosen))
				nextFiles, checkErr := syncclient.PlatformHelpFilesInDir(nextDir)
				if checkErr != nil {
					walk.MsgBox(dialog, title, checkErr.Error(), walk.MsgBoxIconWarning)
					return
				}
				prevSuggested := syncclient.SuggestPlatformHelpName(dir)
				dir = nextDir
				foundFiles = nextFiles
				_ = folderEdit.SetText(dir)
				_ = filesLabel.SetText(formatFilesSummary(foundFiles))
				if strings.TrimSpace(nameEdit.Text()) == "" || strings.TrimSpace(nameEdit.Text()) == prevSuggested {
					_ = nameEdit.SetText(syncclient.SuggestPlatformHelpName(dir))
				}
			}},
		}},
		d.Label{AssignTo: &filesLabel, Text: formatFilesSummary(foundFiles)},
		d.Label{Text: "Имя репозитория"},
		d.LineEdit{
			AssignTo:    &nameEdit,
			Text:        suggestedName,
			CueBanner:   "platform-help (a-z, 0-9, -, _)",
			ToolTipText: "До 63 строчных латинских букв, цифр, дефисов или подчёркиваний.",
		},
		d.GroupBox{Title: "Режим работы", Layout: d.VBox{Spacing: 6}, Children: []d.Widget{
			leftCheckBox(d.CheckBox{AssignTo: &localCheck, Text: modes.localLabel, Enabled: modes.localAvail, Checked: modes.defaultLoc}),
			leftCheckBox(d.CheckBox{AssignTo: &remoteCheck, Text: modes.remoteLabel, Enabled: modes.remoteAvail, Checked: modes.defaultRem}),
		}},
	}
	if !modes.localAvail && !modes.remoteAvail {
		children = append(children, d.Label{
			Text: "Сейчас недоступны оба режима: добавьте компоненты локального MCP рядом с программой или войдите на сервер в Настройках.",
		})
	}
	children = append(children, d.Composite{Layout: d.HBox{MarginsZero: true}, Children: []d.Widget{
		d.HSpacer{},
		d.PushButton{
			AssignTo: &accept,
			Text:     "Добавить",
			Enabled:  modes.localAvail || modes.remoteAvail,
			MinSize:  d.Size{Width: 96},
			OnClicked: func() {
				if _, checkErr := syncclient.PlatformHelpFilesInDir(dir); checkErr != nil {
					walk.MsgBox(dialog, title, checkErr.Error(), walk.MsgBoxIconWarning)
					return
				}
				name := strings.TrimSpace(nameEdit.Text())
				if name == "" {
					name = syncclient.SuggestPlatformHelpName(dir)
				}
				project, valErr := a.validateNewProject(name, dir, localCheck.Checked(), remoteCheck.Checked())
				if valErr != nil {
					walk.MsgBox(dialog, title, valErr.Error(), walk.MsgBoxIconWarning)
					return
				}
				project.Kind = syncclient.ProjectKindPlatformHelp
				if regErr := a.registerProject(project); regErr != nil {
					a.errors.Error("Не удалось добавить репозиторий справки 1С", "error", regErr)
					walk.MsgBox(dialog, title, regErr.Error(), walk.MsgBoxIconError)
					return
				}
				dialog.Accept()
			},
		},
		d.PushButton{AssignTo: &cancel, Text: "Отмена", MinSize: d.Size{Width: 96}, OnClicked: func() { dialog.Cancel() }},
	}})

	prompt := d.Dialog{
		AssignTo:      &dialog,
		Title:         "Добавить справку платформы 1С",
		Icon:          a.window.Icon(),
		MinSize:       d.Size{Width: 580},
		Layout:        d.VBox{Margins: d.Margins{Left: 16, Top: 14, Right: 16, Bottom: 14}, Spacing: 10},
		DefaultButton: &accept,
		CancelButton:  &cancel,
		Children:      children,
	}
	if err := prompt.Create(a.window); err != nil {
		a.showError(err)
		return
	}
	bindExclusiveCheckBoxes(localCheck, remoteCheck)
	dialog.Run()
}
