# Shared Event Contracts

This directory contains versioned example payloads for events exchanged between services. These examples also serve as shared fixtures for serialization and deserialization tests.

| Example payload | Producer | Consumer |
| --- | --- | --- |
| [Email verification requested v1](kafka/email-verification-requested.v1.json) | User Service | Notification Service |
| [Media ingest event v1](kafka/media-ingest-event.v1.json) | Media Server | Stream Service |
| [Livestream thumbnail worker contract](thumbnail/README.md) | Stream Service / Media Worker | Media Worker / Stream Service |

The email verification example contains synthetic test values. Both services' `EmailVerificationRequestedMessageTest` classes read the same file to verify their Kafka message format. Run those tests from each service directory with `./mvnw -Dtest=EmailVerificationRequestedMessageTest test`; the repository's `docs/contracts` directory must be present.

## MediaMTX startup

The [MediaMTX startup callback](streaming/README.md) defines restoration of existing ingest paths after Media Server startup, preserving OBS stream keys.

## Authentication state

The [Auth State contract](Auth%20State.md) defines Redis authorities/status, JWT claims, error handling, committed synchronization and rollout/backfill.
