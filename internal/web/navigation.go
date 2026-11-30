package web

import (
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

func profilePageURL(username, cursor string) string {
	page := url.URL{Path: "/" + username, Fragment: "posts"}
	if cursor != "" {
		page.RawQuery = url.Values{"after": {cursor}}.Encode()
	}
	return page.String()
}

func profileViewerLink(path, username, after string) string {
	q := url.Values{"from": {username}}
	if after != "" {
		q.Set("after", after)
	}
	return path + "?" + q.Encode()
}

func galleryFor(r *http.Request, media []mediaView) galleryView {
	view := galleryView{Media: media, Count: len(media)}
	if len(media) < 2 || !slices.ContainsFunc(media, func(item mediaView) bool { return item.Video }) {
		return view
	}

	// Hiding a slide with CSS leaves its video playing. Navigate to a document
	// containing only the selected slide so the browser unloads the old player.
	query := r.URL.Query()
	slide, err := strconv.Atoi(query.Get("slide"))
	if err != nil || slide < 1 || slide > len(media) {
		slide = 1
	}
	view.Paged = true
	view.Media = media[slide-1 : slide]
	link := url.URL{Path: r.URL.Path, Fragment: "media"}
	params := url.Values{}
	for _, key := range []string{"from", "after"} {
		if value := query.Get(key); value != "" {
			params.Set(key, value)
		}
	}
	slideURL := func(index int) string {
		params.Set("slide", strconv.Itoa(index))
		link.RawQuery = params.Encode()
		return link.String()
	}
	if slide > 1 {
		view.PreviousURL = slideURL(slide - 1)
	}
	if slide < len(media) {
		view.NextURL = slideURL(slide + 1)
	}
	return view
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
