package com.reallive.streamservice.stream.service.impl;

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
import com.reallive.streamservice.stream.entity.enums.MediaSourceType;
import com.reallive.streamservice.stream.entity.enums.StreamSessionStatus;
import com.reallive.streamservice.stream.repository.ChannelStreamConfigRepository;
import com.reallive.streamservice.stream.repository.StreamSessionRepository;
import com.reallive.streamservice.stream.service.StreamMediaLifecycleService;
import com.reallive.streamservice.stream.service.StreamMediaReconciliationService;

import lombok.AccessLevel;
import lombok.RequiredArgsConstructor;
import lombok.experimental.FieldDefaults;
import lombok.extern.slf4j.Slf4j;

import org.springframework.stereotype.Service;
import org.springframework.transaction.PlatformTransactionManager;
import org.springframework.transaction.support.TransactionTemplate;

import java.time.Clock;
import java.time.Duration;
import java.time.Instant;
import java.time.LocalDateTime;
import java.time.ZoneOffset;
import java.time.temporal.ChronoUnit;
import java.util.ArrayList;
import java.util.Comparator;
import java.util.HashMap;
import java.util.HashSet;
import java.util.List;
import java.util.Map;
import java.util.Optional;
import java.util.Set;
import java.util.UUID;
import java.util.function.IntFunction;

@Slf4j
@Service
@RequiredArgsConstructor
@FieldDefaults(level = AccessLevel.PRIVATE, makeFinal = true)
public class StreamMediaReconciliationServiceImpl implements StreamMediaReconciliationService {

    private static final int ACTIVE_KEY_QUERY_CHUNK_SIZE = 500;
    private static final String REASON_MISSING_ONLINE = "Reconciler recovered missing online event";
    private static final String REASON_MISSING_RECONNECT =
            "Reconciler recovered missing reconnect event";
    private static final String REASON_MISSING_OFFLINE =
            "Reconciler recovered missing offline event";
    private static final String REASON_MEDIA_RESTARTED =
            "Media server restarted without offline event";

    MediaServerAdapter media;
    MediaControlProperties mediaControlProperties;
    MediaReconciliationProperties properties;
    StreamSessionRepository sessions;
    ChannelStreamConfigRepository configs;
    StreamMediaLifecycleService lifecycleService;
    PlatformTransactionManager transactionManager;
    Clock streamClock;

    Object passLock = new Object();
    Map<DriftKey, ObservedDrift> driftObservations = new HashMap<>();

    @Override
    public ReconciliationSummary reconcilePeriodic() {
        return reconcile(false);
    }

    @Override
    public ReconciliationSummary reconcileAfterMediaRestart() {
        return reconcile(true);
    }

    private ReconciliationSummary reconcile(boolean restartMode) {
        synchronized (passLock) {
            Instant now = streamClock.instant();
            MediaSnapshot mediaSnapshot = captureMediaSnapshot();
            if (mediaSnapshot == null) {
                driftObservations.clear();
                return new ReconciliationSummary(true, 0, 0, 0, 0, 0, false);
            }

            DbSnapshot dbSnapshot = loadDbSnapshot(mediaSnapshot);
            Set<DriftKey> observedInPass = new HashSet<>();

            List<OfflineTarget> dueOffline =
                    collectDueOfflineTargets(
                            dbSnapshot.liveSessions(),
                            mediaSnapshot.onlineIngests(),
                            now,
                            restartMode,
                            observedInPass);
            List<OnlineTarget> dueOnline =
                    collectDueOnlineTargets(
                            mediaSnapshot.onlineIngests(),
                            dbSnapshot.activeCandidateOnlineKeys(),
                            now,
                            observedInPass);
            List<UUID> dueOrphanPlaybacks =
                    collectDueOrphanPlaybackTargets(
                            mediaSnapshot.playbackSessionIds(),
                            dbSnapshot.liveSessionIds(),
                            now,
                            observedInPass);

            PassExecution execution =
                    executeDueActions(
                            dueOffline, dueOnline, dueOrphanPlaybacks, now, restartMode);

            driftObservations.keySet().retainAll(observedInPass);

            boolean hasMoreRestartOffline =
                    restartMode
                            && !execution.aborted()
                            && execution.remainingDueOffline() > 0
                            && execution.offlineResolved() > 0;

            ReconciliationSummary summary =
                    new ReconciliationSummary(
                            execution.aborted(),
                            execution.offlineApplied(),
                            execution.onlineApplied(),
                            execution.orphanPlaybacksDeleted(),
                            execution.failedActions(),
                            driftObservations.size(),
                            hasMoreRestartOffline);
            logPassSummary(restartMode, summary);
            return summary;
        }
    }

    private MediaSnapshot captureMediaSnapshot() {
        List<MediaPathStatus> pathStatuses;
        List<MediaPathConfiguration> pathConfigurations;
        try {
            pathStatuses = listAllPages(page -> media.listPaths(page, properties.getPageSize()));
            if (pathStatuses == null) {
                return null;
            }
            pathConfigurations =
                    listAllPages(page -> media.listConfigurations(page, properties.getPageSize()));
            if (pathConfigurations == null) {
                return null;
            }
        } catch (AppException exception) {
            if (exception.getErrorCode() == ErrorCode.MEDIA_SERVER_UNAVAILABLE) {
                log.warn("Aborting media reconciliation pass because MediaMTX is unavailable");
                return null;
            }
            throw exception;
        }

        String ingestPrefix = ingestPrefix();
        String streamPrefix = streamPrefix();
        Map<UUID, MediaPathStatus> onlineIngests = new HashMap<>();
        Set<UUID> playbackSessionIds = new HashSet<>();

        for (MediaPathStatus status : pathStatuses) {
            if (status == null || status.name() == null) {
                continue;
            }
            UUID ingestKeyId = extractUuid(status.name(), ingestPrefix);
            if (ingestKeyId != null) {
                if (status.online()
                        && status.sourceType() != null
                        && status.sourceType().isPublisher()
                        && status.sourceId() != null) {
                    onlineIngests.put(ingestKeyId, status);
                }
                continue;
            }
            UUID playbackSessionId = extractUuid(status.name(), streamPrefix);
            if (playbackSessionId != null) {
                playbackSessionIds.add(playbackSessionId);
            }
        }

        for (MediaPathConfiguration configuration : pathConfigurations) {
            if (configuration == null || configuration.name() == null) {
                continue;
            }
            UUID playbackSessionId = extractUuid(configuration.name(), streamPrefix);
            if (playbackSessionId != null) {
                playbackSessionIds.add(playbackSessionId);
            }
        }

        return new MediaSnapshot(onlineIngests, playbackSessionIds);
    }

    private <T> List<T> listAllPages(IntFunction<MediaPage<T>> pageFetcher) {
        MediaPage<T> first = pageFetcher.apply(0);
        if (first == null) {
            throw new AppException(ErrorCode.MEDIA_SERVER_UNAVAILABLE);
        }
        if (first.pageCount() > properties.getMaxPages()) {
            log.warn(
                    "Aborting media reconciliation pass: MediaMTX reported {} pages exceeding maxPages={}",
                    first.pageCount(),
                    properties.getMaxPages());
            return null;
        }
        List<T> all = new ArrayList<>();
        if (first.items() != null) {
            all.addAll(first.items());
        }
        for (int page = 1; page < first.pageCount(); page++) {
            MediaPage<T> next = pageFetcher.apply(page);
            if (next == null) {
                throw new AppException(ErrorCode.MEDIA_SERVER_UNAVAILABLE);
            }
            if (next.items() != null) {
                all.addAll(next.items());
            }
        }
        return all;
    }

    private DbSnapshot loadDbSnapshot(MediaSnapshot mediaSnapshot) {
        TransactionTemplate readTx = new TransactionTemplate(transactionManager);
        readTx.setReadOnly(true);
        return readTx.execute(
                status -> {
                    List<LiveSessionReconciliationSnapshot> liveSessions =
                            sessions.findLiveReconciliationSnapshots();
                    Set<UUID> liveSessionIds = new HashSet<>();
                    Map<UUID, List<LiveSessionReconciliationSnapshot>> liveByIngestKey =
                            new HashMap<>();
                    for (LiveSessionReconciliationSnapshot session : liveSessions) {
                        liveSessionIds.add(session.sessionId());
                        if (session.ingestKeyId() != null) {
                            liveByIngestKey
                                    .computeIfAbsent(
                                            session.ingestKeyId(), ignored -> new ArrayList<>())
                                    .add(session);
                        }
                    }

                    List<UUID> candidateOnlineKeys = new ArrayList<>();
                    for (Map.Entry<UUID, MediaPathStatus> entry :
                            mediaSnapshot.onlineIngests().entrySet()) {
                        UUID ingestKeyId = entry.getKey();
                        MediaPathStatus mediaStatus = entry.getValue();
                        List<LiveSessionReconciliationSnapshot> matchingSessions =
                                liveByIngestKey.getOrDefault(ingestKeyId, List.of());
                        boolean matchedLive =
                                matchingSessions.stream()
                                        .anyMatch(
                                                session ->
                                                        mediaStatus
                                                                        .sourceId()
                                                                        .equals(
                                                                                session
                                                                                        .mediaSourceId())
                                                                && mediaStatus.sourceType()
                                                                        == session
                                                                                .mediaSourceType());
                        if (!matchedLive) {
                            candidateOnlineKeys.add(ingestKeyId);
                        }
                    }

                    Set<UUID> activeCandidateKeys = findActiveIngestKeys(candidateOnlineKeys);
                    return new DbSnapshot(liveSessions, liveSessionIds, activeCandidateKeys);
                });
    }

    private Set<UUID> findActiveIngestKeys(List<UUID> candidateKeys) {
        if (candidateKeys.isEmpty()) {
            return Set.of();
        }
        Set<UUID> active = new HashSet<>();
        for (int index = 0; index < candidateKeys.size(); index += ACTIVE_KEY_QUERY_CHUNK_SIZE) {
            int end = Math.min(index + ACTIVE_KEY_QUERY_CHUNK_SIZE, candidateKeys.size());
            active.addAll(configs.findActiveIngestKeyIdsIn(candidateKeys.subList(index, end)));
        }
        return active;
    }

    private List<OfflineTarget> collectDueOfflineTargets(
            List<LiveSessionReconciliationSnapshot> liveSessions,
            Map<UUID, MediaPathStatus> onlineIngests,
            Instant now,
            boolean restartMode,
            Set<DriftKey> observedInPass) {
        List<OfflineTarget> due = new ArrayList<>();
        for (LiveSessionReconciliationSnapshot session : liveSessions) {
            if (session.ingestKeyId() == null
                    || session.mediaSourceId() == null
                    || session.mediaSourceType() == null) {
                continue;
            }
            MediaPathStatus current = onlineIngests.get(session.ingestKeyId());
            boolean stillOnlineSameSource =
                    current != null
                            && session.mediaSourceId().equals(current.sourceId())
                            && session.mediaSourceType() == current.sourceType();
            if (stillOnlineSameSource) {
                continue;
            }
            DriftKey key = new OfflineDriftKey(session.sessionId(), session.mediaSourceId());
            ObservedDrift observed = recordObservation(key, now, observedInPass);
            if (restartMode || isConfirmed(observed, now, properties.getDriftGrace())) {
                due.add(new OfflineTarget(key, session, observed.firstSeenAt()));
            }
        }
        due.sort(Comparator.comparing(target -> target.session().sessionId()));
        return due;
    }

    private List<OnlineTarget> collectDueOnlineTargets(
            Map<UUID, MediaPathStatus> onlineIngests,
            Set<UUID> activeCandidateOnlineKeys,
            Instant now,
            Set<DriftKey> observedInPass) {
        List<OnlineTarget> due = new ArrayList<>();
        for (UUID ingestKeyId : activeCandidateOnlineKeys) {
            MediaPathStatus status = onlineIngests.get(ingestKeyId);
            if (status == null) {
                continue;
            }
            DriftKey key =
                    new OnlineDriftKey(ingestKeyId, status.sourceId(), status.sourceType());
            ObservedDrift observed = recordObservation(key, now, observedInPass);
            if (isConfirmed(observed, now, properties.getDriftGrace())) {
                due.add(
                        new OnlineTarget(
                                key,
                                ingestKeyId,
                                status.sourceId(),
                                status.sourceType(),
                                observed.firstSeenAt()));
            }
        }
        due.sort(Comparator.comparing(OnlineTarget::ingestKeyId));
        return due;
    }

    private List<UUID> collectDueOrphanPlaybackTargets(
            Set<UUID> playbackSessionIds,
            Set<UUID> liveSessionIds,
            Instant now,
            Set<DriftKey> observedInPass) {
        List<UUID> due = new ArrayList<>();
        for (UUID sessionId : playbackSessionIds) {
            if (liveSessionIds.contains(sessionId)) {
                continue;
            }
            DriftKey key = new OrphanPlaybackDriftKey(sessionId);
            ObservedDrift observed = recordObservation(key, now, observedInPass);
            if (isConfirmed(observed, now, properties.getOrphanPlaybackGrace())) {
                due.add(sessionId);
            }
        }
        due.sort(Comparator.naturalOrder());
        return due;
    }

    private ObservedDrift recordObservation(
            DriftKey key, Instant now, Set<DriftKey> observedInPass) {
        observedInPass.add(key);
        return driftObservations.compute(
                key,
                (ignored, previous) ->
                        previous == null
                                ? new ObservedDrift(now, 1)
                                : new ObservedDrift(
                                        previous.firstSeenAt(), previous.observations() + 1));
    }

    private boolean isConfirmed(ObservedDrift observed, Instant now, Duration grace) {
        if (observed.observations() < properties.getRequiredObservations()) {
            return false;
        }
        Duration elapsed = Duration.between(observed.firstSeenAt(), now);
        return elapsed.compareTo(grace) >= 0;
    }

    private PassExecution executeDueActions(
            List<OfflineTarget> dueOffline,
            List<OnlineTarget> dueOnline,
            List<UUID> dueOrphanPlaybacks,
            Instant now,
            boolean restartMode) {
        int maxActions = properties.getMaxActionsPerPass();
        int actionsUsed = 0;
        int offlineApplied = 0;
        int offlineResolved = 0;
        int onlineApplied = 0;
        int orphanDeleted = 0;
        int failedActions = 0;
        int remainingDueOffline = dueOffline.size();
        boolean aborted = false;
        Set<UUID> recoveredLiveSessionIds = new HashSet<>();

        for (OfflineTarget target : dueOffline) {
            if (actionsUsed >= maxActions) {
                break;
            }
            actionsUsed++;
            remainingDueOffline--;
            try {
                LocalDateTime occurredAt =
                        toUtcLocalDateTime(restartMode ? now : target.firstSeenAt());
                MediaIngestEventCommand command =
                        new MediaIngestEventCommand(
                                target.session().ingestKeyId(),
                                target.session().mediaSourceId(),
                                target.session().mediaSourceType(),
                                null,
                                occurredAt);
                String reason = restartMode ? REASON_MEDIA_RESTARTED : REASON_MISSING_OFFLINE;
                MediaEventResponse response = lifecycleService.reconcileOffline(command, reason);
                if (response != null && response.outcome() == MediaEventOutcome.APPLIED) {
                    offlineApplied++;
                }
                offlineResolved++;
                driftObservations.remove(target.key());
            } catch (AppException exception) {
                if (exception.getErrorCode() == ErrorCode.MEDIA_SERVER_UNAVAILABLE) {
                    log.warn(
                            "Stopping media reconciliation pass after MediaMTX error on offline recovery for session {}",
                            target.session().sessionId());
                    aborted = true;
                    break;
                }
                failedActions++;
                log.warn(
                        "Failed to reconcile missing offline transition for session {}: {}",
                        target.session().sessionId(),
                        exception.getMessage());
            } catch (RuntimeException exception) {
                failedActions++;
                log.warn(
                        "Unexpected error reconciling missing offline transition for session {}",
                        target.session().sessionId(),
                        exception);
            }
        }

        if (!aborted) {
            for (OnlineTarget target : dueOnline) {
                if (actionsUsed >= maxActions) {
                    break;
                }
                actionsUsed++;
                try {
                    MediaIngestEventCommand command =
                            new MediaIngestEventCommand(
                                    target.ingestKeyId(),
                                    target.sourceId(),
                                    target.sourceType(),
                                    null,
                                    toUtcLocalDateTime(target.firstSeenAt()));
                    MediaEventResponse response =
                            lifecycleService.reconcileOnline(
                                    command, REASON_MISSING_ONLINE, REASON_MISSING_RECONNECT);
                    if (response != null) {
                        if (response.outcome() == MediaEventOutcome.APPLIED) {
                            onlineApplied++;
                        }
                        if (response.status() == StreamSessionStatus.LIVE
                                && response.streamId() != null) {
                            recoveredLiveSessionIds.add(response.streamId());
                        }
                    }
                    driftObservations.remove(target.key());
                } catch (AppException exception) {
                    if (exception.getErrorCode() == ErrorCode.MEDIA_SERVER_UNAVAILABLE) {
                        log.warn(
                                "Stopping media reconciliation pass after MediaMTX error on online recovery for ingestKey {}",
                                target.ingestKeyId());
                        aborted = true;
                        break;
                    }
                    failedActions++;
                    log.warn(
                            "Failed to reconcile missing online event for ingestKey {}: {}",
                            target.ingestKeyId(),
                            exception.getMessage());
                } catch (RuntimeException exception) {
                    failedActions++;
                    log.warn(
                            "Unexpected error reconciling missing online event for ingestKey {}",
                            target.ingestKeyId(),
                            exception);
                }
            }
        }

        if (!aborted) {
            for (UUID sessionId : dueOrphanPlaybacks) {
                if (recoveredLiveSessionIds.contains(sessionId)) {
                    driftObservations.remove(new OrphanPlaybackDriftKey(sessionId));
                    continue;
                }
                if (actionsUsed >= maxActions) {
                    break;
                }
                actionsUsed++;
                try {
                    if (deleteOrphanPlayback(sessionId)) {
                        orphanDeleted++;
                    }
                    driftObservations.remove(new OrphanPlaybackDriftKey(sessionId));
                } catch (AppException exception) {
                    if (exception.getErrorCode() == ErrorCode.MEDIA_SERVER_UNAVAILABLE) {
                        log.warn(
                                "Stopping media reconciliation pass after MediaMTX error cleaning orphan playback {}",
                                sessionId);
                        aborted = true;
                        break;
                    }
                    failedActions++;
                    log.warn(
                            "Failed to clean orphan playback path {}: {}",
                            sessionId,
                            exception.getMessage());
                } catch (RuntimeException exception) {
                    failedActions++;
                    log.warn(
                            "Unexpected error cleaning orphan playback path {}",
                            sessionId,
                            exception);
                }
            }
        }

        return new PassExecution(
                aborted,
                offlineApplied,
                offlineResolved,
                onlineApplied,
                orphanDeleted,
                failedActions,
                remainingDueOffline);
    }

    private boolean deleteOrphanPlayback(UUID sessionId) {
        Optional<UUID> channelId = sessions.findChannelIdById(sessionId);
        if (channelId.isPresent()) {
            return Boolean.TRUE.equals(
                    new TransactionTemplate(transactionManager)
                            .execute(
                                    status -> {
                                        configs.findByIdForUpdate(channelId.get());
                                        var session =
                                                sessions.findByIdForUpdate(sessionId).orElse(null);
                                        if (session != null
                                                && session.getStatus()
                                                        == StreamSessionStatus.LIVE) {
                                            return false;
                                        }
                                        media.deletePlaybackPath(sessionId);
                                        return true;
                                    }));
        }
        media.deletePlaybackPath(sessionId);
        return true;
    }

    private void logPassSummary(boolean restartMode, ReconciliationSummary summary) {
        if (summary.aborted()
                || summary.offlineApplied() > 0
                || summary.onlineApplied() > 0
                || summary.orphanPlaybacksDeleted() > 0
                || summary.failedActions() > 0) {
            log.info(
                    "Media reconciliation pass complete: mode={}, aborted={}, offlineApplied={},"
                            + " onlineApplied={}, orphanPlaybacksDeleted={}, failedActions={},"
                            + " trackedDrifts={}, hasMoreRestartOffline={}",
                    restartMode ? "MEDIA_RESTART" : "PERIODIC",
                    summary.aborted(),
                    summary.offlineApplied(),
                    summary.onlineApplied(),
                    summary.orphanPlaybacksDeleted(),
                    summary.failedActions(),
                    summary.trackedDrifts(),
                    summary.hasMoreRestartOffline());
            return;
        }
        log.debug(
                "Media reconciliation pass clean: mode={}, trackedDrifts={}",
                restartMode ? "MEDIA_RESTART" : "PERIODIC",
                summary.trackedDrifts());
    }

    private String ingestPrefix() {
        return mediaControlProperties != null
                        && mediaControlProperties.getPaths() != null
                        && mediaControlProperties.getPaths().getIngestPrefix() != null
                ? mediaControlProperties.getPaths().getIngestPrefix()
                : "ingest/";
    }

    private String streamPrefix() {
        return mediaControlProperties != null
                        && mediaControlProperties.getPaths() != null
                        && mediaControlProperties.getPaths().getStreamPrefix() != null
                ? mediaControlProperties.getPaths().getStreamPrefix()
                : "live/";
    }

    private UUID extractUuid(String name, String prefix) {
        if (name == null || !name.startsWith(prefix)) {
            return null;
        }
        String rawId = name.substring(prefix.length());
        if (rawId.isEmpty() || rawId.indexOf('/') >= 0) {
            return null;
        }
        try {
            return UUID.fromString(rawId);
        } catch (IllegalArgumentException exception) {
            return null;
        }
    }

    private LocalDateTime toUtcLocalDateTime(Instant instant) {
        return LocalDateTime.ofInstant(instant, ZoneOffset.UTC).truncatedTo(ChronoUnit.MICROS);
    }

    private sealed interface DriftKey
            permits OfflineDriftKey, OnlineDriftKey, OrphanPlaybackDriftKey {}

    private record OfflineDriftKey(
            UUID sessionId,
            UUID mediaSourceId
    ) implements DriftKey {}

    private record OnlineDriftKey(
            UUID ingestKeyId,
            UUID mediaSourceId,
            MediaSourceType mediaSourceType
    ) implements DriftKey {}

    private record OrphanPlaybackDriftKey(
            UUID sessionId
    ) implements DriftKey {}

    private record ObservedDrift(
            Instant firstSeenAt,
            int observations
    ) {}

    private record MediaSnapshot(
            Map<UUID, MediaPathStatus> onlineIngests,
            Set<UUID> playbackSessionIds
    ) {}

    private record DbSnapshot(
            List<LiveSessionReconciliationSnapshot> liveSessions,
            Set<UUID> liveSessionIds,
            Set<UUID> activeCandidateOnlineKeys
    ) {}

    private record OfflineTarget(
            DriftKey key,
            LiveSessionReconciliationSnapshot session,
            Instant firstSeenAt
    ) {}

    private record OnlineTarget(
            DriftKey key,
            UUID ingestKeyId,
            UUID sourceId,
            MediaSourceType sourceType,
            Instant firstSeenAt
    ) {}

    private record PassExecution(
            boolean aborted,
            int offlineApplied,
            int offlineResolved,
            int onlineApplied,
            int orphanPlaybacksDeleted,
            int failedActions,
            int remainingDueOffline
    ) {}
}
