# setup

## run locally

with git and docker compose installed, run:

```sh
git clone https://github.com/catsovercash/gramless.git
cd gramless
cp .env.example .env
docker compose up -d --build
```

open [localhost:8080](http://localhost:8080).

## configuration

edit `.env` and apply changes with `docker compose up -d`. [`.env.example`](../.env.example) lists the defaults, including cache lifetimes and request limits. use `GRAMLESS_PORT` to change the host port.

by default, each visitor can make 30 page requests per minute. the instance shares a separate budget of 300 instagram metadata requests per 15 minutes. caches are kept in memory and clear on restart.

for a [standalone build](../README.md#from-source), set variables in your shell or service manager. use `BIND_ADDR=127.0.0.1` when running behind a proxy on the same host.

## public hosting

- put an HTTPS reverse proxy in front of gramless and keep the Docker port bound to loopback.
- set `METRICS_TOKEN` to a secret before publishing. scrapers use `Authorization: Bearer <token>`.
- set `TRUSTED_PROXY_CIDRS` to the proxy addresses seen by gramless. on a directly public nginx edge, replace visitor-supplied forwarding headers with `proxy_set_header X-Forwarded-For $remote_addr;`.
- keep signed media query strings out of logs. document your logging and retention policy when [listing your instance](../INSTANCES.md).

### public media limits with nginx

include [media-zones.conf](nginx/media-zones.conf) in the `http` block and [media-location.conf](nginx/media-location.conf) in your HTTPS server block. the latter rate-limits `/proxy` and disables its logging. update its upstream port if you changed `GRAMLESS_PORT`.

instagram sees the instance’s outbound IP. at home, that’s usually your home public IP. instance operators can see incoming requests. visitors can read more at `/-/about`.

## diagnostics

| path | use |
| --- | --- |
| `/-/healthz` | returns HTTP 204 without contacting instagram. use this path for uptime monitors. |
| `/-/status` | shows uptime, build revision when available, and recent instagram responses. |
| `/-/metrics` | reports request, cooldown, cache, and media counters. with a token configured, anonymous requests return 404. |

if media stops loading, reload its post or highlight to check for a fresh link. instagram may still ask an instance to sign in.

the self-hosting setup was inspired by [pinless](https://github.com/bunk-im/pinless).
