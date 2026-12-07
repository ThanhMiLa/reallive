package com.reallive.streamservice.stream.adapter.kafka;

import static org.awaitility.Awaitility.await;
import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertTrue;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.Mockito.times;
import static org.mockito.Mockito.verify;
import static org.mockito.Mockito.verifyNoInteractions;
import static org.mockito.Mockito.when;

import com.reallive.streamservice.common.exception.AppException;
import com.reallive.streamservice.common.exception.ErrorCode;
import com.reallive.streamservice.stream.MediaTestSupport;
import com.reallive.streamservice.stream.adapter.kafka.message.MediaIngestEventMessage;
import com.reallive.streamservice.stream.configuration.MediaIngestKafkaProperties;
import com.reallive.streamservice.stream.dto.MediaEventOutcome;
import com.reallive.streamservice.stream.dto.MediaIngestEventCommand;
import com.reallive.streamservice.stream.dto.response.MediaEventResponse;
import com.reallive.streamservice.stream.entity.enums.MediaSourceType;
import com.reallive.streamservice.stream.entity.enums.StreamSessionStatus;
import com.reallive.streamservice.stream.service.StreamMediaLifecycleService;

import org.apache.kafka.clients.admin.Admin;
import org.apache.kafka.clients.admin.AdminClientConfig;
import org.apache.kafka.clients.consumer.ConsumerRecord;
import org.apache.kafka.clients.producer.RecordMetadata;
import org.apache.kafka.common.TopicPartition;
import org.apache.kafka.common.serialization.StringDeserializer;
import org.junit.jupiter.api.Test;
import org.mockito.ArgumentCaptor;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.kafka.autoconfigure.KafkaProperties;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.kafka.config.KafkaListenerEndpointRegistry;
import org.springframework.kafka.core.DefaultKafkaConsumerFactory;
import org.springframework.kafka.core.KafkaTemplate;
import org.springframework.kafka.listener.ContainerProperties;
import org.springframework.kafka.test.EmbeddedKafkaBroker;
import org.springframework.kafka.test.context.EmbeddedKafka;
import org.springframework.kafka.test.utils.KafkaTestUtils;
import org.springframework.test.annotation.DirtiesContext;
import org.springframework.test.context.ActiveProfiles;
import org.springframework.test.context.DynamicPropertyRegistry;
import org.springframework.test.context.DynamicPropertySource;
import org.springframework.test.context.bean.override.mockito.MockitoBean;

import tools.jackson.databind.ObjectMapper;

import java.time.Duration;
import java.time.Instant;
import java.time.ZoneOffset;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.UUID;
import java.util.concurrent.TimeUnit;

@SpringBootTest(
        webEnvironment = SpringBootTest.WebEnvironment.NONE,
        properties = {
            "spring.kafka.admin.auto-create=true",
            "spring.kafka.listener.auto-startup=true",
            "stream.media.ingest-kafka.consumer-enabled=true",
            "stream.media.ingest-kafka.max-retries=1",
            "stream.media.ingest-kafka.retry-backoff-ms=50"
        })
@ActiveProfiles("test")
@EmbeddedKafka(partitions = 3, bootstrapServersProperty = "spring.kafka.bootstrap-servers")
@DirtiesContext
class MediaIngestEventConsumerIntegrationTest {

    private static final String GROUP = "stream-media-ingest-test-" + UUID.randomUUID();

    @Autowired private KafkaTemplate<String, String> kafka;
    @Autowired private MediaIngestKafkaProperties properties;
    @Autowired private EmbeddedKafkaBroker broker;
    @Autowired private KafkaListenerEndpointRegistry registry;
    @Autowired private KafkaProperties kafkaProperties;
    @Autowired private ObjectMapper mapper;
    @MockitoBean private StreamMediaLifecycleService lifecycleService;

    @DynamicPropertySource
    static void configure(DynamicPropertyRegistry registry) {
        MediaTestSupport.register(registry);
        registry.add("spring.kafka.consumer.group-id", () -> GROUP);
    }

    @Test
    void topicsAndContainerAckModeAreConfiguredForOrderedManualCommit() throws Exception {
        var container = registry.getListenerContainer("stream-media-ingest-events");
        assertNotNull(container);
        assertEquals(
                ContainerProperties.AckMode.RECORD,
                container.getContainerProperties().getAckMode());
        assertEquals(Boolean.FALSE, kafkaProperties.getConsumer().getEnableAutoCommit());

        try (Admin admin =
                Admin.create(
                        Map.of(
                                AdminClientConfig.BOOTSTRAP_SERVERS_CONFIG,
                                broker.getBrokersAsString()))) {
            Set<String> topicNames = admin.listTopics().names().get(5, TimeUnit.SECONDS);
            assertTrue(topicNames.contains(properties.getTopic()));
            assertTrue(topicNames.contains(properties.getDeadLetterTopic()));
        }
    }

    @Test
    void routesOnlineAndOfflineEventsToLifecycleServiceAndCommitsOffsets() throws Exception {
        UUID ingestKeyId = UUID.randomUUID();
        UUID onlineEventId = UUID.randomUUID();
        UUID offlineEventId = UUID.randomUUID();
        UUID sourceId = UUID.randomUUID();
        Instant onlineAt = Instant.parse("2026-12-07T15:30:00Z");
        Instant offlineAt = Instant.parse("2026-12-07T15:35:00Z");
        UUID streamId = UUID.randomUUID();

        when(lifecycleService.onOnline(any()))
                .thenReturn(
                        new MediaEventResponse(
                                streamId,
                                onlineEventId,
                                MediaEventOutcome.APPLIED,
                                StreamSessionStatus.LIVE));
        when(lifecycleService.onOffline(any()))
                .thenReturn(
                        new MediaEventResponse(
                                streamId,
                                offlineEventId,
                                MediaEventOutcome.APPLIED,
                                StreamSessionStatus.RECONNECTING));

        var online =
                new MediaIngestEventMessage(
                        1,
                        onlineEventId,
                        "ONLINE",
                        "ingest/" + ingestKeyId,
                        sourceId,
                        "rtmpConn",
                        onlineAt);
        var offline =
                new MediaIngestEventMessage(
                        1,
                        offlineEventId,
                        "OFFLINE",
                        "ingest/" + ingestKeyId,
                        sourceId,
                        "rtmpsConn",
                        offlineAt);

        RecordMetadata onlineMeta = publish(ingestKeyId.toString(), mapper.writeValueAsString(online));
        RecordMetadata offlineMeta =
                publish(ingestKeyId.toString(), mapper.writeValueAsString(offline));
        assertEquals(onlineMeta.partition(), offlineMeta.partition());

        await().atMost(Duration.ofSeconds(10)).until(() -> committed(offlineMeta));

        var onlineCaptor = ArgumentCaptor.forClass(MediaIngestEventCommand.class);
        verify(lifecycleService).onOnline(onlineCaptor.capture());
        assertEquals(ingestKeyId, onlineCaptor.getValue().ingestKeyId());
        assertEquals(onlineEventId, onlineCaptor.getValue().mediaEventId());
        assertEquals(sourceId, onlineCaptor.getValue().mediaSourceId());
        assertEquals(MediaSourceType.RTMP_CONN, onlineCaptor.getValue().mediaSourceType());
        assertEquals(onlineAt.atZone(ZoneOffset.UTC).toLocalDateTime(), onlineCaptor.getValue().occurredAt());

        var offlineCaptor = ArgumentCaptor.forClass(MediaIngestEventCommand.class);
        verify(lifecycleService).onOffline(offlineCaptor.capture());
        assertEquals(ingestKeyId, offlineCaptor.getValue().ingestKeyId());
        assertEquals(offlineEventId, offlineCaptor.getValue().mediaEventId());
        assertEquals(MediaSourceType.RTMPS_CONN, offlineCaptor.getValue().mediaSourceType());
    }

    @Test
    void invalidPayloadAndMismatchedPartitionKeyGoDirectlyToDltWithoutRetry() throws Exception {
        UUID ingestKeyId = UUID.randomUUID();
        String brokenPayload = "{invalid-json-" + UUID.randomUUID();
        String mismatchedJson =
                mapper.writeValueAsString(
                        new MediaIngestEventMessage(
                                1,
                                UUID.randomUUID(),
                                "ONLINE",
                                "ingest/" + ingestKeyId,
                                UUID.randomUUID(),
                                "rtmpConn",
                                Instant.now()));
        String brokenKey = "bad-key-" + UUID.randomUUID();
        String wrongUuidKey = UUID.randomUUID().toString();

        RecordMetadata brokenMeta = publish(brokenKey, brokenPayload);
        RecordMetadata mismatchedMeta = publish(wrongUuidKey, mismatchedJson);

        ConsumerRecord<String, String> brokenDlt = deadLetter(brokenPayload);
        ConsumerRecord<String, String> mismatchedDlt = deadLetter(mismatchedJson);
        assertEquals(brokenKey, brokenDlt.key());
        assertEquals(brokenMeta.partition(), brokenDlt.partition());
        assertEquals(wrongUuidKey, mismatchedDlt.key());
        assertEquals(mismatchedMeta.partition(), mismatchedDlt.partition());

        await().atMost(Duration.ofSeconds(10)).until(() -> committed(brokenMeta) && committed(mismatchedMeta));
        verifyNoInteractions(lifecycleService);
    }

    @Test
    void retryableFailureRetriesThenSucceedsWithoutDeadLettering() throws Exception {
        UUID ingestKeyId = UUID.randomUUID();
        UUID eventId = UUID.randomUUID();
        var message =
                new MediaIngestEventMessage(
                        1,
                        eventId,
                        "ONLINE",
                        "ingest/" + ingestKeyId,
                        UUID.randomUUID(),
                        "rtmpConn",
                        Instant.now());

        when(lifecycleService.onOnline(any()))
                .thenThrow(new AppException(ErrorCode.MEDIA_SERVER_UNAVAILABLE))
                .thenReturn(
                        new MediaEventResponse(
                                UUID.randomUUID(),
                                eventId,
                                MediaEventOutcome.APPLIED,
                                StreamSessionStatus.LIVE));

        RecordMetadata metadata = publish(ingestKeyId.toString(), mapper.writeValueAsString(message));
        await().atMost(Duration.ofSeconds(10)).until(() -> committed(metadata));
        verify(lifecycleService, times(2)).onOnline(any());
    }

    @Test
    void exhaustedRetriesMoveRecordToDeadLetterTopic() throws Exception {
        UUID ingestKeyId = UUID.randomUUID();
        String payload =
                mapper.writeValueAsString(
                        new MediaIngestEventMessage(
                                1,
                                UUID.randomUUID(),
                                "OFFLINE",
                                "ingest/" + ingestKeyId,
                                UUID.randomUUID(),
                                "rtmpConn",
                                Instant.now()));

        when(lifecycleService.onOffline(any()))
                .thenThrow(new AppException(ErrorCode.MEDIA_SERVER_UNAVAILABLE));

        RecordMetadata metadata = publish(ingestKeyId.toString(), payload);
        ConsumerRecord<String, String> dltRecord = deadLetter(payload);
        assertEquals(ingestKeyId.toString(), dltRecord.key());
        assertEquals(metadata.partition(), dltRecord.partition());

        await().atMost(Duration.ofSeconds(10)).until(() -> committed(metadata));
        verify(lifecycleService, times(2)).onOffline(any());
    }

    private RecordMetadata publish(String key, String payload) throws Exception {
        return kafka.send(properties.getTopic(), key, payload)
                .get(10, TimeUnit.SECONDS)
                .getRecordMetadata();
    }

    private boolean committed(RecordMetadata metadata) throws Exception {
        try (Admin admin =
                Admin.create(
                        Map.of(
                                AdminClientConfig.BOOTSTRAP_SERVERS_CONFIG,
                                broker.getBrokersAsString()))) {
            var offset =
                    admin.listConsumerGroupOffsets(GROUP)
                            .partitionsToOffsetAndMetadata()
                            .get(5, TimeUnit.SECONDS)
                            .get(new TopicPartition(metadata.topic(), metadata.partition()));
            return offset != null && offset.offset() > metadata.offset();
        }
    }

    private ConsumerRecord<String, String> deadLetter(String payload) {
        var config = KafkaTestUtils.consumerProps(broker, "dlt-observer-" + UUID.randomUUID(), false);
        try (var consumer =
                new DefaultKafkaConsumerFactory<>(
                                config, new StringDeserializer(), new StringDeserializer())
                        .createConsumer()) {
            consumer.subscribe(List.of(properties.getDeadLetterTopic()));
            Instant deadline = Instant.now().plusSeconds(15);
            while (Instant.now().isBefore(deadline)) {
                for (var record : consumer.poll(Duration.ofMillis(200))) {
                    if (payload.equals(record.value())) {
                        return record;
                    }
                }
            }
            throw new AssertionError("Expected dead-letter record was not observed");
        }
    }
}
