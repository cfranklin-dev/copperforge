package web

import (
	"net/http"
	"strings"
)

// etagMatches reports whether the request's If-None-Match header names etag
// (a quoted strong ETag), comparing weakly as RFC 9110 requires for
// If-None-Match. Used by the dev server and design sites, whose files are
// immutable per commit or step (issues #84, #85).
func etagMatches(r *http.Request, etag string) bool {
	for _, v := range r.Header.Values("If-None-Match") {
		for _, tag := range strings.Split(v, ",") {
			tag = strings.TrimSpace(tag)
			if tag == "*" || strings.TrimPrefix(tag, "W/") == etag {
				return true
			}
		}
	}
	return false
}

// notModified answers 304 with the validator headers already set on w.
func notModified(w http.ResponseWriter) {
	h := w.Header()
	h.Del("Content-Type")
	h.Del("Content-Length")
	w.WriteHeader(http.StatusNotModified)
}
