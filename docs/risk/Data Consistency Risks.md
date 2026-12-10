# Rủi ro nhất quán dữ liệu giữa các service

| Giai đoạn                                                           | Rủi ro đã xử lý / còn tồn tại | Hậu quả & Hướng xử lý |
|---------------------------------------------------------------------| --- | --- |
| **1. Yêu cầu gửi OTP: User Service → Kafka → Notification Service** | Trong luồng xác thực email hoặc quên mật khẩu, User Service đã lưu OTP/cooldown vào Redis nhưng process crash trước khi publish Kafka. Xử lý exception hiện có không bao phủ được crash giữa hai bước. | OTP/cooldown tồn tại nhưng Notification không nhận được yêu cầu gửi email. Người dùng chưa nhận được OTP và có thể phải chờ cooldown hết trước khi yêu cầu lại. |
