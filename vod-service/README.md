# VOD Service

Go 1.26 skeleton for RealLive's VOD service. Business logic, database migrations, Kafka consumers, and object storage integration are not implemented yet.

## Default Port

- HTTP: `8084` (override with `PORT`, matching the `api-gateway` route `/vod/api/**`).
- Liveness check: `GET /internal/health/live`.

## Commands

Run from `vod-service/`:

```bash
go run ./cmd/vod-service
CGO_ENABLED=0 go build -trimpath -o bin/vod-service ./cmd/vod-service
gofmt -l .
go vet ./...
go test -race ./...
```
