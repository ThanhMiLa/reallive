package com.reallive.streamservice.stream.adapter.kafka;

import com.reallive.streamservice.common.exception.AppException;
import com.reallive.streamservice.common.exception.ErrorCode;
import com.reallive.streamservice.stream.adapter.kafka.message.MediaIngestEventMessage;
import com.reallive.streamservice.stream.mapper.MediaEventMapper;

import jakarta.validation.Validator;

import lombok.AccessLevel;
import lombok.RequiredArgsConstructor;
import lombok.experimental.FieldDefaults;

import org.springframework.stereotype.Component;

import tools.jackson.databind.JsonNode;
import tools.jackson.databind.ObjectMapper;

import java.util.UUID;

@Component
@RequiredArgsConstructor
@FieldDefaults(level = AccessLevel.PRIVATE, makeFinal = true)
public class MediaIngestEventReader {

    ObjectMapper objectMapper;
    Validator validator;
    MediaEventMapper mapper;

    /**
     * Parses and validates a serialized media ingest Kafka record against contract constraints and
     * partition key alignment.
     *
     * @param key Kafka partition key expected to equal the ingest key UUID in {@code path}
     * @param json serialized JSON event payload
     * @return validated {@link MediaIngestEventMessage}
     * @throws AppException with {@link ErrorCode#STREAM_REQUEST_INVALID} when malformed or mismatched
     */
    public MediaIngestEventMessage read(String key, String json) {
        if (json == null || json.isBlank()) {
            throw new AppException(ErrorCode.STREAM_REQUEST_INVALID);
        }
        try {
            JsonNode tree = objectMapper.readTree(json);
            if (tree == null
                    || !tree.isObject()
                    || !tree.path("schemaVersion").isIntegralNumber()
                    || !tree.path("eventType").isString()
                    || !tree.path("path").isString()
                    || !tree.path("sourceType").isString()) {
                throw new AppException(ErrorCode.STREAM_REQUEST_INVALID);
            }
            MediaIngestEventMessage message =
                    objectMapper.treeToValue(tree, MediaIngestEventMessage.class);
            if (message == null || !validator.validate(message).isEmpty()) {
                throw new AppException(ErrorCode.STREAM_REQUEST_INVALID);
            }
            UUID ingestKeyId = mapper.extractIngestKeyId(message.path());
            if (key == null || !ingestKeyId.toString().equalsIgnoreCase(key)) {
                throw new AppException(ErrorCode.STREAM_REQUEST_INVALID);
            }
            return message;
        } catch (AppException exception) {
            throw exception;
        } catch (RuntimeException exception) {
            throw new AppException(ErrorCode.STREAM_REQUEST_INVALID);
        }
    }
}
