// Package web renders the Gramless interface with same-origin assets.
package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"gramless/internal/cache"
	"gramless/internal/instagram"
	"gramless/internal/proxy"
)

//go:embed templates/page.html
var pageHTML string

//go:embed static/style.css
var styleCSS []byte

//go:embed static/gramless.svg
var iconSVG []byte

//go:embed static/fonts/*.woff2
var fontFiles embed.FS

var (
	styleURL = fmt.Sprintf("/static/style.css?v=%x", sha256.Sum256(styleCSS))
	iconURL  = fmt.Sprintf("/static/gramless.svg?v=%x", sha256.Sum256(iconSVG))
)

const missingTTL = 30 * time.Second

type site struct {
	media                 *proxy.Handler
	mediaRevalidations    atomic.Uint64
	mediaUnavailable      func(string, time.Time) bool
	accountVerdicts       *cache.Cache[error]
	incoming              atomic.Uint64
	metadataIncoming      atomic.Uint64
	startedAt             time.Time
	page                  *template.Template
	provider              instagram.Provider
	profiles              profileCache
	older                 *cache.Cache[instagram.PostPage]
	pageParents           *cache.Cache[string]
	posts                 *cache.Cache[postView]
	highlights            *cache.Cache[reelView]
	cursorKey             [32]byte
	cachePolicy           CachePolicy
	stalePolicy           cache.StalePolicy
	requests              atomic.Uint64
	limited               atomic.Uint64
	clientLimitRejections atomic.Uint64
	clients               clientLimiter
}

type pageData struct {
	Status                *instanceStatus
	About                 bool
	Title, Message, Query string
	NextPageURL           string
	PreviousPageURL       string
	ProfileAfter          string
	BackURL               string
	ErrorTitle            string
	Home, OlderPage       bool
	Profile               *instagram.Profile
	Highlights            highlightsPage
	Post                  *instagram.Post
	Reel                  *reelView
	Gallery               galleryView
}

type highlightsPage struct {
	Items                []instagram.HighlightPreview
	Number               int
	PreviousURL, NextURL string
}

type galleryView struct {
	ReloadURL            string
	SlideReloadURLs      []string
	Media                []mediaView
	Count                int
	Paged                bool
	PreviousURL, NextURL string
}

type mediaView struct {
	Src, Poster, Alt, DownloadName string
	Video                          bool
	Slide, Prev, Next              int
	ExpiresAt                      time.Time
}

type postView struct {
	loadedAt time.Time
	post     instagram.Post
	media    []mediaView
}

type reelView struct {
	loadedAt     time.Time
	Title, Owner string
	Media        []mediaView
}

type CachePolicy struct {
	BuildRevision  string
	MetricsToken   string
	ClientLimits   ClientLimits
	ProfileTTL     time.Duration
	LatestTTL      time.Duration
	GridTTL        time.Duration
	PostTTL        time.Duration
	StaleTTL       time.Duration
	TrustedProxies []netip.Prefix
}

func New(provider instagram.Provider, media *proxy.Handler, policy CachePolicy) http.Handler {
	return newWebHandler(provider, media, policy, media.MediaUnavailableSince)
}

func newWebHandler(provider instagram.Provider, media *proxy.Handler, policy CachePolicy, mediaUnavailable func(string, time.Time) bool) http.Handler {
	if policy.LatestTTL == 0 {
		policy.LatestTTL = policy.ProfileTTL
	}
	s := &site{
		media:            media,
		mediaUnavailable: mediaUnavailable,
		accountVerdicts:  cache.New[error](time.Minute, 4096),
		startedAt:        time.Now(),
		page: template.Must(template.New("page").Funcs(template.FuncMap{
			"styleURL":      func() string { return styleURL },
			"iconURL":       func() string { return iconURL },
			"viewerLink":    profileViewerLink,
			"mediaURL":      media.ReferenceUntil,
			"previewURL":    func(raw string) string { return media.Reference(raw, true) },
			"downloadURL":   media.DownloadReference,
			"count":         formatCount,
			"bioLinksLabel": bioLinksLabel,
			"formatTime":    formatTime,
			"username":      instagram.ValidUsername,
		}).Parse(pageHTML)),
		provider: provider,
		profiles: profileCache{
			info:    cache.New[instagram.Profile](policy.ProfileTTL, 512),
			latest:  cache.New[latestGrid](policy.LatestTTL, 512),
			refresh: cache.New[instagram.Profile](0, 0),
		},
		older:       cache.New[instagram.PostPage](policy.GridTTL, 512),
		pageParents: cache.New[string](time.Hour, 2048),
		posts:       cache.New[postView](policy.PostTTL, 512),
		highlights:  cache.New[reelView](policy.PostTTL, 128),
		cursorKey:   newCursorKey(),
		cachePolicy: policy,
		clients:     clientLimiter{clients: make(map[netip.Addr]*clientState), trusted: policy.TrustedProxies, limits: policy.ClientLimits},
		stalePolicy: cache.StalePolicy{
			Window: policy.StaleTTL, RetryDelay: 5 * time.Second, Allow: isTransientMetadataError,
		},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", s.home)
	mux.HandleFunc("GET /-/about", func(w http.ResponseWriter, _ *http.Request) {
		s.render(w, http.StatusOK, pageData{Title: "about and privacy", About: true})
	})
	mux.HandleFunc("GET /-/status", s.status)
	mux.HandleFunc("GET /-/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /{username}", s.limitClient(s.profile))
	mux.HandleFunc("GET /p/{shortcode}", s.limitClient(s.post))
	mux.HandleFunc("GET /stories/highlights/{id}", s.limitClient(s.highlight))
	mux.Handle("GET /proxy", media)
	metricsAuth := newMetricsAuth(policy.MetricsToken)
	mux.HandleFunc("GET /-/metrics", func(w http.ResponseWriter, r *http.Request) {
		if !metricsAuth.allows(r) {
			http.NotFound(w, r)
			return
		}
		s.serveMetrics(w, media)
	})
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /static/style.css", serveStyle)
	mux.HandleFunc("GET /static/gramless.svg", serveIcon)
	mux.HandleFunc("GET /static/fonts/{font}", serveFont)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.incoming.Add(1)
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'none'; style-src 'self'; font-src 'self'; img-src 'self'; media-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Robots-Tag", "noindex, nofollow")
		w.Header().Set("Cache-Control", "private, no-store")
		mux.ServeHTTP(w, r)
	})
}

func (s *site) home(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		s.writeError(w, instagram.ErrNotFound)
		return
	}
	if query := r.URL.Query().Get("q"); strings.TrimSpace(query) != "" {
		if location := searchPath(query); location != "" {
			http.Redirect(w, r, location, http.StatusSeeOther)
			return
		}
		s.render(w, http.StatusBadRequest, pageData{
			Home: true, Query: query, Message: "enter an instagram username, a post path like p/SHORTCODE, or a link to a profile, post, reel, or highlight.",
		})
		return
	}
	s.render(w, http.StatusOK, pageData{Home: true})
}

func (s *site) profile(w http.ResponseWriter, r *http.Request) {
	username := strings.ToLower(r.PathValue("username"))
	if !instagram.ValidUsername(username) {
		s.writeError(w, instagram.ErrNotFound)
		return
	}
	var after string
	query := r.URL.Query()
	token := query.Get("after")
	if token != "" {
		after = s.readCursor(username, token)
		if after == "" {
			s.render(w, http.StatusBadRequest, pageData{Title: "this page link is invalid or expired", Message: "reopen the profile and use the arrows below the posts."})
			return
		}
		if r.Method == http.MethodHead {
			w.Header().Set("Allow", "GET")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
	}
	profile, err := s.cachedProfile(r.Context(), username, after == "")
	if err != nil {
		s.writeError(w, err)
		return
	}
	pager, canPage := s.provider.(instagram.ProfilePostsProvider)
	highlights := paginateHighlights(profile.Highlights, username, token, parseHighlightsPage(query.Get("highlights")))
	data := pageData{Title: "@" + profile.Username, Profile: &profile, ProfileAfter: token, Highlights: highlights}
	status := http.StatusOK
	next := profile.NextCursor
	if after != "" {
		data.OlderPage = true
		parent, _ := s.pageParents.Get(token)
		data.PreviousPageURL = profilePageURL(username, parent, highlights.Number, "posts")
		next = ""
		if !canPage {
			status, data.ErrorTitle, data.Message = s.errorDetails(w, instagram.ErrNotFound)
		} else {
			key := username + ":" + after
			batch, err := getMetadata(r.Context(), s.older, key, s.cachePolicy.GridTTL, s.stalePolicy, cache.LoadChecks[instagram.PostPage]{}, func(ctx context.Context) (instagram.PostPage, error) {
				return pager.GetProfilePosts(ctx, profile, after)
			})
			if err != nil {
				status, data.ErrorTitle, data.Message = s.errorDetails(w, err)
			} else {
				profile.Posts, next = batch.Posts, batch.NextCursor
			}
		}
	}
	if canPage && next != after && instagram.ValidCursor(next) {
		nextToken := s.signCursor(username, next) + "." + next
		s.pageParents.Set(nextToken, token)
		data.NextPageURL = profilePageURL(username, nextToken, highlights.Number, "posts")
	}
	s.render(w, status, data)
}

func (s *site) post(w http.ResponseWriter, r *http.Request) {
	shortcode := r.PathValue("shortcode")
	if !instagram.ValidShortcode(shortcode) {
		s.writeError(w, instagram.ErrNotFound)
		return
	}
	checks := cache.LoadChecks[postView]{
		Validate: func(view postView) error { return s.accountVerdict(view.post.Author) },
		Discard:  func(view postView) bool { return s.hasUnavailableMedia(view.media, view.loadedAt) },
		OnReload: func() { s.mediaRevalidations.Add(1) },
	}
	view, err := getMetadata(r.Context(), s.posts, shortcode, s.cachePolicy.PostTTL, s.stalePolicy, checks, func(ctx context.Context) (postView, error) {
		view, err := s.loadPost(ctx, shortcode)
		if unavailableContent(err) {
			s.profiles.latest.Invalidate(func(_ string, grid latestGrid) bool {
				return hasPost(grid.posts, shortcode)
			}, err)
			s.older.Invalidate(func(_ string, grid instagram.PostPage) bool {
				return hasPost(grid.Posts, shortcode)
			}, err)
		}
		return view, err
	})
	if err == nil {
		err = s.accountVerdict(view.post.Author)
	}
	if err != nil {
		s.writeErrorWithBack(w, err, s.viewerBackURL(r, "", "post-"+shortcode))
		return
	}
	s.render(w, http.StatusOK, pageData{
		Title: "post " + shortcode, Post: &view.post, Gallery: s.galleryFor(r, view.media),
		BackURL: s.viewerBackURL(r, view.post.Author, "post-"+shortcode),
	})
}

func (s *site) loadPost(ctx context.Context, shortcode string) (postView, error) {
	post, err := s.provider.GetPost(ctx, shortcode)
	if err != nil {
		return postView{}, err
	}
	media := s.buildMediaViews(post.Media, "gramless-"+shortcode)
	if len(media) == 0 {
		return postView{}, instagram.ErrUpstream
	}
	return postView{post: post, media: media, loadedAt: time.Now()}, nil
}

func (s *site) buildMediaViews(items []instagram.Media, filename string) []mediaView {
	var media []mediaView
	for _, item := range items {
		if s.media.AcceptTarget(item.URL) {
			media = append(media, mediaView{Src: item.URL, Poster: item.PosterURL, Alt: item.Alt, Video: item.Video})
		}
	}
	for i := range media {
		media[i].DownloadName = filename
		if len(media) > 1 {
			if filename != "" {
				media[i].DownloadName = fmt.Sprintf("%s-%02d", filename, i+1)
			}
			media[i].Slide = i + 1
			media[i].Prev = i
			if i+1 < len(media) {
				media[i].Next = i + 2
			}
		}
	}
	return media
}

func (s *site) highlight(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	provider, ok := s.provider.(instagram.HighlightsProvider)
	if !ok || !instagram.ValidHighlightID(id) {
		s.writeError(w, instagram.ErrNotFound)
		return
	}
	checks := cache.LoadChecks[reelView]{
		Validate: func(view reelView) error { return s.accountVerdict(view.Owner) },
		Discard:  func(view reelView) bool { return s.hasUnavailableMedia(view.Media, view.loadedAt) },
		OnReload: func() { s.mediaRevalidations.Add(1) },
	}
	view, err := getMetadata(r.Context(), s.highlights, id, s.cachePolicy.PostTTL, s.stalePolicy, checks, func(ctx context.Context) (reelView, error) {
		reel, err := provider.GetHighlight(ctx, id)
		if unavailableContent(err) {
			s.profiles.info.Invalidate(func(_ string, profile instagram.Profile) bool {
				for _, item := range profile.Highlights {
					if item.ID == id {
						return true
					}
				}
				return false
			}, err)
		}
		if err != nil {
			return reelView{}, err
		}
		return s.newHighlightView(reel, id)
	})
	if err == nil {
		err = s.accountVerdict(view.Owner)
	}
	if err != nil {
		s.writeErrorWithBack(w, err, s.viewerBackURL(r, "", "highlight-"+id))
		return
	}
	s.render(w, http.StatusOK, pageData{
		Title: view.Title, Reel: &view, Gallery: s.galleryFor(r, view.Media),
		BackURL: s.viewerBackURL(r, view.Owner, "highlight-"+id),
	})
}

func (s *site) newHighlightView(reel instagram.StoryReel, id string) (reelView, error) {
	media := s.buildMediaViews(reel.Media, "gramless-highlight-"+id)
	if len(media) == 0 {
		return reelView{}, instagram.ErrUpstream
	}
	for i := range media {
		media[i].ExpiresAt = reel.ExpiresAt
	}
	title := strings.TrimSpace(reel.Title)
	if title == "" {
		title = "highlight"
	}
	return reelView{Title: title, Owner: reel.Owner, Media: media, loadedAt: time.Now()}, nil
}

func (s *site) hasUnavailableMedia(media []mediaView, loadedAt time.Time) bool {
	for _, item := range media {
		if s.mediaUnavailable(item.Src, loadedAt) || s.mediaUnavailable(item.Poster, loadedAt) {
			return true
		}
	}
	return false
}

func isTransientMetadataError(err error) bool {
	if errors.Is(err, instagram.ErrLoginRequired) || errors.Is(err, instagram.ErrPrivate) || errors.Is(err, instagram.ErrNotFound) {
		return false
	}
	return errors.Is(err, instagram.ErrUpstream) || errors.Is(err, instagram.ErrRateLimited) ||
		errors.Is(err, instagram.ErrBusy) || errors.Is(err, context.DeadlineExceeded)
}

func getMetadata[T any](ctx context.Context, store *cache.Cache[T], key string, ttl time.Duration, stale cache.StalePolicy, checks cache.LoadChecks[T], load func(context.Context) (T, error)) (T, error) {
	return store.GetOrLoadChecked(ctx, key, stale, func(ctx context.Context) (T, time.Duration, error) {
		value, err := load(ctx)
		switch {
		case err == nil:
			return value, ttl, nil
		case errors.Is(err, instagram.ErrNotFound):
			return value, missingTTL, err
		default:
			return value, 0, err
		}
	}, checks)
}

func (s *site) writeError(w http.ResponseWriter, err error) {
	s.writeErrorWithBack(w, err, "")
}

func (s *site) writeErrorWithBack(w http.ResponseWriter, err error, back string) {
	status, title, message := s.errorDetails(w, err)
	s.render(w, status, pageData{Title: title, Message: message, BackURL: back})
}

func (s *site) errorDetails(w http.ResponseWriter, err error) (status int, title, message string) {
	switch {
	case errors.Is(err, instagram.ErrNotFound):
		return http.StatusNotFound, "page not found", "check the link. the profile, post, or highlight may have been removed."
	case errors.Is(err, instagram.ErrHighlightUnavailable):
		return http.StatusForbidden, "highlight unavailable", "this highlight isn’t available without signing in to instagram."
	case errors.Is(err, instagram.ErrPrivate):
		return http.StatusForbidden, "private or restricted content", "instagram does not make this content available to visitors who are signed out."
	case errors.Is(err, instagram.ErrRateLimited):
		s.limited.Add(1)
		var limited *instagram.RateLimitError
		if errors.As(err, &limited) {
			retryAt := limited.RetryAt.UTC()
			if retryAt.Nanosecond() != 0 {
				retryAt = retryAt.Truncate(time.Second).Add(time.Second)
			}
			w.Header().Set("Retry-After", retryAt.Format(http.TimeFormat))
		}
		return http.StatusTooManyRequests, "instagram lookups are paused on this instance", "this gramless instance has temporarily reached a limit on requests to instagram. try this page again later."
	case errors.Is(err, instagram.ErrLoginRequired):
		return http.StatusBadGateway, "instagram requested sign-in", "instagram requested sign-in from this gramless instance. this content is temporarily unavailable here."
	case errors.Is(err, instagram.ErrUpstreamTimeout):
		return http.StatusGatewayTimeout, "instagram timed out", "instagram took too long to respond. try again later."
	case errors.Is(err, instagram.ErrUpstreamNetwork):
		return http.StatusBadGateway, "instagram connection failed", "this gramless instance could not connect to instagram. try again later."
	case errors.Is(err, instagram.ErrUnexpectedResponse):
		return http.StatusBadGateway, "unexpected instagram response", "gramless could not read instagram's response. try again later."
	case errors.Is(err, instagram.ErrBusy):
		w.Header().Set("Retry-After", "2")
		return http.StatusServiceUnavailable, "gramless is busy", "this gramless instance is handling too many instagram lookups at once. try again shortly."
	default:
		return http.StatusBadGateway, "instagram unavailable", "gramless could not load this content from instagram. try again later."
	}
}

func (s *site) render(w http.ResponseWriter, status int, data pageData) {
	var output bytes.Buffer
	if err := s.page.Execute(&output, data); err != nil {
		http.Error(w, "unable to render this page.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = output.WriteTo(w)
}

func serveStyle(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	http.ServeContent(w, r, "style.css", time.Time{}, bytes.NewReader(styleCSS))
}

func serveIcon(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	http.ServeContent(w, r, "gramless.svg", time.Time{}, bytes.NewReader(iconSVG))
}

func serveFont(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("font")
	if strings.Contains(name, "/") {
		http.NotFound(w, r)
		return
	}
	font, err := fontFiles.ReadFile("static/fonts/" + name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "font/woff2")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(font))
}

func bioLinksLabel(links []instagram.ProfileLink) string {
	if len(links) == 0 {
		return ""
	}
	label := links[0].Title
	if target, err := url.Parse(links[0].URL); err == nil && target.Hostname() != "" {
		label = target.Hostname()
	}
	if len(links) > 1 {
		return fmt.Sprintf("%s and %d more", label, len(links)-1)
	}
	return label
}

func formatCount(value *int) string {
	if value == nil {
		return "—"
	}
	s := strconv.Itoa(*value)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

func formatTime(value time.Time) string {
	return strings.ToLower(value.UTC().Format("Jan 2, 2006 · 15:04 UTC"))
}
