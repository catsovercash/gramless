# setup notes

the docker compose service publishes port 8080 on the host’s loopback interface. set `GRAMLESS_PORT` to change the host port. for a public instance, point an https reverse proxy on the host at that port.

## configuration

for docker compose, copy `.env.example` to `.env` next to `compose.yaml` and edit the values there. apply changes with `docker compose up -d`. shell environment variables take precedence over `.env`. for a standalone binary, export the variables in the shell or set them in the service manager.

| variable | default | purpose |
| --- | --- | --- |
| `PORT` | `8080` | http port when running the go server directly |
| `CACHE_PROFILE_TTL` | `15m` | fresh lifetime for profile metadata |
| `CACHE_LATEST_TTL` | `5m` | fresh lifetime for the latest posts grid |
| `CACHE_GRID_TTL` | `30m` | fresh lifetime for older grid pages |
| `CACHE_POST_TTL` | `30m` | fresh lifetime for individual posts |
| `CACHE_STALE_TTL` | `5m` | maximum time to serve a previously successful lookup after its fresh lifetime when a refresh fails temporarily. set to `0s` to disable. |
| `CACHE_TTL` | unset | legacy fallback for any unset profile, latest grid, older grid, or post ttl |
| `INSTAGRAM_REQUEST_BUDGET` | `300` | maximum outbound metadata requests per rolling window, including redirects |
| `INSTAGRAM_BUDGET_WINDOW` | `15m` | duration of the rolling metadata request window |
| `INSTAGRAM_REQUEST_INTERVAL` | `1s` | minimum spacing between metadata lookups |
| `INSTAGRAM_QUEUE_CAPACITY` | `8` | total active and queued metadata lookups, from 1 to 4096 |
| `INSTAGRAM_COOLDOWN_BASE` | `1m` | initial cooldown without a usable upstream Retry-After |
| `INSTAGRAM_COOLDOWN_MAX` | `15m` | ceiling for exponential fallback, at least the initial cooldown |
| `USER_AGENT` | desktop browser user agent | optional override for instagram metadata requests |
| `MEDIA_MAX_STREAMS` | `16` | concurrent upstream media requests per instance |
| `MEDIA_MAX_TRANSFER_BYTES` | `67108864` (64 mib) | maximum body bytes per upstream media response |
| `HTTP_PROXY` | direct | optional http(s) proxy for instagram metadata. set `GRAMLESS_HTTP_PROXY` in Compose. media uses direct connections with public ip validation. |

instagram sees the instance’s outbound ip. if you host gramless on your home connection, that is usually your home public ip. public instance operators can see incoming requests. sponsored posts published by an account can still appear in its public grid.

the cache lifetimes are starting values for gramless. instagram controls the availability of its pages and media links. profile information and the latest grid have separate freshness windows. a successful profile fetch can refresh both because instagram returns them together.

## concurrent visitors

each client ip can make `CLIENT_REQUESTS_PER_MINUTE` profile, post, and highlight requests per minute (default 30), with at most `CLIENT_MAX_CONCURRENT_REQUESTS` in flight (default 2). configure `TRUSTED_PROXY_CIDRS` as a comma-separated list of the actual reverse-proxy addresses or CIDRs if the service is behind a proxy. direct connections ignore forwarded IP headers unless their peer is trusted. with docker, use the proxy peer address as seen by gramless, which may be the docker bridge gateway. on a directly public nginx edge, use `proxy_set_header X-Forwarded-For $remote_addr;` to replace any address sent by the visitor. if another proxy fronts nginx, scope nginx real-IP handling to the actual upstream proxy before using `$remote_addr`. leave the app port private and trust only the immediate proxy addresses you control. a direct installation can leave `TRUSTED_PROXY_CIDRS` blank.

visitors opening the same uncached profile, post, or older batch share one fetch. the http provider runs one metadata fetch at a time per instance and spaces starts by at least the configured interval (one second by default). by default it keeps up to eight fetches in progress or waiting and returns 503 when that queue is full.

on an instagram 429 or a recognized graphql rate-limit response, new metadata fetches pause for the upstream `Retry-After` duration or an exponential cooldown starting at one minute and capped at 15 minutes when there is no usable header. gramless can still serve pages whose cache entries are fresh. older batches also need their profile in the cache.

two consecutive login-required responses also pause new metadata lookups for the configured base cooldown. further login-required responses extend protection at the next lookup after a pause. the triggering lookup still reports the sign-in requirement.

a CDN 429 with a usable `Retry-After` pauses new media fetches immediately. without a usable header, two consecutive CDN 429 responses trigger a one-minute fallback. cached previews remain available.

locally calculated cooldowns can add up to ten percent jitter, at most two seconds. metadata cooldowns stay within the configured maximum. valid positive upstream retry durations are preserved.

avatars and grid thumbnails can share a cdn fetch and stay in memory for up to two minutes, subject to the upstream freshness headers. the cache holds up to 128 images of 256 kib each with a known content length. grid tiles use smaller source variants when supplied. video, range requests, and full-size post media stream through the proxy.

the media proxy accepts encrypted references issued when gramless renders provider media. links expire after 20 minutes or when the instance restarts. reload the page to get fresh links. reverse proxy request logs should omit query strings.

all upstream media fetches share the concurrency cap, including preview misses and fallback streams. cached previews can still be served when the cap is reached. the proxy returns 503 with `Retry-After` when all slots are in use. for video seeking, the proxy bounds single byte ranges to the transfer limit and preserves the upstream 206 and `Content-Range`. a full response over the limit is rejected when its size is known and aborted at the limit otherwise. public instance operators can also rate-limit `/proxy` at the https reverse proxy.

confirmed missing profiles and posts are cached for 30 seconds. when a refresh fails temporarily, gramless can serve an earlier successful result within the stale window and wait up to five seconds before retrying. a confirmed missing or private response, or a sign-in redirect, invalidates the stale result. caches live in memory and reset when the instance restarts.

### public media limits with nginx

include [media-zones.conf](nginx/media-zones.conf) in the nginx `http` context and [media-location.conf](nginx/media-location.conf) in the gramless HTTPS server block. edit the upstream port if you changed `GRAMLESS_PORT`. the policy allows five requests per second with a burst of 30 and up to six concurrent media requests per client IP. the media location disables access logging and discards location-level error logs because nginx can include signed media references in both. keep query strings out of any other proxy, CDN, or log collector in front of gramless.

keep gramless bound to loopback so public requests pass through the limits. if another trusted proxy fronts nginx, configure nginx to recover the client address only from that proxy.

## diagnostics

`GET /-/healthz` and `HEAD /-/healthz` return HTTP 204 when gramless can serve requests. the endpoint is public and makes no Instagram, CDN, or cache lookups. when upgrading from the old probe, migrate existing GET and HEAD monitors from `/healthz` to `/-/healthz` at deployment. `/healthz` now opens the Instagram profile with that username.

set `METRICS_TOKEN` to a secret to require an `Authorization: Bearer <token>` header on `/-/metrics`. forward that header and use HTTPS when scraping over a network. with an empty token, detailed metrics are public.

open `http://localhost:8080/-/metrics` to see per-instance counters. compare them before and after a test. the metadata and media sections count incoming requests, upstream fetches, upstream 429s, and cache activity. media `bytes_served` counts response body bytes written for streams and cached previews. `active_streams` reports occupied upstream slots, and `stream_limit_rejections` counts new upstream fetches refused when all slots are busy. the metadata `response_429` counter also includes responses served during an active cooldown. the upstream metadata counters distinguish login redirects (`upstream_login_required`), timeouts (`upstream_timeout`), other transport errors (`upstream_network_error`), graphql rate limits (`upstream_graphql_rate_limited`), and unexpected status or content (`upstream_unexpected_response`).

metadata `cooldown_active` reports a pause after an upstream rate limit or repeated login restrictions. `cooldown_remaining_ms` is its remaining time in milliseconds. `cooldown_until` is the UTC deadline and only appears during a pause.

metadata `queue_occupancy` counts active and waiting metadata lookups, and `queue_capacity` is the configured slot limit.

metadata and media each report `upstream_average_response_ms` and `upstream_timed_responses`. these measure time to response headers for completed upstream round trips, including redirects and error responses with headers. queue time, body transfers, cache hits, and requests that never received headers are outside this measurement.

metadata `rate_limit_events_by_operation` breaks actual upstream HTTP and GraphQL rate-limit responses down by profile lookup, older posts, post, highlight, and pagination bootstrap. profile lookups include refreshes of the latest posts grid.

metadata `rejected_requests` sums local admission rejections from `client_limit_rejections` and `throttle_rejections` (cooldown, full queue, rolling budget). browser admission and upstream admission are counted at the point of rejection. `response_429` separately counts 429 responses returned to clients, which can differ when a lookup is shared or stale content is served. media stream admission rejections are in `media.stream_limit_rejections`.

cache `hits` count retained results, `shared` counts requests that joined a fetch in progress, and `loads` counts new cache loads. `stale_hits` counts retained results served after their normal freshness ends, including during refresh backoff. the profile counter records a stale hit when either the profile information or the displayed latest grid is stale. the endpoint is reachable wherever gramless is exposed. it returns aggregate counts without ips, usernames, or urls. counters reset on restart.

## instagram provider

`internal/instagram.Provider` defines `GetProfile` and `GetPost`. the default provider reads structured data in instagram’s public pages. providers can optionally implement `ProfilePostsProvider` for older batches. change the provider in `cmd/server/main.go`.

instagram can rate-limit anonymous requests or change what it makes available to logged-out visitors. run `go test ./...` to verify behavior with local fixtures. the separate instagram live check runs weekly and can be dispatched manually in github actions. run it from an instance's network to check how instagram responds to that connection.

```sh
GRAMLESS_LIVE_PROFILE=nasa go test -count=1 -v ./internal/instagram -run '^TestLiveInstagram$'
```

the check fetches the profile and probes one preview image and one post when available. set `GRAMLESS_LIVE_POST` to select a specific public shortcode. github actions reads the same optional variable from repository variables.

the self-hosting setup was inspired by [pinless](https://github.com/bunk-im/pinless).

the top-level `incoming_requests` counts all requests, including metrics scrapes, and `uptime_seconds` measures time since the instance initialized. `metadata.incoming_requests` counts visits to metadata routes before the visitor limit, while `metadata.admitted_requests` counts those that passed it. `media.incoming_requests` counts visits to the media proxy.

each section reports `admitted_upstream_fetches` and `rejected_upstream_fetches` at the outbound admission stage. cached responses and coalesced waiters may need no upstream fetch. actual network round trips are counted in `upstream_requests`, including redirect hops. a metadata redirect hop can also be rejected by the budget after the fetch was admitted.

`metadata.budget_used` and `metadata.budget_remaining` measure the rolling allowance. `metadata.budget_reset_at` is the UTC time an exhausted budget first frees a slot, or null when a slot is already available. `metadata.consecutive_rate_limits` tracks repeated HTTP and GraphQL rate-limit responses, including responses with Retry-After. `media.media_cooldown_active` indicates a pause on new CDN fetches. each content cache reports `cache_entries`, including entries still eligible for stale fallback.

when the CDN rejects a media URL with HTTP 403, 404, or 410, reopening the affected post or highlight revalidates older metadata through the normal upstream limits. repeated failures for the same URL share a short-lived marker, so a refresh that still returns that URL does not force another lookup on every page visit.

### instance privacy policy

publish your instance’s logging and retention policy beside its entry in `INSTANCES.md` or on the instance’s own website. describe which request fields are recorded by the app, hosting service, reverse proxy, or CDN, who can access them, and how long they are kept. the general `/-/about` page describes gramless and the information those services can see.

### beta diagnostics

response percentiles are upper bounds from fixed timing buckets for upstream response headers. a percentile is null with no samples or when its bucket exceeds 120 seconds. `rejected_cdn_targets` counts provider-supplied media URLs rejected by the viewer or proxy. `rejected_cdn_redirects` counts redirects stopped by the proxy’s validation or hop limit. `rejected_media_references` counts invalid or expired Gramless references. `media_revalidations` counts fresh metadata reloads triggered by CDN failures, once per shared load.

set `GRAMLESS_BUILD_REVISION` at Docker build time to publish the source commit in `build_revision`. for Compose, set it in `.env` before building. standalone builds use embedded Go build metadata when available.

`/-/status` is public and shows uptime, deployed revision, and recent upstream outcomes. an active cooldown remains visible while it lasts. other upstream signals expire after five minutes. the page never makes upstream calls or exposes detailed metrics.

### bind address and resource limits

standalone gramless listens on all interfaces by default. set `BIND_ADDR=127.0.0.1` when a reverse proxy on the same host is the only intended client, or use an unbracketed IPv6 address such as `::1`. the startup log reports the actual listener. with docker, leave `BIND_ADDR` empty unless you need to change the container listener, and keep the loopback host port mapping.

compose accepts optional `GRAMLESS_CPUS` and `GRAMLESS_MEMORY_LIMIT` limits. for example, start a trial with `GRAMLESS_CPUS=1` and `GRAMLESS_MEMORY_LIMIT=256m` and check the instance under representative browsing and media traffic. zero leaves the limit unset. on SIGTERM or SIGINT, gramless gives active requests up to 10 seconds to finish.

### public HTTPS and proxy checks

terminate HTTPS at your hosting edge. for nginx, configure your HTTPS virtual host with its certificate and key, include the media location there, and forward the other Gramless routes to the same loopback upstream. replace client-supplied `X-Forwarded-For` with the real peer address at the public edge. trust only the actual proxy peers in Gramless, and keep the backend port private.

set `METRICS_TOKEN` before exposing an instance, then check that anonymous `/-/metrics` returns 404 and that your HTTPS scraper can reach it using its bearer token. the public probe is `/-/healthz`. verify the hosting edge’s log fields and retention before publishing your instance policy.

run `docs/nginx/smoke-test.sh` with Docker to exercise the example. nginx’s own media 429 includes a short `Retry-After`. upstream 429 responses retain the body and retry header set by Gramless. the test also checks that visitor-supplied forwarding headers and signed media query strings are handled by the edge policy.
