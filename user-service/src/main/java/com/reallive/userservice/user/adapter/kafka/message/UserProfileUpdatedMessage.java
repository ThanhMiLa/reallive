package com.reallive.userservice.user.adapter.kafka.message;

import java.time.Instant;
import java.util.UUID;

/** Kafka JSON contract for user profile synchronization events. */
public record UserProfileUpdatedMessage(
        int schemaVersion,
        UUID eventId,
        UUID userId,
        UUID streamerId,
        String displayName,
        String avatarUrl,
        long profileVersion,
        Instant occurredAt
) {}
