package instagram

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"gramless/internal/cache"
	"gramless/internal/telemetry"
)

const (
	origin           = "https://www.instagram.com"
	defaultUserAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/142.0.0.0 Safari/537.36"
	maxPageBytes     = 8 << 20
)

// HTTPProvider reads the data that Instagram embeds in its public web pages.
type HTTPProvider struct {
	observations    telemetry.Observations
	client          http.Client
	userAgent       string
	bootstrap       *cache.Cache[anonymousTokens]
	throttle        *requestThrottle
	requests        atomic.Uint64
	admittedFetches atomic.Uint64
	limited         atomic.Uint64
	graphqlLimited  atomic.Uint64
	login           atomic.Uint64
	timeouts        atomic.Uint64
	network         atomic.Uint64
	unexpected      atomic.Uint64
	latency         telemetry.Latency
	rateLimitEvents operationRateLimits
}

type FetchStats struct {
	AdmittedUpstreamFetches uint64     `json:"admitted_upstream_fetches"`
	ConsecutiveRateLimits   uint64     `json:"consecutive_rate_limits"`
	BudgetResetAt           *time.Time `json:"budget_reset_at"`
	BudgetRemaining         int        `json:"budget_remaining"`
	BudgetUsed              int        `json:"budget_used"`
	telemetry.ResponseTiming
	ThrottleRejections         ThrottleRejections `json:"throttle_rejections"`
	RateLimitEvents            RateLimitEvents    `json:"rate_limit_events_by_operation"`
	QueueOccupancy             int                `json:"queue_occupancy"`
	QueueCapacity              int                `json:"queue_capacity"`
	CooldownActive             bool               `json:"cooldown_active"`
	CooldownRemainingMS        int64              `json:"cooldown_remaining_ms"`
	CooldownUntil              *time.Time         `json:"cooldown_until,omitempty"`
	UpstreamRequests           uint64             `json:"upstream_requests"`
	UpstreamRateLimited        uint64             `json:"upstream_429"`
	UpstreamGraphQLRateLimited uint64             `json:"upstream_graphql_rate_limited"`
	UpstreamLoginRequired      uint64             `json:"upstream_login_required"`
	UpstreamTimeout            uint64             `json:"upstream_timeout"`
	UpstreamNetworkError       uint64             `json:"upstream_network_error"`
	UpstreamUnexpectedResponse uint64             `json:"upstream_unexpected_response"`
}

func (h *HTTPProvider) Stats() FetchStats {
	stats := FetchStats{
		AdmittedUpstreamFetches: h.admittedFetches.Load(),
		ConsecutiveRateLimits:   h.throttle.consecutiveLimits.Load(),
		ThrottleRejections:      h.throttle.rejectionStats(),
		ResponseTiming:          h.latency.Snapshot(),
		RateLimitEvents:         h.rateLimitEvents.snapshot(),
		QueueOccupancy:          len(h.throttle.pending), QueueCapacity: cap(h.throttle.pending),
		UpstreamRequests: h.requests.Load(), UpstreamRateLimited: h.limited.Load(),
		UpstreamGraphQLRateLimited: h.graphqlLimited.Load(), UpstreamLoginRequired: h.login.Load(), UpstreamTimeout: h.timeouts.Load(),
		UpstreamNetworkError: h.network.Load(), UpstreamUnexpectedResponse: h.unexpected.Load(),
	}
	now := h.throttle.now()
	used, oldest := h.throttle.budgetSnapshot(now)
	stats.BudgetUsed = used
	stats.BudgetRemaining = h.throttle.config.Budget - used
	if stats.BudgetRemaining == 0 {
		reset := oldest.Add(h.throttle.config.Window).UTC()
		stats.BudgetResetAt = &reset
	}
	if limit := h.throttle.cooldown(now); limit != nil {
		stats.CooldownActive = true
		stats.CooldownRemainingMS = max(1, limit.RetryAt.Sub(now).Milliseconds())
		retryAt := limit.RetryAt.UTC()
		stats.CooldownUntil = &retryAt
	}
	return stats
}

// Availability describes recent metadata responses without fetching upstream.
func (h *HTTPProvider) Availability() telemetry.Availability {
	now := h.throttle.now()
	recent := h.observations.Recent(now)
	if h.throttle.cooldown(now) != nil && recent != telemetry.SignInRequired {
		return telemetry.Limited
	}
	return recent
}

func (h *HTTPProvider) upstreamFailure(ctx context.Context, reason error) error {
	if ctx.Err() == nil {
		outcome := telemetry.Failed
		if reason == ErrLoginRequired {
			outcome = telemetry.SignInRequired
		}
		h.observations.Record(h.throttle.now(), outcome)
	}
	switch reason {
	case ErrLoginRequired:
		h.login.Add(1)
	case ErrUpstreamTimeout:
		h.timeouts.Add(1)
	case ErrUpstreamNetwork:
		h.network.Add(1)
	case ErrUnexpectedResponse:
		h.unexpected.Add(1)
	}
	return reason
}

func (h *HTTPProvider) requestFailure(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	var limited *RateLimitError
	if errors.As(err, &limited) {
		return limited
	}
	if errors.Is(err, ErrUnexpectedResponse) {
		return h.upstreamFailure(ctx, ErrUnexpectedResponse)
	}
	var timeout net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout()) {
		return h.upstreamFailure(ctx, ErrUpstreamTimeout)
	}
	return h.upstreamFailure(ctx, ErrUpstreamNetwork)
}

type observedTransport struct {
	transport http.RoundTripper
	provider  *HTTPProvider
}

func (t observedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	if err := t.provider.throttle.charge(t.provider.throttle.now()); err != nil {
		return nil, err
	}
	t.provider.requests.Add(1)
	started := time.Now()
	resp, err := t.transport.RoundTrip(req)
	if err == nil && resp != nil {
		t.provider.latency.Observe(time.Since(started))
		if resp.StatusCode == http.StatusTooManyRequests {
			t.provider.limited.Add(1)
		}
		if isRedirect(resp.StatusCode) {
			// net/http parses Location before calling CheckRedirect.
			if _, err := req.URL.Parse(resp.Header.Get("Location")); err != nil {
				if resp.Body != nil {
					resp.Body.Close()
				}
				return nil, ErrUnexpectedResponse
			}
		}
	}
	return resp, err
}

var _ Provider = (*HTTPProvider)(nil)
var _ ProfilePostsProvider = (*HTTPProvider)(nil)

func NewHTTPProvider(client *http.Client, userAgent string) *HTTPProvider {
	return NewHTTPProviderWithThrottle(client, userAgent, ThrottleConfig{})
}

func NewHTTPProviderWithThrottle(client *http.Client, userAgent string, limits ThrottleConfig) *HTTPProvider {
	c := *client
	c.Jar = nil
	if c.Timeout == 0 {
		c.Timeout = 12 * time.Second
	}
	c.CheckRedirect = func(r *http.Request, via []*http.Request) error {
		if len(via) >= 3 || r.URL.Scheme != "https" || r.URL.Host != "www.instagram.com" ||
			r.URL.User != nil || r.URL.RawQuery != "" {
			return http.ErrUseLastResponse
		}
		// A post can redirect to the canonical reel or TV path for its shortcode.
		original := strings.Split(strings.Trim(via[0].URL.Path, "/"), "/")
		next := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(original) == 2 && original[0] == "p" && len(next) == 2 &&
			(next[0] == "p" || next[0] == "reel" || next[0] == "tv") && original[1] == next[1] {
			return nil
		}
		return http.ErrUseLastResponse
	}
	if userAgent == "" {
		userAgent = defaultUserAgent
	}
	h := &HTTPProvider{
		userAgent: userAgent,
		bootstrap: cache.New[anonymousTokens](5*time.Minute, 1),
		throttle:  newRequestThrottle(limits),
	}
	if c.Transport == nil {
		c.Transport = http.DefaultTransport
	}
	c.Transport = observedTransport{transport: c.Transport, provider: h}
	h.client = c
	return h
}

func (h *HTTPProvider) GetProfile(ctx context.Context, username string) (Profile, error) {
	if !ValidUsername(username) {
		return Profile{}, ErrNotFound
	}
	username = strings.ToLower(username)
	body, headers, err := h.fetchPage(ctx, "/"+username+"/")
	if err != nil {
		return Profile{}, err
	}
	fields := make(map[string]json.RawMessage)
	missing := false
	for _, result := range pageFields(body, "xig_user_by_username") {
		if string(result.value) == "null" {
			missing = missing || !result.hasErrors
			continue
		}
		var fragment struct {
			Username  string
			IsPrivate bool `json:"is_private"`
		}
		if json.Unmarshal(result.value, &fragment) != nil || (fragment.Username != "" && !strings.EqualFold(fragment.Username, username)) {
			continue
		}
		if fragment.IsPrivate {
			return Profile{}, ErrPrivate
		}
		// Details and timeline queries can both specify the username.
		var fragmentFields map[string]json.RawMessage
		if err := json.Unmarshal(result.value, &fragmentFields); err != nil {
			continue
		}
		for key, value := range fragmentFields {
			if string(value) != "null" {
				fields[key] = value
			}
		}
	}
	const timelineField = "polaris_ordered_timeline_connection"
	timeline := fields[timelineField]
	delete(fields, timelineField)

	var data profileData
	merged, err := json.Marshal(fields)
	if err != nil || json.Unmarshal(merged, &data) != nil {
		return Profile{}, h.upstreamFailure(ctx, ErrUnexpectedResponse)
	}
	if data.Username == "" {
		if missing {
			return Profile{}, ErrNotFound
		}
		return Profile{}, h.upstreamFailure(ctx, ErrUnexpectedResponse)
	}
	gridUnavailable := len(timeline) > 0 && json.Unmarshal(timeline, &data.Timeline) != nil
	if gridUnavailable {
		data.Timeline = nil
	}
	profile := data.profile()
	if count := profile.PostCount; gridUnavailable || (data.Timeline == nil && count != nil && *count > 0) {
		profile.PostsUnavailable = true
	}
	if profile.NextCursor != "" {
		profile.pagination.tokens = readAnonymousTokens(body, headers)
	}
	return profile, nil
}

func (h *HTTPProvider) GetPost(ctx context.Context, shortcode string) (Post, error) {
	if !ValidShortcode(shortcode) {
		return Post{}, ErrNotFound
	}
	body, _, err := h.fetchPage(ctx, "/p/"+shortcode+"/")
	if err != nil {
		return Post{}, err
	}
	gated := false
	for _, result := range pageFields(body, "xig_polaris_media") {
		var response struct {
			LoggedOut json.RawMessage `json:"if_not_gated_logged_out"`
		}
		if json.Unmarshal(result.value, &response) != nil {
			continue
		}
		if string(response.LoggedOut) == "null" {
			gated = gated || !result.hasErrors
			continue
		}
		var data mediaData
		if json.Unmarshal(response.LoggedOut, &data) == nil && (data.Code == "" || data.Code == shortcode) {
			if post, ok := data.post(shortcode); ok {
				return post, nil
			}
		}
	}
	if gated {
		return Post{}, ErrPrivate
	}
	return Post{}, h.upstreamFailure(ctx, ErrUnexpectedResponse)
}

func (h *HTTPProvider) fetchPage(ctx context.Context, path string) ([]byte, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+path, nil)
	if err != nil {
		return nil, nil, ErrUpstream
	}
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	req.Header.Set("Sec-Fetch-Dest", "document")
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.Header.Set("Sec-Fetch-Site", "none")
	return h.fetch(req)
}

func (h *HTTPProvider) fetch(req *http.Request) ([]byte, http.Header, error) {
	release, err := h.throttle.acquire(req.Context())
	if err != nil {
		return nil, nil, err
	}
	defer release()
	h.admittedFetches.Add(1)

	req.Header.Set("User-Agent", h.userAgent)
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	resp, err := h.client.Do(req)
	if err != nil {
		return nil, nil, h.requestFailure(req.Context(), err)
	}
	defer resp.Body.Close()
	loginRequired := false
	defer func() { h.throttle.observeLogin(loginRequired) }()
	graphql := req.URL.Path == "/api/graphql"
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound, http.StatusGone:
		h.observations.Record(h.throttle.now(), telemetry.Responding)
		h.throttle.resetBackoff()
		return nil, nil, ErrNotFound
	case http.StatusTooManyRequests:
		h.rateLimitEvents.record(req.URL.Path)
		h.observations.Record(h.throttle.now(), telemetry.RateLimitObserved)
		return nil, nil, h.throttle.pause(resp.Header.Get("Retry-After"))
	default:
		if isRedirect(resp.StatusCode) && loginRedirect(req, resp) {
			h.throttle.resetBackoff()
			loginRequired = true
			return nil, nil, h.upstreamFailure(req.Context(), ErrLoginRequired)
		}
		if !graphql || (resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusForbidden) {
			h.throttle.resetBackoff()
			return nil, nil, h.upstreamFailure(req.Context(), ErrUnexpectedResponse)
		}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPageBytes+1))
	if err != nil {
		return nil, nil, h.requestFailure(req.Context(), err)
	}
	if len(body) > maxPageBytes {
		return nil, nil, h.upstreamFailure(req.Context(), ErrUnexpectedResponse)
	}
	if graphql {
		switch graphQLRestriction(body) {
		case ErrRateLimited:
			h.graphqlLimited.Add(1)
			h.rateLimitEvents.record(req.URL.Path)
			h.observations.Record(h.throttle.now(), telemetry.RateLimitObserved)
			return nil, nil, h.throttle.pause(resp.Header.Get("Retry-After"))
		case ErrLoginRequired:
			h.throttle.resetBackoff()
			loginRequired = true
			return nil, nil, h.upstreamFailure(req.Context(), ErrLoginRequired)
		}
	}
	h.throttle.resetBackoff()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, h.upstreamFailure(req.Context(), ErrUnexpectedResponse)
	}
	h.observations.Record(h.throttle.now(), telemetry.Responding)
	return body, resp.Header, nil
}

func isRedirect(status int) bool {
	switch status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	default:
		return false
	}
}

func loginRedirect(req *http.Request, resp *http.Response) bool {
	location, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		return false
	}
	if resp.Request != nil {
		req = resp.Request
	}
	target := req.URL.ResolveReference(location)
	if target.Scheme != "https" || target.User != nil || strings.TrimSuffix(target.Path, "/") != "/accounts/login" {
		return false
	}
	switch strings.ToLower(target.Host) {
	case "www.instagram.com", "instagram.com", "m.instagram.com":
		return true
	default:
		return false
	}
}
