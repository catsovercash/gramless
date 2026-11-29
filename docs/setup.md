# Setup notes

The Docker Compose service publishes port 8080 on the host’s loopback interface. Set `GRAMLESS_PORT` to change the host port. For a public instance, point an HTTPS reverse proxy on the host at that port.

## Configuration

| Variable | Default | Purpose |
| --- | --- | --- |
| `PORT` | `8080` | HTTP port when running the Go server directly |
| `CACHE_TTL` | `7m` | Cache lifetime for profiles, older batches, and posts |
| `USER_AGENT` | Desktop browser user agent | Optional override for Instagram metadata requests |
| `HTTP_PROXY` | Direct | Optional HTTP(S) proxy for Instagram metadata. Media uses direct connections with public IP validation. |

Instagram sees the instance’s outbound IP. If you host Gramless on your home connection, that is usually your home public IP. Public instance operators can see incoming requests. Sponsored posts published by an account can still appear in its public grid.

## Concurrent visitors

Visitors opening the same uncached profile, post, or older batch share one fetch. The HTTP provider runs one metadata fetch at a time per instance and spaces starts by at least one second. It keeps up to eight fetches in progress or waiting and returns 503 when that queue is full.

On an Instagram 429, new metadata fetches pause for the upstream `Retry-After` duration or one minute when there is no usable header. Gramless can still serve pages whose cache entries are fresh. Older batches also need their profile in the cache.

Avatars and grid thumbnails can share a CDN fetch and stay in memory for up to two minutes, subject to the upstream freshness headers. The cache holds up to 128 images of 256 KiB each with a known content length. Grid tiles use smaller source variants when supplied. Video, range requests, and full-size post media continue to stream through the proxy.

Confirmed missing profiles and posts are cached for 30 seconds. Rate limits, blocks, and older-page errors remain retryable.

## Diagnostics

Open `http://localhost:8080/-/metrics` to see per-instance counters. Compare them before and after a test. The metadata and media sections count incoming requests, upstream fetches, upstream 429s, and cache activity. The metadata `response_429` counter also includes responses served during an active cooldown.

Cache `hits` count retained results, `shared` counts requests that joined a fetch in progress, and `loads` counts new cache loads. The endpoint is reachable wherever Gramless is exposed. It returns aggregate counts without IPs, usernames, or URLs. Counters reset on restart.

## Instagram provider

`internal/instagram.Provider` defines `GetProfile` and `GetPost`. The default provider reads structured data in Instagram’s public pages. Providers can optionally implement `ProfilePostsProvider` for older batches. Change the provider in `cmd/server/main.go`.

Instagram can rate-limit anonymous requests or change what it makes available to logged-out visitors. Run `go test ./...` to verify behavior with local fixtures.

The self-hosting setup was inspired by [Pinless](https://github.com/bunk-im/pinless).
