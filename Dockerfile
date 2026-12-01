# ---- build ----
FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ ./cmd/...

# ---- runtime: static binary + CA certs, runs as root, no shell ----
FROM gcr.io/distroless/static-debian12
COPY --from=build /out/hibp-fetch /usr/local/bin/

# Schedule: every 5 days at 03:00 (TZ). Override with -e / compose.
ENV HIBP_DATA_DIR=/data \
    HIBP_EVERY=5d \
    HIBP_AT=03:00 \
    TZ=UTC

VOLUME ["/data"]

# No shell/pgrep in distroless, so the binary checks itself:
#  - scheduler process alive (full cmdline match via /proc, like `pgrep -f`;
#    plain pgrep matches the 15-char truncated name and can miss/misfire)
#  - heartbeat file < 5 min old (loop not hung, also during downloads)
#  - dataset not stale (< 2 x HIBP_EVERY; override HIBP_HEALTH_STALE_AFTER)
# start-period covers startup; the first full download is reported healthy.
HEALTHCHECK --interval=1m --timeout=10s --start-period=2m --retries=3 \
  CMD ["/usr/local/bin/hibp-fetch", "-healthcheck"]

ENTRYPOINT ["/usr/local/bin/hibp-fetch"]
