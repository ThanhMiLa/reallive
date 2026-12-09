package com.reallive.channelservice.channel.configuration;

import static org.junit.jupiter.api.Assertions.assertDoesNotThrow;
import static org.junit.jupiter.api.Assertions.assertThrows;

import org.junit.jupiter.api.Test;
import org.springframework.boot.kafka.autoconfigure.KafkaProperties;

import java.util.List;

class ProfileSyncKafkaConfigurationTest {

    @Test
    void rejectsInvalidKafkaBootstrapAndGroupConfiguration() {
        KafkaProperties missingBootstrap = validKafkaProperties();
        missingBootstrap.setBootstrapServers(List.of());
        ProfileSyncKafkaProperties validProps = new ProfileSyncKafkaProperties();
        assertThrows(
                IllegalStateException.class,
                () -> new ProfileSyncKafkaConfiguration(missingBootstrap, validProps));

        KafkaProperties blankBootstrap = validKafkaProperties();
        blankBootstrap.setBootstrapServers(List.of(" "));
        assertThrows(
                IllegalStateException.class,
                () -> new ProfileSyncKafkaConfiguration(blankBootstrap, validProps));

        KafkaProperties missingGroup = validKafkaProperties();
        missingGroup.getConsumer().setGroupId(" ");
        assertThrows(
                IllegalStateException.class,
                () -> new ProfileSyncKafkaConfiguration(missingGroup, validProps));

        assertDoesNotThrow(
                () -> new ProfileSyncKafkaConfiguration(validKafkaProperties(), validProps));
    }

    @Test
    void validatesPropertiesBoundaries() {
        ProfileSyncKafkaProperties valid = new ProfileSyncKafkaProperties();
        valid.setMaxRetries(0);
        valid.setRetryBackoffMs(0);
        valid.setRetryMultiplier(1.0);
        valid.setRetryMaxIntervalMs(0);
        assertDoesNotThrow(valid::validate);

        ProfileSyncKafkaProperties identicalTopics = new ProfileSyncKafkaProperties();
        identicalTopics.setDeadLetterTopic(identicalTopics.getTopic());
        assertThrows(IllegalStateException.class, identicalTopics::validate);

        ProfileSyncKafkaProperties unresolvedTopic = new ProfileSyncKafkaProperties();
        unresolvedTopic.setTopic("${USER_PROFILE_UPDATED_TOPIC}");
        assertThrows(IllegalStateException.class, unresolvedTopic::validate);

        ProfileSyncKafkaProperties badMultiplier = new ProfileSyncKafkaProperties();
        badMultiplier.setRetryMultiplier(0.5);
        assertThrows(IllegalStateException.class, badMultiplier::validate);

        ProfileSyncKafkaProperties nanMultiplier = new ProfileSyncKafkaProperties();
        nanMultiplier.setRetryMultiplier(Double.NaN);
        assertThrows(IllegalStateException.class, nanMultiplier::validate);

        ProfileSyncKafkaProperties badMaxInterval = new ProfileSyncKafkaProperties();
        badMaxInterval.setRetryBackoffMs(1_000L);
        badMaxInterval.setRetryMaxIntervalMs(500L);
        assertThrows(IllegalStateException.class, badMaxInterval::validate);
    }

    private KafkaProperties validKafkaProperties() {
        KafkaProperties properties = new KafkaProperties();
        properties.setBootstrapServers(List.of("localhost:9092"));
        properties.getConsumer().setGroupId("channel.profile-sync.v1");
        return properties;
    }
}
