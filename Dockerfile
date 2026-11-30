FROM golang:1.27-alpine AS build
WORKDIR /src

COPY go.mod ./
COPY cmd/ ./cmd/
COPY internal/ ./internal/
ARG GRAMLESS_BUILD_REVISION
RUN case "$GRAMLESS_BUILD_REVISION" in *[!a-zA-Z0-9._+-]*) exit 1;; esac && \
    CGO_ENABLED=0 go build -trimpath -buildvcs=false \
    -ldflags "-X main.buildRevision=$GRAMLESS_BUILD_REVISION" -o /gramless ./cmd/server

FROM scratch
COPY --from=build /gramless /gramless
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt

USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/gramless"]
