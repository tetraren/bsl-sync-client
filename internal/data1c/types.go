package data1c

import (
	"encoding/json"
	"strings"
	"time"
)

const (
	ModeLiteApache  = "lite_apache"
	ModeExternalURL = "external_url"

	KindFile   = "file"
	KindServer = "server"

	ReuseAutoUse = "autouse"
	ReuseDontUse = "dontuse"

	PrivacyModeMasked  = "masked"
	PrivacyModeOff     = "off"
	RequiredProtocolV2 = 2

	DefaultMaxRows      = 100
	HardMaxRows         = 1000
	DefaultMaxBytes     = 1 << 20
	HardMaxBytes        = 4 << 20
	DefaultT1Seconds    = 60
	DefaultT2Duration   = 5 * time.Minute
	FileIdleDefaultSec  = 30
	SrvIdleDefaultSec   = 120
	FileQuarantineDur   = 5 * time.Second
	ServerQuarantineDur = 60 * time.Second
	DefaultMaxActive    = 5
)

// DataSourceConfig is persisted in BSLSyncClient settings.json (never stores passwords).
type DataSourceConfig struct {
	ID                 string   `json:"id"`
	Name               string   `json:"name"`
	Mode               string   `json:"mode"` // "lite_apache" | "external_url"
	Kind               string   `json:"kind"` // "file" | "server"
	ConnectionString   string   `json:"connectionString,omitempty"`
	ExternalURL        string   `json:"externalUrl,omitempty"`
	PlatformBinDir     string   `json:"platformBinDir,omitempty"`
	Username           string   `json:"username,omitempty"`
	Repositories       []string `json:"repositories,omitempty"`
	ReuseSessions      string   `json:"reuseSessions,omitempty"` // "" | "autouse" | "dontuse"
	TimeoutSeconds     int      `json:"timeoutSeconds,omitempty"`
	IdleStopSeconds    int      `json:"idleStopSeconds,omitempty"`
	Maintenance        bool     `json:"maintenance,omitempty"`
	EnableLocal        bool     `json:"enableLocal,omitempty"`
	EnableRemote       bool     `json:"enableRemote,omitempty"`
	ExpectedInfobaseID string   `json:"expectedInfobaseId,omitempty"`
	PrivacyMode        string   `json:"privacyMode,omitempty"` // "" (inherit/masked) | "masked" | "off"
	MaskColumns        []string `json:"maskColumns,omitempty"`
}

func (c DataSourceConfig) EffectivePrivacyMode() string {
	if strings.EqualFold(strings.TrimSpace(c.PrivacyMode), PrivacyModeOff) {
		return PrivacyModeOff
	}
	return PrivacyModeMasked
}

func (c DataSourceConfig) EffectiveReuseSessions() string {
	if strings.EqualFold(strings.TrimSpace(c.ReuseSessions), ReuseDontUse) {
		return ReuseDontUse
	}
	return ReuseAutoUse
}

func (c DataSourceConfig) EffectiveT1() time.Duration {
	if c.TimeoutSeconds > 0 {
		d := time.Duration(c.TimeoutSeconds) * time.Second
		if d > 10*time.Minute {
			return 10 * time.Minute
		}
		return d
	}
	return DefaultT1Seconds * time.Second
}

func (c DataSourceConfig) EffectiveIdleStop() time.Duration {
	if c.IdleStopSeconds > 0 {
		return time.Duration(c.IdleStopSeconds) * time.Second
	}
	if c.Kind == KindFile {
		return FileIdleDefaultSec * time.Second
	}
	return SrvIdleDefaultSec * time.Second
}

// SourceInfo matches BSLHub dataSourceInfo JSON schema.
type SourceInfo struct {
	ID                string   `json:"data_source_id"`
	Name              string   `json:"name"`
	Kind              string   `json:"kind"`
	Transport         string   `json:"transport"`
	Repositories      []string `json:"repositories,omitempty"`
	State             string   `json:"state"`
	InfobaseID        string   `json:"infobase_id,omitempty"`
	PlatformVersion   string   `json:"platform_version,omitempty"`
	ConfigName        string   `json:"config_name,omitempty"`
	ConfigVersion     string   `json:"config_version,omitempty"`
	ExtensionVersion  string   `json:"extension_version,omitempty"`
	ProtocolVersion   int      `json:"protocol_version,omitempty"`
	PrivacyMode       string   `json:"privacy_mode,omitempty"`
	PrivacyEnforced   bool     `json:"privacy_enforced,omitempty"`
	MaskColumns       []string `json:"mask_columns,omitempty"`
	RetryAfterSeconds int      `json:"retry_after_seconds,omitempty"`
	LastError         string   `json:"last_error,omitempty"`
	Verified          bool     `json:"verified,omitempty"`
	LastCheckedAt     string   `json:"last_checked_at,omitempty"`
}

type QueryInput struct {
	DataSourceID    string         `json:"data_source_id"`
	Text            string         `json:"text"`
	Params          map[string]any `json:"params,omitempty"`
	MaxRows         int            `json:"max_rows,omitempty"`
	MaxBytes        int            `json:"max_bytes,omitempty"`
	TimeoutSeconds  int            `json:"timeout_seconds,omitempty"`
	ProtocolVersion int            `json:"protocol_version,omitempty"`
}

// RelayFrame matches BSLHub dataRelayFrame JSON schema.
type RelayFrame struct {
	Type              string          `json:"type"`
	ClientID          string          `json:"client_id,omitempty"`
	Generation        int64           `json:"generation,omitempty"`
	RequestID         string          `json:"request_id,omitempty"`
	DataSourceID      string          `json:"data_source_id,omitempty"`
	Operation         string          `json:"operation,omitempty"`
	DeadlineMs        int64           `json:"deadline_ms,omitempty"`
	Query             *QueryInput     `json:"query,omitempty"`
	Sources           []SourceInfo    `json:"sources,omitempty"`
	OK                bool            `json:"ok,omitempty"`
	StatusCode        int             `json:"status_code,omitempty"`
	Payload           json.RawMessage `json:"payload,omitempty"`
	ErrorCode         string          `json:"error_code,omitempty"`
	Error             string          `json:"error,omitempty"`
	RetryAfterSeconds int             `json:"retry_after_seconds,omitempty"`
}

type CallResult struct {
	OK                bool            `json:"ok"`
	StatusCode        int             `json:"status_code,omitempty"`
	DataSourceID      string          `json:"data_source_id,omitempty"`
	Payload           json.RawMessage `json:"payload,omitempty"`
	ErrorCode         string          `json:"error_code,omitempty"`
	Error             string          `json:"error,omitempty"`
	RetryAfterSeconds int             `json:"retry_after_seconds,omitempty"`
	AutomaticRetry    bool            `json:"automatic_retry"`
}
