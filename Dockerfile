# syntax=docker/dockerfile:1

# The build stage runs on the builder's own platform and cross-compiles for
# the target, so an arm64 image is built without emulation. The final stage
# runs nothing, only copies.
FROM --platform=$BUILDPLATFORM golang:1.27.5-trixie@sha256:0927a69e8e51ee2a7c8a9eebd81faf0dc9b363f3192a7e84f8c9b41635565f3c AS build

ARG TARGETOS
ARG TARGETARCH
# What `make build` stamps from `git describe`; the release passes its tag.
ARG VERSION=dev

WORKDIR /src

# go.mod replaces go-proton-api with the in-repo copy, so its module files
# are needed to download dependencies.
COPY go.mod go.sum ./
COPY third_party/go-proton-api/go.mod third_party/go-proton-api/go.sum third_party/go-proton-api/
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=$VERSION" \
      -o /out/proton-local-api ./cmd/proton-local-api \
 && mkdir -m 0700 /out/data

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

LABEL org.opencontainers.image.source="https://github.com/cosmicspork/proton-local-api" \
      org.opencontainers.image.description="Serves your decrypted Proton Calendar and Mail over a small JSON API" \
      org.opencontainers.image.licenses="MIT"

COPY --from=build /out/proton-local-api /usr/local/bin/proton-local-api
# The state directory belongs to the nonroot user: the service creates its
# files there and restricts the directory to 0700 at start.
COPY --from=build --chown=65532:65532 /out/data /data

# The API listens on every interface, which the service allows only with a
# configured token: mount one at /run/secrets/api-token. The admin page keeps
# its loopback default.
ENV PROTON_LOCAL_API_STATE_DIR=/data \
    PROTON_LOCAL_API_API_LISTEN=0.0.0.0:4531 \
    PROTON_LOCAL_API_API_TOKEN_FILE=/run/secrets/api-token

VOLUME /data
EXPOSE 4531
USER 65532:65532

# An empty value can only switch the Unix socket off as a flag: an empty
# environment variable means unset. Arguments given to the container come
# after it, so --socket can still turn it back on.
ENTRYPOINT ["/usr/local/bin/proton-local-api", "--socket="]
