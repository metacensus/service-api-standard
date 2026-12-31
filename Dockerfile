# syntax=docker/dockerfile:1

# --- Build stage: cross-compile the service ----------------------------------
# Pinned to the native build platform, not the target: Go cross-compiles, so the
# compile runs once at native speed and emits a binary per target instead of
# running the compiler under QEMU. buildx supplies TARGETOS/TARGETARCH.
# The tag equals go.mod's `go` directive; the digest keeps a rebuild on the same base.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS builder
WORKDIR /src

ARG TARGETOS
ARG TARGETARCH

# Dependencies first, against the committed go.mod/go.sum, so a source-only
# change reuses this layer.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w" -o /out/service ./cmd/service

# --- Runner stage ------------------------------------------------------------
# Pinned by digest so a rebuild gets the same base; Dependabot bumps the
# digest and the nightly image scan catches a finding still unfixed.
FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e AS runner
WORKDIR /app
ENV PORT=3001

# Alpine ships no trust store, and a managed Postgres is reached over verified
# TLS. busybox is upgraded past HIGH findings the pinned base still carries;
# drop the upgrade once the base ships busybox 1.38.0-r12 or later.
RUN apk add --no-cache ca-certificates && apk upgrade --no-cache busybox

COPY --from=builder /out/service /app/service

# Nothing here needs root, and the service never writes to the filesystem.
RUN addgroup -S -g 65532 app && adduser -S -u 65532 -G app app
USER 65532:65532

EXPOSE ${PORT}

# BusyBox wget is in the base.
HEALTHCHECK --interval=30s --timeout=3s --start-period=5s \
  CMD wget -q -O /dev/null "http://127.0.0.1:${PORT}/healthz" || exit 1

ENTRYPOINT ["/app/service"]
