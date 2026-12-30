package httpkit

import "strings"

// SanitizeHeaderValue removes CR and LF bytes from a header value.
func SanitizeHeaderValue(v string) string {
	return strings.ReplaceAll(strings.ReplaceAll(v, "\r", ""), "\n", "")
}
