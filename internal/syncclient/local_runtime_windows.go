package syncclient

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	localHubAddress = "127.0.0.1:39500"
	LocalMCPURL     = "http://" + localHubAddress + "/mcp"
	controlHeader   = "X-BSL-Hub-Token"
)

var (
	tomcatPort             = regexp.MustCompile(`Tomcat started on port ([0-9]+) \(http\)`)
	ErrLocalProjectMissing = errors.New("локальный проект не зарегистрирован")
)

type RuntimeConfig struct {
	ExecutableDir       string
	DataDir             string
	HubAddress          string
	JavaHeap            string
	JavaCPUs            int
	VerifyOnStartup     bool
	DataPrivacyPolicy   string
	DataPrivacySaltFile string
	CodeRedactMode      string
	CodeRedactRulesFile string
	StartupTimeout      time.Duration
}

type LocalCapabilities struct {
	Available       bool
	UnpackAvailable bool
	JavaPath        string
	JarPath         string
	HubPath         string
	UnpackPath      string
	Missing         []string
	SuiteVersion    string
	HubVersion      string
	AnalyzerVersion string
	JavaVersion     string
}

func DetectLocalCapabilities(executableDir string) LocalCapabilities {
	exe, err := filepath.Abs(executableDir)
	if err != nil {
		exe = executableDir
	}
	caps := LocalCapabilities{
		JavaPath:   filepath.Join(exe, "java", "bin", "java.exe"),
		JarPath:    filepath.Join(exe, "bslls-sqlite.jar"),
		HubPath:    filepath.Join(exe, "bsl-sync-hub.exe"),
		UnpackPath: filepath.Join(exe, "bslunpack.exe"),
	}
	check := func(path, label string) bool {
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			if label != "" {
				caps.Missing = append(caps.Missing, label)
			}
			return false
		}
		return true
	}
	hasJar := check(caps.JarPath, "bslls-sqlite.jar")
	hasHub := check(caps.HubPath, "bsl-sync-hub.exe")
	hasJava := check(caps.JavaPath, "java\\bin\\java.exe")
	caps.Available = hasJar && hasHub && hasJava
	caps.UnpackAvailable = check(caps.UnpackPath, "")

	if raw, err := os.ReadFile(filepath.Join(exe, "versions.json")); err == nil {
		raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
		var manifest struct {
			Version    string `json:"version"`
			Package    string `json:"package"`
			Components []struct {
				File    string `json:"file"`
				Version string `json:"version"`
			} `json:"components"`
		}
		if json.Unmarshal(raw, &manifest) == nil {
			caps.SuiteVersion = extractSuiteVersionFromManifest(manifest.Version, manifest.Package)
			for _, item := range manifest.Components {
				switch strings.ToLower(item.File) {
				case "bslls-sqlite.jar", "bsllsmod.jar":
					caps.AnalyzerVersion = item.Version
				case "bsl-sync-hub.exe":
					caps.HubVersion = item.Version
				case "java/bin/java.exe":
					caps.JavaVersion = item.Version
				}
			}
		}
	}
	return caps
}

type LocalRuntime struct {
	mu              sync.Mutex
	job             windows.Handle
	procs           []*os.Process
	processes       []<-chan struct{}
	exited          chan error
	client          *http.Client
	base            string
	token           string
	tokenFile       string
	hubVersion      string
	analyzerVersion string
	javaHeap        string
	javaCPUs        int
}

type ProjectStatus struct {
	Name                string     `json:"name,omitempty"`
	Root                string     `json:"root,omitempty"`
	State               string     `json:"state"`
	Message             string     `json:"message"`
	Version             string     `json:"version,omitempty"`
	Snapshot            string     `json:"snapshot,omitempty"`
	IndexingStartedAt   *time.Time `json:"indexingStartedAt,omitempty"`
	IndexedAt           *time.Time `json:"indexedAt,omitempty"`
	LastBuildKind       string     `json:"lastBuildKind,omitempty"`
	LastBuildDurationMs int64      `json:"lastBuildDurationMs,omitempty"`
	Documents           int        `json:"documents,omitempty"`
	DocumentsRead       int        `json:"documentsRead,omitempty"`
	ProgressStage       string     `json:"progressStage,omitempty"`
	ProgressCurrent     int        `json:"progressCurrent,omitempty"`
	ProgressTotal       int        `json:"progressTotal,omitempty"`
}

func (r *LocalRuntime) HubVersion() string      { return r.hubVersion }
func (r *LocalRuntime) AnalyzerVersion() string { return r.analyzerVersion }
func (r *LocalRuntime) MCPURL() string          { return r.base + "/mcp" }
func (r *LocalRuntime) DataRelayEndpoint() (wsURL, token string) {
	return "ws" + strings.TrimPrefix(r.base, "http") + "/local/v1/data-relay", r.token
}
func (r *LocalRuntime) JavaHeap() string        { return r.javaHeap }
func (r *LocalRuntime) JavaCPUs() int           { return r.javaCPUs }

type memoryStatusEx struct {
	length               uint32
	memoryLoad           uint32
	totalPhys            uint64
	availPhys            uint64
	totalPageFile        uint64
	availPageFile        uint64
	totalVirtual         uint64
	availVirtual         uint64
	availExtendedVirtual uint64
}

var procGlobalMemoryStatusEx = windows.NewLazySystemDLL("kernel32.dll").NewProc("GlobalMemoryStatusEx")

func totalPhysicalMemoryBytes() uint64 {
	var st memoryStatusEx
	st.length = uint32(unsafe.Sizeof(st))
	ok, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&st)))
	if ok == 0 {
		return 0
	}
	return st.totalPhys
}

// AutoJavaHeap selects an aggressive yet safe -Xmx for local ERP indexing based on host RAM.
func AutoJavaHeap() string {
	const gib = uint64(1) << 30
	total := totalPhysicalMemoryBytes()
	switch {
	case total >= 24*gib:
		return "6144m"
	case total >= 14*gib:
		return "4096m"
	case total >= 10*gib:
		return "3072m"
	default:
		return "2400m"
	}
}

// AutoJavaCPUs selects the JVM ActiveProcessorCount for fast multi-core cold indexing without freezing the desktop.
func AutoJavaCPUs() int {
	return min(8, max(2, runtime.NumCPU()))
}

func EffectiveJavaHeap(configured string) string {
	if trimmed := strings.TrimSpace(configured); trimmed != "" {
		return trimmed
	}
	return AutoJavaHeap()
}

func isOpenJ9Runtime(javaHome string) bool {
	raw, err := os.ReadFile(filepath.Join(javaHome, "release"))
	if err != nil {
		return false
	}
	lower := strings.ToLower(string(raw))
	return strings.Contains(lower, "openj9") || strings.Contains(lower, "semeru")
}

func buildAnalyzerJavaArgs(javaHome, jar, data, temp, managed, index, tokenFile, heap string, cpus int) ([]string, error) {
	var javaArgs []string
	if isOpenJ9Runtime(javaHome) {
		scc := filepath.Join(data, "scc")
		if err := os.MkdirAll(scc, 0700); err != nil {
			return nil, err
		}
		javaArgs = append(javaArgs,
			"-Xms128m",
			"-Xmx"+heap,
			"-XX:ActiveProcessorCount="+strconv.Itoa(cpus),
			"-XX:+IdleTuningGcOnIdle",
			"-XX:+IdleTuningCompactOnIdle",
			"-XX:IdleTuningMinIdleWaitTime=30",
			"-Xshareclasses:name=bslls-sqlite,cacheDir="+scc+",nonfatal",
			"-Xscmx160m",
			"-Xscmaxaot48m",
		)
	} else {
		javaArgs = append(javaArgs,
			"-XX:+UseCompactObjectHeaders",
			"-Xmx"+heap,
			"-XX:ActiveProcessorCount="+strconv.Itoa(cpus),
		)
	}
	javaArgs = append(javaArgs,
		"-Dserver.address=127.0.0.1",
		"-Dserver.port=0",
		"-Djava.io.tmpdir="+temp,
		"-Duser.home="+data,
		"--enable-native-access=ALL-UNNAMED",
		"-jar", jar,
		"mcp", "--protocol", "streamable", "--hub-managed",
		"--hub-external-roots",
		"--hub-workspace-root", managed,
		"--hub-cache-root", index,
		"--hub-control-token-file", tokenFile,
	)
	return javaArgs, nil
}

func EffectiveJavaCPUs(configured int) int {
	if configured > 0 {
		return configured
	}
	return AutoJavaCPUs()
}

type RefreshRequest struct {
	Paths []string `json:"paths,omitempty"`
	Full  bool     `json:"full,omitempty"`
}

func StartLocalRuntime(parent context.Context, cfg RuntimeConfig) (*LocalRuntime, error) {
	if cfg.ExecutableDir == "" || cfg.DataDir == "" {
		return nil, errors.New("не заданы каталоги локального комплекта MCP")
	}
	if cfg.HubAddress == "" {
		cfg.HubAddress = localHubAddress
	}
	if cfg.StartupTimeout <= 0 {
		cfg.StartupTimeout = 45 * time.Second
	}
	ctx, cancel := context.WithTimeout(parent, cfg.StartupTimeout)
	defer cancel()
	exe, err := filepath.Abs(cfg.ExecutableDir)
	if err != nil {
		return nil, err
	}
	if resolved, err := ResolveWindowsPath(exe); err == nil {
		exe = resolved
	}
	data, err := filepath.Abs(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(data, 0700); err != nil {
		return nil, err
	}
	if resolved, err := ResolveWindowsPath(data); err == nil {
		data = resolved
	}
	java := filepath.Join(exe, "java", "bin", "java.exe")
	jar := filepath.Join(exe, "bslls-sqlite.jar")
	hub := filepath.Join(exe, "bsl-sync-hub.exe")
	for _, file := range []string{java, jar, hub} {
		info, err := os.Stat(file)
		if err != nil {
			return nil, fmt.Errorf("не удалось открыть компонент локального MCP: %w", err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("компонент локального MCP должен быть файлом: %s", file)
		}
	}
	addr, err := net.ResolveTCPAddr("tcp", cfg.HubAddress)
	if err != nil {
		return nil, err
	}
	if !addr.IP.IsLoopback() {
		return nil, errors.New("локальный MCP должен слушать на loopback")
	}
	listener, err := net.ListenTCP("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("адрес локального MCP %s недоступен: %w", addr, err)
	}
	hubAddr := listener.Addr().String()
	_ = listener.Close()

	managed := filepath.Join(data, "managed")
	temp := filepath.Join(data, "tmp")
	logs := filepath.Join(data, "logs")
	index := filepath.Join(data, "index")
	for _, dir := range []string{managed, temp, logs, index} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, err
		}
	}
	entries, err := os.ReadDir(managed)
	if err != nil {
		return nil, err
	}
	if len(entries) != 0 {
		return nil, errors.New("служебный каталог managed локального MCP должен быть пустым")
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, err
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(job)
		return nil, err
	}
	var tokenBytes [32]byte
	rand.Read(tokenBytes[:])
	r := &LocalRuntime{
		job: job, exited: make(chan error, 2),
		client: &http.Client{Timeout: 4 * time.Second, Transport: &http.Transport{},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		token: hex.EncodeToString(tokenBytes[:]),
	}
	started := false
	defer func() {
		if !started {
			r.Stop()
		}
	}()
	if stale, err := filepath.Glob(filepath.Join(temp, "hub-control-*.token")); err == nil {
		for _, old := range stale {
			_ = os.Remove(old)
		}
	}
	credential, err := os.CreateTemp(temp, "hub-control-*.token")
	if err != nil {
		return nil, err
	}
	r.tokenFile = credential.Name()
	_, writeErr := credential.WriteString(r.token)
	if err := errors.Join(writeErr, credential.Close()); err != nil {
		return nil, err
	}

	heap := EffectiveJavaHeap(cfg.JavaHeap)
	cpus := EffectiveJavaCPUs(cfg.JavaCPUs)
	r.javaHeap = heap
	r.javaCPUs = cpus
	javaArgs, err := buildAnalyzerJavaArgs(filepath.Join(exe, "java"), jar, data, temp, managed, index, r.tokenFile, heap, cpus)
	if err != nil {
		return nil, err
	}
	analyzer := exec.Command(java, javaArgs...)
	analyzer.Dir = data
	analyzer.Env = os.Environ()
	portCh := make(chan string, 1)
	javaLog := filepath.Join(logs, "java.stdout.log")
	if err := r.start(analyzer, javaLog, portCh); err != nil {
		return nil, fmt.Errorf("запуск bslls-sqlite: %w", err)
	}
	select {
	case <-ctx.Done():
		return nil, fmt.Errorf("bslls-sqlite не сообщил HTTP-порт (%s): %w", javaLog, ctx.Err())
	case err := <-r.exited:
		return nil, err
	case port := <-portCh:
		r.base = "http://127.0.0.1:" + port
	}
	if err := r.waitHTTP(ctx, "/_hub/v1/capabilities", nil); err != nil {
		return nil, fmt.Errorf("bslls-sqlite не готов (%s): %w", javaLog, err)
	}

	verifyOnStart := "0"
	if cfg.VerifyOnStartup {
		verifyOnStart = "1"
	}
	server := exec.Command(hub)
	server.Dir = data
	hubEnv := append(os.Environ(), "BSL_HUB_LOCAL=1", "HUB_ADDR="+hubAddr, "BSL_ENDPOINT="+r.base+"/mcp",
		"BSL_HUB_CONTROL_TOKEN_FILE="+r.tokenFile, "BSL_LOCAL_DATA_DIR="+data, "BSL_HUB_CONTROL_URL="+r.base+"/_hub/v1",
		"BSL_LOCAL_VERIFY_ON_START="+verifyOnStart)
	if p := strings.TrimSpace(cfg.DataPrivacyPolicy); p != "" {
		hubEnv = append(hubEnv, "BSL_DATA_PRIVACY_POLICY="+p)
	}
	if sf := strings.TrimSpace(cfg.DataPrivacySaltFile); sf != "" {
		hubEnv = append(hubEnv, "BSL_DATA_PRIVACY_SALT_FILE="+sf)
	}
	if cm := strings.TrimSpace(cfg.CodeRedactMode); cm != "" {
		hubEnv = append(hubEnv, "BSL_CODE_REDACT_MODE="+cm)
	}
	if cr := strings.TrimSpace(cfg.CodeRedactRulesFile); cr != "" {
		hubEnv = append(hubEnv, "BSL_CODE_REDACT_RULES_FILE="+cr)
	}
	server.Env = hubEnv
	hubLog := filepath.Join(logs, "hub.log")
	if err := r.start(server, hubLog, nil); err != nil {
		return nil, fmt.Errorf("запуск локального BSL Hub: %w", err)
	}
	r.base = "http://" + hubAddr
	var health struct {
		HubVersion      string `json:"hubVersion"`
		AnalyzerVersion string `json:"analyzerVersion"`
	}
	if err := r.waitHTTP(ctx, "/healthz", &health); err != nil {
		return nil, fmt.Errorf("локальный BSL Hub не готов (%s): %w", hubLog, err)
	}
	r.hubVersion = health.HubVersion
	r.analyzerVersion = health.AnalyzerVersion
	started = true
	return r, nil
}

type portSpyWriter struct {
	mu    sync.Mutex
	out   io.Writer
	port  chan<- string
	buf   []byte
	found bool
}

func (w *portSpyWriter) Write(p []byte) (int, error) {
	n, err := w.out.Write(p)
	if n <= 0 {
		return n, err
	}
	w.mu.Lock()
	if !w.found {
		w.buf = append(w.buf, p[:n]...)
		for {
			idx := bytes.IndexByte(w.buf, '\n')
			if idx < 0 {
				if len(w.buf) > 16<<10 {
					w.buf = w.buf[len(w.buf)-4096:]
				}
				break
			}
			line := string(w.buf[:idx])
			w.buf = w.buf[idx+1:]
			if match := tomcatPort.FindStringSubmatch(line); match != nil {
				w.found = true
				w.buf = nil
				select {
				case w.port <- match[1]:
				default:
				}
				break
			}
		}
	}
	w.mu.Unlock()
	return n, err
}

func (r *LocalRuntime) start(cmd *exec.Cmd, logPath string, port chan<- string) error {
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	finish := func() { _ = log.Close() }
	var output io.Writer = log
	if port != nil {
		output = &portSpyWriter{out: log, port: port}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	cmd.Stdout, cmd.Stderr = output, output
	if err := cmd.Start(); err != nil {
		finish()
		return err
	}
	process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
	if err == nil {
		err = windows.AssignProcessToJobObject(r.job, process)
		_ = windows.CloseHandle(process)
	}
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		finish()
		return err
	}
	done := make(chan struct{})
	r.procs = append(r.procs, cmd.Process)
	r.processes = append(r.processes, done)
	go func() {
		defer close(done)
		err := cmd.Wait()
		finish()
		if err == nil {
			err = errors.New("процесс завершился")
		}
		select {
		case r.exited <- fmt.Errorf("%s (%s): %w", filepath.Base(cmd.Path), logPath, err):
		default:
		}
	}()
	return nil
}

func (r *LocalRuntime) waitHTTP(ctx context.Context, path string, out any) error {
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := r.request(ctx, http.MethodGet, path, nil, out); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-r.exited:
			return err
		case <-ticker.C:
		}
	}
}

func (r *LocalRuntime) request(ctx context.Context, method, path string, body any, out any) error {
	var data []byte
	if body != nil {
		var err error
		data, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, r.base+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set(controlHeader, r.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound && strings.HasPrefix(path, "/local/v1/projects/") {
		return ErrLocalProjectMissing
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		message := strings.TrimSpace(string(raw))
		var payload struct{ Message, Error string }
		if json.Unmarshal(raw, &payload) == nil {
			message = payload.Message
			if message == "" {
				message = payload.Error
			}
		}
		return fmt.Errorf("локальный BSL Hub HTTP %d: %s", resp.StatusCode, message)
	}
	if out != nil {
		return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
	}
	_, err = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return err
}

func projectPath(id string) string { return "/local/v1/projects/" + url.PathEscape(id) }

func (r *LocalRuntime) PutProject(ctx context.Context, id, name, root, kind string) error {
	payload := map[string]string{"name": name, "root": root}
	if kind != "" {
		payload["kind"] = kind
	}
	return r.request(ctx, http.MethodPut, projectPath(id), payload, nil)
}

func (r *LocalRuntime) GetProject(ctx context.Context, id string) (ProjectStatus, error) {
	var value ProjectStatus
	err := r.request(ctx, http.MethodGet, projectPath(id), nil, &value)
	return value, err
}

func (r *LocalRuntime) DeleteProject(ctx context.Context, id string) error {
	return r.request(ctx, http.MethodDelete, projectPath(id), nil, nil)
}

func (r *LocalRuntime) RefreshProject(ctx context.Context, id string, value RefreshRequest) error {
	return r.request(ctx, http.MethodPost, projectPath(id)+"/refresh", value, nil)
}

func (r *LocalRuntime) Exited() <-chan error { return r.exited }

func (r *LocalRuntime) Stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.job == 0 && len(r.procs) == 0 && len(r.processes) == 0 {
		return
	}
	r.client.CloseIdleConnections()
	if r.job != 0 {
		_ = windows.TerminateJobObject(r.job, 1)
		_ = windows.CloseHandle(r.job)
		r.job = 0
	}
	for _, proc := range r.procs {
		if proc != nil {
			_ = proc.Kill()
		}
	}
	r.procs = nil
	timeoutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, done := range r.processes {
		select {
		case <-done:
		case <-timeoutCtx.Done():
		}
	}
	r.processes = nil
	if r.tokenFile != "" {
		_ = os.Remove(r.tokenFile)
		r.tokenFile = ""
	}
}

// ResolveWindowsPath resolves Windows junctions and symlinks via GetFinalPathNameByHandle.
func ResolveWindowsPath(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	buffer := make([]uint16, 512)
	for {
		n, err := windows.GetFinalPathNameByHandle(windows.Handle(file.Fd()), &buffer[0], uint32(len(buffer)), 0)
		if err != nil {
			return "", err
		}
		if n >= uint32(len(buffer)) {
			buffer = make([]uint16, n+1)
			continue
		}
		resolved := windows.UTF16ToString(buffer[:n])
		if tail, ok := strings.CutPrefix(resolved, `\\?\UNC\`); ok {
			return `\\` + tail, nil
		}
		return strings.TrimPrefix(resolved, `\\?\`), nil
	}
}
