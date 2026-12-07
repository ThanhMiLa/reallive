package com.reallive.streamservice.stream.configuration;

import lombok.AccessLevel;
import lombok.Data;
import lombok.experimental.FieldDefaults;

import org.springframework.boot.context.properties.ConfigurationProperties;

import java.time.Duration;

@Data
@FieldDefaults(level = AccessLevel.PRIVATE)
@ConfigurationProperties(prefix = "stream.ccu")
public class CcuProperties {

    boolean enabled = false;
    Duration activeWindow = Duration.ofSeconds(30);
    Duration keySafetyTtl = Duration.ofSeconds(120);
    Duration closedRetention = Duration.ofMinutes(10);
    Duration maxFutureSkew = Duration.ofSeconds(5);

    public void validate() {
        if (!isPositive(activeWindow)
                || !isPositive(keySafetyTtl)
                || !isPositive(closedRetention)
                || maxFutureSkew == null
                || maxFutureSkew.isNegative()) {
            throw new IllegalStateException(
                    "Invalid stream.ccu configuration: durations must be positive and maxFutureSkew non-negative");
        }
        if (keySafetyTtl.compareTo(activeWindow) < 0) {
            throw new IllegalStateException(
                    "Invalid stream.ccu configuration: keySafetyTtl must be >= activeWindow");
        }
    }

    private boolean isPositive(Duration value) {
        return value != null && !value.isNegative() && !value.isZero();
    }
}
