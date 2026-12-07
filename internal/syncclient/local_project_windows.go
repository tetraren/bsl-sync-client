package syncclient

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"bsl-sync-client/projectindex"
)

const (
	localPollInterval       = 2 * time.Second
	localActivePollInterval = 1 * time.Second
	localDebounce           = 500 * time.Millisecond
)

// WatchLocalProject subscribes before registering. The analyzer verifies the
// tree on each new session and after a gap in notifications.
func (r *LocalRuntime) WatchLocalProject(ctx context.Context, p Project, fullChecks <-chan struct{}, report func(ProjectStatus)) {
	notes := newChangesSeen()
	terminal := make(chan struct{}, 1)
	var closeWatch func()
	defer func() {
		if closeWatch != nil {
			closeWatch()
		}
	}()
	tick := time.NewTicker(localDebounce)
	defer tick.Stop()

	var last ProjectStatus
	publish := func(status ProjectStatus) {
		if ctx.Err() == nil && (status != last || status.State == "indexing") {
			last = status
			report(status)
		}
	}
	unavailable := func(err error) {
		publish(ProjectStatus{State: "unavailable", Message: err.Error()})
	}
	indexing := ProjectStatus{State: "indexing"}
	publish(indexing)

	var rootID, rootPath string
	var nextPoll, nextRoot, retryAt time.Time
	registered := false
	for ctx.Err() == nil {
		now := time.Now()
		if !now.Before(nextRoot) {
			nextRoot = now.Add(localPollInterval)
			canonical, id, err := localFolderIdentity(p.Folder)
			if closeWatch != nil && (err != nil || id != rootID || !strings.EqualFold(canonical, rootPath)) {
				closeWatch()
				closeWatch = nil
			}
			if err == nil && closeWatch == nil {
				closeWatch, err = projectindex.WatchTree(ctx, canonical, func(name string, modified bool) {
					if p.IsPlatformHelp() {
						if IsPlatformHelpFile(name) {
							notes.mark(name)
						}
						return
					}
					if changed, keep := localChangedPath(name, modified); keep {
						notes.mark(changed)
					}
				}, func(_ error, failed bool) {
					notes.mark("")
					if failed {
						select {
						case terminal <- struct{}{}:
						default:
						}
					}
				})
				if err != nil {
					err = fmt.Errorf("не удалось начать наблюдение за исходниками: %w", err)
				} else {
					rootID, rootPath, registered, retryAt = id, canonical, false, time.Time{}
					// PutProject triggers the initial full build in Hub; do not enqueue a redundant RefreshProject right after it.
					notes.localRefresh()
					publish(indexing)
				}
			}
			if err != nil {
				unavailable(err)
			}
		}

		if closeWatch != nil && !now.Before(retryAt) {
			var err error
			if !registered {
				err = r.PutProject(ctx, p.LocalProjectID, p.Name, rootPath, p.Kind)
				registered = err == nil
				if registered {
					nextPoll = now.Add(300 * time.Millisecond)
				}
			}
			if err == nil {
				if delay, pending := notes.delay(localDebounce); pending {
					if delay == 0 {
						err = r.RefreshProject(ctx, p.LocalProjectID, notes.localRefresh())
						if err == nil {
							nextPoll = now.Add(300 * time.Millisecond)
							publish(indexing)
						}
					}
				} else if !now.Before(nextPoll) {
					var status ProjectStatus
					status, err = r.GetProject(ctx, p.LocalProjectID)
					if err == nil {
						if status.State == "indexing" {
							nextPoll = now.Add(localActivePollInterval)
						} else {
							nextPoll = now.Add(localPollInterval)
						}
						publish(status)
					}
				}
			}
			if err != nil {
				// A lost response can conceal an accepted update. Reconcile
				// against disk, including edits that arrived while it ran.
				notes.mark("")
				retryAt = now.Add(localPollInterval)
				if errors.Is(err, ErrLocalProjectMissing) {
					registered = false
				}
				unavailable(err)
			}
		}

		select {
		case <-ctx.Done():
		case <-tick.C:
		case <-fullChecks:
			notes.mark("")
			nextRoot, retryAt = time.Time{}, time.Time{}
		case <-terminal:
			if closeWatch != nil {
				closeWatch()
				closeWatch = nil
			}
			nextRoot = time.Time{}
		}
	}
}

func localFolderIdentity(folder string) (string, string, error) {
	if err := CheckFolder(folder); err != nil {
		return "", "", err
	}
	resolved, err := ResolveWindowsPath(folder)
	if err != nil {
		return "", "", err
	}
	root, err := filepath.Abs(resolved)
	if err != nil {
		return "", "", err
	}
	handle, id, err := openFolder(root, projectindex.FolderID)
	if err != nil {
		return "", "", err
	}
	handle.Close()
	return root, id, nil
}

func (s *changesSeen) localRefresh() RefreshRequest {
	s.mu.Lock()
	paths, full := s.drainLocked()
	s.mu.Unlock()
	if full || len(paths) > 256 {
		return RefreshRequest{Full: true}
	}
	return RefreshRequest{Paths: slices.Sorted(maps.Keys(paths))}
}

func localChangedPath(name string, modified bool) (string, bool) {
	lower := strings.ToLower(name)
	switch lower {
	case ".git", ".git/head", ".git/index":
		return "", true
	}
	for part := range strings.SplitSeq(lower, "/") {
		if part == ".git" || part == "bsl-sync-data" || strings.HasPrefix(part, ".bslunpack-tmp-") {
			return "", false
		}
	}
	switch base := path.Base(lower); base {
	case ".bsl-language-server.json", "lib.config", "parentconfigurations.bin":
		return "", true
	default:
		// The analyzer sees OneScript and local metadata that the remote
		// transport does not upload.
		ext := path.Ext(base)
		if selectedFile(name) || ext == ".os" || ext == ".json" || ext == ".mdo" || ext == ".xml" || ext == ".form" || ext == ".dcss" {
			return name, true
		}
		// Ignore unrelated regular files (e.g. .txt, .tmp, .png, .md) so dropping
		// non-1C files into the workspace never triggers a full reindex.
		if ext != "" {
			return "", false
		}
	}
	// Removing or renaming an entire directory need not report any
	// children. A full reconciliation handles that case.
	return "", !modified
}
