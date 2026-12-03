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

type conversion struct {
	kind, project, folder, container, stage string
	cache, overwrite                        bool
	enableLocal, enableRemote               bool
	edtCLI, edtBase, edtTemp                string
	started                                 time.Time
}

func (a *application) importFile() {
	a.importContainer(false)
}

func (a *application) importContainer(asEDT bool) {
	if !a.available() || len(a.config.Projects) >= 32 {
		return
	}
	picker := walk.FileDialog{Title: "Добавить CF/CFE", Filter: "Конфигурации и расширения 1С (*.cf, *.cfe)|*.cf;*.cfe"}
	if asEDT {
		picker.Title = "Добавить CF/CFE как проект EDT"
	}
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
	src := picker.FilePath
	ext := filepath.Ext(src)
	if !strings.EqualFold(ext, ".cf") && !strings.EqualFold(ext, ".cfe") {
		a.showError(errors.New("Выберите файл CF или CFE."))
		return
	}
	folder := strings.TrimSuffix(src, ext)
	marker := a.config.Import
	if marker != nil {
		if !strings.EqualFold(marker.Source, src) {
			a.showError(errors.New("Повторите распаковку исходного файла или нажмите «Продолжить» для проверки состояния."))
			return
		}
		folder = marker.Folder
	}
	var dlg *walk.Dialog
	var path, nameEdit, edtCLI, edtBase, edtTemp *walk.LineEdit
	var localCheck, remoteCheck *walk.CheckBox
	var accept, cancel *walk.PushButton
	modes := a.currentModesChoice()
	binder := &autoNameBinder{}
	op := &conversion{kind: "unpack", container: src, stage: "Подготовка к распаковке…", cache: !a.config.DisableUnpackCache}
	caption, action := "Распаковать CF/CFE", "Распаковать"
	hint := "Распаковать CF/CFE в указанную папку и сразу подключить репозиторий."
	if asEDT {
		op.kind = "edt"
		caption, action = picker.Title, "Импортировать"
		hint = "Создать проект EDT в указанной папке и сразу подключить репозиторий."
		folder += "-edt"
	}
	children := []d.Widget{
		d.Label{Text: "Исходный файл"},
		d.LineEdit{Text: src, ReadOnly: true, ToolTipText: src},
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
			CueBanner:   "Заполняется автоматически из имени папки (a-z, 0-9, -, _)",
			ToolTipText: "До 63 строчных латинских букв, цифр, дефисов или подчёркиваний.",
		},
	}
	if asEDT {
		owner := func() walk.Form { return dlg }
		children = append(children, d.Label{Text: "Путь к 1cedtcli.exe"}, edtCLIField(owner, &edtCLI, findEDTCLI(a.config.EDTCLI)))
		if strings.EqualFold(ext, ".cfe") {
			children = append(children, d.Label{Text: "Папка базового проекта EDT"},
				edtDirectoryField(owner, &edtBase, "", "Папка существующего EDT-проекта конфигурации, для которой создано расширение.", ""))
		}
		children = append(children, d.Label{Text: "Расположение временных файлов", ToolTipText: edtTempHint},
			edtDirectoryField(owner, &edtTemp, a.config.EDTTempDir, edtTempHint, "%TEMP% (по умолчанию)"))
	}
	children = append(children,
		d.GroupBox{Title: "Подключить после распаковки", Layout: d.VBox{Spacing: 6}, Children: []d.Widget{
			leftCheckBox(d.CheckBox{AssignTo: &localCheck, Text: modes.localLabel, Enabled: modes.localAvail, Checked: modes.defaultLoc}),
			leftCheckBox(d.CheckBox{AssignTo: &remoteCheck, Text: modes.remoteLabel, Enabled: modes.remoteAvail, Checked: modes.defaultRem}),
			d.Label{Text: "Если оба режима сняты, файлы будут только распакованы на диск."},
		}},
	)
	form := d.Dialog{
		AssignTo:      &dlg,
		Title:         caption,
		Icon:          a.window.Icon(),
		MinSize:       d.Size{Width: 580},
		Layout:        d.VBox{Margins: d.Margins{Left: 16, Top: 14, Right: 16, Bottom: 14}, Spacing: 10},
		DefaultButton: &accept,
		CancelButton:  &cancel,
		Children: append(children,
			d.Composite{Layout: d.HBox{MarginsZero: true}, Children: []d.Widget{
				d.HSpacer{},
				d.PushButton{AssignTo: &accept, Text: action, ToolTipText: hint, MinSize: d.Size{Width: 110}, OnClicked: func() {
					op.started = time.Now()
					op.folder = filepath.Clean(strings.TrimSpace(path.Text()))
					op.enableLocal = localCheck.Checked()
					op.enableRemote = remoteCheck.Checked()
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
					} else {
						op.project = ""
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
					dlg.Accept()
				}},
				d.PushButton{AssignTo: &cancel, Text: "Отмена", ToolTipText: "Закрыть окно без запуска импорта.", MinSize: d.Size{Width: 96}, OnClicked: func() { dlg.Cancel() }},
			}},
		),
	}
	if err := form.Create(a.window); err != nil {
		a.showError(err)
		return
	}
	bindExclusiveCheckBoxes(localCheck, remoteCheck)
	binder.attach(nameEdit, folder)
	if dlg.Run() == walk.DlgCmdOK {
		a.startConversion(op)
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
	if op.kind == "pack" {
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

func (op *conversion) run(ctx context.Context, exe, db string, stage func(string)) error {
	args := []string{op.kind}
	if op.kind == "pack" {
		args = append(args, op.folder, op.container)
		if op.overwrite {
			args = append(args, "--force")
		}
	} else {
		args = append(args, op.container, op.folder)
		if op.cache && op.kind == "unpack" {
			args = append(args, "--use-cache")
		}
	}
	if op.kind != "export-xml" {
		args = append(args, "--db", db)
	}
	args = append(args, "--json-progress")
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
		var event struct{ Event, Stage string }
		if err = json.Unmarshal(scanner.Bytes(), &event); err != nil {
			parseErr = err
			continue
		}
		switch event.Event {
		case "progress":
			stage(event.Stage)
		case "result":
			completed = true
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
	a.conversion = op
	a.updateConnectionControls()
	a.updatePauseButton()
	a.refreshList()
	exe := filepath.Join(filepath.Dir(a.exe), "bslunpack.exe")
	dbPath := filepath.Join(a.dir, "sync.db")
	a.recordEvent(time.Now(), op.stage+" "+op.container)
	a.operations.Go(func() {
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
		release := a.db.PauseExchange()
		defer release()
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
			if err == nil && op.kind == "unpack" {
				next := a.config
				next.Import = nil
				err = saveConfig(a.dir, next)
				if err == nil {
					a.config = next
				}
			}
			a.updateConnectionControls()
			a.updatePauseButton()
			a.restartWorkers()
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
				a.displayError(err)
				return
			}
			if op.kind != "pack" {
				elapsed := syncclient.FormatDuration(time.Since(op.started))
				message := fmt.Sprintf("Распаковано в %s за %s", op.folder, elapsed)
				if op.kind == "edt" {
					message = fmt.Sprintf("Создан проект EDT в %s за %s", op.folder, elapsed)
				}
				a.recordEvent(time.Now(), message)
				if op.enableLocal || op.enableRemote {
					project, err := a.validateNewProject(op.project, op.folder, op.enableLocal, op.enableRemote)
					if err == nil {
						err = a.registerProject(project)
					}
					if err != nil {
						a.showError(err)
					}
				}
			} else {
				a.recordEvent(time.Now(), fmt.Sprintf("Собрано в %s за %s", op.container, syncclient.FormatDuration(time.Since(op.started))))
			}
		})
		select {
		case <-settled:
		case <-a.ctx.Done():
		}
	})
}
