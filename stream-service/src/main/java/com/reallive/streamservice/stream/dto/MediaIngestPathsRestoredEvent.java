package com.reallive.streamservice.stream.dto;

/** Internal application event emitted after MediaMTX ingest paths are restored on startup. */
public record MediaIngestPathsRestoredEvent(
        int restoredChannels
) {}
