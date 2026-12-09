// Package shell holds the logic of rexsession-shell, the login shell of panes on the rex-server.
package shell

import (
	"regexp"
	"strings"
)

// maxName leaves room for the "-data" suffix of the PVC; the API rejects longer RexSession names.
const maxName = 58

var invalid = regexp.MustCompile(`[^a-z0-9-]+`)

// NameFor turns a Rex session label into a RexSession name. A label that is already a valid
// name is kept as is; any other gets a suffix from the session ID, so two labels that clean
// up to the same text, such as "My Work" and "my_work", still get different names.
func NameFor(label, sessionID string) string {
	clean := strings.Trim(invalid.ReplaceAllString(strings.ToLower(label), "-"), "-")
	if clean == label && clean != "" && len(clean) <= maxName {
		return clean
	}
	return WithSuffix(clean, sessionID)
}

// WithSuffix appends the random tail of the session ID to base, trimmed to fit.
// The head of the ID is a timestamp (UUIDv7), so the tail is what tells sessions apart.
func WithSuffix(base, sessionID string) string {
	tail := strings.ReplaceAll(sessionID, "-", "")
	if len(tail) > 8 {
		tail = tail[len(tail)-8:]
	}
	tail = strings.ToLower(tail)
	if base == "" {
		base = "session"
	}
	if limit := maxName - len(tail) - 1; len(base) > limit {
		base = strings.TrimRight(base[:limit], "-")
	}
	return base + "-" + tail
}
