package syncclient

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestBuildAnalyzerJavaArgsOpenJ9AndHotSpot(t *testing.T) {
	openj9Home := t.TempDir()
	if err := os.WriteFile(filepath.Join(openj9Home, "release"), []byte("JAVA_VERSION=\"25.0.5.0.3\"\nMODULES=\"java.base openj9.sharedclasses\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	dataOpenJ9 := t.TempDir()
	args, err := buildAnalyzerJavaArgs(openj9Home, "bslls-sqlite.jar", dataOpenJ9, "tmp", "managed", "index", "tok", "2400m", 4)
	if err != nil {
		t.Fatalf("openj9 args error: %v", err)
	}
	if slices.Contains(args, "-XX:+UseCompactObjectHeaders") {
		t.Fatalf("OpenJ9 args must not contain HotSpot-only flag -XX:+UseCompactObjectHeaders: %v", args)
	}
	if !slices.Contains(args, "-XX:+IdleTuningGcOnIdle") {
		t.Fatalf("OpenJ9 args missing -XX:+IdleTuningGcOnIdle: %v", args)
	}
	hasSCC := false
	for _, a := range args {
		if strings.HasPrefix(a, "-Xshareclasses:name=bslls-sqlite,cacheDir=") {
			hasSCC = true
			break
		}
	}
	if !hasSCC {
		t.Fatalf("OpenJ9 args missing -Xshareclasses: %v", args)
	}

	hotspotHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(hotspotHome, "release"), []byte("JAVA_VERSION=\"25.0.5.1\"\nIMPLEMENTOR=\"Microsoft\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	argsHot, err := buildAnalyzerJavaArgs(hotspotHome, "bslls-sqlite.jar", t.TempDir(), "tmp", "managed", "index", "tok", "2400m", 4)
	if err != nil {
		t.Fatalf("hotspot args error: %v", err)
	}
	if !slices.Contains(argsHot, "-XX:+UseCompactObjectHeaders") {
		t.Fatalf("HotSpot args missing -XX:+UseCompactObjectHeaders: %v", argsHot)
	}
}
