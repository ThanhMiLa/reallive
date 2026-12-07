package com.reallive.streamservice.stream.dto.request;

import jakarta.validation.Valid;
import jakarta.validation.constraints.NotEmpty;
import jakarta.validation.constraints.NotNull;
import jakarta.validation.constraints.Positive;
import jakarta.validation.constraints.Size;

import java.util.List;
import java.util.UUID;

public record ViewerHeartbeatBatchRequest(
        @NotNull
        @Positive
        Long sentAtMs,
        @NotNull
        @Size(max = 100)
        List<@NotNull @Valid SessionHeartbeats> sessions
) {

    public record SessionHeartbeats(
            @NotNull
            UUID sessionId,
            @NotNull
            @NotEmpty
            @Size(max = 2000)
            List<@NotNull @Valid ViewerObservation> viewers
    ) {}

    public record ViewerObservation(
            @NotNull
            UUID userId,
            @NotNull
            @Positive
            Long seenAtMs
    ) {}
}
