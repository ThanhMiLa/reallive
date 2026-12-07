package com.reallive.streamservice.stream.dto;

import com.reallive.streamservice.stream.entity.enums.StreamSessionStatus;

import java.util.UUID;

/**
 * Contains stream identity, owner, and status needed to validate viewer heartbeat batches.
 */
public record StreamPresenceSessionSnapshot(
        UUID id,
        UUID ownerUserId,
        StreamSessionStatus status
) {}
