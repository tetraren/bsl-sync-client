//go:build windows

package data1c

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const (
	peMachineAMD64 = 0x8664
	peMachineI386  = 0x014C
)

type PlatformInstallation struct {
	Version      string
	BinDir       string
	WsapPath     string
	Arch         string // "amd64" | "x86" | "unknown"
	Compatible64 bool
}

// Discover1CPlatforms scans standard 1C installation roots for bin/wsap24.dll.
func Discover1CPlatforms() []PlatformInstallation {
	var roots []string
	for _, env := range []string{"ProgramFiles", "ProgramFiles(x86)"} {
		if v := strings.TrimSpace(os.Getenv(env)); v != "" {
			roots = append(roots, filepath.Join(v, "1cv8"))
		}
	}
	seen := make(map[string]bool)
	var out []PlatformInstallation
	for _, root := range roots {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			binDir := filepath.Join(root, entry.Name(), "bin")
			wsap := filepath.Join(binDir, "wsap24.dll")
			key := strings.ToLower(filepath.Clean(wsap))
			if seen[key] {
				continue
			}
			info, err := os.Stat(wsap)
			if err != nil || info.IsDir() {
				continue
			}
			seen[key] = true
			arch, _ := CheckPEArch(wsap)
			out = append(out, PlatformInstallation{
				Version:      entry.Name(),
				BinDir:       binDir,
				WsapPath:     wsap,
				Arch:         arch,
				Compatible64: arch == "amd64",
			})
		}
	}
	slices.SortFunc(out, func(a, b PlatformInstallation) int {
		return CompareVersions(b.Version, a.Version)
	})
	return out
}

// CompareVersions compares dot-separated numeric version strings (e.g. "8.3.27.2490" > "8.3.9.100").
func CompareVersions(a, b string) int {
	pa := parseVersionParts(a)
	pb := parseVersionParts(b)
	n := max(len(pa), len(pb))
	for i := 0; i < n; i++ {
		var va, vb int
		if i < len(pa) {
			va = pa[i]
		}
		if i < len(pb) {
			vb = pb[i]
		}
		if va < vb {
			return -1
		}
		if va > vb {
			return 1
		}
	}
	return strings.Compare(a, b)
}

func parseVersionParts(v string) []int {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	raw := strings.Split(v, ".")
	parts := make([]int, 0, len(raw))
	for _, s := range raw {
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil {
			break
		}
		parts = append(parts, n)
	}
	return parts
}

// MatchPlatformVersion selects a compatible 64-bit 1C platform matching requested version prefix
// (exact 4-part, 3-part branch, 2-part major, or newest when empty). Never silently substitutes a mismatch.
func MatchPlatformVersion(requested string, installed []PlatformInstallation) (PlatformInstallation, string, bool) {
	var compat []PlatformInstallation
	for _, p := range installed {
		if p.Compatible64 {
			compat = append(compat, p)
		}
	}
	if len(compat) == 0 {
		return PlatformInstallation{}, "Не найдена ни одна 64-битная платформа 1С с модулем wsap24.dll", false
	}
	slices.SortFunc(compat, func(a, b PlatformInstallation) int {
		return CompareVersions(b.Version, a.Version)
	})

	req := strings.TrimSpace(requested)
	if req == "" {
		return compat[0], "", true
	}
	reqParts := parseVersionParts(req)
	if len(reqParts) == 0 {
		return PlatformInstallation{}, fmt.Sprintf("Не удалось разобрать версию платформы %q — выберите вручную", req), false
	}
	for _, p := range compat {
		pParts := parseVersionParts(p.Version)
		if len(reqParts) >= 4 {
			if len(pParts) == len(reqParts) && slices.Equal(pParts, reqParts) {
				return p, "", true
			}
			continue
		}
		if len(pParts) >= len(reqParts) && slices.Equal(pParts[:len(reqParts)], reqParts) {
			return p, "", true
		}
	}
	return PlatformInstallation{}, fmt.Sprintf("Платформа 1С версии %s (64-bit с wsap24.dll) не найдена — выберите вручную", req), false
}

// CheckPEArch inspects the Windows PE header machine type of a DLL/EXE.
func CheckPEArch(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "unknown", err
	}
	defer f.Close()

	var dos [64]byte
	if _, err := io.ReadFull(f, dos[:]); err != nil {
		return "unknown", err
	}
	if dos[0] != 'M' || dos[1] != 'Z' {
		return "unknown", errors.New("not a PE file")
	}
	peOffset := int64(binary.LittleEndian.Uint32(dos[60:64]))
	if _, err := f.Seek(peOffset, io.SeekStart); err != nil {
		return "unknown", err
	}
	var peHdr [6]byte
	if _, err := io.ReadFull(f, peHdr[:]); err != nil {
		return "unknown", err
	}
	if string(peHdr[0:4]) != "PE\x00\x00" {
		return "unknown", errors.New("invalid PE signature")
	}
	machine := binary.LittleEndian.Uint16(peHdr[4:6])
	switch machine {
	case peMachineAMD64:
		return "amd64", nil
	case peMachineI386:
		return "x86", nil
	default:
		return fmt.Sprintf("0x%04x", machine), nil
	}
}

// ValidateWsap64 verifies that platformBinDir contains a 64-bit wsap24.dll.
func ValidateWsap64(platformBinDir string) (string, error) {
	binDir := strings.TrimSpace(platformBinDir)
	if binDir == "" {
		return "", errors.New("не указан каталог платформы 1С (bin)")
	}
	wsap := filepath.Join(binDir, "wsap24.dll")
	info, err := os.Stat(wsap)
	if err != nil || info.IsDir() {
		return "", fmt.Errorf("в каталоге %s не найден wsap24.dll (установите компонент 1С «Модули расширения веб-сервера»)", binDir)
	}
	arch, err := CheckPEArch(wsap)
	if err != nil {
		return "", fmt.Errorf("не удалось проверить архитектуру %s: %w", wsap, err)
	}
	if arch != "amd64" {
		return "", fmt.Errorf("wsap24.dll имеет архитектуру %s, требуется 64-битная платформа 1С (amd64)", arch)
	}
	return wsap, nil
}
