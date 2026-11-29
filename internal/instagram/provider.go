// Package instagram exposes public profile and post data independently of its source.
package instagram

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

var (
	ErrStoryUnavailable   = errors.New("Instagram story is unavailable to logged-out visitors")
	ErrNotFound           = errors.New("Instagram content not found")
	ErrPrivate            = errors.New("Instagram content is private or restricted")
	ErrRateLimited        = errors.New("Instagram rate limit reached")
	ErrBusy               = errors.New("Instagram request queue is full")
	ErrUpstream           = errors.New("Instagram returned an unavailable or unexpected response")
	ErrLoginRequired      = fmt.Errorf("%w: sign-in required", ErrUpstream)
	ErrUpstreamTimeout    = fmt.Errorf("%w: request timed out", ErrUpstream)
	ErrUpstreamNetwork    = fmt.Errorf("%w: network error", ErrUpstream)
	ErrUnexpectedResponse = fmt.Errorf("%w: invalid status or content", ErrUpstream)
)

// RateLimitError reports when this instance can resume upstream requests.
type RateLimitError struct {
	RetryAt time.Time
}

func (e *RateLimitError) Error() string { return ErrRateLimited.Error() }
func (e *RateLimitError) Unwrap() error { return ErrRateLimited }

// Provider supplies publicly visible data. Counts are nil when unavailable.
// Implementations should return the sentinel errors above where applicable.
type Provider interface {
	GetProfile(ctx context.Context, username string) (Profile, error)
	GetPost(ctx context.Context, shortcode string) (Post, error)
}

// ProfilePostsProvider optionally supplies older batches for profiles with a NextCursor.
type ProfilePostsProvider interface {
	GetProfilePosts(ctx context.Context, profile Profile, after string) (PostPage, error)
}

type Profile struct {
	Username, DisplayName, Bio, AvatarURL    string
	PostCount, FollowerCount, FollowingCount *int
	BioLinks                                 []ProfileLink
	Highlights                               []HighlightPreview
	LatestStoryAt                            time.Time
	Posts                                    []PostPreview
	PostsUnavailable                         bool
	NextCursor                               string
	pagination                               profilePagination
}

type HighlightsProvider interface {
	GetHighlight(context.Context, string) (StoryReel, error)
}

type HighlightPreview struct {
	ID, Title, CoverURL string
}

type StoriesProvider interface {
	GetStory(context.Context, string) (StoryReel, error)
}

type StoryReel struct {
	Title, Owner string
	Media        []Media
	ExpiresAt    time.Time
}

type ProfileLink struct {
	URL, Title string
}

type PostPage struct {
	Posts      []PostPreview
	NextCursor string
}

type PostPreview struct {
	Shortcode, ThumbnailURL, Alt string
	Video, Carousel              bool
}

type Post struct {
	Shortcode, Author, Caption string
	Timestamp                  time.Time
	LikeCount, CommentCount    *int
	Media                      []Media
}

type Media struct {
	URL, PosterURL, Alt string
	Video               bool
}

var (
	usernamePattern  = regexp.MustCompile(`^[A-Za-z0-9_](?:[A-Za-z0-9_.]{0,28}[A-Za-z0-9_])?$`)
	shortcodePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)
)

func ValidUsername(s string) bool { return usernamePattern.MatchString(s) }

// ValidShortcode reports whether s is safe to use as a shortcode path segment.
func ValidShortcode(s string) bool { return shortcodePattern.MatchString(s) }

// ValidCursor bounds opaque pagination cursors before using them in links or requests.
func ValidCursor(s string) bool {
	return len(s) > 0 && len(s) <= 2048 && !strings.ContainsAny(s, "\x00\r\n")
}
