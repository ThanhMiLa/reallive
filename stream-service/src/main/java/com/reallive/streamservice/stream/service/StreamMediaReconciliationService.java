package com.reallive.streamservice.stream.service;

import com.reallive.streamservice.stream.dto.ReconciliationSummary;

/** Reconciles MediaMTX runtime/path state with persisted stream sessions and configs. */
public interface StreamMediaReconciliationService {

    /**
     * Runs a periodic reconciliation pass that requires repeated drift observations across the
     * configured grace window before applying corrective lifecycle or cleanup actions.
     *
     * @return summary counts describing the completed or aborted pass
     */
    ReconciliationSummary reconcilePeriodic();

    /**
     * Runs a reconciliation pass triggered by a MediaMTX startup/restart callback, immediately
     * transitioning orphaned {@code LIVE} sessions while preserving confirmation grace for online
     * publishes and orphan playback cleanup.
     *
     * @return summary counts including whether more due restart offline transitions remain
     */
    ReconciliationSummary reconcileAfterMediaRestart();
}
