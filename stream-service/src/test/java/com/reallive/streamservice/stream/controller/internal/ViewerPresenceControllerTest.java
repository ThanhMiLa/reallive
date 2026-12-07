package com.reallive.streamservice.stream.controller.internal;

import com.reallive.streamservice.common.adapter.redis.RedisAuthoritiesReader;
import com.reallive.streamservice.common.exception.AppException;
import com.reallive.streamservice.common.exception.ErrorCode;
import com.reallive.streamservice.common.security.CustomJwtDecoder;
import com.reallive.streamservice.common.security.JwtAccessDeniedHandler;
import com.reallive.streamservice.common.security.JwtAuthenticationEntryPoint;
import com.reallive.streamservice.common.security.SecurityConfig;
import com.reallive.streamservice.stream.adapter.redis.StreamViewerPresenceStore;
import com.reallive.streamservice.stream.configuration.CcuConfiguration;
import com.reallive.streamservice.stream.dto.StreamPresenceSessionSnapshot;
import com.reallive.streamservice.stream.entity.enums.StreamSessionStatus;
import com.reallive.streamservice.stream.repository.StreamSessionRepository;
import com.reallive.streamservice.stream.service.impl.StreamViewerPresenceServiceImpl;

import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.webmvc.test.autoconfigure.WebMvcTest;
import org.springframework.context.annotation.Import;
import org.springframework.http.MediaType;
import org.springframework.test.context.ActiveProfiles;
import org.springframework.test.context.bean.override.mockito.MockitoBean;
import org.springframework.test.web.servlet.MockMvc;

import java.time.Clock;
import java.time.Instant;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.UUID;

import static org.mockito.ArgumentMatchers.any;
import static org.mockito.Mockito.doThrow;
import static org.mockito.Mockito.verify;
import static org.mockito.Mockito.verifyNoInteractions;
import static org.mockito.Mockito.when;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.content;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.jsonPath;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.status;

@WebMvcTest(
        controllers = InternalViewerPresenceController.class,
        properties = {
                "stream.ccu.enabled=true",
                "auth.cookie.access-token.name=access_token",
                "ACCESS_TOKEN_COOKIE_NAME=access_token",
                "STREAM_DB_PASSWORD=test-placeholder-only"
        }
)
@Import({
        SecurityConfig.class,
        JwtAuthenticationEntryPoint.class,
        JwtAccessDeniedHandler.class,
        CcuConfiguration.class,
        StreamViewerPresenceServiceImpl.class
})
@ActiveProfiles("dev")
class ViewerPresenceControllerTest {

    private static final String PATH = "/stream/internal/api/viewer-heartbeats";
    private static final Instant NOW = Instant.parse("2026-12-07T12:00:00Z");
    private static final long NOW_MS = NOW.toEpochMilli();

    @Autowired
    private MockMvc mvc;

    @MockitoBean
    private StreamViewerPresenceStore store;

    @MockitoBean
    private StreamSessionRepository sessions;

    @MockitoBean
    private Clock streamClock;

    @MockitoBean
    private CustomJwtDecoder decoder;

    @MockitoBean
    private RedisAuthoritiesReader authorities;

    private UUID sessionId;
    private UUID userId;
    private UUID ownerId;
    private String body;

    @BeforeEach
    void setUp() {
        sessionId = UUID.randomUUID();
        userId = UUID.randomUUID();
        ownerId = UUID.randomUUID();
        when(streamClock.millis()).thenReturn(NOW_MS);
        when(sessions.findPresenceSnapshotsByIdIn(Set.of(sessionId)))
                .thenReturn(
                        List.of(
                                new StreamPresenceSessionSnapshot(
                                        sessionId, ownerId, StreamSessionStatus.LIVE)));
        body =
                """
                {
                  "sentAtMs": %d,
                  "sessions": [
                    {
                      "sessionId": "%s",
                      "viewers": [
                        { "userId": "%s", "seenAtMs": %d }
                      ]
                    }
                  ]
                }
                """
                        .formatted(NOW_MS, sessionId, userId, NOW_MS - 1_000);
    }

    @Test
    void heartbeatBatchDoesNotRequireServiceOrAccountAuthentication() throws Exception {
        mvc.perform(
                        post(PATH)
                                .contextPath("/stream")
                                .contentType(MediaType.APPLICATION_JSON)
                                .content(body))
                .andExpect(status().isOk())
                .andExpect(content().string(""));

        verify(store).upsertBatch(sessionId, Map.of(userId, NOW_MS - 1_000));
        verifyNoInteractions(decoder, authorities);
    }

    @Test
    void legacyInternalTokenAndAuthorizationHeaderDoNotTriggerAccountAuth() throws Exception {
        mvc.perform(
                        post(PATH)
                                .contextPath("/stream")
                                .header("X-Internal-Token", "ignored")
                                .header("Authorization", "Bearer malformed")
                                .contentType(MediaType.APPLICATION_JSON)
                                .content(body))
                .andExpect(status().isOk());

        verify(store).upsertBatch(sessionId, Map.of(userId, NOW_MS - 1_000));
        verifyNoInteractions(decoder, authorities);
    }

    @Test
    void invalidPayloadsReturn400BeforeProcessingPresence() throws Exception {
        for (String invalid :
                List.of(
                        "{}",
                        body.replace(sessionId.toString(), "not-a-uuid"),
                        body.replace(userId.toString(), "not-a-uuid"),
                        body.replace("\"sentAtMs\": " + NOW_MS, "\"sentAtMs\": 0"),
                        body.replace("\"seenAtMs\": " + (NOW_MS - 1_000), "\"seenAtMs\": -1"),
                        """
                        {
                          "sentAtMs": %d,
                          "sessions": [
                            { "sessionId": "%s", "viewers": [] }
                          ]
                        }
                        """
                                .formatted(NOW_MS, sessionId))) {
            mvc.perform(
                            post(PATH)
                                    .contextPath("/stream")
                                    .contentType(MediaType.APPLICATION_JSON)
                                    .content(invalid))
                    .andExpect(status().isBadRequest())
                    .andExpect(jsonPath("$.code").value(1004));
        }

        verifyNoInteractions(store, sessions);
    }

    @Test
    void redisUnavailableReturns503() throws Exception {
        doThrow(new AppException(ErrorCode.VIEWER_PRESENCE_UNAVAILABLE))
                .when(store)
                .upsertBatch(any(), any());

        mvc.perform(
                        post(PATH)
                                .contextPath("/stream")
                                .contentType(MediaType.APPLICATION_JSON)
                                .content(body))
                .andExpect(status().isServiceUnavailable())
                .andExpect(jsonPath("$.status").value(503))
                .andExpect(jsonPath("$.code").value(1016));
    }

    @Test
    void heartbeatEndpointCannotBeReachedThroughPublicNamespaceOrChildPaths() throws Exception {
        for (String path :
                List.of(
                        "/stream/api/viewer-heartbeats",
                        "/stream/internal/api/viewer-events",
                        PATH + "/other")) {
            mvc.perform(
                            post(path)
                                    .contextPath("/stream")
                                    .contentType(MediaType.APPLICATION_JSON)
                                    .content(body))
                    .andExpect(status().isUnauthorized());
        }

        verifyNoInteractions(store, sessions);
    }

    @Test
    void ownerReadyAndEndedSessionsAreAcknowledgedWithoutWritingToStore() throws Exception {
        mvc.perform(
                        post(PATH)
                                .contextPath("/stream")
                                .contentType(MediaType.APPLICATION_JSON)
                                .content(body.replace(userId.toString(), ownerId.toString())))
                .andExpect(status().isOk());

        when(sessions.findPresenceSnapshotsByIdIn(Set.of(sessionId)))
                .thenReturn(
                        List.of(
                                new StreamPresenceSessionSnapshot(
                                        sessionId, ownerId, StreamSessionStatus.READY)));
        mvc.perform(
                        post(PATH)
                                .contextPath("/stream")
                                .contentType(MediaType.APPLICATION_JSON)
                                .content(body))
                .andExpect(status().isOk());

        when(sessions.findPresenceSnapshotsByIdIn(Set.of(sessionId)))
                .thenReturn(
                        List.of(
                                new StreamPresenceSessionSnapshot(
                                        sessionId, ownerId, StreamSessionStatus.ENDED)));
        mvc.perform(
                        post(PATH)
                                .contextPath("/stream")
                                .contentType(MediaType.APPLICATION_JSON)
                                .content(body))
                .andExpect(status().isOk());

        verifyNoInteractions(store);
    }
}
