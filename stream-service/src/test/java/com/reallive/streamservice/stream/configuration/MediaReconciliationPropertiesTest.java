package com.reallive.streamservice.stream.configuration;

import static org.junit.jupiter.api.Assertions.assertDoesNotThrow;
import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertThrows;

import org.junit.jupiter.api.Test;

import java.time.Duration;

class MediaReconciliationPropertiesTest {

    @Test
    void defaultsAreValidAndDisabledByDefault() {
        MediaReconciliationProperties defaults = new MediaReconciliationProperties();
        assertFalse(defaults.isEnabled());
        assertEquals(Duration.ofSeconds(15), defaults.getSchedulerDelay());
        assertEquals(Duration.ofSeconds(15), defaults.getDriftGrace());
        assertEquals(Duration.ofSeconds(30), defaults.getOrphanPlaybackGrace());
        assertEquals(2, defaults.getRequiredObservations());
        assertEquals(100, defaults.getPageSize());
        assertEquals(100, defaults.getMaxPages());
        assertEquals(20, defaults.getMaxActionsPerPass());
        assertDoesNotThrow(defaults::validate);
    }

    @Test
    void rejectsOutOfBoundsSchedulingGraceAndPaginationSettings() {
        MediaReconciliationProperties zeroDelay = new MediaReconciliationProperties();
        zeroDelay.setSchedulerDelay(Duration.ZERO);
        assertThrows(IllegalStateException.class, zeroDelay::validate);

        MediaReconciliationProperties negativeDriftGrace = new MediaReconciliationProperties();
        negativeDriftGrace.setDriftGrace(Duration.ofSeconds(-1));
        assertThrows(IllegalStateException.class, negativeDriftGrace::validate);

        MediaReconciliationProperties negativeOrphanGrace = new MediaReconciliationProperties();
        negativeOrphanGrace.setOrphanPlaybackGrace(Duration.ofSeconds(-1));
        assertThrows(IllegalStateException.class, negativeOrphanGrace::validate);

        MediaReconciliationProperties zeroObservations = new MediaReconciliationProperties();
        zeroObservations.setRequiredObservations(0);
        assertThrows(IllegalStateException.class, zeroObservations::validate);

        MediaReconciliationProperties zeroPageSize = new MediaReconciliationProperties();
        zeroPageSize.setPageSize(0);
        assertThrows(IllegalStateException.class, zeroPageSize::validate);

        MediaReconciliationProperties oversizedPageSize = new MediaReconciliationProperties();
        oversizedPageSize.setPageSize(101);
        assertThrows(IllegalStateException.class, oversizedPageSize::validate);

        MediaReconciliationProperties zeroMaxPages = new MediaReconciliationProperties();
        zeroMaxPages.setMaxPages(0);
        assertThrows(IllegalStateException.class, zeroMaxPages::validate);

        MediaReconciliationProperties zeroActions = new MediaReconciliationProperties();
        zeroActions.setMaxActionsPerPass(0);
        assertThrows(IllegalStateException.class, zeroActions::validate);
    }
}
