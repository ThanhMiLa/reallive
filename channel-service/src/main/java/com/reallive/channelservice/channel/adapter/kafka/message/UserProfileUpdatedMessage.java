package com.reallive.channelservice.channel.adapter.kafka.message;

import jakarta.validation.constraints.Max;
import jakarta.validation.constraints.Min;
import jakarta.validation.constraints.NotNull;
import jakarta.validation.constraints.Size;

import java.time.Instant;
import java.util.UUID;

public record UserProfileUpdatedMessage(
        @Min(1)
        @Max(1)
        int schemaVersion,

        @NotNull
        UUID eventId,

        @NotNull
        UUID userId,

        UUID streamerId,

        @Size(max = 100)
        String displayName,

        @Size(max = 500)
        String avatarUrl,

        @Min(1)
        long profileVersion,

        @NotNull
        Instant occurredAt
) {}
