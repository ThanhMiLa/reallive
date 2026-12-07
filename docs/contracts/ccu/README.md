# Concurrent viewer presence contract

## Metadata

`GET /stream/api/streams/{sessionId}` includes `result.currentViewerCount` (integer or `null`). `READY` and `ENDED` return `0`. `LIVE` and `RECONNECTING` return `ZCOUNT` of active viewers (`score > nowMs - activeWindowMs`) in `stream:{sessionId}:viewers`, returning `0` when no key exists yet or all viewers expired; disabled CCU or Redis unavailability returns `null`. Owner session endpoints do not acquire a new count field. Existing account authentication remains required.

`GET /stream/api/streams` includes `result.content[].currentViewerCount` (integer or `null`) for each `LIVE` session in the requested page, including when filtering by `categoryId`. It reuses the same presence count as metadata: `0` means no active viewers; `null` means disabled CCU or Redis unavailability. Presence is read after the database transaction, without adding viewers or calling MediaMTX. Count failures do not prevent listing streams. Pagination, authentication, and `Cache-Control: no-store` remain unchanged.

Web livestream cards in Browse and category detail display `currentViewerCount` using the shared viewer-count badge: counts are formatted with thousands separators, `0` remains visible, and `null` or a missing field displays `—`. Counts refresh with the existing list query; cards do not fetch individual session metadata or add separate polling.

## Active viewer list

`GET /stream/api/streams/{sessionId}/viewers` returns one cursor-paginated slice of currently tracked viewer profiles (`result.items[]` with `userId`, `displayName`, `avatarUrl`, plus `result.nextCursor` and `result.hasMore`) with `Cache-Control: no-store`. Account authentication with authority `STREAM_VIEW_OWN` and session ownership (`ownerUserId == subject`) are required; non-owners receive `403` (`1007`), unknown sessions return `404` (`1006`), and invalid parameters return `400` (`1004`).

Query parameters: `cursor` (non-negative base-10 integer string, default `0`) and `size` (`1..50`, default `50`). `READY` and `ENDED` sessions (or a `stream:{sessionId}:closed` marker in Redis) return `200` with empty `items`, `nextCursor: null`, and `hasMore: false` without querying User Service. A `LIVE`/`RECONNECTING` session with no active viewers key also returns `200` with empty `items`. Disabled CCU or Redis failure returns `503` (`1016`) rather than masquerading as an empty list.

For active presence, Stream Service atomically checks `stream:{sessionId}:closed` and executes `ZSCAN` (`COUNT size`) over `stream:{sessionId}:viewers`, filtering entries with `score > nowMs - activeWindowMs` (advancing up to 5 rounds when encountering only expired buckets), then enriches scanned account IDs in batches of up to 50 via User Service `POST /internal/api/users/chat-profiles`. Because `ZSCAN` count is a hash-table step hint, a single page may return more or fewer than `size` items and clients must deduplicate flattened pages by `userId`.

## Internal edge viewer heartbeat batch

`POST /stream/internal/api/viewer-heartbeats` uses method-scoped `permitAll` in Stream Service; it requires no internal token and is not routed through Gateway. `media-edge` sends no account cookies and never forwards viewer Read JWTs.

Payload fields:
- `sentAtMs`: positive epoch milliseconds when `media-edge` flushed the batch.
- `sessions`: array (at most `100` items) of `{ sessionId (UUID), viewers (non-empty array, at most 2000 items) }`, where each viewer observation has `{ userId (UUID), seenAtMs (positive epoch milliseconds) }`. Total observations per batch are bounded at `5000`.

`media-edge` records viewer activity exclusively in `log_by_lua` on authenticated `GET` media segment responses (`*.mp4` excluding `*_init.mp4`) with HTTP `200`/`206` whose verified JWT `sub` is a canonical lowercase UUID (excluding technical identities such as `media-worker`), coalesces observations in `lua_shared_dict ccu_buffer`, and flushes asynchronously on worker 0 every `MEDIA_EDGE_CCU_FLUSH_INTERVAL_SEC` (default `5s`) without blocking playback. On HTTP error or timeout, `media-edge` logs a warning and drops the chunk; the next tick reports fresh segment activity.

`200` acknowledges applied, deduplicated, or ignored observations. `400` (`1004`) rejects invalid payloads or oversized batches. `503` (`1016`) indicates Redis unavailability. Stream Service queries session snapshots in a single batched DB `IN` query, ignores unknown, `READY`, and `ENDED` sessions, excludes `ownerUserId`, drops timestamps `<= nowMs - activeWindowMs` or `> nowMs + maxFutureSkewMs`, and clamps timestamps within `(nowMs, nowMs + maxFutureSkewMs]` to `nowMs`.

## Presence storage and lifecycle

- Active key: `stream:{sessionId}:viewers` (Redis `ZSET`, `member = userId`, `score = lastSeenMs`).
- Closed marker: `stream:{sessionId}:closed` (Redis `STRING` `"1"`, TTL `closedRetention`, default `10m`).
- Multi-tab/multi-device deduplication is inherent to `member = userId`.
- Each batch upsert runs atomically in Lua: checks `closed`, applies `ZADD ... GT` (preventing delayed batches from regressing `lastSeenMs`), prunes expired entries via `ZREMRANGEBYSCORE ... -inf cutoffMs`, and sets safety `EXPIRE` (`120s` default) or `UNLINK`s if empty. No background reconciliation scheduler is required in Stream Service.
- After committed `ENDED`, Stream Service sets `stream:{sessionId}:closed` and `UNLINK`s `stream:{sessionId}:viewers`, preventing delayed batches from reopening presence.
- If Redis restarts during a live stream, active counts self-heal automatically within one edge flush cycle (`<= 5s`).

## Operations & configuration

Metrics expose `ccu.heartbeat.batches.received`, `ccu.heartbeat.delay`, `ccu.heartbeat.observations.accepted`, `ccu.heartbeat.failures`, `ccu.count.failures`, and `ccu.viewers.failures` without `userId`/`sessionId` labels. Heartbeats and Redis keys never contain raw Read JWTs.

Local Compose and `application-dev.yaml` default to `STREAM_CCU_ENABLED=true`, `STREAM_VIEWER_HEARTBEAT_URL=http://host.docker.internal:8082/stream/internal/api/viewer-heartbeats`, `MEDIA_EDGE_CCU_FLUSH_INTERVAL_SEC=5`, `active-window=30s`, `key-safety-ttl=120s`, `closed-retention=10m`, and `max-future-skew=5s`. Inside `media-edge`, `STREAM_CCU_ENABLED` defaults to `false` when unset so standalone benchmark and edge-only test containers do not emit heartbeats unless explicitly enabled.
