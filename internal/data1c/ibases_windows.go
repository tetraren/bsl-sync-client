//go:build windows

package data1c

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type IBaseEntry struct {
	Name             string
	Folder           string
	DisplayLabel     string
	Mode             string // ModeLiteApache | ModeExternalURL
	Kind             string // KindFile | KindServer
	ConnectionString string // Clean File="..."; or Srvr="...";Ref="..."; without credentials
	FileDir          string
	ExternalURL      string
	IsWeb            bool
	Version          string
	IBaseID          string
}

func DefaultIBasesPath() string {
	appData := strings.TrimSpace(os.Getenv("APPDATA"))
	if appData == "" {
		return ""
	}
	return filepath.Join(appData, "1C", "1CEStart", "ibases.v8i")
}

func LoadDefaultIBases() ([]IBaseEntry, error) {
	path := DefaultIBasesPath()
	if path == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseIBasesV8I(raw), nil
}

// ParseIBasesV8I parses 1C ibases.v8i (UTF-8 with/without BOM, CRLF/LF) preserving duplicate section names across folders.
func ParseIBasesV8I(raw []byte) []IBaseEntry {
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	lines := strings.Split(text, "\n")

	type rawSection struct {
		name    string
		connect string
		folder  string
		version string
		id      string
	}

	var sections []rawSection
	cur := -1
	for _, line := range lines {
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, ";") || strings.HasPrefix(s, "#") {
			continue
		}
		if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
			name := strings.TrimSpace(s[1 : len(s)-1])
			if name == "" {
				cur = -1
				continue
			}
			sections = append(sections, rawSection{name: name})
			cur = len(sections) - 1
			continue
		}
		if cur < 0 {
			continue
		}
		k, v, ok := strings.Cut(s, "=")
		if !ok {
			continue
		}
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		switch k {
		case "connect":
			sections[cur].connect = v
		case "folder":
			sections[cur].folder = v
		case "version":
			sections[cur].version = v
		case "id":
			sections[cur].id = v
		}
	}

	out := make([]IBaseEntry, 0, len(sections))
	for _, sec := range sections {
		if sec.connect == "" {
			continue
		}
		entry, ok := parseConnectEntry(sec.name, sec.folder, sec.version, sec.id, sec.connect)
		if !ok {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func parseConnectEntry(name, folder, version, id, connect string) (IBaseEntry, bool) {
	kv := parse1CConnectParams(connect)
	e := IBaseEntry{
		Name:    name,
		Folder:  strings.Trim(strings.TrimSpace(folder), "/\\"),
		Version: version,
		IBaseID: id,
	}

	if fileVal, ok := kv["file"]; ok && fileVal != "" {
		e.Mode = ModeLiteApache
		e.Kind = KindFile
		e.FileDir = fileVal
		e.ConnectionString = fmt.Sprintf(`File="%s";`, escape1CConnectValue(fileVal))
	} else if srvrVal, ok := kv["srvr"]; ok && srvrVal != "" {
		refVal := kv["ref"]
		if refVal == "" {
			return IBaseEntry{}, false
		}
		e.Mode = ModeLiteApache
		e.Kind = KindServer
		e.ConnectionString = fmt.Sprintf(`Srvr="%s";Ref="%s";`, escape1CConnectValue(srvrVal), escape1CConnectValue(refVal))
	} else if wsVal, ok := kv["ws"]; ok && wsVal != "" {
		e.Mode = ModeExternalURL
		e.Kind = KindServer
		e.IsWeb = true
		base := strings.TrimRight(wsVal, "/")
		if !strings.HasSuffix(strings.ToLower(base), "/hs/bsl-data") {
			e.ExternalURL = base + "/hs/bsl-data"
		} else {
			e.ExternalURL = base
		}
	} else {
		return IBaseEntry{}, false
	}

	prefix := e.Name
	if e.Folder != "" {
		prefix = e.Folder + " / " + e.Name
	}
	switch {
	case e.IsWeb:
		e.DisplayLabel = prefix + " [веб]"
	case e.Kind == KindFile:
		e.DisplayLabel = prefix + " [файл]"
	default:
		e.DisplayLabel = prefix + " [сервер]"
	}
	return e, true
}

// ExtractFileDirFromConn extracts the local directory path from a File="..."; connection string.
func ExtractFileDirFromConn(conn string) string {
	kv := parse1CConnectParams(conn)
	return strings.TrimSpace(kv["file"])
}

// DetectKindFromConn infers Mode/Kind from a user-entered connection string or URL.
func DetectKindFromConn(conn string) (mode, kind string) {
	s := strings.TrimSpace(conn)
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://") {
		return ModeExternalURL, KindServer
	}
	kv := parse1CConnectParams(s)
	if kv["srvr"] != "" {
		return ModeLiteApache, KindServer
	}
	if kv["ws"] != "" {
		return ModeExternalURL, KindServer
	}
	return ModeLiteApache, KindFile
}

// parse1CConnectParams parses key="value"; pairs respecting quotes, doubled quotes, and semicolons inside quotes.
func parse1CConnectParams(s string) map[string]string {
	out := make(map[string]string)
	i := 0
	n := len(s)
	for i < n {
		for i < n && (s[i] == ' ' || s[i] == '\t' || s[i] == ';') {
			i++
		}
		if i >= n {
			break
		}
		kStart := i
		for i < n && s[i] != '=' && s[i] != ';' {
			i++
		}
		key := strings.ToLower(strings.TrimSpace(s[kStart:i]))
		if i >= n || s[i] != '=' {
			continue
		}
		i++ // skip '='
		for i < n && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		var val strings.Builder
		if i < n && s[i] == '"' {
			i++ // skip opening quote
			for i < n {
				if s[i] == '"' {
					if i+1 < n && s[i+1] == '"' {
						val.WriteByte('"')
						i += 2
						continue
					}
					i++ // skip closing quote
					break
				}
				val.WriteByte(s[i])
				i++
			}
			for i < n && s[i] != ';' {
				i++
			}
		} else {
			vStart := i
			for i < n && s[i] != ';' {
				i++
			}
			val.WriteString(strings.TrimSpace(s[vStart:i]))
		}
		if key != "" {
			out[key] = val.String()
		}
	}
	return out
}

func escape1CConnectValue(v string) string {
	return strings.ReplaceAll(v, `"`, `""`)
}
