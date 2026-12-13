# Kiến trúc thông báo khi livestream bắt đầu

Khi một phiên livestream mới lên `LIVE`, mỗi follower đủ điều kiện và chưa tắt thông báo của kênh nhận một mục chưa đọc trong chuông RealLive. Thông báo có tên streamer, tiêu đề, danh mục và link xem. Chuông cập nhật khi web đang mở và lưu thông báo để follower đọc khi quay lại. Người đã đăng ký Web Push và cấp quyền trình duyệt có thể nhận thêm tối đa một push cho mỗi phiên, kể cả khi đã đóng tab. Phạm vi gửi giới hạn ở chuông RealLive và Web Push. [Issue #45](https://github.com/ThanhMiLa/reallive/issues/45)

## 1. Điểm tích hợp trong Stream Service

MediaMTX chạy `runOnOnline` cho đường dẫn `ingest/{ingestKeyId}`. Binary Go `media-hook` (`hook online`) phát sự kiện `ONLINE` lên topic Kafka `stream.media.ingest-events.v1` (partition key `ingestKeyId`) và dùng lại `eventId` nếu phải gửi lại cùng sự kiện. `MediaIngestEventConsumer` đọc message và gọi `onOnline()` trực tiếp. [Cấu hình MediaMTX](../../media-server/config/mediamtx.yml) · [Media hook](../../media-server/internal/hook/hook.go) · [MediaIngestEventConsumer](../../stream-service/src/main/java/com/reallive/streamservice/stream/adapter/kafka/MediaIngestEventConsumer.java)

Stream Service kiểm tra điều kiện phát trước khi vào transaction. Trong `onlineInTransaction()`, service bỏ qua sự kiện trùng, kiểm tra nguồn ingest và xác nhận playback sẵn sàng trước khi lưu session `LIVE` và ghi lịch sử trạng thái. Nếu reconnect hợp lệ, service dùng lại `sessionId`. Điểm đề xuất để ghi `StreamStarted` nằm sau bước lưu session và lịch sử, trong cùng transaction và chỉ khi `creating` là `true`. [StreamMediaLifecycleServiceImpl](../../stream-service/src/main/java/com/reallive/streamservice/stream/service/impl/StreamMediaLifecycleServiceImpl.java)

## 2. Luồng thông báo đề xuất

```mermaid
sequenceDiagram
    participant M as MediaMTX
    participant S as Stream Service
    participant K as Kafka
    participant N as Notification Service
    participant C as Channel Service
    participant W as Web App
    participant P as Web Push

    M->>S: Hook báo ONLINE
    opt Phiên mới lên LIVE
        S->>S: Commit session LIVE, lịch sử và outbox
        S->>K: Publisher gửi StreamStarted sau commit
        K-->>S: Broker xác nhận
        S->>S: Đánh dấu outbox đã publish
        K->>N: Giao StreamStarted
        N->>N: Lưu fanout job
        N-->>K: Xác nhận đã tiếp nhận
        loop Từng trang follower
            N->>C: Lấy follower qua API nội bộ
            C-->>N: Kết quả và cursor tiếp theo
            N->>N: Lọc người nhận, commit inbox và job gửi
            opt Có tab đang kết nối
                N-->>W: SSE cập nhật chuông
            end
            opt Có đăng ký Web Push hợp lệ
                N->>P: Worker gửi cảnh báo go-live
            end
        end
    end
```

1. **Ghi outbox cùng lần đầu lên LIVE.** Stream Service lưu session, lịch sử và bản ghi sự kiện trong một transaction. Publisher đọc các bản ghi đã commit, gửi Kafka và đánh dấu đã publish sau khi broker xác nhận. `saveAndFlush()` chỉ đẩy thay đổi xuống DB trong transaction đang mở. Payload minh họa gồm `eventId`, `eventType` (`stream.started.v1`), `sessionId`, `channelId`, `streamerId`, `title`, `categoryId` và `startedAt`. Danh sách follower được tra ở bước sau.
2. **Tiếp nhận và chia lô người nhận.** Notification Service lưu fanout job theo `eventId` trước khi xác nhận với Kafka. Worker xử lý từng trang và lưu cursor để tiếp tục sau khi restart. Channel Service sở hữu dữ liệu follower và cung cấp API phân trang trên mạng nội bộ. API Gateway phục vụ các API dành cho web, còn Notification Service lấy dữ liệu follower qua API nội bộ của Channel Service.
3. **Lưu inbox trước khi phân phối.** Worker áp dụng điều kiện nhận và tùy chọn tắt thông báo từng kênh, rồi ghi theo lô một mục inbox cho mỗi follower đủ điều kiện cùng công việc gửi cần retry. Chỉ chuyển cursor sang trang kế tiếp sau khi dữ liệu của trang hiện tại đã được lưu. Follower có thể đổi tùy chọn nhận thông báo mà vẫn giữ quan hệ follow.
4. **Cập nhật web và gửi push sau commit.** SSE báo cho các tab đang kết nối. Push worker xử lý đăng ký Web Push hợp lệ và retry theo từng công việc gửi. Lỗi push không tạo lại inbox hoặc bắt đầu lại fanout. Push hết hạn theo TTL hoặc khi phiên đã kết thúc để tránh báo muộn.

## 3. Inbox và trạng thái đã đọc

- **Dữ liệu.** Notification Service dự kiến dùng một bảng `notifications` cho inbox trong ứng dụng. Các cột minh họa gồm `id`, `user_id`, `source_event_id`, `type`, `title`, `body`, `target_url`, `metadata`, `read_at` và `created_at`. `type` cho phép dùng chung chuông cho các sự kiện như duyệt streamer, mua credits hoặc donate thành công. Service nghiệp vụ xác nhận kết quả và phát sự kiện tương ứng. Đăng ký push và công việc gửi có vòng đời riêng so với mục inbox.
- **Chống trùng.** Giữ `eventId` ổn định khi publish lại. Ràng buộc theo (`user_id`, `source_event_id`, `type`) là một phương án dùng chung cho các loại thông báo. Với go-live, cần thêm ràng buộc theo người nhận và `sessionId` để bao phủ cả trường hợp hai sự kiện có `eventId` khác nhau cho cùng phiên.
- **Đọc và điều hướng.** API trả danh sách đã đọc và chưa đọc, sắp xếp mới nhất trước và phân trang bằng cursor. Badge đếm các mục có `read_at IS NULL`. Mở chuông giữ nguyên trạng thái đọc. Khi bấm vào một mục, web gọi mark-read rồi điều hướng tới stream. API kiểm tra mục thuộc người dùng đang đăng nhập, đặt `read_at` theo giờ server và giữ timestamp cũ nếu gọi lại. Có thể bổ sung thao tác đánh dấu tất cả đã đọc.

## 4. Kết nối SSE và Web Push

Web mở một `EventSource` ở cấp ứng dụng sau khi đăng nhập. Kết nối kết thúc khi logout hoặc đóng tab. Endpoint SSE đề xuất đi qua API Gateway tại `/notification/api/notifications/stream`, dùng cookie access token và lấy `userId` từ JWT đã xác thực. Nếu web và gateway khác origin, `EventSource` cần bật `withCredentials` và gateway cần cho phép credentials qua CORS. Với Spring MVC, một `SseEmitter` đại diện cho một HTTP response `text/event-stream` đang mở. Notification Service quản lý các emitter theo user để cập nhật nhiều tab hoặc thiết bị và dọn kết nối khi timeout, lỗi hoặc ngắt. Chat hiện dùng Native WebSocket (`/chat/ws`) theo session livestream. Chuông cần nhận cập nhật trên các trang khác của ứng dụng. [Cấu hình gateway](../../api-gateway/src/main/resources/application-dev.yml) · [Xác thực Notification Service](../../notification-service/src/main/java/com/reallive/notificationservice/common/security/SecurityConfig.java) · [Kết nối chat của web](../../web-app/src/components/chat/useStreamChat.ts)

Khi mở lại web hoặc SSE kết nối lại, client gọi API để đồng bộ inbox và số chưa đọc. Web Push dùng đăng ký của trình duyệt và service worker để có thể hiển thị khi tab đã đóng. Khi quyền bị thu hồi, trình duyệt hoặc hệ điều hành chặn push, hay lượt gửi thất bại, người dùng vẫn thấy mục đã lưu khi quay lại. Trạng thái đã đọc chỉ đổi qua thao tác đọc trong ứng dụng.

## 5. Retry và các điểm cần chốt

| Tình huống | Hành vi dự kiến |
| --- | --- |
| Transaction ghi `LIVE` hoặc outbox lỗi | Cả session, lịch sử và outbox cùng rollback. Lỗi Kafka, fanout, SSE hoặc push sau commit nằm ngoài đường xử lý broadcast. |
| Publisher dừng sau commit hoặc trước khi đánh dấu đã publish | Đọc lại outbox và gửi cùng `eventId`. Nếu Kafka đã nhận lần trước, consumer xử lý idempotent. |
| Kafka giao lại hoặc worker dừng giữa các trang | Dedupe fanout job theo sự kiện, tiếp tục theo cursor đã lưu và áp dụng ràng buộc theo người nhận và phiên khi ghi inbox. |
| Push timeout và chưa rõ kết quả | Giới hạn một cảnh báo mỗi follower mỗi phiên cần định danh ổn định và cơ chế dedupe cho các lượt gửi lại, kể cả giữa nhiều đăng ký của cùng người dùng. |

- **Kafka và outbox.** Chốt topic, schema, partition key, retry và dead-letter topic. Chọn cách đọc outbox, claim công việc và dọn bản ghi đã gửi.
- **Fanout và tùy chọn nhận.** Chốt lấy follower theo thời điểm `startedAt` hay thời điểm xử lý, cách áp dụng follow, unfollow và mute giữa các trang, cũng như nơi lưu tùy chọn theo kênh và tùy chọn toàn cục.
- **Inbox.** Chốt endpoint, kích thước trang, thời hạn lưu và hành vi đánh dấu tất cả đã đọc khi có thông báo mới đến đồng thời.
- **SSE và push.** Chốt heartbeat, proxy timeout và buffering, xử lý client chậm, quyền hết hạn và định tuyến khi nhiều instance cùng chạy. Map emitter chỉ chứa kết nối của instance hiện tại. Chốt vòng đời đăng ký push, cấu hình VAPID hoặc provider, TTL và chính sách retry/dedupe.

Tham khảo thêm [Kiến trúc hệ thống](System%20Architecture.md), [Hợp đồng sự kiện](../contracts/README.md) và [Mô hình dữ liệu](../data-model/Data%20Model.md).
