package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"

	"bsl-sync-client/projectindex"
	"github.com/lxn/walk"
	d "github.com/lxn/walk/declarative"
	"golang.org/x/sys/windows"
)

const edtExecutable = "1cedtcli.exe"
const edtTempHint = "По умолчанию используется пользовательский %TEMP%. Выберите диск с достаточным свободным местом. На нём одновременно хранятся распакованный XML, рабочая область EDT, создаваемый проект и, для CFE, копия базового проекта."

func validateEDTCLI(path string) (string, error) {
	path = strings.Trim(strings.TrimSpace(path), "\"")
	if info, err := os.Stat(path); filepath.IsAbs(path) &&
		strings.EqualFold(filepath.Base(path), edtExecutable) && err == nil && info.Mode().IsRegular() {
		return filepath.Clean(path), nil
	}
	return "", errors.New("Укажите полный путь к существующему файлу 1cedtcli.exe из установленной 1C:EDT.")
}

func findEDTCLI(saved string) string {
	if path, err := validateEDTCLI(saved); err == nil {
		return path
	}
	if path, err := exec.LookPath(edtExecutable); err == nil {
		if path, err = validateEDTCLI(path); err == nil {
			return path
		}
	}
	for _, root := range []string{os.Getenv("ProgramW6432"), os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)"), os.Getenv("LOCALAPPDATA")} {
		if root == "" {
			continue
		}
		for _, pattern := range []string{"1C/1CE/components/*/1cedtcli.exe", "1C/1cedtstart/installations/*/1cedt/1cedtcli.exe",
			"1C/1cedtstart/installations/*/1cedtcli.exe", "1C/1CE/1cedtcli.exe", "1C/1C-EDT/1cedtcli.exe"} {
			found, _ := filepath.Glob(filepath.Join(root, filepath.FromSlash(pattern)))
			for i := len(found) - 1; i >= 0; i-- {
				if path, err := validateEDTCLI(found[i]); err == nil {
					return path
				}
			}
		}
	}
	return ""
}

func edtCLIField(owner func() walk.Form, edit **walk.LineEdit, initial string) d.Composite {
	return d.Composite{Layout: d.HBox{MarginsZero: true}, Children: []d.Widget{
		d.LineEdit{AssignTo: edit, Text: initial, CueBanner: "Автоопределение или выбор файла", ToolTipText: "Путь к 1cedtcli.exe из установленной 1C:EDT. Пустое поле оставляет автоопределение."},
		d.PushButton{Text: "Обзор...", ToolTipText: "Выбрать исполняемый файл 1cedtcli.exe.", OnClicked: func() {
			picker := walk.FileDialog{Title: "Выбрать 1cedtcli.exe", FilePath: (*edit).Text(), Filter: "1C:EDT CLI (1cedtcli.exe)|1cedtcli.exe"}
			ok, err := picker.ShowOpen(owner())
			if err != nil {
				walk.MsgBox(owner(), title, err.Error(), walk.MsgBoxIconError)
			} else if ok {
				(*edit).SetText(picker.FilePath)
			}
		}},
	}}
}

func edtDirectoryField(owner func() walk.Form, edit **walk.LineEdit, initial, hint, cue string) d.Composite {
	return d.Composite{Layout: d.HBox{MarginsZero: true}, Children: []d.Widget{
		d.LineEdit{AssignTo: edit, Text: initial, CueBanner: cue, ToolTipText: hint},
		d.PushButton{Text: "Обзор...", ToolTipText: hint, OnClicked: func() {
			path, err := openDirectory(owner().Handle())
			if err != nil {
				walk.MsgBox(owner(), title, err.Error(), walk.MsgBoxIconError)
			} else if path != "" {
				(*edit).SetText(path)
			}
		}},
	}}
}

func normalizeEDTTempDir(path string) string {
	path = strings.Trim(strings.TrimSpace(path), "\"")
	if path == "" || strings.EqualFold(path, "%TEMP%") {
		return ""
	}
	return filepath.Clean(path)
}

func resolveEDTTempDir(path string) (string, error) {
	if path == "" {
		path = os.Getenv("TEMP")
		if path == "" {
			path = os.TempDir()
		}
	}
	if !filepath.IsAbs(path) {
		return "", errors.New("Укажите полный путь к существующей папке для временных файлов EDT.")
	}
	if strings.ContainsRune(path, '#') {
		return "", errors.New("В пути временной папки EDT есть символ #. Выберите другую папку.")
	}
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return "", errors.New("Укажите полный путь к существующей папке для временных файлов EDT.")
	}
	realPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		realPath, err = resolvedWindowsPath(path)
		if err != nil {
			return "", err
		}
	}
	if strings.ContainsRune(realPath, '#') {
		return "", fmt.Errorf("В фактическом пути временной папки EDT есть символ #. Выберите другую папку.\n%s", realPath)
	}
	return path, nil
}

func isEDTProject(dir string) bool {
	for _, name := range []string{".project", "src/Configuration/Configuration.mdo"} {
		info, err := os.Stat(filepath.Join(dir, filepath.FromSlash(name)))
		if err != nil || !info.Mode().IsRegular() {
			return false
		}
	}
	return true
}

func (a *application) validateEDTTarget(op *conversion) (string, error) {
	if strings.ContainsRune(op.folder, '#') {
		return "", errors.New("Путь к проекту EDT не должен содержать символ #. Укажите другой путь или путь через ссылку Windows без #.")
	}
	realTarget, err := a.resolveImportTarget(op.folder, op.container)
	if err != nil {
		return "", err
	}
	if _, err := os.Lstat(op.folder); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return "", err
		}
		return "", errors.New("Для проекта EDT укажите имя новой папки.")
	}
	return realTarget, nil
}

func (a *application) prepareEDTImport(op *conversion, cli, base *walk.LineEdit, temp string) error {
	realTarget, err := a.validateEDTTarget(op)
	if err != nil {
		return err
	}
	if op.edtCLI, err = validateEDTCLI(cli.Text()); err != nil {
		return err
	}
	temp = normalizeEDTTempDir(temp)
	if op.edtTemp, err = resolveEDTTempDir(temp); err != nil {
		return err
	}
	if base != nil {
		op.edtBase = filepath.Clean(strings.TrimSpace(base.Text()))
		if !filepath.IsAbs(op.edtBase) || !isEDTProject(op.edtBase) {
			return errors.New("Выберите папку базового проекта EDT для расширения.")
		}
	}
	if op.edtBase != "" {
		realBase, err := resolvedWindowsPath(op.edtBase)
		if err != nil {
			return err
		}
		realTemp, err := resolvedWindowsPath(op.edtTemp)
		if err != nil {
			return err
		}
		if containsPath(realBase, realTarget) || containsPath(realBase, realTemp) {
			return errors.New("Выберите папку результата и временную папку за пределами базового проекта EDT.")
		}
	}
	if op.edtCLI != a.config.EDTCLI || temp != a.config.EDTTempDir {
		next := a.config
		next.EDTCLI = op.edtCLI
		next.EDTTempDir = temp
		if err := saveConfig(a.dir, next); err != nil {
			return err
		}
		a.config = next
	}
	return nil
}

func (op *conversion) runEDT(ctx context.Context, unpacker, dbPath string, timing *edtTiming) (err error) {
	timing.next("export-xml")
	root, err := os.MkdirTemp(op.edtTemp, ".bslunpack-tmp-edt-")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			timing.FailedStage = timing.active
		}
		timing.next("cleanup")
		if cleanupErr := os.RemoveAll(root); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("очистка %s: %w", root, cleanupErr))
		}
	}()

	xmlExport := conversion{kind: "export-xml", container: op.container, folder: filepath.Join(root, "xml"), ignoreErrors: op.ignoreErrors}
	if err := xmlExport.run(ctx, unpacker, "", timing.next); err != nil {
		return err
	}
	op.stats = xmlExport.stats
	timing.next("edt_start")
	result := filepath.Join(root, "output", filepath.Base(root)+"-project")
	if err := os.Mkdir(filepath.Dir(result), 0700); err != nil {
		return err
	}
	if err := op.callEDT(ctx, root, xmlExport.folder, result, timing); err != nil {
		return err
	}
	if _, err := writeEDTProjectName(result, result, filepath.Base(op.folder)); err != nil {
		return err
	}
	timing.next("edt_publish")
	if err := publishEDT(ctx, result, op.folder, timing.next); err != nil {
		return err
	}
	if op.cache {
		timing.next("edt_index")
		db, err := projectindex.Open(dbPath)
		if err == nil {
			defer db.Close()
			var stats projectindex.Stats
			stats, err = projectindex.ReindexWithWorkers(ctx, db, op.folder, dbPath, min(4, runtime.GOMAXPROCS(0)))
			timing.Index = &stats
		}
		if err != nil {
			return fmt.Errorf("Проект EDT создан в %s. Ошибка локального индекса: %w", op.folder, err)
		}
	}
	return nil
}

// Move the completed tree as a unit. Crossing volumes requires one copy on the
// destination volume before the same no-replace publication.
func publishEDT(ctx context.Context, source, target string, stage func(string)) error {
	move := func(dir string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		from, err := windows.UTF16PtrFromString(dir)
		if err != nil {
			return err
		}
		to, err := windows.UTF16PtrFromString(target)
		if err != nil {
			return err
		}
		return windows.MoveFileEx(from, to, windows.MOVEFILE_WRITE_THROUGH)
	}
	if err := move(source); !errors.Is(err, windows.ERROR_NOT_SAME_DEVICE) {
		return err
	}
	stage("edt_copy")
	staged, err := os.MkdirTemp(filepath.Dir(target), ".bslsync-edt-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staged)
	if err := os.CopyFS(staged, os.DirFS(source)); err != nil {
		return err
	}
	stage("edt_publish")
	return move(staged)
}

func (op *conversion) callEDT(ctx context.Context, root, source, result string, timing *edtTiming) error {
	quote := func(value string) string {
		return "\"" + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`, "`", "\\`").Replace(value) + "\""
	}
	// The Windows launcher can split script parameters containing spaces before
	// Gogo reads them. Quote each path directly in the script instead.
	script := "import --configuration-files " + quote(filepath.ToSlash(source)) + " --project " + quote(filepath.ToSlash(result))
	var baseName, registeredBase string
	if op.edtBase != "" {
		timing.next("edt_base")
		// Isolate the base project from changes made when Eclipse opens it.
		registeredBase = filepath.Base(root) + "-base"
		base := filepath.Join(root, registeredBase)
		if err := os.Mkdir(base, 0700); err != nil {
			return err
		}
		var err error
		baseName, err = writeEDTProjectName(op.edtBase, base, registeredBase)
		if err != nil {
			return err
		}
		for _, name := range []string{".settings", "DT-INF", "src"} {
			src, dst := filepath.Join(op.edtBase, name), filepath.Join(base, name)
			info, err := os.Lstat(src)
			if os.IsNotExist(err) && name == ".settings" {
				continue
			}
			if err != nil {
				return err
			}
			if !info.IsDir() || projectindex.IsLink(info) {
				return fmt.Errorf("Ожидалась обычная папка в базовом проекте EDT: %s", src)
			}
			if err := os.CopyFS(dst, os.DirFS(src)); err != nil {
				return err
			}
		}
		script = "import --project " + quote(filepath.ToSlash(base)) + "\n" + script + " --base-project-name " + quote(registeredBase)
	}
	timing.next("edt_start")
	scriptPath := filepath.Join(root, "import.1cedtcli")
	if err := os.WriteFile(scriptPath, []byte(script+"\n"), 0600); err != nil {
		return err
	}
	log, err := os.Create(filepath.Join(root, "edt.log"))
	if err != nil {
		return err
	}
	defer log.Close()
	ctx, cancel := context.WithTimeout(ctx, 62*time.Minute)
	defer cancel()
	workspace := filepath.Join(root, "workspace")
	runtime := filepath.Join(root, "runtime")
	profile := filepath.Join(root, "profile")
	for _, path := range []string{workspace, runtime, profile} {
		if err := os.Mkdir(path, 0700); err != nil {
			return err
		}
	}
	location := (&url.URL{Scheme: "file", Path: "/" + filepath.ToSlash(workspace) + "/"}).String()
	args := []string{"-data", workspace, "-timeout", "3600", "-v",
		"-vmargs", "-Dosgi.instance.area=" + location, "-Duser.home=" + profile, "-Djava.io.tmpdir=" + runtime,
		"-file", scriptPath}
	cmd := exec.CommandContext(ctx, op.edtCLI, args...)
	cmd.Dir = root
	// The native launcher extracts its configuration to TEMP.
	cmd.Env = append(os.Environ(), "TEMP="+runtime, "TMP="+runtime)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	cmd.Stdout, cmd.Stderr = log, log
	err = cmd.Start()
	if err == nil {
		timing.next("edt")
		err = cmd.Wait()
	}
	if err == nil {
		timing.next("edt_verify")
		manifestPath := filepath.Join(result, "DT-INF", "PROJECT.PMF")
		manifest, readErr := os.ReadFile(manifestPath)
		if readErr != nil || !isEDTProject(result) {
			err = errors.New("1cedtcli не создал полный проект EDT")
		} else if baseName != "" {
			lines := strings.Split(string(manifest), "\n")
			found := false
			for i, line := range lines {
				if strings.TrimSuffix(line, "\r") == "Base-Project: "+registeredBase {
					lines[i] = "Base-Project: " + baseName + strings.TrimPrefix(line, strings.TrimSuffix(line, "\r"))
					found = true
					break
				}
			}
			if found {
				err = os.WriteFile(manifestPath, []byte(strings.Join(lines, "\n")), 0600)
			} else {
				err = errors.New("1cedtcli не связал расширение с базовым проектом")
			}
		}
	}
	if err != nil {
		err = errors.Join(ctx.Err(), err)
		size, _ := log.Seek(0, io.SeekEnd)
		tail, _ := io.ReadAll(io.NewSectionReader(log, max(0, size-4096), 4096))
		if bytes.ContainsRune(tail, 0) {
			chars := make([]uint16, len(tail)/2)
			for i := range chars {
				chars[i] = binary.LittleEndian.Uint16(tail[2*i:])
			}
			tail = []byte(strings.ReplaceAll(string(utf16.Decode(chars)), "\x00", ""))
		}
		for _, name := range []string{".log", "1cedtcli.log"} {
			eclipse, openErr := os.Open(filepath.Join(workspace, ".metadata", name))
			if openErr != nil {
				continue
			}
			eclipseSize, _ := eclipse.Seek(0, io.SeekEnd)
			eclipseTail, _ := io.ReadAll(io.NewSectionReader(eclipse, max(0, eclipseSize-2048), 2048))
			eclipse.Close()
			tail = append(append(tail, '\n'), eclipseTail...)
		}
		if text := strings.TrimSpace(string(tail)); text != "" {
			return fmt.Errorf("1cedtcli: %w\r\n%s", err, text)
		}
		return fmt.Errorf("1cedtcli: %w", err)
	}
	return nil
}

// Copy the description in one pass, replacing only its name. Extensions use
// the original name in their published Base-Project manifest entry.
func writeEDTProjectName(sourceDir, targetDir, name string) (string, error) {
	data, err := os.ReadFile(filepath.Join(sourceDir, ".project"))
	if err != nil {
		return "", err
	}
	decoder := xml.NewDecoder(bytes.NewReader(data))
	depth := 0
	for {
		token, err := decoder.Token()
		if err != nil {
			return "", errors.New("В файле .project отсутствует имя проекта EDT.")
		}
		switch t := token.(type) {
		case xml.StartElement:
			if depth == 0 && t.Name.Local != "projectDescription" {
				return "", errors.New("Некорректный корневой элемент файла .project.")
			}
			if depth == 1 && t.Name.Local == "name" {
				start := decoder.InputOffset()
				var previous string
				if err := decoder.DecodeElement(&previous, &t); err != nil || strings.TrimSpace(previous) == "" {
					return "", errors.New("В файле .project отсутствует имя проекта EDT.")
				}
				end := bytes.LastIndexByte(data[start:decoder.InputOffset()], '<')
				if end < 0 {
					return "", errors.New("Некорректное имя проекта в файле .project.")
				}
				var output bytes.Buffer
				output.Write(data[:start])
				if err := xml.EscapeText(&output, []byte(name)); err != nil {
					return "", err
				}
				output.Write(data[start+int64(end):])
				return previous, os.WriteFile(filepath.Join(targetDir, ".project"), output.Bytes(), 0600)
			}
			depth++
		case xml.EndElement:
			depth--
		}
	}
}
