package com.reallive.channelservice.channel.client.user;

import java.util.UUID;

public record UserProfileResponse(
        UUID userId,
        String displayName,
        String avatarUrl,
        long profileVersion
) {}
