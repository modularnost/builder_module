FROM --platform=$BUILDPLATFORM golang:1.26.12-alpine@sha256:d8fb4fff81351d1107e8cf6e1e542e556dcb78bb55e70631c65813e4a4e685dd AS go
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src

FROM go AS build
COPY go.mod .
COPY main.go .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -ldflags="-s -w" -o /module .

FROM go AS buildkit
# Keep the worker's client version while rebuilding with patched Go and x/net.
ARG BUILDKIT_VERSION=v0.35.1
RUN go mod init builder-buildctl \
    && go mod edit -require=github.com/moby/buildkit@$BUILDKIT_VERSION -require=golang.org/x/net@v0.64.0 \
    && CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -mod=mod \
        -ldflags="-s -w -X github.com/moby/buildkit/version.Version=$BUILDKIT_VERSION" \
        -o /usr/bin/buildctl github.com/moby/buildkit/cmd/buildctl

FROM alpine:3.22@sha256:49340b346798875b5592e5d420241f2f9cfba5f47e62ebb1446a1b34734e898f AS runtime
RUN apk upgrade --no-cache \
    && apk add --no-cache git ca-certificates \
    && addgroup -S -g 10001 builder \
    && adduser -S -D -u 10001 -G builder builder \
    && mkdir -m 0700 /data \
    && chown 10001:10001 /data \
    && ln -s /usr/share/modularnost /usr/share/builder
COPY --from=buildkit /usr/bin/buildctl /usr/bin/buildctl
COPY --from=build /module /module
COPY LICENSE /usr/share/licenses/builder-module/LICENSE
COPY deployment/manifest.json deployment/buildkit-worker.json stack.yml stack.registry-pull.yml /usr/share/modularnost/deploy/
COPY scripts/buildkitd.sh scripts/buildkitd-network.sh scripts/buildkitd.toml scripts/registry-pull.Caddyfile /usr/share/modularnost/deploy/scripts/
USER 10001:10001
VOLUME /data
EXPOSE 8080
HEALTHCHECK CMD wget -qO- http://127.0.0.1:8080/health || exit 1
ENTRYPOINT ["/module"]
