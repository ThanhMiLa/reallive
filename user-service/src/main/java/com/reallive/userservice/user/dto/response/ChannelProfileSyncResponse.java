package com.reallive.userservice.user.dto.response;

import java.util.UUID;

public record ChannelProfileSyncResponse(
        UUID userId,
        String displayName,
        String avatarUrl,
        long profileVersion
) {}
