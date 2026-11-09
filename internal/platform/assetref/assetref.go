// Package assetref validates references to authenticated raw asset endpoints.
package assetref

import (
	"net/url"
	"strings"

	"github.com/google/uuid"
)

// IsImageReference accepts only a canonical origin-relative raw file URL.
func IsImageReference(raw string) bool {
	const prefix, suffix = "/files/", "/raw"
	if !strings.HasPrefix(raw, prefix) || !strings.HasSuffix(raw, suffix) || strings.ContainsAny(raw, "?#") {
		return false
	}
	id := strings.TrimSuffix(strings.TrimPrefix(raw, prefix), suffix)
	parsed, err := uuid.Parse(id)
	return err == nil && parsed.String() == id && raw == prefix+id+suffix
}

// IsURLOrImageReference accepts empty values, HTTP(S) URLs, or an exact asset reference.
func IsURLOrImageReference(raw string) bool {
	if raw == "" || IsImageReference(raw) {
		return true
	}
	if len(raw) > 2048 {
		return false
	}
	parsed, err := url.ParseRequestURI(raw)
	return err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != ""
}
