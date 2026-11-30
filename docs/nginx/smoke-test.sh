#!/bin/sh
# Run with Docker from any directory. All test traffic stays in the container.
set -eu
config_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
if ! output=$(docker run --rm -i --network none --entrypoint sh \
    -v "$config_dir:/gramless-nginx:ro" nginx:stable-alpine -ec '
    cat > /tmp/gramless.conf
    nginx -t -c /tmp/gramless.conf
    nginx -c /tmp/gramless.conf
    trap "nginx -s stop -c /tmp/gramless.conf" EXIT
    wget -qO- http://127.0.0.1:8081/ready >/dev/null
    request() {
        { printf "GET %s HTTP/1.0\r\nHost: localhost\r\nX-Forwarded-For: 192.0.2.7\r\n\r\n" "$1"; sleep .03; } | nc -w 2 127.0.0.1 8081
    }
    upstream=$(request "/proxy?probe=upstream")
    printf "%s\n" "$upstream" | grep -q " 429 "
    printf "%s\n" "$upstream" | grep -qi "^Retry-After: 90"
    printf "%s\n" "$upstream" | grep -q "mock Instagram cooldown"
    spoof=$(request "/proxy?token=gramless-canary")
    printf "%s\n" "$spoof" | grep -q "forwarded=127.0.0.1"
    i=0
    while [ "$i" -lt 70 ]; do
        response=$(request "/proxy?token=gramless-canary")
        if printf "%s\n" "$response" | grep -q " 429 "; then
            printf "%s\n" "$response" | grep -qi "^Retry-After: 2"
            printf "%s\n" "$response" | grep -q "limiting media requests from your connection"
            echo "nginx media limit and upstream cooldown passed"
            exit 0
        fi
        i=$((i + 1))
    done
    echo "local request limit did not trigger" >&2
    exit 1
' 2>&1 <<'NGINX'
pid /tmp/gramless-nginx.pid;
error_log stderr;
events {}
http {
    access_log /dev/stdout combined;
    proxy_intercept_errors on;
    include /gramless-nginx/media-zones.conf;
    map $arg_probe $upstream_retry_after {
        default "";
        upstream 90;
    }
    server {
        listen 127.0.0.1:8081;
        location = /ready { access_log off; return 200 "ready"; }
        include /gramless-nginx/media-location.conf;
    }
    server {
        listen 127.0.0.1:8080;
        access_log off;
        location = /proxy {
            add_header Retry-After $upstream_retry_after always;
            if ($arg_probe = upstream) { return 429 "mock Instagram cooldown"; }
            return 200 "forwarded=$http_x_forwarded_for";
        }
    }
}
NGINX
); then
    printf '%s\n' "$output" >&2
    exit 1
fi
if printf '%s\n' "$output" | grep -q gramless-canary; then
    echo "media query was logged" >&2
    exit 1
fi
printf '%s\n' "$output"
