package instagram

import (
	"context"
	"encoding/json"
	"strings"
)

type ProfileSection string

const (
	ProfileReels  ProfileSection = "reels"
	ProfileTagged ProfileSection = "tagged"
)

type ProfileSectionsProvider interface {
	GetProfileSection(context.Context, string, ProfileSection) ([]PostPreview, error)
}

// GetProfileSection fetches the first grid shown on a logged-out profile tab.
func (h *HTTPProvider) GetProfileSection(ctx context.Context, username string, section ProfileSection) ([]PostPreview, error) {
	if !ValidUsername(username) || (section != ProfileReels && section != ProfileTagged) {
		return nil, ErrNotFound
	}
	username = strings.ToLower(username)
	body, _, err := h.fetchPage(ctx, "/"+username+"/"+string(section)+"/")
	if err != nil {
		return nil, err
	}
	if section == ProfileReels {
		if posts, err := readProfileReels(body, username); err != ErrUnexpectedResponse {
			return posts, err
		}
	}
	return nil, h.upstreamFailure(ErrUnexpectedResponse)
}

type reelsFragment struct {
	ID       string
	Handle   string          `json:"username"`
	Private  bool            `json:"is_private"`
	HasReels *bool           `json:"has_any_clips"`
	Reels    json.RawMessage `json:"polaris_clips_connection"`
}

func readProfileReels(body []byte, username string) ([]PostPreview, error) {
	var fragments []reelsFragment
	ownerIDs := make(map[string]bool)
	var knownEmpty bool
	for _, result := range pageFields(body, "xig_user_by_username") {
		if result.hasErrors {
			continue
		}
		var fragment reelsFragment
		if json.Unmarshal(result.value, &fragment) != nil {
			continue
		}
		if strings.EqualFold(fragment.Handle, username) {
			if fragment.Private {
				return nil, ErrPrivate
			}
			if fragment.ID != "" {
				ownerIDs[fragment.ID] = true
			}
			knownEmpty = knownEmpty || (fragment.HasReels != nil && !*fragment.HasReels)
		}
		if len(fragment.Reels) > 0 {
			fragments = append(fragments, fragment)
		}
	}

	for _, fragment := range fragments {
		if !strings.EqualFold(fragment.Handle, username) && (fragment.Handle != "" || !ownerIDs[fragment.ID]) {
			continue
		}
		if fragment.Private {
			return nil, ErrPrivate
		}
		var timeline timelineData
		if json.Unmarshal(fragment.Reels, &timeline) != nil || timeline.Edges == nil {
			continue
		}
		posts := timeline.page().Posts
		for i := range posts {
			posts[i].Video = true
		}
		return posts, nil
	}
	if knownEmpty {
		return nil, nil
	}
	return nil, ErrUnexpectedResponse
}
