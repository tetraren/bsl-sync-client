package syncclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	SuiteReleasesURL      = "https://github.com/tetraren/1c-bsl-mcp-suite/releases/"
	SuiteLatestReleaseURL = "https://github.com/tetraren/1c-bsl-mcp-suite/releases/latest"
	updateCheckTimeout    = 10 * time.Second
)

var (
	packageSuffixPattern  = regexp.MustCompile(`(?i)-(windows|linux|darwin)-(x64|amd64|arm64|x86)$`)
	packageVersionPattern = regexp.MustCompile(`-(\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?)$`)
)

// Semver represents a parsed MAJOR.MINOR.PATCH[-PRERELEASE] semantic version.
type Semver struct {
	Major int
	Minor int
	Patch int
	Pre   []string
}

// ParseSemver parses a strict semantic version with an optional leading "v".
func ParseSemver(raw string) (Semver, bool) {
	s := strings.TrimSpace(raw)
	if len(s) > 0 && (s[0] == 'v' || s[0] == 'V') {
		s = s[1:]
	}
	if s == "" {
		return Semver{}, false
	}
	if plus := strings.IndexByte(s, '+'); plus >= 0 {
		s = s[:plus]
	}
	core := s
	var pre []string
	if dash := strings.IndexByte(s, '-'); dash >= 0 {
		core = s[:dash]
		preStr := s[dash+1:]
		if preStr == "" {
			return Semver{}, false
		}
		pre = strings.Split(preStr, ".")
		for _, id := range pre {
			if id == "" {
				return Semver{}, false
			}
		}
	}
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return Semver{}, false
	}
	nums := make([]int, 3)
	for i, part := range parts {
		if part == "" || !allASCII(part, isDigit) {
			return Semver{}, false
		}
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return Semver{}, false
		}
		nums[i] = n
	}
	return Semver{
		Major: nums[0],
		Minor: nums[1],
		Patch: nums[2],
		Pre:   pre,
	}, true
}

// NormalizeSemver validates a semantic version and strips any leading "v" or whitespace.
func NormalizeSemver(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if len(s) > 0 && (s[0] == 'v' || s[0] == 'V') {
		s = s[1:]
	}
	if _, ok := ParseSemver(s); !ok {
		return "", false
	}
	return s, true
}

// CompareSemver returns -1 if a < b, 0 if a == b, and +1 if a > b per SemVer 2.0.0.
func CompareSemver(a, b Semver) int {
	if a.Major != b.Major {
		return cmpInt(a.Major, b.Major)
	}
	if a.Minor != b.Minor {
		return cmpInt(a.Minor, b.Minor)
	}
	if a.Patch != b.Patch {
		return cmpInt(a.Patch, b.Patch)
	}
	switch {
	case len(a.Pre) == 0 && len(b.Pre) == 0:
		return 0
	case len(a.Pre) == 0:
		return 1
	case len(b.Pre) == 0:
		return -1
	}
	n := min(len(a.Pre), len(b.Pre))
	for i := range n {
		ai, bi := a.Pre[i], b.Pre[i]
		if ai == bi {
			continue
		}
		aNum := allASCII(ai, isDigit)
		bNum := allASCII(bi, isDigit)
		switch {
		case aNum && bNum:
			av, _ := strconv.Atoi(ai)
			bv, _ := strconv.Atoi(bi)
			if av != bv {
				return cmpInt(av, bv)
			}
		case aNum:
			return -1
		case bNum:
			return 1
		default:
			return strings.Compare(ai, bi)
		}
	}
	return cmpInt(len(a.Pre), len(b.Pre))
}

// IsNewerVersion returns true strictly when remote > current as semantic versions.
func IsNewerVersion(remote, current string) bool {
	r, okR := ParseSemver(remote)
	c, okC := ParseSemver(current)
	if !okR || !okC {
		return false
	}
	return CompareSemver(r, c) > 0
}

func cmpInt(a, b int) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

func isDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func allASCII(s string, pred func(byte) bool) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !pred(s[i]) {
			return false
		}
	}
	return true
}

func extractSuiteVersionFromManifest(versionField, packageField string) string {
	if v, ok := NormalizeSemver(versionField); ok {
		return v
	}
	pkg := strings.TrimSpace(packageField)
	if pkg == "" {
		return ""
	}
	pkg = packageSuffixPattern.ReplaceAllString(pkg, "")
	if m := packageVersionPattern.FindStringSubmatch(pkg); len(m) == 2 {
		if v, ok := NormalizeSemver(m[1]); ok {
			return v
		}
	}
	return ""
}

// ReadSuiteVersion reads the BSLSuite version from versions.json located next to the executable.
func ReadSuiteVersion(executableDir string) string {
	if strings.TrimSpace(executableDir) == "" {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(executableDir, "versions.json"))
	if err != nil {
		return ""
	}
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	var manifest struct {
		Version string `json:"version"`
		Package string `json:"package"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return ""
	}
	return extractSuiteVersionFromManifest(manifest.Version, manifest.Package)
}

// CheckSuiteUpdate queries GitHub Releases for the latest BSLSuite tag and reports whether it is strictly newer.
func CheckSuiteUpdate(ctx context.Context, currentVersion string) (latestVersion string, available bool, err error) {
	return checkSuiteUpdateFromURL(ctx, nil, SuiteLatestReleaseURL, currentVersion)
}

func checkSuiteUpdateFromURL(ctx context.Context, transport http.RoundTripper, latestURL, currentVersion string) (string, bool, error) {
	if _, ok := ParseSemver(currentVersion); !ok {
		return "", false, nil
	}
	reqCtx, cancel := context.WithTimeout(ctx, updateCheckTimeout)
	defer cancel()

	client := &http.Client{
		Transport: transport,
		Timeout:   updateCheckTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, latestURL, nil)
	if err != nil {
		return "", false, err
	}
	req.Header.Set("User-Agent", "BSLSyncClient")
	req.Header.Set("Accept", "text/html")

	resp, err := client.Do(req)
	if err != nil {
		return "", false, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < 300 || resp.StatusCode >= 400 {
		return "", false, fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
	}
	tag, ok := extractReleaseTagFromLocation(resp.Header.Get("Location"))
	if !ok {
		return "", false, nil
	}
	normalized, ok := NormalizeSemver(tag)
	if !ok {
		return "", false, nil
	}
	return normalized, IsNewerVersion(normalized, currentVersion), nil
}

func extractReleaseTagFromLocation(location string) (string, bool) {
	location = strings.TrimSpace(location)
	if location == "" {
		return "", false
	}
	u, err := url.Parse(location)
	if err != nil {
		return "", false
	}
	const marker = "/releases/tag/"
	idx := strings.Index(u.Path, marker)
	if idx < 0 {
		return "", false
	}
	rest := strings.Trim(u.Path[idx+len(marker):], "/")
	if rest == "" || strings.Contains(rest, "/") {
		return "", false
	}
	if unescaped, err := url.PathUnescape(rest); err == nil {
		rest = unescaped
	}
	return strings.TrimSpace(rest), rest != ""
}
