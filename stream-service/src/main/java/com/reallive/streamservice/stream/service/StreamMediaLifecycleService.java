package com.reallive.streamservice.stream.service;

import com.reallive.streamservice.common.exception.AppException;
import com.reallive.streamservice.stream.dto.MediaIngestEventCommand;
import com.reallive.streamservice.stream.dto.response.MediaEventResponse;

/** Synchronously applies verified MediaMTX ingest lifecycle events and reconciliations. */
public interface StreamMediaLifecycleService {

    /**
     * Creates or resumes a session for the current ingest source after verifying eligibility and
     * playback readiness.
     *
     * @param command verified ingest publisher event details
     * @return applied or ignored result; ONLINE can create the session on first publish
     * @throws AppException if validation or a required downstream call fails
     */
    MediaEventResponse onOnline(MediaIngestEventCommand command);

    /**
     * Closes playback for the matching disconnected source and starts the reconnect grace period.
     *
     * @param command verified ingest offline event details
     * @return applied transition or ignored stale/duplicate event; session ID can be absent
     * @throws AppException if validation or a required downstream call fails
     */
    MediaEventResponse onOffline(MediaIngestEventCommand command);

    /**
     * Reconciles a publisher that is currently online on MediaMTX without requiring an upstream
     * Kafka {@code mediaEventId}.
     *
     * @param command observed online publisher metadata from MediaMTX
     * @param createdReason history reason when creating a new session, or {@code null} for default
     * @param reconnectedReason history reason when resuming a reconnecting session, or {@code null}
     *     for default
     * @return applied or ignored result
     * @throws AppException if validation or a required downstream call fails
     */
    MediaEventResponse reconcileOnline(
            MediaIngestEventCommand command, String createdReason, String reconnectedReason);

    /**
     * Reconciles a missing offline transition for a {@code LIVE} session whose source is no longer
     * active on MediaMTX without requiring an upstream Kafka {@code mediaEventId}.
     *
     * @param command expected ingest source identity and observed offline timestamp
     * @param reason history reason for transitioning to reconnecting, or {@code null} for default
     * @return applied transition or ignored stale state; session ID can be absent
     * @throws AppException if validation or a required MediaMTX operation fails
     */
    MediaEventResponse reconcileOffline(MediaIngestEventCommand command, String reason);
}
