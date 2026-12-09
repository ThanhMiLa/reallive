package com.reallive.channelservice.channel.adapter.kafka;

import com.reallive.channelservice.channel.adapter.kafka.message.UserProfileUpdatedMessage;
import com.reallive.channelservice.channel.dto.ProfileSyncOutcome;
import com.reallive.channelservice.channel.dto.UserProfileSyncCommand;
import com.reallive.channelservice.channel.service.ChannelService;

import lombok.AccessLevel;
import lombok.RequiredArgsConstructor;
import lombok.experimental.FieldDefaults;
import lombok.extern.slf4j.Slf4j;

import org.apache.kafka.clients.consumer.ConsumerRecord;
import org.springframework.kafka.annotation.KafkaListener;
import org.springframework.stereotype.Component;

@Slf4j
@Component
@RequiredArgsConstructor
@FieldDefaults(level = AccessLevel.PRIVATE, makeFinal = true)
public class UserProfileUpdatedEventConsumer {

    UserProfileUpdatedEventReader reader;
    ChannelService channelService;

    @KafkaListener(
            id = "channel-user-profile-updated",
            topics = "${channel.profile-sync-kafka.topic}",
            groupId = "${spring.kafka.consumer.group-id}",
            autoStartup = "${channel.profile-sync-kafka.consumer-enabled:true}")
    public void receive(ConsumerRecord<String, String> record) {
        UserProfileUpdatedMessage message = reader.read(record.key(), record.value());
        UserProfileSyncCommand command =
                new UserProfileSyncCommand(
                        message.userId(),
                        message.streamerId(),
                        message.displayName(),
                        message.avatarUrl(),
                        message.profileVersion());
        ProfileSyncOutcome outcome = channelService.applyUserProfileUpdate(command);

        log.info(
                "Processed user profile updated event from Kafka: topic={}, partition={},"
                        + " offset={}, eventId={}, userId={}, streamerId={}, profileVersion={},"
                        + " outcome={}",
                record.topic(),
                record.partition(),
                record.offset(),
                message.eventId(),
                message.userId(),
                message.streamerId(),
                message.profileVersion(),
                outcome);
    }
}
