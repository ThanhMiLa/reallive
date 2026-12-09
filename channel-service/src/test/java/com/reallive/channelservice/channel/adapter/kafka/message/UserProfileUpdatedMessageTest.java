package com.reallive.channelservice.channel.adapter.kafka.message;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertTrue;

import jakarta.validation.Validation;
import jakarta.validation.Validator;
import jakarta.validation.ValidatorFactory;

import org.junit.jupiter.api.AfterAll;
import org.junit.jupiter.api.Test;

import tools.jackson.databind.ObjectMapper;

import java.nio.file.Files;
import java.nio.file.Path;
import java.time.Instant;
import java.util.UUID;

class UserProfileUpdatedMessageTest {

    private static final ValidatorFactory VALIDATOR_FACTORY =
            Validation.buildDefaultValidatorFactory();
    private final Validator validator = VALIDATOR_FACTORY.getValidator();
    private final ObjectMapper objectMapper = new ObjectMapper();

    @AfterAll
    static void closeValidatorFactory() {
        VALIDATOR_FACTORY.close();
    }

    @Test
    void deserializesAndValidatesSharedKafkaContractFixture() throws Exception {
        Path contractPath = Path.of("docs/contracts/kafka/user-profile-updated.v1.json");
        if (!Files.exists(contractPath)) {
            contractPath = Path.of("../docs/contracts/kafka/user-profile-updated.v1.json");
        }
        String json = Files.readString(contractPath);

        UserProfileUpdatedMessage message =
                objectMapper.readValue(json, UserProfileUpdatedMessage.class);

        assertTrue(validator.validate(message).isEmpty());
        assertEquals(1, message.schemaVersion());
        assertEquals(UUID.fromString("f1c3b7a2-4d8e-4c19-9a0b-7e6d5c4b3a21"), message.eventId());
        assertEquals(UUID.fromString("7e94d13e-ddd9-4ec6-bbba-abbb30d55c0a"), message.userId());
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
    void validatesSchemaVersionBoundsLengthsAndRequiredFields() {
        UUID eventId = UUID.randomUUID();
        UUID userId = UUID.randomUUID();
        Instant now = Instant.now();

        UserProfileUpdatedMessage validWithoutOptionalFields =
                new UserProfileUpdatedMessage(1, eventId, userId, null, null, null, 1L, now);
        assertTrue(validator.validate(validWithoutOptionalFields).isEmpty());

        assertFalse(
                validator
                        .validate(
                                new UserProfileUpdatedMessage(
                                        0, eventId, userId, null, "Name", null, 1L, now))
                        .isEmpty());
        assertFalse(
                validator
                        .validate(
                                new UserProfileUpdatedMessage(
                                        2, eventId, userId, null, "Name", null, 1L, now))
                        .isEmpty());
        assertFalse(
                validator
                        .validate(
                                new UserProfileUpdatedMessage(
                                        1, null, userId, null, "Name", null, 1L, now))
                        .isEmpty());
        assertFalse(
                validator
                        .validate(
                                new UserProfileUpdatedMessage(
                                        1, eventId, null, null, "Name", null, 1L, now))
                        .isEmpty());
        assertFalse(
                validator
                        .validate(
                                new UserProfileUpdatedMessage(
                                        1, eventId, userId, null, "a".repeat(101), null, 1L, now))
                        .isEmpty());
        assertFalse(
                validator
                        .validate(
                                new UserProfileUpdatedMessage(
                                        1,
                                        eventId,
                                        userId,
                                        null,
                                        "Name",
                                        "https://example.com/" + "a".repeat(481),
                                        1L,
                                        now))
                        .isEmpty());
        assertFalse(
                validator
                        .validate(
                                new UserProfileUpdatedMessage(
                                        1, eventId, userId, null, "Name", null, 0L, now))
                        .isEmpty());
        assertFalse(
                validator
                        .validate(
                                new UserProfileUpdatedMessage(
                                        1, eventId, userId, null, "Name", null, 1L, null))
                        .isEmpty());
    }
}
