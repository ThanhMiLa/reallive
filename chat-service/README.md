# Chat Service

Go 1.26 + native WebSocket (`github.com/coder/websocket`) + MongoDB (`mongo-driver/v2`) + Redis (`go-redis/v9`) livestream chat service. See [the contract](../docs/contracts/chat/README.md) and [verification notes](../docs/testing/Chat%20MVP.md).

## Source organization

```text
chat-service/
├── cmd/chat-service/           # Server entrypoint + db-indexes & healthcheck subcommands
├── internal/
│   ├── app/                    # Dependency wiring, HTTP server lifecycle & graceful shutdown
│   ├── config/                 # Environment/.env loading & startup validation
│   ├── apperror/               # ChatError, problem envelopes, UUID & content validation
│   ├── cursor/                 # Versioned session-bound base64url sequence cursors
│   ├── roomqueue/              # Per-room FIFO serialized execution with idle cleanup
│   ├── auth/                   # Cookie extraction, HS512 JWT validation & Redis auth state
│   ├── clients/                # Private HTTP clients for Stream, Channel & User services
│   ├── access/                 # Thread-safe 1,750 ms session/channel access cache
│   ├── repo/                   # MongoDB models, indexes, queries & snapshot/majority txns
│   ├── chat/                   # Send orchestration, idempotency, mappers & cursor history
│   ├── router/                 # HTTP route registration & panic recovery middleware
│   ├── httpapi/                # HTTP handlers (history, health), CORS & error envelopes
│   └── ws/                     # Native WebSocket /chat/ws handshake, protocol & room hub
├── integration/                # testcontainers-go (MongoDB replica set + Redis) suite
├── go.mod
└── .env.example
```

Route registration lives in `internal/router/`; HTTP handlers live in `internal/httpapi/`; native WebSocket handling lives in `internal/ws/`; downstream HTTP clients live in `internal/clients/`. `chat.Service` owns authorization checks, send orchestration, and idempotency decisions; `chat.HistoryService` validates cursors and computes pagination boundaries; `repo.Repository` owns MongoDB queries, writes, readiness validation, and transactions.

The send path allocates the message ID and UTC timestamp before entering the repository transaction, then executes idempotency lookup, counter increment, and message insertion in one snapshot/majority transaction. Only newly created messages are broadcast after commit, so MongoDB transaction retries remain deterministic and never broadcast duplicates.

## Local startup

Requires Go 1.26.5+.

1. Copy `.env.example` to `.env`. Supply the existing `JWT_SIGNER_KEY` and Redis connection shared by User Service/Gateway. The private Stream/Channel/User chat endpoints use `permitAll()` and are called without internal-token or user credentials. Never commit `.env`.
2. Set `MONGODB_URI` to an available MongoDB replica set, including its hosts, credentials when required, database, and replica-set name. Chat uses transactions and requires a replica set.
3. Provision collections and required unique indexes:
   ```sh
   go run ./cmd/chat-service db-indexes
   ```
   Startup and `/internal/health/ready` reject a standalone database or missing required unique indexes.
4. Deploy the private integration endpoints in User/Channel/Stream Service before starting chat.
5. Start the server (listens on `127.0.0.1:3001` by default):
   ```sh
   go run ./cmd/chat-service
   ```
6. Start/restart Gateway with the `/chat/api/**` and `/chat/ws` routes and run Web (`VITE_API_BASE_URL=http://localhost:8888`).

The default service URLs include the Java servlet context paths. Bind internal ports only on a trusted network and keep Gateway and WebSocket origins explicit.

## CLI subcommands

- `chat-service`: validates configuration and MongoDB replica-set/index readiness before listening on `BACKEND_BIND_ADDRESS:PORT`; handles `SIGINT`/`SIGTERM` gracefully.
- `chat-service db-indexes`: ensures `chat_messages` and `chat_counters` collections and required unique indexes (`stream_sequence`, `stream_sender_request`) exist.
- `chat-service healthcheck [--ready]`: probes `http://127.0.0.1:<PORT>/internal/health/live` (or `/ready`) and exits `0` on `2xx`.

## Verification

```sh
gofmt -l .
go vet ./...
go vet -tags=integration ./...
CGO_ENABLED=0 go build -trimpath -o bin/chat-service ./cmd/chat-service
go test -race ./...
go test -race -tags=integration ./integration/...
CHAT_BASELINE=true go test -race -tags=integration -run TestChatIntegrationSuite/baseline ./integration/...
```

The integration suite uses `testcontainers-go` to start disposable `mongo:8.0.38` (`--replSet rs0`) and `redis:7-alpine` containers on ephemeral ports, runs HTTP and native WebSocket tests against mock Java services, drops only its random `chat_it_<32hex>` database, and terminates its containers automatically. Docker must be available.

The opt-in `CHAT_BASELINE=true` scenario runs the local performance measurement and updates `docs/testing/Chat Baseline.json`. It is a local measurement with mock Java integrations, not a production capacity claim.

## Operations and current limits

- Live: `GET /internal/health/live`; ready: `GET /internal/health/ready`. Gateway does not expose them. Readiness checks Redis, MongoDB replica-set configuration, and required unique indexes.
- Run one Chat Service instance. No Redis pub/sub adapter or multi-instance room sequencing is supported in this MVP.
- Message persistence is authoritative. Restart causes socket reconnect/catch-up, and counters/idempotency survive restart.
- Missing auth state, expired credentials, and unavailable dependencies fail closed. Do not recover Redis misses by granting default roles or querying account status from User Service.
- Dependency failures reject the current operation and may be retried; a 503 is not automatically classified as a stream ending.
- Session/channel access is cached for at most 1,750 ms and refreshed on demand. No periodic participant checks or automatic idle-room closure is implemented; active actions validate access.
- Do not log cookies, JWTs, internal tokens, or message/profile bodies.
