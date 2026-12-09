package com.reallive.userservice.user.adapter.kafka;

import com.reallive.userservice.user.adapter.kafka.message.UserProfileUpdatedMessage;

public interface UserProfileEventPublisher {

    /**
     * Publishes a committed user profile synchronization event to Kafka.
     *
     * <p>Implementations log delivery failures rather than throwing so that an already
     * committed HTTP profile update does not fail after commit.</p>
     *
     * @param message the profile update event payload keyed by the user's identifier
     */
    void publish(UserProfileUpdatedMessage message);
}
