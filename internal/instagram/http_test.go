package instagram

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestUpstreamRateLimitPausesDifferentLookups(t *testing.T) {
	ctx := context.Background()
	calls := 0
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return &http.Response{
				StatusCode: 429, Header: http.Header{"Retry-After": {"20"}}, Body: http.NoBody,
			}, nil
		}
		return &http.Response{
			StatusCode: 200, Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader(`<script type="application/json">{"data":{"xig_user_by_username":{"username":"second"}}}</script>`)),
		}, nil
	})}
	provider := NewHTTPProvider(client, "")
	now := time.Date(2026, time.November, 29, 12, 0, 0, 0, time.UTC)
	provider.throttle.now = func() time.Time { return now }
	retryAt := now.Add(20 * time.Second)
	for _, username := range []string{"first", "second"} {
		_, err := provider.GetProfile(ctx, username)
		var limited *RateLimitError
		if !errors.Is(err, ErrRateLimited) || !errors.As(err, &limited) || !limited.RetryAt.Equal(retryAt) {
			t.Fatalf("%s: unexpected cooldown %v, want deadline %v", username, err, retryAt)
		}
	}
	if calls != 1 {
		t.Fatalf("%d upstream requests during cooldown, want 1", calls)
	}
	now = retryAt
	if result, err := provider.GetProfile(ctx, "second"); err != nil || result.Username != "second" || calls != 2 {
		t.Fatalf("after cooldown: profile %q, error %v, requests %d", result.Username, err, calls)
	}
}

func TestRetryAfterDeadline(t *testing.T) {
	now := time.Date(2026, time.November, 29, 12, 0, 0, 0, time.UTC)
	for header, delay := range map[string]time.Duration{
		"0":  0,
		"12": 12 * time.Second,
		now.Add(5 * time.Minute).Format(http.TimeFormat): 5 * time.Minute,
		"":        time.Minute,
		"invalid": time.Minute,
	} {
		if got := retryAfterDeadline(now, header); !got.Equal(now.Add(delay)) {
			t.Errorf("Retry-After %q = %v, want %v", header, got, now.Add(delay))
		}
	}
}

type queuedContext struct {
	context.Context
	queued chan<- struct{}
}

func (c queuedContext) Done() <-chan struct{} {
	select {
	case c.queued <- struct{}{}:
	default:
	}
	return c.Context.Done()
}

func TestThrottleFullQueueHonorsActiveCooldown(t *testing.T) {
	gate := newRequestThrottle()
	gate.pending = make(chan struct{}, 2)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	release, err := gate.acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	queued := make(chan struct{}, 1)
	result := make(chan error, 1)
	go func() {
		done, err := gate.acquire(queuedContext{Context: ctx, queued: queued})
		if done != nil {
			done()
		}
		result <- err
	}()
	select {
	case <-queued:
	case <-ctx.Done():
		t.Fatal("second lookup did not enter the queue")
	}
	if _, err := gate.acquire(ctx); !errors.Is(err, ErrBusy) {
		t.Fatalf("full queue returned %v, want ErrBusy", err)
	}
	gate.pause("20")
	if _, err := gate.acquire(ctx); !errors.Is(err, ErrRateLimited) {
		t.Errorf("full queue during cooldown returned %v, want ErrRateLimited", err)
	}
	release()
	release = nil
	if err := <-result; !errors.Is(err, ErrRateLimited) {
		t.Fatalf("queued lookup returned %v after cooldown began, want ErrRateLimited", err)
	}
}

func TestThrottleSpacesSuccessfulFetches(t *testing.T) {
	gate := newRequestThrottle()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	start := time.Now()
	release, err := gate.acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	release()
	release, err = gate.acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if elapsed := time.Since(start); elapsed < requestInterval {
		t.Fatalf("two fetches started within %v, want at least %v", elapsed, requestInterval)
	}
}

func fixtureClient(t *testing.T, path string, status int, body string) *http.Client {
	t.Helper()
	return &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "www.instagram.com" || r.URL.Path != path || r.Method != "GET" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL)
		}
		if !strings.Contains(r.Header.Get("User-Agent"), "Mozilla/") || r.Header.Get("Cookie") != "" {
			t.Fatalf("unexpected request headers %v", r.Header)
		}
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
}

func TestOlderPostsFetchesOneBatchAfterClick(t *testing.T) {
	const profile = `<script type="application/json">{"require":[["LSD",[],{"token":"page-token"}]],"data":{"xig_user_by_username":{"id":"relay-profile-id","username":"sample","polaris_ordered_timeline_connection":{"edges":[{"node":{"code":"RecentPost1"}}],"page_info":{"has_next_page":true,"end_cursor":"first+/="}}}}}</script>`
	const older = `{"data":{"node":{"polaris_ordered_timeline_connection":{"edges":[{"node":{"code":"OlderPost12","display_uri":"https://a.cdninstagram.com/older.jpg"}}],"page_info":{"has_next_page":true,"end_cursor":"next+/="}}}}}`
	requests := 0
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		if r.URL.Host != "www.instagram.com" {
			t.Fatalf("unexpected host %s", r.URL.Host)
		}
		switch {
		case requests == 1 && r.Method == "GET" && r.URL.Path == "/sample/":
			headers := http.Header{}
			headers.Add("Set-Cookie", "csrftoken=anonymous-csrf; Path=/; Secure")
			headers.Add("Set-Cookie", "mid=unrelated; Path=/; Secure")
			return &http.Response{StatusCode: 200, Header: headers, Body: io.NopCloser(strings.NewReader(profile))}, nil
		case requests == 2 && r.Method == "POST" && r.URL.Path == "/api/graphql":
			if r.Header.Get("Cookie") != "csrftoken=anonymous-csrf" || r.Header.Get("X-CSRFToken") != "anonymous-csrf" ||
				r.Header.Get("X-FB-LSD") != "page-token" {
				t.Fatalf("unexpected anonymous request headers %v", r.Header)
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatal(err)
			}
			form, err := url.ParseQuery(string(body))
			if err != nil {
				t.Fatal(err)
			}
			var variables struct {
				ID, After string
				First     int
			}
			if err := json.Unmarshal([]byte(form.Get("variables")), &variables); err != nil {
				t.Fatal(err)
			}
			if variables.ID != "relay-profile-id" || variables.After != "first+/=" || variables.First != 12 ||
				form.Get("doc_id") != "28904005159232689" || form.Get("lsd") != "page-token" {
				t.Fatalf("unexpected query data %+v %v", variables, form)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(older))}, nil
		default:
			t.Fatalf("unexpected request %d: %s %s", requests, r.Method, r.URL)
			return nil, nil
		}
	})}
	provider := NewHTTPProvider(client, "")
	p, err := provider.GetProfile(context.Background(), "sample")
	if err != nil || requests != 1 || p.NextCursor != "first+/=" || len(p.Posts) != 1 {
		t.Fatalf("initial profile = %+v, %v after %d requests", p, err, requests)
	}
	batch, err := provider.GetProfilePosts(context.Background(), p, p.NextCursor)
	if err != nil || requests != 2 || batch.NextCursor != "next+/=" || len(batch.Posts) != 1 ||
		batch.Posts[0].Shortcode != "OlderPost12" || batch.Posts[0].ThumbnailURL != "https://a.cdninstagram.com/older.jpg" {
		t.Fatalf("older posts = %+v, %v after %d requests", batch, err, requests)
	}
}

func TestOlderPostsReusesLazyAnonymousBootstrap(t *testing.T) {
	const profileHTML = `<script type="application/json">{"data":{"xig_user_by_username":{"id":"relay-profile-id","username":"sample","polaris_ordered_timeline_connection":{"edges":[{"node":{"code":"RecentPost1"}}],"page_info":{"has_next_page":true,"end_cursor":"first"}}}}}</script>`
	const bootstrapHTML = `<script type="application/json">{"require":[["LSD",[],{"token":"fallback-token"}]]}</script>`
	const pageJSON = `for (;;);{"data":{"node":{"polaris_ordered_timeline_connection":{"edges":[],"page_info":{"has_next_page":false,"end_cursor":"unused"}}}}}`
	const partialPageJSON = `{"errors":[{"message":"execution error"}],"data":{"node":{"polaris_ordered_timeline_connection":{"edges":null,"page_info":null}}}}`
	bootstraps, queries := 0, 0
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		header := make(http.Header)
		var body string
		switch r.URL.Path {
		case "/sample/":
			body = profileHTML
		case "/":
			bootstraps++
			body = bootstrapHTML
		case "/api/graphql":
			queries++
			if r.Header.Get("X-FB-LSD") != "fallback-token" || r.Header.Get("Cookie") != "" {
				t.Fatalf("unexpected bootstrap headers %v", r.Header)
			}
			body = pageJSON
			if queries == 3 {
				body = partialPageJSON
			}
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL)
		}
		return &http.Response{StatusCode: 200, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	provider := NewHTTPProvider(client, "")
	profile, err := provider.GetProfile(context.Background(), "sample")
	if err != nil || bootstraps != 0 || queries != 0 {
		t.Fatalf("initial profile: %v, %d bootstraps, %d queries", err, bootstraps, queries)
	}
	for _, cursor := range []string{profile.NextCursor, "another-valid-cursor"} {
		page, err := provider.GetProfilePosts(context.Background(), profile, cursor)
		if err != nil || page.NextCursor != "" {
			t.Fatalf("terminal page = %+v, %v", page, err)
		}
	}
	if bootstraps != 1 || queries != 2 {
		t.Fatalf("got %d bootstraps and %d queries, want 1 and 2", bootstraps, queries)
	}
	if _, err := provider.GetProfilePosts(context.Background(), profile, "incomplete-result"); !errors.Is(err, ErrUpstream) {
		t.Fatalf("partial GraphQL result returned %v, want ErrUpstream", err)
	}
}

func TestProfileMergesPageQueries(t *testing.T) {
	const html = `<script type="application/json" data-sjs>{"require":[["Relay",[],{"__bbox":{"result":{"data":{"xig_user_by_username":{"username":"sample","full_name":"Sample Name","biography":"About","all_media_count":14,"follower_count":32,"following_count":7,"profile_pic_url":"https://a.cdninstagram.com/avatar.jpg","is_private":false}}}}}]]}</script>
	<script data-sjs type='application/json'>{"require":[{"__bbox":{"result":{"data":{"xig_user_by_username":{"username":"sample","polaris_ordered_timeline_connection":{"edges":[{"node":{"code":"AbCdEf12345","__typename":"XIGPolarisVideoMedia","display_uri":"https://a.cdninstagram.com/thumb.jpg"}}]}}}}}}]}</script>`
	p, err := NewHTTPProvider(fixtureClient(t, "/sample/", 200, html), "").GetProfile(context.Background(), "SAMPLE")
	if err != nil {
		t.Fatal(err)
	}
	if p.DisplayName != "Sample Name" || p.Bio != "About" || p.AvatarURL != "https://a.cdninstagram.com/avatar.jpg" {
		t.Fatalf("profile = %+v", p)
	}
	if p.PostCount == nil || *p.PostCount != 14 || p.FollowerCount == nil || *p.FollowerCount != 32 ||
		p.FollowingCount == nil || *p.FollowingCount != 7 || len(p.Posts) != 1 ||
		p.Posts[0].Shortcode != "AbCdEf12345" || p.Posts[0].ThumbnailURL != "https://a.cdninstagram.com/thumb.jpg" || !p.Posts[0].Video {
		t.Fatalf("profile counts or grid = %+v", p)
	}
}

func TestPostReadsCarousel(t *testing.T) {
	const html = `<script type="application/json">{"__bbox":{"result":{"data":{"xig_polaris_media":{"if_not_gated_logged_out":{"code":"AbCdEf12345","user":{"username":"sample"},"taken_at":1700000000,"caption":{"text":"Hello"},"like_count":9,"comment_count":0,"carousel_media":[{"image_versions2":{"candidates":[{"url":"https://example.test/photo.jpg"},{"url":"https://a.cdninstagram.com/photo.jpg"}]}},{"media_type":2,"image_versions2":{"candidates":[{"url":"https://a.cdninstagram.com/cover.jpg"}]},"video_versions":[{"url":"https://a.fbcdn.net/video.mp4"}]}]}}}}}}</script>`
	p, err := NewHTTPProvider(fixtureClient(t, "/p/AbCdEf12345/", 200, html), "").GetPost(context.Background(), "AbCdEf12345")
	if err != nil {
		t.Fatal(err)
	}
	if p.Author != "sample" || p.Caption != "Hello" || p.Timestamp.Unix() != 1700000000 ||
		p.LikeCount == nil || *p.LikeCount != 9 || p.CommentCount == nil || *p.CommentCount != 0 ||
		len(p.Media) != 2 || p.Media[0].URL != "https://a.cdninstagram.com/photo.jpg" ||
		!p.Media[1].Video || p.Media[1].URL != "https://a.fbcdn.net/video.mp4" ||
		p.Media[1].PosterURL != "https://a.cdninstagram.com/cover.jpg" {
		t.Fatalf("post = %+v", p)
	}
}

func TestProfileErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"not found", 404, "", ErrNotFound},
		{"rate limit", 429, "", ErrRateLimited},
		{"block", 403, "", ErrUpstream},
		{"unrecognized response", 200, "<html></html>", ErrUpstream},
		{"missing user", 200, `<script type="application/json">{"data":{"xig_user_by_username":null}}</script>`, ErrNotFound},
		{"query error", 200, `<script type="application/json">{"data":{"xig_user_by_username":null},"errors":[{"message":"execution error"}]}</script>`, ErrUpstream},
		{"private account", 200, `<script type="application/json">{"data":{"xig_user_by_username":{"username":"sample","is_private":true}}}</script>`, ErrPrivate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewHTTPProvider(fixtureClient(t, "/sample/", tc.status, tc.body), "").GetProfile(context.Background(), "sample")
			if !errors.Is(err, tc.want) {
				t.Fatalf("GetProfile error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestUpstreamFailureDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		target string
		err    error
		metric string
		want   error
	}{
		{name: "login redirect", status: 302, target: "/accounts/login/?next=%2Ffixture%2F", metric: "upstream_login_required", want: ErrLoginRequired},
		{name: "malformed redirect", status: 302, target: "/%ZZ", metric: "upstream_unexpected_response", want: ErrUnexpectedResponse},
		{name: "unrelated redirect", status: 302, target: "https://example.test/accounts/login/", metric: "upstream_unexpected_response", want: ErrUnexpectedResponse},
		{name: "timeout", err: context.DeadlineExceeded, metric: "upstream_timeout", want: ErrUpstreamTimeout},
		{name: "connection error", err: io.ErrUnexpectedEOF, metric: "upstream_network_error", want: ErrUpstreamNetwork},
		{name: "unexpected status", status: 503, metric: "upstream_unexpected_response", want: ErrUnexpectedResponse},
		{name: "unexpected content", status: 200, metric: "upstream_unexpected_response", want: ErrUnexpectedResponse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := NewHTTPProvider(&http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				if tc.err != nil {
					return nil, tc.err
				}
				header := make(http.Header)
				if tc.target != "" {
					header.Set("Location", tc.target)
				}
				return &http.Response{StatusCode: tc.status, Header: header, Body: io.NopCloser(strings.NewReader("<html>fixture</html>")), Request: r}, nil
			})}, "")
			_, err := provider.GetProfile(context.Background(), "fixture")
			if !errors.Is(err, tc.want) || !errors.Is(err, ErrUpstream) {
				t.Errorf("expected %v, got %v", tc.want, err)
			}
			encoded, err := json.Marshal(provider.Stats())
			if err != nil {
				t.Fatal(err)
			}
			var counts map[string]uint64
			if err := json.Unmarshal(encoded, &counts); err != nil {
				t.Fatal(err)
			}
			if counts[tc.metric] != 1 || counts["upstream_requests"] != 1 {
				t.Errorf("expected one %s and one upstream request, got %s", tc.metric, encoded)
			}
		})
	}
}

func TestProfileSurvivesUnavailableTimeline(t *testing.T) {
	for _, shape := range []string{"", `,"polaris_ordered_timeline_connection":"changed schema"`} {
		body := `<script type="application/json">{"data":{"xig_user_by_username":{"username":"sample","biography":"Still visible","media_count":2` +
			shape + `}}}</script>`
		profile, err := NewHTTPProvider(fixtureClient(t, "/sample/", 200, body), "").GetProfile(context.Background(), "sample")
		if err != nil || profile.Bio != "Still visible" || len(profile.Posts) != 0 || !profile.PostsUnavailable {
			t.Errorf("partial profile = %+v, error = %v", profile, err)
		}
	}
}

func TestProfileReadsDirectBioLinks(t *testing.T) {
	const body = `<script type="application/json">{"data":{"xig_user_by_username":{
		"username":"sample","biography":"About","bio_links":[
		{"title":"Project","url":"https://example.test/project","lynx_url":"https://l.instagram.com/?u=tracking"},
		{"url":"javascript:alert(1)"},{"url":"https://secret@example.test/"},
		{"title":3,"url":"https://example.test/changed"},
		{"url":"https://example.test/project"},{"url":"https://second.test/docs"}
		],"external_url":"https://legacy.test/"
	}}}</script>`
	profile, err := NewHTTPProvider(fixtureClient(t, "/sample/", 200, body), "").GetProfile(context.Background(), "sample")
	if err != nil || len(profile.BioLinks) != 3 {
		t.Fatalf("profile links: %+v, error %v", profile.BioLinks, err)
	}
	want := []ProfileLink{
		{URL: "https://example.test/project", Title: "Project"},
		{URL: "https://second.test/docs", Title: "second.test"},
		{URL: "https://legacy.test/", Title: "legacy.test"},
	}
	for i, link := range profile.BioLinks {
		if link != want[i] {
			t.Errorf("link %d = %+v, want %+v", i, link, want[i])
		}
	}
}

func TestProfileReadsPublicHighlights(t *testing.T) {
	const html = `<script type="application/json">{"data":{"xig_user_by_username":{
		"username":"sample","lox_highlights_connection":{"edges":[
			{"node":{"id":"100123","title":"Launch","owner_username":"sample","cover_media_cropped_thumbnail_url":"https://a.cdninstagram.com/cover.jpg"}},
			{"node":{"id":"100456","title":"Other account","owner_username":"other"}},
			{"node":{"id":"../invalid","title":"Invalid","owner_username":"sample"}}
		]}
	}}}</script>`
	profile, err := NewHTTPProvider(fixtureClient(t, "/sample/", 200, html), "").GetProfile(context.Background(), "sample")
	if err != nil || len(profile.Highlights) != 1 || profile.Highlights[0].ID != "100123" ||
		profile.Highlights[0].Title != "Launch" || profile.Highlights[0].CoverURL == "" {
		t.Fatalf("highlights = %+v, error %v", profile.Highlights, err)
	}
}

func TestHighlightReadsExactPublicReel(t *testing.T) {
	const html = `<script type="application/json">{"data":{"xdt_api__v1__feed__reels_media__connection":{"edges":[
		{"node":{"id":"highlight:999","user":{"username":"other"},"items":[{"image_versions2":{"candidates":[{"url":"https://a.fbcdn.net/wrong.jpg"}]}}]}},
		{"node":{"id":"highlight:100123","title":"Launch","user":{"username":"sample"},
			"items":[
				{"image_versions2":{"candidates":[{"url":"https://a.fbcdn.net/photo.jpg"}]}},
				{"media_type":2,"video_versions":[{"url":"https://a.fbcdn.net/clip.mp4"}]}
			]}}
	]}}}</script>`
	p := NewHTTPProvider(fixtureClient(t, "/stories/highlights/100123/", 200, html), "")
	highlight, err := p.GetHighlight(context.Background(), "100123")
	if err != nil || highlight.Title != "Launch" || highlight.Owner != "sample" || len(highlight.Media) != 2 ||
		highlight.Media[0].URL != "https://a.fbcdn.net/photo.jpg" || !highlight.Media[1].Video {
		t.Fatalf("highlight = %+v, error %v", highlight, err)
	}
}

func TestStoryLoadsOnlyActiveMediaFromRequestedProfile(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	media := func(age time.Duration, name string) map[string]any {
		return map[string]any{"taken_at": now.Add(-age).Unix(), "display_url": "https://a.fbcdn.net/" + name}
	}
	nodes := []map[string]any{
		{"node": map[string]any{"id": "highlight:100", "user": map[string]string{"username": "sample"}, "items": []any{media(time.Hour, "highlight.jpg")}}},
		{"node": map[string]any{"id": "200", "user": map[string]string{"username": "other"}, "items": []any{media(time.Hour, "other.jpg")}}},
		{"node": map[string]any{"id": "300", "user": map[string]string{"username": "sample"},
			"items": []any{media(25*time.Hour, "expired.jpg"), media(time.Hour, "active.jpg")}}},
	}
	data, err := json.Marshal(map[string]any{"data": map[string]any{storyConnectionField: map[string]any{"edges": nodes}}})
	if err != nil {
		t.Fatal(err)
	}
	contents := `<script type="application/json">` + string(data) + `</script>`
	p := NewHTTPProvider(fixtureClient(t, "/stories/sample/", 200, contents), "")
	reel, err := p.GetStory(context.Background(), "SAMPLE")
	if err != nil || reel.Owner != "sample" || len(reel.Media) != 1 || reel.Media[0].URL != "https://a.fbcdn.net/active.jpg" ||
		!reel.ExpiresAt.Equal(now.Add(23*time.Hour)) {
		t.Fatalf("story = %+v, error %v", reel, err)
	}
}

func TestStoryReportsUnavailableFromLoggedOutPageWithNoMedia(t *testing.T) {
	p := NewHTTPProvider(fixtureClient(t, "/stories/sample/", 200, "<html>Instagram</html>"), "")
	if _, err := p.GetStory(context.Background(), "sample"); !errors.Is(err, ErrStoryUnavailable) {
		t.Fatalf("story error = %v, want %v", err, ErrStoryUnavailable)
	}
}

func TestReelsUsesTheRequestedProfilesSeparateGrid(t *testing.T) {
	const body = `
	<script type="application/json">{"data":{"xig_user_by_username":{"id":"profile-one","username":"sample","has_any_clips":true}}}</script>
	<script type="application/json">{"data":{"xig_user_by_username":{"id":"profile-two","polaris_clips_connection":{"edges":[{"node":{"code":"WrongReel"}}]}}}}</script>
	<script type="application/json">{"data":{"xig_user_by_username":{"id":"profile-one",
		"polaris_clips_connection":{"edges":[{"node":{"code":"RightReel","display_uri":"https://a.cdninstagram.com/reel.jpg"}}]}}}}</script>`
	provider := NewHTTPProvider(fixtureClient(t, "/sample/reels/", 200, body), "")
	items, err := provider.GetProfileSection(context.Background(), "sample", ProfileReels)
	if err != nil || len(items) != 1 || items[0].Shortcode != "RightReel" || !items[0].Video ||
		items[0].ThumbnailURL != "https://a.cdninstagram.com/reel.jpg" {
		t.Fatalf("reels = %+v, error %v", items, err)
	}
}

func TestTaggedSectionPreservesSignInRedirect(t *testing.T) {
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/sample/tagged/" {
			t.Fatalf("unexpected path %q", r.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusFound, Header: http.Header{
			"Location": {"/accounts/login/?next=%2Fsample%2Ftagged%2F"},
		}, Body: http.NoBody}, nil
	})}
	provider := NewHTTPProvider(client, "")
	if items, err := provider.GetProfileSection(context.Background(), "sample", ProfileTagged); len(items) != 0 || !errors.Is(err, ErrLoginRequired) {
		t.Fatalf("tagged items = %+v, error %v", items, err)
	}
}
