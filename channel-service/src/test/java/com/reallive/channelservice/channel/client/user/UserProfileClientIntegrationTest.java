package com.reallive.channelservice.channel.client.user;

import com.reallive.channelservice.common.exception.AppException;
import com.reallive.channelservice.common.exception.ErrorCode;
import com.sun.net.httpserver.HttpServer;
import feign.FeignException;
import org.junit.jupiter.api.AfterAll;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.CsvSource;
import org.mockito.Mockito;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.mock.web.MockMultipartFile;
import org.springframework.test.context.ActiveProfiles;
import org.springframework.test.context.DynamicPropertyRegistry;
import org.springframework.test.context.DynamicPropertySource;

import java.io.IOException;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;
import java.util.UUID;
import java.util.concurrent.atomic.AtomicReference;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

@SpringBootTest(properties = "spring.datasource.url=jdbc:h2:mem:profile_client;MODE=PostgreSQL;DB_CLOSE_DELAY=-1")
@ActiveProfiles("test")
class UserProfileClientIntegrationTest {

    static final AtomicReference<String> body = new AtomicReference<>();
    static final AtomicReference<String> path = new AtomicReference<>();
    static final AtomicReference<String> method = new AtomicReference<>();
    static final AtomicReference<String> authorization = new AtomicReference<>();
    static volatile String replyOverride;
    static volatile long profileVersionReply = 1L;
    static volatile int status = 200;
    static final HttpServer server = start();

    @Autowired
    UserProfileClient client;

    @DynamicPropertySource
    static void properties(DynamicPropertyRegistry registry) {
        registry.add("app.service.user", () -> "http://127.0.0.1:" + server.getAddress().getPort());
    }

    @AfterAll
    static void close() {
        server.stop(0);
    }

    @ParameterizedTest
    @CsvSource({"0", "3"})
    void getFetchesChannelProfileOverInternalGetAndAcceptsNonNegativeVersions(long profileVersion) {
        status = 200;
        replyOverride = null;
        profileVersionReply = profileVersion;
        UUID userId = UUID.randomUUID();

        UserProfileResponse result = client.get(userId);

        assertEquals(userId, result.userId());
        assertEquals("Updated", result.displayName());
        assertEquals("https://example.com/new.png", result.avatarUrl());
        assertEquals(profileVersion, result.profileVersion());
        assertEquals("GET", method.get());
        assertEquals("/internal/api/users/" + userId + "/channel-profile", path.get());
        assertNull(authorization.get());
    }

    @Test
    void getRejectsErrorsMismatchedUserIdAndNegativeProfileVersion() {
        UUID userId = UUID.randomUUID();
        try {
            status = 404;
            assertEquals(ErrorCode.USER_NOT_FOUND,
                    assertThrows(AppException.class, () -> client.get(userId)).getErrorCode());

            status = 503;
            assertEquals(ErrorCode.USER_SERVICE_UNAVAILABLE,
                    assertThrows(AppException.class, () -> client.get(userId)).getErrorCode());

            status = 200;
            profileVersionReply = -1L;
            assertEquals(ErrorCode.USER_SERVICE_UNAVAILABLE,
                    assertThrows(AppException.class, () -> client.get(userId)).getErrorCode());

            profileVersionReply = 1L;
            replyOverride = "{\"status\":200,\"code\":1000,\"result\":{\"userId\":\""
                    + UUID.randomUUID() + "\",\"displayName\":\"Updated\",\"avatarUrl\":null,\"profileVersion\":1}}";
            assertEquals(ErrorCode.USER_SERVICE_UNAVAILABLE,
                    assertThrows(AppException.class, () -> client.get(userId)).getErrorCode());

            for (String invalid : new String[]{"{}", "{\"status\":200,\"code\":1000,\"result\":{}}", "null"}) {
                replyOverride = invalid;
                assertEquals(ErrorCode.USER_SERVICE_UNAVAILABLE,
                        assertThrows(AppException.class, () -> client.get(userId)).getErrorCode());
            }
        } finally {
            status = 200;
            profileVersionReply = 1L;
            replyOverride = null;
        }
    }

    @Test
    void getTransportFailurePropagatesWithoutRetrying() {
        UserProfileApiClient api = Mockito.mock(UserProfileApiClient.class);
        FeignException failure = Mockito.mock(FeignException.class);
        Mockito.when(failure.status()).thenReturn(-1);
        UUID userId = UUID.randomUUID();
        Mockito.when(api.get(userId)).thenThrow(failure);

        AppException error = assertThrows(AppException.class, () -> new UserProfileClient(api).get(userId));

        assertEquals(ErrorCode.USER_SERVICE_UNAVAILABLE, error.getErrorCode());
        Mockito.verify(api).get(userId);
        Mockito.verifyNoMoreInteractions(api);
    }

    @ParameterizedTest
    @CsvSource({"true,false", "false,true", "true,true"})
    void encodesOptionalMultipartPartsOverRealPatch(boolean name, boolean avatar) {
        status = 200;
        replyOverride = null;
        profileVersionReply = 2L;
        UUID userId = UUID.randomUUID();
        var file = avatar
                ? new MockMultipartFile("avatar", "face.png", "image/png", "image bytes".getBytes(StandardCharsets.UTF_8))
                : null;

        UserProfileResponse result = client.update(userId, name ? "Updated" : null, file);

        assertEquals(userId, result.userId());
        assertEquals("Updated", result.displayName());
        assertEquals(2L, result.profileVersion());
        assertEquals("PATCH", method.get());
        assertEquals("/internal/api/users/" + userId + "/channel-profile", path.get());
        assertNull(authorization.get());
        assertEquals(name, body.get().contains("name=\"displayName\""));
        assertEquals(avatar, body.get().contains("name=\"avatar\""));
        if (avatar) {
            assertTrue(body.get().contains("image bytes"));
        }
    }

    @Test
    void rejectsFailedAndMalformedUpstreamUpdateResponses() {
        UUID userId = UUID.randomUUID();
        try {
            for (int httpStatus : new int[]{400, 404, 413, 503}) {
                status = httpStatus;
                AppException error = assertThrows(AppException.class, () -> client.update(userId, "Updated", null));
                assertEquals((httpStatus == 400 || httpStatus == 413) ? ErrorCode.CHANNEL_REQUEST_INVALID
                        : httpStatus == 404 ? ErrorCode.USER_NOT_FOUND : ErrorCode.USER_SERVICE_UNAVAILABLE,
                        error.getErrorCode());
            }
            status = 200;
            profileVersionReply = 0L;
            assertEquals(ErrorCode.USER_SERVICE_UNAVAILABLE,
                    assertThrows(AppException.class, () -> client.update(userId, "Updated", null)).getErrorCode());

            profileVersionReply = 1L;
            replyOverride = "{\"status\":200,\"code\":1000,\"result\":{\"userId\":\""
                    + UUID.randomUUID() + "\",\"displayName\":\"Updated\",\"avatarUrl\":\"https://example.com/new.png\",\"profileVersion\":1}}";
            assertEquals(ErrorCode.USER_SERVICE_UNAVAILABLE,
                    assertThrows(AppException.class, () -> client.update(userId, "Updated", null)).getErrorCode());

            for (String invalid : new String[]{"{}", "{\"status\":200,\"code\":1000,\"result\":{}}", "null"}) {
                replyOverride = invalid;
                assertEquals(ErrorCode.USER_SERVICE_UNAVAILABLE,
                        assertThrows(AppException.class, () -> client.update(userId, "Updated", null)).getErrorCode());
            }
        } finally {
            status = 200;
            profileVersionReply = 1L;
            replyOverride = null;
        }
    }

    @Test
    void transportFailurePropagatesWithoutRetrying() {
        UserProfileApiClient api = Mockito.mock(UserProfileApiClient.class);
        FeignException failure = Mockito.mock(FeignException.class);
        Mockito.when(failure.status()).thenReturn(-1);
        UUID userId = UUID.randomUUID();
        Mockito.when(api.update(userId, "Updated", null)).thenThrow(failure);

        AppException error = assertThrows(AppException.class,
                () -> new UserProfileClient(api).update(userId, "Updated", null));

        assertEquals(ErrorCode.USER_SERVICE_UNAVAILABLE, error.getErrorCode());
        Mockito.verify(api).update(userId, "Updated", null);
        Mockito.verifyNoMoreInteractions(api);
    }

    static HttpServer start() {
        try {
            HttpServer http = HttpServer.create(new InetSocketAddress("127.0.0.1", 0), 0);
            http.createContext("/", exchange -> {
                method.set(exchange.getRequestMethod());
                String requestPath = exchange.getRequestURI().getPath();
                path.set(requestPath);
                authorization.set(exchange.getRequestHeaders().getFirst("Authorization"));
                body.set(new String(exchange.getRequestBody().readAllBytes(), StandardCharsets.UTF_8));
                String[] parts = requestPath.split("/");
                String userId = parts.length >= 5 ? parts[4] : UUID.randomUUID().toString();
                String payload = replyOverride != null
                        ? replyOverride
                        : "{\"status\":200,\"code\":1000,\"result\":{\"userId\":\"" + userId
                                + "\",\"displayName\":\"Updated\",\"avatarUrl\":\"https://example.com/new.png\","
                                + "\"profileVersion\":" + profileVersionReply + "}}";
                byte[] response = payload.getBytes(StandardCharsets.UTF_8);
                exchange.getResponseHeaders().set("Content-Type", "application/json");
                exchange.sendResponseHeaders(status, response.length);
                exchange.getResponseBody().write(response);
                exchange.close();
            });
            http.start();
            return http;
        } catch (IOException exception) {
            throw new IllegalStateException(exception);
        }
    }
}
