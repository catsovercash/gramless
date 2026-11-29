# Setup notes

The Docker Compose service publishes port 8080 on the host’s loopback interface. Set `GRAMLESS_PORT` to change the host port. For a public instance, point an HTTPS reverse proxy on the host at that port.

## Configuration

| Variable | Default | Purpose |
| --- | --- | --- |
| `PORT` | `8080` | HTTP port when running the Go server directly |
| `CACHE_PROFILE_TTL` | `4m` | Fresh lifetime for profile metadata and its first grid |
| `CACHE_GRID_TTL` | `5m` | Fresh lifetime for older grid pages |
| `CACHE_POST_TTL` | `8m` | Fresh lifetime for individual posts |
| `CACHE_STALE_TTL` | `2m` | Maximum time to serve a previously successful lookup after its fresh lifetime when a refresh fails temporarily. Set to `0s` to disable. |
| `CACHE_TTL` | Unset | Legacy fallback for any unset profile, grid, or post TTL |
| `USER_AGENT` | Desktop browser user agent | Optional override for Instagram metadata requests |
| `MEDIA_MAX_STREAMS` | `16` | Concurrent upstream media requests per instance |
| `MEDIA_MAX_TRANSFER_BYTES` | `67108864` (64 MiB) | Maximum body bytes per upstream media response |
| `HTTP_PROXY` | Direct | Optional HTTP(S) proxy for Instagram metadata. Media uses direct connections with public IP validation. |

Instagram sees the instance’s outbound IP. If you host Gramless on your home connection, that is usually your home public IP. Public instance operators can see incoming requests. Sponsored posts published by an account can still appear in its public grid.

## Concurrent visitors

Visitors opening the same uncached profile, post, or older batch share one fetch. The HTTP provider runs one metadata fetch at a time per instance and spaces starts by at least one second. It keeps up to eight fetches in progress or waiting and returns 503 when that queue is full.

On an Instagram 429, new metadata fetches pause for the upstream `Retry-After` duration or one minute when there is no usable header. Gramless can still serve pages whose cache entries are fresh. Older batches also need their profile in the cache.

Avatars and grid thumbnails can share a CDN fetch and stay in memory for up to two minutes, subject to the upstream freshness headers. The cache holds up to 128 images of 256 KiB each with a known content length. Grid tiles use smaller source variants when supplied. Video, range requests, and full-size post media stream through the proxy.

The media proxy accepts encrypted references issued when Gramless renders provider media. Links expire after 20 minutes or when the instance restarts. Reload the page to get fresh links. Reverse proxy request logs should omit query strings.

All upstream media fetches share the concurrency cap, including preview misses and fallback streams. Cached previews can still be served when the cap is reached. The proxy returns 503 with `Retry-After` when all slots are in use. For video seeking, the proxy bounds single byte ranges to the transfer limit and preserves the upstream 206 and `Content-Range`. A full response over the limit is rejected when its size is known and aborted at the limit otherwise. Public instance operators can also rate-limit `/proxy` at the HTTPS reverse proxy.

Confirmed missing profiles and posts are cached for 30 seconds. When a refresh fails temporarily, Gramless can serve an earlier successful result within the stale window and wait up to five seconds before retrying. A confirmed missing or private response, or a sign-in redirect, invalidates the stale result. Caches live in memory and reset when the instance restarts.

### Public media limits with NGINX

Set these zones in the `http` context of the public-facing NGINX instance.

```nginx
limit_req_zone $binary_remote_addr zone=gramless_media_rate:10m rate=5r/s;
limit_conn_zone $binary_remote_addr zone=gramless_media_connections:10m;
```

Add this location to the Gramless HTTPS virtual host. Adjust the loopback port if you changed `GRAMLESS_PORT`. The example allows a burst of 30 thumbnail requests and up to six active media requests per client IP.

```nginx
location = /proxy {
    limit_req zone=gramless_media_rate burst=30 nodelay;
    limit_req_status 429;
    limit_conn gramless_media_connections 6;
    limit_conn_status 429;
    access_log off;
    proxy_buffering off;
    proxy_pass http://127.0.0.1:8080;
}
```

Keep Gramless bound to loopback so public requests pass through the limits. If another trusted proxy fronts NGINX, configure NGINX to recover the client address only from that proxy.

## Diagnostics

Open `http://localhost:8080/-/metrics` to see per-instance counters. Compare them before and after a test. The metadata and media sections count incoming requests, upstream fetches, upstream 429s, and cache activity. Media `bytes_served` counts response body bytes written for streams and cached previews. `active_streams` reports occupied upstream slots, and `stream_limit_rejections` counts new upstream fetches refused when all slots are busy. The metadata `response_429` counter also includes responses served during an active cooldown. The upstream metadata counters distinguish login redirects (`upstream_login_required`), timeouts (`upstream_timeout`), other transport errors (`upstream_network_error`), and unexpected status or content (`upstream_unexpected_response`).

Cache `hits` count retained results, `shared` counts requests that joined a fetch in progress, and `loads` counts new cache loads. The endpoint is reachable wherever Gramless is exposed. It returns aggregate counts without IPs, usernames, or URLs. Counters reset on restart.

## Instagram provider

`internal/instagram.Provider` defines `GetProfile` and `GetPost`. The default provider reads structured data in Instagram’s public pages. Providers can optionally implement `ProfilePostsProvider` for older batches. Change the provider in `cmd/server/main.go`.

Instagram can rate-limit anonymous requests or change what it makes available to logged-out visitors. Run `go test ./...` to verify behavior with local fixtures. The separate Instagram live check runs weekly and can be dispatched manually in GitHub Actions. Run it from an instance's network to check how Instagram responds to that connection.

```sh
GRAMLESS_LIVE_PROFILE=nasa go test -count=1 -v ./internal/instagram -run '^TestLiveInstagram$'
```

The check fetches the profile and probes one preview image and one post when available. Set `GRAMLESS_LIVE_POST` to select a specific public shortcode. GitHub Actions reads the same optional variable from repository variables.

The self-hosting setup was inspired by [Pinless](https://github.com/bunk-im/pinless).
