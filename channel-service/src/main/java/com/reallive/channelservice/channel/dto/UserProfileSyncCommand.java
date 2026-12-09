package com.reallive.channelservice.channel.dto;

import java.util.UUID;

public record UserProfileSyncCommand(
        UUID userId,
        UUID streamerId,
        String displayName,
        String avatarUrl,
        long profileVersion
) {}
