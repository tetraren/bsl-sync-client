package syncclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"bsl-sync-client/projectindex"
	"github.com/klauspost/compress/zstd"
)

var (
	ErrFolderNotFound = errors.New("Каталог репозитория не найден")
	ErrFolderReplaced = errors.New("выбранная папка была заменена, синхронизация приостановлена")
	errFolderBound    = errors.New("имя репозитория привязано к прежней папке. Для переноса выберите «Переместить...». Если серверная копия уже удалена, выберите «Убрать...» и добавьте папку заново")
	errUnstable       = projectindex.ErrFileChanged
)

type folderIDFunc func(root *os.Root) (string, error)

func CheckFolder(folder string) error {
	info, err := os.Lstat(folder)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && !info.IsDir()) {
		return ErrFolderNotFound
	}
	if err != nil {
		return fmt.Errorf("каталог репозитория недоступен: %w", err)
	}
	return nil
}

// RelocateProject keeps the Hub binding and pins the new directory selected by the user.
func RelocateProject(project Project, folder string, identify func(*os.Root) (string, error)) (Project, error) {
	if project.Removal != nil {
		return Project{}, errors.New("сначала завершите удаление репозитория с BSL Hub")
	}
	project.Folder = filepath.Clean(folder)
	if err := ValidateProject(project); err != nil {
		return Project{}, err
	}
	root, id, err := openFolder(project.Folder, identify)
	if err != nil {
		return Project{}, err
	}
	root.Close()
	project.FolderID = id
	return project, nil
}

// ReconcileReplacedFolder checks whether an existing repository directory at project.Folder
// has a different OS folder identity than project.FolderID or the saved Hub binding.
// When the directory is present with a new identity, it updates project.FolderID so sync can resume.
func ReconcileReplacedFolder(ctx context.Context, db *Database, config Config, project Project, identify func(*os.Root) (string, error)) (Project, bool, error) {
	if project.Removal != nil {
		return project, false, nil
	}
	root, currentID, err := openFolder(project.Folder, identify)
	if err != nil {
		if errors.Is(err, ErrFolderNotFound) {
			return project, false, nil
		}
		return project, false, err
	}
	root.Close()
	if currentID == "" {
		return project, false, nil
	}
	mismatch := project.FolderID != "" && project.FolderID != currentID
	if !mismatch && project.FolderID == "" && db != nil {
		boundID, err := db.BoundRootID(ctx, config, project)
		if err != nil {
			return project, false, err
		}
		mismatch = boundID != "" && boundID != currentID
	}
	if !mismatch {
		return project, false, nil
	}
	project.FolderID = currentID
	return project, true, nil
}

func openFolder(folder string, identify folderIDFunc) (*os.Root, string, error) {
	if err := CheckFolder(folder); err != nil {
		return nil, "", err
	}
	root, err := os.OpenRoot(folder)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, "", ErrFolderNotFound
		}
		return nil, "", err
	}
	id, err := identify(root)
	if err != nil {
		root.Close()
		if errors.Is(err, fs.ErrNotExist) || errors.Is(CheckFolder(folder), ErrFolderNotFound) {
			return nil, "", ErrFolderNotFound
		}
		return nil, "", err
	}
	return root, id, nil
}

func selectedFile(name string) bool {
	return fileLimit(name) != 0 && (!strings.HasPrefix(path.Base(name), ".") || edtDescriptor(name))
}

func selectedFileForKind(name, kind string) bool {
	if kind == ProjectKindPlatformHelp {
		return IsPlatformHelpFile(name)
	}
	return selectedFile(name)
}

func scanFolder(ctx context.Context, root *os.Root) (map[string]fileState, map[string]bool, error) {
	return scanFolderUsing(ctx, root, nil)
}

func scanFolderUsing(ctx context.Context, root *os.Root, known map[string]projectindex.File) (map[string]fileState, map[string]bool, error) {
	return scanFolderForKind(ctx, root, known, "")
}

func scanFolderForKind(ctx context.Context, root *os.Root, known map[string]projectindex.File, kind string) (map[string]fileState, map[string]bool, error) {
	files := make(map[string]fileState)
	dirs := make(map[string]bool)
	skipFn := skipSyncEntry
	selectFn := selectedFile
	if kind == ProjectKindPlatformHelp {
		skipFn = func(name string) bool { return !IsPlatformHelpFile(name) }
		selectFn = IsPlatformHelpFile
	}
	options := projectindex.ScanTreeOptions{
		Skip:   skipFn,
		Select: selectFn,
		Directory: func(prefix string) error {
			dir := strings.TrimSuffix(prefix, "/")
			if dir == "" {
				dir = "."
			}
			dirs[dir] = true
			return nil
		},
		Read: func(ctx context.Context, dir *os.Root, leaf, name string, info fs.FileInfo, buffer []byte) (projectindex.File, error) {
			if err := checkFileSize(name, info.Size()); err != nil {
				return projectindex.File{}, err
			}
			if cached, ok := known[name]; ok && fileDigest.MatchString(cached.SHA256) && cached.MatchesInfo(dir, leaf, info) {
				return cached, nil
			}
			return projectindex.ReadObserved(ctx, dir, leaf, info, buffer, nil)
		},
	}
	if len(known) > 0 {
		options.DirectoryWorkers = min(8, runtime.GOMAXPROCS(0))
	}
	err := projectindex.ScanTree(ctx, root, min(4, runtime.GOMAXPROCS(0)), options, func(name string, file projectindex.File) error {
		files[name] = fileState{Size: file.Size, Mtime: file.MtimeNS, Hash: file.SHA256, Stamp: file.Stamp}
		return nil
	})
	return files, dirs, err
}

func checkFileSize(name string, size int64) error {
	if !validFilePath(name) {
		return errors.New("имя файла не поддерживается")
	}
	if limit := fileLimit(name); size > limit {
		return fmt.Errorf("файл превышает лимит %d байт (%.2f МиБ)", limit, float64(limit)/(1<<20))
	}
	return nil
}

func readStable(ctx context.Context, root *os.Root, name string, destination io.Writer) (fileState, error) {
	return readStableSize(ctx, root, name, -1, destination)
}

func readStableSize(ctx context.Context, root *os.Root, name string, expectedSize int64, destination io.Writer) (fileState, error) {
	before, err := root.Lstat(name)
	if err != nil {
		return fileState{}, err
	}
	if !before.Mode().IsRegular() || projectindex.IsLink(before) {
		if expectedSize >= 0 {
			return fileState{}, fmt.Errorf("вместо индексированного файла найден другой объект: %w", errUnstable)
		}
		return fileState{}, errors.New("ожидался обычный файл")
	}
	if expectedSize >= 0 && before.Size() != expectedSize {
		return fileState{}, errUnstable
	}
	if err := checkFileSize(name, before.Size()); err != nil {
		return fileState{}, err
	}
	if destination == io.Discard {
		destination = nil
	}
	file, err := projectindex.ReadObserved(ctx, root, name, before, make([]byte, 32<<10), destination)
	if err != nil {
		return fileState{}, err
	}
	return fileState{Size: file.Size, Mtime: file.MtimeNS, Hash: file.SHA256, Stamp: file.Stamp}, nil
}

func compressFile(ctx context.Context, root *os.Root, change batchChange) ([]byte, error) {
	var buffer bytes.Buffer
	encoder, err := uploadEncoder(&buffer)
	if err != nil {
		return nil, err
	}
	if err := errors.Join(writeUploadFile(ctx, root, change, encoder), encoder.Close()); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

func uploadEncoder(w io.Writer) (*zstd.Encoder, error) {
	return zstd.NewWriter(w, zstd.WithEncoderConcurrency(1),
		zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithWindowSize(1<<20), zstd.WithZeroFrames(true))
}

func writeUploadFile(ctx context.Context, root *os.Root, change batchChange, w io.Writer) error {
	actual, err := readStableSize(ctx, root, change.Path, change.Size, w)
	if err != nil {
		return err
	}
	if actual.Size != change.Size || actual.Hash != change.SHA256 {
		return errUnstable
	}
	return nil
}

func relativeEvent(folder, name string) string {
	rel, err := filepath.Rel(folder, name)
	if err != nil {
		return ""
	}
	rel = filepath.ToSlash(rel)
	if !fs.ValidPath(rel) {
		return ""
	}
	if edtDescriptor(rel) || rel == ".settings" {
		return rel
	}
	for _, part := range strings.Split(rel, "/") {
		if rel != "." && skipDirectory(part) {
			return ""
		}
	}
	return rel
}
