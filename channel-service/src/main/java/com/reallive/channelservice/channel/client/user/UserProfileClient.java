package com.reallive.channelservice.channel.client.user;

import com.reallive.channelservice.common.dto.ApiResponse;
import com.reallive.channelservice.common.exception.AppException;
import com.reallive.channelservice.common.exception.ErrorCode;
import feign.FeignException;
import lombok.AccessLevel;
import lombok.RequiredArgsConstructor;
import lombok.experimental.FieldDefaults;
import org.springframework.stereotype.Component;
import org.springframework.web.multipart.MultipartFile;

import java.util.UUID;

@Component
@RequiredArgsConstructor
@FieldDefaults(level = AccessLevel.PRIVATE, makeFinal = true)
public class UserProfileClient {

    UserProfileApiClient api;

    public UserProfileResponse get(UUID userId) {
        if (userId == null) {
            throw new AppException(ErrorCode.CHANNEL_REQUEST_INVALID);
        }
        ApiResponse<UserProfileResponse> response;
        try {
            response = api.get(userId);
        } catch (FeignException exception) {
            throw new AppException(exception.status() == 404
                    ? ErrorCode.USER_NOT_FOUND
                    : ErrorCode.USER_SERVICE_UNAVAILABLE);
        }
        return validateEnvelope(userId, response, 0L);
    }

    public UserProfileResponse update(UUID userId, String displayName, MultipartFile avatar) {
        if (userId == null) {
            throw new AppException(ErrorCode.CHANNEL_REQUEST_INVALID);
        }
        ApiResponse<UserProfileResponse> response;
        try {
            response = api.update(userId, displayName, avatar);
        } catch (FeignException exception) {
            throw new AppException(switch (exception.status()) {
                case 400, 413 -> ErrorCode.CHANNEL_REQUEST_INVALID;
                case 404 -> ErrorCode.USER_NOT_FOUND;
                default -> ErrorCode.USER_SERVICE_UNAVAILABLE;
            });
        }
        UserProfileResponse result = validateEnvelope(userId, response, 1L);
        if ((displayName != null && (result.displayName() == null
                    || result.displayName().isBlank() || result.displayName().length() > 100))
                || (avatar != null && (result.avatarUrl() == null
                    || result.avatarUrl().isBlank() || result.avatarUrl().length() > 500))) {
            throw new AppException(ErrorCode.USER_SERVICE_UNAVAILABLE);
        }
        return result;
    }

    private UserProfileResponse validateEnvelope(
            UUID userId, ApiResponse<UserProfileResponse> response, long minimumVersion) {
        if (response == null
                || response.getStatus() != 200
                || response.getCode() != 1000
                || response.getResult() == null
                || !userId.equals(response.getResult().userId())
                || response.getResult().profileVersion() < minimumVersion) {
            throw new AppException(ErrorCode.USER_SERVICE_UNAVAILABLE);
        }
        return response.getResult();
    }
}
