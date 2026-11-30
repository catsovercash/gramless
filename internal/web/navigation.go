package web

import (
	"net/http"
	"net/url"
	"strings"
)

func profileViewerLink(path, username, after string) string {
	q := url.Values{"from": {username}}
	if after != "" {
		q.Set("after", after)
	}
	return path + "?" + q.Encode()
}

// Reconstruct a local profile URL and restore only cursors issued for that profile.
func (s *site) viewerBackURL(r *http.Request, owner, target string) string {
	q := r.URL.Query()
	path := profilePath(q.Get("from"))
	if path == "" {
		return profilePath(owner)
	}
	back := url.URL{Path: path, Fragment: target}
	if after := q.Get("after"); after != "" && s.readCursor(strings.TrimPrefix(path, "/"), after) != "" {
		back.RawQuery = url.Values{"after": {after}}.Encode()
	}
	return back.String()
}
