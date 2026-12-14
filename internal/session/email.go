package session

import "strings"

// EqualFoldEmail compares addresses case-insensitively, the way Proton
// matches them.
func EqualFoldEmail(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

func equalFoldEmail(a, b string) bool { return EqualFoldEmail(a, b) }
