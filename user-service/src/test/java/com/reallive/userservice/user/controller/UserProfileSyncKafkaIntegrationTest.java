package com.reallive.userservice.user.controller;

import com.reallive.userservice.auth.adapter.redis.AuthStateStore;
import com.reallive.userservice.auth.entity.UserEntity;
import com.reallive.userservice.auth.entity.UserStatus;
import com.reallive.userservice.auth.repository.UserRepository;
import com.reallive.userservice.common.adapter.redis.RedisAuthoritiesReader;
import com.reallive.userservice.common.security.CustomJwtDecoder;
import com.reallive.userservice.common.service.R2StorageService;
import com.reallive.userservice.streamer.entity.StreamerEntity;
import com.reallive.userservice.streamer.entity.StreamerStatus;
import com.reallive.userservice.streamer.repository.StreamerRepository;
import com.reallive.userservice.user.adapter.kafka.message.UserProfileUpdatedMessage;
import com.reallive.userservice.user.dto.request.UpdateProfileRequest;
import com.reallive.userservice.user.entity.ProfileEntity;
import com.reallive.userservice.user.repository.ProfileRepository;
import com.reallive.userservice.user.service.ProfileService;
import jakarta.servlet.http.Cookie;
import org.apache.kafka.clients.consumer.Consumer;
import org.apache.kafka.clients.consumer.ConsumerRecord;
import org.apache.kafka.common.serialization.StringDeserializer;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.mockito.ArgumentCaptor;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.http.HttpMethod;
import org.springframework.kafka.core.DefaultKafkaConsumerFactory;
import org.springframework.kafka.test.EmbeddedKafkaBroker;
import org.springframework.kafka.test.context.EmbeddedKafka;
import org.springframework.kafka.test.utils.KafkaTestUtils;
import org.springframework.mock.web.MockMultipartFile;
import org.springframework.security.core.authority.SimpleGrantedAuthority;
import org.springframework.security.oauth2.jwt.Jwt;
import org.springframework.test.annotation.DirtiesContext;
import org.springframework.test.context.ActiveProfiles;
import org.springframework.test.context.bean.override.mockito.MockitoBean;
import org.springframework.test.web.servlet.MockMvc;
import org.springframework.test.web.servlet.setup.MockMvcBuilders;
import org.springframework.transaction.PlatformTransactionManager;
import org.springframework.transaction.support.TransactionTemplate;
import org.springframework.web.context.WebApplicationContext;
import tools.jackson.databind.ObjectMapper;

import java.awt.image.BufferedImage;
import java.io.ByteArrayOutputStream;
import java.time.Duration;
import java.time.LocalDate;
import java.util.List;
import java.util.UUID;
import javax.imageio.ImageIO;

import static org.hamcrest.Matchers.startsWith;
import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertTrue;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.ArgumentMatchers.anyString;
import static org.mockito.ArgumentMatchers.eq;
import static org.mockito.Mockito.verify;
import static org.mockito.Mockito.when;
import static org.springframework.security.test.web.servlet.setup.SecurityMockMvcConfigurers.springSecurity;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.multipart;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.jsonPath;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.status;

@SpringBootTest(properties = {
        "spring.datasource.url=jdbc:h2:mem:profile_sync_kafka;MODE=PostgreSQL;DB_CLOSE_DELAY=-1",
        "spring.jpa.open-in-view=false",
        "spring.jpa.hibernate.ddl-auto=validate",
        "profile-sync.topic=test.user.profile.updated",
        "spring.kafka.producer.key-serializer=org.apache.kafka.common.serialization.StringSerializer",
        "spring.kafka.producer.value-serializer=org.apache.kafka.common.serialization.StringSerializer",
        "spring.kafka.producer.acks=all",
        "spring.kafka.producer.properties.enable.idempotence=true",
        "spring.kafka.producer.properties.request.timeout.ms=5000",
        "spring.kafka.producer.properties.delivery.timeout.ms=15000",
        "spring.kafka.producer.properties.max.block.ms=5000"
})
@ActiveProfiles("test")
@EmbeddedKafka(partitions = 1, topics = "test.user.profile.updated",
        bootstrapServersProperty = "spring.kafka.bootstrap-servers")
@DirtiesContext
class UserProfileSyncKafkaIntegrationTest {

    private static final String TOPIC = "test.user.profile.updated";

    @MockitoBean
    private RedisAuthoritiesReader authAuthoritiesReader;
    @MockitoBean
    private AuthStateStore authStateStore;
    @MockitoBean
    private CustomJwtDecoder jwtDecoder;
    @MockitoBean
    private R2StorageService storage;

    @Autowired
    private WebApplicationContext context;
    @Autowired
    private UserRepository userRepository;
    @Autowired
    private ProfileRepository profileRepository;
    @Autowired
    private StreamerRepository streamerRepository;
    @Autowired
    private ProfileService profileService;
    @Autowired
    private PlatformTransactionManager transactionManager;
    @Autowired
    private EmbeddedKafkaBroker broker;
    @Autowired
    private ObjectMapper objectMapper;

    private MockMvc mockMvc;

    @BeforeEach
    void setUp() {
        mockMvc = MockMvcBuilders.webAppContextSetup(context).apply(springSecurity()).build();
        when(authAuthoritiesReader.read(any())).thenReturn(List.of(new SimpleGrantedAuthority("ROLE_USER")));
        when(storage.getPublicUrl(anyString())).thenAnswer(invocation -> "https://images.example.com/" + invocation.getArgument(0));
        streamerRepository.deleteAll();
        profileRepository.deleteAll();
        userRepository.deleteAll();
    }

    @Test
    void patchMyProfileIncrementsProfileVersionAndPublishesAfterCommit() throws Exception {
        UserEntity user = createProfile("streamer-sync");
        StreamerEntity streamer = createStreamer(user);
        authenticate(user.getId());

        try (Consumer<String, String> consumer = createConsumer()) {
            mockMvc.perform(multipart(HttpMethod.PATCH, "/api/users/me")
                            .file(avatar())
                            .param("displayName", "  Streamer Updated  ")
                            .cookie(accessCookie()))
                    .andExpect(status().isOk())
                    .andExpect(jsonPath("$.result.length()").value(8))
                    .andExpect(jsonPath("$.result.displayName").value("Streamer Updated"))
                    .andExpect(jsonPath("$.result.avatarUrl").value(startsWith("https://images.example.com/avatars/")))
                    .andExpect(jsonPath("$.result.profileVersion").doesNotExist());

            ProfileEntity saved = profileRepository.findByUserId(user.getId()).orElseThrow();
            assertEquals(1L, saved.getProfileVersion());
            assertEquals("Streamer Updated", saved.getDisplayName());

            ConsumerRecord<String, String> record = KafkaTestUtils.getSingleRecord(consumer, TOPIC, Duration.ofSeconds(10));
            assertEquals(user.getId().toString(), record.key());
            UserProfileUpdatedMessage message = objectMapper.readValue(record.value(), UserProfileUpdatedMessage.class);
            assertEquals(1, message.schemaVersion());
            assertNotNull(message.eventId());
            assertEquals(user.getId(), message.userId());
            assertEquals(streamer.getId(), message.streamerId());
            assertEquals("Streamer Updated", message.displayName());
            assertEquals(saved.getAvatarUrl(), message.avatarUrl());
            assertEquals(1L, message.profileVersion());
            assertNotNull(message.occurredAt());
            assertTrue(consumer.poll(Duration.ofMillis(300)).isEmpty());
        }
    }

    @Test
    void databaseRollbackDoesNotPublishKafkaMessageAndCleansUpUploadedAvatar() throws Exception {
        UserEntity user = createProfile("rollback-user");
        createStreamer(user);
        UpdateProfileRequest request = UpdateProfileRequest.builder()
                .displayName("Should Rollback")
                .avatar(avatar())
                .build();

        try (Consumer<String, String> consumer = createConsumer()) {
            new TransactionTemplate(transactionManager).executeWithoutResult(status -> {
                profileService.updateMyProfile(user.getId(), request);
                assertTrue(consumer.poll(Duration.ofMillis(200)).isEmpty());
                status.setRollbackOnly();
            });

            ProfileEntity unchanged = profileRepository.findByUserId(user.getId()).orElseThrow();
            assertEquals("Before", unchanged.getDisplayName());
            assertEquals("https://images.example.com/old.png", unchanged.getAvatarUrl());
            assertEquals(0L, unchanged.getProfileVersion());

            ArgumentCaptor<String> objectKey = ArgumentCaptor.forClass(String.class);
            verify(storage).upload(objectKey.capture(), any(byte[].class), eq("image/png"));
            verify(storage).deleteQuietly(objectKey.getValue());
            assertTrue(consumer.poll(Duration.ofMillis(500)).isEmpty());
        }
    }

    @Test
    void dobOnlyUpdateDoesNotIncrementProfileVersionOrPublishKafkaMessage() throws Exception {
        UserEntity user = createProfile("dob-only-streamer");
        createStreamer(user);
        authenticate(user.getId());

        try (Consumer<String, String> consumer = createConsumer()) {
            mockMvc.perform(multipart(HttpMethod.PATCH, "/api/users/me")
                            .param("dob", "1999-04-15")
                            .cookie(accessCookie()))
                    .andExpect(status().isOk())
                    .andExpect(jsonPath("$.result.dob").value("1999-04-15"));

            ProfileEntity saved = profileRepository.findByUserId(user.getId()).orElseThrow();
            assertEquals(LocalDate.of(1999, 4, 15), saved.getDob());
            assertEquals(0L, saved.getProfileVersion());
            assertTrue(consumer.poll(Duration.ofMillis(500)).isEmpty());
        }
    }

    @Test
    void internalChannelProfilePatchIncrementsVersionReturnsSyncResponseAndPublishesAfterCommit() throws Exception {
        UserEntity user = createProfile("channel-patch-streamer");
        StreamerEntity streamer = createStreamer(user);

        try (Consumer<String, String> consumer = createConsumer()) {
            mockMvc.perform(multipart(HttpMethod.PATCH, "/internal/api/users/{userId}/channel-profile", user.getId())
                            .file(avatar())
                            .param("displayName", "  Channel Renamed  "))
                    .andExpect(status().isOk())
                    .andExpect(jsonPath("$.status").value(200))
                    .andExpect(jsonPath("$.code").value(1000))
                    .andExpect(jsonPath("$.result.length()").value(4))
                    .andExpect(jsonPath("$.result.userId").value(user.getId().toString()))
                    .andExpect(jsonPath("$.result.displayName").value("Channel Renamed"))
                    .andExpect(jsonPath("$.result.avatarUrl").value(startsWith("https://images.example.com/avatars/")))
                    .andExpect(jsonPath("$.result.profileVersion").value(1));

            ProfileEntity saved = profileRepository.findByUserId(user.getId()).orElseThrow();
            assertEquals(1L, saved.getProfileVersion());

            mockMvc.perform(get("/internal/api/users/{userId}/channel-profile", user.getId()))
                    .andExpect(status().isOk())
                    .andExpect(jsonPath("$.status").value(200))
                    .andExpect(jsonPath("$.code").value(1000))
                    .andExpect(jsonPath("$.message").value("Channel profile retrieved successfully"))
                    .andExpect(jsonPath("$.result.length()").value(4))
                    .andExpect(jsonPath("$.result.userId").value(user.getId().toString()))
                    .andExpect(jsonPath("$.result.displayName").value("Channel Renamed"))
                    .andExpect(jsonPath("$.result.avatarUrl").value(saved.getAvatarUrl()))
                    .andExpect(jsonPath("$.result.profileVersion").value(1));

            ConsumerRecord<String, String> record = KafkaTestUtils.getSingleRecord(consumer, TOPIC, Duration.ofSeconds(10));
            assertEquals(user.getId().toString(), record.key());
            UserProfileUpdatedMessage message = objectMapper.readValue(record.value(), UserProfileUpdatedMessage.class);
            assertEquals(1, message.schemaVersion());
            assertEquals(user.getId(), message.userId());
            assertEquals(streamer.getId(), message.streamerId());
            assertEquals("Channel Renamed", message.displayName());
            assertEquals(saved.getAvatarUrl(), message.avatarUrl());
            assertEquals(1L, message.profileVersion());
            assertTrue(consumer.poll(Duration.ofMillis(300)).isEmpty());
        }
    }

    @Test
    void nonStreamerUpdateEmitsKafkaEventWithNullStreamerId() throws Exception {
        UserEntity viewer = createProfile("viewer-sync");
        authenticate(viewer.getId());

        try (Consumer<String, String> consumer = createConsumer()) {
            mockMvc.perform(multipart(HttpMethod.PATCH, "/api/users/me")
                            .param("displayName", "Viewer Updated")
                            .cookie(accessCookie()))
                    .andExpect(status().isOk())
                    .andExpect(jsonPath("$.result.displayName").value("Viewer Updated"));

            ProfileEntity saved = profileRepository.findByUserId(viewer.getId()).orElseThrow();
            assertEquals(1L, saved.getProfileVersion());

            ConsumerRecord<String, String> record = KafkaTestUtils.getSingleRecord(consumer, TOPIC, Duration.ofSeconds(10));
            assertEquals(viewer.getId().toString(), record.key());
            UserProfileUpdatedMessage message = objectMapper.readValue(record.value(), UserProfileUpdatedMessage.class);
            assertEquals(1, message.schemaVersion());
            assertEquals(viewer.getId(), message.userId());
            assertNull(message.streamerId());
            assertEquals("Viewer Updated", message.displayName());
            assertEquals("https://images.example.com/old.png", message.avatarUrl());
            assertEquals(1L, message.profileVersion());
            assertTrue(consumer.poll(Duration.ofMillis(300)).isEmpty());
        }
    }

    private Consumer<String, String> createConsumer() {
        var props = KafkaTestUtils.consumerProps(broker, "profile-sync-" + UUID.randomUUID(), false);
        Consumer<String, String> consumer = new DefaultKafkaConsumerFactory<>(
                props, new StringDeserializer(), new StringDeserializer()).createConsumer();
        broker.consumeFromEmbeddedTopics(consumer, true, TOPIC);
        return consumer;
    }

    private UserEntity createProfile(String username) {
        UserEntity user = userRepository.saveAndFlush(UserEntity.builder()
                .username(username)
                .email(username + "@example.com")
                .passwordHash("test-password-hash")
                .status(UserStatus.ACTIVE)
                .build());
        profileRepository.saveAndFlush(ProfileEntity.builder()
                .user(user)
                .displayName("Before")
                .avatarUrl("https://images.example.com/old.png")
                .dob(LocalDate.of(2000, 1, 1))
                .build());
        return user;
    }

    private StreamerEntity createStreamer(UserEntity user) {
        return streamerRepository.saveAndFlush(StreamerEntity.builder()
                .user(user)
                .status(StreamerStatus.ACTIVE)
                .build());
    }

    private MockMultipartFile avatar() throws Exception {
        ByteArrayOutputStream output = new ByteArrayOutputStream();
        ImageIO.write(new BufferedImage(2, 2, BufferedImage.TYPE_INT_RGB), "png", output);
        return new MockMultipartFile("avatar", "avatar.png", "image/png", output.toByteArray());
    }

    private void authenticate(UUID userId) {
        when(jwtDecoder.decode("valid-access-token")).thenReturn(Jwt.withTokenValue("valid-access-token")
                .header("alg", "HS512")
                .subject(userId.toString())
                .claim("scope", "ROLE_USER")
                .build());
    }

    private Cookie accessCookie() {
        return new Cookie("access_token", "valid-access-token");
    }
}
