package com.reallive.streamservice.stream.scheduler;

import com.reallive.streamservice.stream.dto.MediaIngestPathsRestoredEvent;
import com.reallive.streamservice.stream.dto.ReconciliationSummary;
import com.reallive.streamservice.stream.service.StreamMediaReconciliationService;

import lombok.AccessLevel;
import lombok.RequiredArgsConstructor;
import lombok.experimental.FieldDefaults;
import lombok.extern.slf4j.Slf4j;

import org.springframework.boot.autoconfigure.condition.ConditionalOnProperty;
import org.springframework.boot.context.event.ApplicationReadyEvent;
import org.springframework.context.event.EventListener;
import org.springframework.core.task.TaskRejectedException;
import org.springframework.scheduling.TaskScheduler;
import org.springframework.scheduling.annotation.Scheduled;
import org.springframework.stereotype.Component;

import java.time.Instant;
import java.util.concurrent.atomic.AtomicBoolean;

@Slf4j
@Component
@RequiredArgsConstructor
@FieldDefaults(level = AccessLevel.PRIVATE, makeFinal = true)
@ConditionalOnProperty(name = "stream.reconciliation.enabled", havingValue = "true")
public class StreamMediaReconciliationScheduler {

    StreamMediaReconciliationService reconciliationService;
    TaskScheduler reconciliationTaskScheduler;
    AtomicBoolean running = new AtomicBoolean();
    AtomicBoolean pendingMediaRestart = new AtomicBoolean();

    @EventListener(ApplicationReadyEvent.class)
    public void reconcileOnApplicationReady() {
        schedulePass(false);
    }

    @EventListener(MediaIngestPathsRestoredEvent.class)
    public void reconcileOnMediaIngestPathsRestored() {
        schedulePass(true);
    }

    @Scheduled(
            fixedDelayString = "${stream.reconciliation.scheduler-delay:15s}",
            initialDelayString = "${stream.reconciliation.scheduler-delay:15s}",
            scheduler = "reconciliationTaskScheduler")
    public void reconcileOnSchedule() {
        runIfIdle();
    }

    private void schedulePass(boolean restart) {
        if (restart) {
            pendingMediaRestart.set(true);
        }
        try {
            reconciliationTaskScheduler.schedule(this::runIfIdle, Instant.now());
        } catch (TaskRejectedException exception) {
            log.warn(
                    "Media reconciliation scheduler rejected {} dispatch",
                    restart ? "media-restart" : "application-ready");
        }
    }

    void runIfIdle() {
        while (running.compareAndSet(false, true)) {
            try {
                boolean restart = pendingMediaRestart.getAndSet(false);
                ReconciliationSummary summary =
                        restart
                                ? reconciliationService.reconcileAfterMediaRestart()
                                : reconciliationService.reconcilePeriodic();
                if (summary != null && summary.hasMoreRestartOffline()) {
                    pendingMediaRestart.set(true);
                }
            } catch (RuntimeException exception) {
                log.error(
                        "Media reconciliation pass failed; the next scheduled pass will continue",
                        exception);
            } finally {
                running.set(false);
            }
            if (!pendingMediaRestart.get()) {
                break;
            }
        }
    }
}
