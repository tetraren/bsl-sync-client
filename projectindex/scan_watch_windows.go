package projectindex

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"golang.org/x/sys/windows"
)

type recursiveScanWatch struct {
	operation windows.Overlapped
	buffer    [64 << 10]byte // Immediately after the aligned OVERLAPPED.
	pin       runtime.Pinner

	folder, ready, stop windows.Handle
	mu                  sync.Mutex
	pending             bool
	done                chan struct{}
	ctx                 context.Context
	visit               func(string, uint32) error
	failed              func(error)
	overflow            func(error) bool
}

func newScanWatch(ctx context.Context, cancel context.CancelCauseFunc, root *os.Root, folder, rootID string, exclude func(string) bool) (*scanWatch, error) {
	w, err := openRecursiveWatch(ctx, folder, rootID, func(name string, action uint32) error {
		return changedDuringScan(root, name, action == windows.FILE_ACTION_MODIFIED, exclude)
	}, func(err error) { cancel(err) }, nil)
	if err != nil {
		return nil, err
	}
	return &scanWatch{drain: w.check, close: w.close}, nil
}

// WatchTree reports project-relative paths from a single Windows subscription.
// Terminal failures require a new subscription. Buffer overflow is reported
// separately and rearmed so events during reconciliation remain visible.
func WatchTree(ctx context.Context, folder string, visit func(string, bool), lost func(error, bool)) (func(), error) {
	root, err := os.OpenRoot(folder)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	id, err := FolderID(root)
	if err != nil {
		return nil, err
	}
	w, err := openRecursiveWatch(ctx, folder, id, func(name string, action uint32) error {
		visit(name, action == windows.FILE_ACTION_MODIFIED)
		return nil
	}, func(err error) { lost(err, true) }, func(err error) bool {
		lost(err, false)
		return true
	})
	if err != nil {
		return nil, err
	}
	return w.close, nil
}

func openRecursiveWatch(ctx context.Context, folder, rootID string, visit func(string, uint32) error,
	failed func(error), overflow func(error) bool) (*recursiveScanWatch, error) {
	native := folder
	if !strings.HasPrefix(native, `\\?\`) && !strings.HasPrefix(native, `\\.\`) {
		if tail, unc := strings.CutPrefix(native, `\\`); unc {
			native = `\\?\UNC\` + tail
		} else {
			native = `\\?\` + native
		}
	}
	name, err := windows.UTF16PtrFromString(native)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(name, windows.FILE_LIST_DIRECTORY,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_OVERLAPPED, 0)
	if err != nil {
		return nil, err
	}
	w := &recursiveScanWatch{folder: handle, done: make(chan struct{}), ctx: ctx, visit: visit, failed: failed, overflow: overflow}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		w.closeHandles()
		return nil, err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || windowsFolderID(info) != rootID {
		w.closeHandles()
		return nil, errProjectChanged
	}
	w.ready, err = windows.CreateEvent(nil, 1, 0, nil)
	if err == nil {
		w.stop, err = windows.CreateEvent(nil, 1, 0, nil)
	}
	if err != nil {
		w.closeHandles()
		return nil, err
	}
	w.pin.Pin(&w.operation)
	w.pin.Pin(&w.buffer[0])
	if err := w.arm(); err != nil {
		w.pin.Unpin()
		w.closeHandles()
		return nil, err
	}
	go w.wait()
	return w, nil
}

func (w *recursiveScanWatch) arm() error {
	const mask = windows.FILE_NOTIFY_CHANGE_FILE_NAME | windows.FILE_NOTIFY_CHANGE_DIR_NAME |
		windows.FILE_NOTIFY_CHANGE_ATTRIBUTES | windows.FILE_NOTIFY_CHANGE_SIZE |
		windows.FILE_NOTIFY_CHANGE_LAST_WRITE | windows.FILE_NOTIFY_CHANGE_CREATION
	w.operation = windows.Overlapped{HEvent: w.ready}
	if err := windows.ResetEvent(w.ready); err != nil {
		return err
	}
	err := windows.ReadDirectoryChanges(w.folder, &w.buffer[0], uint32(len(w.buffer)), true, mask, nil, &w.operation, 0)
	if err != nil && !errors.Is(err, windows.ERROR_IO_PENDING) {
		return err
	}
	w.pending = true
	return nil
}

func (w *recursiveScanWatch) wait() {
	defer close(w.done)
	handles := []windows.Handle{w.stop, w.ready}
	for {
		result, err := windows.WaitForMultipleObjects(handles, false, windows.INFINITE)
		if err != nil {
			w.failed(fmt.Errorf("потеря наблюдения за проектом: %w", err))
			return
		}
		if result == windows.WAIT_OBJECT_0 || w.check() != nil {
			return
		}
	}
}

// The waiting goroutine and the publication check share the same request.
// Only its owner under mu may process a completion and arm the next read.
func (w *recursiveScanWatch) check() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	for w.ctx.Err() == nil && w.pending {
		var count uint32
		err := windows.GetOverlappedResult(w.folder, &w.operation, &count, false)
		if errors.Is(err, windows.ERROR_IO_INCOMPLETE) {
			break
		}
		w.pending = false
		switch {
		case errors.Is(err, windows.ERROR_NOTIFY_ENUM_DIR) || err == nil && count == 0:
			err = fmt.Errorf("%w: переполнен буфер наблюдения", errProjectChanged)
			if w.overflow != nil && w.overflow(err) {
				err = w.arm()
			}
		case err != nil:
			err = fmt.Errorf("потеря наблюдения за проектом: %w", err)
		case count > uint32(len(w.buffer)):
			err = errors.New("повреждено уведомление Windows")
		default:
			err = scanNotifications(w.buffer[:count], w.visit)
			if err == nil {
				err = w.arm()
			}
		}
		if err != nil {
			w.failed(err)
			return err
		}
	}
	return context.Cause(w.ctx)
}

func (w *recursiveScanWatch) close() {
	windows.SetEvent(w.stop)
	<-w.done
	if w.pending {
		windows.CancelIoEx(w.folder, &w.operation)
		var count uint32
		err := windows.GetOverlappedResult(w.folder, &w.operation, &count, true)
		// A client notification can complete just before cancellation while the
		// waiter is stopping. Deliver it before releasing the durable index.
		if w.overflow != nil && !errors.Is(err, windows.ERROR_OPERATION_ABORTED) {
			if err == nil && count > 0 && count <= uint32(len(w.buffer)) {
				err = scanNotifications(w.buffer[:count], w.visit)
			} else if err == nil {
				err = windows.ERROR_NOTIFY_ENUM_DIR
			}
			if err != nil {
				w.overflow(err)
			}
		}
	}
	w.pin.Unpin()
	w.closeHandles()
}

func (w *recursiveScanWatch) closeHandles() {
	for _, handle := range []windows.Handle{w.folder, w.ready, w.stop} {
		if handle != 0 {
			windows.CloseHandle(handle)
		}
	}
}

func scanNotifications(buf []byte, visit func(string, uint32) error) error {
	const header = 12 // NextEntryOffset, Action, FileNameLength.
	invalid := errors.New("повреждено уведомление Windows")
	for {
		if len(buf) < header {
			return invalid
		}
		next, action, size := binary.LittleEndian.Uint32(buf), binary.LittleEndian.Uint32(buf[4:]), binary.LittleEndian.Uint32(buf[8:])
		if size == 0 || size%2 != 0 || size > uint32(len(buf)-header) ||
			next != 0 && (next < header+size || next%4 != 0 || next > uint32(len(buf)-header)) ||
			action < windows.FILE_ACTION_ADDED || action > windows.FILE_ACTION_RENAMED_NEW_NAME {
			return invalid
		}
		name := make([]uint16, size/2)
		for i := range name {
			name[i] = binary.LittleEndian.Uint16(buf[header+i*2:])
			if name[i] == 0 {
				return invalid
			}
		}
		path := filepath.ToSlash(windows.UTF16ToString(name))
		if path == "." || !fs.ValidPath(path) || !filepath.IsLocal(path) {
			return invalid
		}
		if err := visit(path, action); err != nil {
			return err
		}
		if next == 0 {
			return nil
		}
		buf = buf[next:]
	}
}
