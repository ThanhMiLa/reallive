package com.reallive.streamservice.stream.adapter.redis;

import java.util.Map;
import java.util.UUID;

/** Stores sliding-window account-level viewer presence in Redis independently of stream auth. */
public interface StreamViewerPresenceStore {

    /**
     * Atomically upserts viewer {@code lastSeenMs} observations into the session's active sorted
     * set, prunes expired viewers, and refreshes the safety TTL.
     *
     * <p>Closed sessions ignore updates. Existing members are only updated when the incoming
     * timestamp is greater than the stored score ({@code ZADD ... GT}).</p>
     *
     * @param sessionId stream session identifier
     * @param viewerSeenAtMs map from viewer account identifier to effective {@code lastSeenMs}
     * @throws com.reallive.streamservice.common.exception.AppException if Redis is unavailable
     */
    void upsertBatch(UUID sessionId, Map<UUID, Long> viewerSeenAtMs);

    /**
     * Counts viewers whose {@code lastSeenMs} falls strictly within the active window.
     *
     * @param sessionId stream session identifier
     * @return active viewer count, or {@code 0} for closed or empty sessions
     * @throws com.reallive.streamservice.common.exception.AppException if Redis is unavailable
     */
    Long count(UUID sessionId);

    /**
     * Atomically checks the closed marker and runs one {@code ZSCAN} step, filtering out viewers
     * whose {@code lastSeenMs} has expired.
     *
     * @param sessionId stream session identifier
     * @param cursor non-negative Redis scan cursor string
     * @param count hint for the number of hash-table steps to scan
     * @return scan result containing status ({@code ACTIVE} or {@code CLOSED}), next cursor, and
     *         active account identifiers
     * @throws com.reallive.streamservice.common.exception.AppException if {@code count < 1} or
     *         Redis is unavailable
     */
    ViewerScanPage scanViewers(UUID sessionId, String cursor, int count);

    /**
     * Marks the session as closed to fence delayed heartbeats and unlinks its active viewers set.
     *
     * @param sessionId stream session identifier
     * @throws com.reallive.streamservice.common.exception.AppException if Redis is unavailable
     */
    void close(UUID sessionId);
}
