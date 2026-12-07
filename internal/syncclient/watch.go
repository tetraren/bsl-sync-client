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

func (e *Engine) watchProject(ctx context.Context, project Project, notes *changesSeen, lost chan<- struct{}) (*fsnotify.Watcher, func(), bool) {
	onError := func(err error) {
		e.logFailure(project.Name, "Ошибка наблюдения за папкой", err)
	}
	stop, err := projectindex.WatchTree(ctx, project.Folder, func(name string, modified bool) {
		if project.IsPlatformHelp() {
			if IsPlatformHelpFile(name) {
				notes.mark(name)
			}
			return
		}
		for part := range strings.SplitSeq(name, "/") {
			if skipDirectory(part) && !edtDescriptor(name) && name != ".settings" {
				return
			}
		}
		// Directory timestamp notifications can follow a normal file write.
		// For non-source paths leave creates, renames and removals visible.
		if !modified || selectedFile(name) {
			notes.mark(name)
		}
	}, func(err error, terminal bool) {
		notes.mark("")
		if ctx.Err() != nil {
			return
		}
		onError(err)
		if terminal {
			select {
			case lost <- struct{}{}:
			default:
			}
		}
	})
	if err == nil {
		return nil, stop, true
	}
	if !errors.Is(err, errors.ErrUnsupported) && !errors.Is(err, fs.ErrNotExist) {
		onError(err)
	}
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		onError(err)
		notes.mark("")
		return nil, func() {}, false
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		notes.listen(watcher, project.Folder, onError)
	}()
	if err := watcher.Add(project.Folder); err != nil {
		onError(err)
	}
	return watcher, func() { _ = watcher.Close(); <-done }, false
}

type changesSeen struct {
	wake       chan struct{}
	mu         sync.Mutex
	paths      map[string]bool
	first      time.Time
	full       bool
	invalidate func() error
	writeErr   error
}

func (s *changesSeen) retryInvalidation() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writeErr != nil {
		s.writeErr = s.invalidate()
	}
}

func newChangesSeen() *changesSeen { return &changesSeen{wake: make(chan struct{}, 1)} }

func (s *changesSeen) mark(name string) {
	s.mu.Lock()
	if s.first.IsZero() {
		s.first = time.Now()
		if s.invalidate != nil {
			s.writeErr = s.invalidate()
		}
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

// The watcher and the reader use the same lock ordering. The epoch returned
// here covers precisely the notifications removed from the queue.
func (s *changesSeen) take(ctx context.Context, db *Database, id string) (localIndexState, map[string]bool, bool, error) {
	if s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.writeErr != nil {
			if s.writeErr = s.invalidate(); s.writeErr != nil {
				return localIndexState{}, nil, false, s.writeErr
			}
		}
	}
	state, err := db.indexState(ctx, id)
	if err != nil || s == nil {
		return state, nil, false, err
	}
	paths, full := s.drainLocked()
	return state, paths, full, nil
}

func (s *changesSeen) drainLocked() (map[string]bool, bool) {
	paths, full := s.paths, s.full
	s.paths, s.full, s.first = nil, false, time.Time{}
	return paths, full
}

func (s *changesSeen) listen(watcher *fsnotify.Watcher, folder string, onError func(error)) {
	for {
		select {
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

func needsFullScan(root fs.FS, names, dirs map[string]bool) bool {
	for name := range names {
		if dirs[name] {
			return true
		}
		info, err := fs.Stat(root, name)
		if err == nil && info.IsDir() {
			return true
		}
	}
	return false
}
