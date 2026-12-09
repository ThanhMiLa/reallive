package com.reallive.channelservice.channel.adapter.kafka;

import static org.awaitility.Awaitility.await;
import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertTrue;
import static org.mockito.ArgumentMatchers.argThat;
import static org.mockito.Mockito.doAnswer;
import static org.mockito.Mockito.doThrow;
import static org.mockito.Mockito.times;
import static org.mockito.Mockito.verify;

import com.reallive.channelservice.channel.adapter.kafka.message.UserProfileUpdatedMessage;
import com.reallive.channelservice.channel.configuration.ProfileSyncKafkaProperties;
import com.reallive.channelservice.channel.dto.ProfileSyncOutcome;
import com.reallive.channelservice.channel.entity.ChannelEntity;
import com.reallive.channelservice.channel.entity.enums.ChannelStatus;
import com.reallive.channelservice.channel.repository.ChannelRepository;
import com.reallive.channelservice.channel.service.ChannelService;

import org.apache.kafka.clients.admin.Admin;
import org.apache.kafka.clients.admin.AdminClientConfig;
import org.apache.kafka.clients.consumer.ConsumerRecord;
import org.apache.kafka.clients.producer.RecordMetadata;
import org.apache.kafka.common.TopicPartition;
import org.apache.kafka.common.serialization.StringDeserializer;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.EnumSource;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.kafka.autoconfigure.KafkaProperties;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.dao.DataAccessResourceFailureException;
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
import org.springframework.test.context.bean.override.mockito.MockitoSpyBean;

import tools.jackson.databind.ObjectMapper;

import java.time.Duration;
import java.time.Instant;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.UUID;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;

@SpringBootTest(
        webEnvironment = SpringBootTest.WebEnvironment.NONE,
        properties = {
            "spring.datasource.url=jdbc:h2:mem:profile_sync_consumer;MODE=PostgreSQL;DB_CLOSE_DELAY=-1",
            "spring.kafka.admin.auto-create=true",
            "spring.kafka.listener.auto-startup=true",
            "channel.profile-sync-kafka.consumer-enabled=true",
            "channel.profile-sync-kafka.max-retries=3",
            "channel.profile-sync-kafka.retry-backoff-ms=20",
            "channel.profile-sync-kafka.retry-multiplier=2.0",
            "channel.profile-sync-kafka.retry-max-interval-ms=100"
        })
@ActiveProfiles("test")
@EmbeddedKafka(partitions = 3, bootstrapServersProperty = "spring.kafka.bootstrap-servers")
@DirtiesContext
class UserProfileUpdatedEventConsumerIntegrationTest {

    private static final String GROUP = "channel-profile-sync-test-" + UUID.randomUUID();

    @Autowired private KafkaTemplate<String, String> kafka;
    @Autowired private ProfileSyncKafkaProperties properties;
    @Autowired private EmbeddedKafkaBroker broker;
    @Autowired private KafkaListenerEndpointRegistry registry;
    @Autowired private KafkaProperties kafkaProperties;
    @Autowired private ObjectMapper mapper;
    @Autowired private ChannelRepository channelRepository;
    @MockitoSpyBean private ChannelService channelService;

    @DynamicPropertySource
    static void configure(DynamicPropertyRegistry registry) {
        registry.add("spring.kafka.consumer.group-id", () -> GROUP);
    }

    @Test
    void topicsAndContainerAckModeAreConfiguredForManualRecordCommit() throws Exception {
        var container = registry.getListenerContainer("channel-user-profile-updated");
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

    @ParameterizedTest
    @EnumSource(ChannelStatus.class)
    void happyPathAcrossAllStatusesUpdatesNameAvatarAndSyncedProfileVersion(ChannelStatus status)
            throws Exception {
        UUID userId = UUID.randomUUID();
        UUID streamerId = UUID.randomUUID();
        ChannelEntity channel =
                channelRepository.saveAndFlush(
                        ChannelEntity.builder()
                                .streamerId(streamerId)
                                .userId(userId)
                                .name("Original Name")
                                .slug("channel-" + streamerId)
                                .description("Keep description")
                                .avatarUrl("https://images.example.com/old.png")
                                .bannerUrl("https://images.example.com/banner.png")
                                .status(status)
                                .syncedProfileVersion(0L)
                                .build());

        var message =
                new UserProfileUpdatedMessage(
                        1,
                        UUID.randomUUID(),
                        userId,
                        streamerId,
                        "  Updated Display Name  ",
                        "https://images.example.com/avatars/new.png",
                        2L,
                        Instant.now());

        RecordMetadata metadata =
                publish(userId.toString(), mapper.writeValueAsString(message));
        await().atMost(Duration.ofSeconds(10)).until(() -> committed(metadata));

        ChannelEntity updated = channelRepository.findById(channel.getId()).orElseThrow();
        assertEquals("Updated Display Name", updated.getName());
        assertEquals("https://images.example.com/avatars/new.png", updated.getAvatarUrl());
        assertEquals(2L, updated.getSyncedProfileVersion());
        assertEquals("Keep description", updated.getDescription());
        assertEquals("https://images.example.com/banner.png", updated.getBannerUrl());
        assertEquals(status, updated.getStatus());
        assertNoDeadLetterForKey(userId.toString());
    }

    @Test
    void emptyAvatarPreservesExistingAvatarAndUserIdFallbackAppliesUpdate() throws Exception {
        UUID userId = UUID.randomUUID();
        UUID streamerId = UUID.randomUUID();
        ChannelEntity channel =
                channelRepository.saveAndFlush(
                        ChannelEntity.builder()
                                .streamerId(streamerId)
                                .userId(userId)
                                .name("Initial Name")
                                .slug("channel-" + streamerId)
                                .avatarUrl("https://images.example.com/keep.png")
                                .status(ChannelStatus.ACTIVE)
                                .syncedProfileVersion(1L)
                                .build());

        var message =
                new UserProfileUpdatedMessage(
                        1,
                        UUID.randomUUID(),
                        userId,
                        UUID.randomUUID(),
                        "Fallback Synced Name",
                        "",
                        3L,
                        Instant.now());

        RecordMetadata metadata =
                publish(userId.toString(), mapper.writeValueAsString(message));
        await().atMost(Duration.ofSeconds(10)).until(() -> committed(metadata));

        ChannelEntity updated = channelRepository.findById(channel.getId()).orElseThrow();
        assertEquals("Fallback Synced Name", updated.getName());
        assertEquals("https://images.example.com/keep.png", updated.getAvatarUrl());
        assertEquals(3L, updated.getSyncedProfileVersion());
        assertNoDeadLetterForKey(userId.toString());
    }

    @Test
    void duplicateAndStaleVersionsReturnIgnoredStaleVersionWithoutOverwritingNewerState()
            throws Exception {
        UUID userId = UUID.randomUUID();
        UUID streamerId = UUID.randomUUID();
        ChannelEntity channel =
                channelRepository.saveAndFlush(
                        ChannelEntity.builder()
                                .streamerId(streamerId)
                                .userId(userId)
                                .name("Newer Channel Name")
                                .slug("channel-" + streamerId)
                                .avatarUrl("https://images.example.com/newer.png")
                                .status(ChannelStatus.ACTIVE)
                                .syncedProfileVersion(5L)
                                .build());

        List<ProfileSyncOutcome> outcomes = Collections.synchronizedList(new ArrayList<>());
        doAnswer(
                        invocation -> {
                            ProfileSyncOutcome outcome =
                                    (ProfileSyncOutcome) invocation.callRealMethod();
                            outcomes.add(outcome);
                            return outcome;
                        })
                .when(channelService)
                .applyUserProfileUpdate(argThat(cmd -> cmd != null && userId.equals(cmd.userId())));

        var duplicate =
                new UserProfileUpdatedMessage(
                        1,
                        UUID.randomUUID(),
                        userId,
                        streamerId,
                        "Duplicate Version Name",
                        "https://images.example.com/duplicate.png",
                        5L,
                        Instant.now());
        var older =
                new UserProfileUpdatedMessage(
                        1,
                        UUID.randomUUID(),
                        userId,
                        streamerId,
                        "Older Version Name",
                        "https://images.example.com/older.png",
                        3L,
                        Instant.now());

        RecordMetadata duplicateMeta =
                publish(userId.toString(), mapper.writeValueAsString(duplicate));
        RecordMetadata olderMeta = publish(userId.toString(), mapper.writeValueAsString(older));
        assertEquals(duplicateMeta.partition(), olderMeta.partition());

        await().atMost(Duration.ofSeconds(10)).until(() -> committed(olderMeta));

        assertEquals(
                List.of(
                        ProfileSyncOutcome.IGNORED_STALE_VERSION,
                        ProfileSyncOutcome.IGNORED_STALE_VERSION),
                outcomes);
        ChannelEntity persisted = channelRepository.findById(channel.getId()).orElseThrow();
        assertEquals("Newer Channel Name", persisted.getName());
        assertEquals("https://images.example.com/newer.png", persisted.getAvatarUrl());
        assertEquals(5L, persisted.getSyncedProfileVersion());
        assertNoDeadLetterForKey(userId.toString());
    }

    @Test
    void missingChannelAndNullStreamerIdReturnIgnoredNoChannelAndCommitWithoutDlt()
            throws Exception {
        UUID existingUserId = UUID.randomUUID();
        UUID existingStreamerId = UUID.randomUUID();
        ChannelEntity existingChannel =
                channelRepository.saveAndFlush(
                        ChannelEntity.builder()
                                .streamerId(existingStreamerId)
                                .userId(existingUserId)
                                .name("Unchanged Name")
                                .slug("channel-" + existingStreamerId)
                                .avatarUrl("https://images.example.com/unchanged.png")
                                .status(ChannelStatus.ACTIVE)
                                .syncedProfileVersion(1L)
                                .build());

        UUID missingUserId = UUID.randomUUID();
        List<ProfileSyncOutcome> outcomes = Collections.synchronizedList(new ArrayList<>());
        doAnswer(
                        invocation -> {
                            ProfileSyncOutcome outcome =
                                    (ProfileSyncOutcome) invocation.callRealMethod();
                            outcomes.add(outcome);
                            return outcome;
                        })
                .when(channelService)
                .applyUserProfileUpdate(
                        argThat(
                                cmd ->
                                        cmd != null
                                                && (existingUserId.equals(cmd.userId())
                                                        || missingUserId.equals(cmd.userId()))));

        var nullStreamerEvent =
                new UserProfileUpdatedMessage(
                        1,
                        UUID.randomUUID(),
                        existingUserId,
                        null,
                        "Should Not Apply",
                        null,
                        2L,
                        Instant.now());
        var missingChannelEvent =
                new UserProfileUpdatedMessage(
                        1,
                        UUID.randomUUID(),
                        missingUserId,
                        UUID.randomUUID(),
                        "Viewer Without Channel",
                        "",
                        1L,
                        Instant.now());

        RecordMetadata firstMeta =
                publish(existingUserId.toString(), mapper.writeValueAsString(nullStreamerEvent));
        RecordMetadata secondMeta =
                publish(missingUserId.toString(), mapper.writeValueAsString(missingChannelEvent));

        await().atMost(Duration.ofSeconds(10))
                .until(() -> committed(firstMeta) && committed(secondMeta));

        assertEquals(
                List.of(
                        ProfileSyncOutcome.IGNORED_NO_CHANNEL,
                        ProfileSyncOutcome.IGNORED_NO_CHANNEL),
                outcomes);
        ChannelEntity reloaded = channelRepository.findById(existingChannel.getId()).orElseThrow();
        assertEquals("Unchanged Name", reloaded.getName());
        assertEquals(1L, reloaded.getSyncedProfileVersion());
        assertNoDeadLetterForKey(existingUserId.toString());
        assertNoDeadLetterForKey(missingUserId.toString());
    }

    @Test
    void transientErrorRetriesUpToMaxRetriesAndRecoversWithoutDlt() throws Exception {
        UUID userId = UUID.randomUUID();
        UUID streamerId = UUID.randomUUID();
        ChannelEntity channel =
                channelRepository.saveAndFlush(
                        ChannelEntity.builder()
                                .streamerId(streamerId)
                                .userId(userId)
                                .name("Before Retry")
                                .slug("channel-" + streamerId)
                                .avatarUrl("https://images.example.com/before.png")
                                .status(ChannelStatus.ACTIVE)
                                .syncedProfileVersion(1L)
                                .build());

        AtomicInteger attempts = new AtomicInteger();
        doAnswer(
                        invocation -> {
                            if (attempts.incrementAndGet() <= 2) {
                                throw new DataAccessResourceFailureException(
                                        "temporary database failure");
                            }
                            return invocation.callRealMethod();
                        })
                .when(channelService)
                .applyUserProfileUpdate(argThat(cmd -> cmd != null && userId.equals(cmd.userId())));

        var message =
                new UserProfileUpdatedMessage(
                        1,
                        UUID.randomUUID(),
                        userId,
                        streamerId,
                        "Recovered Name",
                        null,
                        2L,
                        Instant.now());

        RecordMetadata metadata = publish(userId.toString(), mapper.writeValueAsString(message));
        await().atMost(Duration.ofSeconds(10)).until(() -> committed(metadata));

        verify(channelService, times(3))
                .applyUserProfileUpdate(argThat(cmd -> cmd != null && userId.equals(cmd.userId())));
        ChannelEntity updated = channelRepository.findById(channel.getId()).orElseThrow();
        assertEquals("Recovered Name", updated.getName());
        assertEquals("https://images.example.com/before.png", updated.getAvatarUrl());
        assertEquals(2L, updated.getSyncedProfileVersion());
        assertNoDeadLetterForKey(userId.toString());
    }

    @Test
    void exhaustedRetriesMoveRecordToDeadLetterTopicOnSamePartition() throws Exception {
        UUID userId = UUID.randomUUID();
        UUID streamerId = UUID.randomUUID();
        ChannelEntity channel =
                channelRepository.saveAndFlush(
                        ChannelEntity.builder()
                                .streamerId(streamerId)
                                .userId(userId)
                                .name("Before Outage")
                                .slug("channel-" + streamerId)
                                .avatarUrl("https://images.example.com/before.png")
                                .status(ChannelStatus.ACTIVE)
                                .syncedProfileVersion(1L)
                                .build());

        doThrow(new DataAccessResourceFailureException("persistent database outage"))
                .when(channelService)
                .applyUserProfileUpdate(argThat(cmd -> cmd != null && userId.equals(cmd.userId())));

        String payload =
                mapper.writeValueAsString(
                        new UserProfileUpdatedMessage(
                                1,
                                UUID.randomUUID(),
                                userId,
                                streamerId,
                                "Never Persisted",
                                "https://images.example.com/never.png",
                                2L,
                                Instant.now()));

        RecordMetadata metadata = publish(userId.toString(), payload);
        ConsumerRecord<String, String> dltRecord = deadLetter(payload);

        assertEquals(userId.toString(), dltRecord.key());
        assertEquals(metadata.partition(), dltRecord.partition());
        await().atMost(Duration.ofSeconds(10)).until(() -> committed(metadata));
        verify(channelService, times(4))
                .applyUserProfileUpdate(argThat(cmd -> cmd != null && userId.equals(cmd.userId())));
        ChannelEntity unchanged = channelRepository.findById(channel.getId()).orElseThrow();
        assertEquals("Before Outage", unchanged.getName());
        assertEquals(1L, unchanged.getSyncedProfileVersion());
    }

    @Test
    void poisonPillGoesDirectlyToDeadLetterTopicWithZeroRetries() throws Exception {
        UUID userId = UUID.randomUUID();
        String brokenKey = "bad-key-" + UUID.randomUUID();
        String brokenPayload = "{invalid-json-" + UUID.randomUUID();
        String wrongUuidKey = UUID.randomUUID().toString();
        String mismatchedJson =
                mapper.writeValueAsString(
                        new UserProfileUpdatedMessage(
                                1,
                                UUID.randomUUID(),
                                userId,
                                UUID.randomUUID(),
                                "Mismatched Key",
                                "https://images.example.com/avatar.png",
                                2L,
                                Instant.now()));
        String invalidAvatarKey = UUID.randomUUID().toString();
        String invalidAvatarJson =
                mapper.writeValueAsString(
                        new UserProfileUpdatedMessage(
                                1,
                                UUID.randomUUID(),
                                UUID.fromString(invalidAvatarKey),
                                UUID.randomUUID(),
                                "Invalid Avatar",
                                "ftp://example.com/avatar.png",
                                2L,
                                Instant.now()));

        RecordMetadata brokenMeta = publish(brokenKey, brokenPayload);
        RecordMetadata mismatchedMeta = publish(wrongUuidKey, mismatchedJson);
        RecordMetadata invalidAvatarMeta = publish(invalidAvatarKey, invalidAvatarJson);

        ConsumerRecord<String, String> brokenDlt = deadLetter(brokenPayload);
        ConsumerRecord<String, String> mismatchedDlt = deadLetter(mismatchedJson);
        ConsumerRecord<String, String> invalidAvatarDlt = deadLetter(invalidAvatarJson);

        assertEquals(brokenKey, brokenDlt.key());
        assertEquals(brokenMeta.partition(), brokenDlt.partition());
        assertEquals(wrongUuidKey, mismatchedDlt.key());
        assertEquals(mismatchedMeta.partition(), mismatchedDlt.partition());
        assertEquals(invalidAvatarKey, invalidAvatarDlt.key());
        assertEquals(invalidAvatarMeta.partition(), invalidAvatarDlt.partition());

        await().atMost(Duration.ofSeconds(10))
                .until(
                        () ->
                                committed(brokenMeta)
                                        && committed(mismatchedMeta)
                                        && committed(invalidAvatarMeta));
        verify(channelService, times(0))
                .applyUserProfileUpdate(
                        argThat(
                                cmd ->
                                        cmd != null
                                                && (userId.equals(cmd.userId())
                                                        || UUID.fromString(invalidAvatarKey)
                                                                .equals(cmd.userId()))));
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
        var config =
                KafkaTestUtils.consumerProps(broker, "dlt-observer-" + UUID.randomUUID(), false);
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

    private void assertNoDeadLetterForKey(String key) {
        var config =
                KafkaTestUtils.consumerProps(broker, "dlt-check-" + UUID.randomUUID(), false);
        try (var consumer =
                new DefaultKafkaConsumerFactory<>(
                                config, new StringDeserializer(), new StringDeserializer())
                        .createConsumer()) {
            List<TopicPartition> partitions =
                    consumer.partitionsFor(properties.getDeadLetterTopic()).stream()
                            .map(info -> new TopicPartition(info.topic(), info.partition()))
                            .toList();
            consumer.assign(partitions);
            consumer.seekToBeginning(partitions);
            Map<TopicPartition, Long> endOffsets = consumer.endOffsets(partitions);
            boolean hasUnread = true;
            while (hasUnread) {
                for (var record : consumer.poll(Duration.ofMillis(100))) {
                    if (key.equals(record.key())) {
                        throw new AssertionError("Unexpected dead-letter record for key " + key);
                    }
                }
                hasUnread =
                        partitions.stream()
                                .anyMatch(
                                        tp ->
                                                consumer.position(tp)
                                                        < endOffsets.getOrDefault(tp, 0L));
            }
        }
    }
}
