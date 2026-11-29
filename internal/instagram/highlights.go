package instagram

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"

	"gramless/internal/proxy"
)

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

const storyConnectionField = "xdt_api__v1__feed__reels_media__connection"

func (h *HTTPProvider) GetHighlight(ctx context.Context, id string) (StoryReel, error) {
	if !ValidHighlightID(id) {
		return StoryReel{}, ErrNotFound
	}
	body, _, err := h.fetchPage(ctx, "/stories/highlights/"+id+"/")
	if err != nil {
		return StoryReel{}, err
	}
	return h.readStoryReel(body, func(node storyReelData) bool { return node.ID == "highlight:"+id })
}

type storyReelData struct {
	ID, Title string
	User      struct {
		Username string
		Private  bool `json:"is_private"`
	}
	Items []json.RawMessage
}

func (h *HTTPProvider) readStoryReel(body []byte, matches func(storyReelData) bool) (StoryReel, error) {
	found := false
	for _, result := range pageFields(body, storyConnectionField) {
		var connection struct {
			Edges []struct{ Node json.RawMessage }
		}
		if result.hasErrors || json.Unmarshal(result.value, &connection) != nil || connection.Edges == nil {
			continue
		}
		found = true
		for _, edge := range connection.Edges {
			var reel storyReelData
			if json.Unmarshal(edge.Node, &reel) != nil || !matches(reel) || !ValidUsername(reel.User.Username) {
				continue
			}
			if reel.User.Private {
				return StoryReel{}, ErrPrivate
			}
			view := StoryReel{Title: reel.Title, Owner: reel.User.Username}
			for _, raw := range reel.Items {
				var item mediaData
				if json.Unmarshal(raw, &item) == nil {
					post, _ := item.post("")
					view.Media = append(view.Media, post.Media...)
				}
			}
			if len(view.Media) != 0 {
				return view, nil
			}
		}
	}
	if found {
		return StoryReel{}, ErrNotFound
	}
	return StoryReel{}, h.upstreamFailure(ErrUnexpectedResponse)
}
