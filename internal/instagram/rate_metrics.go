package instagram

import (
	"strings"
	"sync/atomic"
)

const (
	rateLimitProfile = iota
	rateLimitOlderPosts
	rateLimitPost
	rateLimitHighlight
	rateLimitBootstrap
	rateLimitOperationCount
)

type operationRateLimits [rateLimitOperationCount]atomic.Uint64

type RateLimitEvents struct {
	Profile    uint64 `json:"profile"`
	OlderPosts uint64 `json:"older_posts"`
	Post       uint64 `json:"post"`
	Highlight  uint64 `json:"highlight"`
	Bootstrap  uint64 `json:"bootstrap"`
}

func (c *operationRateLimits) record(path string) {
	operation := rateLimitProfile
	switch {
	case path == "/":
		operation = rateLimitBootstrap
	case path == "/api/graphql":
		operation = rateLimitOlderPosts
	case strings.HasPrefix(path, "/p/"):
		operation = rateLimitPost
	case strings.HasPrefix(path, "/stories/highlights/"):
		operation = rateLimitHighlight
	}
	c[operation].Add(1)
}

func (c *operationRateLimits) snapshot() RateLimitEvents {
	return RateLimitEvents{
		Profile:    c[rateLimitProfile].Load(),
		OlderPosts: c[rateLimitOlderPosts].Load(),
		Post:       c[rateLimitPost].Load(),
		Highlight:  c[rateLimitHighlight].Load(),
		Bootstrap:  c[rateLimitBootstrap].Load(),
	}
}
