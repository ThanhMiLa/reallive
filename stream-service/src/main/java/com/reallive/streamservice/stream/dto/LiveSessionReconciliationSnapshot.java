package com.reallive.streamservice.stream.dto;

import com.reallive.streamservice.stream.entity.enums.MediaSourceType;

import java.util.UUID;

/** Snapshot of an active LIVE session used during MediaMTX state reconciliation. */
public record LiveSessionReconciliationSnapshot(
        UUID sessionId,
        UUID channelId,
        UUID ingestKeyId,
        UUID mediaSourceId,
        MediaSourceType mediaSourceType
) {}
