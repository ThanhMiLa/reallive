package com.reallive.channelservice.channel.configuration;

import com.reallive.channelservice.common.exception.AppException;
import com.reallive.channelservice.common.exception.ErrorCode;

import org.apache.kafka.clients.admin.NewTopic;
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
import org.springframework.util.backoff.ExponentialBackOff;
import org.springframework.util.backoff.FixedBackOff;

@Configuration(proxyBeanMethods = false)
@EnableConfigurationProperties(ProfileSyncKafkaProperties.class)
public class ProfileSyncKafkaConfiguration {

    public ProfileSyncKafkaConfiguration(
            KafkaProperties kafkaProperties, ProfileSyncKafkaProperties properties) {
        if (kafkaProperties.getBootstrapServers().isEmpty()
                || kafkaProperties.getBootstrapServers().stream().anyMatch(String::isBlank)) {
            throw new IllegalStateException("KAFKA_BOOTSTRAP_SERVERS must be configured");
        }
        String groupId = kafkaProperties.getConsumer().getGroupId();
        if (groupId == null || groupId.isBlank()) {
            throw new IllegalStateException(
                    "CHANNEL_PROFILE_SYNC_CONSUMER_GROUP must be configured");
        }
        properties.validate();
    }

    @Bean
    public NewTopics profileSyncTopics(ProfileSyncKafkaProperties properties) {
        return new NewTopics(
                buildTopic(properties.getTopic(), properties),
                buildTopic(properties.getDeadLetterTopic(), properties));
    }

    /**
     * A failed profile sync event is acknowledged only after the broker accepts its dead-letter
     * copy.
     */
    @Bean
    public DefaultErrorHandler profileSyncKafkaErrorHandler(
            KafkaTemplate<String, String> template, ProfileSyncKafkaProperties properties) {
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
                new DefaultErrorHandler(recoverer, transientBackOff(properties));
        handler.setBackOffFunction((record, exception) -> backOff(exception, properties));
        handler.setResetStateOnExceptionChange(false);
        return handler;
    }

    private NewTopic buildTopic(String name, ProfileSyncKafkaProperties properties) {
        return TopicBuilder.name(name)
                .partitions(properties.getPartitions())
                .replicas(properties.getReplicas())
                .config(TopicConfig.RETENTION_MS_CONFIG, Long.toString(properties.getRetentionMs()))
                .config(TopicConfig.SEGMENT_MS_CONFIG, "60000")
                .build();
    }

    private BackOff backOff(Throwable exception, ProfileSyncKafkaProperties properties) {
        if (errorCode(exception) == ErrorCode.CHANNEL_REQUEST_INVALID) {
            return new FixedBackOff(0L, 0L);
        }
        return transientBackOff(properties);
    }

    private BackOff transientBackOff(ProfileSyncKafkaProperties properties) {
        ExponentialBackOff backOff =
                new ExponentialBackOff(
                        properties.getRetryBackoffMs(), properties.getRetryMultiplier());
        backOff.setMaxInterval(properties.getRetryMaxIntervalMs());
        backOff.setMaxAttempts(properties.getMaxRetries());
        return backOff;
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
