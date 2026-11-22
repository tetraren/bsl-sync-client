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
	"time"

	"bsl-sync-client/projectindex"
	"github.com/fsnotify/fsnotify"
)

type Progress struct {
	Message       string
	Revision      int64
	IndexState    string
	IndexedAt     *time.Time
	DeleteCount   int
	Confirmation  string
	LoginRequired bool
	FolderMissing bool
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
	files   map[string]fileState
	dirs    map[string]bool
	rootID  string
	missing string
	since   time.Time
	remote  status
}

func (e *Engine) RunProject(ctx context.Context, project Project, checks <-chan Check, report func(Progress), event func(time.Time, string)) {
	emit := func(message string, args ...any) {
		if event != nil {
			event(time.Now(), fmt.Sprintf(message, args...))
		}
	}
	notes := newChangesSeen()
	watcher, err := fsnotify.NewWatcher()
	if err == nil {
		defer watcher.Close()
		go notes.listen(ctx, watcher, project.Folder, func(err error) {
			e.logFailure(project.Name, "Ошибка наблюдения за папкой", err)
		})
		if err := watcher.Add(project.Folder); err != nil {
			e.logFailure(project.Name, "Не удалось включить наблюдение за папкой", err)
		}
	} else {
		e.logFailure(project.Name, "Не удалось запустить наблюдение за файлами", err)
	}
	interval := e.config.CheckInterval()
	periodic := time.NewTicker(max(2*time.Minute, interval))
	defer periodic.Stop()
	indexPoll := time.NewTicker(interval)
	defer indexPoll.Stop()
	timer := time.NewTimer(0)
	defer timer.Stop()
	due := timer.C
	schedule := func(delay time.Duration) {
		timer.Reset(delay)
		due = timer.C
	}
	cache := scanState{}
	last := Progress{Message: "Ожидание проверки"}
	lastError := ""
	publish := func(next Progress, err error) {
		if err != nil {
			e.logFailure(project.Name, "Ошибка синхронизации", err)
			next.Message = err.Error()
			next.LoginRequired = errors.Is(err, ErrLoginRequired)
			next.FolderMissing = errors.Is(err, ErrFolderNotFound)
			if next.FolderMissing {
				next.DeleteCount, next.Confirmation = 0, ""
			}
			if next.Message != lastError {
				emit("Ошибка [%s]: %s", project.Name, next.Message)
				lastError = next.Message
			}
		} else {
			lastError = ""
			if next.IndexState == "error" && (last.IndexState != "error" || next.Revision != last.Revision) {
				if e.logger != nil {
					e.logger.Error("Ошибка индексации на BSL Hub", "project", project.Name, "revision", next.Revision)
				}
				emit("Ошибка индексации [%s]", project.Name)
			}
		}
		last = next
		report(next)
	}
	full, approval, failures := true, "", 0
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
			full = true
			schedule(0)
		case <-notes.wake:
			if delay, pending := notes.delay(interval); due == nil && pending {
				schedule(delay)
			}
		case <-periodic.C:
			full = true
			schedule(0)
		case <-indexPoll.C:
			if due != nil || !needsIndexStatus(cache.remote) {
				continue
			}
			next, err := e.pollIndex(ctx, project, &cache, last)
			if ctx.Err() != nil {
				return
			}
			publish(next, err)
		case <-due:
			due = nil
			names, overflow := notes.take()
			next, recheck, scanned, err := e.cycle(ctx, project, &cache, watcher, names, full || overflow, approval, emit)
			if ctx.Err() != nil {
				return
			}
			publish(next, err)
			if err != nil {
				folderMissing := errors.Is(err, ErrFolderNotFound)
				if folderMissing {
					approval, cache.missing = "", ""
				}
				full = !scanned || recheck || folderMissing || errors.Is(err, errUnstable) || errors.Is(err, fs.ErrNotExist)
				failures++
				schedule(time.Duration(1<<min(failures, 5)) * time.Second)
				continue
			}
			failures, full = 0, false
			if recheck {
				full = true
				schedule(2100 * time.Millisecond)
			} else {
				approval = ""
			}
		}
	}
}

func (e *Engine) cycle(ctx context.Context, project Project, cache *scanState, watcher *fsnotify.Watcher,
	touches map[string]bool, forceFull bool, approval string, emit func(string, ...any)) (Progress, bool, bool, error) {
	release, guardErr := e.db.exchangeGuard(ctx)
	if guardErr != nil {
		return progressFrom(cache.remote), false, false, guardErr
	}
	defer release()
	id := bindingID(e.config, project)
	state, err := e.db.read(ctx, id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return progressFrom(cache.remote), false, false, err
	}
	if cache.remote.Project == "" {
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
	root, rootID, err := openFolder(project.Folder, e.identify)
	if err != nil {
		return progress, false, false, err
	}
	defer root.Close()
	if (cache.rootID != "" && cache.rootID != rootID) || (project.FolderID != "" && project.FolderID != rootID) {
		return progress, false, false, errors.New("выбранная папка была заменена, синхронизация приостановлена")
	}
	if state.rootID != "" && state.rootID != rootID && project.FolderID == "" {
		return progress, false, false, errors.New("имя репозитория привязано к прежней папке. Для переноса выберите «Переместить...». Если серверная копия уже удалена, выберите «Убрать...» и добавьте папку заново")
	}
	full := forceFull || cache.files == nil || needsFullScan(root.FS(), touches, cache.dirs, cache.files)
	attached := false
	if full {
		known, err := projectindex.Snapshot(ctx, e.db.db, rootID, selectedFile)
		if err != nil {
			return progress, false, false, err
		}
		// A queued filesystem event takes precedence over an existing observation.
		for name := range touches {
			delete(known, name)
		}
		files, dirs, scanErr := scanFolderUsing(ctx, root, known)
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
		cache.files, cache.dirs, cache.rootID = files, dirs, rootID
		attached = watchDirectories(watcher, project.Folder, dirs, func(err error) {
			e.logFailure(project.Name, "Не удалось включить наблюдение за вложенной папкой", err)
		})
	} else {
		for name := range touches {
			if !selectedFile(name) {
				continue
			}
			file, err := readStable(ctx, root, name, io.Discard)
			if err != nil {
				return progress, false, false, fmt.Errorf("%s: %w", name, err)
			}
			cache.files[name] = file
		}
	}

	if state.rootID != "" && state.rootID != rootID {
		// The selected identity is durable even if the app restarts before the first scan.
		if err := e.db.rebindFolder(ctx, id, state.rootID, rootID); err != nil {
			return progress, attached, true, err
		}
		state.rootID = rootID
	}
	updates, waitForDelete := cache.changes(state.files, full, approval, &progress)
	if len(updates) == 0 && state.pendingID == "" {
		// Even a full control scan stays local if the acknowledged contents match.
		return waitingProgress(progress, waitForDelete), attached || waitForDelete, true, nil
	}

	remote, err := e.hub.projectStatus(ctx, project.Name, state.owner == "")
	if err != nil {
		return progress, attached || waitForDelete, true, err
	}
	previousRevision, pendingCount := state.revision, len(state.pending)
	if err := e.matchRemote(ctx, id, rootID, &state, remote); err != nil {
		return progress, attached || waitForDelete, true, err
	}
	e.observeStatus(ctx, id, cache, remote)
	synchronized := 0
	defer func() {
		if synchronized > 0 {
			emit("Синхронизировано [%s] %d %s", project.Name, synchronized, filesWord(synchronized))
		}
	}()
	if state.revision != previousRevision {
		synchronized = pendingCount // The Hub applied a batch whose response had been lost.
		progress = progressFrom(remote)
		updates, waitForDelete = cache.changes(state.files, full, approval, &progress)
	}
	if len(updates) > 0 && (state.revision == 0 || len(updates) > 100) {
		emit("Начало синхронизации [%s] %d %s...", project.Name, len(updates), filesWord(len(updates)))
	}
	// Keep the state derived from local deletions while refreshing the remote summary.
	withStatus := func(remote status) Progress {
		next := progressFrom(remote)
		next.DeleteCount, next.Confirmation = progress.DeleteCount, progress.Confirmation
		return next
	}
	progress = withStatus(remote)
	for len(updates) > 0 {
		n := batchLength(updates)
		remote, err = e.transfer(ctx, root, project, rootID, id, &state, updates[:n], n < len(updates))
		if err != nil {
			return progress, attached || waitForDelete, true, err
		}
		synchronized += n
		e.observeStatus(ctx, id, cache, remote)
		progress = withStatus(remote)
		updates = updates[n:]
	}
	return waitingProgress(progress, waitForDelete), attached || waitForDelete, true, nil
}

func (c *scanState) changes(acknowledged map[string]fileState, full bool, approval string, progress *Progress) ([]batchChange, bool) {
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
	message := "Синхронизировано"
	if remote.Revision == 0 {
		message = "Файлы ещё не опубликованы"
	}
	switch remote.IndexState {
	case "pending":
		message = "Файлы отправлены, индекс обновляется"
	case "error":
		message = "Файлы отправлены, ошибка индексации"
	case "waiting_memory":
		message = "Файлы отправлены, индекс ожидает свободной памяти"
	case "insufficient_memory":
		message = "Файлы отправлены, оценка памяти для индекса превышает бюджет анализатора"
	case "metrics_unavailable":
		message = "Файлы отправлены, Hub ожидает показатели памяти анализатора"
	case "index_interrupted":
		message = "Анализатор перезапустился во время индексации. Повтор при новой ревизии или увеличении бюджета"
	case "evicted":
		message = "Файлы отправлены, индекс выгружен до следующего запроса анализа"
	}
	return Progress{Message: message, Revision: remote.Revision, IndexState: remote.IndexState, IndexedAt: remote.IndexedAt}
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
		old, exists := acknowledged[name]
		if exists && old.Size == file.Size && old.Hash == file.Hash {
			continue
		}
		action := "add"
		if exists {
			action = "modify"
		}
		updates = append(updates, batchChange{fileChange{Path: name, Action: action, Size: file.Size, SHA256: file.Hash}, file.Mtime})
	}
	for name, old := range acknowledged {
		if _, exists := local[name]; !exists {
			deletes = append(deletes, batchChange{fileChange: fileChange{Path: name, Action: "delete", PreviousSHA256: old.Hash}})
		}
	}
	byPath := func(a, b batchChange) int { return strings.Compare(a.Path, b.Path) }
	slices.SortFunc(updates, byPath)
	slices.SortFunc(deletes, byPath)
	return updates, deletes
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
		return errors.New("выбранная папка была заменена, синхронизация приостановлена")
	}
	return nil
}

func (e *Engine) transfer(ctx context.Context, root *os.Root, project Project, rootID, id string,
	state *repositoryState, changes []batchChange, more bool) (status, error) {
	var done status
	if err := e.checkRoot(project.Folder, rootID); err != nil {
		return done, err
	}
	p, err := e.hub.plan(ctx, project.Name, state.revision, changes)
	if err != nil {
		return done, err
	}
	if err := e.db.prepare(ctx, id, p.ID, state.revision, changes); err != nil {
		return done, err
	}
	state.pendingID, state.pending = p.ID, changes
	if err := e.upload(ctx, root, project.Name, p, changes); err != nil {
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
			if _, err := current.Lstat(change.Path); !errors.Is(err, fs.ErrNotExist) {
				return done, fmt.Errorf("%s: состояние файла изменилось, удаление отложено", change.Path)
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

func (e *Engine) upload(ctx context.Context, root *os.Root, project string, p plan, changes []batchChange) error {
	planned := make(map[string]batchChange)
	for _, change := range changes {
		if change.Action != "delete" {
			planned[change.Path] = change
		}
	}
	queue := make(chan batchChange, len(p.Upload))
	for _, name := range p.Upload {
		change, ok := planned[name]
		if !ok {
			return errors.New("Hub запросил файл вне плана")
		}
		delete(planned, name)
		queue <- change
	}
	close(queue)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	var once sync.Once
	var first error
	for range min(2, len(queue)) {
		wg.Go(func() {
			for change := range queue {
				select {
				case <-ctx.Done():
					return
				case e.uploads <- struct{}{}:
				}
				data, err := compressFile(ctx, root, change)
				if err == nil {
					err = e.hub.upload(ctx, project, p.ID, change.Path, data)
				}
				<-e.uploads
				if err != nil {
					once.Do(func() { first = fmt.Errorf("%s: %w", change.Path, err); cancel() })
					return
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
