# syntax=docker/dockerfile:1

# ---- Build stage ----
# Run the Go compiler on the runner's NATIVE architecture and cross-compile for
# the requested target platform. CGO is off and modernc SQLite is pure Go, so a
# cross-compile is trivial and avoids slow QEMU emulation for the arm64 image.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
WORKDIR /src

# Pure-Go build (modernc SQLite) so no C toolchain is required.
ENV CGO_ENABLED=0

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY . .
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG CHANNEL=local
ARG COMMIT=unknown
ARG DATE=unknown
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags "-s -w \
      -X github.com/daknoblo/AutoFileMover/internal/version.Version=${VERSION} \
      -X github.com/daknoblo/AutoFileMover/internal/version.Channel=${CHANNEL} \
      -X github.com/daknoblo/AutoFileMover/internal/version.Commit=${COMMIT} \
      -X github.com/daknoblo/AutoFileMover/internal/version.Date=${DATE}" \
    -o /out/autofilemover ./cmd/autofilemover
RUN mkdir -p /out/appdata

# Refresh distroless data packages affected by DLA-4792-1 and DLA-4845-1.
# Both are Architecture: all, so this stage can run on the native platform.
FROM --platform=$BUILDPLATFORM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e AS runtime-deps
RUN apt-get update && \
    DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends tzdata ca-certificates && \
    dpkg-query -s tzdata > /tzdata.status && \
    dpkg-query -s ca-certificates > /ca-certificates.status

# ---- Runtime stage ----
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=runtime-deps /usr/share/zoneinfo/ /usr/share/zoneinfo/
COPY --from=runtime-deps /usr/share/doc/tzdata/ /usr/share/doc/tzdata/
COPY --from=runtime-deps /tzdata.status /var/lib/dpkg/status.d/tzdata
COPY --from=runtime-deps /var/lib/dpkg/info/tzdata.md5sums /var/lib/dpkg/status.d/tzdata.md5sums
COPY --from=runtime-deps /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=runtime-deps /usr/share/doc/ca-certificates/ /usr/share/doc/ca-certificates/
COPY --from=runtime-deps /ca-certificates.status /var/lib/dpkg/status.d/ca-certificates
COPY --from=runtime-deps /var/lib/dpkg/info/ca-certificates.md5sums /var/lib/dpkg/status.d/ca-certificates.md5sums
WORKDIR /
COPY --from=build /out/autofilemover /autofilemover
COPY --from=build --chown=65532:65532 /out/appdata /appdata

# Data volume holds the SQLite database; media is bind-mounted at runtime.
ENV AFM_HTTP_ADDR=:8080 \
    AFM_DB_PATH=/appdata/autofilemover.db \
    AFM_MEDIA_ROOT=/dataroot
VOLUME ["/appdata"]
EXPOSE 8080

# The binary implements its own healthcheck (distroless has no curl/wget).
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD ["/autofilemover", "-healthcheck"]

USER nonroot:nonroot
ENTRYPOINT ["/autofilemover"]
