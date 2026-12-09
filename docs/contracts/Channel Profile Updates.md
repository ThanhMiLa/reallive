# Channel profile updates

## Ownership and synchronization model

User Service owns `display_name`, `avatar_url`, and a monotonic `profile_version` in `profiles`. Channel Service maintains a denormalized copy in `channels` (`name`, `avatar_url`, and `synced_profile_version`).

Both edit flows use User Service as the single source of truth and propagate changes through the versioned Kafka event [`user.profile.updated.v1`](kafka/user-profile-updated.v1.json) keyed by `userId`:

1. **Profile-originated updates (`PATCH /user/api/users/me`)**:
   - User Service validates input and uploads any new avatar to R2 (registering rollback cleanup), locks the profile row, persists `display_name`/`avatar_url`, increments `profile_version` when `displayName` or `avatar` is supplied, and commits locally without calling Channel Service over HTTP.
   - Strictly after database commit (`TransactionSynchronization.afterCommit`), User Service asynchronously publishes the full profile snapshot and `profileVersion` to `user.profile.updated.v1` with idempotent producer retries (`acks=all`, `enable.idempotence=true`, `retries=10`). Because publication happens only after commit, R2 rollback cleanup never deletes an avatar already published to Channel Service.
   - Date-of-birth-only edits do not increment `profile_version` or emit a profile sync event.
2. **Channel-originated updates (`PATCH /channel/api/channels/me`)**:
   - Requires `CHANNEL_UPDATE` and accepts `multipart/form-data`:

| Field | Type | Behavior |
| --- | --- | --- |
| `displayName` | Optional text, 1–100 characters, nonblank | Updates the user profile display name and channel name; surrounding whitespace is trimmed |
| `avatar` | Optional image file | Uses User Service avatar validation and R2 upload, then copies the resulting URL to the channel |
| `description` | Optional text | Updates only the channel |
| `bannerUrl` | Optional image file | Updates only the channel banner |
| `categoryIds` | Optional UUID list | Updates only channel categories |

   - Omitted fields remain unchanged. Avatar URLs supplied by clients are not accepted. Responses retain the channel fields `name` and `avatarUrl`.
   - Channel Service resolves the authenticated user's active streamer and checks the channel and supplied categories/banner before sending profile changes to `PATCH /internal/api/users/{userId}/channel-profile` in User Service (under its `/user` servlet context).
   - User Service applies the same validation, R2 upload, `profile_version` increment, and post-commit Kafka publication, and returns `ChannelProfileSyncResponse` (`userId`, `displayName`, `avatarUrl`, `profileVersion`) so Channel Service can update its local transaction immediately for read-your-own-writes without holding a channel row lock during the remote call.
   - Channel Service only applies the returned snapshot when `profileVersion > synced_profile_version`. If a newer Kafka event already updated the channel, local `description`/`bannerUrl`/`categories` still commit without regressing `name`/`avatarUrl`. If the local channel commit fails after User Service committed (or the HTTP response times out), the post-commit Kafka event reconciles the channel asynchronously.
3. **Channel creation (`POST /channel/api/channels/me`)**:
   - Channel Service fetches the owner's current snapshot and `profileVersion` from `GET /internal/api/users/{userId}/channel-profile` outside any channel transaction and seeds `synced_profile_version` on insert.

## Consumer retry, idempotency, and dead-letter handling

- Channel Service consumes `user.profile.updated.v1` with manual `RECORD` acks (`enable-auto-commit: false`) and locks the target channel row (`findByStreamerIdForUpdate`, falling back to `findByUserIdForUpdate`).
- Events with `streamerId == null` or no matching non-deleted channel return `IGNORED_NO_CHANNEL` and commit offsets without dead-lettering.
- Events with `profileVersion <= synced_profile_version` are idempotently ignored (`IGNORED_STALE_VERSION`). This covers happy-path duplicates after `PATCH /channel/api/channels/me`, redeliveries, and out-of-order updates across endpoints.
- Invalid payloads, contract/key mismatches, or invalid avatar URLs (`CHANNEL_REQUEST_INVALID`) skip retries (`FixedBackOff(0, 0)`) and route directly to `user.profile.updated.v1.dlt`.
- Transient errors (such as database outages or lock timeouts) retry with exponential backoff (`maxRetries=3`, `1s` initial, `2.0x`, `10s` max) before routing to `user.profile.updated.v1.dlt`.

## Internal route access

The internal routes `GET /internal/api/users/{userId}/channel-profile` and `PATCH /internal/api/users/{userId}/channel-profile` in User Service permit service calls without credentials and bypass JWT processing. The legacy `PATCH /internal/api/channels/by-streamer/{streamerId}/avatar` callback endpoint has been removed from Channel Service. Gateway routes expose `/user/api/**`, not `/user/internal/**`. The deployment must also restrict direct network access to User Service; local source and gateway tests do not establish production network isolation.

## Residual consistency trade-off

Profile synchronization uses post-commit Kafka publication rather than a transactional outbox table. Broken R2 avatars, synchronous channel timeouts, and out-of-order overwrites between endpoints are eliminated; however, if the User Service process crashes immediately after committing Postgres and before Kafka publication completes—or if Kafka stays unreachable past `delivery.timeout.ms` (`15s`)—the profile and channel copies can remain diverged until the next profile edit. Because the event contract and `synced_profile_version` guard are already in place, migrating to an outbox table later requires changing only User Service's publisher.
