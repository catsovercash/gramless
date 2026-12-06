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
		page.PreviousURL = profilePageURL(username, cursor, number-1, "")
	}
	if number < last {
		page.NextURL = profilePageURL(username, cursor, number+1, "")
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

func (s *site) galleryFor(r *http.Request, media []mediaView) galleryView {
	query := r.URL.Query()
	link := url.URL{Path: r.URL.Path}
	var after, from string
	if path := profilePath(query.Get("from")); path != "" {
		from = strings.TrimPrefix(path, "/")
		if token := query.Get("after"); s.readCursor(from, token) != "" {
			after = token
		}
	}
	params := profileQuery(after, parseHighlightsPage(query.Get("highlights")))
	if from != "" {
		params.Set("from", from)
	}
	link.RawQuery = params.Encode()
	view := galleryView{Media: media, Count: len(media), ReloadURL: link.String()}
	if len(media) < 2 {
		return view
	}

	slideURL := func(index int) string {
		params.Set("slide", strconv.Itoa(index))
		link.RawQuery = params.Encode()
		return link.String()
	}
	slide, err := strconv.Atoi(query.Get("slide"))
	exactSlide := err == nil && slide >= 1 && slide <= len(media)
	if !exactSlide && !slices.ContainsFunc(media, func(item mediaView) bool { return item.Video }) {
		view.SlideReloadURLs = make([]string, len(media))
		for i := range media {
			view.SlideReloadURLs[i] = slideURL(i + 1)
		}
		return view
	}

	// Explicit slide links select one item. Videos also need separate documents to stop playback on navigation.
	if !exactSlide {
		slide = 1
	}
	view.Paged = true
	view.Media = media[slide-1 : slide]
	view.ReloadURL = slideURL(slide)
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
