package com.reallive.streamservice.stream.service.impl;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertTrue;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.ArgumentMatchers.anyInt;
import static org.mockito.ArgumentMatchers.eq;
import static org.mockito.Mockito.doNothing;
import static org.mockito.Mockito.doThrow;
import static org.mockito.Mockito.inOrder;
import static org.mockito.Mockito.mock;
import static org.mockito.Mockito.never;
import static org.mockito.Mockito.verify;
import static org.mockito.Mockito.verifyNoInteractions;
import static org.mockito.Mockito.when;

import com.reallive.streamservice.common.configuration.MediaControlProperties;
import com.reallive.streamservice.common.exception.AppException;
import com.reallive.streamservice.common.exception.ErrorCode;
import com.reallive.streamservice.stream.adapter.media.MediaServerAdapter;
import com.reallive.streamservice.stream.adapter.media.dto.MediaPage;
import com.reallive.streamservice.stream.adapter.media.dto.MediaPathConfiguration;
import com.reallive.streamservice.stream.adapter.media.dto.MediaPathStatus;
import com.reallive.streamservice.stream.configuration.MediaReconciliationProperties;
import com.reallive.streamservice.stream.dto.LiveSessionReconciliationSnapshot;
import com.reallive.streamservice.stream.dto.MediaEventOutcome;
import com.reallive.streamservice.stream.dto.MediaIngestEventCommand;
import com.reallive.streamservice.stream.dto.ReconciliationSummary;
import com.reallive.streamservice.stream.dto.response.MediaEventResponse;
import com.reallive.streamservice.stream.entity.StreamSessionEntity;
import com.reallive.streamservice.stream.entity.enums.MediaSourceType;
import com.reallive.streamservice.stream.entity.enums.StreamSessionStatus;
import com.reallive.streamservice.stream.repository.ChannelStreamConfigRepository;
import com.reallive.streamservice.stream.repository.StreamSessionRepository;
import com.reallive.streamservice.stream.service.StreamMediaLifecycleService;

import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.mockito.ArgumentCaptor;
import org.mockito.InOrder;
import org.springframework.transaction.PlatformTransactionManager;
import org.springframework.transaction.TransactionDefinition;
import org.springframework.transaction.TransactionStatus;
import org.springframework.transaction.support.SimpleTransactionStatus;

import java.time.Clock;
import java.time.Duration;
import java.time.Instant;
import java.time.LocalDateTime;
import java.time.ZoneId;
import java.time.ZoneOffset;
import java.util.ArrayList;
import java.util.Collection;
import java.util.List;
import java.util.Optional;
import java.util.Set;
import java.util.UUID;

class StreamMediaReconciliationServiceTest {

    private static final Instant BASE = Instant.parse("2026-12-08T10:00:00Z");

    private MediaServerAdapter media;
    private MediaControlProperties mediaControlProperties;
    private MediaReconciliationProperties properties;
    private StreamSessionRepository sessions;
    private ChannelStreamConfigRepository configs;
    private StreamMediaLifecycleService lifecycleService;
    private MutableClock clock;
    private StreamMediaReconciliationServiceImpl reconciler;

    @BeforeEach
    void setUp() {
        media = mock(MediaServerAdapter.class);
        mediaControlProperties = new MediaControlProperties();
        properties = new MediaReconciliationProperties();
        sessions = mock(StreamSessionRepository.class);
        configs = mock(ChannelStreamConfigRepository.class);
        lifecycleService = mock(StreamMediaLifecycleService.class);
        clock = new MutableClock(BASE);
        PlatformTransactionManager txManager =
                new PlatformTransactionManager() {
                    @Override
                    public TransactionStatus getTransaction(TransactionDefinition definition) {
                        return new SimpleTransactionStatus();
                    }

                    @Override
                    public void commit(TransactionStatus status) {}

                    @Override
                    public void rollback(TransactionStatus status) {}
                };

        reconciler =
                new StreamMediaReconciliationServiceImpl(
                        media,
                        mediaControlProperties,
                        properties,
                        sessions,
                        configs,
                        lifecycleService,
                        txManager,
                        clock);

        when(media.listPaths(anyInt(), anyInt())).thenReturn(new MediaPage<>(0, 0, List.of()));
        when(media.listConfigurations(anyInt(), anyInt()))
                .thenReturn(new MediaPage<>(0, 0, List.of()));
        when(sessions.findLiveReconciliationSnapshots()).thenReturn(List.of());
    }

    @Test
    void periodicPassRequiresTwoObservationsAndElapsedGraceBeforeRecoveringOnline() {
        UUID ingestKeyId = UUID.randomUUID();
        UUID sourceId = UUID.randomUUID();
        UUID sessionId = UUID.randomUUID();
        when(media.listPaths(0, 100))
                .thenReturn(
                        new MediaPage<>(
                                1,
                                1,
                                List.of(
                                        new MediaPathStatus(
                                                "ingest/" + ingestKeyId,
                                                true,
                                                sourceId,
                                                MediaSourceType.RTMP_CONN))));
        when(configs.findActiveIngestKeyIdsIn(any())).thenReturn(Set.of(ingestKeyId));
        when(lifecycleService.reconcileOnline(any(), any(), any()))
                .thenReturn(
                        new MediaEventResponse(
                                sessionId,
                                null,
                                MediaEventOutcome.APPLIED,
                                StreamSessionStatus.LIVE));

        ReconciliationSummary first = reconciler.reconcilePeriodic();
        assertEquals(0, first.onlineApplied());
        assertEquals(1, first.trackedDrifts());
        verifyNoInteractions(lifecycleService);

        clock.plusSeconds(5);
        ReconciliationSummary tooEarly = reconciler.reconcilePeriodic();
        assertEquals(0, tooEarly.onlineApplied());
        assertEquals(1, tooEarly.trackedDrifts());
        verifyNoInteractions(lifecycleService);

        clock.plusSeconds(10);
        ReconciliationSummary confirmed = reconciler.reconcilePeriodic();
        assertEquals(1, confirmed.onlineApplied());
        assertEquals(0, confirmed.trackedDrifts());

        ArgumentCaptor<MediaIngestEventCommand> commandCaptor =
                ArgumentCaptor.forClass(MediaIngestEventCommand.class);
        verify(lifecycleService)
                .reconcileOnline(
                        commandCaptor.capture(),
                        eq("Reconciler recovered missing online event"),
                        eq("Reconciler recovered missing reconnect event"));
        MediaIngestEventCommand cmd = commandCaptor.getValue();
        assertEquals(ingestKeyId, cmd.ingestKeyId());
        assertEquals(sourceId, cmd.mediaSourceId());
        assertEquals(MediaSourceType.RTMP_CONN, cmd.mediaSourceType());
        assertNull(cmd.mediaEventId());
        assertEquals(LocalDateTime.ofInstant(BASE, ZoneOffset.UTC), cmd.occurredAt());
    }

    @Test
    void clearsObservationWhenDriftResolvesOrSourceChangesBetweenSweeps() {
        UUID ingestKeyId = UUID.randomUUID();
        UUID firstSource = UUID.randomUUID();
        UUID secondSource = UUID.randomUUID();
        when(configs.findActiveIngestKeyIdsIn(any())).thenReturn(Set.of(ingestKeyId));

        when(media.listPaths(0, 100))
                .thenReturn(
                        new MediaPage<>(
                                1,
                                1,
                                List.of(
                                        new MediaPathStatus(
                                                "ingest/" + ingestKeyId,
                                                true,
                                                firstSource,
                                                MediaSourceType.RTMP_CONN))));
        assertEquals(1, reconciler.reconcilePeriodic().trackedDrifts());

        clock.plusSeconds(15);
        when(media.listPaths(0, 100))
                .thenReturn(
                        new MediaPage<>(
                                1,
                                1,
                                List.of(
                                        new MediaPathStatus(
                                                "ingest/" + ingestKeyId,
                                                true,
                                                secondSource,
                                                MediaSourceType.RTMP_CONN))));
        ReconciliationSummary replaced = reconciler.reconcilePeriodic();
        assertEquals(0, replaced.onlineApplied());
        assertEquals(1, replaced.trackedDrifts());
        verifyNoInteractions(lifecycleService);

        clock.plusSeconds(15);
        when(media.listPaths(0, 100)).thenReturn(new MediaPage<>(0, 0, List.of()));
        ReconciliationSummary cleared = reconciler.reconcilePeriodic();
        assertEquals(0, cleared.trackedDrifts());
        verifyNoInteractions(lifecycleService);
    }

    @Test
    void executesOfflineBeforeOnlineWhenLiveSessionSwitchedSource() {
        UUID sessionId = UUID.randomUUID();
        UUID channelId = UUID.randomUUID();
        UUID ingestKeyId = UUID.randomUUID();
        UUID oldSource = UUID.randomUUID();
        UUID newSource = UUID.randomUUID();

        when(sessions.findLiveReconciliationSnapshots())
                .thenReturn(
                        List.of(
                                new LiveSessionReconciliationSnapshot(
                                        sessionId,
                                        channelId,
                                        ingestKeyId,
                                        oldSource,
                                        MediaSourceType.RTMP_CONN)));
        when(media.listPaths(0, 100))
                .thenReturn(
                        new MediaPage<>(
                                2,
                                1,
                                List.of(
                                        new MediaPathStatus(
                                                "ingest/" + ingestKeyId,
                                                true,
                                                newSource,
                                                MediaSourceType.RTMPS_CONN),
                                        new MediaPathStatus(
                                                "live/" + sessionId,
                                                true,
                                                null,
                                                MediaSourceType.RTMP_SOURCE))));
        when(configs.findActiveIngestKeyIdsIn(any())).thenReturn(Set.of(ingestKeyId));
        when(lifecycleService.reconcileOffline(any(), any()))
                .thenReturn(
                        new MediaEventResponse(
                                sessionId,
                                null,
                                MediaEventOutcome.APPLIED,
                                StreamSessionStatus.RECONNECTING));
        when(lifecycleService.reconcileOnline(any(), any(), any()))
                .thenReturn(
                        new MediaEventResponse(
                                sessionId,
                                null,
                                MediaEventOutcome.APPLIED,
                                StreamSessionStatus.LIVE));

        assertEquals(2, reconciler.reconcilePeriodic().trackedDrifts());
        clock.plusSeconds(15);

        ReconciliationSummary summary = reconciler.reconcilePeriodic();
        assertEquals(1, summary.offlineApplied());
        assertEquals(1, summary.onlineApplied());
        assertEquals(0, summary.trackedDrifts());

        InOrder order = inOrder(lifecycleService);
        order.verify(lifecycleService)
                .reconcileOffline(
                        eq(
                                new MediaIngestEventCommand(
                                        ingestKeyId,
                                        oldSource,
                                        MediaSourceType.RTMP_CONN,
                                        null,
                                        LocalDateTime.ofInstant(BASE, ZoneOffset.UTC))),
                        eq("Reconciler recovered missing offline event"));
        order.verify(lifecycleService)
                .reconcileOnline(
                        eq(
                                new MediaIngestEventCommand(
                                        ingestKeyId,
                                        newSource,
                                        MediaSourceType.RTMPS_CONN,
                                        null,
                                        LocalDateTime.ofInstant(BASE, ZoneOffset.UTC))),
                        eq("Reconciler recovered missing online event"),
                        eq("Reconciler recovered missing reconnect event"));
    }

    @Test
    void mediaRestartModeTransitionsMissingOfflineImmediatelyWhileKeepingGraceForOnlineAndOrphan() {
        UUID liveSessionId = UUID.randomUUID();
        UUID channelId = UUID.randomUUID();
        UUID liveKey = UUID.randomUUID();
        UUID oldSource = UUID.randomUUID();
        UUID newKey = UUID.randomUUID();
        UUID newSource = UUID.randomUUID();
        UUID orphanSessionId = UUID.randomUUID();

        when(sessions.findLiveReconciliationSnapshots())
                .thenReturn(
                        List.of(
                                new LiveSessionReconciliationSnapshot(
                                        liveSessionId,
                                        channelId,
                                        liveKey,
                                        oldSource,
                                        MediaSourceType.RTMP_CONN)));
        when(media.listPaths(0, 100))
                .thenReturn(
                        new MediaPage<>(
                                1,
                                1,
                                List.of(
                                        new MediaPathStatus(
                                                "ingest/" + newKey,
                                                true,
                                                newSource,
                                                MediaSourceType.RTMP_CONN))));
        when(media.listConfigurations(0, 100))
                .thenReturn(
                        new MediaPage<>(
                                1,
                                1,
                                List.of(
                                        new MediaPathConfiguration(
                                                "live/" + orphanSessionId,
                                                "rtmp://127.0.0.1:1935/ingest/" + newKey,
                                                true))));
        when(configs.findActiveIngestKeyIdsIn(any())).thenReturn(Set.of(newKey));
        when(lifecycleService.reconcileOffline(any(), any()))
                .thenReturn(
                        new MediaEventResponse(
                                liveSessionId,
                                null,
                                MediaEventOutcome.APPLIED,
                                StreamSessionStatus.RECONNECTING));

        ReconciliationSummary summary = reconciler.reconcileAfterMediaRestart();
        assertFalse(summary.aborted());
        assertEquals(1, summary.offlineApplied());
        assertEquals(0, summary.onlineApplied());
        assertEquals(0, summary.orphanPlaybacksDeleted());
        assertEquals(2, summary.trackedDrifts());
        assertFalse(summary.hasMoreRestartOffline());

        verify(lifecycleService)
                .reconcileOffline(
                        eq(
                                new MediaIngestEventCommand(
                                        liveKey,
                                        oldSource,
                                        MediaSourceType.RTMP_CONN,
                                        null,
                                        LocalDateTime.ofInstant(BASE, ZoneOffset.UTC))),
                        eq("Media server restarted without offline event"));
        verify(lifecycleService, never()).reconcileOnline(any(), any(), any());
        verify(media, never()).deletePlaybackPath(any());
    }

    @Test
    void paginatesMultiPageResponsesAndAbortsSafelyWhenPageLimitExceededOrUnavailable() {
        properties.setPageSize(1);
        properties.setMaxPages(3);
        UUID key1 = UUID.randomUUID();
        UUID key2 = UUID.randomUUID();
        when(configs.findActiveIngestKeyIdsIn(any())).thenReturn(Set.of(key1, key2));
        when(media.listPaths(0, 1))
                .thenReturn(
                        new MediaPage<>(
                                2,
                                2,
                                List.of(
                                        new MediaPathStatus(
                                                "ingest/" + key1,
                                                true,
                                                UUID.randomUUID(),
                                                MediaSourceType.RTMP_CONN))));
        when(media.listPaths(1, 1))
                .thenReturn(
                        new MediaPage<>(
                                2,
                                2,
                                List.of(
                                        new MediaPathStatus(
                                                "ingest/" + key2,
                                                true,
                                                UUID.randomUUID(),
                                                MediaSourceType.RTMP_CONN))));

        assertEquals(2, reconciler.reconcilePeriodic().trackedDrifts());

        when(media.listPaths(0, 1))
                .thenReturn(new MediaPage<>(10, 4, List.of()));
        ReconciliationSummary tooManyPages = reconciler.reconcilePeriodic();
        assertTrue(tooManyPages.aborted());
        assertEquals(0, tooManyPages.trackedDrifts());

        when(media.listPaths(0, 1))
                .thenThrow(new AppException(ErrorCode.MEDIA_SERVER_UNAVAILABLE));
        ReconciliationSummary unavailable = reconciler.reconcilePeriodic();
        assertTrue(unavailable.aborted());
        assertEquals(0, unavailable.trackedDrifts());
        verifyNoInteractions(lifecycleService);
    }

    @Test
    void stopsMidPassOnMediaUnavailableButContinuesOnNonMediaFailure() {
        UUID key1 = UUID.randomUUID();
        UUID key2 = UUID.randomUUID();
        UUID key3 = UUID.randomUUID();
        List<UUID> sorted = new ArrayList<>(List.of(key1, key2, key3));
        sorted.sort(UUID::compareTo);
        UUID firstKey = sorted.get(0);
        UUID secondKey = sorted.get(1);
        UUID thirdKey = sorted.get(2);

        when(media.listPaths(0, 100))
                .thenReturn(
                        new MediaPage<>(
                                3,
                                1,
                                List.of(
                                        new MediaPathStatus(
                                                "ingest/" + firstKey,
                                                true,
                                                UUID.randomUUID(),
                                                MediaSourceType.RTMP_CONN),
                                        new MediaPathStatus(
                                                "ingest/" + secondKey,
                                                true,
                                                UUID.randomUUID(),
                                                MediaSourceType.RTMP_CONN),
                                        new MediaPathStatus(
                                                "ingest/" + thirdKey,
                                                true,
                                                UUID.randomUUID(),
                                                MediaSourceType.RTMP_CONN))));
        when(configs.findActiveIngestKeyIdsIn(any())).thenReturn(Set.of(firstKey, secondKey, thirdKey));

        reconciler.reconcilePeriodic();
        clock.plusSeconds(15);

        doThrow(new AppException(ErrorCode.STREAM_DATA_UNAVAILABLE))
                .when(lifecycleService)
                .reconcileOnline(argWithKey(firstKey), any(), any());
        doThrow(new AppException(ErrorCode.MEDIA_SERVER_UNAVAILABLE))
                .when(lifecycleService)
                .reconcileOnline(argWithKey(secondKey), any(), any());

        ReconciliationSummary summary = reconciler.reconcilePeriodic();
        assertTrue(summary.aborted());
        assertEquals(1, summary.failedActions());
        assertEquals(3, summary.trackedDrifts());
        verify(lifecycleService, never()).reconcileOnline(argWithKey(thirdKey), any(), any());
    }

    @Test
    void enforcesMaxActionsPerPassAndSetsRestartContinuationOnlyOnProgress() {
        properties.setMaxActionsPerPass(1);
        UUID session1 = UUID.randomUUID();
        UUID session2 = UUID.randomUUID();
        UUID key1 = UUID.randomUUID();
        UUID key2 = UUID.randomUUID();
        when(sessions.findLiveReconciliationSnapshots())
                .thenReturn(
                        List.of(
                                new LiveSessionReconciliationSnapshot(
                                        session1,
                                        UUID.randomUUID(),
                                        key1,
                                        UUID.randomUUID(),
                                        MediaSourceType.RTMP_CONN),
                                new LiveSessionReconciliationSnapshot(
                                        session2,
                                        UUID.randomUUID(),
                                        key2,
                                        UUID.randomUUID(),
                                        MediaSourceType.RTMP_CONN)));
        when(lifecycleService.reconcileOffline(any(), any()))
                .thenThrow(new RuntimeException("transient failure"))
                .thenReturn(
                        new MediaEventResponse(
                                session1,
                                null,
                                MediaEventOutcome.APPLIED,
                                StreamSessionStatus.RECONNECTING));

        ReconciliationSummary failedPass = reconciler.reconcileAfterMediaRestart();
        assertEquals(0, failedPass.offlineApplied());
        assertEquals(1, failedPass.failedActions());
        assertFalse(failedPass.hasMoreRestartOffline());

        ReconciliationSummary progressingPass = reconciler.reconcileAfterMediaRestart();
        assertEquals(1, progressingPass.offlineApplied());
        assertEquals(1, progressingPass.trackedDrifts());
        assertTrue(progressingPass.hasMoreRestartOffline());
    }

    @Test
    void deletesOrphanPlaybackPathsAfterGraceUnlessSessionBecameLiveUnderLock() {
        UUID orphanNoRow = UUID.randomUUID();
        UUID orphanEnded = UUID.randomUUID();
        UUID becameLive = UUID.randomUUID();
        UUID endedChannel = UUID.randomUUID();
        UUID liveChannel = UUID.randomUUID();

        when(media.listPaths(0, 100))
                .thenReturn(
                        new MediaPage<>(
                                2,
                                1,
                                List.of(
                                        new MediaPathStatus(
                                                "live/" + orphanNoRow,
                                                false,
                                                null,
                                                null),
                                        new MediaPathStatus("invalid-path", true, null, null))));
        when(media.listConfigurations(0, 100))
                .thenReturn(
                        new MediaPage<>(
                                2,
                                1,
                                List.of(
                                        new MediaPathConfiguration(
                                                "live/" + orphanEnded, "rtmp://...", true),
                                        new MediaPathConfiguration(
                                                "live/" + becameLive, "rtmp://...", true))));
        when(sessions.findChannelIdById(orphanNoRow)).thenReturn(Optional.empty());
        when(sessions.findChannelIdById(orphanEnded)).thenReturn(Optional.of(endedChannel));
        when(sessions.findChannelIdById(becameLive)).thenReturn(Optional.of(liveChannel));
        when(sessions.findByIdForUpdate(orphanEnded))
                .thenReturn(
                        Optional.of(
                                StreamSessionEntity.builder()
                                        .id(orphanEnded)
                                        .status(StreamSessionStatus.ENDED)
                                        .build()));
        when(sessions.findByIdForUpdate(becameLive))
                .thenReturn(
                        Optional.of(
                                StreamSessionEntity.builder()
                                        .id(becameLive)
                                        .status(StreamSessionStatus.LIVE)
                                        .build()));
        doNothing().when(media).deletePlaybackPath(any());

        reconciler.reconcilePeriodic();
        clock.plusSeconds(15);
        assertEquals(0, reconciler.reconcilePeriodic().orphanPlaybacksDeleted());
        verify(media, never()).deletePlaybackPath(any());

        clock.plusSeconds(15);
        ReconciliationSummary cleaned = reconciler.reconcilePeriodic();
        assertEquals(2, cleaned.orphanPlaybacksDeleted());
        assertEquals(0, cleaned.trackedDrifts());
        verify(media).deletePlaybackPath(orphanNoRow);
        verify(media).deletePlaybackPath(orphanEnded);
        verify(media, never()).deletePlaybackPath(becameLive);

        InOrder lockOrder = inOrder(configs, sessions, media);
        lockOrder.verify(configs).findByIdForUpdate(endedChannel);
        lockOrder.verify(sessions).findByIdForUpdate(orphanEnded);
        lockOrder.verify(media).deletePlaybackPath(orphanEnded);
    }

    @Test
    void ignoresNonActiveIngestKeysAndDoesNotDeleteRecoveredLivePlaybackInSamePass() {
        UUID inactiveKey = UUID.randomUUID();
        UUID activeKey = UUID.randomUUID();
        UUID sourceId = UUID.randomUUID();
        UUID recoveredSessionId = UUID.randomUUID();

        when(media.listPaths(0, 100))
                .thenReturn(
                        new MediaPage<>(
                                2,
                                1,
                                List.of(
                                        new MediaPathStatus(
                                                "ingest/" + inactiveKey,
                                                true,
                                                UUID.randomUUID(),
                                                MediaSourceType.RTMP_CONN),
                                        new MediaPathStatus(
                                                "ingest/" + activeKey,
                                                true,
                                                sourceId,
                                                MediaSourceType.RTMP_CONN))));
        when(media.listConfigurations(0, 100))
                .thenReturn(
                        new MediaPage<>(
                                1,
                                1,
                                List.of(
                                        new MediaPathConfiguration(
                                                "live/" + recoveredSessionId,
                                                "rtmp://...",
                                                true))));
        when(configs.findActiveIngestKeyIdsIn(any())).thenReturn(Set.of(activeKey));
        when(lifecycleService.reconcileOnline(any(), any(), any()))
                .thenReturn(
                        new MediaEventResponse(
                                recoveredSessionId,
                                null,
                                MediaEventOutcome.APPLIED,
                                StreamSessionStatus.LIVE));

        reconciler.reconcilePeriodic();
        clock.plusSeconds(30);
        ReconciliationSummary summary = reconciler.reconcilePeriodic();

        assertEquals(1, summary.onlineApplied());
        assertEquals(0, summary.orphanPlaybacksDeleted());
        assertEquals(0, summary.trackedDrifts());
        verify(lifecycleService, never()).reconcileOnline(argWithKey(inactiveKey), any(), any());
        verify(media, never()).deletePlaybackPath(recoveredSessionId);
    }

    private MediaIngestEventCommand argWithKey(UUID ingestKeyId) {
        return org.mockito.ArgumentMatchers.argThat(
                command -> command != null && ingestKeyId.equals(command.ingestKeyId()));
    }

    private static final class MutableClock extends Clock {

        private Instant current;

        private MutableClock(Instant initial) {
            this.current = initial;
        }

        void plusSeconds(long seconds) {
            this.current = this.current.plusSeconds(seconds);
        }

        @Override
        public ZoneId getZone() {
            return ZoneOffset.UTC;
        }

        @Override
        public Clock withZone(ZoneId zone) {
            return this;
        }

        @Override
        public Instant instant() {
            return current;
        }
    }
}
