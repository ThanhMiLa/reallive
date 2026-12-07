package com.reallive.streamservice.stream.adapter.redis;

import com.reallive.streamservice.common.exception.AppException;
import com.reallive.streamservice.common.exception.ErrorCode;
import com.reallive.streamservice.stream.configuration.CcuProperties;

import lombok.AccessLevel;
import lombok.RequiredArgsConstructor;
import lombok.experimental.FieldDefaults;

import org.springframework.core.io.ClassPathResource;
import org.springframework.data.redis.core.StringRedisTemplate;
import org.springframework.data.redis.core.script.DefaultRedisScript;
import org.springframework.stereotype.Component;

import java.time.Clock;
import java.util.ArrayList;
import java.util.LinkedHashSet;
import java.util.List;
import java.util.Map;
import java.util.Objects;
import java.util.Set;
import java.util.UUID;
import java.util.function.Supplier;

@Component
@RequiredArgsConstructor
@FieldDefaults(level = AccessLevel.PRIVATE, makeFinal = true)
public class RedisStreamViewerPresenceStore implements StreamViewerPresenceStore {

    static final int UPSERT_CHUNK_SIZE = 500;
    static final DefaultRedisScript<Long> UPSERT_BATCH = script("upsert-batch");
    static final DefaultRedisScript<Long> COUNT = script("count");
    static final DefaultRedisScript<Long> CLOSE = script("close");

    @SuppressWarnings("rawtypes")
    static final DefaultRedisScript<List> SCAN_VIEWERS = listScript("scan-viewers");

    StringRedisTemplate redis;
    Clock streamClock;
    CcuProperties properties;

    @Override
    public void upsertBatch(UUID sessionId, Map<UUID, Long> viewerSeenAtMs) {
        if (viewerSeenAtMs == null || viewerSeenAtMs.isEmpty()) {
            return;
        }
        var keys = keys(sessionId);
        long cutoffMs = activeCutoffMs();
        long safetyTtlSeconds = Math.max(1L, properties.getKeySafetyTtl().toSeconds());
        List<Map.Entry<UUID, Long>> entries = new ArrayList<>(viewerSeenAtMs.entrySet());

        access(() -> {
            for (int start = 0; start < entries.size(); start += UPSERT_CHUNK_SIZE) {
                int end = Math.min(entries.size(), start + UPSERT_CHUNK_SIZE);
                int chunkSize = end - start;
                String[] args = new String[2 + chunkSize * 2];
                args[0] = Long.toString(cutoffMs);
                args[1] = Long.toString(safetyTtlSeconds);
                int argIndex = 2;
                for (int i = start; i < end; i++) {
                    Map.Entry<UUID, Long> entry = entries.get(i);
                    args[argIndex++] = Long.toString(Objects.requireNonNull(entry.getValue()));
                    args[argIndex++] = Objects.requireNonNull(entry.getKey()).toString();
                }
                long outcome = execute(UPSERT_BATCH, List.of(keys.closed(), keys.viewers()), args);
                if (outcome == 0L) {
                    break;
                }
            }
            return null;
        });
    }

    @Override
    public Long count(UUID sessionId) {
        var keys = keys(sessionId);
        long cutoffMs = activeCutoffMs();
        return access(() -> {
            long count = execute(
                    COUNT,
                    List.of(keys.closed(), keys.viewers()),
                    Long.toString(cutoffMs));
            return Math.max(0L, count);
        });
    }

    @Override
    public ViewerScanPage scanViewers(UUID sessionId, String cursor, int count) {
        var keys = keys(sessionId);
        String scanCursor = Objects.requireNonNull(cursor);
        if (count < 1) {
            throw new AppException(ErrorCode.STREAM_REQUEST_INVALID);
        }
        long cutoffMs = activeCutoffMs();
        return access(() -> {
            List<?> raw = redis.execute(
                    SCAN_VIEWERS,
                    List.of(keys.closed(), keys.viewers()),
                    scanCursor,
                    Integer.toString(count),
                    Long.toString(cutoffMs));
            if (raw == null || raw.isEmpty() || raw.getFirst() == null) {
                throw unavailable();
            }
            String statusText = String.valueOf(raw.getFirst());
            return switch (statusText) {
                case "CLOSED" -> ViewerScanPage.closed();
                case "ACTIVE" -> parseActiveScanPage(raw);
                default -> throw unavailable();
            };
        });
    }

    @Override
    public void close(UUID sessionId) {
        var keys = keys(sessionId);
        long closedRetentionMs = Math.max(1L, properties.getClosedRetention().toMillis());
        access(() -> execute(
                CLOSE,
                List.of(keys.closed(), keys.viewers()),
                Long.toString(closedRetentionMs)));
    }

    private ViewerScanPage parseActiveScanPage(List<?> raw) {
        if (raw.size() < 2 || raw.get(1) == null) {
            throw unavailable();
        }
        String nextCursor = String.valueOf(raw.get(1));
        Set<UUID> viewers = new LinkedHashSet<>(Math.max(0, raw.size() - 2));
        for (int index = 2; index < raw.size(); index++) {
            Object entry = raw.get(index);
            if (entry != null) {
                viewers.add(UUID.fromString(String.valueOf(entry)));
            }
        }
        return new ViewerScanPage(ViewerScanPage.Status.ACTIVE, nextCursor, List.copyOf(viewers));
    }

    private long activeCutoffMs() {
        return streamClock.millis() - properties.getActiveWindow().toMillis();
    }

    private long execute(DefaultRedisScript<Long> script, List<String> keys, String... arguments) {
        Long outcome = redis.execute(script, keys, (Object[]) arguments);
        if (outcome == null) {
            throw unavailable();
        }
        return outcome;
    }

    private <T> T access(Supplier<T> operation) {
        try {
            return operation.get();
        } catch (AppException exception) {
            throw exception;
        } catch (RuntimeException exception) {
            throw unavailable();
        }
    }

    private PresenceKeys keys(UUID sessionId) {
        return new PresenceKeys("stream:{" + Objects.requireNonNull(sessionId) + "}:");
    }

    private static DefaultRedisScript<Long> script(String name) {
        var script = new DefaultRedisScript<Long>();
        script.setLocation(new ClassPathResource("redis/stream-viewer-presence/" + name + ".lua"));
        script.setResultType(Long.class);
        return script;
    }

    @SuppressWarnings("rawtypes")
    private static DefaultRedisScript<List> listScript(String name) {
        var script = new DefaultRedisScript<List>();
        script.setLocation(new ClassPathResource("redis/stream-viewer-presence/" + name + ".lua"));
        script.setResultType(List.class);
        return script;
    }

    private AppException unavailable() {
        return new AppException(ErrorCode.VIEWER_PRESENCE_UNAVAILABLE);
    }

    private record PresenceKeys(
            String prefix
    ) {
        String closed() {
            return prefix + "closed";
        }

        String viewers() {
            return prefix + "viewers";
        }
    }
}
