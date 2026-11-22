package syncclient

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"bsl-sync-client/projectindex"
	"github.com/fsnotify/fsnotify"
)

func (e *Engine) watchProject(ctx context.Context, project Project, notes *changesSeen, lost chan<- struct{}) (*fsnotify.Watcher, func()) {
	onError := func(err error) {
		e.logFailure(project.Name, "Ошибка наблюдения за папкой", err)
	}
	stop, err := projectindex.WatchTree(ctx, project.Folder, func(name string, modified bool) {
		for part := range strings.SplitSeq(name, "/") {
			if skipDirectory(part) {
				return
			}
		}
		// Directory timestamp notifications can follow a normal file write.
		// For non-source paths leave creates, renames and removals visible.
		if !modified || selectedFile(name) {
			notes.mark(name)
		}
	}, func(err error, terminal bool) {
		if ctx.Err() != nil {
			return
		}
		onError(err)
		notes.mark("")
		if terminal {
			select {
			case lost <- struct{}{}:
			default:
			}
		}
	})
	if err == nil {
		return nil, stop
	}
	if !errors.Is(err, errors.ErrUnsupported) && !errors.Is(err, fs.ErrNotExist) {
		onError(err)
	}
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		onError(err)
		return nil, func() {}
	}
	go notes.listen(ctx, watcher, project.Folder, onError)
	if err := watcher.Add(project.Folder); err != nil {
		onError(err)
	}
	return watcher, func() { _ = watcher.Close() }
}

type changesSeen struct {
	wake  chan struct{}
	mu    sync.Mutex
	paths map[string]bool
	first time.Time
	full  bool
}

func newChangesSeen() *changesSeen { return &changesSeen{wake: make(chan struct{}, 1)} }

func (s *changesSeen) mark(name string) {
	s.mu.Lock()
	if s.first.IsZero() {
		s.first = time.Now()
	}
	if name == "" || len(s.paths) >= 2048 {
		s.full, s.paths = true, nil
	}
	if !s.full {
		if s.paths == nil {
			s.paths = make(map[string]bool)
		}
		s.paths[name] = true
	}
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *changesSeen) delay(interval time.Duration) (time.Duration, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.first.IsZero() {
		return 0, false
	}
	return max(0, time.Until(s.first.Add(interval))), true
}

func (s *changesSeen) take() (map[string]bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	paths, full := s.paths, s.full
	s.paths, s.full, s.first = nil, false, time.Time{}
	return paths, full
}

func (s *changesSeen) listen(ctx context.Context, watcher *fsnotify.Watcher, folder string, onError func(error)) {
	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-watcher.Events:
			if !ok {
				return
			}
			if name := relativeEvent(folder, event.Name); name != "" {
				s.mark(name)
			}
		case err, ok := <-watcher.Errors:
			if !ok {
				return
			}
			onError(err)
			s.mark("")
		}
	}
}

func watchDirectories(w *fsnotify.Watcher, root string, dirs map[string]bool, onError func(error)) bool {
	if w == nil {
		return false
	}
	found := make(map[string]bool)
	for _, watched := range w.WatchList() {
		rel := relativeEvent(root, watched)
		if dirs[rel] {
			found[rel] = true
		} else {
			_ = w.Remove(watched)
		}
	}
	added := false
	for dir := range dirs {
		if found[dir] {
			continue
		}
		if err := w.AddWith(filepath.Join(root, filepath.FromSlash(dir)), fsnotify.WithBufferSize(64<<10)); err != nil {
			onError(err)
			continue
		}
		added = true
	}
	return added
}

func needsFullScan(root fs.FS, names, dirs map[string]bool, files map[string]fileState) bool {
	for name := range names {
		if dirs[name] {
			return true
		}
		info, err := fs.Stat(root, name)
		if err == nil && info.IsDir() {
			return true
		}
		if err != nil && (files[name].Hash != "" || selectedFile(name)) {
			return true
		}
	}
	return false
}
