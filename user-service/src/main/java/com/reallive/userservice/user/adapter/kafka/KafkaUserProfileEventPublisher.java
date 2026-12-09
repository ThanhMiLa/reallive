package com.reallive.userservice.user.adapter.kafka;

import com.reallive.userservice.user.adapter.kafka.message.UserProfileUpdatedMessage;
import lombok.AccessLevel;
import lombok.RequiredArgsConstructor;
import lombok.experimental.FieldDefaults;
import lombok.experimental.NonFinal;
import lombok.extern.slf4j.Slf4j;
import org.apache.kafka.clients.producer.RecordMetadata;
import org.springframework.beans.factory.annotation.Value;
import org.springframework.kafka.core.KafkaTemplate;
import org.springframework.kafka.support.SendResult;
import org.springframework.stereotype.Component;
import tools.jackson.databind.ObjectMapper;

import java.util.UUID;
import java.util.concurrent.CompletableFuture;
import java.util.concurrent.CompletionException;

@Slf4j
@Component
@RequiredArgsConstructor
@FieldDefaults(level = AccessLevel.PRIVATE, makeFinal = true)
public class KafkaUserProfileEventPublisher implements UserProfileEventPublisher {

    KafkaTemplate<String, String> kafkaTemplate;
    ObjectMapper objectMapper;

    @NonFinal
    @Value("${profile-sync.topic:user.profile.updated.v1}")
    String topic;

    @Override
    public void publish(UserProfileUpdatedMessage message) {
        if (topic == null || topic.isBlank() || message == null || message.userId() == null) {
            log.error("Skipping profile sync event publication due to missing topic or userId: topic={}, eventId={}, userId={}, profileVersion={}",
                    topic,
                    message == null ? null : message.eventId(),
                    message == null ? null : message.userId(),
                    message == null ? null : message.profileVersion());
            return;
        }
        UUID eventId = message.eventId();
        UUID userId = message.userId();
        long profileVersion = message.profileVersion();
        try {
            String payload = objectMapper.writeValueAsString(message);
            CompletableFuture<SendResult<String, String>> future =
                    kafkaTemplate.send(topic, userId.toString(), payload);
            if (future == null) {
                log.error("Kafka send returned null future for profile sync event: topic={}, eventId={}, userId={}, profileVersion={}",
                        topic, eventId, userId, profileVersion);
                return;
            }
            future.whenComplete((result, exception) -> handleSendCompletion(result, exception, eventId, userId, profileVersion));
        } catch (RuntimeException exception) {
            log.error("Failed to publish profile sync event: topic={}, eventId={}, userId={}, profileVersion={}, error={}",
                    topic, eventId, userId, profileVersion, exception.getMessage(), exception);
        }
    }

    private void handleSendCompletion(
            SendResult<String, String> result,
            Throwable exception,
            UUID eventId,
            UUID userId,
            long profileVersion
    ) {
        if (exception != null) {
            Throwable cause = exception instanceof CompletionException && exception.getCause() != null
                    ? exception.getCause()
                    : exception;
            log.error("Async delivery failed for profile sync event: eventId={}, userId={}, profileVersion={}, error={}",
                    eventId, userId, profileVersion, cause.getMessage(), cause);
            return;
        }
        RecordMetadata metadata = result == null ? null : result.getRecordMetadata();
        log.info("Published profile sync event: topic={}, partition={}, offset={}, eventId={}, userId={}, profileVersion={}",
                metadata == null ? topic : metadata.topic(),
                metadata == null ? null : metadata.partition(),
                metadata == null ? null : metadata.offset(),
                eventId,
                userId,
                profileVersion);
    }
}
