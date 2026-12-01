package syncclient

import (
	"errors"
	"io/fs"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
)

const (
	Scope = "sync:write"

	DefaultCheckSeconds = 10
	MaxCheckSeconds     = 3600

	maxChanges     = 128
	maxPlanBytes   = 128 << 20
	maxModuleBytes = 20_433_526 // Twice the largest BSL module in Enterprise 2.6.2.76 EDT.
	maxXMLBytes    = 87_789_534 // Twice the largest XML file in the Enterprise 2.6.2.76 XML export.
)

var projectName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
var fileDigest = regexp.MustCompile(`^[a-f0-9]{64}$`)
var ownerID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
var deviceName = regexp.MustCompile(`^(CON|PRN|AUX|NUL|COM[1-9¹²³]|LPT[1-9¹²³])$`)

type Config struct {
	Hub        string `json:"hub"`
	HubVersion string `json:"hubVersion,omitempty"`
	// The public OAuth parameters are cached to restore a session across restarts.
	Issuer             string          `json:"issuer,omitempty"`
	ClientID           string          `json:"clientId,omitempty"`
	Projects           []Project       `json:"projects"`
	CheckSeconds       int             `json:"checkSeconds,omitempty"`
	EDTCLI             string          `json:"edtCli,omitempty"`
	EDTTempDir         string          `json:"edtTempDir,omitempty"`
	DisableUnpackCache bool            `json:"disableUnpackCache,omitempty"`
	Import             *ImportLocation `json:"import,omitempty"`
	Paused             bool            `json:"paused,omitempty"`
}

type ImportLocation struct {
	Source   string `json:"source"`
	Folder   string `json:"folder"`
	FolderID string `json:"folderId"`
}

func (c Config) CheckInterval() time.Duration {
	if c.CheckSeconds < 1 || c.CheckSeconds > MaxCheckSeconds {
		return DefaultCheckSeconds * time.Second
	}
	return time.Duration(c.CheckSeconds) * time.Second
}

type Project struct {
	Registration string   `json:"registration,omitempty"`
	Name         string   `json:"name"`
	Folder       string   `json:"folder"`
	FolderID     string   `json:"folderId,omitempty"`
	Removal      *Removal `json:"removal,omitempty"`
}

type Removal struct {
	Hub     string `json:"hub"`
	Version string `json:"version"`
	Owner   string `json:"owner,omitempty"`
}

func ValidateProject(p Project) error {
	if !projectName.MatchString(p.Name) {
		return errors.New("имя проекта должно содержать до 63 строчных латинских букв, цифр, дефисов или подчёркиваний и начинаться с буквы или цифры")
	}
	if !filepath.IsAbs(p.Folder) || filepath.Dir(filepath.Clean(p.Folder)) == filepath.Clean(p.Folder) {
		return errors.New("выберите отдельную папку исходников")
	}
	return nil
}

func httpsURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" ||
		u.ForceQuery || u.Fragment != "" || u.RawPath != "" || strings.HasSuffix(u.Path, "/") ||
		(u.Path != "" && path.Clean(u.Path) != u.Path) {
		return nil, errors.New("укажите HTTPS-адрес без параметров и завершающего слеша")
	}
	return u, nil
}

func ValidateConnection(c Config) error {
	hub, err := httpsURL(c.Hub)
	if err != nil || !strings.HasSuffix(hub.Path, "/sync") {
		return errors.New("адрес BSL Hub должен начинаться с https:// и оканчиваться на /sync")
	}
	return nil
}

type fileState struct {
	Size  int64  `json:"size"`
	Mtime int64  `json:"mtime"`
	Hash  string `json:"hash"`
	Stamp string `json:"-"`
}

type fileChange struct {
	Path           string `json:"path"`
	Action         string `json:"action"`
	Size           int64  `json:"size,omitempty"`
	SHA256         string `json:"sha256,omitempty"`
	PreviousSHA256 string `json:"previousSha256,omitempty"`
}

type batchChange struct {
	fileChange
	Mtime int64  `json:"mtime"`
	Stamp string `json:"-"`
}

type status struct {
	Indexing                 bool           `json:"indexing,omitempty"`
	IndexRetryAt             time.Time      `json:"indexRetryAt,omitzero"`
	IndexFailures            []indexFailure `json:"indexFailures,omitempty"`
	Project                  string         `json:"project"`
	Owner                    string         `json:"owner"`
	Version                  string         `json:"version"`
	Revision                 int64          `json:"revision"`
	LastPlanID               string         `json:"lastPlanId"`
	SyncState                string         `json:"syncState"`
	IndexState               string         `json:"indexState"`
	IndexedRevision          int64          `json:"indexedRevision"`
	PublishedRevision        int64          `json:"publishedRevision"`
	PublicationState         string         `json:"publicationState"`
	IndexedAt                *time.Time     `json:"indexedAt"`
	AnalyzerMemoryLimitBytes int64          `json:"analyzerMemoryLimitBytes,omitempty"`
}

type indexFailure struct {
	ID       int64     `json:"id"`
	Revision int64     `json:"revision"`
	At       time.Time `json:"at"`
	Reason   string    `json:"reason"`
}

func (f indexFailure) message() string {
	switch f.Reason {
	case "out_of_memory":
		return "BSL LS исчерпал память при индексации"
	case "interrupted":
		return "BSL LS перезапустился во время индексации"
	case "timeout":
		return "истекло время ожидания ответа BSL LS"
	default:
		return "BSL LS не завершил регистрацию рабочей папки"
	}
}

type plan struct {
	ID                string   `json:"planId"`
	Upload            []string `json:"upload"`
	BatchUpload       bool     `json:"batchUpload,omitempty"`
	BatchMaxFileBytes int64    `json:"batchMaxFileBytes,omitempty"`
}

func edtDescriptor(name string) bool {
	return name == ".project" || name == ".settings/org.eclipse.core.resources.prefs"
}

func fileLimit(name string) int64 {
	if edtDescriptor(name) || strings.EqualFold(name, "DT-INF/PROJECT.PMF") {
		return maxXMLBytes
	}
	base := strings.ToLower(path.Base(name))
	extension := path.Ext(base)
	if strings.HasSuffix(strings.TrimSuffix(base, extension), ".dt") {
		return 0
	}
	switch extension {
	case "":
		// EDT template payloads can contain extensionless images in _files.
		parts := strings.Split(strings.ToLower(name), "/")
		if len(parts) >= 7 && parts[0] == "src" {
			for i := 1; i+3 < len(parts); i++ {
				if parts[i] == "templates" && parts[i+2] == "_files" {
					return maxXMLBytes
				}
			}
		}
		return 0
	case ".bsl":
		return maxModuleBytes
	case ".mdo", ".form", ".cmi", ".cai", ".rights", ".dcss", ".dcs", ".dcssca", ".dcsat", ".xdto", ".schedule", ".mxlx", ".scheme", ".chart", ".aindex", ".wsdl", ".xsd", ".hpwa", ".style", ".scc", ".distr", ".htmldoc", ".addin", ".html", ".zip", ".png", ".txt", ".bin", ".svg", ".bmp", ".jpg", ".gif", ".ico":
		if strings.HasPrefix(strings.ToLower(name), "src/") {
			return maxXMLBytes
		}
		return 0
	case ".xml":
		switch base {
		case "secrets.xml", "credentials.xml", "passwords.xml":
			return 0
		}
		return maxXMLBytes
	default:
		return 0
	}
}

func skipSyncEntry(name string) bool {
	if name == ".settings" || edtDescriptor(name) {
		return false
	}
	return strings.HasPrefix(name, ".settings/") || skipDirectory(path.Base(name))
}

func skipDirectory(name string) bool {
	if strings.HasPrefix(name, ".") {
		return true
	}
	switch strings.ToLower(name) {
	case "bin", "obj", "node_modules", "bsl-sync-data":
		return true
	}
	return false
}

func validFilePath(name string) bool {
	if len(name) > 800 || !fs.ValidPath(name) || fileLimit(name) == 0 ||
		strings.ContainsAny(name, `\:<>"|?*`) || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return false
	}
	if edtDescriptor(name) {
		return true
	}
	parts := strings.Split(name, "/")
	if len(parts) > 40 {
		return false
	}
	for _, part := range parts {
		stem, _, _ := strings.Cut(part, ".")
		if len(part) > 240 || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".") ||
			strings.HasSuffix(part, " ") || deviceName.MatchString(strings.ToUpper(strings.TrimSpace(stem))) {
			return false
		}
	}
	return true
}
