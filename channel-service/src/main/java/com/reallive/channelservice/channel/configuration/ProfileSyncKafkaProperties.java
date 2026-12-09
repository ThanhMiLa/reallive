package com.reallive.channelservice.channel.configuration;

import lombok.AccessLevel;
import lombok.Data;
import lombok.experimental.FieldDefaults;

import org.springframework.boot.context.properties.ConfigurationProperties;

@Data
@FieldDefaults(level = AccessLevel.PRIVATE)
@ConfigurationProperties(prefix = "channel.profile-sync-kafka")
public class ProfileSyncKafkaProperties {

    boolean consumerEnabled = true;
    String topic = "user.profile.updated.v1";
    String deadLetterTopic = "user.profile.updated.v1.dlt";
    int partitions = 3;
    short replicas = 1;
    long retentionMs = 604_800_000L;
    long maxRetries = 3;
    long retryBackoffMs = 1_000L;
    double retryMultiplier = 2.0;
    long retryMaxIntervalMs = 10_000L;

    public void validate() {
        if (blank(topic)
                || blank(deadLetterTopic)
                || topic.equals(deadLetterTopic)
                || partitions < 1
                || replicas < 1
                || retentionMs <= 0
                || maxRetries < 0
                || retryBackoffMs < 0
                || !(retryMultiplier >= 1.0)
                || Double.isInfinite(retryMultiplier)
                || retryMaxIntervalMs < retryBackoffMs) {
            throw new IllegalStateException(
                    "Invalid channel.profile-sync-kafka configuration: require distinct non-blank"
                            + " topics, positive partitions/replicas/retentionMs, valid multiplier,"
                            + " and non-negative retry settings with retryMaxIntervalMs >="
                            + " retryBackoffMs");
        }
    }

    private boolean blank(String value) {
        return value == null || value.isBlank() || value.startsWith("${");
    }
}
