package com.reallive.streamservice.stream.service;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertTrue;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.ArgumentMatchers.anyInt;
import static org.mockito.ArgumentMatchers.eq;
import static org.mockito.Mockito.doAnswer;
import static org.mockito.Mockito.when;

import com.reallive.streamservice.common.exception.AppException;
import com.reallive.streamservice.common.exception.ErrorCode;
import com.reallive.streamservice.stream.PostgresIntegrationTestSupport;
import com.reallive.streamservice.stream.adapter.media.MediaServerAdapter;
import com.reallive.streamservice.stream.adapter.media.dto.MediaPage;
import com.reallive.streamservice.stream.adapter.media.dto.MediaPathConfiguration;
import com.reallive.streamservice.stream.adapter.media.dto.MediaPathStatus;
import com.reallive.streamservice.stream.dto.MediaEventOutcome;
import com.reallive.streamservice.stream.dto.MediaIngestEventCommand;
import com.reallive.streamservice.stream.dto.ReconciliationSummary;
import com.reallive.streamservice.stream.dto.StreamPublishContext;
import com.reallive.streamservice.stream.dto.request.SaveStreamSetupRequest;
import com.reallive.streamservice.stream.entity.StreamSessionEntity;
import com.reallive.streamservice.stream.entity.StreamStatusHistoryEntity;
import com.reallive.streamservice.stream.entity.enums.ChannelStreamConfigStatus;
import com.reallive.streamservice.stream.entity.enums.MediaPathState;
import com.reallive.streamservice.stream.entity.enums.MediaSourceType;
import com.reallive.streamservice.stream.entity.enums.StreamSessionStatus;
import com.reallive.streamservice.stream.repository.ChannelStreamConfigRepository;
import com.reallive.streamservice.stream.repository.StreamSessionRepository;
import com.reallive.streamservice.stream.repository.StreamStatusHistoryRepository;

import org.junit.jupiter.api.AfterAll;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.autoconfigure.ImportAutoConfiguration;
import org.springframework.boot.flyway.autoconfigure.FlywayAutoConfiguration;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.boot.test.context.TestConfiguration;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Primary;
import org.springframework.test.context.ActiveProfiles;
import org.springframework.test.context.DynamicPropertyRegistry;
import org.springframework.test.context.DynamicPropertySource;
import org.springframework.test.context.bean.override.mockito.MockitoBean;
import org.springframework.transaction.support.TransactionSynchronizationManager;

import java.sql.SQLException;
import java.time.Clock;
import java.time.Instant;
import java.time.ZoneId;
import java.time.ZoneOffset;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.Optional;
import java.util.Set;
import java.util.UUID;
import java.util.concurrent.ConcurrentHashMap;

@SpringBootTest
@ImportAutoConfiguration(FlywayAutoConfiguration.class)
@ActiveProfiles("test")
class StreamMediaReconciliationPostgresTest extends PostgresIntegrationTestSupport {

    private static final String SCHEMA = newSchema();
    private static final Instant BASE = Instant.parse("2026-12-08T11:00:00Z");

    @Autowired private StreamSetupService setupService;
    @Autowired private StreamIngestRecoveryService recoveryService;
    @Autowired private StreamMediaLifecycleService lifecycleService;
    @Autowired private StreamMediaReconciliationService reconciliationService;
    @Autowired private ChannelStreamConfigRepository configs;
    @Autowired private StreamSessionRepository sessions;
    @Autowired private StreamStatusHistoryRepository history;
    @Autowired private MutableClock clock;
    @MockitoBean private StreamEligibilityService eligibility;
    @MockitoBean private MediaServerAdapter media;

    private final Set<UUID> configuredIngests = ConcurrentHashMap.newKeySet();
    private final Set<UUID> activePlaybacks = ConcurrentHashMap.newKeySet();
    private final Map<UUID, MediaPathStatus> activeIngestSources = new ConcurrentHashMap<>();

    @DynamicPropertySource
    static void database(DynamicPropertyRegistry registry) {
        configureDatabase(registry, SCHEMA);
    }

    @AfterAll
    static void cleanup() throws SQLException {
        dropSchema(SCHEMA);
    }

    @BeforeEach
    void defaults() {
        history.deleteAll();
        sessions.deleteAll();
        configs.deleteAll();
        clock.now = BASE;
        configuredIngests.clear();
        activePlaybacks.clear();
        activeIngestSources.clear();

        doAnswer(
                        call -> {
                            configuredIngests.add(call.getArgument(0));
                            return null;
                        })
                .when(media)
                .ensureIngestPath(any());

        doAnswer(
                        call -> {
                            UUID id = call.getArgument(0);
                            configuredIngests.remove(id);
                            activeIngestSources.remove(id);
                            return null;
                        })
                .when(media)
                .deleteIngestPath(any());

        doAnswer(
                        call -> {
                            UUID sourceId = call.getArgument(1);
                            activeIngestSources
                                    .entrySet()
                                    .removeIf(entry -> sourceId.equals(entry.getValue().sourceId()));
                            return null;
                        })
                .when(media)
                .kick(any(), any());

        when(media.getIngestPath(any()))
                .thenAnswer(
                        call -> {
                            UUID id = call.getArgument(0);
                            return configuredIngests.contains(id)
                                    ? Optional.of(
                                            new MediaPathConfiguration(
                                                    "ingest/" + id, "publisher", false))
                                    : Optional.empty();
                        });

        when(media.getIngestSource(any()))
                .thenAnswer(
                        call -> Optional.ofNullable(activeIngestSources.get(call.getArgument(0))));

        doAnswer(
                        call -> {
                            activePlaybacks.add(call.getArgument(0));
                            return null;
                        })
                .when(media)
                .ensurePlaybackPath(any(), any(), any());

        doAnswer(
                        call -> {
                            activePlaybacks.remove(call.getArgument(0));
                            return null;
                        })
                .when(media)
                .deletePlaybackPath(any());

        when(media.getPlaybackPath(any()))
                .thenAnswer(
                        call -> {
                            UUID id = call.getArgument(0);
                            return activePlaybacks.contains(id)
                                    ? Optional.of(
                                            new MediaPathConfiguration(
                                                    "live/" + id, "rtmp://127.0.0.1/...", false))
                                    : Optional.empty();
                        });

        when(media.getPlaybackSource(any()))
                .thenAnswer(
                        call -> {
                            UUID id = call.getArgument(0);
                            return activePlaybacks.contains(id)
                                    ? Optional.of(
                                            new MediaPathStatus(
                                                    "live/" + id,
                                                    true,
                                                    UUID.randomUUID(),
                                                    MediaSourceType.RTMP_SOURCE))
                                    : Optional.empty();
                        });

        when(media.listPaths(anyInt(), anyInt()))
                .thenAnswer(
                        call -> {
                            int page = call.getArgument(0);
                            if (page > 0) {
                                return new MediaPage<>(0, 1, List.of());
                            }
                            List<MediaPathStatus> items = new ArrayList<>(activeIngestSources.values());
                            for (UUID playbackId : activePlaybacks) {
                                items.add(
                                        new MediaPathStatus(
                                                "live/" + playbackId,
                                                true,
                                                null,
                                                MediaSourceType.RTMP_SOURCE));
                            }
                            return new MediaPage<>(items.size(), items.isEmpty() ? 0 : 1, items);
                        });

        when(media.listConfigurations(anyInt(), anyInt()))
                .thenAnswer(
                        call -> {
                            int page = call.getArgument(0);
                            if (page > 0) {
                                return new MediaPage<>(0, 1, List.of());
                            }
                            List<MediaPathConfiguration> items = new ArrayList<>();
                            for (UUID ingestId : configuredIngests) {
                                items.add(
                                        new MediaPathConfiguration(
                                                "ingest/" + ingestId, "publisher", false));
                            }
                            for (UUID playbackId : activePlaybacks) {
                                items.add(
                                        new MediaPathConfiguration(
                                                "live/" + playbackId, "rtmp://127.0.0.1/...", false));
                            }
                            return new MediaPage<>(items.size(), items.isEmpty() ? 0 : 1, items);
                        });
    }

    @Test
    void recoversMissingOnlineEventAndIgnoresLateKafkaDelivery() {
        Owner owner = configuredOwner();
        setupService.issueStreamKey(owner.user());
        UUID key = ingest(owner);
        UUID source = UUID.randomUUID();
        publish(owner, source);

        assertEquals(0, reconciliationService.reconcilePeriodic().onlineApplied());
        assertEquals(0, sessions.count());

        clock.now = clock.now.plusSeconds(15);
        ReconciliationSummary recovered = reconciliationService.reconcilePeriodic();
        assertEquals(1, recovered.onlineApplied());

        StreamSessionEntity session =
                sessions.findSlotOccupyingByChannelId(owner.channel()).orElseThrow();
        assertEquals(StreamSessionStatus.LIVE, session.getStatus());
        assertEquals(source, session.getMediaSourceId());
        assertTrue(activePlaybacks.contains(session.getId()));

        List<StreamStatusHistoryEntity> records =
                history.findByStreamIdOrderByCreatedAtAscIdAsc(session.getId());
        assertEquals(1, records.size());
        assertNull(records.getFirst().getMediaEventId());
        assertEquals("Reconciler recovered missing online event", records.getFirst().getReason());

        var lateKafka = lifecycleService.onOnline(event(owner, source));
        assertEquals(MediaEventOutcome.IGNORED, lateKafka.outcome());
        assertEquals(1, history.count());
    }

    @Test
    void recoversMissingOnlineEventForReconnectingSessionWithoutCreatingNewSession() {
        Owner owner = configuredOwner();
        setupService.issueStreamKey(owner.user());
        UUID source1 = UUID.randomUUID();
        publish(owner, source1);
        lifecycleService.onOnline(event(owner, source1));
        UUID sessionId = sessions.findSlotOccupyingByChannelId(owner.channel()).orElseThrow().getId();

        clock.now = clock.now.plusSeconds(5);
        activeIngestSources.remove(ingest(owner));
        lifecycleService.onOffline(event(owner, source1));
        assertEquals(
                StreamSessionStatus.RECONNECTING,
                sessions.findById(sessionId).orElseThrow().getStatus());

        clock.now = clock.now.plusSeconds(10);
        UUID source2 = UUID.randomUUID();
        publish(owner, source2);
        reconciliationService.reconcilePeriodic();
        clock.now = clock.now.plusSeconds(15);

        ReconciliationSummary recovered = reconciliationService.reconcilePeriodic();
        assertEquals(1, recovered.onlineApplied());

        StreamSessionEntity resumed = sessions.findById(sessionId).orElseThrow();
        assertEquals(StreamSessionStatus.LIVE, resumed.getStatus());
        assertEquals(source2, resumed.getMediaSourceId());
        List<StreamStatusHistoryEntity> records =
                history.findByStreamIdOrderByCreatedAtAscIdAsc(sessionId);
        assertEquals(
                "Reconciler recovered missing reconnect event", records.getLast().getReason());
        assertNull(records.getLast().getMediaEventId());
    }

    @Test
    void rejectsIneligiblePublisherDiscoveredDuringOnlineReconciliation() {
        Owner owner = configuredOwner();
        setupService.issueStreamKey(owner.user());
        UUID key = ingest(owner);
        UUID source = UUID.randomUUID();
        publish(owner, source);

        when(eligibility.requirePublishContext(owner.user(), owner.category()))
                .thenThrow(new AppException(ErrorCode.STREAM_CHANNEL_NOT_ELIGIBLE));

        reconciliationService.reconcilePeriodic();
        clock.now = clock.now.plusSeconds(15);
        ReconciliationSummary summary = reconciliationService.reconcilePeriodic();

        assertEquals(0, summary.onlineApplied());
        assertEquals(0, summary.trackedDrifts());
        assertFalse(configuredIngests.contains(key));
        assertFalse(activeIngestSources.containsKey(key));
        assertEquals(
                ChannelStreamConfigStatus.BLOCKED,
                configs.findById(owner.channel()).orElseThrow().getStatus());
    }

    @Test
    void recoversMissingOfflineEventAndIgnoresLateKafkaDelivery() {
        Owner owner = configuredOwner();
        setupService.issueStreamKey(owner.user());
        UUID source = UUID.randomUUID();
        publish(owner, source);
        lifecycleService.onOnline(event(owner, source));
        UUID sessionId = sessions.findSlotOccupyingByChannelId(owner.channel()).orElseThrow().getId();

        activeIngestSources.remove(ingest(owner));
        assertEquals(0, reconciliationService.reconcilePeriodic().offlineApplied());

        clock.now = clock.now.plusSeconds(15);
        ReconciliationSummary recovered = reconciliationService.reconcilePeriodic();
        assertEquals(1, recovered.offlineApplied());

        StreamSessionEntity reconnecting = sessions.findById(sessionId).orElseThrow();
        assertEquals(StreamSessionStatus.RECONNECTING, reconnecting.getStatus());
        assertEquals(MediaPathState.CLOSED, reconnecting.getMediaPathState());
        assertFalse(activePlaybacks.contains(sessionId));
        assertEquals(
                "Reconciler recovered missing offline event",
                history.findByStreamIdOrderByCreatedAtAscIdAsc(sessionId).getLast().getReason());

        var lateKafka = lifecycleService.onOffline(event(owner, source));
        assertEquals(MediaEventOutcome.IGNORED, lateKafka.outcome());
    }

    @Test
    void mediaRestartReconcilesZombieLiveSessionImmediatelyAfterIngestRestore() {
        Owner owner = configuredOwner();
        setupService.issueStreamKey(owner.user());
        UUID key = ingest(owner);
        UUID source = UUID.randomUUID();
        publish(owner, source);
        lifecycleService.onOnline(event(owner, source));
        UUID sessionId = sessions.findSlotOccupyingByChannelId(owner.channel()).orElseThrow().getId();

        configuredIngests.clear();
        activeIngestSources.clear();
        activePlaybacks.clear();
        clock.now = clock.now.plusSeconds(5);

        assertEquals(1, recoveryService.restoreIngestPaths());
        assertTrue(configuredIngests.contains(key));

        ReconciliationSummary restartSummary =
                reconciliationService.reconcileAfterMediaRestart();
        assertEquals(1, restartSummary.offlineApplied());
        StreamSessionEntity reconnecting = sessions.findById(sessionId).orElseThrow();
        assertEquals(StreamSessionStatus.RECONNECTING, reconnecting.getStatus());
        assertEquals(
                "Media server restarted without offline event",
                history.findByStreamIdOrderByCreatedAtAscIdAsc(sessionId).getLast().getReason());
    }

    @Test
    void cleansOrphanPlaybackPathsForEndedAndMissingSessionsAfterGrace() {
        Owner owner = configuredOwner();
        setupService.issueStreamKey(owner.user());
        UUID source = UUID.randomUUID();
        publish(owner, source);
        lifecycleService.onOnline(event(owner, source));
        UUID endedSessionId =
                sessions.findSlotOccupyingByChannelId(owner.channel()).orElseThrow().getId();
        activeIngestSources.remove(ingest(owner));
        lifecycleService.onOffline(event(owner, source));
        clock.now = clock.now.plusSeconds(61);
        setupService.issueStreamKey(owner.user());
        assertEquals(
                StreamSessionStatus.ENDED,
                sessions.findById(endedSessionId).orElseThrow().getStatus());

        UUID missingSessionId = UUID.randomUUID();
        activePlaybacks.add(endedSessionId);
        activePlaybacks.add(missingSessionId);

        reconciliationService.reconcilePeriodic();
        clock.now = clock.now.plusSeconds(30);
        ReconciliationSummary cleaned = reconciliationService.reconcilePeriodic();

        assertEquals(2, cleaned.orphanPlaybacksDeleted());
        assertFalse(activePlaybacks.contains(endedSessionId));
        assertFalse(activePlaybacks.contains(missingSessionId));
    }

    private Owner configuredOwner() {
        Owner owner = owner();
        setupService.saveSetup(
                owner.user(), new SaveStreamSetupRequest("Reconciler test", owner.category()));
        return owner;
    }

    private Owner owner() {
        Owner owner =
                new Owner(
                        UUID.randomUUID(), UUID.randomUUID(), UUID.randomUUID(), UUID.randomUUID());
        when(eligibility.requireChannelContext(owner.user()))
                .thenReturn(
                        new StreamPublishContext(
                                owner.user(), owner.streamer(), owner.channel(), null));
        when(eligibility.requirePublishContext(eq(owner.user()), any()))
                .thenAnswer(
                        call -> {
                            assertFalse(
                                    TransactionSynchronizationManager.isActualTransactionActive());
                            return new StreamPublishContext(
                                    owner.user(),
                                    owner.streamer(),
                                    owner.channel(),
                                    call.getArgument(1));
                        });
        return owner;
    }

    private UUID ingest(Owner owner) {
        return configs.findById(owner.channel()).orElseThrow().getCurrentIngestKeyId();
    }

    private void publish(Owner owner, UUID source) {
        activeIngestSources.put(
                ingest(owner),
                new MediaPathStatus(
                        "ingest/" + ingest(owner),
                        true,
                        source,
                        MediaSourceType.RTMP_CONN,
                        clock.now));
    }

    private MediaIngestEventCommand event(Owner owner, UUID source) {
        return new MediaIngestEventCommand(
                ingest(owner),
                source,
                MediaSourceType.RTMP_CONN,
                UUID.randomUUID(),
                clock.now.atZone(ZoneOffset.UTC).toLocalDateTime());
    }

    private record Owner(
            UUID user,
            UUID streamer,
            UUID channel,
            UUID category
    ) {}

    @TestConfiguration
    static class TimeConfiguration {
        @Bean
        @Primary
        MutableClock testClock() {
            return new MutableClock();
        }
    }

    static class MutableClock extends Clock {
        volatile Instant now = BASE;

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
            return now;
        }
    }
}
