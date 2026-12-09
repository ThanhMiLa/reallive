package com.reallive.channelservice.channel.adapter.kafka;

import com.reallive.channelservice.channel.adapter.kafka.message.UserProfileUpdatedMessage;
import com.reallive.channelservice.common.exception.AppException;
import com.reallive.channelservice.common.exception.ErrorCode;

import jakarta.validation.Validator;

import lombok.AccessLevel;
import lombok.RequiredArgsConstructor;
import lombok.experimental.FieldDefaults;

import org.springframework.stereotype.Component;

import tools.jackson.databind.JsonNode;
import tools.jackson.databind.ObjectMapper;

import java.net.URI;

@Component
@RequiredArgsConstructor
@FieldDefaults(level = AccessLevel.PRIVATE, makeFinal = true)
public class UserProfileUpdatedEventReader {

    ObjectMapper objectMapper;
    Validator validator;

    /**
     * Parses and validates a serialized user profile update Kafka record against contract
     * constraints, avatar URL formatting, and partition key alignment.
     *
     * @param key Kafka partition key expected to equal the user UUID in the event payload
     * @param json serialized JSON event payload
     * @return validated {@link UserProfileUpdatedMessage}
     * @throws AppException with {@link ErrorCode#CHANNEL_REQUEST_INVALID} when malformed, invalid,
     *     or mismatched
     */
    public UserProfileUpdatedMessage read(String key, String json) {
        if (json == null || json.isBlank()) {
            throw new AppException(ErrorCode.CHANNEL_REQUEST_INVALID);
        }
        try {
            JsonNode tree = objectMapper.readTree(json);
            if (tree == null
                    || !tree.isObject()
                    || !tree.path("schemaVersion").isIntegralNumber()
                    || !tree.path("profileVersion").isIntegralNumber()
                    || !optionalString(tree, "displayName")
                    || !optionalString(tree, "avatarUrl")) {
                throw new AppException(ErrorCode.CHANNEL_REQUEST_INVALID);
            }
            UserProfileUpdatedMessage message =
                    objectMapper.treeToValue(tree, UserProfileUpdatedMessage.class);
            if (message == null || !validator.validate(message).isEmpty()) {
                throw new AppException(ErrorCode.CHANNEL_REQUEST_INVALID);
            }
            if (key == null || !message.userId().toString().equalsIgnoreCase(key)) {
                throw new AppException(ErrorCode.CHANNEL_REQUEST_INVALID);
            }
            validateAvatarUrl(message.avatarUrl());
            return message;
        } catch (AppException exception) {
            throw exception;
        } catch (RuntimeException exception) {
            throw new AppException(ErrorCode.CHANNEL_REQUEST_INVALID);
        }
    }

    private boolean optionalString(JsonNode tree, String fieldName) {
        JsonNode node = tree.get(fieldName);
        return node == null || node.isNull() || node.isString();
    }

    private void validateAvatarUrl(String avatarUrl) {
        if (avatarUrl == null || avatarUrl.isEmpty()) {
            return;
        }
        if (avatarUrl.isBlank()) {
            throw new AppException(ErrorCode.CHANNEL_REQUEST_INVALID);
        }
        URI uri = URI.create(avatarUrl);
        String scheme = uri.getScheme();
        String host = uri.getHost();
        if ((!"http".equalsIgnoreCase(scheme) && !"https".equalsIgnoreCase(scheme))
                || host == null
                || host.isBlank()
                || uri.getPort() > 65535) {
            throw new AppException(ErrorCode.CHANNEL_REQUEST_INVALID);
        }
    }
}
