package core

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

// TruncateUTF8Prefix returns a valid UTF-8 prefix of s with byte length <= limit.
func TruncateUTF8Prefix(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len(s) <= limit {
		return s
	}
	s = s[:limit]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// TruncateUTF8Suffix returns a valid UTF-8 suffix of s with byte length <= limit.
func TruncateUTF8Suffix(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len(s) <= limit {
		return s
	}
	start := len(s) - limit
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

// SanitizeToolArguments returns raw unchanged when it is valid JSON, or "{}"
// when a historical tool call contained malformed JSON so strict model APIs
// and server-side chat templates never reject subsequent turns.
func SanitizeToolArguments(raw string) string {
	if json.Valid([]byte(raw)) {
		return raw
	}
	return "{}"
}

// FormatHeadTailPreview builds a head+tail preview of s fitting within maxBytes
// using headPct (0..100) for the head portion and the remainder for the tail.
func FormatHeadTailPreview(s string, maxBytes, headPct int, marker string) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	if marker == "" {
		marker = fmt.Sprintf("\n... [omitted %d bytes] ...\n", len(s)-maxBytes)
	}
	avail := maxBytes - len(marker)
	if avail <= 64 {
		if headPct < 50 {
			return TruncateUTF8Suffix(s, maxBytes)
		}
		return TruncateUTF8Prefix(s, maxBytes)
	}
	headBudget := avail * headPct / 100
	tailBudget := avail - headBudget
	head := TruncateUTF8Prefix(s, headBudget)
	tail := TruncateUTF8Suffix(s, tailBudget)
	if len(head)+len(tail) >= len(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(head) + len(marker) + len(tail))
	b.WriteString(head)
	b.WriteString(marker)
	b.WriteString(tail)
	return b.String()
}
