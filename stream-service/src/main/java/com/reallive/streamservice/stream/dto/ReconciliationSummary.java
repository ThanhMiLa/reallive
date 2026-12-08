package com.reallive.streamservice.stream.dto;

/** Outcome counters from a single MediaMTX reconciliation pass. */
public record ReconciliationSummary(
        boolean aborted,
        int offlineApplied,
        int onlineApplied,
        int orphanPlaybacksDeleted,
        int failedActions,
        int trackedDrifts,
        boolean hasMoreRestartOffline
) {}
