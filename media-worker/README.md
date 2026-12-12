# Media Worker

Ứng dụng **Golang (`go1.26`)** nhận thumbnail job từ Stream Service, lưu vào **Asynq/Redis** (`hibiken/asynq`), trích JPEG bằng **FFmpeg**, upload **Cloudflare R2** và gửi HTTP callback để backend cập nhật thumbnail. Consumer mặc định tắt và cần bật có chủ đích sau khi cấu hình đầy đủ.

Contract dùng chung và fixtures nằm tại [`docs/contracts/thumbnail`](../docs/contracts/thumbnail/README.md).

## Khả năng hiện tại

Đã có:

- API nội bộ `POST /internal/api/thumbnail-jobs/batch` không yêu cầu xác thực service.
- Validate schema, UUID, timestamp RFC 3339, kích thước batch/body, `Content-Type` JSON và URL nguồn HLS edge / MediaMTX.
- Contract, error envelope và fixtures dùng chung cho Java/Go.
- Cấu hình qua biến môi trường, validate khi khởi động và fail-fast.
- Asynq/Redis với tên queue cấu hình qua `MEDIA_WORKER_QUEUE_PREFIX`, chống trùng theo `jobId`, giới hạn capacity (`maxPendingJobs`) và giữ completed/archived ít nhất 24 giờ.
- Consumer kiểm tra expiry/deadline, giới hạn concurrency, không retry (`MaxRetry=0` + `SkipRetry`) và mặc định tắt.
- Pipeline FFmpeg (`pipe:3` qua `cmd.ExtraFiles`) → JPEG → R2 (`aws-sdk-go-v2`, `O_NOFOLLOW`) → callback nội bộ one-shot; backend cập nhật thumbnail nguyên tử và trả `APPLIED`/`IGNORED`.
- `GET /health/live` và `GET /health/ready`, kèm subcommand binary `healthcheck [--ready]`, `capture-cli`, `capture-upload-cli`.
- Static binary Go (`CGO_ENABLED=0`), `gofmt` + `go vet`, unit test, HTTP contract test, integration test với `testcontainers-go` (Redis, LocalStack S3, Docker FFmpeg) và multi-stage Dockerfile có FFmpeg, chạy bằng user non-root `mediaworker`.

Chưa có:

- Periodic temp-dir cleanup scheduler, metrics vận hành và frontend.

## Hành vi API

Request hợp lệ được thêm vào Asynq/Redis; API trả `202` với `acceptedJobIds` và `rejectedJobs`. ID đã tồn tại được xác nhận kể cả khi queue đầy. Nếu Redis lỗi hoặc kết quả enqueue không xác định, API trả `503 QUEUE_UNAVAILABLE`; client gửi lại cùng ID.

`202` chỉ xác nhận tiếp nhận, chưa có nghĩa ảnh đã được tạo. Consumer mặc định tắt; khi bật phải có đủ R2 credential và callback URL. Readiness kiểm tra Redis (`PING`) và trạng thái shutdown; liveness không phụ thuộc Redis.

Các lỗi chính:

| HTTP | Code | Nguyên nhân |
| --- | --- | --- |
| `400` | `VALIDATION_FAILED` | Sai schema, UUID, timestamp, field lạ |
| `400` | `BATCH_TOO_LARGE` | Vượt `MEDIA_WORKER_MAX_BATCH_SIZE` |
| `400` | `INVALID_PLAYBACK_URL` | URL ngoài HLS edge / MediaMTX origin hoặc sai path |
| `400` | `INVALID_JSON` | Body không phải JSON hợp lệ hoặc dư trailing JSON |
| `413` | `REQUEST_BODY_TOO_LARGE` | Vượt `MEDIA_WORKER_MAX_BODY_BYTES` |
| `415` | `UNSUPPORTED_MEDIA_TYPE` | `Content-Type` không phải `application/json` / `application/*+json` |
| `503` | `QUEUE_UNAVAILABLE` | Queue không khả dụng |

`playbackUrl` được kiểm tra bằng `net/url`: protocol/host/port phải khớp `MEDIA_WORKER_HLS_EDGE_BASE_URL` (hoặc fallback cũ `MEDIA_WORKER_MEDIAMTX_BASE_URL`), không có credential/query/fragment, path phải đúng `/live/{sessionId}/index.m3u8`.

## Cấu trúc

```text
media-worker/
├── cmd/
│   └── media-worker/          # Server entrypoint + healthcheck / capture-cli / capture-upload-cli
├── internal/
│   ├── app/                   # Application wiring, HTTP server & graceful shutdown
│   ├── config/                # Env loading + startup cross-field validation
│   ├── contract/              # Shared DTO & error/health contract structs
│   ├── httpapi/               # Body limit, strict JSON decoder, handlers, error mapper
│   ├── jobs/                  # Batch orchestration & HLS edge playback URL policy
│   ├── queue/                 # hibiken/asynq + go-redis adapter & queue port
│   ├── processor/             # Capture/upload/callback pipeline & S3 integration test
│   ├── ffmpeg/                # FFmpeg runner (pipe:3, SIGTERM/SIGKILL) & capture service
│   ├── storage/               # Cloudflare R2 S3 adapter (O_NOFOLLOW, checksum config)
│   └── callback/              # One-shot HTTP callback client
├── integration/               # End-to-end & Docker container capture integration tests
├── go.mod
├── Dockerfile
└── .env.example
```

## Chạy local

Yêu cầu Go 1.26+ (và FFmpeg nếu bật processor hoặc chạy test FFmpeg).

```sh
cd media-worker
cp .env.example .env
go run ./cmd/media-worker
```

API nội bộ không cần service token. Không commit `.env`.

- Worker chạy trên host: giữ `MEDIA_WORKER_HLS_EDGE_BASE_URL=http://localhost:8898` (port HLS map từ container `media-edge`).
- Worker chạy bằng Compose ở root: Compose đặt HLS edge thành `http://media-edge:8888`, Redis thành `redis:6379` và callback tới Stream Service trên host tại `http://host.docker.internal:8082`.

Kiểm tra nhanh health endpoints:

```sh
curl -i http://127.0.0.1:8090/health/live
curl -i http://127.0.0.1:8090/health/ready
```

## Cấu hình

Mọi giá trị đọc từ biến môi trường và được validate trước khi ứng dụng listen. Cấu hình sai làm ứng dụng dừng ngay với danh sách biến lỗi; giá trị token/secret không bao giờ xuất hiện trong thông báo lỗi.

| Biến | Mặc định | Ghi chú |
| --- | --- | --- |
| `PORT` | `8090` | Cổng HTTP nội bộ |
| `MEDIA_WORKER_HLS_EDGE_BASE_URL` | `http://media-edge:8888` | Origin http(s) của HLS edge, không path/query/credential (`MEDIA_WORKER_MEDIAMTX_BASE_URL` giữ làm fallback cũ) |
| `MEDIA_WORKER_MAX_BATCH_SIZE` | `50` | 1–500 job/request |
| `MEDIA_WORKER_MAX_BODY_BYTES` | `262144` | 1 KiB–10 MiB |
| `MEDIA_WORKER_JOB_DEADLINE_SECONDS` | `240` | Phải lớn hơn tổng timeout FFmpeg + upload + callback |
| `MEDIA_WORKER_READ_TOKEN_TTL_SECONDS` | `300` | Phải ≥ deadline |
| `MEDIA_WORKER_FFMPEG_TIMEOUT_MS` | `20000` | Timeout capture FFmpeg |
| `MEDIA_WORKER_UPLOAD_TIMEOUT_MS` | `10000` | Timeout upload R2 |
| `MEDIA_WORKER_CALLBACK_TIMEOUT_MS` | `5000` | Timeout HTTP callback |
| `MEDIA_WORKER_PROCESSOR_ENABLED` | `false` | Chỉ bật khi đã cấu hình đủ R2 và callback |
| `MEDIA_WORKER_QUEUE_CONCURRENCY` | `2` | Số job chạy đồng thời mỗi consumer |
| `MEDIA_WORKER_REDIS_CONNECT_TIMEOUT_MS` | `1000` | Redis connect timeout |
| `MEDIA_WORKER_REDIS_COMMAND_TIMEOUT_MS` | `1000` | Redis command timeout |
| `MEDIA_WORKER_BATCH_TIMEOUT_MS` | `3000` | Ngân sách tiếp nhận batch bao gồm chờ khóa tuần tự |
| `MEDIA_WORKER_SHUTDOWN_TIMEOUT_MS` | `45000` | Thời gian tối đa chờ graceful shutdown |
| `MEDIA_WORKER_MAX_PENDING_JOBS` | `1000` | Giới hạn hàng đợi chờ |
| `MEDIA_WORKER_JOB_RETENTION_SECONDS` | `86400` | Tối thiểu 24 giờ (86400 giây) và phải ≥ deadline |
| `MEDIA_WORKER_QUEUE_PREFIX` | `media-worker:thumbnail` | Tên queue trên Asynq (không chứa `/`, `{`, `}`, khoảng trắng) |
| `REDIS_HOST` / `REDIS_PORT` / `REDIS_DB` | `localhost` / `6379` / `0` | Kết nối Redis |
| `REDIS_PASSWORD` | rỗng | Không bắt buộc ở local, bắt buộc theo Compose |
| `MEDIA_WORKER_TEMP_DIR` | `/tmp/media-worker` | Phải là đường dẫn tuyệt đối |
| `MEDIA_WORKER_FFMPEG_PATH` / `FFPROBE_PATH` | `ffmpeg` / `ffprobe` | Đường dẫn binary FFmpeg / FFprobe |
| `MEDIA_WORKER_THUMBNAIL_WIDTH` / `HEIGHT` | `640` / `360` | Kích thước JPEG output |
| `MEDIA_WORKER_R2_ENDPOINT` | rỗng | Đặt cùng lúc với bucket/access key/secret |
| `MEDIA_WORKER_R2_REGION` | `auto` | Region S3/R2 |
| `MEDIA_WORKER_R2_BUCKET` | rỗng | Tên bucket R2 |
| `MEDIA_WORKER_R2_ACCESS_KEY_ID` | rỗng | Access key R2 |
| `MEDIA_WORKER_R2_SECRET_ACCESS_KEY` | rỗng | Secret key R2 |
| `STREAM_SERVICE_BASE_URL` | `http://stream-service:8082` | Origin không có `/stream` |

## Kiểm tra & Build

```sh
cd media-worker
gofmt -l .
go vet ./...
go vet -tags=integration ./...
go test -race ./...
go test -race -v -tags=integration ./internal/queue/... ./internal/processor/... ./integration/...
CGO_ENABLED=0 go build -o bin/media-worker ./cmd/media-worker
```

## CLI hỗ trợ kiểm thử độc lập

Truyền `ThumbnailJobInput` JSON qua `stdin` (không truyền `readToken` qua CLI arguments):

```sh
# Chỉ capture JPEG local (thêm --keep-output để giữ file sau khi chạy)
./bin/media-worker capture-cli --keep-output < /path/to/private-job.json

# Capture JPEG + upload lên Cloudflare R2
./bin/media-worker capture-upload-cli < /path/to/private-job.json
```

## Docker & Docker Compose

```sh
# Build image riêng từ root repo
docker build -t reallive-media-worker ./media-worker
docker run --rm --entrypoint ffmpeg reallive-media-worker -version

# Khởi chạy qua Docker Compose từ root repo
docker compose config --quiet
docker compose up -d --build --wait media-worker
curl -fsS http://127.0.0.1:8090/health/ready
```
