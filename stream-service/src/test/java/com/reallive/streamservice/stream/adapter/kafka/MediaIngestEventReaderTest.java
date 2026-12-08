package com.reallive.streamservice.stream.adapter.kafka;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertThrows;

import com.reallive.streamservice.common.exception.AppException;
import com.reallive.streamservice.common.exception.ErrorCode;
import com.reallive.streamservice.stream.mapper.MediaEventMapper;

import jakarta.validation.Validation;
import jakarta.validation.ValidatorFactory;

import org.junit.jupiter.api.AfterAll;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.NullAndEmptySource;
import org.junit.jupiter.params.provider.ValueSource;

import tools.jackson.databind.ObjectMapper;
import tools.jackson.databind.node.ObjectNode;

import java.nio.file.Files;
import java.nio.file.Path;
import java.time.Instant;
import java.util.UUID;

class MediaIngestEventReaderTest {

    private static final ValidatorFactory VALIDATORS = Validation.buildDefaultValidatorFactory();
    private final ObjectMapper mapper = new ObjectMapper();
    private final MediaIngestEventReader reader =
            new MediaIngestEventReader(mapper, VALIDATORS.getValidator(), new MediaEventMapper());

    @AfterAll
    static void closeValidators() {
        VALIDATORS.close();
    }

    @Test
    void readsSharedContractFixtureAndValidatesPartitionKey() throws Exception {
        Path contractPath = Path.of("docs/contracts/kafka/media-ingest-event.v1.json");
        if (!Files.exists(contractPath)) {
            contractPath = Path.of("../docs/contracts/kafka/media-ingest-event.v1.json");
        }
        String json = Files.readString(contractPath);
        String key = "8f1c9c60-3d2a-4c6e-9b41-5f7e2a1b3c4d";

        var message = reader.read(key, json);

        assertEquals(1, message.schemaVersion());
        assertEquals(UUID.fromString("c4b8f12e-9a71-4e2b-8f30-1a2b3c4d5e6f"), message.eventId());
        assertEquals("ONLINE", message.eventType());
        assertEquals("ingest/" + key, message.path());
        assertEquals(UUID.fromString("2e9a7b4c-6d1f-4a8e-b3c2-9f8e7d6c5b4a"), message.sourceId());
        assertEquals("rtmpConn", message.sourceType());
        assertEquals(Instant.parse("2026-12-07T15:30:00Z"), message.occurredAt());
    }

    @Test
    void acceptsOfflineAndRtmpsPayload() {
        UUID ingestKeyId = UUID.randomUUID();
        ObjectNode node = validPayload(ingestKeyId);
        node.put("eventType", "OFFLINE");
        node.put("sourceType", "rtmpsConn");

        var message = reader.read(ingestKeyId.toString(), node.toString());

        assertEquals("OFFLINE", message.eventType());
        assertEquals("rtmpsConn", message.sourceType());
    }

    @ParameterizedTest
    @NullAndEmptySource
    @ValueSource(strings = {"   ", "null", "[]", "{", "{\"eventType\":\"ONLINE\"}", "secret-jwt"})
    void malformedPayloadsRaiseSanitizedInvalidRequestError(String json) {
        var error =
                assertThrows(
                        AppException.class, () -> reader.read(UUID.randomUUID().toString(), json));
        assertEquals(ErrorCode.STREAM_REQUEST_INVALID, error.getErrorCode());
        assertFalse(error.getMessage().contains("secret-jwt"));
        assertNull(error.getCause());
    }

    @ParameterizedTest
    @ValueSource(
            strings = {
                "schemaVersion",
                "eventId",
                "eventType",
                "path",
                "sourceId",
                "sourceType",
                "occurredAt"
            })
    void missingRequiredFieldsAreRejected(String field) {
        UUID ingestKeyId = UUID.randomUUID();
        ObjectNode node = validPayload(ingestKeyId);
        node.remove(field);

        assertThrows(
                AppException.class, () -> reader.read(ingestKeyId.toString(), node.toString()));
    }

    @Test
    void rejectsUnsupportedSchemaVersionNonStringFieldsAndNonIngestPath() {
        UUID ingestKeyId = UUID.randomUUID();

        ObjectNode wrongVersion = validPayload(ingestKeyId).put("schemaVersion", 2);
        assertThrows(
                AppException.class,
                () -> reader.read(ingestKeyId.toString(), wrongVersion.toString()));

        ObjectNode stringVersion = validPayload(ingestKeyId).put("schemaVersion", "1");
        assertThrows(
                AppException.class,
                () -> reader.read(ingestKeyId.toString(), stringVersion.toString()));

        ObjectNode livePath = validPayload(ingestKeyId).put("path", "live/" + ingestKeyId);
        assertThrows(
                AppException.class, () -> reader.read(ingestKeyId.toString(), livePath.toString()));

        ObjectNode relaySource = validPayload(ingestKeyId).put("sourceType", "rtmpSource");
        assertThrows(
                AppException.class,
                () -> reader.read(ingestKeyId.toString(), relaySource.toString()));

        ObjectNode unknownEvent = validPayload(ingestKeyId).put("eventType", "READY");
        assertThrows(
                AppException.class,
                () -> reader.read(ingestKeyId.toString(), unknownEvent.toString()));
    }

    @Test
    void rejectsMissingMalformedOrMismatchedPartitionKey() {
        UUID ingestKeyId = UUID.randomUUID();
        String json = validPayload(ingestKeyId).toString();

        assertThrows(AppException.class, () -> reader.read(null, json));
        assertThrows(AppException.class, () -> reader.read("", json));
        assertThrows(AppException.class, () -> reader.read("not-a-uuid", json));
        assertThrows(AppException.class, () -> reader.read(UUID.randomUUID().toString(), json));
    }

    private ObjectNode validPayload(UUID ingestKeyId) {
        ObjectNode node = mapper.createObjectNode();
        node.put("schemaVersion", 1);
        node.put("eventId", UUID.randomUUID().toString());
        node.put("eventType", "ONLINE");
        node.put("path", "ingest/" + ingestKeyId);
        node.put("sourceId", UUID.randomUUID().toString());
        node.put("sourceType", "rtmpConn");
        node.put("occurredAt", "2026-12-07T15:30:00Z");
        return node;
    }
}
