package projectindex

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"sync"
	"sync/atomic"
)

// Outstanding jobs keep their parent open after the walker leaves it. The
// bounded jobs queue limits these handles in addition to the active branches.
type scanDirectory struct {
	root *os.Root
	refs atomic.Int32
}

func (d *scanDirectory) release() {
	if d.refs.Add(-1) == 0 {
		d.root.Close()
	}
}

func scanFiles(ctx context.Context, root *os.Root, watch *scanWatch, exclude func(string) bool, workers int, record func(string, File) error) error {
	return ScanTree(ctx, root, workers, ScanTreeOptions{
		Skip: exclude, Directory: watch.addDirectory,
	}, record)
}

// ScanTreeOptions customizes the shared handle-relative traversal. Read runs in
// the bounded pool and receives the open parent and the metadata from ReadDir.
type ScanTreeOptions struct {
	Skip      func(string) bool
	Directory func(string) error
	Select    func(string) bool
	Read      func(context.Context, *os.Root, string, string, fs.FileInfo, []byte) (File, error)
	// DirectoryWorkers bounds active branches. Zero or one walks sequentially.
	// Directory callbacks remain serialized when multiple branches are active.
	DirectoryWorkers int
}

func ScanTree(ctx context.Context, root *os.Root, workers int, options ScanTreeOptions, record func(string, File) error) error {
	if workers < 1 {
		return errors.New("требуется хотя бы один обработчик индекса")
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	type job struct {
		dir  *scanDirectory
		name string
		leaf string
		info fs.FileInfo
	}
	type observation struct {
		name string
		file File
	}
	jobs := make(chan job, workers*2)
	results := make(chan observation, workers*2)
	var group sync.WaitGroup
	group.Go(func() {
		defer close(jobs)
		var branches sync.WaitGroup
		var directoryMu sync.Mutex
		var slots chan struct{}
		if options.DirectoryWorkers > 1 {
			slots = make(chan struct{}, options.DirectoryWorkers-1)
		}
		var walk func(*scanDirectory, string, fs.FileInfo) error
		walk = func(dir *scanDirectory, prefix string, listed fs.FileInfo) error {
			defer dir.release()
			if err := ctx.Err(); err != nil {
				return err
			}
			if options.Directory != nil {
				directoryMu.Lock()
				err := options.Directory(prefix)
				directoryMu.Unlock()
				if err != nil {
					return err
				}
			}
			entries, err := readScanDirectory(dir.root, listed)
			if err != nil {
				return fmt.Errorf("каталог %q: %w", prefix, err)
			}
			// Colliding paths first differ at two siblings.
			folded := make(map[string]string)
			for _, entry := range entries {
				if err := ctx.Err(); err != nil {
					return err
				}
				name := prefix + entry.Name()
				if options.Skip != nil && options.Skip(name) {
					continue
				}
				info, err := entry.Info()
				if err != nil {
					return err
				}
				if isLink(info) {
					return fmt.Errorf("ссылка в проекте: %s", name)
				}
				if !info.IsDir() && options.Select != nil && !options.Select(name) {
					continue
				}
				key := strings.ToUpper(entry.Name())
				if other, ok := folded[key]; ok {
					return fmt.Errorf("совпадение имён %s и %s", name, other)
				}
				folded[key] = name
				if info.IsDir() {
					subroot, err := dir.root.OpenRoot(entry.Name())
					if err != nil {
						return fmt.Errorf("%s: %w", name, err)
					}
					sub := &scanDirectory{root: subroot}
					sub.refs.Store(1)
					select {
					case slots <- struct{}{}:
						branches.Go(func() {
							defer func() { <-slots }()
							if err := walk(sub, name+"/", info); err != nil {
								cancel(err)
							}
						})
					default:
						// Continue on this branch when all slots are busy.
						if err := walk(sub, name+"/", info); err != nil {
							return err
						}
					}
					continue
				}
				if !info.Mode().IsRegular() {
					return fmt.Errorf("ожидался обычный файл: %s", name)
				}
				dir.refs.Add(1)
				select {
				case jobs <- job{dir, name, entry.Name(), info}:
				case <-ctx.Done():
					dir.release()
					return ctx.Err()
				}
			}
			return nil
		}
		top := &scanDirectory{root: root}
		top.refs.Store(2) // One borrowed reference stays with reindexOnce.
		if err := walk(top, "", nil); err != nil {
			cancel(err)
		}
		branches.Wait()
	})
	for range workers {
		group.Go(func() {
			buffer := make([]byte, 256<<10)
			for next := range jobs {
				if ctx.Err() != nil {
					next.dir.release()
					continue
				}
				var file File
				var err error
				if options.Read != nil {
					file, err = options.Read(ctx, next.dir.root, next.leaf, next.name, next.info, buffer)
				} else {
					file, err = readFile(ctx, next.dir.root, next.leaf, next.info, buffer)
				}
				next.dir.release()
				if err != nil {
					cancel(fmt.Errorf("%s: %w", next.name, err))
					continue
				}
				select {
				case results <- observation{next.name, file}:
				case <-ctx.Done():
				}
			}
		})
	}
	go func() {
		group.Wait()
		close(results)
	}()
	for result := range results {
		if ctx.Err() == nil {
			if err := record(result.name, result.file); err != nil {
				cancel(err)
			}
		}
	}
	return context.Cause(ctx)
}

func readScanDirectory(dir *os.Root, listed fs.FileInfo) ([]os.DirEntry, error) {
	f, err := dir.Open(".")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if listed != nil {
		opened, err := f.Stat()
		if err != nil {
			return nil, err
		}
		if !opened.IsDir() || isLink(opened) || !os.SameFile(listed, opened) {
			return nil, errProjectChanged
		}
	}
	return f.ReadDir(-1)
}
