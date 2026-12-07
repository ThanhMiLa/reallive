package com.reallive.streamservice.stream.service.impl;

import com.reallive.streamservice.common.exception.AppException;
import com.reallive.streamservice.common.exception.ErrorCode;
import com.reallive.streamservice.stream.adapter.redis.StreamViewerPresenceStore;
import com.reallive.streamservice.stream.adapter.redis.ViewerScanPage;
import com.reallive.streamservice.stream.configuration.CcuProperties;
import com.reallive.streamservice.stream.dto.StreamPresenceSessionSnapshot;
import com.reallive.streamservice.stream.dto.request.ViewerHeartbeatBatchRequest;
import com.reallive.streamservice.stream.entity.enums.StreamSessionStatus;
import com.reallive.streamservice.stream.repository.StreamSessionRepository;
import com.reallive.streamservice.stream.service.StreamViewerPresenceService;

import io.micrometer.core.instrument.Metrics;

import lombok.AccessLevel;
import lombok.RequiredArgsConstructor;
import lombok.experimental.FieldDefaults;
import lombok.extern.slf4j.Slf4j;

import org.springframework.stereotype.Service;
import org.springframework.transaction.support.TransactionSynchronization;
import org.springframework.transaction.support.TransactionSynchronizationManager;

import java.time.Clock;
import java.util.HashMap;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.UUID;
import java.util.concurrent.TimeUnit;

@Service
@Slf4j
@RequiredArgsConstructor
@FieldDefaults(level = AccessLevel.PRIVATE, makeFinal = true)
public class StreamViewerPresenceServiceImpl implements StreamViewerPresenceService {

    static final int MAX_EMPTY_SCAN_ROUNDS = 5;
    static final int MAX_OBSERVATIONS_PER_BATCH = 5000;

    CcuProperties properties;
    StreamViewerPresenceStore store;
    StreamSessionRepository sessions;
    Clock streamClock;

    @Override
    public void acceptBatch(ViewerHeartbeatBatchRequest batch) {
        if (!properties.isEnabled() || batch.sessions().isEmpty()) {
            return;
        }

        int totalObservations = countObservations(batch);
        if (totalObservations > MAX_OBSERVATIONS_PER_BATCH) {
            throw new AppException(ErrorCode.STREAM_REQUEST_INVALID);
        }

        long nowMs = streamClock.millis();
        Metrics.counter("ccu.heartbeat.batches.received").increment();
        Metrics.timer("ccu.heartbeat.delay")
                .record(Math.max(0L, nowMs - batch.sentAtMs()), TimeUnit.MILLISECONDS);

        long cutoffMs = nowMs - properties.getActiveWindow().toMillis();
        long maxAllowedMs = nowMs + properties.getMaxFutureSkew().toMillis();

        Map<UUID, Map<UUID, Long>> observationsBySession =
                collectValidObservations(batch, nowMs, cutoffMs, maxAllowedMs);
        if (observationsBySession.isEmpty()) {
            return;
        }

        Map<UUID, StreamPresenceSessionSnapshot> snapshots = new HashMap<>();
        for (StreamPresenceSessionSnapshot snapshot :
                sessions.findPresenceSnapshotsByIdIn(observationsBySession.keySet())) {
            snapshots.put(snapshot.id(), snapshot);
        }

        long acceptedObservations = 0L;
        for (Map.Entry<UUID, Map<UUID, Long>> entry : observationsBySession.entrySet()) {
            UUID sessionId = entry.getKey();
            StreamPresenceSessionSnapshot snapshot = snapshots.get(sessionId);
            if (snapshot == null || !isTrackableStatus(snapshot.status())) {
                continue;
            }
            Map<UUID, Long> viewers = entry.getValue();
            if (snapshot.ownerUserId() != null) {
                viewers.remove(snapshot.ownerUserId());
            }
            if (viewers.isEmpty()) {
                continue;
            }
            store.upsertBatch(sessionId, viewers);
            acceptedObservations += viewers.size();
        }

        if (acceptedObservations > 0) {
            Metrics.counter("ccu.heartbeat.observations.accepted").increment(acceptedObservations);
        }
    }

    @Override
    public Long count(UUID sessionId, StreamSessionStatus status) {
        if (status == StreamSessionStatus.READY || status == StreamSessionStatus.ENDED) {
            return 0L;
        }
        if (!properties.isEnabled()) {
            return null;
        }
        try {
            return store.count(sessionId);
        } catch (RuntimeException exception) {
            Metrics.counter("ccu.count.failures").increment();
            log.warn("CCU count unavailable: sessionId={}", sessionId);
            return null;
        }
    }

    @Override
    public ViewerScanPage scan(UUID sessionId, StreamSessionStatus status, String cursor, int count) {
        if (status == StreamSessionStatus.READY || status == StreamSessionStatus.ENDED) {
            return ViewerScanPage.closed();
        }
        if (!properties.isEnabled()) {
            throw new AppException(ErrorCode.VIEWER_PRESENCE_UNAVAILABLE);
        }
        String nextCursor = cursor;
        for (int round = 0; round < MAX_EMPTY_SCAN_ROUNDS; round++) {
            ViewerScanPage page = readScanPage(sessionId, nextCursor, count);
            if (page.status() == ViewerScanPage.Status.UNAVAILABLE) {
                Metrics.counter("ccu.viewers.failures").increment();
                log.warn("CCU viewer scan unavailable: sessionId={}", sessionId);
                throw new AppException(ErrorCode.VIEWER_PRESENCE_UNAVAILABLE);
            }
            if (page.status() == ViewerScanPage.Status.CLOSED
                    || !page.viewerIds().isEmpty()
                    || "0".equals(page.nextCursor())) {
                return page;
            }
            nextCursor = page.nextCursor();
        }
        return new ViewerScanPage(ViewerScanPage.Status.ACTIVE, nextCursor, List.of());
    }

    @Override
    public void closeAfterCommit(UUID sessionId) {
        if (!properties.isEnabled()) {
            return;
        }
        Runnable cleanup = () -> {
            try {
                store.close(sessionId);
            } catch (RuntimeException exception) {
                log.warn("CCU cleanup failed: sessionId={}", sessionId);
            }
        };
        if (TransactionSynchronizationManager.isSynchronizationActive()) {
            TransactionSynchronizationManager.registerSynchronization(
                    new TransactionSynchronization() {
                        @Override
                        public void afterCommit() {
                            cleanup.run();
                        }
                    });
        } else {
            cleanup.run();
        }
    }

    private int countObservations(ViewerHeartbeatBatchRequest batch) {
        int total = 0;
        for (ViewerHeartbeatBatchRequest.SessionHeartbeats session : batch.sessions()) {
            total += session.viewers().size();
        }
        return total;
    }

    private Map<UUID, Map<UUID, Long>> collectValidObservations(
            ViewerHeartbeatBatchRequest batch,
            long nowMs,
            long cutoffMs,
            long maxAllowedMs) {
        Map<UUID, Map<UUID, Long>> bySession = new LinkedHashMap<>();
        for (ViewerHeartbeatBatchRequest.SessionHeartbeats session : batch.sessions()) {
            Map<UUID, Long> merged = bySession.get(session.sessionId());
            for (ViewerHeartbeatBatchRequest.ViewerObservation viewer : session.viewers()) {
                long seenAtMs = viewer.seenAtMs();
                if (seenAtMs <= cutoffMs || seenAtMs > maxAllowedMs) {
                    continue;
                }
                long effectiveSeenAtMs = Math.min(seenAtMs, nowMs);
                if (merged == null) {
                    merged = new LinkedHashMap<>();
                    bySession.put(session.sessionId(), merged);
                }
                merged.merge(viewer.userId(), effectiveSeenAtMs, Math::max);
            }
        }
        return bySession;
    }

    private boolean isTrackableStatus(StreamSessionStatus status) {
        return status == StreamSessionStatus.LIVE || status == StreamSessionStatus.RECONNECTING;
    }

    private ViewerScanPage readScanPage(UUID sessionId, String cursor, int count) {
        try {
            return store.scanViewers(sessionId, cursor, count);
        } catch (AppException exception) {
            if (exception.getErrorCode() == ErrorCode.VIEWER_PRESENCE_UNAVAILABLE) {
                Metrics.counter("ccu.viewers.failures").increment();
                log.warn("CCU viewer scan unavailable: sessionId={}", sessionId);
            }
            throw exception;
        } catch (RuntimeException exception) {
            Metrics.counter("ccu.viewers.failures").increment();
            log.warn("CCU viewer scan unavailable: sessionId={}", sessionId);
            throw new AppException(ErrorCode.VIEWER_PRESENCE_UNAVAILABLE);
        }
    }
}
