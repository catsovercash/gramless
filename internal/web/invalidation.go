package web

import (
	"errors"
	"slices"
	"strings"

	"gramless/internal/instagram"
)

func (s *site) invalidateAccount(username string, grid latestGrid, profile instagram.Profile, err error) {
	if s.accountVerdicts != nil {
		s.accountVerdicts.Set(strings.ToLower(username), err)
	}
	if s.older != nil {
		s.older.Invalidate(func(key string, _ instagram.PostPage) bool {
			return strings.HasPrefix(key, username+":")
		}, err)
	}
	if s.posts != nil {
		s.posts.Invalidate(func(key string, view postView) bool {
			return strings.EqualFold(view.post.Author, username) || hasPost(grid.posts, key)
		}, err)
	}
	if s.highlights != nil {
		s.highlights.Invalidate(func(key string, view reelView) bool {
			return strings.EqualFold(view.Owner, username) || slices.ContainsFunc(profile.Highlights, func(item instagram.HighlightPreview) bool {
				return item.ID == key
			})
		}, err)
	}
}

func (s *site) accountVerdict(username string) error {
	verdict, _ := s.accountVerdicts.Get(strings.ToLower(username))
	return verdict
}

func hasPost(posts []instagram.PostPreview, shortcode string) bool {
	return slices.ContainsFunc(posts, func(post instagram.PostPreview) bool { return post.Shortcode == shortcode })
}

func unavailableContent(err error) bool {
	return errors.Is(err, instagram.ErrPrivate) || errors.Is(err, instagram.ErrNotFound)
}
