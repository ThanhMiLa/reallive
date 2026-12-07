package com.reallive.streamservice.stream.service;

import com.reallive.streamservice.common.exception.AppException;
import com.reallive.streamservice.common.exception.ErrorCode;
import com.reallive.streamservice.stream.adapter.redis.StreamViewerPresenceStore;
import com.reallive.streamservice.stream.adapter.redis.ViewerScanPage;
import com.reallive.streamservice.stream.configuration.CcuProperties;
import com.reallive.streamservice.stream.dto.StreamPresenceSessionSnapshot;
import com.reallive.streamservice.stream.dto.request.ViewerHeartbeatBatchRequest;
import com.reallive.streamservice.stream.dto.request.ViewerHeartbeatBatchRequest.SessionHeartbeats;
import com.reallive.streamservice.stream.dto.request.ViewerHeartbeatBatchRequest.ViewerObservation;
import com.reallive.streamservice.stream.entity.enums.StreamSessionStatus;
import com.reallive.streamservice.stream.repository.StreamSessionRepository;
import com.reallive.streamservice.stream.service.impl.StreamViewerPresenceServiceImpl;

import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.springframework.transaction.support.TransactionSynchronizationManager;

import java.time.Clock;
import java.time.Duration;
import java.time.Instant;
import java.time.ZoneOffset;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.UUID;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.ArgumentMatchers.eq;
import static org.mockito.Mockito.mock;
import static org.mockito.Mockito.never;
import static org.mockito.Mockito.verify;
import static org.mockito.Mockito.verifyNoInteractions;
import static org.mockito.Mockito.when;

class StreamViewerPresenceServiceTest {

    final Instant now = Instant.parse("2026-12-07T12:00:00Z");
    final long nowMs = now.toEpochMilli();
    final UUID liveSession = UUID.randomUUID();
    final UUID reconnectingSession = UUID.randomUUID();
    final UUID readySession = UUID.randomUUID();
    final UUID endedSession = UUID.randomUUID();
    final UUID unknownSession = UUID.randomUUID();
    final UUID owner = UUID.randomUUID();
    final UUID viewerA = UUID.randomUUID();
    final UUID viewerB = UUID.randomUUID();

    final CcuProperties properties = new CcuProperties();
    final StreamViewerPresenceStore store = mock(StreamViewerPresenceStore.class);
    final StreamSessionRepository sessions = mock(StreamSessionRepository.class);
    final StreamViewerPresenceService service =
            new StreamViewerPresenceServiceImpl(
                    properties, store, sessions, Clock.fixed(now, ZoneOffset.UTC));

    @BeforeEach
    void setUp() {
        properties.setEnabled(true);
        properties.setActiveWindow(Duration.ofSeconds(30));
        properties.setKeySafetyTtl(Duration.ofSeconds(120));
        properties.setClosedRetention(Duration.ofMinutes(10));
        properties.setMaxFutureSkew(Duration.ofSeconds(5));
    }

    @Test
    void batchesSingleDbLookupFiltersStatusesExcludesOwnerAndMergesDuplicates() {
        when(sessions.findPresenceSnapshotsByIdIn(any()))
                .thenReturn(
                        List.of(
                                new StreamPresenceSessionSnapshot(
                                        liveSession, owner, StreamSessionStatus.LIVE),
                                new StreamPresenceSessionSnapshot(
                                        reconnectingSession,
                                        owner,
                                        StreamSessionStatus.RECONNECTING),
                                new StreamPresenceSessionSnapshot(
                                        readySession, owner, StreamSessionStatus.READY),
                                new StreamPresenceSessionSnapshot(
                                        endedSession, owner, StreamSessionStatus.ENDED)));

        var batch =
                new ViewerHeartbeatBatchRequest(
                        nowMs,
                        List.of(
                                new SessionHeartbeats(
                                        liveSession,
                                        List.of(
                                                new ViewerObservation(owner, nowMs),
                                                new ViewerObservation(viewerA, nowMs - 5_000),
                                                new ViewerObservation(viewerA, nowMs - 1_000),
                                                new ViewerObservation(viewerB, nowMs + 3_000))),
                                new SessionHeartbeats(
                                        reconnectingSession,
                                        List.of(new ViewerObservation(viewerA, nowMs - 2_000))),
                                new SessionHeartbeats(
                                        readySession,
                                        List.of(new ViewerObservation(viewerA, nowMs))),
                                new SessionHeartbeats(
                                        endedSession,
                                        List.of(new ViewerObservation(viewerA, nowMs))),
                                new SessionHeartbeats(
                                        unknownSession,
                                        List.of(new ViewerObservation(viewerA, nowMs)))));

        service.acceptBatch(batch);

        verify(sessions)
                .findPresenceSnapshotsByIdIn(
                        Set.of(
                                liveSession,
                                reconnectingSession,
                                readySession,
                                endedSession,
                                unknownSession));
        // viewerA keeps max timestamp (nowMs - 1_000), viewerB within +5s skew is clamped to nowMs,
        // owner is excluded.
        verify(store).upsertBatch(liveSession, Map.of(viewerA, nowMs - 1_000, viewerB, nowMs));
        verify(store).upsertBatch(reconnectingSession, Map.of(viewerA, nowMs - 2_000));
        verify(store, never()).upsertBatch(eq(readySession), any());
        verify(store, never()).upsertBatch(eq(endedSession), any());
        verify(store, never()).upsertBatch(eq(unknownSession), any());
    }

    @Test
    void ignoresExpiredAndExcessivelyFutureObservationsWithoutQueryingDb() {
        var batch =
                new ViewerHeartbeatBatchRequest(
                        nowMs,
                        List.of(
                                new SessionHeartbeats(
                                        liveSession,
                                        List.of(
                                                new ViewerObservation(viewerA, nowMs - 30_000),
                                                new ViewerObservation(viewerB, nowMs + 5_001)))));

        service.acceptBatch(batch);

        verifyNoInteractions(sessions, store);
    }

    @Test
    void rejectsOversizedTotalObservationCount() {
        List<ViewerObservation> viewers = new ArrayList<>();
        for (int i = 0; i < 2000; i++) {
            viewers.add(new ViewerObservation(UUID.randomUUID(), nowMs));
        }
        var batch =
                new ViewerHeartbeatBatchRequest(
                        nowMs,
                        List.of(
                                new SessionHeartbeats(UUID.randomUUID(), viewers),
                                new SessionHeartbeats(UUID.randomUUID(), viewers),
                                new SessionHeartbeats(UUID.randomUUID(), viewers)));

        AppException ex =
                assertThrows(AppException.class, () -> service.acceptBatch(batch));
        assertEquals(ErrorCode.STREAM_REQUEST_INVALID, ex.getErrorCode());
        verifyNoInteractions(sessions, store);
    }

    @Test
    void disabledPresenceNoOpsBatchReturnsNullCountAndThrowsOnScan() {
        properties.setEnabled(false);

        service.acceptBatch(
                new ViewerHeartbeatBatchRequest(
                        nowMs,
                        List.of(
                                new SessionHeartbeats(
                                        liveSession,
                                        List.of(new ViewerObservation(viewerA, nowMs))))));
        assertNull(service.count(liveSession, StreamSessionStatus.LIVE));
        assertEquals(0L, service.count(readySession, StreamSessionStatus.READY));
        assertEquals(0L, service.count(endedSession, StreamSessionStatus.ENDED));
        AppException scanError =
                assertThrows(
                        AppException.class,
                        () -> service.scan(liveSession, StreamSessionStatus.LIVE, "0", 50));
        assertEquals(ErrorCode.VIEWER_PRESENCE_UNAVAILABLE, scanError.getErrorCode());
        service.closeAfterCommit(liveSession);

        verifyNoInteractions(sessions, store);
    }

    @Test
    void countReturnsNullWhenStoreFailsAndZeroForInactiveSessions() {
        when(store.count(liveSession))
                .thenThrow(new AppException(ErrorCode.VIEWER_PRESENCE_UNAVAILABLE));

        assertNull(service.count(liveSession, StreamSessionStatus.LIVE));
        assertEquals(0L, service.count(readySession, StreamSessionStatus.READY));
        assertEquals(0L, service.count(endedSession, StreamSessionStatus.ENDED));
    }

    @Test
    void scanSkipsEmptyBucketsUpToBoundAndReturnsClosedForInactiveSessions() {
        assertEquals(
                ViewerScanPage.Status.CLOSED,
                service.scan(endedSession, StreamSessionStatus.ENDED, "0", 50).status());

        when(store.scanViewers(liveSession, "0", 10))
                .thenReturn(new ViewerScanPage(ViewerScanPage.Status.ACTIVE, "12", List.of()));
        when(store.scanViewers(liveSession, "12", 10))
                .thenReturn(
                        new ViewerScanPage(ViewerScanPage.Status.ACTIVE, "0", List.of(viewerA)));

        ViewerScanPage page = service.scan(liveSession, StreamSessionStatus.LIVE, "0", 10);
        assertEquals(ViewerScanPage.Status.ACTIVE, page.status());
        assertEquals("0", page.nextCursor());
        assertEquals(List.of(viewerA), page.viewerIds());
    }

    @Test
    void closeAfterCommitRunsAfterTransactionCommit() {
        TransactionSynchronizationManager.initSynchronization();
        try {
            service.closeAfterCommit(liveSession);
            verifyNoInteractions(store);

            for (var sync : TransactionSynchronizationManager.getSynchronizations()) {
                sync.afterCommit();
            }
            verify(store).close(liveSession);
        } finally {
            TransactionSynchronizationManager.clearSynchronization();
        }
    }
}
