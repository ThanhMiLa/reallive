package com.reallive.streamservice.stream.configuration;

import lombok.AccessLevel;
import lombok.Data;
import lombok.experimental.FieldDefaults;

import org.springframework.boot.context.properties.ConfigurationProperties;

import java.time.Duration;

@Data
@FieldDefaults(level = AccessLevel.PRIVATE)
@ConfigurationProperties(prefix = "stream.reconciliation")
public class MediaReconciliationProperties {

    boolean enabled = false;
    Duration schedulerDelay = Duration.ofSeconds(15);
    Duration driftGrace = Duration.ofSeconds(15);
    Duration orphanPlaybackGrace = Duration.ofSeconds(30);
    int requiredObservations = 2;
    int pageSize = 100;
    int maxPages = 100;
    int maxActionsPerPass = 20;

    /**
     * Validates media reconciliation scheduling, confirmation grace, and MediaMTX pagination limits.
     *
     * @throws IllegalStateException when any setting is missing or out of valid bounds
     */
    public void validate() {
        if (!isPositive(schedulerDelay)
                || !isNonNegative(driftGrace)
                || !isNonNegative(orphanPlaybackGrace)
                || requiredObservations < 1
                || pageSize < 1
                || pageSize > 100
                || maxPages < 1
                || maxActionsPerPass < 1) {
            throw new IllegalStateException(
                    "Invalid stream.reconciliation configuration: require positive schedulerDelay,"
                            + " non-negative grace durations, requiredObservations >= 1,"
                            + " pageSize in 1..100, maxPages >= 1, and maxActionsPerPass >= 1");
        }
    }

    private boolean isPositive(Duration value) {
        return value != null && !value.isNegative() && !value.isZero();
    }

    private boolean isNonNegative(Duration value) {
        return value != null && !value.isNegative();
    }
}
