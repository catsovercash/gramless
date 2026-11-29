package web

import (
	"net/url"
	"strings"

	"gramless/internal/instagram"
)

func searchPath(query string) string {
	query = strings.TrimSpace(query)
	if len(query) > 2048 {
		return ""
	}
	if strings.HasPrefix(query, "@") {
		return profilePath(query[1:])
	}
	if instagram.ValidShortcode(query) {
		// Most modern shortcodes have 11 characters. Case and hyphens give
		// a useful default when the input could also be a username.
		if strings.Contains(query, "-") || (len(query) == 11 && query != strings.ToLower(query)) {
			return "/p/" + query
		}
	}
	if path := profilePath(query); path != "" {
		return path
	}
	if strings.HasPrefix(query, "instagram.com/") || strings.HasPrefix(query, "www.instagram.com/") ||
		strings.HasPrefix(query, "m.instagram.com/") {
		query = "https://" + query
	}
	link, err := url.Parse(query)
	if err != nil || link.Opaque != "" || link.User != nil {
		return ""
	}
	if link.Host != "" {
		if link.Scheme != "https" && link.Scheme != "http" {
			return ""
		}
		switch strings.ToLower(link.Host) {
		case "instagram.com", "www.instagram.com", "m.instagram.com":
		default:
			return ""
		}
	} else if link.Scheme != "" || strings.HasPrefix(query, "//") {
		return ""
	}
	segments := strings.Split(strings.Trim(link.Path, "/"), "/")
	if link.Host != "" && len(segments) == 3 && instagram.ValidUsername(segments[0]) {
		segments = segments[1:]
	}
	if len(segments) == 2 && instagram.ValidShortcode(segments[1]) {
		switch segments[0] {
		case "p", "reel", "reels", "tv":
			return "/p/" + segments[1]
		}
	}
	if link.Host != "" && len(segments) == 1 {
		return profilePath(segments[0])
	}
	return ""
}

func profilePath(username string) string {
	switch strings.ToLower(username) {
	case "proxy", "favicon.ico":
		return ""
	}
	if instagram.ValidUsername(username) {
		return "/" + strings.ToLower(username)
	}
	return ""
}
