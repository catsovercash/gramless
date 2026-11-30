package web

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"gramless/internal/cache"
	"gramless/internal/instagram"
)

type latestGrid struct {
	posts       []instagram.PostPreview
	next        string
	unavailable bool
}

func profileGrid(profile instagram.Profile) latestGrid {
	return latestGrid{profile.Posts, profile.NextCursor, profile.PostsUnavailable}
}

type profileCache struct {
	mu        sync.Mutex
	info      *cache.Cache[instagram.Profile]
	latest    *cache.Cache[latestGrid]
	refresh   *cache.Cache[instagram.Profile]
	infoHits  atomic.Uint64
	staleHits atomic.Uint64
}

func (c *profileCache) fresh(username string, needLatest bool) (instagram.Profile, error, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	info := c.info.Peek(username)
	grid := c.latest.Peek(username)
	if !info.Fresh || (info.Err == nil && needLatest && !grid.Fresh) {
		return instagram.Profile{}, nil, false
	}
	c.infoHits.Add(1)
	if info.Err == nil && (info.Stale || (needLatest && grid.Stale)) {
		c.staleHits.Add(1)
	}
	if grid.Present {
		info.Value = withGrid(info.Value, grid.Value)
	}
	return info.Value, info.Err, true
}

func (s *site) cachedProfile(ctx context.Context, username string, needLatest bool) (instagram.Profile, error) {
	c := &s.profiles
	if profile, err, ok := c.fresh(username, needLatest); ok {
		return profile, err
	}

	var reused bool
	profile, err := c.refresh.LoadAndPublish(ctx, username, func(ctx context.Context) (instagram.Profile, error) {
		// A previous refresh can finish between the first cache check and admission.
		if profile, err, ok := c.fresh(username, true); ok {
			reused = true
			return profile, err
		}
		return s.provider.GetProfile(ctx, username)
	}, func(profile instagram.Profile, err error) {
		if reused {
			return
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		switch {
		case err == nil:
			if s.accountVerdicts != nil {
				s.accountVerdicts.Store(username, nil, nil, 0, 0)
			}
			grid := profileGrid(profile)
			profile.Posts = nil
			profile.PostsUnavailable = false
			c.info.Store(username, profile, nil, s.cachePolicy.ProfileTTL, s.stalePolicy.Window)
			if grid.unavailable && c.latest.Peek(username).Present {
				c.latest.DelayRefresh(username, s.stalePolicy.RetryDelay)
			} else {
				c.latest.Store(username, grid, nil, s.cachePolicy.LatestTTL, s.stalePolicy.Window)
			}
		case isTransientMetadataError(err):
			c.info.DelayRefresh(username, s.stalePolicy.RetryDelay)
			c.latest.DelayRefresh(username, s.stalePolicy.RetryDelay)
		case errors.Is(err, instagram.ErrNotFound), errors.Is(err, instagram.ErrPrivate), errors.Is(err, instagram.ErrLoginRequired):
			if errors.Is(err, instagram.ErrPrivate) || errors.Is(err, instagram.ErrNotFound) {
				s.invalidateAccount(username, c.latest.Peek(username).Value, c.info.Peek(username).Value, err)
			}
			c.latest.Store(username, latestGrid{}, nil, 0, 0)
			if errors.Is(err, instagram.ErrNotFound) {
				c.info.Store(username, instagram.Profile{}, err, missingTTL, 0)
			} else {
				c.info.Store(username, instagram.Profile{}, nil, 0, 0)
			}
		}
	})
	if err == nil && !profile.PostsUnavailable {
		return profile, nil
	}
	if err != nil && !isTransientMetadataError(err) {
		return instagram.Profile{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	staleInfo := false
	if err != nil {
		info := c.info.Peek(username)
		if info.Err != nil {
			return instagram.Profile{}, info.Err
		}
		if !info.Present {
			return instagram.Profile{}, err
		}
		profile, staleInfo = info.Value, info.Stale
	}
	grid := c.latest.Peek(username)
	if staleInfo || (needLatest && grid.Stale) {
		c.staleHits.Add(1)
	}
	if grid.Present {
		return withGrid(profile, grid.Value), nil
	}

	if !needLatest {
		return profile, nil
	}
	return withGrid(profile, latestGrid{unavailable: true}), nil
}

func (c *profileCache) stats() cache.Stats {
	stats := c.refresh.Stats()
	stats.Entries = c.info.Stats().Entries
	stats.Hits = c.infoHits.Load()
	stats.StaleHits = c.staleHits.Load()
	return stats
}

func withGrid(profile instagram.Profile, grid latestGrid) instagram.Profile {
	profile.Posts = grid.posts
	profile.NextCursor = grid.next
	profile.PostsUnavailable = grid.unavailable
	return profile
}
