package syncclient

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const ProjectKindPlatformHelp = "platform_help"

// PlatformHelpFiles lists the 1C:Enterprise syntax-helper HBK archives read by bsl-context.
var PlatformHelpFiles = []string{
	"shcntx_ru.hbk",
	"shcntx_root.hbk",
	"shlang_ru.hbk",
	"shlang_root.hbk",
	"shquery_ru.hbk",
	"shquery_root.hbk",
}

func IsPlatformHelpFile(name string) bool {
	if strings.Contains(name, "/") || strings.Contains(name, `\`) {
		return false
	}
	return slices.Contains(PlatformHelpFiles, strings.ToLower(name))
}

// PlatformHelpFilesInDir validates that dir contains shcntx_ru.hbk and returns
// the sorted list of recognized 1C syntax-helper .hbk files found in dir.
func PlatformHelpFilesInDir(dir string) ([]string, error) {
	if err := CheckFolder(dir); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var found []string
	hasMain := false
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !IsPlatformHelpFile(name) {
			continue
		}
		info, statErr := entry.Info()
		if statErr != nil || !info.Mode().IsRegular() {
			continue
		}
		found = append(found, name)
		if strings.EqualFold(name, "shcntx_ru.hbk") {
			hasMain = true
		}
	}
	if !hasMain {
		return nil, errors.New("в выбранной папке не найден основной файл справки shcntx_ru.hbk; укажите файл shcntx_ru.hbk из каталога bin установленной платформы 1С")
	}
	slices.SortFunc(found, func(a, b string) int {
		return strings.Compare(strings.ToLower(a), strings.ToLower(b))
	})
	return found, nil
}

// SuggestPlatformHelpName builds a readable repository name from a 1C platform bin path
// (e.g. C:\Program Files\1cv8\8.3.27.1786\bin -> platform-help-8-3-27-1786).
func SuggestPlatformHelpName(dir string) string {
	clean := filepath.Clean(dir)
	base := filepath.Base(clean)
	candidate := base
	if strings.EqualFold(base, "bin") {
		parent := filepath.Base(filepath.Dir(clean))
		if parent != "" && parent != "." && parent != string(filepath.Separator) {
			candidate = parent
		}
	}
	suffix := SuggestProjectName(candidate)
	if suffix == "" || suffix == "project" || suffix == "bin" {
		return "platform-help"
	}
	name := "platform-help-" + suffix
	if len(name) > 63 {
		name = strings.TrimRight(name[:63], "-_")
	}
	if !projectName.MatchString(name) {
		return "platform-help"
	}
	return name
}
