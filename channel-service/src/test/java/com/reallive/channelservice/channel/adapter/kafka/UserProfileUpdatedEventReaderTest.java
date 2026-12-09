package com.reallive.channelservice.channel.adapter.kafka;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertThrows;

import com.reallive.channelservice.common.exception.AppException;
import com.reallive.channelservice.common.exception.ErrorCode;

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
import java.util.Locale;
import java.util.UUID;

class UserProfileUpdatedEventReaderTest {

    private static final ValidatorFactory VALIDATORS = Validation.buildDefaultValidatorFactory();
    private final ObjectMapper mapper = new ObjectMapper();
    private final UserProfileUpdatedEventReader reader =
            new UserProfileUpdatedEventReader(mapper, VALIDATORS.getValidator());

    @AfterAll
    static void closeValidators() {
        VALIDATORS.close();
    }

    @Test
    void readsSharedContractFixtureAndValidatesPartitionKey() throws Exception {
        Path contractPath = Path.of("docs/contracts/kafka/user-profile-updated.v1.json");
        if (!Files.exists(contractPath)) {
            contractPath = Path.of("../docs/contracts/kafka/user-profile-updated.v1.json");
        }
        String json = Files.readString(contractPath);
        String key = "7e94d13e-ddd9-4ec6-bbba-abbb30d55c0a";

        var message = reader.read(key.toUpperCase(Locale.ROOT), json);

        assertEquals(1, message.schemaVersion());
        assertEquals(UUID.fromString("f1c3b7a2-4d8e-4c19-9a0b-7e6d5c4b3a21"), message.eventId());
        assertEquals(UUID.fromString(key), message.userId());
        assertEquals(
                UUID.fromString("58c7d687-7219-4adc-8821-e3e82e796b02"), message.streamerId());
        assertEquals("Streamer Display Name", message.displayName());
        assertEquals(
                "https://images.example.com/avatars/7e94d13e-ddd9-4ec6-bbba-abbb30d55c0a/avatar.png",
                message.avatarUrl());
        assertEquals(2L, message.profileVersion());
        assertEquals(Instant.parse("2026-12-09T15:30:00Z"), message.occurredAt());
    }

    @Test
    void acceptsNullableStreamerIdNullableAndEmptyAvatarUrlAndHttpUrl() {
        UUID userId = UUID.randomUUID();
        ObjectNode nullStreamerAndAvatar = validPayload(userId);
        nullStreamerAndAvatar.putNull("streamerId");
        nullStreamerAndAvatar.putNull("avatarUrl");

        var first = reader.read(userId.toString(), nullStreamerAndAvatar.toString());
        assertNull(first.streamerId());
        assertNull(first.avatarUrl());

        ObjectNode emptyAvatar = validPayload(userId);
        emptyAvatar.remove("streamerId");
        emptyAvatar.put("avatarUrl", "");

        var second = reader.read(userId.toString(), emptyAvatar.toString());
        assertNull(second.streamerId());
        assertEquals("", second.avatarUrl());

        ObjectNode httpAvatar = validPayload(userId);
        httpAvatar.put("avatarUrl", "http://localhost:9000/avatars/user.png");
        httpAvatar.putNull("displayName");

        var third = reader.read(userId.toString(), httpAvatar.toString());
        assertNull(third.displayName());
        assertEquals("http://localhost:9000/avatars/user.png", third.avatarUrl());
    }

    @ParameterizedTest
    @NullAndEmptySource
    @ValueSource(strings = {"   ", "null", "[]", "{", "{\"schemaVersion\":1}", "secret-jwt"})
    void malformedPayloadsRaiseSanitizedInvalidRequestError(String json) {
        var error =
                assertThrows(
                        AppException.class, () -> reader.read(UUID.randomUUID().toString(), json));
        assertEquals(ErrorCode.CHANNEL_REQUEST_INVALID, error.getErrorCode());
        assertFalse(error.getMessage().contains("secret-jwt"));
        assertNull(error.getCause());
    }

    @ParameterizedTest
    @ValueSource(
            strings = {"schemaVersion", "eventId", "userId", "profileVersion", "occurredAt"})
    void missingRequiredFieldsAreRejected(String field) {
        UUID userId = UUID.randomUUID();
        ObjectNode node = validPayload(userId);
        node.remove(field);

        assertInvalid(userId.toString(), node.toString());
    }

    @Test
    void rejectsInvalidVersionsTypesLengthsAndAvatarUrls() {
        UUID userId = UUID.randomUUID();
        String key = userId.toString();

        assertInvalid(key, validPayload(userId).put("schemaVersion", 0).toString());
        assertInvalid(key, validPayload(userId).put("schemaVersion", 2).toString());
        assertInvalid(key, validPayload(userId).put("schemaVersion", "1").toString());
        assertInvalid(key, validPayload(userId).put("schemaVersion", 1.5).toString());
        assertInvalid(key, validPayload(userId).put("profileVersion", 0).toString());
        assertInvalid(key, validPayload(userId).put("profileVersion", -2).toString());
        assertInvalid(key, validPayload(userId).put("profileVersion", "2").toString());
        assertInvalid(key, validPayload(userId).put("profileVersion", 2.5).toString());
        assertInvalid(key, validPayload(userId).put("displayName", 123).toString());
        assertInvalid(key, validPayload(userId).put("avatarUrl", 456).toString());
        assertInvalid(key, validPayload(userId).put("displayName", "a".repeat(101)).toString());
        assertInvalid(
                key,
                validPayload(userId)
                        .put("avatarUrl", "https://example.com/" + "a".repeat(481))
                        .toString());
        assertInvalid(key, validPayload(userId).put("occurredAt", "not-an-instant").toString());
        assertInvalid(key, validPayload(userId).put("streamerId", "not-a-uuid").toString());
    }

    @ParameterizedTest
    @ValueSource(
            strings = {
                " ",
                "\t",
                "/avatars/a.png",
                "ftp://example.com/a.png",
                "https://",
                "https:///a.png",
                "https://example.com/a b",
                "https://example.com:65536/a.png"
            })
    void rejectsMalformedOrNonHttpAvatarUrls(String avatarUrl) {
        UUID userId = UUID.randomUUID();
        ObjectNode node = validPayload(userId).put("avatarUrl", avatarUrl);

        assertInvalid(userId.toString(), node.toString());
    }

    @Test
    void rejectsMissingBlankMalformedOrMismatchedPartitionKey() {
        UUID userId = UUID.randomUUID();
        String json = validPayload(userId).toString();

        assertInvalid(null, json);
        assertInvalid("", json);
        assertInvalid(" ", json);
        assertInvalid("not-a-uuid", json);
        assertInvalid(UUID.randomUUID().toString(), json);
    }

    private void assertInvalid(String key, String json) {
        AppException error = assertThrows(AppException.class, () -> reader.read(key, json));
        assertEquals(ErrorCode.CHANNEL_REQUEST_INVALID, error.getErrorCode());
    }

    private ObjectNode validPayload(UUID userId) {
        ObjectNode node = mapper.createObjectNode();
        node.put("schemaVersion", 1);
        node.put("eventId", UUID.randomUUID().toString());
        node.put("userId", userId.toString());
        node.put("streamerId", UUID.randomUUID().toString());
        node.put("displayName", "Streamer Display Name");
        node.put("avatarUrl", "https://images.example.com/avatars/avatar.png");
        node.put("profileVersion", 2);
        node.put("occurredAt", "2026-12-09T15:30:00Z");
        return node;
    }
}
