package web

import (
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"gramless/internal/instagram"
)

const highlightsPerPage = 6

func parseHighlightsPage(value string) int {
	number, err := strconv.Atoi(value)
	if err != nil || number < 1 {
		return 1
	}
	return number
}

func paginateHighlights(items []instagram.HighlightPreview, username, cursor string, number int) highlightsPage {
	last := max(1, (len(items)+highlightsPerPage-1)/highlightsPerPage)
	if number > last {
		number = 1
	}
	start := (number - 1) * highlightsPerPage
	page := highlightsPage{Items: items[start:min(start+highlightsPerPage, len(items))], Number: number}
	if number > 1 {
		page.PreviousURL = profilePageURL(username, cursor, number-1, "highlights")
	}
	if number < last {
		page.NextURL = profilePageURL(username, cursor, number+1, "highlights")
	}
	return page
}

func profileQuery(cursor string, highlights int) url.Values {
	query := url.Values{}
	if cursor != "" {
		query.Set("after", cursor)
	}
	if highlights > 1 {
		query.Set("highlights", strconv.Itoa(highlights))
	}
	return query
}

func profilePageURL(username, cursor string, highlights int, section string) string {
	page := url.URL{Path: "/" + username, RawQuery: profileQuery(cursor, highlights).Encode(), Fragment: section}
	return page.String()
}

func profileViewerLink(path, username, after string, highlights int) string {
	q := profileQuery(after, highlights)
	q.Set("from", username)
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
	link := url.URL{Path: r.URL.Path}
	params := url.Values{}
	for _, key := range []string{"from", "after", "highlights"} {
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
	username := strings.TrimPrefix(path, "/")
	after := q.Get("after")
	if after != "" && s.readCursor(username, after) == "" {
		after = ""
	}
	return profilePageURL(username, after, parseHighlightsPage(q.Get("highlights")), target)
}
