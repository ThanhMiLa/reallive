package com.reallive.userservice.user.adapter.kafka;

import com.reallive.userservice.user.adapter.kafka.message.UserProfileUpdatedMessage;
import org.apache.kafka.clients.producer.ProducerRecord;
import org.apache.kafka.clients.producer.RecordMetadata;
import org.apache.kafka.common.TopicPartition;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.extension.ExtendWith;
import org.mockito.ArgumentCaptor;
import org.springframework.boot.test.system.CapturedOutput;
import org.springframework.boot.test.system.OutputCaptureExtension;
import org.springframework.kafka.core.KafkaTemplate;
import org.springframework.kafka.support.SendResult;
import org.springframework.test.util.ReflectionTestUtils;
import tools.jackson.databind.JsonNode;
import tools.jackson.databind.ObjectMapper;
import tools.jackson.databind.json.JsonMapper;

import java.time.Instant;
import java.util.UUID;
import java.util.concurrent.CompletableFuture;

import static org.junit.jupiter.api.Assertions.assertDoesNotThrow;
import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertTrue;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.ArgumentMatchers.anyString;
import static org.mockito.ArgumentMatchers.eq;
import static org.mockito.Mockito.mock;
import static org.mockito.Mockito.verify;
import static org.mockito.Mockito.verifyNoInteractions;
import static org.mockito.Mockito.when;

@ExtendWith(OutputCaptureExtension.class)
class KafkaUserProfileEventPublisherTest {

    private static final String TOPIC = "test.user.profile.updated.v1";

    private KafkaTemplate<String, String> template;
    private final ObjectMapper mapper = JsonMapper.builder().build();
    private KafkaUserProfileEventPublisher publisher;
    private UserProfileUpdatedMessage message;

    @BeforeEach
    @SuppressWarnings("unchecked")
    void setUp() {
        template = mock(KafkaTemplate.class);
        publisher = new KafkaUserProfileEventPublisher(template, mapper);
        ReflectionTestUtils.setField(publisher, "topic", TOPIC);
        message = new UserProfileUpdatedMessage(
                1,
                UUID.randomUUID(),
                UUID.randomUUID(),
                UUID.randomUUID(),
                "Streamer Name",
                "https://images.example.com/avatars/avatar.png",
                3L,
                Instant.parse("2026-12-09T15:30:00Z"));
    }

    @Test
    void publishesJsonWithUserIdPartitionKeyAndLogsBrokerAck(CapturedOutput output) {
        RecordMetadata metadata = new RecordMetadata(new TopicPartition(TOPIC, 2), 42L, 0, 0L, 0, 0);
        SendResult<String, String> sendResult = new SendResult<>(
                new ProducerRecord<>(TOPIC, message.userId().toString(), "{}"), metadata);
        when(template.send(anyString(), anyString(), anyString()))
                .thenReturn(CompletableFuture.completedFuture(sendResult));

        assertDoesNotThrow(() -> publisher.publish(message));

        ArgumentCaptor<String> payloadCaptor = ArgumentCaptor.forClass(String.class);
        verify(template).send(eq(TOPIC), eq(message.userId().toString()), payloadCaptor.capture());
        JsonNode json = mapper.readTree(payloadCaptor.getValue());
        assertEquals(1, json.get("schemaVersion").asInt());
        assertEquals(message.eventId().toString(), json.get("eventId").asString());
        assertEquals(message.userId().toString(), json.get("userId").asString());
        assertEquals(message.streamerId().toString(), json.get("streamerId").asString());
        assertEquals("Streamer Name", json.get("displayName").asString());
        assertEquals("https://images.example.com/avatars/avatar.png", json.get("avatarUrl").asString());
        assertEquals(3L, json.get("profileVersion").asLong());
        assertEquals("2026-12-09T15:30:00Z", json.get("occurredAt").asString());

        String logs = output.getAll();
        assertTrue(logs.contains("INFO"));
        assertTrue(logs.contains("topic=" + TOPIC));
        assertTrue(logs.contains("partition=2"));
        assertTrue(logs.contains("offset=42"));
        assertTrue(logs.contains("eventId=" + message.eventId()));
        assertTrue(logs.contains("userId=" + message.userId()));
        assertTrue(logs.contains("profileVersion=3"));
    }

    @Test
    void logsAsyncDeliveryFailureWithoutThrowing(CapturedOutput output) {
        when(template.send(anyString(), anyString(), anyString()))
                .thenReturn(CompletableFuture.failedFuture(new IllegalStateException("broker down")));

        assertDoesNotThrow(() -> publisher.publish(message));

        String logs = output.getAll();
        assertTrue(logs.contains("ERROR"));
        assertTrue(logs.contains("eventId=" + message.eventId()));
        assertTrue(logs.contains("userId=" + message.userId()));
        assertTrue(logs.contains("profileVersion=3"));
        assertTrue(logs.contains("broker down"));
    }

    @Test
    void catchesSerializationFailureWithoutThrowing(CapturedOutput output) {
        ObjectMapper failingMapper = mock(ObjectMapper.class);
        when(failingMapper.writeValueAsString(any())).thenThrow(new IllegalStateException("serialization failed"));
        publisher = new KafkaUserProfileEventPublisher(template, failingMapper);
        ReflectionTestUtils.setField(publisher, "topic", TOPIC);

        assertDoesNotThrow(() -> publisher.publish(message));

        verifyNoInteractions(template);
        String logs = output.getAll();
        assertTrue(logs.contains("ERROR"));
        assertTrue(logs.contains("eventId=" + message.eventId()));
        assertTrue(logs.contains("userId=" + message.userId()));
        assertTrue(logs.contains("profileVersion=3"));
        assertTrue(logs.contains("serialization failed"));
    }

    @Test
    void catchesSynchronousKafkaSendFailureWithoutThrowing(CapturedOutput output) {
        when(template.send(anyString(), anyString(), anyString()))
                .thenThrow(new IllegalStateException("kafka unavailable"));

        assertDoesNotThrow(() -> publisher.publish(message));

        String logs = output.getAll();
        assertTrue(logs.contains("ERROR"));
        assertTrue(logs.contains("eventId=" + message.eventId()));
        assertTrue(logs.contains("userId=" + message.userId()));
        assertTrue(logs.contains("profileVersion=3"));
        assertTrue(logs.contains("kafka unavailable"));
    }

    @Test
    void skipsBlankTopicAndInvalidMessagesWithoutThrowing(CapturedOutput output) {
        ReflectionTestUtils.setField(publisher, "topic", " ");
        assertDoesNotThrow(() -> publisher.publish(message));

        ReflectionTestUtils.setField(publisher, "topic", TOPIC);
        assertDoesNotThrow(() -> publisher.publish(null));
        assertDoesNotThrow(() -> publisher.publish(new UserProfileUpdatedMessage(
                1, UUID.randomUUID(), null, null, "Name", null, 1L, Instant.now())));

        verifyNoInteractions(template);
        assertTrue(output.getAll().contains("ERROR"));
    }
}
