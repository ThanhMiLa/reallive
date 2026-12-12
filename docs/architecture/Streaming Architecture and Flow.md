# Streaming — Architecture and Workflow

## 1. Giới thiệu và Hướng dẫn sử dụng

Hệ thống cho phép streamer phát trực tiếp từ **OBS** tới **MediaMTX 1.21.2 Origin** (`media-server`) qua RTMP/RTMPS bằng một **Stream Key cố định theo kênh**, và phân phối HLS fMP4 cho **React + hls.js** cũng như **`media-worker`** thông qua tầng **Self-hosted Edge Caching Proxy (`media-edge` — OpenResty: Nginx + LuaJIT)**. **Stream Service** quản lý cấu hình kênh (`channel_stream_configs`), vòng đời credential (`channel_stream_credentials`), vòng đời phiên phát (`stream_sessions`), kiểm tra quyền nghiệp vụ và cấp/ký JWT bằng khóa RSA; **MediaMTX Origin** xác thực Publish/Relay JWT qua JWKS và chạy ở chế độ CDN Origin Shield (`hlsCDNSecret`, đóng port `:8888` khỏi host); **`media-edge`** tự xác thực Viewer/Worker Read JWT qua JWKS trên mọi request `.m3u8`/`.mp4` và phục vụ phân tầng cache trong RAM (`tmpfs`).

```text
Luồng video:   [OBS] -- RTMP/RTMPS (ingest/{ingestKeyId}) --> [MediaMTX Origin (private :8888) RTMP pull -> live/{sessionId}]
                                                                       ▲ (HLS + Bearer hlsCDNSecret, chỉ khi Cache MISS)
                                                              [media-edge (OpenResty :8898)]
                                                                       ▲ (HLS + Bearer ReadJWT, verify cả 4 bước)
                                                       [React + hls.js] & [media-worker]
Luồng API:     [React UI] --> [API Gateway] --> [Stream Service] --> [PostgreSQL / Redis]
Media <-> BE:  [MediaMTX ingest hook] -- Kafka (stream.media.ingest-events.v1) --> [Stream Service]
               [Stream Service] -- Control API (:9997) --> [MediaMTX Origin]
```

### Hướng dẫn livestream từng bước

| Tên bước | Mô tả cách thực hiện |
| --- | --- |
| **1. Mở Stream Manager** | Đăng nhập bằng tài khoản streamer. Mở menu tài khoản, chọn **Streamer Dashboard**, rồi vào **Stream Manager**. |
| **2. Đặt tiêu đề và danh mục** | Trong **Stream Information**, bấm **Set title & category** hoặc biểu tượng bút chì. Nhập **Stream title**, chọn **Category**, rồi bấm **Save**. |
| **3. Tạo khóa phát lần đầu** | Mở **Stream URL & Key**, bấm **Reset** cạnh **Stream Key** để tạo khóa. Bấm biểu tượng con mắt ở từng ô để hiện **Stream URL** và **Stream Key**, rồi sao chép cả hai trước khi rời trang. |
| **4. Cài đặt OBS** | Trong OBS, mở **Settings → Stream** và chọn **Custom**. Dán **Stream URL** vào ô **Server** và dán **Stream Key** vào ô **Stream Key**, rồi lưu cài đặt. OBS có thể dùng lại khóa này cho các buổi phát sau. |
| **5. Bắt đầu livestream** | Chuẩn bị hình ảnh và âm thanh trong OBS, rồi bấm **Start Streaming**. Quay lại **Stream Manager** để kiểm tra trạng thái **LIVE**, xem **Stream Preview**, theo dõi **Stream Chat** và số người đang xem. |
| **6. Sửa thông tin khi đang phát** | Bấm biểu tượng bút chì trong **Stream Information**, sửa tiêu đề hoặc danh mục, rồi bấm **Save**. Bạn có thể để OBS tiếp tục phát trong lúc chỉnh sửa. |
| **7. Kết nối lại hoặc kết thúc buổi phát** | Bấm **Stop Streaming** trong OBS để dừng phát. Khi OBS ngắt kết nối, **Stream Manager** hiển thị **RECONNECTING**. Nếu muốn tiếp tục buổi phát, hãy kết nối lại từ OBS trong vòng **60 giây**. Hết thời gian này, buổi phát tự kết thúc. |
| **8. Đổi khóa khi nghi ngờ bị lộ** | Vào **Stream URL & Key**, bấm **Reset**, rồi xác nhận bằng **Reset stream key**. Thao tác này kết thúc ngay buổi phát đang diễn ra. Sao chép **Stream URL** và **Stream Key** mới vào OBS trước khi phát lại. |

---

## 2. Workflow Start Livestream

### 2.1. Chuẩn bị tại Stream Manager (Lazy `DRAFT`, Save để Provision & Reset Key)

```mermaid
sequenceDiagram
    autonumber
    participant UI as Stream Manager
    participant GW as API Gateway
    participant SS as Stream Service
    participant UC as User / Channel Service
    participant DB as PostgreSQL
    participant W as Operation Worker
    participant MTX as MediaMTX

    UI->>GW: GET /stream/api/streams/me/setup
    GW->>SS: Forward request (userId)
    SS->>DB: Tìm channel_stream_configs theo ownerUserId
    alt Chưa có cấu hình kênh (lần đầu)
        SS->>UC: Kiểm tra điều kiện streamer & lấy channelId
        UC-->>SS: Hợp lệ (channelId, streamerId)
        SS->>DB: Insert conflict-safe channel_stream_configs (status=DRAFT, streamKey=null)
    end
    SS-->>UI: Trả setup hiện tại (DRAFT/PROVISIONING/ACTIVE/ROTATING/BLOCKED + Cache-Control: no-store)

    UI->>GW: PUT /stream/api/streams/me/setup (title, categoryId)
    GW->>SS: Forward request
    SS->>UC: Validate category, streamer & channel ACTIVE
    SS->>DB: Lock config row#59; nếu lần đầu/cần cấp -> tạo credential gen N (AES-256-GCM) + PROVISIONING + op PROVISION_INGEST
    SS-->>UI: Trả setup (status=PROVISIONING, operationId)

    W->>DB: Claim op PROVISION_INGEST (lease 60s)
    W->>MTX: Control API ensureIngestPath(ingest/{ingestKeyId}, overridePublisher=false, runOnRead="", runOnUnread="")
    MTX-->>W: 200 OK
    W->>DB: Lock config & xác nhận generation/revision -> chuyển credential/config sang ACTIVE, op SUCCEEDED
    UI->>SS: Poll GET /me/operations/{operationId} & GET /me/setup
    SS-->>UI: Trả status=ACTIVE, serverUrl (.../ingest), streamKey ({ingestKeyId}?token={PublishJWT})

    opt Streamer bấm Reset Stream Key (có xác nhận)
        UI->>SS: POST /stream/api/streams/me/stream-key/reset (Idempotency-Key)
        SS->>DB: Lock config/session -> revoke gen N, tạo gen N+1 PENDING, ROTATING, op RESET_KEY (end_requested=true)
        SS-->>UI: 202 Accepted (operationId)
        W->>MTX: Đóng playback cũ (nếu có), kick source OBS cũ, deletePath(ingest/{oldKey})
        W->>DB: Đóng session cũ thành ENDED (nếu có)
        W->>MTX: ensureIngestPath(ingest/{newKey})
        W->>DB: Kích hoạt gen N+1 ACTIVE, config ACTIVE, op SUCCEEDED
    end
```

### 2.2. Bấm Start Streaming trên OBS (Tự tạo session & lên LIVE)

```mermaid
sequenceDiagram
    autonumber
    participant OBS as OBS
    participant MTX as MediaMTX
    participant Hook as media-hook (Go)
    participant K as Kafka
    participant C as Stream Service Consumer
    participant UC as User / Channel Service
    participant DB as PostgreSQL
    participant SS as Stream Service API
    participant UI as Stream Manager

    OBS->>MTX: RTMP Publish ingest/{ingestKeyId}?token={PublishJWT}
    MTX->>MTX: Kiểm tra exact path tồn tại & verify Publish JWT (không exp) qua JWKS
    MTX-->>OBS: RTMP NetStream.Publish.Start (chấp nhận phát)
    MTX->>Hook: Kích hoạt runOnOnline (chỉ bật trên ingest/*)
    Hook->>K: Publish ONLINE (topic: stream.media.ingest-events.v1, key: ingestKeyId, schemaVersion: 1, acks: all)
    K-->>Hook: Broker ACK (hook thoát ngay, không chờ Stream Service)

    K->>C: Giao record theo thứ tự partition (group: stream.media-ingest.v1)
    C->>C: Parse & validate MediaIngestEventMessage (khớp key = ingestKeyId)
    C->>DB: Đọc snapshot channel_stream_configs theo ingestKeyId
    C->>UC: Hậu kiểm User / Channel ACTIVE & Category hợp lệ (ngoài DB tx)

    alt Không đủ điều kiện nghiệp vụ (ELIGIBILITY / ACCESS_DENIED)
        C->>DB: Lock config & session (FOR UPDATE), đối chiếu sourceId đang online
        C->>MTX: Đóng playback cũ (nếu có), kick sourceId, deleteIngestPath(ingest/{ingestKeyId})
        C->>DB: Chốt session cũ ENDED (nếu có), chuyển config BLOCKED & xóa currentIngestKeyId
    else Hợp lệ & config ACTIVE
        C->>DB: Mở tx, lock config -> session (FOR UPDATE), dedup theo mediaEventId
        C->>MTX: GET ingest/{ingestKeyId} (xác nhận sourceId & sourceType đang online)
        opt Có session cũ đang LIVE khác sourceId hoặc RECONNECTING quá hạn 60s
            C->>MTX: closePlaybackPathAndVerify(oldSessionId)
            C->>DB: Chốt session cũ ENDED
        end
        C->>MTX: ensurePlaybackPath(live/{sessionId}, source=rtmp://127.0.0.1:1935/ingest/{ingestKeyId}?token={RelayReadJWT}, runOnOnline="", runOnOffline="")
        C->>MTX: awaitPlayback(live/{sessionId}) & kiểm tra lại ingest/{ingestKeyId} vẫn khớp sourceId
        C->>DB: Tạo session mới (hoặc nối lại RECONNECTING trong hạn 60s) -> lưu LIVE (/live/{sessionId}/index.m3u8) + stream_status_history
    end

    loop Polling mỗi 3s khi tab hiển thị (kể cả khi chưa có session)
        UI->>SS: GET /stream/api/streams/me/current
        SS-->>UI: Trả session LIVE -> tự mở Preview (live/{sessionId}), Chat & CCU
    end
```

> **Cơ chế bất đồng bộ qua Kafka & phạm vi hiện tại:**
> - **Giữ thứ tự theo kênh & retry phía hook**: `media-hook` (Go, `franz-go`) gắn Kafka key là `ingestKeyId` để mọi sự kiện `ONLINE`/`OFFLINE` của cùng một kênh đi vào cùng partition (xử lý tuần tự). Nếu broker tạm lỗi, hook thử lại tối đa `3` lần trong deadline `10s` với cùng `eventId` (đã loại bỏ hoàn toàn HTTP endpoint `POST /stream/internal/api/media-events`).
> - **Consumer & Dead-Letter Topic (`stream.media.ingest-events.v1.dlt`)**: `MediaIngestEventConsumer` (`ack-mode: record`, `enable-auto-commit: false`) chuyển tiếp event vào `StreamMediaLifecycleServiceImpl.onOnline()` / `onOffline()` (dedup theo `mediaEventId` trong `stream_status_history`). Payload sai contract hoặc lệch key (`STREAM_REQUEST_INVALID`) được đẩy thẳng sang `.dlt`; lỗi tạm thời (MediaMTX Control API / DB) thử lại tối đa `2` lần (`backoff 1s`) trước khi vào `.dlt`.
> - **Đối soát tự phục hồi (`StreamMediaReconciliationScheduler`)**: Chạy định kỳ mỗi `15s` song song với Kafka (tùy chỉnh qua `STREAM_RECONCILIATION_*`) và chạy ngay bất đồng bộ sau callback `restore-ingest-paths` khi MediaMTX khởi động lại. Để tránh đụng độ message Kafka đang bay, chế độ định kỳ chỉ tự bù `ONLINE` / `OFFLINE` khi thấy lệch qua `≥ 2` vòng và `≥ 15s` (và dọn `live/*` mồ côi sau `≥ 30s`), dưới khóa `FOR UPDATE` của `StreamMediaLifecycleServiceImpl`.

---

## 3. Workflow Xem Stream

```mermaid
sequenceDiagram
    autonumber
    participant V as Viewer (React)
    participant GW as API Gateway
    participant SS as Stream Service
    participant UC as Channel Service
    participant DB as PostgreSQL
    participant P as Player (hls.js)
    participant E as media-edge (OpenResty)
    participant MTX as MediaMTX Origin

    V->>GW: GET /stream/api/streams/{sessionId}
    GW->>SS: Forward request
    SS->>DB: Đọc metadata & status của session
    SS-->>V: Trả metadata (status, title, serverTime, CCU) — chưa cấp token

    alt Status == LIVE và cần mở player
        V->>GW: POST /stream/api/streams/{sessionId}/playback-access
        GW->>SS: Forward request (viewerUserId)
        SS->>UC: Kiểm tra quyền xem kênh (không bị ban)
        SS->>DB: Lock/recheck session PUBLIC + LIVE
        SS->>SS: Ký Read JWT (quyền read duy nhất path live/{sessionId}, TTL 5m#59; không đọc được ingest/*)
        SS-->>V: Trả playbackUrl (media-edge /live/{sessionId}/index.m3u8) + Read JWT + readExpiresAt (Cache-Control: no-store)

        P->>E: GET /live/{sessionId}/index.m3u8 + Authorization: Bearer {ReadJWT}
        E->>E: CORS + Lua verify RS256/JWKS (exp, iss, aud, mediamtx_permissions)
        alt Cache MISS tại Edge
            E->>MTX: GET /live/{sessionId}/index.m3u8 + Authorization: Bearer {hlsCDNSecret}
            MTX-->>E: 200 OK (playlist sạch không ?session=)
            E->>E: Lưu RAM tmpfs (TTL 3s)
        end
        E-->>P: Trả master playlist (Cache-Control: no-store, X-Cache-Status)

        par Luồng phát video HLS (verify RS256 trên mọi bước)
            loop Liên tục khi đang xem
                P->>E: GET *_stream.m3u8 (TTL 1s), *_init.mp4 & *_seg*.mp4 (TTL 60s) + Bearer {ReadJWT}
                E->>E: Verify JWT trước cache + proxy_cache_lock (gom request đồng thời về Origin)
                E-->>P: Trả playlist/segment từ RAM Edge (MISS kéo 1 lần từ Origin)
            end
        and Gia hạn ngầm Read JWT (Silent Token Refresh)
            loop Trước readExpiresAt ~45–60s (+ jitter) hoặc khi quay lại tab
                P->>GW: POST /stream/api/streams/{sessionId}/playback-access
                GW->>SS: Kiểm tra lại quyền xem & trạng thái LIVE
                SS-->>P: Cấp Read JWT mới (cập nhật token in-place, không hls.destroy)
            end
        and Luồng đồng bộ trạng thái & tự phục hồi lỗi tạm thời
            loop Mỗi 3s khi tab hiển thị (hoặc ngay khi player lỗi HLS tạm thời)
                V->>SS: GET /stream/api/streams/{sessionId}
                SS-->>V: Status, serverTime mới (nếu vừa LIVE lại thì mở lại player)
            end
        end
    else Status là RECONNECTING / ENDED
        Note over V: Đóng player hiện tại, hiển thị trạng thái chờ nối lại hoặc đã kết thúc#59; không xin Read JWT
    end
```

> **CCU trong kiến trúc Edge CDN:** Vì `media-server` chạy ở chế độ CDN Origin (`hlsCDNSecret`) chỉ thấy một phiên `isCDN: true` dùng chung, việc đếm CCU được chuyển ra tầng `media-edge`. Ở mỗi request tải media segment (`GET *.mp4` status `200`/`206`, loại `*_init.mp4` và technical identity như `media-worker`), `media-edge` ghi `(sessionId, userId) -> lastSeenMs` vào `lua_shared_dict` trong `log_by_lua` (không block video) và flush batch bất đồng bộ mỗi `5s` về `POST /stream/internal/api/viewer-heartbeats` trên `stream-service`. `stream-service` lưu sliding window trên Redis `ZSET` (`stream:{sessionId}:viewers`, `ZADD ... GT` + `ZREMRANGEBYSCORE` + `EXPIRE 120s`, `WINDOW = 30s`) kèm cờ `stream:{sessionId}:closed` khi `ENDED` — tự dedup nhiều tab theo `userId` và tự giảm view sau `~30s` khi viewer ngừng tải segment mà không cần hook trên MediaMTX hay scheduler đối soát.

---

## 4. Workflow Reconnecting, End Stream và Phục hồi (Reconciliation)

```mermaid
sequenceDiagram
    autonumber
    participant OBS as OBS
    participant MTX as MediaMTX
    participant Hook as media-hook (Go)
    participant K as Kafka
    participant SS as Stream Service API
    participant W as Operation Worker / Reconciler
    participant Sched as ReconnectScheduler
    participant DB as PostgreSQL
    participant V as Viewer / Stream Manager

    OBS--xMTX: Ngắt kết nối RTMP trên ingest/{ingestKeyId} (Stop Streaming hoặc rớt mạng)
    MTX->>Hook: Kích hoạt runOnOffline
    Hook->>K: Publish OFFLINE (topic: stream.media.ingest-events.v1, key: ingestKeyId, acks: all)
    K-->>Hook: Broker ACK
    K->>SS: Giao event cho MediaIngestEventConsumer

    W->>DB: Claim & xử lý OFFLINE
    W->>DB: Lock config & session: đối chiếu đúng sourceId (không để OFFLINE cũ ngắt nguồn mới)
    W->>MTX: deletePlaybackPath(live/{sessionId}) (ngăn relay cũ tự pull nguồn mới ngoài kiểm soát backend)
    W->>DB: Chuyển LIVE -> RECONNECTING (reconnectDeadlineAt = occurredAt + 60s), giữ ingest path ACTIVE
    Note over V: Polling GET /{sessionId} nhận RECONNECTING -> đóng player HLS & hiện chờ kết nối lại

    alt OBS nối lại trong vòng 60s
        OBS->>MTX: RTMP Publish lại ingest/{ingestKeyId}?token={PublishJWT}
        MTX->>Hook: Kích hoạt runOnOnline
        Hook->>K: Publish ONLINE (topic: stream.media.ingest-events.v1, key: ingestKeyId, newSourceId)
        K->>W: Giao event ONLINE cho consumer
        W->>DB: Xác nhận trong deadline & end_requested=false -> giữ sessionId/startedAt/chat
        W->>MTX: Tạo lại playback path live/{sessionId} pull từ ingest/{ingestKeyId}
        W->>DB: Chuyển RECONNECTING -> LIVE
        Note over V: Polling nhận LIVE -> gọi playback-access xin Read JWT & mở lại HLS
    else Quá 60s không nối lại (kết thúc stream)
        Sched->>DB: Quét session quá reconnectDeadlineAt (mỗi 1s), tạo/xử lý op END_SESSION (end_requested=true)
        W->>MTX: Xác nhận đóng playback live/{sessionId} & kick nguồn cũ (nếu còn thuộc session cũ)
        W->>DB: Chuyển RECONNECTING -> ENDED & ghi history#59; dọn CCU & thumbnail job đang chờ
        Note over V: Polling GET /{sessionId} nhận ENDED -> dừng phát & đóng chat
    end
```

- **Phục hồi ingest & đối soát sau sự cố (V6)**: entrypoint của Media Server gọi `POST /stream/internal/api/media/restore-ingest-paths` để dựng lại các path `ingest/*` `ACTIVE`, sau đó `StreamMediaReconciliationScheduler` chạy bất đồng bộ một lượt đối soát `MEDIA_RESTART` (chuyển ngay các session `LIVE` mồ côi sang `RECONNECTING` với `grace = 0s`). Ngoài ra, scheduler định kỳ mỗi `15s` đối chiếu `/v3/paths/list` & `/v3/config/paths/list` với PostgreSQL để bù event `ONLINE`/`OFFLINE` bị rơi hoặc dọn `live/*` mồ côi sau ngưỡng xác nhận `15s`/`30s`. Không dùng bảng operation queue hay distributed lease.

---

## 5. Cơ chế bảo mật

1. **Xác thực chữ ký bất đối xứng RS256 & JWKS (tại cả Origin & Edge)**:
   - **Stream Service** giữ private key RS256 (`STREAM_MEDIA_PRIVATE_KEY_BASE64`, tối thiểu 2048-bit) để ký mọi Media JWT và công bố public key tại `GET /stream/internal/api/media/jwks`. Khóa RSA và khóa AES phải giữ ổn định qua các lần deploy (thay khóa là thao tác vận hành riêng).
   - **MediaMTX Origin** tự tải public key từ JWKS để xác thực `Publish JWT` (RTMP ingest) và `Relay Read JWT` (RTMP pull nội bộ); không lưu private key trong container.
   - **`media-edge` (OpenResty + LuaJIT)** tải và cache RSA public key từ JWKS trong `lua_shared_dict` (TTL 5m, stale fallback 15m, atomic eviction khi xoay/thu hồi key, cooldown 15s chống spam `kid` lạ) để xác thực **Viewer & Worker Read JWT trên cả 4 công đoạn HLS** (`index.m3u8`, `*_stream.m3u8`, `*_init.mp4`, `*_seg*.mp4`) **trước** khi tra RAM cache.
2. **Mã hóa Stream Key & Relay Credential tại DB (`AES-256-GCM`)**:
   - `Publish JWT` (của OBS) và `Relay Read JWT` (nội bộ để `live/{sessionId}` kéo RTMP từ `ingest/{ingestKeyId}`) **không có `exp`** và dùng lại cho tới khi reset key hoặc bị block.
   - Cả hai token được mã hóa bằng **AES-256-GCM** (`STREAM_MEDIA_CREDENTIAL_ENCRYPTION_KEY`) trong bảng `channel_stream_credentials` để `GET /me/setup` trả lại đúng chuỗi key cho owner mà không lưu plaintext JWT trong DB.
3. **Tách biệt đường dẫn Ingest & Playback + Origin Shield (`hlsCDNSecret`)**:
   - **Publish JWT**: chỉ có quyền `action: publish` trên đúng `ingest/{ingestKeyId}` (`Server URL` có suffix `/ingest`, Stream Key là `{ingestKeyId}?token={PublishJWT}`).
   - **Relay Read JWT**: chỉ có quyền `action: read` trên `ingest/{ingestKeyId}` (`sub = relay-internal`), chỉ dùng nội bộ giữa MediaMTX playback source và ingest path; **không bao giờ** trả về frontend hoặc ghi vào log.
   - **Viewer / Worker Read JWT**: chỉ có quyền `action: read` trên đúng playback path `live/{sessionId}`, `TTL 5 phút`, được `media-edge` xác thực trên từng request HLS. `media-edge` chỉ mở whitelist `^/live/<lowercase-uuid>/...` (chặn `404` toàn bộ `/ingest/*`, `/v3/*`, UUID chữ hoa, `%0a`).
   - **Origin Shield (`STREAM_MEDIA_CDN_SECRET`)**: cổng HLS `:8888` của `media-server` không publish ra host; chỉ duy nhất `media-edge` gắn `Authorization: Bearer <MTX_HLSCDNSECRET>` (sau khi gỡ Viewer JWT và Cookie) khi kéo từ Origin. `media-edge` ẩn `Cache-Control`/`Vary` của Origin và trả `Cache-Control: no-store` về trình duyệt để đảm bảo trình duyệt luôn kiểm tra JWT qua Edge; CORS (`OPTIONS` 204 & `Access-Control-Allow-Origin` trên cả `401`/`403`) xử lý tại `media-edge`.
4. **Whitelist path trên MediaMTX (`paths: {}`) & Chống chiếm luồng**:
   - MediaMTX cấu hình `paths: {}` (không có catch-all) và `overridePublisher: false`. Không tồn tại exact path hoặc đang có OBS phát hợp lệ thì kết nối RTMP thứ hai bị từ chối ngay.
   - Hook `runOnOnline`/`runOnOffline` chỉ bật trên `ingest/*`; `runOnRead`/`runOnUnread` chỉ bật trên `live/*`, tránh vòng lặp tạo session và đếm nhầm CCU từ kết nối relay kỹ thuật.
5. **Thu hồi key (`Reset`), khóa kênh (`BLOCKED`) & Hậu kiểm nghiệp vụ**:
   - Credential `REVOKED` không bao giờ được kích hoạt lại. Reset key đánh dấu thu hồi thế hệ cũ, chốt phiên hiện tại `ENDED`, xóa path `ingest/{oldKey}`, kick đúng connection cũ trước khi kích hoạt `ingest/{newKey}`.
   - Khi `PROCESS_ONLINE` xử lý nguồn mới, backend hậu kiểm User/Channel `ACTIVE` (nếu lỗi nghiệp vụ thì chuyển config `BLOCKED`, kick nguồn và xóa ingest path; lỗi 503/timeout tạm thời thì retry chứ không tự thu hồi key).
6. **Bảo vệ Kênh nội bộ & Dữ liệu nhạy cảm**:
   - Sự kiện `runOnOnline` / `runOnOffline` từ Media Server đi qua Kafka nội bộ (`stream.media.ingest-events.v1`, network `data`), còn các endpoint nội bộ HTTP còn lại (`POST /stream/internal/api/media/restore-ingest-paths`, `POST /stream/internal/api/viewer-heartbeats`, `POST /stream/internal/api/thumbnail-results`) chỉ mở `permitAll()` theo đúng path/method trong mạng riêng và **không expose qua API Gateway**.
   - Các API `/me/setup`, `/me/stream-key/reset`, `/me/operations/{operationId}`, `/me/current` và `/playback-access` đều trả header `Cache-Control: no-store`.
   - Frontend chỉ giữ credential trong bộ nhớ phiên làm việc (không lưu `localStorage`/`sessionStorage`), và log/DTO `toString()`/bảng `stream_media_operations.payload` tuyệt đối không chứa JWT thô hoặc query `token=...`.

## 6. Khôi phục ingest sau MediaMTX restart (V6)

```mermaid
sequenceDiagram
    autonumber
    participant Boot as Media container entrypoint
    participant MTX as MediaMTX Control API
    participant SS as Stream Service
    participant DB as PostgreSQL

    Boot->>MTX: Khởi động MediaMTX, chờ GET /v3/info
    loop Chỉ trong startup, cho tới khi thành công hoặc shutdown
        Boot->>SS: POST /stream/internal/api/media/restore-ingest-paths (không body/credential)
        SS->>DB: Đọc channel IDs ACTIVE có current_ingest_key_id
        loop Mỗi channel, transaction riêng
            SS->>DB: Khóa config row, đọc lại status và key hiện tại
            alt Config vẫn ACTIVE và có key
                SS->>MTX: ensureIngestPath(ingest/{currentIngestKeyId})
                MTX-->>SS: Path hiện có hoặc tạo mới, xác nhận cấu hình
            else Config đã BLOCKED, bị xóa hoặc chưa có key
                SS->>SS: Bỏ qua
            end
        end
        alt Đã ensure toàn bộ path cần phục hồi
            SS-->>Boot: 200, result.restoredChannels
            Boot->>Boot: Đánh dấu ready, dừng gọi callback
        else Backend chưa lên hoặc MediaMTX/DB có lỗi
            SS-->>Boot: Lỗi, không ACK thành công
            Boot->>Boot: Chờ 2 giây rồi thử lại, chưa ready
        end
    end
```

Stream key và khóa ký RSA được giữ nguyên. Callback gọi lặp an toàn, dùng cùng khóa config với thao tác cấp/thay key để không mở lại ingest key đã bị thay thế. `DRAFT`/`BLOCKED` không được phục hồi; bản thân callback không tự tạo session hay mở lại playback path cũ mà phát event nội bộ để `StreamMediaReconciliationScheduler` (khi bật) đối soát bất đồng bộ và chuyển các session `LIVE` bị mồ côi sau crash sang `RECONNECTING`. Đây là bước khởi động Media Server, còn luồng đối soát định kỳ chạy mỗi `15s` tại backend. Xem [contract](../contracts/streaming/README.md).
