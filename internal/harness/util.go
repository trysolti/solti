// Shared harness helpers: base64 blob decode for the §7.5 artifact
// channel, tool-arg summaries, and tiny formatting utilities.

package harness

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
)

// base64Data decodes a base64 blob (standard or URL-safe, padded or
// not) from agent tool output.
func base64Data(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, fmt.Errorf("harness: empty base64 payload")
	}
	if dec, err := base64.StdEncoding.DecodeString(s); err == nil {
		return dec, nil
	}
	if dec, err := base64.URLEncoding.DecodeString(s); err == nil {
		return dec, nil
	}
	return base64.RawStdEncoding.DecodeString(s)
}

// toolSummary renders a bounded one-line tool-arg summary (ephemeral
// tool visibility, never persisted — §7.5).
func toolSummary(args json.RawMessage) string {
	if len(args) == 0 {
		return ""
	}
	const max = 200
	summary := strings.TrimSpace(string(args))
	if len(summary) > max {
		summary = summary[:max] + "…"
	}
	return summary
}

// itoa avoids importing strconv for one call site.
func itoa(n int) string {
	return fmt.Sprintf("%d", n)
}

// extForMime maps captured mime types to file extensions (default .bin).
func extForMime(mime string) string {
	if base, _, ok := strings.Cut(mime, ";"); ok {
		mime = strings.TrimSpace(base)
	}
	switch strings.ToLower(mime) {
	case "image/png":
		return ".png"
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "image/svg+xml":
		return ".svg"
	default:
		return ".bin"
	}
}
