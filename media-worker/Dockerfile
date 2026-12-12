# syntax=docker/dockerfile:1

FROM golang:1.26-bookworm AS build

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/media-worker ./cmd/media-worker


FROM debian:bookworm-slim AS runtime

ARG DEBIAN_FRONTEND=noninteractive

RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates ffmpeg tini \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd --gid 10001 mediaworker \
    && useradd --uid 10001 --gid mediaworker --home-dir /app --no-create-home --shell /usr/sbin/nologin mediaworker \
    && mkdir -p /app /var/lib/media-worker/tmp \
    && chown -R mediaworker:mediaworker /app /var/lib/media-worker

WORKDIR /app

ENV NODE_ENV=production \
    PORT=8090 \
    MEDIA_WORKER_TEMP_DIR=/var/lib/media-worker/tmp

COPY --from=build --chown=mediaworker:mediaworker /out/media-worker /app/media-worker

USER mediaworker

EXPOSE 8090

HEALTHCHECK --interval=30s --timeout=3s --start-period=10s --retries=3 \
    CMD ["/app/media-worker", "healthcheck"]

ENTRYPOINT ["/usr/bin/tini", "--"]
CMD ["/app/media-worker"]
