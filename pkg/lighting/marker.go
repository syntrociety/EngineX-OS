// Package lighting defines the part of an Engine-library cue shared on the deck clock.
package lighting

import "strings"

type Marker struct {
	AtMS int    `json:"atMs"`
	Code string `json:"code"`
}

// Codes are the first word of the cue name on Maestro, e.g. P01 in "P01 - Peak White".
func ValidCode(s string) bool {
	return len(s) == 3 && s[0] >= 'A' && s[0] <= 'Z' && s[1] >= '0' && s[1] <= '9' && s[2] >= '0' && s[2] <= '9'
}

// A DJ may keep the pad's label and append one lighting suffix, e.g. "Drop [L:P01]".
func CodeFromLabel(label string) string {
	_, suffix, ok := strings.Cut(strings.TrimSpace(label), "[L:")
	if ok && len(suffix) == 4 && suffix[3] == ']' && ValidCode(suffix[:3]) {
		return suffix[:3]
	}
	return ""
}
