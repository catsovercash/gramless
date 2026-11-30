package instagram

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

const (
	profilePostsQuery = "PolarisLoggedOutDesktopWWWProfilePostsTabContentQuery_connection"
	profilePostsDocID = "28904005159232689"
)

var lsdToken = regexp.MustCompile(`"LSD"\s*,\s*\[\s*\]\s*,\s*\{[^{}]*"token"\s*:\s*"([A-Za-z0-9_-]{1,512})"`)

type profilePagination struct {
	relayID string
	tokens  anonymousTokens
}

type anonymousTokens struct {
	lsd  string
	csrf string
}

func readAnonymousTokens(body []byte, headers http.Header) anonymousTokens {
	var tokens anonymousTokens
	if match := lsdToken.FindSubmatch(body); match != nil {
		tokens.lsd = string(match[1])
	}
	for _, cookie := range (&http.Response{Header: headers}).Cookies() {
		if cookie.Name == "csrftoken" {
			tokens.csrf = cookie.Value
			break
		}
	}
	return tokens
}

func (h *HTTPProvider) paginationTokens(ctx context.Context, tokens anonymousTokens) (anonymousTokens, error) {
	if tokens.lsd != "" && tokens.csrf != "" {
		return tokens, nil
	}
	return h.bootstrap.GetOrLoad(ctx, "public", func(ctx context.Context) (anonymousTokens, error) {
		body, headers, err := h.fetchPage(ctx, "/")
		if err != nil {
			return anonymousTokens{}, err
		}
		tokens := readAnonymousTokens(body, headers)
		if tokens.lsd == "" {
			return anonymousTokens{}, h.upstreamFailure(ctx, ErrUnexpectedResponse)
		}
		return tokens, nil
	})
}

// GetProfilePosts fetches a single batch from the logged-out profile timeline.
func (h *HTTPProvider) GetProfilePosts(ctx context.Context, profile Profile, after string) (PostPage, error) {
	if !ValidUsername(profile.Username) || !ValidCursor(after) || profile.pagination.relayID == "" {
		return PostPage{}, ErrNotFound
	}
	tokens, err := h.paginationTokens(ctx, profile.pagination.tokens)
	if err != nil {
		return PostPage{}, err
	}
	variables, err := json.Marshal(map[string]any{
		"id": profile.pagination.relayID, "after": after, "before": nil, "first": 12, "last": nil,
		"__relay_internal__pv__PolarisSEOIsCrawlerrelayprovider": false,
	})
	if err != nil {
		return PostPage{}, ErrUpstream
	}
	form := url.Values{
		"av":                       {"0"},
		"doc_id":                   {profilePostsDocID},
		"fb_api_caller_class":      {"RelayModern"},
		"fb_api_req_friendly_name": {profilePostsQuery},
		"lsd":                      {tokens.lsd},
		"server_timestamps":        {"true"},
		"variables":                {string(variables)},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+"/api/graphql", strings.NewReader(form.Encode()))
	if err != nil {
		return PostPage{}, ErrUpstream
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", origin)
	req.Header.Set("Referer", origin+"/"+profile.Username+"/")
	req.Header.Set("Sec-Fetch-Dest", "empty")
	req.Header.Set("Sec-Fetch-Mode", "cors")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("X-IG-App-ID", "936619743392459")
	req.Header.Set("X-FB-Friendly-Name", profilePostsQuery)
	req.Header.Set("X-FB-LSD", tokens.lsd)
	if tokens.csrf != "" {
		req.Header.Set("X-CSRFToken", tokens.csrf)
		req.AddCookie(&http.Cookie{Name: "csrftoken", Value: tokens.csrf})
	}
	body, _, err := h.fetch(req)
	if err != nil {
		return PostPage{}, err
	}
	var response struct {
		Errors []json.RawMessage
		Data   struct {
			Node struct {
				Timeline *timelineData `json:"polaris_ordered_timeline_connection"`
			}
		}
	}
	body = graphqlJSON(body)
	if json.Unmarshal(body, &response) != nil || len(response.Errors) > 0 || response.Data.Node.Timeline == nil {
		return PostPage{}, h.upstreamFailure(ctx, ErrUnexpectedResponse)
	}
	return response.Data.Node.Timeline.page(), nil
}

func graphqlJSON(body []byte) []byte {
	return bytes.TrimPrefix(bytes.TrimSpace(body), []byte("for (;;);"))
}

type graphqlError struct {
	Code             json.RawMessage
	Message          string
	ErrorSummary     string `json:"errorSummary"`
	ErrorDescription string `json:"errorDescription"`
}

func graphQLRestriction(body []byte) error {
	var response struct {
		graphqlError
		Error        json.RawMessage
		RequireLogin bool `json:"require_login"`
		Errors       []struct {
			graphqlError
			Extensions graphqlError
		}
	}
	if json.Unmarshal(graphqlJSON(body), &response) != nil {
		return nil
	}
	if response.RequireLogin {
		return ErrLoginRequired
	}
	if len(response.Code) == 0 {
		response.Code = response.Error
	}
	reason := response.graphqlError.restriction()
	for _, item := range response.Errors {
		for _, candidate := range []error{item.restriction(), item.Extensions.restriction()} {
			if candidate == ErrLoginRequired || reason == nil {
				reason = candidate
			}
		}
	}
	return reason
}

func (e graphqlError) restriction() error {
	for _, value := range []string{strings.Trim(string(e.Code), `"`), e.Message, e.ErrorSummary, e.ErrorDescription} {
		switch strings.ToLower(strings.Trim(strings.TrimSpace(value), ".!")) {
		case "login_required", "login required", "please log in to continue":
			return ErrLoginRequired
		case "4", "17", "32", "613", "429", "1675004", "rate_limited", "rate_limit_exceeded", "throttled",
			"rate limit exceeded", "too many requests", "please wait a few minutes before you try again":
			return ErrRateLimited
		}
	}
	return nil
}
