package syncclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"bsl-sync-client/projectindex"
	"github.com/klauspost/compress/zstd"
)

var (
	ErrFolderNotFound = errors.New("Каталог репозитория не найден")
	errUnstable       = errors.New("файл изменился во время чтения")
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
	return fileLimit(name) != 0 && !strings.HasPrefix(path.Base(name), ".")
}

func scanFolder(ctx context.Context, root *os.Root) (map[string]fileState, map[string]bool, error) {
	return scanFolderUsing(ctx, root, nil)
}

func scanFolderUsing(ctx context.Context, root *os.Root, known map[string]projectindex.File) (map[string]fileState, map[string]bool, error) {
	files := make(map[string]fileState)
	dirs := map[string]bool{".": true}
	folded := make(map[string]string)
	err := fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if name == "." {
			return nil
		}
		if skipDirectory(path.Base(name)) {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%s: папка содержит ссылку, сверка остановлена", name)
		}
		if entry.IsDir() || selectedFile(name) {
			upper := strings.ToUpper(name)
			if prev := folded[upper]; prev != "" && prev != name {
				return fmt.Errorf("%s: совпадение путей без учёта регистра", name)
			}
			folded[upper] = name
		}
		if entry.IsDir() {
			dirs[name] = true
			return nil
		}
		if !selectedFile(name) {
			return nil
		}
		if cached, ok := known[name]; ok && validFilePath(name) && fileDigest.MatchString(cached.SHA256) && cached.Size <= fileLimit(name) && cached.Matches(root, name) {
			files[name] = fileState{Size: cached.Size, Mtime: cached.MtimeNS, Hash: cached.SHA256}
			return nil
		}
		file, err := readStable(ctx, root, name, io.Discard)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		files[name] = file
		return nil
	})
	return files, dirs, err
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(b)
}

func readStable(ctx context.Context, root *os.Root, name string, destination io.Writer) (fileState, error) {
	if !validFilePath(name) {
		return fileState{}, errors.New("имя файла не поддерживается")
	}
	before, err := root.Lstat(name)
	if err != nil {
		return fileState{}, err
	}
	if !before.Mode().IsRegular() {
		return fileState{}, errors.New("ожидался обычный файл")
	}
	if limit := fileLimit(name); before.Size() > limit {
		return fileState{}, fmt.Errorf("файл превышает лимит %d байт (%.2f МиБ)", limit, float64(limit)/(1<<20))
	}
	file, err := root.Open(name)
	if err != nil {
		return fileState{}, err
	}
	defer file.Close()
	initial, err := file.Stat()
	if err != nil || !sameVersion(before, initial) {
		return fileState{}, errUnstable
	}
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(hash, destination), io.LimitReader(contextReader{ctx, file}, before.Size()+1))
	if err != nil {
		return fileState{}, err
	}
	after, err := root.Lstat(name)
	if err != nil || n != before.Size() || !sameVersion(before, after) {
		return fileState{}, errUnstable
	}
	return fileState{n, after.ModTime().UnixNano(), hex.EncodeToString(hash.Sum(nil))}, nil
}

func sameVersion(a, b fs.FileInfo) bool {
	return b.Mode().IsRegular() && os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

func compressFile(ctx context.Context, root *os.Root, change batchChange) ([]byte, error) {
	var buffer bytes.Buffer
	encoder, err := zstd.NewWriter(&buffer, zstd.WithEncoderConcurrency(1),
		zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithWindowSize(1<<20), zstd.WithZeroFrames(true))
	if err != nil {
		return nil, err
	}
	actual, readErr := readStable(ctx, root, change.Path, encoder)
	if err := errors.Join(readErr, encoder.Close()); err != nil {
		return nil, err
	}
	if actual.Size != change.Size || actual.Hash != change.SHA256 {
		return nil, errUnstable
	}
	return buffer.Bytes(), nil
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
	for _, part := range strings.Split(rel, "/") {
		if rel != "." && skipDirectory(part) {
			return ""
		}
	}
	return rel
}
