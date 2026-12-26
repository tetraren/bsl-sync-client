package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"bsl-sync-client/internal/syncclient"
	"github.com/lxn/walk"
	d "github.com/lxn/walk/declarative"
)

type localRuntimeInfo struct {
	message         string
	running         bool
	hubVersion      string
	analyzerVersion string
	mcpURL          string
	javaHeap        string
	javaCPUs        int
	err             error
}

type localEventTracker struct {
	inProgress       bool
	startedAt        time.Time
	lastCompletedKey string
	lastError        string
}

type localClient struct {
	baseDir       string
	exeDir        string
	mu            sync.Mutex
	runtime       syncclient.RuntimeConfig
	activeRuntime *syncclient.LocalRuntime
	paused        bool
	hasLocalData  bool
	projects      map[string]syncclient.Project
	removals      []string
	checks        map[string]bool
	wake          chan struct{}

	status        func(localRuntimeInfo)
	report        func(syncclient.Project, syncclient.ProjectStatus)
	removed       func(string)
	onRuntimeOpen func()
}

type localWorker struct {
	project syncclient.Project
	cancel  context.CancelFunc
	done    chan struct{}
	checks  chan struct{}
}

func runtimeConfigFrom(exeDir, dataDir string, cfg syncclient.Config) syncclient.RuntimeConfig {
	return syncclient.RuntimeConfig{
		ExecutableDir:       exeDir,
		DataDir:             filepath.Join(dataDir, "local-mcp"),
		HubAddress:          cfg.LocalHubAddress(),
		JavaHeap:            strings.TrimSpace(cfg.LocalJavaHeap),
		JavaCPUs:            cfg.LocalJavaCPUs,
		VerifyOnStartup:     cfg.VerifyOnStartup,
		DataPrivacyPolicy:   strings.TrimSpace(cfg.DataPrivacyPolicy),
		DataPrivacySaltFile: strings.TrimSpace(cfg.DataPrivacySaltFile),
		CodeRedactMode:      strings.TrimSpace(cfg.CodeRedactMode),
		CodeRedactRulesFile: strings.TrimSpace(cfg.CodeRedactRulesFile),
	}
}

func sameRuntimeConfig(a, b syncclient.RuntimeConfig) bool {
	return a.ExecutableDir == b.ExecutableDir &&
		a.DataDir == b.DataDir &&
		a.HubAddress == b.HubAddress &&
		a.JavaHeap == b.JavaHeap &&
		a.JavaCPUs == b.JavaCPUs &&
		a.DataPrivacyPolicy == b.DataPrivacyPolicy &&
		a.DataPrivacySaltFile == b.DataPrivacySaltFile &&
		a.CodeRedactMode == b.CodeRedactMode &&
		a.CodeRedactRulesFile == b.CodeRedactRulesFile
}

func (c *localClient) update(config syncclient.Config) {
	projects := make(map[string]syncclient.Project)
	for _, project := range config.Projects {
		if project.EnableLocal {
			projects[project.LocalProjectID] = project
		}
	}
	hasLocalData := false
	for _, ds := range config.DataSources {
		if ds.EnableLocal {
			hasLocalData = true
			break
		}
	}
	c.mu.Lock()
	c.runtime = runtimeConfigFrom(c.exeDir, c.baseDir, config)
	c.paused = config.Paused || config.Import != nil
	c.hasLocalData = hasLocalData
	c.projects = projects
	c.removals = slices.Clone(config.LocalRemovals)
	c.mu.Unlock()
	c.signal()
}

func (c *localClient) check(ids ...string) {
	c.mu.Lock()
	for _, id := range ids {
		if id != "" {
			c.checks[id] = true
		}
	}
	c.mu.Unlock()
	c.signal()
}

func (c *localClient) checkAll() {
	c.mu.Lock()
	for id := range c.projects {
		c.checks[id] = true
	}
	c.mu.Unlock()
	c.signal()
}

func (c *localClient) signal() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *localClient) setActiveRuntime(rt *syncclient.LocalRuntime) {
	c.mu.Lock()
	c.activeRuntime = rt
	cb := c.onRuntimeOpen
	c.mu.Unlock()
	if rt != nil && cb != nil {
		cb()
	}
}

func (c *localClient) dataRelayEndpoint() (wsURL, token string, ok bool) {
	c.mu.Lock()
	rt := c.activeRuntime
	c.mu.Unlock()
	if rt == nil {
		return "", "", false
	}
	wsURL, token = rt.DataRelayEndpoint()
	return wsURL, token, wsURL != "" && token != ""
}

func (c *localClient) stopRuntime() {
	c.mu.Lock()
	rt := c.activeRuntime
	c.activeRuntime = nil
	c.mu.Unlock()
	if rt != nil {
		rt.Stop()
	}
}

func (c *localClient) requests() (syncclient.RuntimeConfig, bool, bool, map[string]syncclient.Project, []string, map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	checks := maps.Clone(c.checks)
	clear(c.checks)
	return c.runtime, c.paused, c.hasLocalData, c.projects, c.removals, checks
}

func sameLocalBinding(p, q syncclient.Project) bool {
	return p.EnableLocal && q.EnableLocal && p.LocalProjectID == q.LocalProjectID && p.Folder == q.Folder && p.Name == q.Name
}

func (c *localClient) run(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	workers := make(map[string]*localWorker)
	removed := make(map[string]time.Time)
	deleting := make(map[string]bool)
	var runtime *syncclient.LocalRuntime
	var activeCfg syncclient.RuntimeConfig
	var retryAt time.Time
	var lastStartFailed bool
	stop := func() {
		for _, worker := range workers {
			worker.cancel()
		}
		// Stop child processes (bsl-sync-hub.exe and java.exe) BEFORE draining workers so
		// any in-flight HTTP call unblocks immediately and child processes are never orphaned.
		if runtime != nil {
			c.mu.Lock()
			if c.activeRuntime == runtime {
				c.activeRuntime = nil
			}
			c.mu.Unlock()
			runtime.Stop()
			runtime = nil
		}
		drainCtx, drainCancel := context.WithTimeout(context.Background(), 3*time.Second)
		for _, worker := range workers {
			select {
			case <-worker.done:
			case <-drainCtx.Done():
			}
		}
		drainCancel()
		clear(workers)
		clear(deleting)
	}
	defer stop()

	var lastKey string
	publishStatus := func(info localRuntimeInfo) {
		msg := info.message
		if info.err != nil {
			msg += ". " + info.err.Error()
		}
		info.message = msg
		key := fmt.Sprintf("%v|%s|%s|%s|%s", info.running, info.message, info.hubVersion, info.analyzerVersion, info.mcpURL)
		if ctx.Err() == nil && key != lastKey {
			lastKey = key
			c.status(info)
		}
	}
	for ctx.Err() == nil {
		desiredCfg, paused, hasLocalData, projects, removals, checks := c.requests()
		if runtime != nil && !sameRuntimeConfig(activeCfg, desiredCfg) {
			publishStatus(localRuntimeInfo{message: "Перезапуск с новыми параметрами…"})
			stop()
			retryAt = time.Time{}
			lastStartFailed = false
		}
		for id, worker := range workers {
			if paused || slices.Contains(removals, id) || !sameLocalBinding(projects[id], worker.project) {
				worker.cancel()
				<-worker.done
				delete(workers, id)
			}
		}
		maps.DeleteFunc(removed, func(id string, _ time.Time) bool { return !slices.Contains(removals, id) })
		for id, nextReport := range removed {
			if !time.Now().Before(nextReport) {
				removed[id] = time.Now().Add(5 * time.Second)
				c.removed(id)
			}
		}
		needed := len(projects) > 0 || len(removals) > len(removed) || hasLocalData
		switch {
		case !needed:
			if runtime != nil {
				stop()
			}
			retryAt = time.Time{}
			lastStartFailed = false
			caps := syncclient.DetectLocalCapabilities(desiredCfg.ExecutableDir)
			if !caps.Available {
				publishStatus(localRuntimeInfo{message: "Недоступен (нет: " + strings.Join(caps.Missing, ", ") + ")"})
			} else {
				publishStatus(localRuntimeInfo{message: "Готов к запуску (нет подключённых проектов)"})
			}
		case runtime == nil && !time.Now().Before(retryAt):
			caps := syncclient.DetectLocalCapabilities(desiredCfg.ExecutableDir)
			if !caps.Available {
				lastStartFailed = true
				publishStatus(localRuntimeInfo{message: "Недоступен (нет: " + strings.Join(caps.Missing, ", ") + ")"})
				retryAt = time.Now().Add(10 * time.Second)
				break
			}
			if !lastStartFailed {
				publishStatus(localRuntimeInfo{message: "Запуск BSL Hub и bslls-sqlite…"})
			}
			started, err := syncclient.StartLocalRuntime(ctx, desiredCfg)
			if err != nil {
				lastStartFailed = true
				publishStatus(localRuntimeInfo{message: "Ошибка запуска", err: err})
				retryAt = time.Now().Add(10 * time.Second)
				break
			}
			lastStartFailed = false
			if ctx.Err() != nil {
				started.Stop()
				break
			}
			runtime = started
			c.setActiveRuntime(started)
			activeCfg = desiredCfg
			continue
		case runtime != nil:
			var deletionErr error
			for _, id := range removals {
				if _, done := removed[id]; done {
					continue
				}
				waiting, err := c.remove(ctx, runtime, id, deleting)
				if err != nil {
					deletionErr = err
					continue
				}
				if !waiting {
					removed[id] = time.Now().Add(5 * time.Second)
					c.removed(id)
					c.signal()
				}
			}
			info := localRuntimeInfo{
				message:         "Службы запущены",
				running:         true,
				hubVersion:      runtime.HubVersion(),
				analyzerVersion: runtime.AnalyzerVersion(),
				mcpURL:          runtime.MCPURL(),
				javaHeap:        runtime.JavaHeap(),
				javaCPUs:        runtime.JavaCPUs(),
			}
			if paused {
				info.message = "На паузе"
			}
			if deletionErr != nil {
				info.message = "Ошибка отключения проекта"
				info.err = deletionErr
			}
			publishStatus(info)
			if !paused {
				for id, project := range projects {
					if slices.Contains(removals, id) {
						continue
					}
					worker := workers[id]
					if worker == nil {
						worker = c.startWorker(ctx, runtime, project)
						workers[id] = worker
					}
					if checks[id] {
						select {
						case worker.checks <- struct{}{}:
						default:
						}
					}
				}
			}
		}

		var exited <-chan error
		if runtime != nil {
			exited = runtime.Exited()
		}
		select {
		case <-ctx.Done():
		case <-c.wake:
		case <-tick.C:
		case err := <-exited:
			publishStatus(localRuntimeInfo{message: "Служба остановилась", err: err})
			stop()
			retryAt = time.Now().Add(2 * time.Second)
		}
	}
}

func (c *localClient) startWorker(ctx context.Context, runtime *syncclient.LocalRuntime, project syncclient.Project) *localWorker {
	ctx, cancel := context.WithCancel(ctx)
	worker := &localWorker{project: project, cancel: cancel, done: make(chan struct{}), checks: make(chan struct{}, 1)}
	go func() {
		defer close(worker.done)
		runtime.WatchLocalProject(ctx, project, worker.checks, func(status syncclient.ProjectStatus) {
			c.report(project, status)
		})
	}()
	return worker
}

func (c *localClient) remove(ctx context.Context, runtime *syncclient.LocalRuntime, id string, deleting map[string]bool) (bool, error) {
	if !deleting[id] {
		err := runtime.DeleteProject(ctx, id)
		if errors.Is(err, syncclient.ErrLocalProjectMissing) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		deleting[id] = true
	}
	_, err := runtime.GetProject(ctx, id)
	if errors.Is(err, syncclient.ErrLocalProjectMissing) {
		delete(deleting, id)
		return false, nil
	}
	return true, err
}

func (a *application) startLocalMCP() {
	a.localProgress = make(map[string]syncclient.ProjectStatus)
	a.localTrackers = make(map[string]*localEventTracker)
	a.local = &localClient{
		exeDir: filepath.Dir(a.exe),
		baseDir: a.dir,
		checks: make(map[string]bool),
		wake:   make(chan struct{}, 1),
		status: func(info localRuntimeInfo) {
			a.runOnUI(func() {
				wasRunning := a.localInfo.running
				a.localInfo = info
				if !info.running {
					clear(a.localProgress)
					clear(a.localTrackers)
				}
				a.updateLocalHeader()
				if info.err != nil {
					a.errors.Error("Ошибка локального MCP", "error", info.err)
					a.recordEvent(time.Now(), "Ошибка локального MCP: "+info.message)
				} else if info.running && !wasRunning {
					detail := info.mcpURL
					if info.analyzerVersion != "" || info.hubVersion != "" {
						detail = fmt.Sprintf("bslls-sqlite %s, Hub %s, -Xmx%s, CPU=%d, %s",
							info.analyzerVersion, info.hubVersion, info.javaHeap, info.javaCPUs, info.mcpURL)
					}
					a.recordEvent(time.Now(), "Локальный MCP запущен ("+detail+")")
				} else if !info.running && wasRunning {
					a.recordEvent(time.Now(), "Локальный MCP остановлен")
				}
				a.refreshList()
			})
		},
		report: func(project syncclient.Project, status syncclient.ProjectStatus) {
			a.runOnUI(func() {
				i := a.projectIndex(project.Name)
				if i < 0 || !sameLocalBinding(project, a.config.Projects[i]) || slices.Contains(a.config.LocalRemovals, project.LocalProjectID) {
					return
				}
				a.localProgress[project.LocalProjectID] = status
				a.recordLocalStatusEvent(project, status)
				a.refreshList()
			})
		},
		removed: func(id string) {
			a.runOnUI(func() {
				next := a.config
				if !slices.Contains(next.LocalRemovals, id) {
					return
				}
				next.LocalRemovals = slices.DeleteFunc(slices.Clone(next.LocalRemovals), func(value string) bool { return value == id })
				if err := saveConfig(a.dir, next); err != nil {
					a.errors.Error("Не удалось сохранить отключение локального MCP", "error", err)
					a.recordEvent(time.Now(), "Ошибка сохранения отключения локального MCP: "+err.Error())
					return
				}
				a.config = next
				delete(a.localTrackers, id)
				a.refreshLocalProjects()
			})
		},
	}
	a.refreshLocalProjects()
	a.operations.Go(func() { a.local.run(a.ctx) })
}

func (a *application) recordLocalStatusEvent(project syncclient.Project, status syncclient.ProjectStatus) {
	tracker := a.localTrackers[project.LocalProjectID]
	if tracker == nil {
		tracker = &localEventTracker{}
		a.localTrackers[project.LocalProjectID] = tracker
	}

	switch status.State {
	case "indexing":
		if !tracker.inProgress {
			startedAt := time.Now()
			if status.IndexingStartedAt != nil && !status.IndexingStartedAt.IsZero() {
				startedAt = status.IndexingStartedAt.Local()
			}
			tracker.inProgress = true
			tracker.startedAt = startedAt
			a.recordEvent(startedAt, fmt.Sprintf("[%s] Локальный MCP: начато индексирование", project.Name))
		}
	case "ready":
		tracker.lastError = ""
		var indexedNano int64
		completedAt := time.Now()
		if status.IndexedAt != nil && !status.IndexedAt.IsZero() {
			indexedNano = status.IndexedAt.UnixNano()
			completedAt = status.IndexedAt.Local()
		}
		key := fmt.Sprintf("%s|%d", status.Version, indexedNano)
		if key != tracker.lastCompletedKey {
			if !tracker.inProgress && status.IndexingStartedAt != nil && !status.IndexingStartedAt.IsZero() && status.LastBuildKind == "full" {
				a.recordEvent(status.IndexingStartedAt.Local(), fmt.Sprintf("[%s] Локальный MCP: начато холодное индексирование", project.Name))
			}
			var elapsed time.Duration
			if status.LastBuildDurationMs > 0 {
				elapsed = time.Duration(status.LastBuildDurationMs) * time.Millisecond
			} else if !tracker.startedAt.IsZero() {
				elapsed = completedAt.Sub(tracker.startedAt)
			}
			action := "индексирование завершено"
			switch status.LastBuildKind {
			case "full":
				action = "холодное индексирование завершено"
			case "restore":
				action = "индекс восстановлен из кэша"
			case "delta":
				action = "обновление индекса завершено"
			}
			detail := ""
			if status.LastBuildKind == "delta" && status.DocumentsRead > 0 {
				detail = fmt.Sprintf(" (обновлено модулей: %d)", status.DocumentsRead)
			} else if status.Documents > 0 {
				detail = fmt.Sprintf(" (модулей: %d)", status.Documents)
			}
			msg := fmt.Sprintf("[%s] Локальный MCP: %s за %s%s", project.Name, action, syncclient.FormatDuration(elapsed), detail)
			a.recordEvent(completedAt, msg)
			tracker.lastCompletedKey = key
		}
		tracker.inProgress = false
	case "unavailable":
		tracker.inProgress = false
		if status.Message != "" && status.Message != tracker.lastError {
			tracker.lastError = status.Message
			a.recordEvent(time.Now(), fmt.Sprintf("Ошибка локального MCP [%s]: %s", project.Name, status.Message))
		}
	}
}

func (a *application) refreshLocalProjects() {
	a.local.update(a.config)
	a.updateLocalHeader()
	a.refreshList()
}

func (a *application) localMessage(project syncclient.Project) string {
	if !project.EnableLocal {
		return ""
	}
	if slices.Contains(a.config.LocalRemovals, project.LocalProjectID) {
		return "завершение отключения…"
	}
	status := a.localProgress[project.LocalProjectID]
	switch status.State {
	case "ready":
		return "готов"
	case "indexing":
		return a.formatLocalIndexingProgress(project, status)
	case "unavailable":
		if status.Message != "" {
			return "ошибка: " + strings.Join(strings.Fields(status.Message), " ")
		}
		return "проект недоступен"
	default:
		if !a.detectLocalCapabilities().Available {
			return "комплект MCP не найден"
		}
		return "ожидание запуска"
	}
}

func (a *application) formatLocalIndexingProgress(project syncclient.Project, status syncclient.ProjectStatus) string {
	var started time.Time
	if status.IndexingStartedAt != nil && !status.IndexingStartedAt.IsZero() {
		started = status.IndexingStartedAt.Local()
	} else if tr := a.localTrackers[project.LocalProjectID]; tr != nil && !tr.startedAt.IsZero() {
		started = tr.startedAt
	}
	return syncclient.FormatIndexingStage(status.ProgressStage, status.ProgressCurrent, status.ProgressTotal, started)
}

func withProjectModes(project syncclient.Project, local, remote bool) syncclient.Project {
	if local && project.LocalProjectID == "" {
		project.LocalProjectID = newLocalProjectID()
	}
	project.EnableLocal, project.DisableRemote = local, !remote
	return project
}

func newLocalProjectID() string {
	var id [16]byte
	rand.Read(id[:])
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}

func enqueueLocalRemoval(config *syncclient.Config, project syncclient.Project) {
	if project.EnableLocal && !slices.Contains(config.LocalRemovals, project.LocalProjectID) {
		config.LocalRemovals = append(slices.Clone(config.LocalRemovals), project.LocalProjectID)
	}
}

func (a *application) editProjectModes() {
	index, _ := a.selected()
	if index < 0 || !a.available() || a.config.Projects[index].Removal != nil || a.isRemoving(a.config.Projects[index].Name) {
		return
	}
	project := a.config.Projects[index]
	modes := a.currentModesChoice()
	tileOpts := modeTileOptions(modes, false)
	tileOpts[0].Enabled = modes.localAvail || project.EnableLocal
	tileOpts[1].Enabled = modes.remoteAvail || !project.DisableRemote
	initialID := "remote"
	if project.EnableLocal {
		initialID = "local"
	}
	modeTiles := newChoiceTileGroup(tileOpts, initialID, nil)
	defer modeTiles.Dispose()

	var dialog *walk.Dialog
	var accept, cancel *walk.PushButton
	prompt := d.Dialog{
		AssignTo: &dialog, Title: "Режим репозитория", Icon: a.window.Icon(), MinSize: d.Size{Width: 520},
		Layout:        d.VBox{Margins: d.Margins{Left: 16, Top: 14, Right: 16, Bottom: 14}, Spacing: 10},
		DefaultButton: &accept, CancelButton: &cancel,
		Children: []d.Widget{
			d.Label{Text: project.Name + "  ·  " + project.Folder, EllipsisMode: d.EllipsisPath, NoPrefix: true, ToolTipText: project.Folder},
			d.Label{Text: "Режим подключения", Font: d.Font{Family: "Segoe UI", PointSize: 9, Bold: true}},
			modeTiles.widgetDecl(),
			d.Composite{Layout: d.HBox{MarginsZero: true}, Children: []d.Widget{
				d.HSpacer{},
				d.PushButton{AssignTo: &accept, Text: "Сохранить", MinSize: d.Size{Width: 96}, OnClicked: func() {
					selected := modeTiles.Selected()
					if selected != "local" && selected != "remote" {
						walk.MsgBox(dialog, title, "Выберите режим работы (либо уберите репозиторий из списка).", walk.MsgBoxIconWarning)
						return
					}
					p := withProjectModes(project, selected == "local", selected == "remote")
					next := a.config
					next.Projects = slices.Clone(next.Projects)
					next.Projects[index] = p
					if !p.EnableLocal {
						enqueueLocalRemoval(&next, project)
					}
					if err := saveConfig(a.dir, next); err != nil {
						a.errors.Error("Не удалось сохранить режимы репозитория", "error", err)
						walk.MsgBox(dialog, title, err.Error(), walk.MsgBoxIconError)
						return
					}
					a.config = next
					dialog.Accept()
				}},
				d.PushButton{AssignTo: &cancel, Text: "Отмена", MinSize: d.Size{Width: 96}, OnClicked: func() { dialog.Cancel() }},
			}},
		},
	}
	if err := prompt.Create(a.window); err != nil {
		a.showError(err)
		return
	}
	dialog.Starting().Attach(func() { _ = accept.SetFocus() })
	if dialog.Run() == walk.DlgCmdOK {
		current := a.config.Projects[index]
		if project.EnableLocal != current.EnableLocal {
			delete(a.localProgress, project.LocalProjectID)
			delete(a.localTrackers, project.LocalProjectID)
		}
		a.refreshLocalProjects()
		if project.DisableRemote != current.DisableRemote {
			a.restartWorkers()
		}
		a.recordEvent(time.Now(), fmt.Sprintf("Изменён режим [%s]: %s", project.Name, projectModeLabel(current)))
	}
}
