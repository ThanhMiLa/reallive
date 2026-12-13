# Chat Service Conventions

Follow the repository root guidelines and these Go 1.26 conventions:

- Format all Go files with `gofmt` (standard tabs) and keep `go vet ./...` and `go vet -tags=integration ./...` clean.
- Use standard library `net/http`, `log/slog`, `context`, and `sync` primitives alongside the module dependencies (`go.mongodb.org/mongo-driver/v2`, `github.com/coder/websocket`, `github.com/redis/go-redis/v9`, `github.com/golang-jwt/jwt/v5`, `github.com/google/uuid`).
- Never log cookies, JWTs, internal tokens, or message/profile bodies.

## Layer responsibilities

- Keep MongoDB queries, writes, index management, and transaction execution in `internal/repo/`. The repository returns persistence models (`StoredMessage`, `Counter`) and must not depend on HTTP/WS transport types, response DTOs, or application error codes (except readiness unavailability).
- Keep authorization, request validation, cursor pagination policy, and idempotency decisions in `internal/chat/`, `internal/auth/`, `internal/access/`, and `internal/cursor/`. Allocate the message UUID and timestamp before starting the transaction, execute idempotency lookup, counter increment, and insert inside one snapshot/majority transaction, and broadcast only newly created messages after commit.
- Keep HTTP route registration and panic recovery in `internal/router/`. Keep HTTP handlers, CORS, query parsing, and error envelope formatting in `internal/httpapi/`. Keep native WebSocket frame protocol, connection loops, and room membership tracking in `internal/ws/`.
- Keep downstream HTTP calls to Stream (`chat-context`), Channel (`chat-access`), and User (`chat-profile`) in `internal/clients/`. These private endpoints use `permitAll()` on the private service network; call them without `x-internal-token` or user credentials and reject redirects. Keep user JWT/Redis validation for external chat operations.
- Keep `internal/app/` responsible for wiring components and coordinating graceful shutdown (close WebSocket hub -> shutdown HTTP server -> disconnect Redis & MongoDB).
