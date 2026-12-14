//go:build windows

package data1c

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

type jobObjectBasicProcessIDList struct {
	NumberOfAssignedProcesses uint32
	NumberOfProcessIdsInList  uint32
	ProcessIdList             [64]uintptr
}

const jobObjectBasicProcessIDListClass = 3

var (
	modKernel32                 = syscall.NewLazyDLL("kernel32.dll")
	procQueryInformationJobObj  = modKernel32.NewProc("QueryInformationJobObject")
)

type apacheRunner struct {
	apacheDir string
	runDir    string
	port      int
	token     string
	job       windows.Handle
	process   windows.Handle
	pid       uint32
}

// FindLiteApacheDir locates the bundled lite-apache directory near the client executable.
func FindLiteApacheDir(execDir string) string {
	candidates := []string{
		filepath.Join(execDir, "lite-apache"),
		filepath.Join(execDir, "apache"),
	}
	for _, dir := range candidates {
		if st, err := os.Stat(filepath.Join(dir, "bin", "httpd.exe")); err == nil && !st.IsDir() {
			return dir
		}
	}
	return ""
}

func startApacheRunner(apacheDir, runsRoot string, cfg DataSourceConfig) (*apacheRunner, error) {
	httpdExe := filepath.Join(apacheDir, "bin", "httpd.exe")
	if st, err := os.Stat(httpdExe); err != nil || st.IsDir() {
		return nil, fmt.Errorf("не найден lite-apache (%s)", httpdExe)
	}
	wsap, err := ValidateWsap64(cfg.PlatformBinDir)
	if err != nil {
		return nil, err
	}

	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		port, err := pickFreeLoopbackPort()
		if err != nil {
			lastErr = err
			continue
		}
		token, err := randomHexToken(32) // 256-bit
		if err != nil {
			return nil, err
		}
		runDir := filepath.Join(runsRoot, fmt.Sprintf("%s-%d-%d", sanitizeDirToken(cfg.ID), port, time.Now().UnixNano()))
		confPath, err := writeApacheConfigs(apacheDir, runDir, port, token, wsap, cfg)
		if err != nil {
			_ = os.RemoveAll(runDir)
			return nil, err
		}
		runner, err := launchApacheInJob(apacheDir, runDir, httpdExe, confPath, cfg.PlatformBinDir, port, token)
		if err == nil {
			return runner, nil
		}
		_ = os.RemoveAll(runDir)
		lastErr = err
	}
	return nil, fmt.Errorf("не удалось запустить lite-apache: %w", lastErr)
}

func writeApacheConfigs(apacheDir, runDir string, port int, token, wsap string, cfg DataSourceConfig) (string, error) {
	pubDir := filepath.Join(runDir, "pub")
	logsDir := filepath.Join(runDir, "logs")
	if err := os.MkdirAll(pubDir, 0700); err != nil {
		return "", err
	}
	if err := os.MkdirAll(logsDir, 0700); err != nil {
		return "", err
	}

	ibEscaped := xmlEscapeAttr(strings.TrimSpace(cfg.ConnectionString))
	reuse := cfg.EffectiveReuseSessions()

	vrd := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<point xmlns="http://v8.1c.ru/8.2/virtual-resource-system"
       xmlns:xs="http://www.w3.org/2001/XMLSchema"
       xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"
       base="/db"
       ib="%s"
       enableStandardOData="false">
	<ws pointEnableCommon="false" publishExtensionsByDefault="false"/>
	<httpServices publishByDefault="false" publishExtensionsByDefault="false">
		<service name="bsldata_API" rootUrl="bsl-data" enable="true" reuseSessions="%s" sessionMaxAge="30" poolSize="1" poolTimeout="5"/>
	</httpServices>
	<standardOdata enable="false" reuseSessions="dontuse" sessionMaxAge="20" poolSize="1" poolTimeout="5"/>
</point>
`, ibEscaped, reuse)

	vrdPath := filepath.Join(pubDir, "default.vrd")
	if err := os.WriteFile(vrdPath, []byte(vrd), 0600); err != nil {
		return "", err
	}

	modDir := filepath.ToSlash(filepath.Join(apacheDir, "modules"))
	httpdConf := fmt.Sprintf(`ServerRoot "%s"
PidFile "%s"
Listen 127.0.0.1:%d
ServerName 127.0.0.1:%d

LoadModule authz_core_module "%s/mod_authz_core.so"
LoadModule authz_host_module "%s/mod_authz_host.so"
LoadModule alias_module "%s/mod_alias.so"
LoadModule log_config_module "%s/mod_log_config.so"
LoadModule _1cws_module "%s"

ThreadsPerChild 8
MaxConnectionsPerChild 0
ErrorLog "%s"
LogLevel warn

<Directory />
    Require all denied
</Directory>

Alias "/db" "%s"
<Directory "%s">
    AllowOverride None
    Options None
    SetHandler 1c-application
    ManagedApplicationDescriptor "%s"
    Require all denied
</Directory>

<LocationMatch "^/db/hs/bsl-data(/|$)">
    <RequireAll>
        Require local
        Require expr "%%{HTTP:X-BSL-Token} == '%s'"
    </RequireAll>
</LocationMatch>
`,
		filepath.ToSlash(runDir),
		filepath.ToSlash(filepath.Join(logsDir, "httpd.pid")),
		port, port,
		modDir, modDir, modDir, modDir,
		filepath.ToSlash(wsap),
		filepath.ToSlash(filepath.Join(logsDir, "error.log")),
		filepath.ToSlash(pubDir),
		filepath.ToSlash(pubDir),
		filepath.ToSlash(vrdPath),
		token,
	)

	confPath := filepath.Join(runDir, "httpd.conf")
	if err := os.WriteFile(confPath, []byte(httpdConf), 0600); err != nil {
		return "", err
	}
	return confPath, nil
}

func launchApacheInJob(apacheDir, runDir, httpdExe, confPath, platformBinDir string, port int, token string) (*apacheRunner, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("CreateJobObject: %w", err)
	}
	var limit windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limit.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limit)),
		uint32(unsafe.Sizeof(limit)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return nil, fmt.Errorf("SetInformationJobObject: %w", err)
	}

	appPtr, err := windows.UTF16PtrFromString(httpdExe)
	if err != nil {
		_ = windows.CloseHandle(job)
		return nil, err
	}
	cmdLine := fmt.Sprintf(`"%s" -f "%s" -DFOREGROUND`, httpdExe, confPath)
	cmdPtr, err := windows.UTF16PtrFromString(cmdLine)
	if err != nil {
		_ = windows.CloseHandle(job)
		return nil, err
	}
	dirPtr, err := windows.UTF16PtrFromString(runDir)
	if err != nil {
		_ = windows.CloseHandle(job)
		return nil, err
	}

	envBlock := buildEnvBlock(platformBinDir, filepath.Join(apacheDir, "bin"))

	var si windows.StartupInfo
	si.Cb = uint32(unsafe.Sizeof(si))
	var pi windows.ProcessInformation

	flags := uint32(windows.CREATE_SUSPENDED | windows.CREATE_NO_WINDOW | windows.CREATE_UNICODE_ENVIRONMENT)
	if err := windows.CreateProcess(
		appPtr, cmdPtr, nil, nil, false, flags, &envBlock[0], dirPtr, &si, &pi,
	); err != nil {
		_ = windows.CloseHandle(job)
		return nil, fmt.Errorf("CreateProcess httpd: %w", err)
	}

	// Atomic assignment while primary thread is suspended -> mpm_winnt child cannot escape the JobObject.
	if err := windows.AssignProcessToJobObject(job, pi.Process); err != nil {
		_ = windows.TerminateProcess(pi.Process, 1)
		_ = windows.CloseHandle(pi.Thread)
		_ = windows.CloseHandle(pi.Process)
		_ = windows.CloseHandle(job)
		return nil, fmt.Errorf("AssignProcessToJobObject: %w", err)
	}
	if _, err := windows.ResumeThread(pi.Thread); err != nil {
		_ = windows.TerminateJobObject(job, 1)
		_ = windows.CloseHandle(pi.Thread)
		_ = windows.CloseHandle(pi.Process)
		_ = windows.CloseHandle(job)
		return nil, fmt.Errorf("ResumeThread: %w", err)
	}
	_ = windows.CloseHandle(pi.Thread)

	runner := &apacheRunner{
		apacheDir: apacheDir,
		runDir:    runDir,
		port:      port,
		token:     token,
		job:       job,
		process:   pi.Process,
		pid:       pi.ProcessId,
	}

	// Wait for loopback listener to open (or early exit).
	deadline := time.Now().Add(10 * time.Second)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	for time.Now().Before(deadline) {
		if st, _ := windows.WaitForSingleObject(pi.Process, 0); st == windows.WAIT_OBJECT_0 {
			errLog, _ := os.ReadFile(filepath.Join(runDir, "logs", "error.log"))
			_ = runner.Stop()
			msg := strings.TrimSpace(string(errLog))
			if msg == "" {
				msg = "httpd exited prematurely"
			}
			return nil, errors.New(msg)
		}
		conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return runner, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	_ = runner.Stop()
	return nil, fmt.Errorf("таймаут ожидания запуска lite-apache на %s", addr)
}

func (r *apacheRunner) BaseURL() string {
	return fmt.Sprintf("http://127.0.0.1:%d/db/hs/bsl-data", r.port)
}

func (r *apacheRunner) Token() string {
	return r.token
}

func (r *apacheRunner) Alive() bool {
	if r == nil || r.job == 0 {
		return false
	}
	return len(r.jobPIDs()) > 0
}

func (r *apacheRunner) jobPIDs() []uint32 {
	if r == nil || r.job == 0 {
		return nil
	}
	var list jobObjectBasicProcessIDList
	var retLen uint32
	ok, _, _ := procQueryInformationJobObj.Call(
		uintptr(r.job),
		uintptr(jobObjectBasicProcessIDListClass),
		uintptr(unsafe.Pointer(&list)),
		unsafe.Sizeof(list),
		uintptr(unsafe.Pointer(&retLen)),
	)
	if ok == 0 {
		return nil
	}
	n := int(list.NumberOfProcessIdsInList)
	if n > len(list.ProcessIdList) {
		n = len(list.ProcessIdList)
	}
	out := make([]uint32, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, uint32(list.ProcessIdList[i]))
	}
	return out
}

// Stop terminates the entire JobObject process tree, waits for exit confirmation, and removes temporary configs.
func (r *apacheRunner) Stop() error {
	if r == nil {
		return nil
	}
	var stopErr error
	if r.job != 0 {
		_ = windows.TerminateJobObject(r.job, 0)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if len(r.jobPIDs()) == 0 {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if rem := r.jobPIDs(); len(rem) > 0 {
			stopErr = fmt.Errorf("не удалось завершить дерево процессов lite-apache (остались PID: %v)", rem)
		}
		_ = windows.CloseHandle(r.job)
		r.job = 0
	}
	if r.process != 0 {
		_, _ = windows.WaitForSingleObject(r.process, 2000)
		_ = windows.CloseHandle(r.process)
		r.process = 0
	}
	if r.runDir != "" {
		_ = os.RemoveAll(r.runDir)
	}
	return stopErr
}

func buildEnvBlock(platformBinDir, apacheBinDir string) []uint16 {
	env := os.Environ()
	out := make([]string, 0, len(env)+1)
	pathSet := false
	prefix := platformBinDir + ";" + apacheBinDir
	for _, entry := range env {
		k, v, ok := strings.Cut(entry, "=")
		if ok && strings.EqualFold(k, "PATH") {
			out = append(out, "PATH="+prefix+";"+v)
			pathSet = true
		} else {
			out = append(out, entry)
		}
	}
	if !pathSet {
		out = append(out, "PATH="+prefix)
	}
	var block []uint16
	for _, entry := range out {
		u16, err := windows.UTF16FromString(entry)
		if err != nil {
			continue
		}
		block = append(block, u16...)
	}
	block = append(block, 0)
	return block
}

func pickFreeLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	addr := ln.Addr().(*net.TCPAddr)
	_ = ln.Close()
	return addr.Port, nil
}

func randomHexToken(numBytes int) (string, error) {
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func xmlEscapeAttr(s string) string {
	r := strings.NewReplacer("&", "&amp;", `"`, "&quot;", "<", "&lt;", ">", "&gt;")
	return r.Replace(s)
}

func sanitizeDirToken(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "db"
	}
	res := b.String()
	if len(res) > 32 {
		return res[:32]
	}
	return res
}
