package syncclient

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"bsl-sync-client/projectindex"
	"github.com/fsnotify/fsnotify"
)

type Progress struct {
	Message             string
	Revision            int64
	IndexState          string
	IndexedAt           *time.Time
	IndexingStartedAt   *time.Time
	LastBuildKind       string
	LastBuildDurationMs int64
	Documents           int
	DocumentsRead       int
	ProgressStage       string
	ProgressCurrent     int
	ProgressTotal       int
	Indexing            bool
	DeleteCount         int
	Confirmation        string
	LoginRequired       bool
	FolderMissing       bool
	FolderReplaced      bool
	indexError          string
}

type Check struct{ Confirm string }

type Engine struct {
	config   Config
	hub      api
	db       *Database
	identify folderIDFunc
	uploads  chan struct{}
	logger   *slog.Logger
}

func NewEngine(config Config, db *Database, oauth *OAuth, identify func(*os.Root) (string, error), logger *slog.Logger) *Engine {
	return &Engine{
		config: config, hub: api{config.Hub, newHTTP(55 * time.Second), oauth}, db: db,
		identify: identify, uploads: make(chan struct{}, 2), logger: logger,
	}
}

func (e *Engine) logFailure(project, operation string, err error) {
	if e.logger == nil {
		return
	}
	var upstream *apiError
	if errors.As(err, &upstream) {
		// Response bodies are untrusted and may contain sensitive data.
		e.logger.Error(operation, "project", project, "status", upstream.code)
		return
	}
	e.logger.Error(operation, "project", project, "error", err)
}

type scanState struct {
	localOnly           bool
	notes               *changesSeen
	lastFailureID       int64
	files               map[string]fileState
	dirs                map[string]bool
	rootID              string
	missing             string
	since               time.Time
	remote              status
	binding             *repositoryState
	dirty               map[string]bool
	compareAll, startup bool
}

func (e *Engine) projectChanges(ctx context.Context, project Project) *changesSeen {
	notes := newChangesSeen()
	id := bindingID(e.config, project)
	notes.invalidate = func() error {
		err := e.db.invalidateIndex(context.WithoutCancel(ctx), id, false)
		if err != nil {
			e.logFailure(project.Name, "Не удалось отметить изменения локального индекса", err)
		}
		return err
	}
	return notes
}

// WatchPaused keeps edits visible while exchange is paused. The first event
// invalidates the saved manifest until verification or resume.
func (e *Engine) WatchPaused(ctx context.Context, project Project) {
	notes := e.projectChanges(ctx, project)
	_, stop, recursive := e.watchProject(ctx, project, notes, make(chan struct{}, 1))
	if !recursive {
		// Without a subtree subscription we cannot account for nested edits.
		notes.mark("")
	}
	<-ctx.Done()
	stop()
	notes.retryInvalidation()
}

// VerifyLocalIndex completes a durable full-check request for an inactive client.
func (e *Engine) VerifyLocalIndex(ctx context.Context, project Project) (int, error) {
	notes := e.projectChanges(ctx, project)
	watcher, stop, _ := e.watchProject(ctx, project, notes, make(chan struct{}, 1))
	defer func() {
		stop()
		notes.retryInvalidation()
	}()
	cache := scanState{notes: notes, localOnly: true}
	_, _, _, err := e.cycle(ctx, project, &cache, watcher, nil, false, "", nil, nil)
	return len(cache.files), err
}

func (e *Engine) RunProject(ctx context.Context, project Project, checks <-chan Check, report func(Progress), event func(time.Time, string)) {
	emit := func(message string, args ...any) {
		if event != nil {
			event(time.Now(), fmt.Sprintf(message, args...))
		}
	}
	notes := e.projectChanges(ctx, project)
	watchLost := make(chan struct{}, 1)
	watcher, closeWatch, recursive := e.watchProject(ctx, project, notes, watchLost)
	defer func() {
		closeWatch()
		notes.retryInvalidation()
	}()
	interval := e.config.CheckInterval()
	periodic := time.NewTicker(max(2*time.Minute, interval))
	defer periodic.Stop()
	indexPoll := time.NewTicker(interval)
	defer indexPoll.Stop()
	fastPoll := time.NewTicker(time.Second)
	defer fastPoll.Stop()
	timer := time.NewTimer(0)
	defer timer.Stop()
	due := timer.C
	schedule := func(delay time.Duration) {
		timer.Reset(delay)
		due = timer.C
	}
	cache := scanState{notes: notes}
	last := Progress{Message: "ожидание проверки"}
	lastError := ""
	lastStatusPoll := time.Now()
	var remoteIndexing bool
	var remoteIndexingRev int64
	var remoteIndexingStarted time.Time
	var lastReadyRev int64
	publish := func(next Progress, err error) {
		for _, f := range cache.remote.IndexFailures {
			if f.ID <= cache.lastFailureID {
				continue
			}
			cache.lastFailureID = f.ID
			detail := f.message()
			if event != nil {
				event(f.At.Local(), fmt.Sprintf("[%s] Сервер: ошибка индексации (%s)", project.Name, detail))
			}
			if e.logger != nil {
				e.logger.Error("Сбой индексации на BSL Hub", "project", project.Name, "revision", f.Revision, "id", f.ID, "detail", detail)
			}
		}
		if err != nil {
			next.Message = "ошибка: " + err.Error()
			next.LoginRequired = errors.Is(err, ErrLoginRequired)
			next.FolderMissing = errors.Is(err, ErrFolderNotFound)
			next.FolderReplaced = errors.Is(err, ErrFolderReplaced) || errors.Is(err, errFolderBound)
			if next.FolderMissing {
				next.DeleteCount, next.Confirmation = 0, ""
			}
			message := fmt.Sprintf("Ошибка [%s]: %s", project.Name, err.Error())
			if message != lastError {
				lastError = message
				e.logFailure(project.Name, "Ошибка синхронизации", err)
				emit("%s", message)
			}
		} else if next.indexError != "" {
			remoteIndexing = false
			message := fmt.Sprintf("[%s] Сервер: ошибка индексации (%s)", project.Name, next.indexError)
			if message != lastError {
				lastError = message
				if e.logger != nil {
					e.logger.Error("Ошибка индексации на BSL Hub", "project", project.Name, "revision", next.Revision, "detail", next.indexError)
				}
				emit("%s", message)
			}
		} else if next.IndexState == "pending" && next.Revision > 0 {
			if !remoteIndexing || next.Revision != remoteIndexingRev {
				remoteIndexing = true
				remoteIndexingRev = next.Revision
				remoteIndexingStarted = time.Now()
				if next.IndexingStartedAt != nil && !next.IndexingStartedAt.IsZero() {
					remoteIndexingStarted = next.IndexingStartedAt.Local()
				}
				emit("[%s] Сервер: начато индексирование", project.Name)
			}
		} else if next.IndexState == "ready" {
			lastError = ""
			if remoteIndexing && next.Revision > 0 {
				completedAt := time.Now()
				if next.IndexedAt != nil && !next.IndexedAt.IsZero() && !next.IndexedAt.Local().Before(remoteIndexingStarted) {
					completedAt = next.IndexedAt.Local()
				}
				var elapsed time.Duration
				if next.LastBuildDurationMs > 0 {
					elapsed = time.Duration(next.LastBuildDurationMs) * time.Millisecond
				} else {
					elapsed = completedAt.Sub(remoteIndexingStarted)
				}
				if event != nil {
					event(completedAt, formatRemoteReadyEvent(project.Name, next, elapsed, true))
				}
				remoteIndexing = false
				lastReadyRev = next.Revision
			} else if next.Revision > 0 {
				if lastReadyRev > 0 && next.Revision > lastReadyRev {
					completedAt := time.Now()
					if next.IndexedAt != nil && !next.IndexedAt.IsZero() {
						completedAt = next.IndexedAt.Local()
					}
					var elapsed time.Duration
					if next.LastBuildDurationMs > 0 {
						elapsed = time.Duration(next.LastBuildDurationMs) * time.Millisecond
					}
					if event != nil {
						event(completedAt, formatRemoteReadyEvent(project.Name, next, elapsed, elapsed > 0))
					}
				}
				lastReadyRev = next.Revision
			}
		}
		last = next
		report(next)
	}
	full, approval, failures := !recursive || e.config.VerifyOnStartup, "", 0
	for {
		select {
		case <-ctx.Done():
			return
		case command, ok := <-checks:
			if !ok {
				checks = nil
				continue
			}
			if command.Confirm != "" {
				approval = command.Confirm
			}
			schedule(0)
		case <-notes.wake:
			if delay, pending := notes.delay(interval); due == nil && pending {
				schedule(delay)
			}
		case <-watchLost:
			closeWatch()
			watcher, closeWatch, recursive = e.watchProject(ctx, project, notes, watchLost)
			full = true
			schedule(0)
		case <-periodic.C:
			if recursive {
				continue
			}
			full = true
			schedule(0)
		case now := <-fastPoll.C:
			if due != nil || !needsFastIndexPoll(cache.remote) {
				continue
			}
			lastStatusPoll = now
			next, err := e.pollIndex(ctx, project, &cache, last)
			if ctx.Err() != nil {
				return
			}
			publish(next, err)
		case now := <-indexPoll.C:
			checkReady := cache.remote.IndexState == "ready" && now.Sub(lastStatusPoll) >= max(2*time.Minute, interval)
			if due != nil || needsFastIndexPoll(cache.remote) || (!needsIndexStatus(cache.remote) && !checkReady) {
				continue
			}
			lastStatusPoll = now
			next, err := e.pollIndex(ctx, project, &cache, last)
			if ctx.Err() != nil {
				return
			}
			publish(next, err)
		case <-due:
			due = nil
			next, recheck, scanned, err := e.cycle(ctx, project, &cache, watcher, nil, full, approval, emit, report)
			if ctx.Err() != nil {
				return
			}
			publish(next, err)
			if err != nil {
				cache.binding = nil
				if !scanned {
					// Reload the durable generation on retry. An interrupted
					// notification batch is dirty; a transient guard error can
					// still reuse a previously completed manifest.
					cache.files = nil
				}
				folderMissing := errors.Is(err, ErrFolderNotFound)
				if folderMissing {
					approval, cache.missing = "", ""
				}
				full = (!scanned && full) || (!recursive && recheck) || errors.Is(err, errUnstable) || errors.Is(err, fs.ErrNotExist)
				failures++
				schedule(time.Duration(1<<min(failures, 5)) * time.Second)
				continue
			}
			failures, full = 0, false
			if recheck {
				full = watcher != nil
				schedule(2100 * time.Millisecond)
			} else {
				approval = ""
			}
		}
	}
}

func (e *Engine) cycle(ctx context.Context, project Project, cache *scanState, watcher *fsnotify.Watcher,
	touches map[string]bool, forceFull bool, approval string, emit func(string, ...any), report func(Progress)) (Progress, bool, bool, error) {
	release, guardErr := e.db.exchangeGuard(ctx)
	if guardErr != nil {
		return progressFrom(cache.remote), false, false, guardErr
	}
	defer release()
	id := bindingID(e.config, project)
	if cache.binding == nil {
		state, err := e.db.read(ctx, id)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return progressFrom(cache.remote), false, false, err
		}
		cache.binding = &state
	}
	state := cache.binding
	if cache.remote.Project == "" {
		if history := state.observed.IndexFailures; len(history) > 0 {
			cache.lastFailureID = history[len(history)-1].ID
		}
		if state.observed.Project == project.Name && state.observed.Owner == state.owner && state.observed.Revision == state.revision {
			cache.remote = state.observed
		} else {
			cache.remote = status{Project: project.Name, Owner: state.owner, Revision: state.revision}
			if state.revision > 0 {
				// Earlier builds may not have an index observation yet.
				cache.remote.IndexState = "unknown"
			}
		}
	}
	progress := progressFrom(cache.remote)
	showStage := func(active Progress, message string) {
		if report != nil && ctx.Err() == nil {
			active.Message = message
			report(active)
		}
	}
	root, rootID, err := openFolder(project.Folder, e.identify)
	if err != nil {
		return progress, false, false, err
	}
	defer root.Close()
	if (cache.rootID != "" && cache.rootID != rootID) || (project.FolderID != "" && project.FolderID != rootID) {
		return progress, false, false, ErrFolderReplaced
	}
	if state.rootID != "" && state.rootID != rootID && project.FolderID == "" {
		return progress, false, false, errFolderBound
	}
	index, events, overflow, err := cache.notes.take(ctx, e.db, id)
	if err != nil {
		return progress, false, false, err
	}
	if cache.notes != nil {
		touches = events
	}
	if cache.dirty == nil {
		cache.dirty = make(map[string]bool)
	}
	for name := range touches {
		cache.dirty[name] = true
	}
	starting := cache.files == nil
	full := forceFull || overflow || index.verify || starting && (!index.ready || index.rootID != rootID)
	prior := cache.files
	if starting {
		prior, err = e.db.localIndex(ctx, id, rootID)
		if err != nil {
			return progress, false, false, err
		}
		if !full {
			cache.files, cache.rootID = prior, rootID
			cache.dirs = map[string]bool{".": true}
			for name := range prior {
				rememberParents(cache.dirs, name)
			}
			cache.compareAll, cache.startup = true, true
		}
	}
	full = full || needsFullScan(root.FS(), touches, cache.dirs)
	attached := false
	if full {
		showStage(progress, "Подготовка локального индекса…")
		files, dirs, scanErr := e.scanLocal(ctx, rootID, root, project.Kind, prior, touches, func(message string) {
			showStage(progress, message)
		})
		if ctx.Err() != nil {
			return progress, false, false, ctx.Err()
		}
		// A scan may read through an open handle after its directory disappears from the configured path.
		if err := e.checkRoot(project.Folder, rootID); err != nil {
			return progress, false, false, err
		}
		if scanErr != nil {
			return progress, false, false, scanErr
		}
		if err := e.db.commitIndex(ctx, id, rootID, index.epoch, prior, files); err != nil {
			return progress, false, false, err
		}
		cache.files, cache.dirs, cache.rootID = files, dirs, rootID
		cache.compareAll = true
		cache.startup = cache.startup || starting
		attached = watchDirectories(watcher, project.Folder, dirs, func(err error) {
			e.logFailure(project.Name, "Не удалось включить наблюдение за вложенной папкой", err)
		})
	} else if len(touches) > 0 {
		observed := make(map[string]fileState)
		before := make(map[string]fileState, len(touches))
		for name := range touches {
			if !selectedFileForKind(name, project.Kind) {
				continue
			}
			if old, ok := cache.files[name]; ok {
				before[name] = old
			}
			file, err := readStable(ctx, root, name, io.Discard)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return progress, false, false, fmt.Errorf("%s: %w", name, err)
			}
			observed[name] = file
		}
		if err := e.db.commitIndex(ctx, id, rootID, index.epoch, before, observed); err != nil {
			return progress, false, false, err
		}
		for name := range before {
			if _, ok := observed[name]; !ok {
				delete(cache.files, name)
				cache.compareAll = true
			}
		}
		for name, file := range observed {
			cache.files[name] = file
			rememberParents(cache.dirs, name)
		}
	}
	if cache.localOnly {
		return progress, false, true, nil
	}

	if state.rootID != "" && state.rootID != rootID {
		// The selected identity is durable even if the app restarts before the first scan.
		if err := e.db.rebindFolder(ctx, id, state.rootID, rootID); err != nil {
			return progress, attached, true, err
		}
		state.rootID = rootID
	}
	if cache.missing != "" {
		cache.compareAll = true
	}
	updates, waitForDelete := cache.changes(state.files, cache.compareAll, approval, &progress)
	clean := func() {
		clear(cache.dirty)
		cache.compareAll, cache.startup = false, false
	}
	if len(updates) == 0 && state.pendingID == "" {
		// Even a full control scan stays local if the acknowledged contents match.
		clean()
		return waitingProgress(progress, waitForDelete), attached || waitForDelete, true, nil
	}

	showStage(progress, "Подготовка синхронизации…")
	remote, err := e.hub.projectStatus(ctx, project.Name, state.owner == "")
	if err != nil {
		return progress, attached || waitForDelete, true, err
	}
	previousRevision, pendingCount := state.revision, len(state.pending)
	if err := e.matchRemote(ctx, id, rootID, state, remote); err != nil {
		return progress, attached || waitForDelete, true, err
	}
	e.observeStatus(ctx, id, cache, remote)
	synchronized := 0
	var traffic uploadStats
	defer func() {
		if synchronized > 0 {
			emit("[%s] Сервер: отправлено файлов: %d", project.Name, synchronized)
		}
	}()
	if state.revision != previousRevision {
		synchronized = pendingCount // The Hub applied a batch whose response had been lost.
		progress = progressFrom(remote)
		cache.compareAll = true
		updates, waitForDelete = cache.changes(state.files, full, approval, &progress)
	}
	if len(updates) == 0 && state.pendingID != "" && !waitForDelete && progress.DeleteCount == 0 {
		// The Hub still has the base revision, but the edit has since been reverted.
		if err := e.db.discardPending(ctx, id, state); err != nil {
			return progress, attached, true, err
		}
	}
	if len(updates) > 0 && (state.revision == 0 || len(updates) > 100) {
		emit("[%s] Сервер: отправка файлов (%d)…", project.Name, len(updates))
	}
	// Keep the state derived from local deletions while refreshing the remote summary.
	withStatus := func(remote status) Progress {
		next := progressFrom(remote)
		next.DeleteCount, next.Confirmation = progress.DeleteCount, progress.Confirmation
		return next
	}
	progress = withStatus(remote)
	totalFiles := 0
	var changedPaths []string
	for _, change := range updates {
		if change.Action != "delete" {
			totalFiles++
			changedPaths = append(changedPaths, change.Path)
		}
	}
	if len(changedPaths) > 0 {
		for _, leak := range FindRedactionMarkerLeaks(root, changedPaths, 5) {
			emit("[%s] ВНИМАНИЕ: обнаружен маркер обфускации %s в %s:%d — проверьте, что агент не записал заглушку пароля в исходный код", project.Name, RedactMarkerPrefix, leak.Path, leak.Line)
		}
	}
	if totalFiles > 0 {
		if cache.startup {
			traffic.files.Store(int64(len(cache.files) - totalFiles))
			totalFiles = len(cache.files)
		}
		base := progress
		showUpload := func(count int64) {
			pct := int(min(count, int64(totalFiles)) * 100 / int64(totalFiles))
			showStage(base, fmt.Sprintf("отправка: %d / %d (%d%%)", count, totalFiles, pct))
		}
		showUpload(traffic.files.Load())
		if report != nil {
			stop := reportUploadProgress(ctx, e.config.CheckInterval(), &traffic.files, showUpload)
			defer stop()
		}
	} else if len(updates) > 0 {
		showStage(progress, "удаление файлов на сервере…")
	}
	updates, pendingLength := resumePlan(updates, state.pending)
	for len(updates) > 0 {
		n := pendingLength
		if n == 0 {
			n = batchLength(updates)
		}
		pendingLength = 0
		remote, err = e.transfer(ctx, root, project, rootID, id, state, updates[:n], n < len(updates), &traffic)
		if err != nil {
			if errors.Is(err, errUnstable) || errors.Is(err, fs.ErrNotExist) {
				err = errors.Join(err, e.db.invalidateIndex(context.WithoutCancel(ctx), id, true))
			}
			return progress, attached || waitForDelete, true, err
		}
		synchronized += n
		e.observeStatus(ctx, id, cache, remote)
		progress = withStatus(remote)
		updates = updates[n:]
	}
	clean()
	return waitingProgress(progress, waitForDelete), attached || waitForDelete, true, nil
}

func reportUploadProgress(ctx context.Context, interval time.Duration, uploaded *atomic.Int64, report func(int64)) func() {
	ctx, cancel := context.WithCancel(ctx)
	ticker := time.NewTicker(interval)
	last := uploaded.Load()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if count := uploaded.Load(); count != last {
					last = count
					report(count)
				}
			}
		}
	}()
	// Deliver the final cycle state only after its progress reporter has stopped.
	return func() { cancel(); <-done }
}

func (c *scanState) changes(acknowledged map[string]fileState, full bool, approval string, progress *Progress) ([]batchChange, bool) {
	if !c.compareAll {
		return compareTouched(c.files, acknowledged, c.dirty), false
	}
	updates, missing := compare(c.files, acknowledged)
	if len(missing) == 0 {
		c.missing = ""
		return updates, false
	}
	fingerprint := deletionFingerprint(missing)
	if full && c.missing != fingerprint {
		c.missing, c.since = fingerprint, time.Now()
	}
	if !full || time.Since(c.since) < 2*time.Second {
		return updates, true
	}
	mass := len(c.files) == 0 || (len(missing) >= 32 && len(missing)*2 >= len(acknowledged))
	if mass && approval != fingerprint {
		progress.DeleteCount, progress.Confirmation = len(missing), fingerprint
		return updates, false
	}
	return append(updates, missing...), false
}

func waitingProgress(p Progress, waitForDelete bool) Progress {
	if p.DeleteCount > 0 {
		p.Message = fmt.Sprintf("Удаления ожидают подтверждения: %d", p.DeleteCount)
	} else if waitForDelete {
		p.Message = "Повторная проверка удалённых файлов"
	}
	return p
}

func (e *Engine) observeStatus(ctx context.Context, id string, cache *scanState, remote status) {
	cache.remote = remote
	if err := e.db.rememberStatus(ctx, id, remote); err != nil && ctx.Err() == nil {
		e.logFailure(remote.Project, "Не удалось сохранить состояние индекса", err)
	}
}

func needsIndexStatus(remote status) bool {
	switch remote.IndexState {
	case "pending", "error", "unknown", "waiting_memory", "metrics_unavailable", "insufficient_memory", "index_interrupted", "evicted":
		return true
	}
	return false
}

func needsFastIndexPoll(remote status) bool {
	if remote.Revision <= 0 {
		return false
	}
	if remote.PublicationState != "" && remote.PublicationState != "ready" && remote.PublicationState != "publication_error" {
		return true
	}
	switch remote.IndexState {
	case "pending", "waiting_memory":
		return true
	}
	return false
}

func formatRemoteReadyEvent(project string, p Progress, elapsed time.Duration, withDuration bool) string {
	action := "индексирование завершено"
	switch p.LastBuildKind {
	case "full":
		action = "холодное индексирование завершено"
	case "restore":
		action = "индекс восстановлен из кэша"
	case "delta":
		action = "обновление индекса завершено"
	}
	detail := ""
	if p.LastBuildKind == "delta" && p.DocumentsRead > 0 {
		detail = fmt.Sprintf(" (обновлено модулей: %d)", p.DocumentsRead)
	} else if p.Documents > 0 {
		detail = fmt.Sprintf(" (модулей: %d)", p.Documents)
	}
	if withDuration {
		return fmt.Sprintf("[%s] Сервер: %s за %s%s", project, action, FormatDuration(elapsed), detail)
	}
	return fmt.Sprintf("[%s] Сервер: %s%s", project, action, detail)
}

func (e *Engine) pollIndex(ctx context.Context, project Project, cache *scanState, progress Progress) (Progress, error) {
	release, err := e.db.exchangeGuard(ctx)
	if err != nil {
		return progress, err
	}
	defer release()
	remote, err := e.hub.projectStatus(ctx, project.Name, false)
	if err != nil {
		return progress, err
	}
	if remote.Owner != cache.remote.Owner || remote.Revision != cache.remote.Revision {
		return progress, errors.New("ревизия BSL Hub изменилась")
	}
	e.observeStatus(ctx, bindingID(e.config, project), cache, remote)
	next := progressFrom(remote)
	next.DeleteCount, next.Confirmation = progress.DeleteCount, progress.Confirmation
	return waitingProgress(next, false), nil
}

func progressFrom(remote status) Progress {
	issue := indexIssue(remote)
	message := "готов"
	if remote.Revision == 0 {
		message = "ожидание файлов"
	}
	switch remote.IndexState {
	case "unknown":
		message = "проверка индекса…"
	case "pending":
		if remote.Indexing || remote.ProgressStage != "" {
			var started time.Time
			if remote.IndexingStartedAt != nil && !remote.IndexingStartedAt.IsZero() {
				started = remote.IndexingStartedAt.Local()
			}
			message = FormatIndexingStage(remote.ProgressStage, remote.ProgressCurrent, remote.ProgressTotal, started)
		} else {
			message = "подготовка индекса…"
		}
	case "error", "waiting_memory", "insufficient_memory", "index_interrupted":
		message = issue
		if !remote.IndexRetryAt.IsZero() && len(remote.IndexFailures) > 0 {
			f := remote.IndexFailures[len(remote.IndexFailures)-1]
			message = fmt.Sprintf("ошибка: %s (повтор в %s)", f.message(), remote.IndexRetryAt.Local().Format("15:04:05"))
			issue = ""
		}
		if remote.IndexState == "waiting_memory" {
			issue = ""
		}
	case "metrics_unavailable":
		message = "ожидание анализатора…"
	case "evicted":
		message = "готов (в кэше)"
	}
	if remote.PublicationState != "" && remote.PublicationState != "ready" && remote.Revision > 0 {
		switch remote.PublicationState {
		case "pending", "publishing", "recovering":
			message = "публикация файлов…"
		case "waiting_workspace":
			message = "ожидание освобождения индекса…"
		case "publication_error":
			message = "ошибка публикации файлов"
		}
	}
	return Progress{
		Message:             message,
		Revision:            remote.Revision,
		IndexState:          remote.IndexState,
		IndexedAt:           remote.IndexedAt,
		IndexingStartedAt:   remote.IndexingStartedAt,
		LastBuildKind:       remote.LastBuildKind,
		LastBuildDurationMs: remote.LastBuildDurationMs,
		Documents:           remote.Documents,
		DocumentsRead:       remote.DocumentsRead,
		ProgressStage:       remote.ProgressStage,
		ProgressCurrent:     remote.ProgressCurrent,
		ProgressTotal:       remote.ProgressTotal,
		Indexing:            remote.Indexing,
		indexError:          issue,
	}
}

func indexIssue(remote status) string {
	var issue string
	switch remote.IndexState {
	case "error":
		issue = "ошибка индексации"
	case "waiting_memory":
		issue = "ожидание памяти"
	case "insufficient_memory":
		issue = "недостаточно памяти"
	case "index_interrupted":
		issue = "перезапуск анализатора…"
	default:
		return ""
	}
	if remote.AnalyzerMemoryLimitBytes > 0 {
		const gib = 1 << 30
		limit := strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.2f", float64(remote.AnalyzerMemoryLimitBytes)/gib), "0"), ".")
		issue += " (лимит " + strings.ReplaceAll(limit, ".", ",") + " ГиБ)"
	}
	return issue
}

func (e *Engine) matchRemote(ctx context.Context, id, rootID string, state *repositoryState, remote status) error {
	if state.owner == "" {
		if remote.Revision != 0 || remote.SyncState != "ready" {
			return errors.New("на Hub уже есть данные проекта. Укажите новое имя или восстановите локальную базу")
		}
		if err := e.db.bind(ctx, id, remote.Owner, rootID); err != nil {
			return err
		}
		state.owner, state.rootID = remote.Owner, rootID
	}
	if state.owner != remote.Owner || state.rootID != rootID {
		return errors.New("проект привязан к другой папке или учётной записи")
	}
	if remote.SyncState == "recovering" {
		return errors.New("Hub восстанавливает публикацию")
	}
	if remote.SyncState == "deleting" {
		return errors.New("BSL Hub удаляет репозиторий")
	}
	if remote.Revision == state.revision+1 && state.pendingID != "" && remote.LastPlanID == state.pendingID {
		return e.db.acknowledge(ctx, id, state, remote)
	}
	if remote.Revision != state.revision {
		return errors.New("ревизия Hub изменилась. Синхронизация приостановлена")
	}
	return nil
}

func filesWord(n int) string {
	if n%100 >= 11 && n%100 <= 14 {
		return "файлов"
	}
	switch n % 10 {
	case 1:
		return "файл"
	case 2, 3, 4:
		return "файла"
	default:
		return "файлов"
	}
}

func compare(local, acknowledged map[string]fileState) (updates, deletes []batchChange) {
	for name, file := range local {
		updates = appendUpdate(updates, name, file, acknowledged)
	}
	for name, old := range acknowledged {
		if _, exists := local[name]; !exists {
			deletes = append(deletes, batchChange{fileChange: fileChange{Path: name, Action: "delete", PreviousSHA256: old.Hash}})
		}
	}
	sortChanges(updates)
	sortChanges(deletes)
	return updates, deletes
}

func sortChanges(changes []batchChange) {
	slices.SortFunc(changes, func(a, b batchChange) int { return strings.Compare(a.Path, b.Path) })
}

func appendUpdate(updates []batchChange, name string, file fileState, acknowledged map[string]fileState) []batchChange {
	old, exists := acknowledged[name]
	action := "add"
	if exists {
		if old.Size == file.Size && old.Hash == file.Hash {
			return updates
		}
		action = "modify"
	}
	return append(updates, batchChange{
		fileChange: fileChange{Path: name, Action: action, Size: file.Size, SHA256: file.Hash},
		Mtime:      file.Mtime, Stamp: file.Stamp,
	})
}

// Keep a still-valid pending plan together even if additional names now sort
// before it. The Hub can return only the files missing from that original plan.
func resumePlan(updates, pending []batchChange) ([]batchChange, int) {
	if len(pending) == 0 || len(pending) > len(updates) {
		return updates, 0
	}
	byPath := make(map[string]batchChange, len(updates))
	for _, update := range updates {
		byPath[update.Path] = update
	}
	order := make([]batchChange, 0, len(updates))
	for _, previous := range pending {
		current, found := byPath[previous.Path]
		if !found || current.fileChange != previous.fileChange {
			return updates, 0
		}
		order = append(order, current)
		delete(byPath, previous.Path)
	}
	for _, update := range updates {
		if _, keep := byPath[update.Path]; keep {
			order = append(order, update)
		}
	}
	return order, len(pending)
}

func deletionFingerprint(missing []batchChange) string {
	data, _ := json.Marshal(missing)
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func batchLength(changes []batchChange) int {
	var total int64
	for i, change := range changes {
		total += change.Size
		if i >= maxChanges || total > maxPlanBytes {
			return i
		}
	}
	return len(changes)
}

func (e *Engine) checkRoot(folder, rootID string) error {
	root, identity, err := openFolder(folder, e.identify)
	if err != nil {
		return err
	}
	root.Close()
	if identity != rootID {
		return ErrFolderReplaced
	}
	return nil
}

func (e *Engine) transfer(ctx context.Context, root *os.Root, project Project, rootID, id string,
	state *repositoryState, changes []batchChange, more bool, traffic *uploadStats) (status, error) {
	var done status
	if err := e.checkRoot(project.Folder, rootID); err != nil {
		return done, err
	}
	p, err := e.hub.plan(ctx, project.Name, state.revision, changes)
	if err != nil {
		return done, err
	}
	if traffic.onPlan != nil && len(p.Upload) > 0 {
		traffic.onPlan(p)
	}
	if err := e.db.prepare(ctx, id, p.ID, state.revision, changes); err != nil {
		return done, err
	}
	state.pendingID, state.pending = p.ID, changes
	if err := e.upload(ctx, root, project.Name, p, changes, traffic); err != nil {
		return done, err
	}
	current, identity, err := openFolder(project.Folder, e.identify)
	if err != nil {
		return done, err
	}
	defer current.Close()
	if identity != rootID {
		return done, errors.New("папка исходников изменилась")
	}
	for _, change := range changes {
		if change.Action == "delete" {
			if _, err := current.Lstat(change.Path); err == nil {
				return done, fmt.Errorf("%s: удаление отложено: %w", change.Path, errUnstable)
			} else if !errors.Is(err, fs.ErrNotExist) {
				return done, fmt.Errorf("%s: %w", change.Path, err)
			}
			continue
		}
		if change.Stamp != "" {
			observed := projectindex.File{Size: change.Size, MtimeNS: change.Mtime, SHA256: change.SHA256, Stamp: change.Stamp}
			if !observed.Matches(current, change.Path) {
				return done, fmt.Errorf("%s: %w", change.Path, errUnstable)
			}
			continue
		}
		file, err := readStable(ctx, current, change.Path, io.Discard)
		if err != nil {
			return done, fmt.Errorf("%s: %w", change.Path, err)
		}
		if file.Size != change.Size || file.Hash != change.SHA256 {
			return done, fmt.Errorf("%s: %w", change.Path, errUnstable)
		}
	}
	if err := e.checkRoot(project.Folder, rootID); err != nil {
		return done, err
	}
	done, err = e.hub.commit(ctx, project.Name, p.ID, more)
	if err != nil {
		return done, err
	}
	if done.Project != project.Name {
		return done, errors.New("Hub вернул другой проект")
	}
	return done, e.db.acknowledge(ctx, id, state, done)
}

type uploadStats struct {
	files, batches, singles atomic.Int64
	onPlan                  func(plan)
}

func (e *Engine) upload(ctx context.Context, root *os.Root, project string, p plan, changes []batchChange, traffic *uploadStats) error {
	planned := make(map[string]batchChange)
	for _, change := range changes {
		if change.Action != "delete" {
			planned[change.Path] = change
		}
	}
	files := make([]batchChange, 0, len(p.Upload))
	for _, name := range p.Upload {
		change, ok := planned[name]
		if !ok {
			return errors.New("Hub запросил файл вне плана")
		}
		delete(planned, name)
		files = append(files, change)
	}
	if len(planned) > 0 {
		// The Hub already verified these files in an earlier attempt.
		traffic.files.Add(int64(len(planned)))
	}
	groups := uploadGroups(files, p)
	queue := make(chan []batchChange, len(groups))
	for _, group := range groups {
		queue <- group
	}
	close(queue)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	var once sync.Once
	var first error
	for range min(2, len(queue)) {
		wg.Go(func() {
			for group := range queue {
				select {
				case <-ctx.Done():
					return
				case e.uploads <- struct{}{}:
				}
				err := e.hub.sendUploadGroup(ctx, root, project, p.ID, group)
				<-e.uploads
				if err != nil {
					once.Do(func() { first = err; cancel() })
					return
				}
				traffic.files.Add(int64(len(group)))
				if len(group) > 1 {
					traffic.batches.Add(1)
				} else {
					traffic.singles.Add(1)
				}
			}
		})
	}
	wg.Wait()
	if first != nil {
		return first
	}
	return ctx.Err()
}
