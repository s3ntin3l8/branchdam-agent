// Package sqliteuri builds the "file:" URIs this agent opens SQLite
// databases with. The driver hands such a DSN to SQLite as a URI, and SQLite
// reads '?' as the start of the parameters, '#' as a fragment and '%' as an
// escape, so a raw "file:"+path silently opens a different file (or none)
// for a path containing any of them.
package sqliteuri

import (
	"net/url"
	"path/filepath"
	"strings"
)

var pathEscaper = strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23")

// EscapePath escapes only the characters SQLite reads as URI syntax. It is
// for callers that must keep the rest of an existing "file:"+path string
// unchanged; anything else should use File.
func EscapePath(path string) string {
	return pathEscaper.Replace(path)
}

// File returns an absolute, percent-escaped file: URI for path with params as
// its query. A relative path is resolved against the working directory. A
// Windows drive path becomes file:///C:/..., which SQLite accepts.
func File(path string, params url.Values) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	p := filepath.ToSlash(abs)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	u := url.URL{Scheme: "file", Path: p, RawQuery: params.Encode()}
	return u.String(), nil
}
