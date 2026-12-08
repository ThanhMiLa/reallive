package com.reallive.streamservice.stream.adapter.kafka;

import com.reallive.streamservice.common.exception.AppException;
import com.reallive.streamservice.common.exception.ErrorCode;
import com.reallive.streamservice.stream.adapter.kafka.message.MediaIngestEventMessage;
import com.reallive.streamservice.stream.dto.MediaIngestEventCommand;
import com.reallive.streamservice.stream.dto.response.MediaEventResponse;
import com.reallive.streamservice.stream.mapper.MediaEventMapper;
import com.reallive.streamservice.stream.service.StreamMediaLifecycleService;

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
public class MediaIngestEventConsumer {

    MediaIngestEventReader reader;
    MediaEventMapper mapper;
    StreamMediaLifecycleService lifecycleService;

    @KafkaListener(
            id = "stream-media-ingest-events",
            topics = "${stream.media.ingest-kafka.topic}",
            groupId = "${spring.kafka.consumer.group-id}",
            autoStartup = "${stream.media.ingest-kafka.consumer-enabled:true}")
    public void receive(ConsumerRecord<String, String> record) {
        MediaIngestEventMessage message = reader.read(record.key(), record.value());
        MediaIngestEventCommand command = mapper.toIngestCommand(message);
        MediaEventResponse response;
        if ("ONLINE".equals(message.eventType())) {
            response = lifecycleService.onOnline(command);
        } else if ("OFFLINE".equals(message.eventType())) {
            response = lifecycleService.onOffline(command);
        } else {
            throw new AppException(ErrorCode.STREAM_REQUEST_INVALID);
        }

        log.info(
                "Processed media ingest event from Kafka: topic={}, partition={}, offset={},"
                        + " eventId={}, ingestKeyId={}, streamId={}, type={}, outcome={}, status={}",
                record.topic(),
                record.partition(),
                record.offset(),
                message.eventId(),
                command.ingestKeyId(),
                response.streamId(),
                message.eventType(),
                response.outcome(),
                response.status());
    }
}
