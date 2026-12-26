package syncclient

import (
	"bufio"
	"bytes"
	"io"
	"os"
	"path"
	"strings"
)

// RedactMarkerPrefix is the sentinel written by BSLHub when redacting hardcoded
// secrets in MCP responses. It should never appear in real developer source files.
const RedactMarkerPrefix = "BSL_HUB_REDACTED_"

type RedactionLeak struct {
	Path string
	Line int
}

func isTextCheckablePath(relPath string) bool {
	ext := strings.ToLower(path.Ext(relPath))
	switch ext {
	case ".bsl", ".os", ".xml", ".mdo", ".form", ".dcss", ".txt", ".json", ".html", ".htm":
		return true
	default:
		return false
	}
}

// FindRedactionMarkerLeaks checks the given relative paths inside root for accidental
// occurrences of BSL_HUB_REDACTED_ (e.g. if an AI agent mistakenly wrote a redacted
// placeholder back into a real source file). Returns at most maxLeaks hits.
func FindRedactionMarkerLeaks(root *os.Root, relPaths []string, maxLeaks int) []RedactionLeak {
	if root == nil || len(relPaths) == 0 {
		return nil
	}
	if maxLeaks <= 0 {
		maxLeaks = 20
	}
	needle := []byte(RedactMarkerPrefix)
	var leaks []RedactionLeak
	for _, rel := range relPaths {
		if !isTextCheckablePath(rel) {
			continue
		}
		f, err := root.Open(rel)
		if err != nil {
			continue
		}
		// Cap per-file scan to 8 MiB to keep sync scanning instantaneous.
		r := io.LimitReader(f, 8<<20)
		scanner := bufio.NewScanner(r)
		scanner.Buffer(make([]byte, 32*1024), 1<<20)
		lineNo := 0
		for scanner.Scan() {
			lineNo++
			if bytes.Contains(scanner.Bytes(), needle) {
				leaks = append(leaks, RedactionLeak{Path: rel, Line: lineNo})
				if len(leaks) >= maxLeaks {
					_ = f.Close()
					return leaks
				}
			}
		}
		_ = f.Close()
	}
	return leaks
}
