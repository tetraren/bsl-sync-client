package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"bsl-sync-client/internal/syncclient"
	"bsl-sync-client/projectindex"
	"github.com/lxn/walk"
	d "github.com/lxn/walk/declarative"
	"github.com/lxn/win"
	"golang.org/x/sys/windows"
)

type unpackStats struct {
	Created       int      `json:"created"`
	Changed       int      `json:"changed"`
	Removed       int      `json:"removed"`
	Skipped       int      `json:"skipped"`
	Cached        int      `json:"cached"`
	Kept          int      `json:"kept_local"`
	SkippedErrors int      `json:"skipped_errors,omitempty"`
	ErrorDetails  []string `json:"error_details,omitempty"`
}

type conversion struct {
	kind, project, folder, container, stage string
	cache, overwrite, ignoreErrors          bool
	enableLocal, enableRemote               bool
	edtCLI, edtBase, edtTemp                string
	mergeSettings, listFile, platform       string
	patchHashes                             map[string]string
	started                                 time.Time
	stats                                   *unpackStats
}

func (a *application) importFile() {
	if !a.available() {
		return
	}
	if len(a.config.Projects) >= 32 {
		a.showError(errors.New("можно добавить до 32 репозиториев"))
		return
	}
	picker := walk.FileDialog{Title: "Добавить CF/CFE", Filter: "Конфигурации и расширения 1С (*.cf, *.cfe)|*.cf;*.cfe"}
	if marker := a.config.Import; marker != nil {
		picker.FilePath = marker.Source
	}
	ok, err := picker.ShowOpen(a.window)
	if err != nil {
		a.showError(err)
		return
	}
	if !ok {
		return
	}
	a.importContainerFile(picker.FilePath)
}

func (a *application) importContainerFile(src string) {
	if !a.available() {
		return
	}
	if len(a.config.Projects) >= 32 {
		a.showError(errors.New("можно добавить до 32 репозиториев"))
		return
	}
	if !a.detectLocalCapabilities().UnpackAvailable {
		a.showError(errors.New("Недоступно: рядом с программой не найден bslunpack.exe."))
		return
	}
	src = filepath.Clean(strings.TrimSpace(src))
	ext := filepath.Ext(src)
	if !strings.EqualFold(ext, ".cf") && !strings.EqualFold(ext, ".cfe") {
		a.showError(errors.New("Выберите файл CF или CFE."))
		return
	}
	defaultXMLFolder := strings.TrimSuffix(src, ext)
	defaultEDTFolder := defaultXMLFolder + "-edt"
	folder := defaultXMLFolder
	marker := a.config.Import
	if marker != nil {
		if !strings.EqualFold(marker.Source, src) {
			a.showError(errors.New("Повторите распаковку исходного файла или нажмите «Продолжить» для проверки состояния."))
			return
		}
		folder = marker.Folder
	}

	var dlg *walk.Dialog
	var edtSection *walk.Composite
	var path, nameEdit, edtCLI, edtBase, edtTemp *walk.LineEdit
	var ignoreErrorsCheck *walk.CheckBox
	var accept, cancel *walk.PushButton
	var chosenOp *conversion
	asEDT := false
	modes := a.currentModesChoice()
	binder := &autoNameBinder{}

	edtSub := "Импорт через 1cedtcli"
	if marker != nil {
		edtSub = "Недоступно при восстановлении"
	}

	var modeTiles *choiceTileGroup
	updateAcceptButton := func() {
		if accept == nil {
			return
		}
		diskOnly := modeTiles != nil && modeTiles.Selected() == "disk"
		if asEDT {
			_ = accept.SetText("Импортировать EDT")
			if diskOnly {
				accept.SetToolTipText("Создать проект EDT в указанной папке без подключения к списку репозиториев.")
			} else {
				accept.SetToolTipText("Создать проект EDT в указанной папке и сразу подключить репозиторий.")
			}
		} else {
			_ = accept.SetText("Распаковать XML")
			if diskOnly {
				accept.SetToolTipText("Распаковать CF/CFE в указанную папку без подключения к списку репозиториев.")
			} else {
				accept.SetToolTipText("Распаковать CF/CFE в указанную папку и сразу подключить репозиторий.")
			}
		}
	}

	setMode := func(nextEDT bool) {
		if marker != nil {
			nextEDT = false
		}
		if asEDT == nextEDT {
			return
		}
		asEDT = nextEDT
		if marker == nil && path != nil {
			cur := filepath.Clean(strings.TrimSpace(path.Text()))
			if asEDT && strings.EqualFold(cur, defaultXMLFolder) {
				_ = path.SetText(defaultEDTFolder)
			} else if !asEDT && strings.EqualFold(cur, defaultEDTFolder) {
				_ = path.SetText(defaultXMLFolder)
			}
		}
		if dlg == nil || edtSection == nil {
			return
		}
		dlg.SetSuspended(true)
		edtSection.SetVisible(asEDT)
		updateAcceptButton()
		dlg.SetSuspended(false)
		bounds := dlg.BoundsPixels()
		_ = dlg.SetBoundsPixels(walk.Rectangle{X: bounds.X, Y: bounds.Y, Width: bounds.Width, Height: 1})
	}

	formatTiles := newChoiceTileGroup([]choiceTileOption{
		{
			ID:       "xml",
			Title:    "Файлы XML",
			Subtitle: "Распаковка через bslunpack",
			Tooltip:  "Распаковать CF/CFE в каталог XML-исходников через bslunpack.",
			Icon:     tileIconXML,
			Enabled:  true,
		},
		{
			ID:       "edt",
			Title:    "Проект 1C:EDT",
			Subtitle: edtSub,
			Tooltip:  "Распаковать CF/CFE, преобразовать в проект 1C:EDT через 1cedtcli и сразу подключить.",
			Icon:     tileIconEDT,
			Enabled:  marker == nil,
		},
	}, "xml", func(id string) {
		setMode(id == "edt")
	})
	defer formatTiles.Dispose()

	modeTiles = newChoiceTileGroup(modeTileOptions(modes, true), defaultModeTileID(modes, true), func(id string) {
		if nameEdit != nil {
			nameEdit.SetEnabled(id != "disk")
		}
		updateAcceptButton()
	})
	defer modeTiles.Dispose()

	owner := func() walk.Form { return dlg }
	edtChildren := []d.Widget{
		d.Label{Text: "Путь к 1cedtcli.exe"},
		edtCLIField(owner, &edtCLI, findEDTCLI(a.config.EDTCLI)),
	}
	if strings.EqualFold(ext, ".cfe") {
		edtChildren = append(edtChildren,
			d.Label{Text: "Папка базового проекта EDT"},
			edtDirectoryField(owner, &edtBase, "", "Папка существующего EDT-проекта конфигурации, для которой создано расширение.", ""),
		)
	}
	edtChildren = append(edtChildren,
		d.Label{Text: "Расположение временных файлов", ToolTipText: edtTempHint},
		edtDirectoryField(owner, &edtTemp, a.config.EDTTempDir, edtTempHint, "%TEMP% (по умолчанию)"),
	)

	sectionFont := d.Font{Family: "Segoe UI", PointSize: 9, Bold: true}
	children := []d.Widget{
		d.Composite{Layout: d.VBox{MarginsZero: true, Spacing: 2}, Children: []d.Widget{
			d.Label{
				Text:        "Исходный файл: " + filepath.Base(src),
				Font:        sectionFont,
				NoPrefix:    true,
				ToolTipText: src,
			},
			d.Label{
				Text:         src,
				TextColor:    walk.RGB(96, 103, 114),
				EllipsisMode: d.EllipsisPath,
				NoPrefix:     true,
				ToolTipText:  src,
			},
		}},
		d.Label{Text: "Формат распаковки", Font: sectionFont},
		formatTiles.widgetDecl(),
		d.Label{Text: "Папка нового репозитория"},
		d.Composite{Layout: d.HBox{MarginsZero: true}, Children: []d.Widget{
			d.LineEdit{
				AssignTo: &path,
				Text:     folder,
				ReadOnly: marker != nil,
				OnTextChanged: func() {
					binder.applyFolder(path.Text())
				},
			},
			d.PushButton{Text: "Обзор…", Enabled: marker == nil, ToolTipText: "Выбрать родительский каталог. Имя новой папки можно изменить в поле слева.", OnClicked: func() {
				parent, err := openDirectory(dlg.Handle())
				if err != nil {
					walk.MsgBox(dlg, title, err.Error(), walk.MsgBoxIconError)
				} else if parent != "" {
					_ = path.SetText(filepath.Join(parent, filepath.Base(path.Text())))
				}
			}},
		}},
		d.Label{Text: "Имя репозитория"},
		d.LineEdit{
			AssignTo:    &nameEdit,
			Enabled:     modeTiles.Selected() != "disk",
			CueBanner:   "Заполняется автоматически из имени папки (a-z, 0-9, -, _)",
			ToolTipText: "До 63 строчных латинских букв, цифр, дефисов или подчёркиваний.",
		},
		d.Composite{
			AssignTo: &edtSection,
			Visible:  false,
			Layout:   d.VBox{MarginsZero: true, Spacing: 8},
			Children: edtChildren,
		},
		d.Label{Text: "Подключить после распаковки", Font: sectionFont},
		modeTiles.widgetDecl(),
		leftCheckBox(d.CheckBox{
			AssignTo:    &ignoreErrorsCheck,
			Text:        "Игнорировать ошибки",
			ToolTipText: "Пропускать повреждённые записи в CF/CFE (например, защищённые макеты). Часть метаданных может отсутствовать.",
		}),
	}
	form := d.Dialog{
		AssignTo:      &dlg,
		Title:         "Добавить CF/CFE",
		Icon:          a.window.Icon(),
		MinSize:       d.Size{Width: 620},
		Layout:        d.VBox{Margins: d.Margins{Left: 16, Top: 14, Right: 16, Bottom: 14}, Spacing: 10},
		DefaultButton: &accept,
		CancelButton:  &cancel,
		Children: append(children,
			d.Composite{Layout: d.HBox{MarginsZero: true}, Children: []d.Widget{
				d.HSpacer{},
				d.PushButton{
					AssignTo:    &accept,
					Text:        "Распаковать XML",
					ToolTipText: "Распаковать CF/CFE в указанную папку и сразу подключить репозиторий.",
					MinSize:     d.Size{Width: 132},
					OnClicked: func() {
						selectedMode := modeTiles.Selected()
						op := &conversion{
							kind:         "unpack",
							container:    src,
							stage:        "Подготовка к распаковке…",
							cache:        !a.config.DisableUnpackCache,
							started:      time.Now(),
							folder:       filepath.Clean(strings.TrimSpace(path.Text())),
							ignoreErrors: ignoreErrorsCheck.Checked(),
							enableLocal:  selectedMode == "local",
							enableRemote: selectedMode == "remote",
						}
						if asEDT {
							op.kind = "edt"
						}
						if op.enableLocal || op.enableRemote {
							chosenName := strings.TrimSpace(nameEdit.Text())
							if chosenName == "" {
								chosenName = syncclient.SuggestProjectName(op.folder)
							}
							if _, err := a.validateNewProject(chosenName, op.folder, op.enableLocal, op.enableRemote); err != nil {
								walk.MsgBox(dlg, title, err.Error(), walk.MsgBoxIconWarning)
								return
							}
							op.project = chosenName
						}
						var err error
						if asEDT {
							err = a.prepareEDTImport(op, edtCLI, edtBase, edtTemp.Text())
						} else {
							err = a.prepareImport(op)
						}
						if err != nil {
							walk.MsgBox(dlg, title, err.Error(), walk.MsgBoxIconError)
							return
						}
						chosenOp = op
						dlg.Accept()
					},
				},
				d.PushButton{AssignTo: &cancel, Text: "Отмена", ToolTipText: "Закрыть окно без запуска импорта.", MinSize: d.Size{Width: 96}, OnClicked: func() { dlg.Cancel() }},
			}},
		),
	}
	if err := form.Create(a.window); err != nil {
		a.showError(err)
		return
	}
	updateAcceptButton()
	binder.attach(nameEdit, folder)
	dlg.Starting().Attach(func() {
		_ = accept.SetFocus()
	})
	if dlg.Run() == walk.DlgCmdOK && chosenOp != nil {
		a.startConversion(chosenOp)
	}
}

func containsPath(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}

func resolvedWindowsPath(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	buffer := make([]uint16, 512)
	for {
		n, err := windows.GetFinalPathNameByHandle(windows.Handle(file.Fd()), &buffer[0], uint32(len(buffer)), 0)
		if err != nil {
			return "", fmt.Errorf("проверить фактический путь %s: %w", path, err)
		}
		if n >= uint32(len(buffer)) {
			buffer = make([]uint16, n+1)
			continue
		}
		resolved := windows.UTF16ToString(buffer[:n])
		if tail, ok := strings.CutPrefix(resolved, `\\?\UNC\`); ok {
			return `\\` + tail, nil
		}
		return strings.TrimPrefix(resolved, `\\?\`), nil
	}
}

func (a *application) resolveImportTarget(folder, container string) (string, error) {
	if !filepath.IsAbs(folder) || filepath.Dir(folder) == folder {
		return "", errors.New("Укажите полный путь к папке нового репозитория.")
	}
	parent, err := resolvedWindowsPath(filepath.Dir(folder))
	if err != nil {
		return "", err
	}
	target := filepath.Join(parent, filepath.Base(folder))
	for _, project := range a.config.Projects {
		existing := project.Folder
		if real, e := resolvedWindowsPath(existing); e == nil {
			existing = real
		}
		if containsPath(existing, target) || containsPath(target, existing) {
			return "", errors.New("Новая папка пересекается с репозиторием из списка синхронизации. Выберите другую папку.")
		}
	}
	source, err := resolvedWindowsPath(container)
	if err != nil {
		return "", err
	}
	if containsPath(folder, container) || containsPath(target, source) {
		return "", errors.New("Исходный CF/CFE должен находиться за пределами папки назначения.")
	}
	return target, nil
}

func (a *application) prepareImport(op *conversion) error {
	target, err := a.resolveImportTarget(op.folder, op.container)
	if err != nil {
		return err
	}
	op.folder = target
	if marker := a.config.Import; marker != nil {
		if !strings.EqualFold(marker.Folder, op.folder) {
			return errors.New("Для восстановления нужна исходная папка распаковки.")
		}
	}
	if err := os.Mkdir(op.folder, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(op.folder)
	if err != nil {
		return err
	}
	if !info.IsDir() || projectindex.IsLink(info) {
		return errors.New("Укажите обычную папку без ссылки.")
	}
	root, err := os.OpenRoot(op.folder)
	if err != nil {
		return err
	}
	defer root.Close()
	id, err := projectindex.FolderID(root)
	if err != nil {
		return err
	}
	if marker := a.config.Import; marker != nil {
		if id != marker.FolderID {
			return errors.New("Папка прерванной распаковки была заменена.")
		}
	} else {
		dir, err := root.Open(".")
		if err != nil {
			return err
		}
		defer dir.Close()
		_, err = dir.Readdirnames(1)
		if err == nil {
			return errors.New("Папка уже содержит файлы. Выберите пустую папку или новое имя.")
		}
		if !errors.Is(err, io.EOF) {
			return err
		}
	}
	next := a.config
	next.Import = &syncclient.ImportLocation{Source: op.container, Folder: op.folder, FolderID: id}
	if err := saveConfig(a.dir, next); err != nil {
		return err
	}
	a.config = next
	return nil
}

func containerExtension(folder string) (string, error) {
	f, err := os.Open(filepath.Join(folder, "Configuration.xml"))
	if err != nil {
		return "", err
	}
	defer f.Close()
	var md struct {
		Config struct {
			UUID    string  `xml:"uuid,attr"`
			Purpose *string `xml:"Properties>ConfigurationExtensionPurpose"`
		} `xml:"Configuration"`
	}
	if err := xml.NewDecoder(f).Decode(&md); err != nil {
		return "", err
	}
	if md.Config.UUID == "" {
		return "", errors.New("В Configuration.xml отсутствует идентификатор конфигурации.")
	}
	if md.Config.Purpose != nil {
		return ".cfe", nil
	}
	return ".cf", nil
}

func saveContainer(owner win.HWND, folder, ext string) (string, error) {
	utf := func(s string) *uint16 { p, _ := windows.UTF16PtrFromString(s); return p }
	buf := make([]uint16, 32768)
	name, _ := windows.UTF16FromString(filepath.Base(folder) + ext)
	copy(buf, name)
	filter, _ := windows.UTF16FromString("Файл 1С (*" + ext + ")")
	pattern, _ := windows.UTF16FromString("*" + ext)
	filter = append(append(filter, pattern...), 0)
	ofn := win.OPENFILENAME{HwndOwner: owner, LpstrFile: &buf[0], NMaxFile: uint32(len(buf)), LpstrDefExt: utf(ext[1:]), LpstrFilter: &filter[0], NFilterIndex: 1, LpstrTitle: utf("Собрать в CF/CFE"), LpstrInitialDir: utf(filepath.Dir(folder)), Flags: win.OFN_EXPLORER | win.OFN_NOCHANGEDIR | win.OFN_PATHMUSTEXIST}
	ofn.LStructSize = uint32(unsafe.Sizeof(ofn))
	if !win.GetSaveFileName(&ofn) {
		if code := win.CommDlgExtendedError(); code != 0 {
			return "", fmt.Errorf("Диалог сохранения: 0x%x", code)
		}
		return "", nil
	}
	return windows.UTF16ToString(buf), nil
}

func validateUpdateSource(folder, src string) error {
	ext := filepath.Ext(src)
	if !strings.EqualFold(ext, ".cf") && !strings.EqualFold(ext, ".cfe") {
		return errors.New("Выберите файл CF или CFE.")
	}
	if expectedExt, err := containerExtension(folder); err == nil && !strings.EqualFold(ext, expectedExt) {
		return fmt.Errorf("Тип выбранного файла не соответствует репозиторию (ожидается %s).", expectedExt)
	}
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || projectindex.IsLink(info) {
		return errors.New("Выберите обычный файл.")
	}
	if containsPath(folder, src) {
		return errors.New("Исходный CF/CFE должен находиться за пределами папки репозитория.")
	}
	if realFolder, err := resolvedWindowsPath(folder); err == nil {
		if realSrc, err := resolvedWindowsPath(src); err == nil && containsPath(realFolder, realSrc) {
			return errors.New("Исходный CF/CFE должен находиться за пределами папки репозитория.")
		}
	}
	return nil
}

func (a *application) updateFromContainer() {
	i, _ := a.selected()
	if !a.available() || i < 0 {
		return
	}
	p := a.config.Projects[i]
	if p.Removal != nil || a.isRemoving(p.Name) {
		return
	}
	if isEDTProject(p.Folder) {
		a.showError(errors.New("Обновление из CF/CFE недоступно для проекта 1C:EDT."))
		return
	}
	picker := walk.FileDialog{
		Title:          "Обновить из CF/CFE",
		Filter:         "Конфигурации и расширения 1С (*.cf, *.cfe)|*.cf;*.cfe",
		InitialDirPath: filepath.Dir(p.Folder),
	}
	ok, err := picker.ShowOpen(a.window)
	if err != nil {
		a.showError(err)
		return
	}
	if !ok {
		return
	}
	src := picker.FilePath
	if err := validateUpdateSource(p.Folder, src); err != nil {
		a.showError(err)
		return
	}
	ignoreErrors := false
	if partialErrors := a.projectPartialErrors(p.Folder); partialErrors > 0 {
		a.setPartialErrors(p.Name, partialErrors)
		prompt := fmt.Sprintf(
			"Репозиторий «%s» ранее был распакован не полностью (пропущено ошибок: %d).\r\n\r\nИгнорировать повреждённые записи при обновлении сразу?\r\n\r\nДа — пропустить повреждённые записи\r\nНет — выполнить строгую проверку без пропуска ошибок",
			p.Name, partialErrors,
		)
		switch walk.MsgBox(a.window, "Обновление из CF/CFE", prompt, walk.MsgBoxYesNoCancel|walk.MsgBoxIconQuestion) {
		case walk.DlgCmdYes:
			ignoreErrors = true
		case walk.DlgCmdNo:
			ignoreErrors = false
		default:
			return
		}
	}
	a.startConversion(&conversion{
		kind:         "update",
		project:      p.Name,
		folder:       p.Folder,
		container:    src,
		cache:        !a.config.DisableUnpackCache,
		ignoreErrors: ignoreErrors,
		stage:        "Подготовка к обновлению…",
		started:      time.Now(),
	})
}

func formatUpdateResult(project string, elapsed time.Duration, stats *unpackStats) string {
	dur := syncclient.FormatDuration(elapsed)
	if stats == nil {
		return fmt.Sprintf("Обновлено [%s] из CF/CFE за %s", project, dur)
	}
	if stats.Created == 0 && stats.Changed == 0 && stats.Removed == 0 {
		msg := fmt.Sprintf("Обновление [%s] из CF/CFE за %s: изменений нет (пропущено %d, из кэша %d", project, dur, stats.Skipped, stats.Cached)
		if stats.Kept > 0 {
			msg += fmt.Sprintf(", сохранено локальных %d", stats.Kept)
		}
		if stats.SkippedErrors > 0 {
			msg += fmt.Sprintf(", пропущено ошибок %d — часть метаданных может отсутствовать", stats.SkippedErrors)
		}
		return msg + ")"
	}
	msg := fmt.Sprintf("Обновлено [%s] из CF/CFE за %s: новых %d, изменено %d, удалено %d, пропущено %d (из кэша %d)",
		project, dur, stats.Created, stats.Changed, stats.Removed, stats.Skipped, stats.Cached)
	if stats.Kept > 0 {
		msg += fmt.Sprintf(", сохранено локальных %d", stats.Kept)
	}
	if stats.SkippedErrors > 0 {
		msg += fmt.Sprintf(", пропущено ошибок %d (часть метаданных может отсутствовать)", stats.SkippedErrors)
	}
	return msg
}

func (a *application) projectPartialErrors(folder string) int {
	root, err := os.OpenRoot(folder)
	if err != nil {
		return 0
	}
	id, err := projectindex.FolderID(root)
	root.Close()
	if err != nil {
		return 0
	}
	db, err := projectindex.Open(filepath.Join(a.dir, "sync.db"))
	if err != nil {
		return 0
	}
	defer db.Close()
	var n int
	_ = db.QueryRow("SELECT partial_errors FROM unpack_project WHERE root_id=?", id).Scan(&n)
	return n
}

func (a *application) setPartialErrors(name string, count int) {
	if a.partialErrors == nil {
		a.partialErrors = make(map[string]int)
	}
	if count > 0 {
		a.partialErrors[name] = count
	} else {
		delete(a.partialErrors, name)
	}
}

func (a *application) refreshPartialErrors(name, folder string) {
	a.setPartialErrors(name, a.projectPartialErrors(folder))
}

func (a *application) loadPartialErrors() {
	a.partialErrors = make(map[string]int, len(a.config.Projects))
	if len(a.config.Projects) == 0 {
		return
	}
	db, err := projectindex.Open(filepath.Join(a.dir, "sync.db"))
	if err != nil {
		return
	}
	defer db.Close()
	for _, project := range a.config.Projects {
		root, err := os.OpenRoot(project.Folder)
		if err != nil {
			continue
		}
		id, err := projectindex.FolderID(root)
		root.Close()
		if err != nil {
			continue
		}
		var n int
		if db.QueryRow("SELECT partial_errors FROM unpack_project WHERE root_id=?", id).Scan(&n) == nil && n > 0 {
			a.partialErrors[project.Name] = n
		}
	}
}

func formatRepoLocation(folder string, partialErrors int, folderMissing bool) string {
	value := folder
	if partialErrors > 0 {
		value += fmt.Sprintf("  ·  неполная распаковка (пропущено ошибок: %d)", partialErrors)
	}
	if folderMissing {
		value += "  ·  " + syncclient.ErrFolderNotFound.Error()
	}
	return value
}

var topLevelMetadataFoldersRU = map[string]string{
	"Catalogs":                    "Справочники",
	"Documents":                   "Документы",
	"DataProcessors":              "Обработки",
	"Reports":                     "Отчёты",
	"CommonModules":               "ОбщиеМодули",
	"CommonForms":                 "ОбщиеФормы",
	"CommonTemplates":             "ОбщиеМакеты",
	"CommonPictures":              "ОбщиеКартинки",
	"CommonCommands":              "ОбщиеКоманды",
	"CommonAttributes":            "ОбщиеРеквизиты",
	"Constants":                   "Константы",
	"Enums":                       "Перечисления",
	"InformationRegisters":        "РегистрыСведений",
	"AccumulationRegisters":       "РегистрыНакопления",
	"AccountingRegisters":         "РегистрыБухгалтерии",
	"CalculationRegisters":        "РегистрыРасчета",
	"ChartsOfCharacteristicTypes": "ПланыВидовХарактеристик",
	"ChartsOfAccounts":            "ПланыСчетов",
	"ChartsOfCalculationTypes":    "ПланыВидовРасчета",
	"BusinessProcesses":           "БизнесПроцессы",
	"Tasks":                       "Задачи",
	"ExchangePlans":               "ПланыОбмена",
	"DocumentJournals":            "ЖурналыДокументов",
	"DocumentNumerators":          "НумераторыДокументов",
	"Sequences":                   "Последовательности",
	"Subsystems":                  "Подсистемы",
	"Roles":                       "Роли",
	"SessionParameters":           "ПараметрыСеанса",
	"FunctionalOptions":           "ФункциональныеОпции",
	"FunctionalOptionsParameters": "ПараметрыФункциональныхОпций",
	"DefinedTypes":                "ОпределяемыеТипы",
	"EventSubscriptions":          "ПодпискиНаСобытия",
	"ScheduledJobs":               "РегламентныеЗадания",
	"SettingsStorages":            "ХранилищаНастроек",
	"FilterCriteria":              "КритерииОтбора",
	"CommandGroups":               "ГруппыКоманд",
	"WebServices":                 "WebСервисы",
	"HTTPServices":                "HTTPСервисы",
	"WSReferences":                "WSСсылки",
	"XDTOPackages":                "ПакетыXDTO",
	"ExternalDataSources":         "ВнешниеИсточникиДанных",
	"Styles":                      "Стили",
	"StyleItems":                  "ЭлементыСтиля",
	"Languages":                   "Языки",
	"Interfaces":                  "Интерфейсы",
	"IntegrationServices":         "СервисыИнтеграции",
	"Bots":                        "Боты",
}

var childMetadataFoldersRU = map[string]string{
	"Forms":           "Формы",
	"Templates":       "Макеты",
	"Commands":        "Команды",
	"Tables":          "Таблицы",
	"Cubes":           "Кубы",
	"DimensionTables": "ТаблицыИзмерений",
	"Recalculations":  "Перерасчеты",
	"Subsystems":      "Подсистемы",
	"Functions":       "Функции",
}

func translateMetadataPathToRussian(rawPath string) string {
	normalized := strings.ReplaceAll(strings.TrimSpace(rawPath), "/", `\`)
	normalized = strings.TrimPrefix(normalized, `.\`)
	normalized = strings.TrimPrefix(normalized, `\`)
	if normalized == "" {
		return ""
	}
	parts := strings.Split(normalized, `\`)
	for i, seg := range parts {
		if i == 0 {
			if ru, ok := topLevelMetadataFoldersRU[seg]; ok {
				parts[0] = ru
				continue
			}
			// Not a top-level metadata collection folder; leave path segments untouched.
			break
		}
		if strings.EqualFold(seg, "Ext") {
			break
		}
		if i%2 == 0 {
			if ru, ok := childMetadataFoldersRU[seg]; ok {
				parts[i] = ru
			}
		}
	}
	return strings.Join(parts, `\`)
}

type corruptEntryDetail struct {
	prefix string
	path   string
	reason string
}

var corruptEntryPathPrefixes = []string{
	"failed to inflate source asset ",
	"failed to inflate parent configuration ",
	"failed to export ",
	"failed to decode ",
}

func looksLikeMetadataRelPath(candidate string) bool {
	if candidate == "" || strings.ContainsAny(candidate, " \t\r\n") {
		return false
	}
	norm := strings.ReplaceAll(candidate, "/", `\`)
	norm = strings.TrimPrefix(norm, `.\`)
	norm = strings.TrimPrefix(norm, `\`)
	if !strings.Contains(norm, `\`) {
		return false
	}
	first, _, _ := strings.Cut(norm, `\`)
	if _, ok := topLevelMetadataFoldersRU[first]; ok {
		return true
	}
	return strings.EqualFold(first, "Ext")
}

func extractCorruptEntry(item string) (corruptEntryDetail, bool) {
	item = strings.TrimSpace(item)
	if item == "" {
		return corruptEntryDetail{}, false
	}
	for _, pref := range corruptEntryPathPrefixes {
		if strings.HasPrefix(item, pref) {
			rest := strings.TrimSpace(item[len(pref):])
			pathPart, reasonPart, hasColon := strings.Cut(rest, ": ")
			if hasColon {
				pathPart = strings.Trim(pathPart, "`\"'")
				if pathPart != "" {
					return corruptEntryDetail{
						prefix: strings.TrimSpace(pref),
						path:   translateMetadataPathToRussian(pathPart),
						reason: strings.TrimSpace(reasonPart),
					}, true
				}
			}
		}
	}
	if left, right, hasColon := strings.Cut(item, ": "); hasColon {
		left = strings.TrimSpace(left)
		// Direct "<path>: <reason>" or "<prefix> <path>: <reason>"
		if looksLikeMetadataRelPath(strings.Trim(left, "`\"'")) {
			return corruptEntryDetail{
				path:   translateMetadataPathToRussian(strings.Trim(left, "`\"'")),
				reason: strings.TrimSpace(right),
			}, true
		}
		if idx := strings.LastIndexByte(left, ' '); idx > 0 {
			cand := strings.Trim(left[idx+1:], "`\"'")
			if looksLikeMetadataRelPath(cand) {
				return corruptEntryDetail{
					prefix: strings.TrimSpace(left[:idx]),
					path:   translateMetadataPathToRussian(cand),
					reason: strings.TrimSpace(right),
				}, true
			}
		}
	}
	return corruptEntryDetail{}, false
}

func truncateRunes(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "…"
}

func formatCorruptEntriesPrompt(stderr string) string {
	raw := strings.TrimSpace(stderr)
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")

	var entries []corruptEntryDetail
	var summaryParts []string
	var hintLines []string
	seenSummary := make(map[string]struct{})
	addSummary := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		if _, dup := seenSummary[s]; dup {
			return
		}
		seenSummary[s] = struct{}{}
		summaryParts = append(summaryParts, s)
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.Contains(trimmed, "--ignore-errors") {
			hintLines = append(hintLines, trimmed)
			continue
		}
		for _, part := range strings.Split(trimmed, "; ") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			if entry, ok := extractCorruptEntry(part); ok {
				entries = append(entries, entry)
				if entry.prefix != "" {
					addSummary(entry.prefix)
				}
			} else {
				addSummary(part)
			}
		}
	}

	const question = "Повторить распаковку с игнорированием ошибок?"
	if len(entries) == 0 {
		body := truncateRunes(raw, 1300)
		return fmt.Sprintf("При распаковке обнаружены повреждённые записи в CF/CFE:\r\n\r\n%s\r\n\r\n%s", body, question)
	}

	var b strings.Builder
	b.WriteString("При распаковке обнаружены повреждённые записи в CF/CFE:\r\n\r\n")

	const maxShownEntries = 10
	const maxEntriesChars = 1100
	shown := 0
	for _, entry := range entries {
		var itemBuf strings.Builder
		itemBuf.WriteString("- ")
		itemBuf.WriteString(entry.path)
		itemBuf.WriteString("\r\n")
		if entry.reason != "" {
			itemBuf.WriteString("  ")
			itemBuf.WriteString(entry.reason)
			itemBuf.WriteString("\r\n")
		}
		if shown >= maxShownEntries || (shown > 0 && b.Len()+itemBuf.Len() > maxEntriesChars) {
			break
		}
		b.WriteString(itemBuf.String())
		shown++
	}
	if hidden := len(entries) - shown; hidden > 0 {
		fmt.Fprintf(&b, "…и ещё %d\r\n", hidden)
	}

	if len(summaryParts) > 0 || len(hintLines) > 0 {
		b.WriteString("\r\n")
		if len(summaryParts) > 0 {
			b.WriteString(truncateRunes(strings.Join(summaryParts, "; "), 260))
			b.WriteString("\r\n")
		}
		for _, hint := range hintLines {
			b.WriteString(hint)
			b.WriteString("\r\n")
		}
	}
	b.WriteString("\r\n")
	b.WriteString(question)
	return b.String()
}

func formatSkippedUnpackEvents(stats *unpackStats) []string {
	if stats == nil || (stats.SkippedErrors <= 0 && len(stats.ErrorDetails) == 0) {
		return nil
	}
	var events []string
	for _, raw := range stats.ErrorDetails {
		detail := strings.TrimSpace(raw)
		if detail == "" {
			continue
		}
		if entry, ok := extractCorruptEntry(detail); ok {
			if entry.reason != "" {
				events = append(events, fmt.Sprintf("Ошибка при распаковке: %s — %s. Файл пропущен.", entry.path, entry.reason))
			} else {
				events = append(events, fmt.Sprintf("Ошибка при распаковке: %s. Файл пропущен.", entry.path))
			}
			continue
		}
		events = append(events, fmt.Sprintf("Ошибка при распаковке: %s. Файл пропущен.", detail))
	}
	if len(events) == 0 && stats.SkippedErrors > 0 {
		events = append(events, fmt.Sprintf("Ошибка при распаковке: пропущено повреждённых записей: %d. Файлы пропущены.", stats.SkippedErrors))
	} else if hidden := stats.SkippedErrors - len(events); hidden > 0 {
		events = append(events, fmt.Sprintf("Ошибка при распаковке: …и ещё %d записей пропущено.", hidden))
	}
	return events
}

func (a *application) recordSkippedUnpackErrors(stats *unpackStats) {
	now := time.Now()
	for _, msg := range formatSkippedUnpackEvents(stats) {
		a.recordEvent(now, msg)
	}
}

func (a *application) packSelected() {
	i, _ := a.selected()
	if !a.available() || i < 0 {
		return
	}
	p := a.config.Projects[i]
	if isEDTProject(p.Folder) {
		a.showError(errors.New("Сборку проекта EDT выполняет 1C:EDT."))
		return
	}
	ext, err := containerExtension(p.Folder)
	if err != nil {
		a.showError(err)
		return
	}
	if partialErrors := a.projectPartialErrors(p.Folder); partialErrors > 0 {
		warn := fmt.Sprintf("Внимание: проект «%s» был распакован не полностью (пропущено ошибок: %d).\r\nЧасть метаданных может отсутствовать в собранном файле.\r\n\r\nПродолжить сборку?", p.Name, partialErrors)
		if walk.MsgBox(a.window, "Неполная распаковка проекта", warn, walk.MsgBoxYesNo|walk.MsgBoxIconWarning|walk.MsgBoxDefButton2) != walk.DlgCmdYes {
			return
		}
	}
	output, err := saveContainer(a.window.Handle(), p.Folder, ext)
	if err != nil {
		a.showError(err)
		return
	}
	if output == "" {
		return
	}
	if !strings.EqualFold(filepath.Ext(output), ext) || containsPath(p.Folder, output) {
		a.showError(fmt.Errorf("Выберите файл %s вне папки проекта.", ext))
		return
	}
	info, err := os.Lstat(output)
	replace := err == nil
	if replace {
		if !info.Mode().IsRegular() || projectindex.IsLink(info) {
			a.showError(errors.New("Выберите обычный файл."))
			return
		}
		if walk.MsgBox(a.window, "Подтверждение сохранения", "Заменить существующий файл?\r\n"+output, walk.MsgBoxYesNo|walk.MsgBoxIconWarning|walk.MsgBoxDefButton2) != walk.DlgCmdYes {
			return
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		a.showError(err)
		return
	}
	a.startConversion(&conversion{kind: "pack", project: p.Name, folder: p.Folder, container: output, overwrite: replace, stage: "Подготовка к сборке…"})
}

type conversionProcessError struct {
	cause  error
	stderr []byte
}

func (e *conversionProcessError) Error() string {
	const limit = 4096
	text := e.stderr
	if len(text) > limit {
		text = text[len(text)-limit:]
	}
	if len(text) == 0 {
		return fmt.Sprintf("bslunpack: %v", e.cause)
	}
	return fmt.Sprintf("bslunpack: %v. %s", e.cause, text)
}

func (e *conversionProcessError) Unwrap() error { return e.cause }

func (a *application) logConversionError(op *conversion, err error) {
	source, target := op.container, op.folder
	if op.kind == "pack" || op.kind == "patch" {
		source, target = target, source
	}
	attrs := []any{"operation", op.kind, "source", source, "target", target}
	var failure *conversionProcessError
	if errors.As(err, &failure) {
		attrs = append(attrs, "error", failure.cause, "stderr", string(failure.stderr))
	} else {
		attrs = append(attrs, "error", syncclient.ErrorForLog(err))
	}
	a.errors.Error("Ошибка преобразования CF/CFE", attrs...)
}

func (op *conversion) commandArgs(db string) []string {
	subcmd := op.kind
	if subcmd == "update" {
		subcmd = "unpack"
	}
	args := []string{subcmd}
	switch op.kind {
	case "patch":
		args = append(args, op.folder, op.container, "--list-file", op.listFile)
		if op.mergeSettings != "" {
			args = append(args, "--merge-settings", op.mergeSettings)
		}
		if op.platform != "" {
			args = append(args, "--platform", op.platform)
		}
		if op.overwrite {
			args = append(args, "--force")
		}
	case "pack":
		args = append(args, op.folder, op.container)
		if op.overwrite {
			args = append(args, "--force")
		}
	default:
		args = append(args, op.container, op.folder)
		if op.cache && (op.kind == "unpack" || op.kind == "update") {
			args = append(args, "--use-cache")
		}
		if op.ignoreErrors && (op.kind == "unpack" || op.kind == "update" || op.kind == "export-xml") {
			args = append(args, "--ignore-errors")
		}
	}
	if op.kind != "export-xml" && op.kind != "patch" {
		args = append(args, "--db", db)
	}
	args = append(args, "--json-progress")
	return args
}

func (op *conversion) run(ctx context.Context, exe, db string, stage func(string)) error {
	if op.listFile != "" {
		defer os.Remove(op.listFile)
	}
	args := op.commandArgs(db)
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Dir = filepath.Dir(exe)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	var diag bytes.Buffer
	cmd.Stderr = &diag
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	scanner := bufio.NewScanner(stdout)
	completed := false
	var parseErr error
	for scanner.Scan() {
		var event struct {
			Event    string `json:"event"`
			Stage    string `json:"stage"`
			Platform string `json:"platform"`
			unpackStats
		}
		if err = json.Unmarshal(scanner.Bytes(), &event); err != nil {
			parseErr = err
			continue
		}
		switch event.Event {
		case "progress":
			stage(event.Stage)
		case "result":
			completed = true
			if op.kind == "patch" && event.Platform != "" {
				op.platform = event.Platform
			}
			if op.kind == "unpack" || op.kind == "update" || (op.kind == "export-xml" && (event.SkippedErrors > 0 || len(event.ErrorDetails) > 0)) {
				stats := event.unpackStats
				op.stats = &stats
			}
			if op.kind == "export-xml" {
				stage("xml_cleanup")
			}
		}
	}
	if scanErr := scanner.Err(); scanErr != nil {
		parseErr = scanErr
		io.Copy(io.Discard, stdout)
	}
	if err := cmd.Wait(); err != nil {
		return &conversionProcessError{cause: errors.Join(ctx.Err(), err), stderr: bytes.TrimSpace(diag.Bytes())}
	}
	if parseErr != nil {
		return fmt.Errorf("Некорректный ответ bslunpack: %w", parseErr)
	}
	if !completed {
		return errors.New("bslunpack завершился без подтверждения результата.")
	}
	return nil
}

func (a *application) startConversion(op *conversion) {
	singleRepo := op.kind == "patch"
	var prevProjectDone <-chan struct{}
	if singleRepo {
		prevProjectDone = a.stopProject(op.project)
	}
	a.conversion = op
	a.updateConnectionControls()
	a.updatePauseButton()
	a.refreshList()
	exe := filepath.Join(filepath.Dir(a.exe), "bslunpack.exe")
	dbPath := filepath.Join(a.dir, "sync.db")
	a.recordEvent(time.Now(), op.stage+" "+op.container)
	a.operations.Go(func() {
		if op.listFile != "" {
			defer os.Remove(op.listFile)
		}
		stage := func(stage string) {
			if label := conversionStages[stage]; label != "" && a.ctx.Err() == nil {
				a.runOnUI(func() { op.stage = label + "…"; a.refreshList() })
			}
		}
		var timing *edtTiming
		if op.kind == "edt" {
			timing = newEDTTiming(op, stage)
			timing.next("wait_exchange")
		}
		if singleRepo {
			if prevProjectDone != nil {
				select {
				case <-prevProjectDone:
				case <-a.ctx.Done():
					return
				}
			}
		} else {
			release := a.db.PauseExchange()
			defer release()
		}
		var err error
		var timingErr error
		if op.kind == "edt" {
			err = op.runEDT(a.ctx, exe, dbPath, timing)
			timingErr = timing.finish(a.dir, err)
		} else {
			err = op.run(a.ctx, exe, dbPath, stage)
		}
		if a.ctx.Err() != nil {
			return
		}
		settled := make(chan struct{})
		a.runOnUI(func() {
			a.conversion = nil
			var updatedProject *syncclient.Project
			if err == nil && op.kind == "unpack" {
				next := a.config
				next.Import = nil
				err = saveConfig(a.dir, next)
				if err == nil {
					a.config = next
				}
			}
			if err == nil && op.kind == "update" {
				if idx := a.projectIndex(op.project); idx >= 0 {
					p := a.config.Projects[idx]
					updatedProject = &p
					a.refreshPartialErrors(p.Name, p.Folder)
					hasChanges := op.stats == nil || op.stats.Created > 0 || op.stats.Changed > 0 || op.stats.Removed > 0
					if hasChanges && !p.DisableRemote {
						if reqErr := a.db.RequestFullCheck(a.ctx, a.config, p); reqErr != nil {
							a.errors.Error("Не удалось запросить синхронизацию после обновления CF/CFE", "project", p.Name, "error", reqErr)
						}
					}
				}
			}
			a.updateConnectionControls()
			a.updatePauseButton()
			if singleRepo {
				if idx := a.projectIndex(op.project); idx >= 0 {
					a.startProject(a.config.Projects[idx])
				}
				a.refreshList()
			} else {
				a.restartWorkers()
			}
			close(settled)
			if timing != nil {
				at := timing.Started
				for _, span := range timing.Stages {
					elapsed := time.Duration(span.MS) * time.Millisecond
					at = at.Add(elapsed)
					a.recordEvent(at, fmt.Sprintf("%s — %s", conversionStages[span.Stage], elapsed))
				}
				if timingErr != nil {
					a.errors.Error("Ошибка сохранения замеров EDT", "error", timingErr)
				}
			}
			if err != nil {
				a.logConversionError(op, err)
				var procErr *conversionProcessError
				if !op.ignoreErrors && (op.kind == "unpack" || op.kind == "update" || op.kind == "edt") &&
					errors.As(err, &procErr) && bytes.Contains(procErr.stderr, []byte("--ignore-errors")) {
					prompt := formatCorruptEntriesPrompt(string(procErr.stderr))
					if walk.MsgBox(a.window, "Повреждённые записи в CF/CFE", prompt, walk.MsgBoxYesNo|walk.MsgBoxIconWarning|walk.MsgBoxDefButton2) == walk.DlgCmdYes {
						retry := *op
						retry.ignoreErrors = true
						retry.stats = nil
						retry.started = time.Now()
						retry.stage = "Распаковка с пропуском ошибок…"
						a.startConversion(&retry)
						return
					}
				}
				a.displayError(err)
				return
			}
			switch op.kind {
			case "patch":
				elapsed := syncclient.FormatDuration(time.Since(op.started))
				if idx := a.projectIndex(op.project); idx >= 0 && a.diff != nil {
					p := a.config.Projects[idx]
					if p.DiffID != "" {
						if _, patchErr := a.diff.CreatePendingPatch(a.ctx, p.DiffID, op.container, op.mergeSettings, op.platform, op.patchHashes); patchErr != nil {
							a.errors.Error("Не удалось сохранить подготовленный патч в diff.db", "project", p.Name, "error", patchErr)
							a.showError(patchErr)
						}
					}
				}
				a.recordEvent(time.Now(), fmt.Sprintf("[%s] Собран патч %s (+ %s) за %s", op.project, op.container, filepath.Base(op.mergeSettings), elapsed))
				a.refreshPatchState(op.project)
			case "pack":
				a.recordEvent(time.Now(), fmt.Sprintf("Собрано в %s за %s", op.container, syncclient.FormatDuration(time.Since(op.started))))
			case "update":
				a.recordSkippedUnpackErrors(op.stats)
				a.recordEvent(time.Now(), formatUpdateResult(op.project, time.Since(op.started), op.stats))
				if updatedProject != nil {
					a.recordPatchImportBaseline(*updatedProject)
					if updatedProject.EnableLocal && a.local != nil {
						hasChanges := op.stats == nil || op.stats.Created > 0 || op.stats.Changed > 0 || op.stats.Removed > 0
						if hasChanges {
							a.local.check(updatedProject.LocalProjectID)
						}
					}
				}
			default:
				a.recordSkippedUnpackErrors(op.stats)
				elapsed := syncclient.FormatDuration(time.Since(op.started))
				message := fmt.Sprintf("Распаковано в %s за %s", op.folder, elapsed)
				if op.kind == "edt" {
					message = fmt.Sprintf("Создан проект EDT в %s за %s", op.folder, elapsed)
				}
				if op.stats != nil && op.stats.SkippedErrors > 0 {
					message += fmt.Sprintf(" (пропущено ошибок %d — часть метаданных может отсутствовать)", op.stats.SkippedErrors)
				}
				a.recordEvent(time.Now(), message)
				if op.enableLocal || op.enableRemote {
					project, err := a.validateNewProject(op.project, op.folder, op.enableLocal, op.enableRemote)
					if err == nil {
						err = a.registerProject(project)
					}
					if err != nil {
						a.showError(err)
					} else if op.kind == "unpack" {
						a.recordPatchImportBaseline(project)
					}
				}
			}
		})
		select {
		case <-settled:
		case <-a.ctx.Done():
		}
	})
}
