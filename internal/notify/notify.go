package notify

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// OpenTag opens a platform notification block delivered to an agent.
	OpenTag = "<q.n>"
	// CloseTag closes a platform notification block delivered to an agent.
	CloseTag = "</q.n>"
)

// WrapNotification wraps a platform notification in a <q.n>...</q.n> block.
// It is idempotent: empty/whitespace-only text returns "", and text already
// composed solely of one or more balanced top-level <q.n>...</q.n> blocks
// separated only by whitespace is returned trimmed and unchanged.
// Single-line text is wrapped as <q.n>text</q.n>; multi-line text as
// <q.n>\ntext\n</q.n>.
func WrapNotification(text string) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return ""
	}
	if isWrapped(trimmed) {
		return trimmed
	}
	if strings.Contains(trimmed, "\n") {
		return OpenTag + "\n" + trimmed + "\n" + CloseTag
	}
	return OpenTag + trimmed + CloseTag
}

// isWrapped reports whether trimmed non-empty text s consists solely of one or
// more balanced top-level <q.n>...</q.n> blocks separated only by whitespace.
func isWrapped(s string) bool {
	depth := 0
	blocks := 0
	for i := 0; i < len(s); {
		if depth == 0 {
			r, size := utf8.DecodeRuneInString(s[i:])
			if unicode.IsSpace(r) {
				i += size
				continue
			}
			if strings.HasPrefix(s[i:], OpenTag) {
				depth = 1
				blocks++
				i += len(OpenTag)
				continue
			}
			return false
		}
		openIdx := strings.Index(s[i:], OpenTag)
		closeIdx := strings.Index(s[i:], CloseTag)
		if closeIdx < 0 {
			return false
		}
		if openIdx >= 0 && openIdx < closeIdx {
			depth++
			i += openIdx + len(OpenTag)
		} else {
			depth--
			i += closeIdx + len(CloseTag)
		}
	}
	return depth == 0 && blocks > 0
}
