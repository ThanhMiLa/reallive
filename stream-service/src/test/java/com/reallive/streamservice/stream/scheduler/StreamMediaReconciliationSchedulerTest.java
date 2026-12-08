package com.reallive.streamservice.stream.scheduler;

import static org.junit.jupiter.api.Assertions.assertDoesNotThrow;
import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertTrue;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.Mockito.doAnswer;
import static org.mockito.Mockito.mock;
import static org.mockito.Mockito.times;
import static org.mockito.Mockito.verify;
import static org.mockito.Mockito.verifyNoMoreInteractions;
import static org.mockito.Mockito.when;

import com.reallive.streamservice.stream.dto.ReconciliationSummary;
import com.reallive.streamservice.stream.service.StreamMediaReconciliationService;

import org.junit.jupiter.api.Test;
import org.springframework.core.task.TaskRejectedException;
import org.springframework.scheduling.TaskScheduler;
import org.springframework.scheduling.annotation.Scheduled;

import java.time.Instant;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;
import java.util.concurrent.RejectedExecutionException;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicReference;

class StreamMediaReconciliationSchedulerTest {

    private static final ReconciliationSummary EMPTY_SUMMARY =
            new ReconciliationSummary(false, 0, 0, 0, 0, 0, false);

    @Test
    void applicationReadyAndMediaRestartEventsScheduleExpectedPasses() {
        StreamMediaReconciliationService service = mock(StreamMediaReconciliationService.class);
        when(service.reconcilePeriodic()).thenReturn(EMPTY_SUMMARY);
        when(service.reconcileAfterMediaRestart()).thenReturn(EMPTY_SUMMARY);
        TaskScheduler taskScheduler = mock(TaskScheduler.class);
        AtomicReference<Runnable> scheduled = new AtomicReference<>();
        doAnswer(
                        invocation -> {
                            scheduled.set(invocation.getArgument(0));
                            return null;
                        })
                .when(taskScheduler)
                .schedule(any(Runnable.class), any(Instant.class));

        StreamMediaReconciliationScheduler scheduler =
                new StreamMediaReconciliationScheduler(service, taskScheduler);

        scheduler.reconcileOnApplicationReady();
        assertNotNull(scheduled.get());
        scheduled.get().run();
        verify(service).reconcilePeriodic();

        scheduled.set(null);
        scheduler.reconcileOnMediaIngestPathsRestored();
        assertNotNull(scheduled.get());
        scheduled.get().run();
        verify(service).reconcileAfterMediaRestart();
    }

    @Test
    void fixedDelayPassUsesDedicatedSchedulerAndDefaultDelay() throws NoSuchMethodException {
        Scheduled scheduled =
                StreamMediaReconciliationScheduler.class
                        .getDeclaredMethod("reconcileOnSchedule")
                        .getAnnotation(Scheduled.class);

        assertNotNull(scheduled);
        assertEquals("reconciliationTaskScheduler", scheduled.scheduler());
        assertEquals("${stream.reconciliation.scheduler-delay:15s}", scheduled.fixedDelayString());
        assertEquals(
                "${stream.reconciliation.scheduler-delay:15s}", scheduled.initialDelayString());
    }

    @Test
    void skipsOverlappingPeriodicPassAndContinuesWhenRestartArrivesDuringRun() throws Exception {
        CountDownLatch entered = new CountDownLatch(1);
        CountDownLatch release = new CountDownLatch(1);
        StreamMediaReconciliationService service = mock(StreamMediaReconciliationService.class);
        when(service.reconcilePeriodic())
                .thenAnswer(
                        invocation -> {
                            entered.countDown();
                            if (!release.await(5, TimeUnit.SECONDS)) {
                                throw new IllegalStateException("First pass did not finish");
                            }
                            return EMPTY_SUMMARY;
                        });
        when(service.reconcileAfterMediaRestart()).thenReturn(EMPTY_SUMMARY);

        TaskScheduler taskScheduler = mock(TaskScheduler.class);
        StreamMediaReconciliationScheduler scheduler =
                new StreamMediaReconciliationScheduler(service, taskScheduler);
        ExecutorService executor = Executors.newSingleThreadExecutor();

        try {
            Future<?> running = executor.submit(scheduler::runIfIdle);
            assertTrue(entered.await(2, TimeUnit.SECONDS));

            scheduler.runIfIdle();
            scheduler.reconcileOnMediaIngestPathsRestored();

            release.countDown();
            running.get(2, TimeUnit.SECONDS);
        } finally {
            release.countDown();
            executor.shutdownNow();
        }

        verify(service, times(1)).reconcilePeriodic();
        verify(service, times(1)).reconcileAfterMediaRestart();
    }

    @Test
    void continuesRestartPassesUntilHasMoreRestartOfflineIsFalse() {
        StreamMediaReconciliationService service = mock(StreamMediaReconciliationService.class);
        when(service.reconcileAfterMediaRestart())
                .thenReturn(new ReconciliationSummary(false, 20, 0, 0, 0, 5, true))
                .thenReturn(new ReconciliationSummary(false, 5, 0, 0, 0, 0, false));
        TaskScheduler taskScheduler = mock(TaskScheduler.class);
        StreamMediaReconciliationScheduler scheduler =
                new StreamMediaReconciliationScheduler(service, taskScheduler);

        scheduler.reconcileOnMediaIngestPathsRestored();
        scheduler.runIfIdle();

        verify(service, times(2)).reconcileAfterMediaRestart();
        verifyNoMoreInteractions(service);
    }

    @Test
    void failedPassDoesNotStopLaterPasses() {
        AtomicInteger calls = new AtomicInteger();
        StreamMediaReconciliationService service = mock(StreamMediaReconciliationService.class);
        when(service.reconcilePeriodic())
                .thenAnswer(
                        invocation -> {
                            if (calls.incrementAndGet() == 1) {
                                throw new IllegalStateException("Simulated reconciliation failure");
                            }
                            return EMPTY_SUMMARY;
                        });
        StreamMediaReconciliationScheduler scheduler =
                new StreamMediaReconciliationScheduler(service, mock(TaskScheduler.class));

        assertDoesNotThrow(scheduler::runIfIdle);
        assertDoesNotThrow(scheduler::runIfIdle);
        assertEquals(2, calls.get());
    }

    @Test
    void handlesSchedulerRejectionDuringShutdown() {
        TaskScheduler rejecting = mock(TaskScheduler.class);
        when(rejecting.schedule(any(Runnable.class), any(Instant.class)))
                .thenThrow(new TaskRejectedException("shutting down", new RejectedExecutionException()));
        StreamMediaReconciliationScheduler scheduler =
                new StreamMediaReconciliationScheduler(
                        mock(StreamMediaReconciliationService.class), rejecting);

        assertDoesNotThrow(scheduler::reconcileOnApplicationReady);
        assertDoesNotThrow(scheduler::reconcileOnMediaIngestPathsRestored);
    }
}
