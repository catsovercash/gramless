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
	mu       sync.Mutex
	info     *cache.Cache[instagram.Profile]
	latest   *cache.Cache[latestGrid]
	refresh  *cache.Cache[instagram.Profile]
	infoHits atomic.Uint64
}

func (s *site) cachedProfile(ctx context.Context, username string, needLatest bool) (instagram.Profile, error) {
	c := &s.profiles
	c.mu.Lock()
	profile, verdict, fresh, _ := c.info.Peek(username)
	grid, _, gridFresh, gridRetained := c.latest.Peek(username)
	if fresh && (verdict != nil || !needLatest || gridFresh) {
		c.infoHits.Add(1)
		c.mu.Unlock()
		if gridRetained {
			profile = withGrid(profile, grid)
		}
		return profile, verdict
	}
	c.mu.Unlock()

	profile, err := c.refresh.LoadAndPublish(ctx, username, func(ctx context.Context) (instagram.Profile, error) {
		return s.provider.GetProfile(ctx, username)
	}, func(profile instagram.Profile, err error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		switch {
		case err == nil:
			grid := profileGrid(profile)
			profile.Posts = nil
			profile.PostsUnavailable = false
			c.info.Store(username, profile, nil, s.cachePolicy.ProfileTTL, s.stalePolicy.Window)
			if _, _, _, retained := c.latest.Peek(username); grid.unavailable && retained {
				c.latest.DelayRefresh(username, s.stalePolicy.RetryDelay)
			} else {
				c.latest.Store(username, grid, nil, s.cachePolicy.LatestTTL, s.stalePolicy.Window)
			}
		case isTransientMetadataError(err):
			c.info.DelayRefresh(username, s.stalePolicy.RetryDelay)
			c.latest.DelayRefresh(username, s.stalePolicy.RetryDelay)
		case errors.Is(err, instagram.ErrNotFound), errors.Is(err, instagram.ErrPrivate), errors.Is(err, instagram.ErrLoginRequired):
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
	if err != nil {
		var retained bool
		profile, verdict, _, retained = c.info.Peek(username)
		if verdict != nil {
			return instagram.Profile{}, verdict
		}
		if !retained {
			return instagram.Profile{}, err
		}
	}
	if grid, _, _, retained := c.latest.Peek(username); retained {
		return withGrid(profile, grid), nil
	}
	if !needLatest {
		return profile, nil
	}
	return withGrid(profile, latestGrid{unavailable: true}), nil
}

func (c *profileCache) stats() cache.Stats {
	stats := c.refresh.Stats()
	stats.Hits = c.infoHits.Load()
	return stats
}

func withGrid(profile instagram.Profile, grid latestGrid) instagram.Profile {
	profile.Posts = grid.posts
	profile.NextCursor = grid.next
	profile.PostsUnavailable = grid.unavailable
	return profile
}
