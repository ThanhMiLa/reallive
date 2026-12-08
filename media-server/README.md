# Media Server (MediaMTX Origin) cho Streaming

Một container MediaMTX `1.21.2` đóng vai trò **Media Origin** đứng sau tầng edge cache [`media-edge`](../media-edge/README.md), custom image có shell/Python runtime/`kafka-python` (`3.0.13`)/CA certificates để publish ingest event trực tiếp lên Kafka và gọi startup recovery HTTP JSON. Không có FFmpeg/transcoding trong container.

Service `media-server` được khai báo trực tiếp trong [docker-compose.yml ở root](../docker-compose.yml), dùng image nội bộ `reallive-media-server:1.21.2` và chạy cùng `media-edge` bằng `docker compose up -d`. Cổng HLS `:8888` chỉ nằm trong mạng Docker nội bộ và được bảo vệ bằng `MTX_HLSCDNSECRET` (`STREAM_MEDIA_CDN_SECRET`); mọi lưu lượng xem HLS (trình duyệt & `media-worker`) đi qua `media-edge`. Module này quản lý Dockerfile, cấu hình MediaMTX và helper callback; key ký JWT thuộc Stream Service, không mount private key vào media container.

## Cấu trúc thư mục

```text
media-server/
├── config/
│   └── mediamtx.yml             # Cấu hình MediaMTX (JWT, port RTMP/HLS, paths)
├── docker/
│   ├── Dockerfile               # Multi-stage image đóng gói MediaMTX và Python runtime
│   └── Dockerfile.dockerignore  # Quy tắc lọc build context cho image
├── hooks/
│   ├── media_hook.py            # Hook script publish sự kiện online/offline lên Kafka
│   ├── media_entrypoint.py      # Khởi động MediaMTX và gọi phục hồi ingest một lần
│   └── requirements.txt         # Dependency Python (kafka-python) cho media_hook.py
└── README.md                    # Tài liệu hướng dẫn module
```

Tên module/service là `media-server`; phần mềm bên trong vẫn là MediaMTX. Giữ nguyên image upstream `bluenviron/mediamtx`, binary `/mediamtx`, cấu hình `mediamtx.yml`, biến `MTX_*` và JWT claim `mediamtx_permissions` theo contract của MediaMTX.

Backend thật (JWKS/callback gọi trực tiếp Stream Service):

Chuẩn bị key RSA, DB/Redis và chạy Stream Service theo [README](../stream-service/README.md), sau đó chạy media container trước khi lưu cấu hình kênh / phát OBS. User/Channel/Gateway cũng phải chạy để dùng luồng account thật. Backend chạy trên host nên không có `depends_on` trong Compose cho các tiến trình này. Container chỉ healthy sau khi callback phục hồi ingest thành công và các listener đã mở; điều này không chứng minh toàn bộ luồng publish/playback hoặc các service khác đã sẵn sàng.

```sh
docker compose up -d --build --wait media-server media-edge
```

Giai đoạn 0 dùng fixture thay backend; chạy fixture server trước, rồi:

```sh
docker compose --project-directory . -f scripts/testing/streaming/compose.fixture.yml config --quiet
docker compose --project-directory . -f scripts/testing/streaming/compose.fixture.yml up -d --build --wait
python3 scripts/testing/streaming/media.py probe
```

Có thể dùng `python3 scripts/testing/streaming/stack.py up --anonymous-registry` khi credential helper của Docker bị timeout với các public image. Config tạm riêng trong thư mục được ignore; không đổi credential/config Docker hiện có.

Chỉ chạy một trong hai cấu hình, vì cùng dùng port ingest `1935`, HLS edge `8898` và Control API `9997`. Tất cả port local chỉ bind `127.0.0.1`. `media-server` chỉ publish `127.0.0.1:1935` (RTMP) và `127.0.0.1:9997` (Control API); cổng HLS `:8888` chỉ nội bộ trong Docker để `media-edge` kéo qua `http://media-server:8888` và `media-edge` mới publish `127.0.0.1:8898:8888` (không chiếm Gateway `8888` trên host).

- Cấu hình `paths: {}` không có catch-all; chỉ exact path `ingest/{ingestKeyId}` và `live/{sessionId}` được tạo qua Control API mới hoạt động.
- Bật `hlsAlwaysRemux: true` và khai báo `hlsCDNSecret: ""` trong `config/mediamtx.yml`; Docker Compose truyền `MTX_HLSCDNSECRET=${STREAM_MEDIA_CDN_SECRET}` để kích hoạt CDN Origin Mode (playlist sạch không có `?session=`, không redirect `?cookieCheck=1`), đồng thời giữ giá trị rỗng mặc định cho các integration test gọi trực tiếp MediaMTX.
- Tách hai đường dẫn: OBS publish vào `ingest/{ingestKeyId}`, và Stream Service cấu hình `live/{sessionId}` kéo RTMP nội bộ từ `rtmp://127.0.0.1:1935/ingest/{ingestKeyId}?token={RelayReadJWT}` với `sourceOnDemand: false` và tắt `runOnOnline`/`runOnOffline` để tránh vòng lặp hook.
- `overridePublisher: false`; publish/relay read vẫn dùng JWT; riêng action `api` được bỏ qua xác thực qua `authJWTExclude`. Control API chỉ dành cho localhost/mạng nội bộ.
- Root mặc định trỏ JWKS và startup callback trực tiếp tới Stream Service tại `host.docker.internal:8082` (`/stream/internal/api/media/jwks` và `/stream/internal/api/media/restore-ingest-paths`), không qua Gateway; còn runtime hook `media_hook.py` nối thẳng vào Kafka trên network `data` (`kafka:19092`, topic `stream.media.ingest-events.v1`). Fixture override JWKS sang port 18082 và đặt `STREAM_MEDIA_KAFKA_BOOTSTRAP_SERVERS=""` để no-op. Linux có extra_hosts host-gateway; phải kiểm tra reachability tới host trên môi trường chạy thực tế.
- Khai báo `STREAM_MEDIA_JWKS_URL`, `STREAM_MEDIA_ALLOWED_ORIGINS` (dùng bởi `media-edge`), và `STREAM_MEDIA_CDN_SECRET` trong `.env` ở root theo `.env.example`; `STREAM_MEDIA_KAFKA_BOOTSTRAP_SERVERS` mặc định `kafka:19092` và `STREAM_MEDIA_INGEST_TOPIC` mặc định `stream.media.ingest-events.v1`. `STREAM_MEDIA_STARTUP_CALLBACK_URL` mặc định gọi trực tiếp `http://host.docker.internal:8082/stream/internal/api/media/restore-ingest-paths`.
- `media_hook.py` publish JSON (`schemaVersion: 1`, khớp [contract Kafka](../docs/contracts/kafka/media-ingest-event.v1.json)) với Kafka partition key là `ingestKeyId`, `acks=all`, timeout request 2s, timeout tổng 10s và tối đa 3 lần thử cho lỗi tạm thời với cùng `eventId`. Không in `docker compose config` đầy đủ vì có thể làm lộ token/env của service khác; dùng `config --quiet`.
- Healthcheck kiểm tra dấu hiệu phục hồi startup thành công và listener RTMP/HLS/Control API. Backend thật dùng integration test với `MediaMTX 1.21.2`; `media.py probe` dùng fixture riêng. Không suy ra auth pass chỉ từ container healthy.
- Stream Service gọi Control API qua `STREAM_MEDIA_CONTROL_API_URL=http://localhost:9997` khi chạy trên host. Timeout connect/request mặc định 2s/5s. Khi chạy backend trong Docker, đổi URL theo network/service name tương ứng.
- Production cần HTTPS/RTMPS và network/secret riêng; cấu hình local này chưa là bằng chứng production pass.

Dừng riêng fixture bằng `docker compose --project-directory . -f scripts/testing/streaming/compose.fixture.yml down` (không dùng `-v`, không tác động DB khác). Chạy các lệnh trên từ root; `--project-directory .` giúp kế thừa service và nạp `.env` của root đúng vị trí. Fixture chủ động tắt callback startup bằng URL rỗng vì tự quản lý path thử nghiệm, không có database cấu hình kênh.

## Phục hồi ingest khi khởi động

Mỗi lần container khởi động, `media_entrypoint.py` chạy MediaMTX, chờ `GET /v3/info` nội bộ thành công rồi gọi `POST /stream/internal/api/media/restore-ingest-paths` trực tiếp tới Stream Service, không kèm credential. Backend phục hồi đúng ingest key hiện hành của các kênh `ACTIVE`; OBS giữ nguyên Server URL và Stream Key. Path playback và session được xử lý bởi luồng ONLINE/OFFLINE hiện có.

Nếu backend chưa chạy hoặc phục hồi lỗi, entrypoint chờ 2 giây giữa các lần thử; mỗi HTTP request có timeout 5 giây. Chỉ sau response `200` đúng contract mới tạo `/tmp/media-startup-ready` để healthcheck thành công. Khi đã phục hồi, không gọi lại định kỳ. SIGTERM/SIGINT được chuyển tới MediaMTX và dừng retry; dấu hiệu sẵn sàng được xóa mỗi lần khởi động/kết thúc. Không dùng `runOnInit` vì hook đó chạy theo từng path trong khi cấu hình khởi động là `paths: {}`.

Khi Stream Service chưa lên, dùng `docker compose up -d media-server` trước, khởi động backend rồi mới chờ health; `--wait` sẽ timeout nếu backend vẫn chưa sẵn sàng. Startup callback chỉ phục hồi ingest; không sửa lỗi key replacement dang dở hoặc khôi phục playback của phiên đã kết thúc. Xem [contract](../docs/contracts/streaming/README.md).

Vòng đời persistent stream key hiện xử lý bất đồng bộ qua Kafka (`stream.media.ingest-events.v1` → `MediaIngestEventConsumer` gọi `onOnline`/`onOffline`); các endpoint HTTP cũ `/api/streams`, `/publish-credentials`, `/end`, `/api/media/events` và `/internal/api/media-events` đã được gỡ bỏ.

## Ghi chú về CCU

`media-server` không còn chạy `viewer_hook.py` hay `runOnRead`/`runOnUnread`. Trong kiến trúc Edge CDN, việc ghi nhận viewer đang xem được chuyển hoàn toàn sang [`media-edge`](../media-edge/README.md) và `stream-service` (xem [contract CCU](../docs/contracts/ccu/README.md)).

Luồng V6: Save chỉ lưu settings; `POST /stream/api/streams/me/stream-key` cấp/thay key đồng bộ và trả một lần. Không lưu token trong DB hay trả lại từ GET setup. Xem [kiến trúc hiện tại](../docs/architecture/Streaming%20Architecture%20and%20Flow.md).
