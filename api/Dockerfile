# The API, built and tested in Docker. `docker build` passing means vet, the
# race detector, the unit tests and the security suite all passed: the test
# stage is the default target on purpose.
#
#   docker build -t mdown-api .        # from the repo root
#   docker run --rm mdown-api          # runs the suite again
#   docker run --rm mdown-api go test ./... -run TestSSRF -v

FROM golang:1.27-bookworm AS test
WORKDIR /src/api
# the module cache is its own layer: editing a .go file does not refetch it
COPY api/go.mod api/go.sum ./
RUN go mod download
COPY api/ ./
# -race needs cgo, which bookworm has. vet first so a compile error is cheap.
RUN go vet ./... && go test -race -count=1 ./...

FROM golang:1.27-bookworm AS build
WORKDIR /src/api
COPY api/go.mod api/go.sum ./
RUN go mod download
COPY api/ ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/mdown-api ./cmd/mdown-api

# Runtime image. The binary is static, but the API shells out to yt-dlp and
# ffmpeg, so the final image carries them too. On the VPS those come from the
# venv and apt; here they are only needed for a live download.
FROM alpine:3.21
RUN apk add --no-cache ca-certificates ffmpeg python3 py3-pip \
 && pip install --no-cache-dir --break-system-packages yt-dlp \
 && adduser -D -u 10001 mdown \
 && mkdir -p /var/lib/mdown/jobs && chown -R mdown /var/lib/mdown
COPY --from=build /out/mdown-api /usr/local/bin/mdown-api
ENV MDOWN_HOST=0.0.0.0 \
    MDOWN_PORT=9000 \
    MDOWN_WORK_DIR=/var/lib/mdown/jobs \
    MDOWN_TRUST_PROXY=1 \
    MDOWN_CORS_ORIGINS=https://mdown.cc
USER mdown
EXPOSE 9000
# a healthcheck the same shape the deploy scripts use
HEALTHCHECK --interval=10s --timeout=3s --start-period=3s \
  CMD wget -qO- http://127.0.0.1:9000/health >/dev/null || exit 1
CMD ["/usr/local/bin/mdown-api"]
