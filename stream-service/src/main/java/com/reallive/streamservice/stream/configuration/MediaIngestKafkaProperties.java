package com.reallive.streamservice.stream.configuration;

import lombok.AccessLevel;
import lombok.Data;
import lombok.experimental.FieldDefaults;

import org.springframework.boot.context.properties.ConfigurationProperties;

@Data
@FieldDefaults(level = AccessLevel.PRIVATE)
@ConfigurationProperties(prefix = "stream.media.ingest-kafka")
public class MediaIngestKafkaProperties {

    boolean consumerEnabled = true;
    String topic = "stream.media.ingest-events.v1";
    String deadLetterTopic = "stream.media.ingest-events.v1.dlt";
    int partitions = 3;
    short replicas = 1;
    long retentionMs = 604_800_000L;
    long maxRetries = 2;
    long retryBackoffMs = 1_000L;

    public void validate() {
        if (blank(topic)
                || blank(deadLetterTopic)
                || topic.equals(deadLetterTopic)
                || partitions < 1
                || replicas < 1
                || retentionMs <= 0
                || maxRetries < 0
                || retryBackoffMs < 0) {
            throw new IllegalStateException(
                    "Invalid stream.media.ingest-kafka configuration: require distinct non-blank"
                            + " topics, positive partitions/replicas/retentionMs and non-negative"
                            + " retry settings");
        }
    }

    private boolean blank(String value) {
        return value == null || value.isBlank() || value.startsWith("${");
    }
}
