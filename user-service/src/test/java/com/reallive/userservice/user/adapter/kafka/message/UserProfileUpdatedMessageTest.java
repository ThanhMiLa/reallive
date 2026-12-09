package com.reallive.userservice.user.adapter.kafka.message;

import org.junit.jupiter.api.Test;
import tools.jackson.databind.json.JsonMapper;

import java.nio.file.Files;
import java.nio.file.Path;
import java.time.Instant;
import java.util.UUID;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNull;

class UserProfileUpdatedMessageTest {

    private final JsonMapper objectMapper = JsonMapper.builder().build();

    @Test
    void serializesToSharedKafkaContract() throws Exception {
        String json = objectMapper.writeValueAsString(message());

        assertEquals(objectMapper.readTree(contractJson()), objectMapper.readTree(json));
    }

    @Test
    void deserializesSharedKafkaContract() throws Exception {
        UserProfileUpdatedMessage decoded = objectMapper.readValue(
                contractJson(), UserProfileUpdatedMessage.class);

        assertEquals(message(), decoded);
    }

    @Test
    void supportsNullStreamerIdAndAvatarUrlForNonStreamers() throws Exception {
        UserProfileUpdatedMessage viewerMessage = new UserProfileUpdatedMessage(
                1,
                UUID.fromString("f1c3b7a2-4d8e-4c19-9a0b-7e6d5c4b3a21"),
                UUID.fromString("7e94d13e-ddd9-4ec6-bbba-abbb30d55c0a"),
                null,
                "Viewer Display Name",
                null,
                1L,
                Instant.parse("2026-12-09T15:30:00Z"));

        String json = objectMapper.writeValueAsString(viewerMessage);
        UserProfileUpdatedMessage decoded = objectMapper.readValue(json, UserProfileUpdatedMessage.class);

        assertEquals(viewerMessage, decoded);
        assertNull(decoded.streamerId());
        assertNull(decoded.avatarUrl());
    }

    private String contractJson() throws Exception {
        Path contract = Path.of(System.getProperty("basedir", "."),
                "../docs/contracts/kafka/user-profile-updated.v1.json");
        return Files.readString(contract);
    }

    private UserProfileUpdatedMessage message() {
        return new UserProfileUpdatedMessage(
                1,
                UUID.fromString("f1c3b7a2-4d8e-4c19-9a0b-7e6d5c4b3a21"),
                UUID.fromString("7e94d13e-ddd9-4ec6-bbba-abbb30d55c0a"),
                UUID.fromString("58c7d687-7219-4adc-8821-e3e82e796b02"),
                "Streamer Display Name",
                "https://images.example.com/avatars/7e94d13e-ddd9-4ec6-bbba-abbb30d55c0a/avatar.png",
                2L,
                Instant.parse("2026-12-09T15:30:00Z"));
    }
}
