package com.reallive.streamservice.stream.configuration;

import com.reallive.streamservice.common.exception.AppException;
import com.reallive.streamservice.common.exception.ErrorCode;

import org.apache.kafka.common.TopicPartition;
import org.apache.kafka.common.config.TopicConfig;
import org.springframework.boot.context.properties.EnableConfigurationProperties;
import org.springframework.boot.kafka.autoconfigure.KafkaProperties;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Configuration;
import org.springframework.kafka.config.TopicBuilder;
import org.springframework.kafka.core.KafkaAdmin.NewTopics;
import org.springframework.kafka.core.KafkaTemplate;
import org.springframework.kafka.listener.DeadLetterPublishingRecoverer;
import org.springframework.kafka.listener.DefaultErrorHandler;
import org.springframework.kafka.support.LoggingProducerListener;
import org.springframework.util.backoff.BackOff;
import org.springframework.util.backoff.FixedBackOff;

@Configuration(proxyBeanMethods = false)
@EnableConfigurationProperties(MediaIngestKafkaProperties.class)
public class MediaIngestKafkaConfiguration {

    public MediaIngestKafkaConfiguration(
            KafkaProperties kafkaProperties, MediaIngestKafkaProperties properties) {
        if (kafkaProperties.getBootstrapServers().isEmpty()
                || kafkaProperties.getBootstrapServers().stream().anyMatch(String::isBlank)) {
            throw new IllegalStateException("KAFKA_BOOTSTRAP_SERVERS must be configured");
        }
        String groupId = kafkaProperties.getConsumer().getGroupId();
        if (groupId == null || groupId.isBlank()) {
            throw new IllegalStateException(
                    "STREAM_MEDIA_INGEST_CONSUMER_GROUP must be configured");
        }
        properties.validate();
    }

    @Bean
    public NewTopics mediaIngestTopics(MediaIngestKafkaProperties properties) {
        return new NewTopics(
                TopicBuilder.name(properties.getTopic())
                        .partitions(properties.getPartitions())
                        .replicas(properties.getReplicas())
                        .config(
                                TopicConfig.RETENTION_MS_CONFIG,
                                Long.toString(properties.getRetentionMs()))
                        .config(TopicConfig.SEGMENT_MS_CONFIG, "60000")
                        .build(),
                TopicBuilder.name(properties.getDeadLetterTopic())
                        .partitions(properties.getPartitions())
                        .replicas(properties.getReplicas())
                        .config(
                                TopicConfig.RETENTION_MS_CONFIG,
                                Long.toString(properties.getRetentionMs()))
                        .config(TopicConfig.SEGMENT_MS_CONFIG, "60000")
                        .build());
    }

    /** A failed ingest event is acknowledged only after the broker accepts its dead-letter copy. */
    @Bean
    public DefaultErrorHandler mediaIngestKafkaErrorHandler(
            KafkaTemplate<String, String> template, MediaIngestKafkaProperties properties) {
        LoggingProducerListener<String, String> listener = new LoggingProducerListener<>();
        listener.setIncludeContents(false);
        template.setProducerListener(listener);
        DeadLetterPublishingRecoverer recoverer =
                new DeadLetterPublishingRecoverer(
                        template,
                        (record, exception) ->
                                new TopicPartition(
                                        properties.getDeadLetterTopic(), record.partition()));
        recoverer.setFailIfSendResultIsError(true);
        recoverer.setLogRecoveryRecord(false);
        DefaultErrorHandler handler =
                new DefaultErrorHandler(
                        recoverer,
                        new FixedBackOff(
                                properties.getRetryBackoffMs(), properties.getMaxRetries()));
        handler.setBackOffFunction((record, exception) -> backOff(exception, properties));
        handler.setResetStateOnExceptionChange(false);
        return handler;
    }

    private BackOff backOff(Throwable exception, MediaIngestKafkaProperties properties) {
        ErrorCode code = errorCode(exception);
        if (code == ErrorCode.STREAM_REQUEST_INVALID) {
            return new FixedBackOff(0L, 0L);
        }
        return new FixedBackOff(properties.getRetryBackoffMs(), properties.getMaxRetries());
    }

    private ErrorCode errorCode(Throwable exception) {
        for (Throwable cause = exception; cause != null; cause = cause.getCause()) {
            if (cause instanceof AppException appException) {
                return appException.getErrorCode();
            }
        }
        return null;
    }
}
