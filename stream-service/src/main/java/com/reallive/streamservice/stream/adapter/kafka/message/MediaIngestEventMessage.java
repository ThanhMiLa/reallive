package com.reallive.streamservice.stream.adapter.kafka.message;

import jakarta.validation.constraints.Max;
import jakarta.validation.constraints.Min;
import jakarta.validation.constraints.NotNull;
import jakarta.validation.constraints.Pattern;

import java.time.Instant;
import java.util.UUID;

public record MediaIngestEventMessage(
        @NotNull
        @Min(1)
        @Max(1)
        Integer schemaVersion,

        @NotNull
        UUID eventId,

        @NotNull
        @Pattern(regexp = "ONLINE|OFFLINE")
        String eventType,

        @NotNull
        @Pattern(regexp = "ingest/[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}")
        String path,

        @NotNull
        UUID sourceId,

        @NotNull
        @Pattern(regexp = "rtmpConn|rtmpsConn")
        String sourceType,

        @NotNull
        Instant occurredAt
) {}
