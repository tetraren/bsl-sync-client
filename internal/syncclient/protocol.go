package syncclient

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"bsl-sync-client/internal/data1c"
)

const (
	Scope = "sync:write"

	DefaultCheckSeconds = 10
	MaxCheckSeconds     = 3600
	DefaultLocalPort    = 39500
	MinLocalPort        = 1024
	MaxLocalPort        = 65535
	MaxLocalJavaCPUs    = 64

	maxChanges     = 128
	maxPlanBytes   = 128 << 20
	maxModuleBytes = 20_433_526 // Twice the largest BSL module in Enterprise 2.6.2.76 EDT.
	maxXMLBytes    = 87_789_534 // Twice the largest XML file in the Enterprise 2.6.2.76 XML export.
)

var projectName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
var javaHeapPattern = regexp.MustCompile(`^[1-9][0-9]{2,5}[mM]$|^[1-9][0-9]{0,2}[gG]$`)
var fileDigest = regexp.MustCompile(`^[a-f0-9]{64}$`)
var ownerID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
var deviceName = regexp.MustCompile(`^(CON|PRN|AUX|NUL|COM[1-9¹²³]|LPT[1-9¹²³])$`)

type Config struct {
	Hub        string `json:"hub"`
	HubVersion string `json:"hubVersion,omitempty"`
	// The public OAuth parameters are cached to restore a session across restarts.
	Issuer             string          `json:"issuer,omitempty"`
	ClientID           string          `json:"clientId,omitempty"`
	Projects           []Project                 `json:"projects"`
	DataSources        []data1c.DataSourceConfig `json:"dataSources,omitempty"`
	LocalRemovals      []string                  `json:"localRemovals,omitempty"`
	CheckSeconds       int             `json:"checkSeconds,omitempty"`
	LocalPort          int             `json:"localPort,omitempty"`
	LocalJavaHeap      string          `json:"localJavaHeap,omitempty"`
	LocalJavaCPUs      int             `json:"localJavaCpus,omitempty"`
	EDTCLI             string          `json:"edtCli,omitempty"`
	EDTTempDir         string          `json:"edtTempDir,omitempty"`
	DisableUnpackCache  bool            `json:"disableUnpackCache,omitempty"`
	DisableUpdateCheck  bool            `json:"disableUpdateCheck,omitempty"`
	VerifyOnStartup     bool            `json:"verifyOnStartup,omitempty"`
	DataPrivacyPolicy   string          `json:"dataPrivacyPolicy,omitempty"`   // "" | "default_on" | "enforced" | "default_off"
	DataPrivacySaltFile string          `json:"dataPrivacySaltFile,omitempty"` // optional custom salt file path
	CodeRedactMode      string          `json:"codeRedactMode,omitempty"`      // "" | "on" | "enforced" | "off"
	CodeRedactRulesFile string          `json:"codeRedactRulesFile,omitempty"` // optional custom rules JSON path
	Import              *ImportLocation `json:"import,omitempty"`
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

func (c Config) EffectiveLocalPort() int {
	if c.LocalPort < MinLocalPort || c.LocalPort > MaxLocalPort {
		return DefaultLocalPort
	}
	return c.LocalPort
}

func (c Config) LocalHubAddress() string {
	return "127.0.0.1:" + strconv.Itoa(c.EffectiveLocalPort())
}

func (c Config) LocalMCPURL() string {
	return "http://" + c.LocalHubAddress() + "/mcp"
}

func (c Config) CheckUpdatesOnStartup() bool {
	return !c.DisableUpdateCheck
}

func ValidateLocalPort(port int) error {
	if port < MinLocalPort || port > MaxLocalPort {
		return errors.New("укажите локальный порт от 1024 до 65535")
	}
	return nil
}

func ValidateLocalHeap(heap string) error {
	heap = strings.TrimSpace(heap)
	if heap == "" {
		return nil
	}
	if !javaHeapPattern.MatchString(heap) {
		return errors.New("укажите память JVM в формате вроде 2400m, 4096m или 4g (либо оставьте пустым для авто)")
	}
	return nil
}

func ValidateLocalCPUs(cpus int) error {
	if cpus < 0 || cpus > MaxLocalJavaCPUs {
		return errors.New("укажите число потоков JVM от 0 (авто) до 64")
	}
	return nil
}

var cyrillicTranslit = map[rune]string{
	'а': "a", 'б': "b", 'в': "v", 'г': "g", 'д': "d", 'е': "e", 'ё': "e",
	'ж': "zh", 'з': "z", 'и': "i", 'й': "y", 'к': "k", 'л': "l", 'м': "m",
	'н': "n", 'о': "o", 'п': "p", 'р': "r", 'с': "s", 'т': "t", 'у': "u",
	'ф': "f", 'х': "h", 'ц': "ts", 'ч': "ch", 'ш': "sh", 'щ': "sch", 'ъ': "",
	'ы': "y", 'ь': "", 'э': "e", 'ю': "yu", 'я': "ya",
}

// SuggestProjectName derives a valid BSL Hub / Local MCP project name from a folder path.
func SuggestProjectName(folder string) string {
	base := strings.TrimSpace(filepath.Base(filepath.Clean(strings.TrimSpace(folder))))
	if base == "" || base == "." || base == string(filepath.Separator) {
		return ""
	}
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(base) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
			lastDash = false
			continue
		}
		if tr, ok := cyrillicTranslit[r]; ok {
			b.WriteString(tr)
			if tr != "" {
				lastDash = false
			}
			continue
		}
		if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	slug := strings.Trim(b.String(), "-_")
	if len(slug) > 63 {
		slug = strings.TrimRight(slug[:63], "-_")
	}
	if slug == "" || !projectName.MatchString(slug) {
		return "project"
	}
	return slug
}

// FormatDuration formats indexing/conversion durations concisely in Russian.
func FormatDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d < time.Minute {
		if d < 10*time.Second {
			return strings.ReplaceAll(strconv.FormatFloat(d.Seconds(), 'f', 1, 64), ".", ",") + " с"
		}
		return strconv.Itoa(int(d.Round(time.Second)/time.Second)) + " с"
	}
	totalSeconds := int(d.Round(time.Second) / time.Second)
	minutes := totalSeconds / 60
	seconds := totalSeconds % 60
	if minutes < 60 {
		if seconds == 0 {
			return strconv.Itoa(minutes) + " мин"
		}
		return strconv.Itoa(minutes) + " мин " + strconv.Itoa(seconds) + " с"
	}
	hours := minutes / 60
	minutes = minutes % 60
	return strconv.Itoa(hours) + " ч " + strconv.Itoa(minutes) + " мин " + strconv.Itoa(seconds) + " с"
}

// FormatIndexingStage formats live indexing stages consistently for both Local MCP and Server modes.
func FormatIndexingStage(stage string, current, total int, started time.Time) string {
	elapsedStr := ""
	if !started.IsZero() {
		d := max(time.Duration(0), time.Since(started)).Round(time.Second)
		totalSec := int(d / time.Second)
		elapsedStr = fmt.Sprintf(" (%d:%02d)", totalSec/60, totalSec%60)
	}
	switch stage {
	case "prepare":
		return "подготовка индекса" + elapsedStr
	case "delta":
		return "обновление индекса" + elapsedStr
	case "metadata":
		return "метаданные 1С" + elapsedStr
	case "scan":
		return "поиск файлов" + elapsedStr
	case "populate":
		if total > 0 {
			cur := min(current, total)
			pct := cur * 100 / total
			return fmt.Sprintf("индексация: %d / %d (%d%%)%s", cur, total, pct, elapsedStr)
		}
		return "индексация: разбор модулей" + elapsedStr
	case "finalize":
		return "финализация индекса" + elapsedStr
	default:
		return "подготовка индекса…" + elapsedStr
	}
}

type Project struct {
	Registration   string   `json:"registration,omitempty"`
	Name           string   `json:"name"`
	Folder         string   `json:"folder"`
	Kind           string   `json:"kind,omitempty"`
	FolderID       string   `json:"folderId,omitempty"`
	DiffID         string   `json:"diffId,omitempty"`
	Removal        *Removal `json:"removal,omitempty"`
	LocalProjectID string   `json:"localProjectId,omitempty"`
	EnableLocal    bool     `json:"enableLocal,omitempty"`
	DisableRemote  bool     `json:"disableRemote,omitempty"`
}

func (p Project) IsPlatformHelp() bool { return p.Kind == ProjectKindPlatformHelp }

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
	if p.Kind != "" && p.Kind != ProjectKindPlatformHelp {
		return errors.New("в настройках указан неподдерживаемый тип репозитория")
	}
	if (p.EnableLocal || p.LocalProjectID != "") && !ValidLocalProjectID(p.LocalProjectID) {
		return errors.New("в настройках указан недопустимый идентификатор локального проекта")
	}
	return nil
}

func ValidLocalProjectID(id string) bool { return ownerID.MatchString(id) }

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
		return errors.New("адрес BSL Hub должен начинаться с https:// и оканчиваться на /bsl/sync")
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
	PublishedRevision        int64      `json:"publishedRevision"`
	PublicationState         string     `json:"publicationState"`
	IndexedAt                *time.Time `json:"indexedAt"`
	IndexingStartedAt        *time.Time `json:"indexingStartedAt,omitempty"`
	LastBuildKind            string     `json:"lastBuildKind,omitempty"`
	LastBuildDurationMs      int64      `json:"lastBuildDurationMs,omitempty"`
	Documents                int        `json:"documents,omitempty"`
	DocumentsRead            int        `json:"documentsRead,omitempty"`
	ProgressStage            string     `json:"progressStage,omitempty"`
	ProgressCurrent          int        `json:"progressCurrent,omitempty"`
	ProgressTotal            int        `json:"progressTotal,omitempty"`
	AnalyzerMemoryLimitBytes int64      `json:"analyzerMemoryLimitBytes,omitempty"`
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
	if IsPlatformHelpFile(name) {
		return maxXMLBytes
	}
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
