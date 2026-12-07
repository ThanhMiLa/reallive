package com.reallive.streamservice.stream.adapter.redis;

import com.reallive.streamservice.common.exception.AppException;
import com.reallive.streamservice.common.exception.ErrorCode;
import com.reallive.streamservice.stream.configuration.CcuProperties;

import org.junit.jupiter.api.AfterAll;
import org.junit.jupiter.api.BeforeAll;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.springframework.data.redis.RedisConnectionFailureException;
import org.springframework.data.redis.connection.lettuce.LettuceConnectionFactory;
import org.springframework.data.redis.core.StringRedisTemplate;
import org.testcontainers.containers.GenericContainer;
import org.testcontainers.junit.jupiter.Container;
import org.testcontainers.junit.jupiter.Testcontainers;
import org.testcontainers.utility.DockerImageName;

import java.time.Clock;
import java.time.Duration;
import java.time.Instant;
import java.time.ZoneId;
import java.time.ZoneOffset;
import java.util.HashSet;
import java.util.LinkedHashMap;
import java.util.Map;
import java.util.Set;
import java.util.UUID;

import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.assertThatThrownBy;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.ArgumentMatchers.anyList;
import static org.mockito.Mockito.mock;
import static org.mockito.Mockito.when;

@Testcontainers
class RedisStreamViewerPresenceStoreTest {

    @Container
    private static final GenericContainer<?> REDIS =
            new GenericContainer<>(DockerImageName.parse("redis:7.4-alpine"))
                    .withExposedPorts(6379);

    private static LettuceConnectionFactory connectionFactory;
    private static StringRedisTemplate redis;

    private RedisStreamViewerPresenceStore store;
    private MutableClock clock;
    private CcuProperties properties;
    private UUID sessionId;
    private UUID userA;
    private UUID userB;

    @BeforeAll
    static void connect() {
        connectionFactory =
                new LettuceConnectionFactory(REDIS.getHost(), REDIS.getMappedPort(6379));
        connectionFactory.afterPropertiesSet();
        redis = new StringRedisTemplate(connectionFactory);
        redis.afterPropertiesSet();
    }

    @AfterAll
    static void disconnect() {
        if (connectionFactory != null) {
            connectionFactory.destroy();
        }
    }

    @BeforeEach
    void setUp() {
        try (var connection = connectionFactory.getConnection()) {
            connection.serverCommands().flushDb();
        }
        clock = new MutableClock(Instant.parse("2026-12-07T12:00:00Z"));
        properties = new CcuProperties();
        properties.setEnabled(true);
        properties.setActiveWindow(Duration.ofSeconds(30));
        properties.setKeySafetyTtl(Duration.ofSeconds(120));
        properties.setClosedRetention(Duration.ofMinutes(10));
        store = new RedisStreamViewerPresenceStore(redis, clock, properties);
        sessionId = UUID.randomUUID();
        userA = UUID.randomUUID();
        userB = UUID.randomUUID();
    }

    @Test
    void missingKeysReturnZeroCountAndEmptyActiveScan() {
        assertThat(store.count(sessionId)).isZero();

        ViewerScanPage page = store.scanViewers(sessionId, "0", 50);
        assertThat(page.status()).isEqualTo(ViewerScanPage.Status.ACTIVE);
        assertThat(page.nextCursor()).isEqualTo("0");
        assertThat(page.viewerIds()).isEmpty();
    }

    @Test
    void upsertBatchDeduplicatesViewerAndUsesGtToIgnoreOlderTimestamps() {
        long t0 = clock.millis();
        store.upsertBatch(sessionId, Map.of(userA, t0));
        assertThat(store.count(sessionId)).isEqualTo(1L);

        long t1 = t0 + 10_000;
        clock.advance(Duration.ofSeconds(10));
        store.upsertBatch(sessionId, Map.of(userA, t1, userB, t1 - 2_000));
        assertThat(store.count(sessionId)).isEqualTo(2L);

        // Delayed batch carrying older timestamp for userA must not regress userA's score.
        store.upsertBatch(sessionId, Map.of(userA, t0));
        Double storedScore = redis.opsForZSet().score(viewersKey(sessionId), userA.toString());
        assertThat(storedScore).isEqualTo((double) t1);
        assertThat(redis.getExpire(viewersKey(sessionId))).isBetween(1L, 120L);
    }

    @Test
    void expiredViewersAreExcludedAtReadTimeAndPrunedOnNextBatch() {
        long t0 = clock.millis();
        store.upsertBatch(sessionId, Map.of(userA, t0, userB, t0));
        assertThat(store.count(sessionId)).isEqualTo(2L);

        // Advance 25s: userA still watching, userB stopped at t0.
        clock.advance(Duration.ofSeconds(25));
        store.upsertBatch(sessionId, Map.of(userA, clock.millis()));
        assertThat(store.count(sessionId)).isEqualTo(2L);

        // Advance to exact boundary (t0 + 30s): cutoff == t0, so score <= cutoff is excluded.
        clock.advance(Duration.ofSeconds(5));
        assertThat(store.count(sessionId)).isEqualTo(1L);
        assertThat(scanAll(sessionId, 10)).containsExactlyInAnyOrder(userA);

        // Next batch prunes expired userB from Redis memory.
        store.upsertBatch(sessionId, Map.of(userA, clock.millis()));
        assertThat(redis.opsForZSet().zCard(viewersKey(sessionId))).isEqualTo(1L);
        assertThat(redis.opsForZSet().score(viewersKey(sessionId), userB.toString())).isNull();
    }

    @Test
    void upsertBatchUnlinksKeyWhenAllEntriesHaveExpired() {
        long expiredScore = clock.millis() - 35_000;
        store.upsertBatch(sessionId, Map.of(userA, expiredScore));

        assertThat(redis.hasKey(viewersKey(sessionId))).isFalse();
        assertThat(store.count(sessionId)).isZero();
    }

    @Test
    void upsertBatchChunksLargePayloadsSafely() {
        long now = clock.millis();
        Map<UUID, Long> viewers = new LinkedHashMap<>();
        for (int i = 0; i < 1250; i++) {
            viewers.put(UUID.randomUUID(), now);
        }

        store.upsertBatch(sessionId, viewers);

        assertThat(store.count(sessionId)).isEqualTo(1250L);
        assertThat(scanAll(sessionId, 50)).containsExactlyInAnyOrderElementsOf(viewers.keySet());
    }

    @Test
    void closeFencesFutureUpsertsUnlinksViewersAndReturnsClosedOnScan() {
        long now = clock.millis();
        store.upsertBatch(sessionId, Map.of(userA, now, userB, now));
        assertThat(store.count(sessionId)).isEqualTo(2L);

        store.close(sessionId);

        assertThat(redis.hasKey(viewersKey(sessionId))).isFalse();
        assertThat(redis.hasKey(closedKey(sessionId))).isTrue();
        assertThat(redis.getExpire(closedKey(sessionId))).isBetween(1L, 600L);
        assertThat(store.count(sessionId)).isZero();
        assertThat(store.scanViewers(sessionId, "0", 50).status())
                .isEqualTo(ViewerScanPage.Status.CLOSED);

        // Delayed batch after close must be ignored.
        store.upsertBatch(sessionId, Map.of(userA, now + 1000));
        assertThat(redis.hasKey(viewersKey(sessionId))).isFalse();
        assertThat(store.count(sessionId)).isZero();
    }

    @Test
    void scanRejectsNonPositiveCountAndMapsRedisErrorsToUnavailable() {
        assertThatThrownBy(() -> store.scanViewers(sessionId, "0", 0))
                .isInstanceOf(AppException.class)
                .extracting(ex -> ((AppException) ex).getErrorCode())
                .isEqualTo(ErrorCode.STREAM_REQUEST_INVALID);

        StringRedisTemplate failingRedis = mock(StringRedisTemplate.class);
        when(failingRedis.execute(any(), anyList(), any(Object[].class)))
                .thenThrow(new RedisConnectionFailureException("down"));
        var failingStore = new RedisStreamViewerPresenceStore(failingRedis, clock, properties);

        assertThatThrownBy(() -> failingStore.upsertBatch(sessionId, Map.of(userA, clock.millis())))
                .isInstanceOf(AppException.class)
                .extracting(ex -> ((AppException) ex).getErrorCode())
                .isEqualTo(ErrorCode.VIEWER_PRESENCE_UNAVAILABLE);
        assertThatThrownBy(() -> failingStore.count(sessionId))
                .isInstanceOf(AppException.class)
                .extracting(ex -> ((AppException) ex).getErrorCode())
                .isEqualTo(ErrorCode.VIEWER_PRESENCE_UNAVAILABLE);
        assertThatThrownBy(() -> failingStore.scanViewers(sessionId, "0", 10))
                .isInstanceOf(AppException.class)
                .extracting(ex -> ((AppException) ex).getErrorCode())
                .isEqualTo(ErrorCode.VIEWER_PRESENCE_UNAVAILABLE);
        assertThatThrownBy(() -> failingStore.close(sessionId))
                .isInstanceOf(AppException.class)
                .extracting(ex -> ((AppException) ex).getErrorCode())
                .isEqualTo(ErrorCode.VIEWER_PRESENCE_UNAVAILABLE);
    }

    private Set<UUID> scanAll(UUID sid, int pageSize) {
        Set<UUID> collected = new HashSet<>();
        String cursor = "0";
        for (int round = 0; round < 500; round++) {
            ViewerScanPage page = store.scanViewers(sid, cursor, pageSize);
            assertThat(page.status()).isEqualTo(ViewerScanPage.Status.ACTIVE);
            collected.addAll(page.viewerIds());
            if ("0".equals(page.nextCursor())) {
                return collected;
            }
            cursor = page.nextCursor();
        }
        throw new AssertionError("ZSCAN did not terminate");
    }

    private String viewersKey(UUID sid) {
        return "stream:{" + sid + "}:viewers";
    }

    private String closedKey(UUID sid) {
        return "stream:{" + sid + "}:closed";
    }

    private static final class MutableClock extends Clock {
        private Instant current;

        MutableClock(Instant initial) {
            this.current = initial;
        }

        void advance(Duration duration) {
            this.current = this.current.plus(duration);
        }

        @Override
        public ZoneId getZone() {
            return ZoneOffset.UTC;
        }

        @Override
        public Clock withZone(ZoneId zone) {
            return this;
        }

        @Override
        public Instant instant() {
            return current;
        }
    }
}
