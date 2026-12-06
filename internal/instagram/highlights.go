package instagram

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"gramless/internal/proxy"
)

// ErrHighlightUnavailable means Instagram served a highlight page with an empty media connection.
var ErrHighlightUnavailable = errors.New("Instagram highlight media unavailable")

var highlightIDPattern = regexp.MustCompile(`^[0-9]{1,20}$`)

func ValidHighlightID(id string) bool { return highlightIDPattern.MatchString(id) }

func profileHighlights(raw json.RawMessage, username string) []HighlightPreview {
	var connection struct {
		Edges []struct{ Node json.RawMessage }
	}
	if json.Unmarshal(raw, &connection) != nil {
		return nil
	}
	var highlights []HighlightPreview
	seen := make(map[string]bool)
	for _, edge := range connection.Edges {
		var node struct {
			ID    string
			Title string
			Owner string `json:"owner_username"`
			Cover string `json:"cover_media_cropped_thumbnail_url"`
		}
		if json.Unmarshal(edge.Node, &node) != nil || !ValidHighlightID(node.ID) || seen[node.ID] ||
			!strings.EqualFold(node.Owner, username) {
			continue
		}
		if !proxy.IsAllowedURL(node.Cover) {
			node.Cover = ""
		}
		seen[node.ID] = true
		highlights = append(highlights, HighlightPreview{ID: node.ID, Title: node.Title, CoverURL: node.Cover})
	}
	return highlights
}

func (h *HTTPProvider) GetHighlight(ctx context.Context, id string) (StoryReel, error) {
	if !ValidHighlightID(id) {
		return StoryReel{}, ErrNotFound
	}
	body, _, err := h.fetchPage(ctx, "/stories/highlights/"+id+"/")
	if err != nil {
		return StoryReel{}, err
	}
	return h.readHighlight(ctx, body, id)
}

type highlightData struct {
	ID, Title string
	User      struct {
		Username string
		Private  bool `json:"is_private"`
	}
	Items []json.RawMessage
}

func (h *HTTPProvider) readHighlight(ctx context.Context, body []byte, id string) (StoryReel, error) {
	found := false
	empty := false
	for _, result := range pageFields(body, "xdt_api__v1__feed__reels_media__connection") {
		var connection struct {
			Edges []struct{ Node json.RawMessage }
		}
		if result.hasErrors || json.Unmarshal(result.value, &connection) != nil || connection.Edges == nil {
			continue
		}
		if len(connection.Edges) == 0 {
			empty = true
			continue
		}
		found = true
		for _, edge := range connection.Edges {
			var reel highlightData
			if json.Unmarshal(edge.Node, &reel) != nil || reel.ID != "highlight:"+id || !ValidUsername(reel.User.Username) {
				continue
			}
			if reel.User.Private {
				return StoryReel{}, ErrPrivate
			}
			view := StoryReel{Title: reel.Title, Owner: reel.User.Username}
			for _, raw := range reel.Items {
				var item mediaData
				if json.Unmarshal(raw, &item) != nil {
					continue
				}
				post, ok := item.post("")
				if !ok {
					continue
				}
				view.Media = append(view.Media, post.Media...)
			}
			if len(view.Media) != 0 {
				return view, nil
			}
		}
	}
	if found {
		return StoryReel{}, ErrNotFound
	}
	if empty {
		return StoryReel{}, ErrHighlightUnavailable
	}
	return StoryReel{}, h.upstreamFailure(ctx, ErrUnexpectedResponse)
}
