package web

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gramless/internal/cache"
	"gramless/internal/instagram"
	"gramless/internal/proxy"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

var testCachePolicy = CachePolicy{ProfileTTL: time.Minute, GridTTL: time.Minute, PostTTL: time.Minute}

func TestMetricsDistinguishesUpstreamLimitsFromCooldownResponses(t *testing.T) {
	provider := instagram.NewHTTPProvider(&http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/limited/" {
			return &http.Response{
				StatusCode: 429, Header: http.Header{"Retry-After": {"30"}}, Body: http.NoBody,
			}, nil
		}
		if r.URL.Path != "/sample/" {
			t.Errorf("unexpected upstream lookup %s", r.URL.Path)
		}
		body := `<script type="application/json">{"data":{"xig_user_by_username":{"username":"sample"}}}</script>`
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}, "")
	h := New(provider, proxy.New(), testCachePolicy)
	for _, request := range []struct {
		path   string
		status int
	}{
		{"/sample", 200}, {"/sample", 200}, {"/limited", 429}, {"/other", 429},
		{"/proxy?url=https%3A%2F%2Fexample.test%2Fimage.jpg", 400},
	} {
		if got := testRequest(h, request.path).Code; got != request.status {
			t.Fatalf("%s returned %d, want %d", request.path, got, request.status)
		}
	}
	w := testRequest(h, "/-/metrics")
	if w.Code != 200 || !strings.Contains(w.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("metrics: status %d, headers %v, body %s", w.Code, w.Header(), w.Body)
	}
	var result struct {
		IncomingRequests uint64 `json:"incoming_requests"`
		Metadata         struct {
			AdmittedFetches  uint64 `json:"admitted_upstream_fetches"`
			RejectedFetches  uint64 `json:"rejected_upstream_fetches"`
			Requests         uint64
			UpstreamRequests uint64      `json:"upstream_requests"`
			Upstream429      uint64      `json:"upstream_429"`
			Response429      uint64      `json:"response_429"`
			ProfileCache     cache.Stats `json:"profile_cache"`
		}
		Media struct {
			Requests uint64
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	m := result.Metadata
	if result.IncomingRequests != 6 || m.AdmittedFetches != 2 || m.RejectedFetches != 1 || m.Requests != 4 || m.UpstreamRequests != 2 || m.Upstream429 != 1 || m.Response429 != 2 ||
		m.ProfileCache.Hits != 1 || result.Media.Requests != 1 {
		t.Fatalf("unexpected counters %+v", result)
	}
	if strings.Contains(w.Body.String(), "sample") || strings.Contains(w.Body.String(), "example.test") {
		t.Fatalf("metrics contains an individual request: %s", w.Body)
	}
}

func TestBrieflyCachesConfirmedMisses(t *testing.T) {
	for _, c := range []struct {
		err    error
		first  int
		second int
		calls  int
	}{
		{instagram.ErrNotFound, 404, 404, 1},
		{instagram.ErrUpstream, 502, 200, 2},
		{instagram.ErrRateLimited, 429, 200, 2},
		{instagram.ErrPrivate, 403, 200, 2},
	} {
		t.Run(c.err.Error(), func(t *testing.T) {
			p := &fixtureProvider{err: c.err}
			h := New(p, proxy.New(), testCachePolicy)
			if w := testRequest(h, "/sample"); w.Code != c.first {
				t.Fatalf("first lookup status %d, want %d", w.Code, c.first)
			}
			p.err = nil
			if w := testRequest(h, "/sample"); w.Code != c.second || p.profileCalls != c.calls {
				t.Fatalf("second lookup status %d, calls %d, want %d/%d", w.Code, p.profileCalls, c.second, c.calls)
			}
		})
	}
}

type fixtureProvider struct {
	err              error
	profileCalls     int
	postMedia        []instagram.Media
	postsUnavailable bool
}

type blockingProfileProvider struct {
	fixtureProvider
	started chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (p *blockingProfileProvider) GetProfile(ctx context.Context, username string) (instagram.Profile, error) {
	if p.calls.Add(1) == 1 {
		close(p.started)
	}
	select {
	case <-p.release:
		return instagram.Profile{Username: username}, nil
	case <-ctx.Done():
		return instagram.Profile{}, ctx.Err()
	}
}

type observedContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *observedContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestTwoVisitorsShareColdProfileFetch(t *testing.T) {
	provider := &blockingProfileProvider{started: make(chan struct{}), release: make(chan struct{})}
	h := New(provider, proxy.New(), testCachePolicy)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var unblock sync.Once
	release := func() { unblock.Do(func() { close(provider.release) }) }
	defer release()

	statuses := make(chan int, 2)
	send := func(ctx context.Context, path string) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil).WithContext(ctx))
		statuses <- w.Code
	}
	go send(ctx, "/sample")
	select {
	case <-provider.started:
	case <-ctx.Done():
		t.Fatal("first request did not reach the provider")
	}
	second := &observedContext{Context: ctx, waiting: make(chan struct{})}
	go send(second, "/SAMPLE")
	select {
	case <-second.waiting:
	case <-ctx.Done():
		t.Fatal("second request did not wait for a result")
	}
	release()
	for i := 0; i < 2; i++ {
		select {
		case status := <-statuses:
			if status != http.StatusOK {
				t.Errorf("request got status %d, want 200", status)
			}
		case <-ctx.Done():
			t.Fatal("request did not finish")
		}
	}
	if got := provider.calls.Load(); got != 1 {
		t.Fatalf("two visitors triggered %d upstream requests, want one", got)
	}
}

func TestProfileInfoAndLatestGridShareRefresh(t *testing.T) {
	p := &blockingProfileProvider{started: make(chan struct{}), release: make(chan struct{})}
	s := &site{provider: p, cachePolicy: CachePolicy{ProfileTTL: time.Minute, LatestTTL: time.Minute}, profiles: profileCache{
		info:    cache.New[instagram.Profile](time.Minute, 2),
		latest:  cache.New[latestGrid](time.Minute, 2),
		refresh: cache.New[instagram.Profile](0, 0),
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 2)
	go func() { _, err := s.cachedProfile(ctx, "sample", false); done <- err }()
	select {
	case <-p.started:
	case <-ctx.Done():
		t.Fatal("profile fetch did not start")
	}
	grid := &observedContext{Context: ctx, waiting: make(chan struct{})}
	go func() { _, err := s.cachedProfile(grid, "sample", true); done <- err }()
	select {
	case <-grid.waiting:
	case <-ctx.Done():
		t.Fatal("grid lookup did not join")
	}
	close(p.release)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if p.calls.Load() != 1 || !s.profiles.latest.Peek("sample").Fresh {
		t.Fatal("profile and grid did not share one populated refresh")
	}
}

type pagingFixture struct {
	fixtureProvider
	pageCalls int
	pageError error
}

func (p *pagingFixture) GetProfile(ctx context.Context, username string) (instagram.Profile, error) {
	profile, err := p.fixtureProvider.GetProfile(ctx, username)
	profile.NextCursor = "next+/="
	return profile, err
}

func (p *pagingFixture) GetProfilePosts(_ context.Context, profile instagram.Profile, after string) (instagram.PostPage, error) {
	p.pageCalls++
	if profile.Username != "sample" || profile.NextCursor != "next+/=" {
		return instagram.PostPage{}, instagram.ErrNotFound
	}
	switch after {
	case "next+/=":
		return instagram.PostPage{
			Posts:      []instagram.PostPreview{{Shortcode: "OlderPost12", ThumbnailURL: "https://a.cdninstagram.com/older.jpg", Video: true}},
			NextCursor: "last=/+",
		}, p.pageError
	case "last=/+":
		return instagram.PostPage{Posts: []instagram.PostPreview{{Shortcode: "LastPost123", Carousel: true}}}, p.pageError
	default:
		return instagram.PostPage{}, instagram.ErrNotFound
	}
}

func (p *fixtureProvider) GetProfile(context.Context, string) (instagram.Profile, error) {
	p.profileCalls++
	posts, followers, following := 12, 1234, 56
	profile := instagram.Profile{
		Username: "sample", DisplayName: "Sample", Bio: "<script>x</script>",
		AvatarURL: "https://a.cdninstagram.com/avatar.jpg", PostCount: &posts,
		FollowerCount: &followers, FollowingCount: &following,
		PostsUnavailable: p.postsUnavailable,
	}
	if !p.postsUnavailable {
		profile.Posts = []instagram.PostPreview{{Shortcode: "AbCdEf12345", ThumbnailURL: "https://a.cdninstagram.com/thumb.jpg"}}
	}
	return profile, p.err
}

func (p *fixtureProvider) GetPost(context.Context, string) (instagram.Post, error) {
	media := p.postMedia
	if media == nil {
		media = []instagram.Media{{URL: "https://a.cdninstagram.com/image.jpg"}, {URL: "https://a.fbcdn.net/video.mp4", Video: true}}
	}
	return instagram.Post{
		Shortcode: "AbCdEf12345", Author: "sample", Caption: "Hello", Timestamp: time.Unix(1700000000, 0),
		Media: media,
	}, p.err
}

func testRequest(h http.Handler, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	return w
}

func olderPostsLink(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	match := regexp.MustCompile(`rel="next" href="([^"]+)"`).FindStringSubmatch(w.Body.String())
	if len(match) != 2 {
		t.Fatalf("no older posts link in status %d, body %s", w.Code, w.Body)
	}
	link := html.UnescapeString(match[1])
	path, ok := strings.CutSuffix(link, "#posts")
	if !ok {
		t.Fatalf("older posts link does not focus the grid: %s", link)
	}
	return path
}

func TestSearchRedirectsToLocalRoutes(t *testing.T) {
	h := New(&fixtureProvider{}, proxy.New(), testCachePolicy)
	for input, want := range map[string]string{
		"sample": "/sample", "@Sample": "/sample", "AbCdEf12345": "/abcdef12345", "abcdefghijk": "/abcdefghijk",
		"p/AbCdEf12345": "/p/AbCdEf12345",
		"p/abcdefghijk": "/p/abcdefghijk",
		"https://www.instagram.com/sample/reel/AbCdEf12345/?igsh=tracker": "/p/AbCdEf12345",
	} {
		w := testRequest(h, "/?q="+url.QueryEscape(input))
		if w.Code != 303 || w.Header().Get("Location") != want {
			t.Errorf("search %q = %d %q, want 303 %q", input, w.Code, w.Header().Get("Location"), want)
		}
	}
	if w := testRequest(h, "/?q="+url.QueryEscape("https://example.test/p/AbCdEf12345/")); w.Code != 400 {
		t.Fatalf("external URL: status %d", w.Code)
	}
}

func TestRendersLocalMediaAndCachesProfiles(t *testing.T) {
	provider := &fixtureProvider{}
	h := New(provider, proxy.New(), testCachePolicy)
	for path, fragments := range map[string][]string{
		"/sample":                {`href="/p/AbCdEf12345?from=sample"`, `/proxy?ref=`, `&lt;script&gt;x&lt;/script&gt;`, `<link rel="icon" type="image/svg+xml" href="/static/gramless.svg?v=`, `<a href="/">gramless</a>`},
		"/SAMPLE":                {`@sample`, `/proxy?ref=`},
		"/p/AbCdEf12345?slide=2": {`<video controls`, `/proxy?ref=`, `datetime="2023-11-14T22:13:20Z"`, "nov 14, 2023 · 22:13 utc", "Hello"},
		"/":                      {`<title>gramless</title>`, `<link rel="icon" type="image/svg+xml" href="/static/gramless.svg?v=`, `<h1 id="home-title"><img class="home-logo" src="/static/gramless.svg?v=`, `alt="gramless"`, `<input`, `href="/static/style.css?v=`},
	} {
		w := testRequest(h, path)
		if w.Code != 200 || strings.Contains(w.Body.String(), "<script") ||
			strings.Contains(w.Body.String(), `src="https://`) ||
			!strings.Contains(w.Header().Get("Content-Security-Policy"), "script-src 'none'") {
			t.Fatalf("%s: %d %v %s", path, w.Code, w.Header(), w.Body)
		}
		for _, fragment := range fragments {
			if !strings.Contains(w.Body.String(), fragment) {
				t.Errorf("%s missing %q", path, fragment)
			}
		}
	}
	if provider.profileCalls != 1 {
		t.Fatalf("profile calls = %d", provider.profileCalls)
	}
}

func TestProfileShowsFollowerAndFollowingCountsWithoutPostCount(t *testing.T) {
	h := New(&fixtureProvider{}, proxy.New(), testCachePolicy)
	w := testRequest(h, "/sample")
	body := w.Body.String()
	if w.Code != http.StatusOK || strings.Contains(body, "<dt>posts</dt>") ||
		!strings.Contains(body, "<dt>followers</dt><dd>1,234</dd>") ||
		!strings.Contains(body, "<dt>following</dt><dd>56</dd>") ||
		!strings.Contains(body, `<h2 id="posts">posts</h2>`) {
		t.Fatalf("unexpected profile counts or posts heading: %d %s", w.Code, body)
	}
}

func TestPhotoCarouselArrowsTargetHiddenMarkers(t *testing.T) {
	h := New(&fixtureProvider{postMedia: []instagram.Media{
		{URL: "https://a.cdninstagram.com/first.jpg"}, {URL: "https://a.cdninstagram.com/second.jpg"},
	}}, proxy.New(), testCachePolicy)
	w := testRequest(h, "/p/AbCdEf12345")
	body := w.Body.String()
	for _, fragment := range []string{
		`aria-label="media carousel"`, `<span class="slide-target" id="slide-1" hidden></span>`,
		`<span class="slide-target" id="slide-2" hidden></span>`,
		`href="#slide-2" aria-label="next slide"`, `href="#slide-1" aria-label="previous slide"`,
		"1 / 2", "2 / 2", `aria-label="download photo from slide 1"`, `aria-label="download photo from slide 2"`,
	} {
		if w.Code != 200 || !strings.Contains(body, fragment) {
			t.Errorf("carousel response %d is missing %q", w.Code, fragment)
		}
	}
	if strings.Count(body, `class="carousel-slide"`) != 2 || strings.Contains(body, "<script") {
		t.Fatalf("unexpected carousel markup: %s", body)
	}
	if strings.Contains(body, "preview=1") {
		t.Fatal("post viewer media uses the thumbnail cache path")
	}
	if strings.Contains(body, `class="carousel-slide" id="slide-`) {
		t.Fatal("a visible slide is a fragment target and can move the page")
	}
}

func TestPhotoCarouselReloadOpensTheSameSlide(t *testing.T) {
	h := New(&fixtureProvider{postMedia: []instagram.Media{
		{URL: "https://a.cdninstagram.com/first.jpg", Alt: "first photo"},
		{URL: "https://a.cdninstagram.com/second.jpg", Alt: "second photo"},
	}}, proxy.New(), testCachePolicy)
	const path = "/p/AbCdEf12345"
	const slidePath = path + "?from=sample&slide=2"
	const slideLink = `href="/p/AbCdEf12345?from=sample&amp;slide=2">reload this page</a>`
	w := testRequest(h, path+"?from=sample&after=invalid&next=https://example.test")
	body := w.Body.String()
	if w.Code != http.StatusOK || !strings.Contains(body, slideLink) || !strings.Contains(body, ">slide 2 of 2</span>") {
		t.Errorf("photo gallery returned %d without the second slide's recovery link or accessible position", w.Code)
	}
	if strings.Contains(body, "after=invalid") || strings.Contains(body, "example.test") {
		t.Error("gallery links kept unrecognized query values")
	}

	w = testRequest(h, slidePath)
	body = w.Body.String()
	if w.Code != http.StatusOK || !strings.Contains(body, `alt="second photo"`) || strings.Contains(body, `alt="first photo"`) {
		t.Errorf("the second slide's URL returned %d without displaying just the second photo", w.Code)
	}
	for _, fragment := range []string{slideLink, `href="/p/AbCdEf12345?from=sample&amp;slide=1" aria-label="previous slide"`, `href="/sample#post-AbCdEf12345"`} {
		if !strings.Contains(body, fragment) {
			t.Errorf("the second slide is missing %q", fragment)
		}
	}
}

func TestVideoCarouselOnlyRendersTheSelectedSlide(t *testing.T) {
	h := New(&pagingFixture{}, proxy.New(), testCachePolicy)
	olderPath := olderPostsLink(t, testRequest(h, "/sample"))
	grid := testRequest(h, olderPath)
	postPath := viewerLink(t, grid, "/p/OlderPost12?")
	photo := testRequest(h, postPath)
	if body := photo.Body.String(); photo.Code != http.StatusOK || strings.Count(body, `class="carousel-slide"`) != 1 ||
		!strings.Contains(body, "1 / 2") || !strings.Contains(body, `aria-label="download photo from slide 1"`) || strings.Contains(body, "<video ") {
		t.Fatalf("photo slide includes unexpected media: %d %s", photo.Code, body)
	}
	videoURL := viewerLink(t, photo, "/p/OlderPost12?")
	if !strings.HasSuffix(videoURL, "&from=sample&slide=2") {
		t.Fatalf("unexpected next slide link %q", videoURL)
	}
	video := testRequest(h, videoURL)
	if body := video.Body.String(); video.Code != http.StatusOK || strings.Count(body, `class="carousel-slide"`) != 1 ||
		strings.Count(body, "<video ") != 1 || !strings.Contains(body, "2 / 2") || !strings.Contains(body, `aria-label="download video from slide 2"`) ||
		strings.Contains(body, "download photo") || strings.Contains(body, "<script") {
		t.Fatalf("video slide includes unexpected media: %d %s", video.Code, body)
	}
	if back := viewerLink(t, video, "/sample?after="); back != olderPath+"#post-OlderPost12" {
		t.Fatalf("back link %q did not restore the original profile page and tile", back)
	}
	previousURL := viewerLink(t, video, "/p/OlderPost12?")
	if !strings.HasSuffix(previousURL, "&from=sample&slide=1") {
		t.Fatalf("unexpected previous slide link %q", previousURL)
	}
	for _, path := range []string{previousURL, postPath + "&slide=999", postPath + "&slide=invalid"} {
		w := testRequest(h, path)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "1 / 2") || strings.Contains(w.Body.String(), "<video ") {
			t.Errorf("%s did not show the first slide: %d %s", path, w.Code, w.Body)
		}
	}
}

func TestSingleMediaPostHasNoCarouselControls(t *testing.T) {
	h := New(&fixtureProvider{postMedia: []instagram.Media{{URL: "https://a.fbcdn.net/video.mp4", Video: true}}}, proxy.New(), testCachePolicy)
	w := testRequest(h, "/p/AbCdEf12345")
	body := w.Body.String()
	if w.Code != 200 || !strings.Contains(body, `<video controls playsinline preload="metadata"`) ||
		strings.Contains(body, `aria-label="media carousel"`) || strings.Contains(body, "next slide") ||
		strings.Count(body, `aria-label="download video"`) != 1 ||
		strings.Count(body, `<span class="download-icon" aria-hidden="true"></span>`) != 1 || strings.Contains(body, ">download video</a>") {
		t.Fatalf("single media post: status %d, body %s", w.Code, body)
	}
	_, card, _ := strings.Cut(body, `<div class="media">`)
	card, _, _ = strings.Cut(card, `</div>`)
	if !strings.Contains(card, `aria-label="download video"`) {
		t.Fatal("the download control must be inside the media card")
	}
}

func TestUpstreamErrorsRenderStatusPages(t *testing.T) {
	for err, status := range map[error]int{
		instagram.ErrNotFound: 404, instagram.ErrPrivate: 403, instagram.ErrRateLimited: 429, instagram.ErrUpstream: 502,
	} {
		w := testRequest(New(&fixtureProvider{err: err}, proxy.New(), testCachePolicy), "/sample")
		if w.Code != status || !strings.Contains(w.Body.String(), `<h1 id="error-title">`) {
			t.Errorf("provider error %s = %d %s", err, w.Code, w.Body)
		}
	}
}

func TestLoginRedirectExplainsInstanceSpecificFailure(t *testing.T) {
	h := New(&fixtureProvider{err: instagram.ErrLoginRequired}, proxy.New(), testCachePolicy)
	w := testRequest(h, "/sample")
	if w.Code != http.StatusBadGateway ||
		!strings.Contains(w.Body.String(), "instagram requested sign-in from this gramless instance.") {
		t.Fatalf("login redirect: status %d, body %s", w.Code, w.Body)
	}
}

func TestEmbeddedStylesAndProxyRoutes(t *testing.T) {
	h := New(&fixtureProvider{}, proxy.New(), testCachePolicy)
	w := testRequest(h, "/static/style.css")
	if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/css") ||
		!strings.Contains(w.Body.String(), "#0e0e0e") {
		t.Fatalf("embedded stylesheet: status %d, headers %v", w.Code, w.Header())
	}
	icon := testRequest(h, "/static/gramless.svg")
	if icon.Code != 200 || icon.Header().Get("Content-Type") != "image/svg+xml" ||
		!strings.Contains(icon.Body.String(), "<svg") || !strings.Contains(icon.Body.String(), `<title id="title">gramless</title>`) {
		t.Fatalf("embedded icon: status %d, headers %v", icon.Code, icon.Header())
	}
	home := testRequest(h, "/")
	if strings.Contains(home.Body.String(), `<h1 id="home-title">Gramless</h1>`) || strings.Contains(home.Body.String(), `<h1 id="home-title">gramless</h1>`) {
		t.Fatalf("homepage should show the icon instead of a text title: %s", home.Body)
	}
	if w := testRequest(h, "/proxy?url=https%3A%2F%2Fexample.test%2Fphoto.jpg"); w.Code != 400 {
		t.Fatalf("media proxy rejected upstream with status %d, want 400", w.Code)
	}
	if w := testRequest(h, "/unknown/path"); w.Code != 404 {
		t.Fatalf("unknown route status = %d, want 404", w.Code)
	}
}

func TestHomepageLoadsEmbeddedFontsFromSameOrigin(t *testing.T) {
	h := New(&fixtureProvider{}, proxy.New(), testCachePolicy)
	w := testRequest(h, "/")
	if !strings.Contains(w.Header().Get("Content-Security-Policy"), "font-src 'self'") {
		t.Fatal("homepage policy must allow same-origin fonts")
	}
	css := testRequest(h, "/static/style.css").Body.String()
	for _, name := range []string{"jetbrains-mono-nerd-regular.woff2", "jetbrains-mono-nerd-bold.woff2"} {
		path := "/static/fonts/" + name
		if !strings.Contains(css, "fonts/"+name) {
			t.Errorf("stylesheet does not reference %s", name)
		}
		w := testRequest(h, path)
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "font/woff2" ||
			!strings.HasPrefix(w.Body.String(), "wOF2") {
			t.Errorf("%s returned an invalid font response with status %d and type %q", path, w.Code, w.Header().Get("Content-Type"))
		}
	}
}

func TestOlderPostsLinkLoadsAndCachesOnePage(t *testing.T) {
	provider := &pagingFixture{}
	h := New(provider, proxy.New(), testCachePolicy)

	first := testRequest(h, "/sample")
	if first.Code != 200 || provider.pageCalls != 0 || !strings.Contains(first.Body.String(), `<h2 id="posts">posts</h2>`) ||
		!strings.Contains(first.Body.String(), `rel="next"`) || strings.Contains(first.Body.String(), `rel="prev"`) {
		t.Fatalf("initial profile: status %d, paging calls %d, body %s", first.Code, provider.pageCalls, first.Body)
	}
	if !strings.Contains(first.Body.String(), `aria-label="previous page"><span aria-hidden="true">‹</span>`) ||
		!strings.Contains(first.Body.String(), `aria-label="next page"><span aria-hidden="true">›</span>`) {
		t.Fatal("profile pagination should use chevrons with accessible page labels")
	}
	if strings.Contains(first.Body.String(), `class="tile-type`) {
		t.Fatal("photo tile should have no media badge")
	}
	olderPath := olderPostsLink(t, first)
	var lastPath string
	for _, path := range []string{olderPath, strings.Replace(olderPath, "/sample?", "/SAMPLE?", 1)} {
		older := testRequest(h, path)
		body := older.Body.String()
		if older.Code != 200 || !strings.Contains(body, `href="/p/OlderPost12?`) ||
			!strings.Contains(body, `aria-label="video OlderPost12"`) ||
			!strings.Contains(body, `<span class="tile-type tile-type-video" aria-hidden="true"></span>`) ||
			!strings.Contains(body, `rel="next"`) ||
			!strings.Contains(body, `rel="prev" href="/sample#posts"`) ||
			strings.Contains(body, "newest posts") ||
			strings.Contains(body, `href="/p/AbCdEf12345?`) || strings.Contains(body, "<script") {
			t.Fatalf("older profile: status %d, body %s", older.Code, body)
		}
		lastPath = olderPostsLink(t, older)
	}
	if provider.profileCalls != 1 || provider.pageCalls != 1 {
		t.Fatalf("upstream calls: %d profiles, %d older pages", provider.profileCalls, provider.pageCalls)
	}
	last := testRequest(h, lastPath)
	if last.Code != 200 || provider.pageCalls != 2 || !strings.Contains(last.Body.String(), `href="/p/LastPost123?`) ||
		!strings.Contains(last.Body.String(), `aria-label="carousel LastPost123"`) ||
		!strings.Contains(last.Body.String(), `<span class="tile-type tile-type-carousel" aria-hidden="true"></span>`) ||
		strings.Contains(last.Body.String(), `rel="next"`) ||
		!strings.Contains(last.Body.String(), `rel="prev" href="`+olderPath+`#posts"`) {
		t.Fatalf("last batch: status %d, paging calls %d, body %s", last.Code, provider.pageCalls, last.Body)
	}
}

func TestOlderPostsRateLimitPreservesProfile(t *testing.T) {
	retryAt := time.Now().UTC().Truncate(time.Second).Add(time.Minute + time.Millisecond)
	wantHeader := retryAt.Truncate(time.Second).Add(time.Second).Format(http.TimeFormat)
	provider := &pagingFixture{pageError: &instagram.RateLimitError{RetryAt: retryAt}}
	h := New(provider, proxy.New(), testCachePolicy)
	olderPath := olderPostsLink(t, testRequest(h, "/sample"))
	w := testRequest(h, olderPath)
	if w.Code != 429 || !strings.Contains(w.Body.String(), "instagram lookups are paused on this instance") ||
		w.Header().Get("Retry-After") != wantHeader ||
		!strings.Contains(w.Body.String(), "@sample") || strings.Contains(w.Body.String(), `rel="next"`) {
		t.Fatalf("rate-limited page: status %d, body %s", w.Code, w.Body)
	}
}

func TestOlderPostsRejectsUnissuedCursorsBeforeFetch(t *testing.T) {
	provider := &pagingFixture{}
	h := New(provider, proxy.New(), testCachePolicy)
	olderPath := olderPostsLink(t, testRequest(h, "/sample"))
	for _, path := range []string{
		"/sample?after=next%2B%2F%3D",
		strings.Replace(olderPath, "/sample?", "/another_user?", 1),
		olderPath + "extra",
	} {
		if w := testRequest(h, path); w.Code != 400 {
			t.Errorf("unissued pagination path %q returned %d, want 400", path, w.Code)
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("HEAD", olderPath, nil))
	if w.Code != 405 || provider.pageCalls != 0 || provider.profileCalls != 1 {
		t.Fatalf("HEAD status = %d, paging calls = %d, profile calls = %d", w.Code, provider.pageCalls, provider.profileCalls)
	}
}

func TestProfileRefreshFallsBackOnlyForTransientFailures(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
	}{
		{instagram.ErrUpstreamTimeout, http.StatusOK},
		{instagram.ErrRateLimited, http.StatusOK},
		{instagram.ErrPrivate, http.StatusForbidden},
		{instagram.ErrNotFound, http.StatusNotFound},
		{instagram.ErrLoginRequired, http.StatusBadGateway},
	} {
		t.Run(tc.err.Error(), func(t *testing.T) {
			p := &fixtureProvider{}
			h := New(p, proxy.New(), CachePolicy{ProfileTTL: time.Nanosecond, StaleTTL: time.Minute})
			if w := testRequest(h, "/sample"); w.Code != http.StatusOK {
				t.Fatalf("warming cache returned %d", w.Code)
			}
			p.err = tc.err
			w := testRequest(h, "/sample")
			if w.Code != tc.status || p.profileCalls != 2 {
				t.Fatalf("refresh returned %d after %d provider calls", w.Code, p.profileCalls)
			}
			if tc.err == instagram.ErrPrivate || tc.err == instagram.ErrLoginRequired {
				p.err = instagram.ErrUpstreamTimeout
				if w := testRequest(h, "/sample"); w.Code != http.StatusGatewayTimeout {
					t.Fatalf("revoked profile reappeared after a later timeout, status %d", w.Code)
				}
			}
		})
	}
}

func TestProfileShowsBioWhenGridIsUnavailable(t *testing.T) {
	h := New(&fixtureProvider{postsUnavailable: true}, proxy.New(), testCachePolicy)
	w := testRequest(h, "/sample")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "&lt;script&gt;x&lt;/script&gt;") ||
		!strings.Contains(w.Body.String(), "gramless could not load this profile’s posts.") {
		t.Fatalf("partial profile: status %d, body %s", w.Code, w.Body)
	}
}

type highlightsFixture struct{ fixtureProvider }

func (p *highlightsFixture) GetProfile(ctx context.Context, username string) (instagram.Profile, error) {
	profile, err := p.fixtureProvider.GetProfile(ctx, username)
	profile.Highlights = []instagram.HighlightPreview{{ID: "100123", Title: "Launch", CoverURL: "https://a.cdninstagram.com/cover.jpg"}}
	return profile, err
}

func (*highlightsFixture) GetHighlight(_ context.Context, id string) (instagram.StoryReel, error) {
	if id != "100123" {
		return instagram.StoryReel{}, instagram.ErrNotFound
	}
	return instagram.StoryReel{Title: "Launch", Owner: "sample",
		Media: []instagram.Media{{URL: "https://a.cdninstagram.com/photo.jpg"}, {URL: "https://a.fbcdn.net/clip.mp4", Video: true}}}, nil
}

func TestHighlightViewerDistinguishesEmptyMediaFromMissingPage(t *testing.T) {
	for _, tc := range []struct {
		name           string
		upstreamStatus int
		upstreamBody   string
		wantStatus     int
		wantMessage    string
	}{
		{
			name:           "empty media connection",
			upstreamStatus: http.StatusOK,
			upstreamBody:   `<script type="application/json">{"data":{"xdt_api__v1__feed__reels_media__connection":{"edges":[]}}}</script>`,
			wantStatus:     http.StatusForbidden,
			wantMessage:    "this highlight isn’t available without signing in to instagram.",
		},
		{"not found", http.StatusNotFound, "", http.StatusNotFound, "page not found"},
		{"gone", http.StatusGone, "", http.StatusNotFound, "page not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := instagram.NewHTTPProvider(&http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				if want := "/stories/highlights/100123/"; r.URL.Path != want {
					t.Errorf("upstream path = %q, want %q", r.URL.Path, want)
				}
				return &http.Response{StatusCode: tc.upstreamStatus, Body: io.NopCloser(strings.NewReader(tc.upstreamBody))}, nil
			})}, "")
			h := New(provider, proxy.New(), testCachePolicy)
			w := testRequest(h, "/stories/highlights/100123?from=sample&highlights=2")
			if w.Code != tc.wantStatus || !strings.Contains(w.Body.String(), tc.wantMessage) {
				t.Errorf("viewer returned %d, want %d with %q", w.Code, tc.wantStatus, tc.wantMessage)
			}
			if !strings.Contains(w.Body.String(), `href="/sample?highlights=2#highlight-100123"`) {
				t.Error("viewer lost its link back to the highlight on the profile")
			}
		})
	}
}

func TestPublicHighlightRendersThroughMediaProxy(t *testing.T) {
	h := New(&highlightsFixture{}, proxy.New(), testCachePolicy)
	profile := testRequest(h, "/sample")
	if profile.Code != http.StatusOK || !strings.Contains(profile.Body.String(), `href="/stories/highlights/100123?from=sample"`) {
		t.Fatalf("profile did not link to the highlight, status %d", profile.Code)
	}
	w := testRequest(h, viewerLink(t, profile, "/stories/highlights/100123?"))
	body := w.Body.String()
	if w.Code != http.StatusOK || !strings.Contains(body, "<h1>Launch</h1>") ||
		!strings.Contains(body, `aria-label="media carousel"`) || !strings.Contains(body, `src="/proxy?ref=`) ||
		!strings.Contains(body, `class="profile-back" href="/sample#highlight-100123"`) ||
		!strings.Contains(body, `class="download-action" href="/proxy?ref=`) ||
		!strings.Contains(body, `aria-label="download photo from slide 1"`) ||
		strings.Contains(body, "download video") || strings.Contains(body, "fbcdn.net") {
		t.Fatalf("highlight response %d: %s", w.Code, body)
	}
	w = testRequest(h, viewerLink(t, w, "/stories/highlights/100123?"))
	body = w.Body.String()
	if w.Code != http.StatusOK || !strings.Contains(body, `<video controls`) ||
		!strings.Contains(body, `class="download-action" href="/proxy?ref=`) ||
		!strings.Contains(body, `aria-label="download video from slide 2"`) ||
		strings.Contains(body, "download photo") || strings.Contains(body, "fbcdn.net") {
		t.Fatalf("highlight video response %d: %s", w.Code, body)
	}
}

type pagedHighlightsFixture struct{ pagingFixture }

func (p *pagedHighlightsFixture) GetProfile(ctx context.Context, username string) (instagram.Profile, error) {
	profile, err := p.pagingFixture.GetProfile(ctx, username)
	for id := 100116; id <= 100123; id++ {
		value := strconv.Itoa(id)
		profile.Highlights = append(profile.Highlights, instagram.HighlightPreview{ID: value, Title: "Highlight " + value})
	}
	return profile, err
}

func (*pagedHighlightsFixture) GetHighlight(ctx context.Context, id string) (instagram.StoryReel, error) {
	return (&highlightsFixture{}).GetHighlight(ctx, id)
}

func TestHighlightPagesKeepPostCursorAndViewerReturn(t *testing.T) {
	h := New(&pagedHighlightsFixture{}, proxy.New(), testCachePolicy)
	postsPath := olderPostsLink(t, testRequest(h, "/sample"))
	w := testRequest(h, postsPath)
	body := w.Body.String()
	if w.Code != http.StatusOK || strings.Count(body, `id="highlight-`) != 6 || strings.Contains(body, `id="highlight-100123"`) ||
		!strings.Contains(body, `aria-label="next highlights"`) {
		t.Fatalf("unexpected first highlight page: %d %s", w.Code, body)
	}
	highlightsPath := postsPath + "&highlights=2"
	if !strings.Contains(body, `href="`+html.EscapeString(highlightsPath)+`" aria-label="next highlights"`) {
		t.Fatal("next highlights link should keep the post cursor without a scroll target")
	}
	w = testRequest(h, highlightsPath)
	body = w.Body.String()
	if w.Code != http.StatusOK || strings.Count(body, `id="highlight-`) != 2 || !strings.Contains(body, `id="post-OlderPost12"`) ||
		!strings.Contains(body, `href="`+postsPath+`" aria-label="previous highlights"`) {
		t.Fatalf("unexpected second highlight page: %d %s", w.Code, body)
	}
	if nextPosts := olderPostsLink(t, w); !strings.HasSuffix(nextPosts, "&highlights=2") {
		t.Fatalf("next posts link lost the highlight page: %q", nextPosts)
	}
	highlightPath := viewerLink(t, w, "/stories/highlights/100123?")
	w = testRequest(h, highlightPath)
	w = testRequest(h, viewerLink(t, w, "/stories/highlights/100123?"))
	if back := viewerLink(t, w, "/sample?after="); back != highlightsPath+"#highlight-100123" {
		t.Fatalf("back link lost the highlight page after switching slides: %q", back)
	}
}

func TestActiveStoriesAreUnavailable(t *testing.T) {
	provider := instagram.NewHTTPProvider(&http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/sample/" {
			t.Errorf("unexpected upstream request for %s", r.URL.Path)
		}
		body := `<script type="application/json">{"data":{"xig_user_by_username":{"username":"sample","latest_reel_media":` +
			strconv.FormatInt(time.Now().Add(-time.Hour).Unix(), 10) + `}}}</script>`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}, "")
	h := New(provider, proxy.New(), testCachePolicy)
	if w := testRequest(h, "/sample"); w.Code != http.StatusOK || strings.Contains(w.Body.String(), "/stories/sample") {
		t.Fatalf("profile returned %d or linked to active stories", w.Code)
	}
	if w := testRequest(h, "/stories/sample"); w.Code != http.StatusNotFound {
		t.Fatalf("former active story route returned %d", w.Code)
	}
}

func TestFormerProfileTabsUseThePostsGrid(t *testing.T) {
	h := New(&fixtureProvider{}, proxy.New(), testCachePolicy)
	for _, path := range []string{"/sample", "/sample?tab=reels", "/sample?tab=tagged"} {
		w := testRequest(h, path)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `href="/p/AbCdEf12345?from=sample"`) ||
			strings.Contains(w.Body.String(), `class="profile-tabs"`) {
			t.Errorf("%s returned %d and did not show the shared posts grid", path, w.Code)
		}
	}
}

func viewerLink(t *testing.T, w *httptest.ResponseRecorder, pathPrefix string) string {
	t.Helper()
	match := regexp.MustCompile(`href="(` + regexp.QuoteMeta(pathPrefix) + `[^"]*)"`).FindStringSubmatch(w.Body.String())
	if len(match) != 2 {
		t.Fatalf("no link for %q in response %d", pathPrefix, w.Code)
	}
	return html.UnescapeString(match[1])
}

func TestViewerBackLinkRestoresOlderProfilePageAndTile(t *testing.T) {
	provider := &pagingFixture{}
	h := New(provider, proxy.New(), testCachePolicy)
	olderPath := olderPostsLink(t, testRequest(h, "/sample"))
	grid := testRequest(h, olderPath)
	if !strings.Contains(grid.Body.String(), `id="post-OlderPost12"`) {
		t.Fatal("older post lacked a return anchor")
	}
	post := testRequest(h, viewerLink(t, grid, "/p/OlderPost12?"))
	back := viewerLink(t, post, "/sample?after=")
	if post.Code != http.StatusOK || back != olderPath+"#post-OlderPost12" {
		t.Fatalf("post returned %d and back path %q, want %q", post.Code, back, olderPath+"#post-OlderPost12")
	}
	returned := testRequest(h, strings.SplitN(back, "#", 2)[0])
	if returned.Code != http.StatusOK || !strings.Contains(returned.Body.String(), `id="post-OlderPost12"`) || provider.pageCalls != 1 {
		t.Fatalf("return to older posts returned %d, with %d provider fetches", returned.Code, provider.pageCalls)
	}
}

func TestViewerBackLinkRejectsUntrustedProfileAndCursor(t *testing.T) {
	h := New(&pagingFixture{}, proxy.New(), testCachePolicy)
	olderPath := olderPostsLink(t, testRequest(h, "/sample"))
	older, err := url.Parse(olderPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		query string
		want  string
	}{
		{"", "/sample"},
		{"?from=https%3A%2F%2Fexample.test", "/sample"},
		{"?from=other&after=" + url.QueryEscape(older.Query().Get("after")), "/other#post-AbCdEf12345"},
	} {
		w := testRequest(h, "/p/AbCdEf12345"+tc.query)
		if w.Code != http.StatusOK ||
			!strings.Contains(w.Body.String(), `class="profile-back" href="`+tc.want+`" aria-label="back to profile"><span aria-hidden="true">‹</span></a>`) {
			t.Errorf("post with query %q returned %d and lacked safe back link %q", tc.query, w.Code, tc.want)
		}
	}
}

type bioLinksFixture struct {
	fixtureProvider
	links []instagram.ProfileLink
}

func (p *bioLinksFixture) GetProfile(ctx context.Context, username string) (instagram.Profile, error) {
	profile, err := p.fixtureProvider.GetProfile(ctx, username)
	profile.BioLinks = p.links
	return profile, err
}

func TestProfileBioLinksUseACompactDisclosure(t *testing.T) {
	first := instagram.ProfileLink{URL: "https://www.example.test/page", Title: "Project homepage"}
	second := instagram.ProfileLink{URL: "https://other.test/docs", Title: "Documentation"}
	profile := func(links ...instagram.ProfileLink) string {
		t.Helper()
		w := testRequest(New(&bioLinksFixture{links: links}, proxy.New(), testCachePolicy), "/sample")
		if w.Code != http.StatusOK {
			t.Fatalf("profile returned HTTP %d", w.Code)
		}
		return w.Body.String()
	}

	if body := profile(); strings.Contains(body, `class="bio-link`) {
		t.Fatal("profile without links has a bio-link control")
	}
	if body := profile(first); strings.Contains(body, "<details") ||
		!strings.Contains(body, `href="https://www.example.test/page" rel="ugc noreferrer">www.example.test`) {
		t.Fatal("a single bio link should open its destination directly")
	}
	body := profile(first, second)
	_, disclosure, ok := strings.Cut(body, `<details class="bio-link-disclosure">`)
	if !ok {
		t.Fatal("multiple bio links should start collapsed")
	}
	disclosure, _, _ = strings.Cut(disclosure, "</details>")
	if !strings.Contains(disclosure, "<summary>www.example.test and 1 more</summary>") {
		t.Fatal("multiple bio links should start collapsed with the first domain and count")
	}
	for _, url := range []string{first.URL, second.URL} {
		if !strings.Contains(disclosure, `href="`+url+`" rel="ugc noreferrer"`) {
			t.Errorf("missing bio link %s inside the disclosure", url)
		}
	}
}

func TestLatestGridRefreshesIndependentlyOfProfileInformation(t *testing.T) {
	p := &pagingFixture{}
	policy := testCachePolicy
	policy.LatestTTL = time.Nanosecond
	h := New(p, proxy.New(), policy)
	first := testRequest(h, "/sample")
	older := olderPostsLink(t, first)
	if w := testRequest(h, older); w.Code != http.StatusOK || p.profileCalls != 1 || p.pageCalls != 1 {
		t.Fatalf("older grid should reuse profile information: status %d, profile calls %d, page calls %d", w.Code, p.profileCalls, p.pageCalls)
	}
	if w := testRequest(h, "/sample"); w.Code != http.StatusOK || p.profileCalls != 2 || p.pageCalls != 1 {
		t.Fatalf("latest grid should refresh independently: status %d, profile calls %d, page calls %d", w.Code, p.profileCalls, p.pageCalls)
	}
}

func TestLatestGridRefreshHonorsAccessRestrictionsWhileProfileIsFresh(t *testing.T) {
	p := &fixtureProvider{}
	policy := testCachePolicy
	policy.LatestTTL = time.Nanosecond
	policy.StaleTTL = time.Minute
	h := New(p, proxy.New(), policy)
	if w := testRequest(h, "/sample"); w.Code != http.StatusOK {
		t.Fatalf("warming cache returned %d", w.Code)
	}
	p.err = instagram.ErrPrivate
	if w := testRequest(h, "/sample"); w.Code != http.StatusForbidden {
		t.Fatalf("grid refresh with private response returned %d", w.Code)
	}
	p.err = instagram.ErrUpstreamTimeout
	if w := testRequest(h, "/sample"); w.Code != http.StatusGatewayTimeout {
		t.Fatalf("profile reappeared after access was revoked, status %d", w.Code)
	}
}

func TestMetricsCountStaleProfileAndGridOncePerResponse(t *testing.T) {
	p := &fixtureProvider{}
	h := New(p, proxy.New(), CachePolicy{ProfileTTL: time.Nanosecond, StaleTTL: time.Minute})
	if w := testRequest(h, "/sample"); w.Code != http.StatusOK {
		t.Fatalf("warming profile returned %d", w.Code)
	}
	p.err = instagram.ErrUpstreamTimeout
	for range 2 {
		if w := testRequest(h, "/sample"); w.Code != http.StatusOK {
			t.Fatalf("stale profile returned %d", w.Code)
		}
	}
	var metrics struct {
		Metadata metadataMetrics
	}
	w := testRequest(h, "/-/metrics")
	if err := json.Unmarshal(w.Body.Bytes(), &metrics); err != nil {
		t.Fatal(err)
	}
	if got := metrics.Metadata.ProfileCache.StaleHits; got != 2 {
		t.Fatalf("expected two stale profile hits, got %d", got)
	}
}

func TestMetricsCountClientAdmissionRejections(t *testing.T) {
	h := New(&fixtureProvider{}, proxy.New(), testCachePolicy)
	for i := 0; i <= clientRequests; i++ {
		want := http.StatusOK
		if i == clientRequests {
			want = http.StatusTooManyRequests
		}
		if w := testRequest(h, "/sample"); w.Code != want {
			t.Fatalf("request %d returned %d, want %d", i+1, w.Code, want)
		} else if want == http.StatusTooManyRequests && (!strings.Contains(w.Body.String(), "your connection has been rate limited") ||
			!strings.Contains(w.Body.String(), "gramless is temporarily limiting page requests from your connection")) {
			t.Fatal("visitor limit did not explain which connection is affected")
		}
	}
	var metrics struct {
		Metadata metadataMetrics
	}
	if err := json.Unmarshal(testRequest(h, "/-/metrics").Body.Bytes(), &metrics); err != nil {
		t.Fatal(err)
	}
	if m := metrics.Metadata; m.RejectedRequests != 1 || m.ClientLimitRejections != 1 || m.Response429 != 1 || m.IncomingRequests != clientRequests+1 || m.AdmittedRequests != clientRequests || m.RejectedUpstreamFetches != 0 {
		t.Fatalf("unexpected rejection counters: %+v", m)
	}
}

func TestPrivateProfileInvalidatesRelatedCachedContent(t *testing.T) {
	p := &fixtureProvider{err: instagram.ErrPrivate}
	s := &site{provider: p, profiles: profileCache{
		info: cache.New[instagram.Profile](time.Minute, 2), latest: cache.New[latestGrid](time.Minute, 2),
		refresh: cache.New[instagram.Profile](0, 0),
	}, older: cache.New[instagram.PostPage](time.Minute, 2), posts: cache.New[postView](time.Minute, 2),
		highlights: cache.New[reelView](time.Minute, 2)}
	s.older.Set("sample:cursor", instagram.PostPage{})
	s.posts.Set("oldpost", postView{post: instagram.Post{Author: "Sample"}})
	s.posts.Set("otherpost", postView{post: instagram.Post{Author: "other"}})
	s.highlights.Set("42", reelView{Owner: "sample"})
	if _, err := s.cachedProfile(context.Background(), "sample", false); !errors.Is(err, instagram.ErrPrivate) {
		t.Fatalf("profile returned %v", err)
	}
	if s.older.Peek("sample:cursor").Present || s.posts.Peek("oldpost").Present || s.highlights.Peek("42").Present || !s.posts.Peek("otherpost").Present {
		t.Fatal("private profile did not evict exactly its related content")
	}
}

func TestMetricsBearerToken(t *testing.T) {
	policy := testCachePolicy
	policy.MetricsToken = "scraper-secret"
	h := New(&fixtureProvider{}, proxy.New(), policy)
	for header, status := range map[string]int{
		"": 404, "Bearer wrong": 404, "Basic scraper-secret": 404, "Bearer scraper-secret": 200,
	} {
		req := httptest.NewRequest(http.MethodGet, "/-/metrics?token=scraper-secret", nil)
		req.Header.Set("Authorization", header)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("authorization case returned %d, want %d", w.Code, status)
		}
	}
}

func TestHealthEndpointIsPublicAndUpstreamIndependent(t *testing.T) {
	policy := testCachePolicy
	policy.MetricsToken = "scraper-secret"
	provider := &fixtureProvider{err: instagram.ErrUpstream}
	h := New(provider, proxy.New(), policy)
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, "/-/healthz", nil))
		if w.Code != http.StatusNoContent || w.Body.Len() != 0 || provider.profileCalls != 0 {
			t.Fatalf("%s health check returned %d with body %q and %d profile calls", method, w.Code, w.Body.String(), provider.profileCalls)
		}
	}
	provider.err = nil
	search := testRequest(h, "/?q=healthz")
	if search.Code != http.StatusSeeOther || search.Header().Get("Location") != "/healthz" {
		t.Fatalf("healthz search returned %d and %q", search.Code, search.Header().Get("Location"))
	}
	if w := testRequest(h, search.Header().Get("Location")); w.Code != http.StatusOK || provider.profileCalls != 1 {
		t.Fatalf("healthz profile returned %d with %d profile lookups", w.Code, provider.profileCalls)
	}
}

type privacyRaceProvider struct {
	fixtureProvider
	started chan struct{}
	resume  chan struct{}
}

func (p *privacyRaceProvider) GetPost(ctx context.Context, shortcode string) (instagram.Post, error) {
	close(p.started)
	select {
	case <-p.resume:
		return instagram.Post{Shortcode: shortcode, Author: "Sample", Media: []instagram.Media{{URL: "https://a.fbcdn.net/photo.jpg"}}}, nil
	case <-ctx.Done():
		return instagram.Post{}, ctx.Err()
	}
}

func TestUncachedInFlightPostCannotPublishAfterPrivateVerdict(t *testing.T) {
	p := &privacyRaceProvider{fixtureProvider: fixtureProvider{err: instagram.ErrPrivate}, started: make(chan struct{}), resume: make(chan struct{})}
	h := New(p, proxy.New(), testCachePolicy)
	done := make(chan int, 1)
	go func() { done <- testRequest(h, "/p/AbCdEf").Code }()
	select {
	case <-p.started:
	case <-time.After(time.Second):
		t.Fatal("post lookup did not start")
	}
	profile := testRequest(h, "/sample")
	close(p.resume)
	if profile.Code != http.StatusForbidden || <-done != http.StatusForbidden {
		t.Fatal("privacy verdict did not block the in-flight post")
	}
	if body := testRequest(h, "/-/metrics").Body.String(); !strings.Contains(body, `"post_cache": {`) {
		t.Fatal("missing post cache metrics")
	} else {
		var metrics struct{ Metadata metadataMetrics }
		if err := json.Unmarshal([]byte(body), &metrics); err != nil || metrics.Metadata.PostCache.Entries != 0 {
			t.Fatalf("private post was retained: %+v, %v", metrics.Metadata.PostCache, err)
		}
	}
}

type mediaRefreshProvider struct {
	fixtureProvider
	loads int
}

func (p *mediaRefreshProvider) GetPost(_ context.Context, shortcode string) (instagram.Post, error) {
	p.loads++
	return instagram.Post{Shortcode: shortcode, Author: "sample",
		Media: []instagram.Media{{URL: "https://a.fbcdn.net/photo.jpg"}}}, nil
}

func TestReopeningPostRevalidatesUnavailableMediaOnce(t *testing.T) {
	provider := &mediaRefreshProvider{}
	var unavailableAt time.Time
	h := newWebHandler(provider, proxy.New(), testCachePolicy, func(raw string, loadedAt time.Time) bool {
		return raw == "https://a.fbcdn.net/photo.jpg" && unavailableAt.After(loadedAt)
	})
	for i, loads := range []int{1, 1, 2, 2} {
		if i == 2 {
			unavailableAt = time.Now()
		}
		if w := testRequest(h, "/p/AbCdEf"); w.Code != http.StatusOK || provider.loads != loads {
			t.Fatalf("visit %d returned %d with %d loads, want 200 and %d loads", i, w.Code, provider.loads, loads)
		}
	}
}

func TestHighlightSearch(t *testing.T) {
	h := New(&highlightsFixture{}, proxy.New(), testCachePolicy)
	for _, query := range []string{
		"https://www.instagram.com/stories/highlights/100123/?igsh=tracker",
		"instagram.com/stories/highlights/100123/",
		"/stories/highlights/100123",
	} {
		w := testRequest(h, "/?q="+url.QueryEscape(query))
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/stories/highlights/100123" {
			t.Errorf("%q returned %d %q", query, w.Code, w.Header().Get("Location"))
		}
	}
	for _, query := range []string{
		"https://example.test/stories/highlights/100123/",
		"https://www.instagram.com/stories/sample/100123/",
		"https://www.instagram.com/stories/reel/100123/",
		"/stories/highlights/bad-id", "//instagram.com/stories/highlights/100123",
	} {
		if w := testRequest(h, "/?q="+url.QueryEscape(query)); w.Code != http.StatusBadRequest {
			t.Errorf("%q returned %d, want 400", query, w.Code)
		}
	}
}

func TestMediaRecoveryLink(t *testing.T) {
	single := New(&fixtureProvider{postMedia: []instagram.Media{{URL: "https://a.fbcdn.net/photo.jpg"}}}, proxy.New(), testCachePolicy)
	gallery := New(&highlightsFixture{}, proxy.New(), testCachePolicy)
	for _, tc := range []struct {
		handler    http.Handler
		path, link string
	}{
		{single, "/p/AbCdEf12345?ref=ignored&after=https%3A%2F%2Fexample.test&highlights=private-token", "/p/AbCdEf12345"},
		{single, "/p/AbCdEf12345?from=sample&after=https%3A%2F%2Fexample.test&highlights=02", "/p/AbCdEf12345?from=sample&amp;highlights=2"},
		{gallery, "/p/AbCdEf12345?slide=2&from=sample&next=https://example.test", "/p/AbCdEf12345?from=sample&amp;slide=2"},
		{gallery, "/stories/highlights/100123?slide=2", "/stories/highlights/100123?slide=2"},
	} {
		w := testRequest(tc.handler, tc.path)
		expected := `href="` + tc.link + `">reload this page</a>`
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), expected) || strings.Contains(w.Body.String(), "example.test") {
			t.Errorf("%s did not include the local recovery link %q", tc.path, expected)
		}
	}
}

func TestHomepageOffersVisibleSearchSubmit(t *testing.T) {
	h := New(&fixtureProvider{}, proxy.New(), testCachePolicy)
	for _, path := range []string{"/", "/?q=https%3A%2F%2Fexample.test"} {
		body := testRequest(h, path).Body.String()
		if !strings.Contains(body, `<form action="/" method="get" role="search">`) ||
			!strings.Contains(body, `<button type="submit">search</button>`) {
			t.Errorf("%s does not offer a visible submit button in the same search form", path)
		}
	}
}

func TestAboutExplainsPrivacyAndReporting(t *testing.T) {
	provider := &fixtureProvider{}
	h := New(provider, proxy.New(), testCachePolicy)
	if home := testRequest(h, "/"); !strings.Contains(home.Body.String(), `href="/-/about"`) {
		t.Fatal("homepage is missing the About link")
	}
	w := testRequest(h, "/-/about")
	if w.Code != http.StatusOK || provider.profileCalls != 0 {
		t.Fatalf("About returned %d with %d upstream calls", w.Code, provider.profileCalls)
	}
	for _, fragment := range []string{"your IP address", "retention", "bio links", "active stories", "issues/new?template=bug.yml"} {
		if !strings.Contains(w.Body.String(), fragment) {
			t.Errorf("About is missing %q", fragment)
		}
	}
}

func TestMetricsReportRevisionAndCoalescedMediaRefresh(t *testing.T) {
	provider := &waitingMediaRefreshProvider{started: make(chan struct{}), release: make(chan struct{})}
	policy := testCachePolicy
	policy.BuildRevision = "test-revision"
	var unavailable atomic.Bool
	h := newWebHandler(provider, proxy.New(), policy, func(_ string, loadedAt time.Time) bool {
		return unavailable.Load() && loadedAt.Before(provider.markedAt)
	})
	const path = "/p/AbCdEf12345"
	if w := testRequest(h, path); w.Code != http.StatusOK {
		t.Fatalf("seed response = %d", w.Code)
	}
	provider.markedAt = time.Now()
	unavailable.Store(true)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	results := make(chan int, 2)
	fetch := func(ctx context.Context) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx))
		results <- w.Code
	}
	go fetch(ctx)
	select {
	case <-provider.started:
	case <-ctx.Done():
		t.Fatal("revalidation did not start")
	}
	waiter := &observedContext{Context: ctx, waiting: make(chan struct{})}
	go fetch(waiter)
	select {
	case <-waiter.waiting:
	case <-ctx.Done():
		t.Fatal("request did not join the in-flight revalidation")
	}
	close(provider.release)
	for range 2 {
		if got := <-results; got != http.StatusOK {
			t.Fatalf("refresh response = %d", got)
		}
	}
	var stats struct {
		BuildRevision string `json:"build_revision"`
		Metadata      struct {
			MediaRevalidations uint64 `json:"media_revalidations"`
		}
	}
	if err := json.Unmarshal(testRequest(h, "/-/metrics").Body.Bytes(), &stats); err != nil {
		t.Fatal(err)
	}
	if stats.BuildRevision != "test-revision" || stats.Metadata.MediaRevalidations != 1 || provider.calls.Load() != 2 {
		t.Fatalf("unexpected metrics %+v; upstream calls %d", stats, provider.calls.Load())
	}
}

type waitingMediaRefreshProvider struct {
	fixtureProvider
	calls            atomic.Int32
	markedAt         time.Time
	started, release chan struct{}
}

func (p *waitingMediaRefreshProvider) GetPost(ctx context.Context, shortcode string) (instagram.Post, error) {
	if p.calls.Add(1) == 2 {
		close(p.started)
		select {
		case <-p.release:
		case <-ctx.Done():
			return instagram.Post{}, ctx.Err()
		}
	}
	return p.fixtureProvider.GetPost(ctx, shortcode)
}

func TestPublicStatusUsesLocalObservationsAndIgnoresVisitorLimits(t *testing.T) {
	var calls atomic.Int32
	provider := instagram.NewHTTPProvider(&http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"30"}}, Body: http.NoBody}, nil
	})}, "")
	policy := testCachePolicy
	policy.MetricsToken = "private-metrics-token"
	policy.BuildRevision = "status-test-revision"
	policy.ClientLimits.Requests = 1
	h := New(provider, proxy.New(), policy)

	home := testRequest(h, "/")
	if !strings.Contains(home.Body.String(), `href="/-/status"`) {
		t.Error("homepage does not link to status")
	}
	first := testRequest(h, "/-/status")
	if first.Code != http.StatusOK || calls.Load() != 0 ||
		strings.Count(first.Body.String(), "no recent observation") != 2 ||
		!strings.Contains(first.Body.String(), "status-test-revision") {
		t.Fatalf("initial status: %d with %d calls", first.Code, calls.Load())
	}
	if w := testRequest(h, "/sample"); w.Code != http.StatusTooManyRequests {
		t.Fatalf("upstream limit yielded %d", w.Code)
	}
	if w := testRequest(h, "/sample"); w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), "your connection has been rate limited") {
		t.Fatalf("visitor limit yielded %d", w.Code)
	}
	w := testRequest(h, "/-/status")
	body := w.Body.String()
	if w.Code != http.StatusOK || !strings.Contains(body, "temporarily rate limited") ||
		strings.Count(body, "no recent observation") != 1 || calls.Load() != 1 ||
		strings.Contains(body, "private-metrics-token") || strings.Contains(body, "upstream_requests") ||
		strings.Contains(body, "your connection has been rate limited") {
		t.Fatalf("unexpected public status after limits, status %d and %d upstream calls", w.Code, calls.Load())
	}
}

func TestMediaRecoveryKeepsProfileBoundPageCursor(t *testing.T) {
	h := New(&pagingFixture{}, proxy.New(), testCachePolicy)
	older := olderPostsLink(t, testRequest(h, "/sample"))
	_, query, _ := strings.Cut(older, "?")
	for _, source := range []string{"sample", "someoneelse"} {
		w := testRequest(h, "/p/AbCdEf12345?"+query+"&from="+source+"&slide=2")
		reload := regexp.MustCompile(`href="([^"]+)">reload this page</a>`).FindStringSubmatch(w.Body.String())
		if len(reload) != 2 {
			t.Fatalf("missing reload link for %s", source)
		}
		location, err := url.Parse(html.UnescapeString(reload[1]))
		if err != nil {
			t.Fatal(err)
		}
		if (location.Query().Get("after") != "") != (source == "sample") {
			t.Errorf("reload did not enforce cursor owner for %s", source)
		}
	}
}
