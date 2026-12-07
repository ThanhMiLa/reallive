package com.reallive.streamservice.stream.service;

import com.reallive.streamservice.stream.adapter.redis.ViewerScanPage;
import com.reallive.streamservice.stream.dto.request.ViewerHeartbeatBatchRequest;
import com.reallive.streamservice.stream.entity.enums.StreamSessionStatus;

import java.util.UUID;

public interface StreamViewerPresenceService {

    /**
     * Applies a batch of edge-reported viewer segment observations idempotently.
     *
     * <p>Observations for unknown, {@code READY}, or {@code ENDED} sessions, stream owners,
     * expired timestamps, or timestamps exceeding allowed future clock skew are ignored.
     * Slightly skewed future timestamps within bounds are clamped to server time.</p>
     *
     * @param batch validated internal viewer heartbeat batch
     * @throws com.reallive.streamservice.common.exception.AppException if total batch size exceeds
     *         configured bounds or presence storage is unavailable
     */
    void acceptBatch(ViewerHeartbeatBatchRequest batch);

    /**
     * Reads the current active viewer count without blocking stream metadata on presence failures.
     *
     * @param sessionId stream session identifier
     * @param status current persisted stream status
     * @return active viewer count, {@code 0} for inactive streams or empty presence, or
     *         {@code null} when CCU is disabled or Redis is unavailable
     */
    Long count(UUID sessionId, StreamSessionStatus status);

    /**
     * Scans one cursor-paginated slice of active viewer account IDs for a session without mutating
     * presence.
     *
     * <p>Inactive sessions ({@code READY} or {@code ENDED}) immediately return a closed scan page.
     * When Redis returns buckets containing only expired entries before finishing, scanning
     * advances for a bounded number of rounds.</p>
     *
     * @param sessionId stream session identifier
     * @param status current persisted stream status
     * @param cursor non-negative Redis {@code ZSCAN} cursor
     * @param count requested step hint passed to Redis {@code ZSCAN}
     * @return scan result containing readiness status, next cursor, and active account IDs
     * @throws com.reallive.streamservice.common.exception.AppException if presence is disabled or
     *         Redis is unavailable
     */
    ViewerScanPage scan(UUID sessionId, StreamSessionStatus status, String cursor, int count);

    /**
     * Schedules best-effort terminal presence cleanup after the surrounding transaction commits.
     *
     * @param sessionId stream session identifier
     */
    void closeAfterCommit(UUID sessionId);
}
