//go:build !windows

package projectindex

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/fsnotify/fsnotify"
)

func WatchTree(context.Context, string, func(string, bool), func(error, bool)) (func(), error) {
	return nil, errors.ErrUnsupported
}

func newScanWatch(ctx context.Context, cancel context.CancelCauseFunc, root *os.Root, folder, _ string, exclude func(string) bool) (*scanWatch, error) {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case event, open := <-watcher.Events:
				if !open {
					return
				}
				name, err := filepath.Rel(folder, event.Name)
				if err == nil {
					err = changedDuringScan(root, filepath.ToSlash(name), event.Op == fsnotify.Write, exclude)
				}
				if err != nil {
					cancel(err)
					return
				}
			case err, open := <-watcher.Errors:
				if open {
					if errors.Is(err, fsnotify.ErrEventOverflow) {
						err = fmt.Errorf("%w: %w", errProjectChanged, err)
					}
					cancel(err)
				}
				return
			}
		}
	}()
	return &scanWatch{
		register: func(name string) error {
			return watcher.Add(filepath.Join(folder, filepath.FromSlash(name)))
		},
		close: func() {
			watcher.Close()
			<-done
		},
	}, nil
}
