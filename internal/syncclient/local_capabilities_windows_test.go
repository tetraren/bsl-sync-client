package syncclient

import (
	"bytes"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestSuggestProjectNameAndValidation(t *testing.T) {
	cases := []struct {
		folder string
		want   string
	}{
		{`C:\Projects\TestBSL`, "testbsl"},
		{`C:\Projects\ERP 2.6.2`, "erp-2-6-2"},
		{`C:\Projects\Бухгалтерия 3.0`, "buhgalteriya-3-0"},
		{`C:\Projects\___---___`, "project"},
	}
	for _, tc := range cases {
		got := SuggestProjectName(tc.folder)
		if got != tc.want {
			t.Fatalf("SuggestProjectName(%q) = %q, want %q", tc.folder, got, tc.want)
		}
		if err := ValidateProject(Project{Name: got, Folder: `C:\Projects\Demo`}); err != nil {
			t.Fatalf("suggested name %q failed validation: %v", got, err)
		}
	}
}

func TestFormatDuration(t *testing.T) {
	if got := FormatDuration(1200 * time.Millisecond); got != "1,2 с" {
		t.Fatalf("got %q", got)
	}
	if got := FormatDuration(45 * time.Second); got != "45 с" {
		t.Fatalf("got %q", got)
	}
	if got := FormatDuration(4*time.Minute + 42*time.Second); got != "4 мин 42 с" {
		t.Fatalf("got %q", got)
	}
}

func TestDetectLocalCapabilities(t *testing.T) {
	dir := t.TempDir()
	caps := DetectLocalCapabilities(dir)
	if caps.Available || caps.UnpackAvailable || len(caps.Missing) != 3 {
		t.Fatalf("empty dir caps = %+v", caps)
	}
	if err := os.MkdirAll(filepath.Join(dir, "java", "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"bsllsmod.jar", "bsl-sync-hub.exe", "bslunpack.exe", filepath.Join("java", "bin", "java.exe")} {
		if err := os.WriteFile(filepath.Join(dir, rel), []byte("ok"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	manifest := `{"components":[{"file":"bsllsmod.jar","version":"1.1.0-rc.9-try2.27"},{"file":"bsl-sync-hub.exe","version":"0.4.7"}]}`
	if err := os.WriteFile(filepath.Join(dir, "versions.json"), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	caps = DetectLocalCapabilities(dir)
	if !caps.Available || !caps.UnpackAvailable || len(caps.Missing) != 0 {
		t.Fatalf("populated dir caps = %+v", caps)
	}
	if caps.AnalyzerVersion != "1.1.0-rc.9-try2.27" || caps.HubVersion != "0.4.7" {
		t.Fatalf("versions = %+v", caps)
	}
}

func TestAutoJavaDefaults(t *testing.T) {
	heap := AutoJavaHeap()
	switch heap {
	case "2400m", "3072m", "4096m", "6144m":
	default:
		t.Fatalf("unexpected AutoJavaHeap = %q", heap)
	}
	cpus := AutoJavaCPUs()
	if cpus < 2 || cpus > 8 {
		t.Fatalf("unexpected AutoJavaCPUs = %d", cpus)
	}
	t.Logf("host auto JVM defaults: -Xmx%s, ActiveProcessorCount=%d", heap, cpus)
	if got := EffectiveJavaHeap(" 5120m "); got != "5120m" {
		t.Fatalf("EffectiveJavaHeap override = %q", got)
	}
	if got := EffectiveJavaHeap(""); got != heap {
		t.Fatalf("EffectiveJavaHeap empty = %q, want %q", got, heap)
	}
	if got := EffectiveJavaCPUs(4); got != 4 {
		t.Fatalf("EffectiveJavaCPUs override = %d", got)
	}
	if got := EffectiveJavaCPUs(0); got != cpus {
		t.Fatalf("EffectiveJavaCPUs zero = %d, want %d", got, cpus)
	}
}

func TestLocalChangedPathIgnoresUnrelatedFiles(t *testing.T) {
	if got, keep := localChangedPath("notes.txt", false); keep || got != "" {
		t.Fatalf("notes.txt should be ignored, got (%q, %v)", got, keep)
	}
	if got, keep := localChangedPath("Catalogs/A/Ext/Module.bsl", false); !keep || got != "Catalogs/A/Ext/Module.bsl" {
		t.Fatalf("bsl add should be kept, got (%q, %v)", got, keep)
	}
	if got, keep := localChangedPath("Forms/F/Form.form", true); !keep || got != "Forms/F/Form.form" {
		t.Fatalf("form should be kept, got (%q, %v)", got, keep)
	}
	if got, keep := localChangedPath("Catalogs/RemovedDir", false); !keep || got != "" {
		t.Fatalf("dir remove should trigger full reconcile, got (%q, %v)", got, keep)
	}
}

func TestPortSpyWriterExtractsPortAndPassesThrough(t *testing.T) {
	var sink bytes.Buffer
	portCh := make(chan string, 1)
	w := &portSpyWriter{out: &sink, port: portCh}
	chunks := []string{
		"INFO main Starting...\n",
		"INFO main Tomcat started on port ",
		"54321 (http) with context path '/'\n",
		"INFO main Ready\n",
	}
	for _, chunk := range chunks {
		if _, err := w.Write([]byte(chunk)); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}
	select {
	case port := <-portCh:
		if port != "54321" {
			t.Fatalf("port = %q, want 54321", port)
		}
	default:
		t.Fatal("expected tomcat port to be detected")
	}
	if sink.String() != "INFO main Starting...\nINFO main Tomcat started on port 54321 (http) with context path '/'\nINFO main Ready\n" {
		t.Fatalf("unexpected sink content: %q", sink.String())
	}
}

func TestLocalRuntimeStopTerminatesChildAndDeletesToken(t *testing.T) {
	dir := t.TempDir()
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		t.Fatalf("CreateJobObject: %v", err)
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(job)
		t.Fatalf("SetInformationJobObject: %v", err)
	}
	tokenFile := filepath.Join(dir, "hub-control-test.token")
	if err := os.WriteFile(tokenFile, []byte("secret"), 0600); err != nil {
		_ = windows.CloseHandle(job)
		t.Fatal(err)
	}
	r := &LocalRuntime{
		job:       job,
		exited:    make(chan error, 2),
		client:    &http.Client{Timeout: time.Second},
		tokenFile: tokenFile,
	}
	cmd := exec.Command("cmd.exe", "/c", "ping -n 30 127.0.0.1 >nul")
	if err := r.start(cmd, filepath.Join(dir, "child.log"), make(chan string, 1)); err != nil {
		r.Stop()
		t.Fatalf("start child: %v", err)
	}
	pid := cmd.Process.Pid
	done := make(chan struct{})
	go func() {
		r.Stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("LocalRuntime.Stop() timed out waiting for child process termination")
	}
	if _, err := os.Stat(tokenFile); !os.IsNotExist(err) {
		t.Fatalf("expected token file to be removed, stat err=%v", err)
	}
	if handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid)); err == nil {
		wait, _ := windows.WaitForSingleObject(handle, 100)
		_ = windows.CloseHandle(handle)
		if wait != windows.WAIT_OBJECT_0 {
			t.Fatalf("child process %d is still alive after Stop()", pid)
		}
	}
}
