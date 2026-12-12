# syntax=docker/dockerfile:1

FROM golang:1.26-alpine AS build

WORKDIR /src

COPY media-server/go.mod media-server/go.sum ./
RUN go mod download

COPY media-server/cmd ./cmd
COPY media-server/internal ./internal
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/media-hook ./cmd/media-hook

FROM bluenviron/mediamtx:1.21.2 AS media

FROM alpine:3.21 AS runtime

RUN apk add --no-cache ca-certificates \
    && addgroup -g 10001 -S mediaserver \
    && adduser -u 10001 -S -G mediaserver -H -s /sbin/nologin mediaserver

COPY --from=media /mediamtx /mediamtx
COPY --from=build --chown=mediaserver:mediaserver /out/media-hook /usr/local/bin/media-hook

USER mediaserver

ENTRYPOINT ["/usr/local/bin/media-hook", "entrypoint"]
CMD ["/mediamtx", "/mediamtx.yml"]
