package patchdiff

import (
	"context"
	"encoding/xml"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"bsl-sync-client/projectindex"
)

const (
	Platform8327 = "8.3.27"
	Platform851  = "8.5.1"
)

// ConfigInfo describes the metadata container read from Configuration.xml.
type ConfigInfo struct {
	UUID     string
	Ext      string // ".cf" or ".cfe"
	Platform string // "8.3.27" or "8.5.1"
}

// DiffResult summarizes the current patchable changes for one MD repository.
type DiffResult struct {
	HasBaseline bool
	Changes     []FileChange // Added or Modified (eligible for patch)
	Deleted     []FileChange // Deleted (unsupported in partial CF, shown as warning)
	ObjectCount int          // Distinct changed top-level metadata objects
	Pending     *SnapshotInfo
}

// ReadConfigInfo inspects Configuration.xml in folder to extract UUID, container
// extension (.cf / .cfe), and default platform version (8.3.27 / 8.5.1).
func ReadConfigInfo(folder string) (ConfigInfo, error) {
	f, err := os.Open(filepath.Join(folder, "Configuration.xml"))
	if err != nil {
		return ConfigInfo{}, err
	}
	defer f.Close()

	var md struct {
		Version string `xml:"version,attr"`
		Config  struct {
			UUID    string  `xml:"uuid,attr"`
			Purpose *string `xml:"Properties>ConfigurationExtensionPurpose"`
		} `xml:"Configuration"`
	}
	if err := xml.NewDecoder(f).Decode(&md); err != nil {
		return ConfigInfo{}, err
	}
	if md.Config.UUID == "" {
		return ConfigInfo{}, errors.New("в Configuration.xml отсутствует идентификатор конфигурации")
	}
	ext := ".cf"
	if md.Config.Purpose != nil {
		ext = ".cfe"
	}
	platform := Platform8327
	if strings.TrimSpace(md.Version) == "2.21" {
		platform = Platform851
	}
	return ConfigInfo{
		UUID:     md.Config.UUID,
		Ext:      ext,
		Platform: platform,
	}, nil
}

// IsIgnoredDiffPath reports whether a relative path should be excluded from
// patch diff tracking (export manifests, vendor parent configs, and service directories).
func IsIgnoredDiffPath(rel string) bool {
	rel = normalizeRelPath(rel)
	if rel == "" {
		return true
	}
	lowerRel := strings.ToLower(rel)
	if lowerRel == "configdumpinfo.xml" ||
		lowerRel == "ext/parentconfigurations" ||
		strings.HasPrefix(lowerRel, "ext/parentconfigurations/") ||
		lowerRel == "ext/parentconfigurations.bin" {
		return true
	}
	for _, seg := range strings.Split(rel, "/") {
		lower := strings.ToLower(seg)
		if strings.HasPrefix(lower, ".") || lower == "bsl-sync-data" ||
			strings.HasPrefix(lower, ".bslunpack-tmp-") || strings.HasPrefix(lower, ".bslunpack-pack-") {
			return true
		}
	}
	return false
}

func skipDiffEntry(rel string) bool {
	norm := normalizeRelPath(rel)
	lowerRel := strings.ToLower(norm)
	if lowerRel == "ext/parentconfigurations" ||
		strings.HasPrefix(lowerRel, "ext/parentconfigurations/") ||
		lowerRel == "ext/parentconfigurations.bin" {
		return true
	}
	base := strings.ToLower(path.Base(norm))
	if strings.HasPrefix(base, ".") || base == "bsl-sync-data" ||
		strings.HasPrefix(base, ".bslunpack-tmp-") || strings.HasPrefix(base, ".bslunpack-pack-") {
		return true
	}
	return false
}

// ScanDirectory scans an MD XML directory and returns relative path -> sha256.
// When known (loaded from sync.db fs_observations) is provided, unchanged files
// reuse cached hashes without re-reading file contents.
func ScanDirectory(ctx context.Context, folder string, known map[string]projectindex.File) (map[string]string, error) {
	root, err := os.OpenRoot(folder)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	files := make(map[string]string)
	options := projectindex.ScanTreeOptions{
		Skip: skipDiffEntry,
		Select: func(name string) bool {
			return !IsIgnoredDiffPath(name)
		},
		Read: func(ctx context.Context, dir *os.Root, leaf, name string, info fs.FileInfo, buffer []byte) (projectindex.File, error) {
			if cached, ok := known[name]; ok && cached.SHA256 != "" && cached.MatchesInfo(dir, leaf, info) {
				return cached, nil
			}
			return projectindex.ReadObserved(ctx, dir, leaf, info, buffer, nil)
		},
	}
	if len(known) > 0 {
		options.DirectoryWorkers = min(8, runtime.GOMAXPROCS(0))
	}
	err = projectindex.ScanTree(ctx, root, min(4, runtime.GOMAXPROCS(0)), options, func(name string, file projectindex.File) error {
		rel := normalizeRelPath(name)
		if rel != "" && !IsIgnoredDiffPath(rel) {
			files[rel] = file.SHA256
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}

// ComputeDiff compares baseline hashes with current disk hashes.
// Ignored paths (such as ConfigDumpInfo.xml) are skipped on both sides.
func ComputeDiff(baseline, current map[string]string) (changes []FileChange, deleted []FileChange, objectCount int) {
	objs := make(map[string]struct{})
	for rawPath, curHash := range current {
		rel := normalizeRelPath(rawPath)
		if IsIgnoredDiffPath(rel) {
			continue
		}
		baseHash, existed := baseline[rel]
		if !existed {
			objKey := ObjectKeyForPath(rel)
			changes = append(changes, FileChange{
				Path:      rel,
				SHA256:    curHash,
				Kind:      ChangeAdded,
				ObjectKey: objKey,
			})
			objs[objKey] = struct{}{}
		} else if baseHash != curHash {
			objKey := ObjectKeyForPath(rel)
			changes = append(changes, FileChange{
				Path:      rel,
				SHA256:    curHash,
				Kind:      ChangeModified,
				ObjectKey: objKey,
			})
			objs[objKey] = struct{}{}
		}
	}
	for rawPath := range baseline {
		rel := normalizeRelPath(rawPath)
		if IsIgnoredDiffPath(rel) {
			continue
		}
		if _, exists := current[rel]; !exists {
			deleted = append(deleted, FileChange{
				Path:      rel,
				Kind:      ChangeDeleted,
				ObjectKey: ObjectKeyForPath(rel),
			})
		}
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].Path < changes[j].Path })
	sort.Slice(deleted, func(i, j int) bool { return deleted[i].Path < deleted[j].Path })
	return changes, deleted, len(objs)
}
