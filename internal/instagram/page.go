package instagram

import (
	"bytes"
	"encoding/json"
	"io"
	"net/url"
	"regexp"
	"strings"
	"time"

	"gramless/internal/proxy"
)

const gridThumbnailWidth = 480

var (
	scriptElement  = regexp.MustCompile(`(?is)<script\b([^>]*)>(.*?)</script\s*>`)
	jsonScriptType = regexp.MustCompile(`(?i)\s+type\s*=\s*(?:"application/json"|'application/json'|application/json)(?:\s|$)`)
)

// pageFields collects a GraphQL result field across the page's embedded queries.
func pageFields(body []byte, field string) []queryField {
	var results []queryField
	for _, script := range scriptElement.FindAllSubmatch(body, -1) {
		if !jsonScriptType.Match(script[1]) {
			continue
		}
		var tree any
		decoder := json.NewDecoder(bytes.NewReader(script[2]))
		decoder.UseNumber()
		if decoder.Decode(&tree) == nil && decoder.Decode(new(any)) == io.EOF {
			walkPage(tree, field, &results)
		}
	}
	return results
}

type queryField struct {
	value     json.RawMessage
	hasErrors bool
}

func walkPage(value any, field string, results *[]queryField) {
	switch value := value.(type) {
	case map[string]any:
		if data, ok := value["data"].(map[string]any); ok {
			if target, ok := data[field]; ok {
				raw, err := json.Marshal(target)
				if err == nil {
					queryErrors, _ := value["errors"].([]any)
					*results = append(*results, queryField{value: raw, hasErrors: len(queryErrors) > 0})
				}
			}
		}
		for _, child := range value {
			walkPage(child, field, results)
		}
	case []any:
		for _, child := range value {
			walkPage(child, field, results)
		}
	}
}

type profileData struct {
	ID            json.RawMessage      `json:"id"`
	Username      string               `json:"username"`
	FullName      string               `json:"full_name"`
	Bio           string               `json:"biography"`
	BioLinks      json.RawMessage      `json:"bio_links"`
	ExternalURL   json.RawMessage      `json:"external_url"`
	Highlights    json.RawMessage      `json:"lox_highlights_connection"`
	LatestStory   json.RawMessage      `json:"latest_reel_media"`
	Avatar        string               `json:"profile_pic_url"`
	HDProfilePic  struct{ URL string } `json:"hd_profile_pic_url_info"`
	AllMediaCount *int                 `json:"all_media_count"`
	MediaCount    *int                 `json:"media_count"`
	Followers     *int                 `json:"follower_count"`
	Following     *int                 `json:"following_count"`
	Timeline      *timelineData        `json:"polaris_ordered_timeline_connection"`
}

type timelineData struct {
	Edges    []struct{ Node mediaData }
	PageInfo struct {
		HasNextPage bool   `json:"has_next_page"`
		EndCursor   string `json:"end_cursor"`
	} `json:"page_info"`
}

func (d *timelineData) page() PostPage {
	var page PostPage
	for _, edge := range d.Edges {
		node := edge.Node
		if !ValidShortcode(node.Code) {
			continue
		}
		page.Posts = append(page.Posts, PostPreview{
			Shortcode: node.Code, ThumbnailURL: node.imageURL(gridThumbnailWidth), Alt: node.Alt,
			Video: node.isVideo(), Carousel: node.isCarousel(),
		})
	}
	if d.PageInfo.HasNextPage && ValidCursor(d.PageInfo.EndCursor) {
		page.NextCursor = d.PageInfo.EndCursor
	}
	return page
}

func (d profileData) count() *int {
	if d.AllMediaCount != nil {
		return visibleCount(d.AllMediaCount)
	}
	return visibleCount(d.MediaCount)
}

func (d profileData) profile() Profile {
	avatar := d.Avatar
	if !proxy.IsAllowedURL(avatar) {
		avatar = d.HDProfilePic.URL
	}
	p := Profile{
		Username: d.Username, DisplayName: d.FullName, Bio: d.Bio, AvatarURL: avatar,
		BioLinks:   profileLinks(d.BioLinks, d.ExternalURL),
		Highlights: profileHighlights(d.Highlights, d.Username),
		PostCount:  d.count(), FollowerCount: visibleCount(d.Followers), FollowingCount: visibleCount(d.Following),
	}
	var storyTimestamp int64
	if json.Unmarshal(d.LatestStory, &storyTimestamp) == nil && storyTimestamp > 0 {
		p.LatestStoryAt = time.Unix(storyTimestamp, 0)
	}
	if d.Timeline != nil {
		batch := d.Timeline.page()
		p.Posts = batch.Posts
		if json.Unmarshal(d.ID, &p.pagination.relayID) == nil && p.pagination.relayID != "" {
			p.NextCursor = batch.NextCursor
		}
	}
	return p
}

func profileLinks(links, external json.RawMessage) []ProfileLink {
	var result []ProfileLink
	seen := make(map[string]bool)
	add := func(raw, title string) {
		raw = strings.TrimSpace(raw)
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") ||
			strings.EqualFold(u.Hostname(), "l.instagram.com") || seen[raw] {
			return
		}
		title = strings.TrimSpace(title)
		if title == "" {
			title = u.Hostname()
		}
		seen[raw] = true
		result = append(result, ProfileLink{URL: raw, Title: title})
	}
	var items []json.RawMessage
	if json.Unmarshal(links, &items) == nil {
		for _, item := range items {
			var link ProfileLink
			if json.Unmarshal(item, &link) == nil {
				add(link.URL, link.Title)
			}
		}
	}
	var legacy string
	if json.Unmarshal(external, &legacy) == nil {
		add(legacy, "")
	}
	return result
}

type candidate struct {
	URL   string
	Width int
}

type mediaData struct {
	Code       string
	Type       int   `json:"media_type"`
	TakenAt    int64 `json:"taken_at"`
	User       struct{ Username string }
	Caption    struct{ Text string }
	Alt        string `json:"accessibility_caption"`
	Typename   string `json:"__typename"`
	DisplayURI string `json:"display_uri"`
	DisplayURL string `json:"display_url"`
	Images     struct {
		Candidates []candidate
	} `json:"image_versions2"`
	Videos    []candidate `json:"video_versions"`
	Carousel  []mediaData `json:"carousel_media"`
	Likes     *int        `json:"like_count"`
	Comments  *int        `json:"comment_count"`
	HideLikes bool        `json:"like_and_view_counts_disabled"`
}

func (d mediaData) imageURL(maxWidth int) string {
	if maxWidth > 0 {
		if u := compactImageURL(d.Images.Candidates, maxWidth); u != "" {
			return u
		}
	}
	if u := firstURL(d.Images.Candidates); u != "" {
		return u
	}
	if proxy.IsAllowedURL(d.DisplayURI) {
		return d.DisplayURI
	}
	if proxy.IsAllowedURL(d.DisplayURL) {
		return d.DisplayURL
	}
	if len(d.Carousel) > 0 {
		return d.Carousel[0].imageURL(maxWidth)
	}
	return ""
}

func compactImageURL(items []candidate, maxWidth int) string {
	var compact, smallestLarger candidate
	for _, item := range items {
		if item.Width <= 0 || !proxy.IsAllowedURL(item.URL) {
			continue
		}
		if item.Width <= maxWidth {
			if item.Width > compact.Width {
				compact = item
			}
		} else if smallestLarger.Width == 0 || item.Width < smallestLarger.Width {
			smallestLarger = item
		}
	}
	if compact.URL != "" {
		return compact.URL
	}
	return smallestLarger.URL
}

func (d mediaData) isVideo() bool {
	return d.Type == 2 || d.Typename == "XIGPolarisVideoMedia" || len(d.Videos) > 0
}

func (d mediaData) isCarousel() bool {
	return d.Type == 8 || d.Typename == "XIGPolarisSidecarMedia" || len(d.Carousel) > 0
}

func (d mediaData) post(shortcode string) (Post, bool) {
	p := Post{
		Shortcode: shortcode, Author: d.User.Username, Caption: d.Caption.Text,
		CommentCount: visibleCount(d.Comments),
	}
	if !d.HideLikes {
		p.LikeCount = visibleCount(d.Likes)
	}
	if d.TakenAt > 0 {
		p.Timestamp = time.Unix(d.TakenAt, 0).UTC()
	}
	items := d.Carousel
	if len(items) == 0 {
		items = []mediaData{d}
	}
	for _, item := range items {
		if video := firstURL(item.Videos); video != "" {
			p.Media = append(p.Media, Media{URL: video, Video: true, PosterURL: item.imageURL(0), Alt: item.Alt})
		} else if image := item.imageURL(0); image != "" && !item.isVideo() && !item.isCarousel() {
			p.Media = append(p.Media, Media{URL: image, Alt: item.Alt})
		}
	}
	return p, len(p.Media) > 0
}

func firstURL(items []candidate) string {
	for _, item := range items {
		if proxy.IsAllowedURL(item.URL) {
			return item.URL
		}
	}
	return ""
}

func visibleCount(count *int) *int {
	if count != nil && *count >= 0 {
		return count
	}
	return nil
}
