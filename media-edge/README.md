# Media Edge (Self-hosted HLS Edge Caching Layer)

`media-edge` là tầng **HLS Edge Caching Proxy + Stateless Edge Auth** chạy bằng **OpenResty (Nginx + LuaJIT)** đứng trước `media-server` (MediaMTX Origin) để tách biệt lưu lượng xem trực tiếp của người dùng và `media-worker` khỏi Origin.

## Cấu trúc thư mục

```text
media-edge/
├── Dockerfile          # openresty/openresty:1.27.1.2-alpine-fat + lua-resty-openssl + lua-resty-http
├── nginx.conf          # Path guard (/live/<uuid>/*), upstream keepalive 64, tiered tmpfs cache, proxy_cache_lock
├── lua/
│   ├── cors.lua            # Xử lý CORS & OPTIONS preflight trước bước verify JWT (kể cả trên 401/403)
│   ├── hosts.lua           # Helper resolve /etc/hosts dùng chung (host.docker.internal) cho jwks.lua và ccu.lua
│   ├── jwks.lua            # Nạp & cache RSA public keys từ JWKS (resty.lock, atomic eviction, backoff, cooldown)
│   ├── origin.lua          # Resolve DNS động có cache (15s) cho MediaMTX Origin
│   ├── origin_balancer.lua # Gắn peer vào upstream media_origin dùng chung TCP keepalive pool (64)
│   ├── auth.lua            # Verify RS256 JWT + exp/nbf/iss/aud + mediamtx_permissions trên cả 4 bước HLS
│   └── ccu.lua             # Ghi nhận viewer segment (log_by_lua) vào lua_shared_dict và flush batch CCU mỗi 5s
└── README.md
```

## Luồng xử lý mỗi HTTP request

1. **Path Guard (`nginx.conf`)**: Chỉ cho phép đúng 3 pattern dưới `/live/<lowercase-uuid>/` với neo `\z`:
   - `index.m3u8` (Master Playlist — RAM cache `3s`)
   - `[a-zA-Z0-9_-]+_stream.m3u8` (Video/Audio Media Playlists — micro-cache `1s`)
   - `[a-zA-Z0-9_-]+.mp4` (Immutable fMP4 Init & Data Segments — RAM cache `60s`)
   - Mọi đường dẫn khác (`/ingest/*`, `/v3/*`, uppercase UUID, `%0a`) trả `404`.
2. **Edge CORS (`lua/cors.lua`)**: Chạy trước bước Auth để `OPTIONS` preflight (không mang `Authorization`) trả `204` đúng allowlist và để trình duyệt đọc được mã lỗi `401/403` thực tế.
3. **Stateless Edge Auth (`lua/auth.lua` + `lua/jwks.lua`)**:
   - Chỉ chấp nhận `GET`/`HEAD` và `Authorization: Bearer <JWT>`.
   - Verify chữ ký mật mã **RS256** bằng public key từ `GET /stream/internal/api/media/jwks` (cache RAM `5m`, stale fallback `15m`, xoay khóa tự động, thu hồi key nguyên tử, cooldown `15s` chống spam `kid` lạ).
   - Kiểm tra `iss`, `aud`, `exp`, `nbf` và quyền `mediamtx_permissions` (`action: read`, `path: live/{sessionId}`) trên **cả 4 công đoạn** trước khi mở cache.
   - Positive verification cache trong `token_cache` tối đa `10s`, luôn kẹp chặt `<= exp - now`.
4. **Tiered RAM Cache + Origin Shielding**:
   - Cache lưu trên `tmpfs` (`256m`, `max_size=200m`, `inactive=2m`) với `proxy_cache_key "$uri"` và `proxy_cache_lock on` (gom hàng trăm request đồng thời thành 1 request về Origin).
   - Xóa `Cookie` và `Authorization` của viewer, thay bằng `Authorization: Bearer <MEDIA_EDGE_CDN_SECRET>` khi kéo từ `http://media-server:8888$uri`.
   - Ẩn `Cache-Control`/`Vary` của Origin và trả `Cache-Control: no-store` + `X-Cache-Status: MISS|HIT|UPDATING` về trình duyệt để trình duyệt luôn đi qua bước verify JWT tại Edge.
5. **Async Edge CCU Heartbeats (`lua/ccu.lua`)**:
   - Khi `STREAM_CCU_ENABLED=true`, `log_by_lua` trên route `*.mp4` ghi nhận các request `GET` trả `200`/`206` (loại `*_init.mp4` và các `sub` không phải UUID viewer như `media-worker`) vào `lua_shared_dict ccu_buffer` theo key `sessionId:userId` (kể cả khi cache `HIT` và `token_cache` fast path).
   - Worker 0 chạy timer nền `ngx.timer.every` (mặc định `5s`) gom buffer thành batch và `POST` bất đồng bộ sang `STREAM_VIEWER_HEARTBEAT_URL` (không gửi `Authorization`/`Cookie`, lỗi thì log `WARN` và drop để không ảnh hưởng luồng phát video).

## Biến môi trường

| Biến môi trường | Vai trò |
|---|---|
| `STREAM_MEDIA_JWKS_URL` | Endpoint JWKS nội bộ của `stream-service` (`/stream/internal/api/media/jwks`) |
| `STREAM_MEDIA_ISSUER` | Claim `iss` hợp lệ (mặc định `reallive-stream`) |
| `STREAM_MEDIA_AUDIENCE` | Claim `aud` hợp lệ (mặc định `reallive-media`) |
| `MEDIA_EDGE_ALLOWED_ORIGINS` | Danh sách CORS origin cách nhau bởi dấu phẩy (vd `http://localhost:5173`) |
| `MEDIA_EDGE_CDN_SECRET` | Origin Shield secret khớp với `MTX_HLSCDNSECRET` trên `media-server` |
| `MEDIA_ORIGIN_BASE_URL` | Tùy chọn override Origin URL (mặc định `http://media-server:8888`) |
| `STREAM_CCU_ENABLED` | Bật/tắt gửi batch CCU từ Edge (`true` để bật; mặc định `false` khi chạy độc lập, Compose bật `true`) |
| `STREAM_VIEWER_HEARTBEAT_URL` | Endpoint nội bộ nhận batch heartbeat trên `stream-service` (`/stream/internal/api/viewer-heartbeats`) |
| `MEDIA_EDGE_CCU_FLUSH_INTERVAL_SEC` | Chu kỳ flush batch CCU tính bằng giây (mặc định `5`, giới hạn `1..60`) |

## Build & Kiểm thử

```sh
# Build standalone
docker build -t reallive-media-edge ./media-edge

# Chạy cùng MediaMTX Origin qua root Docker Compose
docker compose up -d --build --wait media-server media-edge

# Chạy bộ test E2E độc lập (Auth 4 bước, Cache HIT, JWKS rotation/revocation, FFmpeg JPEG capture)
python3 scripts/testing/streaming/test_media_edge.py
```
