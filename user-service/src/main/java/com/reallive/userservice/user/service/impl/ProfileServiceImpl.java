package com.reallive.userservice.user.service.impl;

import com.reallive.userservice.common.exception.AppException;
import com.reallive.userservice.common.exception.ErrorCode;
import com.reallive.userservice.common.service.R2StorageService;
import com.reallive.userservice.streamer.entity.StreamerEntity;
import com.reallive.userservice.streamer.repository.StreamerRepository;
import com.reallive.userservice.user.adapter.kafka.UserProfileEventPublisher;
import com.reallive.userservice.user.adapter.kafka.message.UserProfileUpdatedMessage;
import com.reallive.userservice.user.dto.request.UpdateProfileRequest;
import com.reallive.userservice.user.dto.response.ChannelProfileSyncResponse;
import com.reallive.userservice.user.dto.response.ChatProfileSnapshot;
import com.reallive.userservice.user.dto.response.UserProfileResponse;
import com.reallive.userservice.user.entity.ProfileEntity;
import com.reallive.userservice.user.mapper.ProfileMapper;
import com.reallive.userservice.user.repository.ProfileRepository;
import com.reallive.userservice.user.service.ProfileService;
import com.reallive.userservice.user.util.AvatarValidator;
import com.reallive.userservice.user.util.AvatarValidator.AvatarImage;
import lombok.AccessLevel;
import lombok.RequiredArgsConstructor;
import lombok.experimental.FieldDefaults;
import lombok.extern.slf4j.Slf4j;
import org.springframework.stereotype.Service;
import org.springframework.transaction.annotation.Transactional;
import org.springframework.transaction.support.TransactionSynchronization;
import org.springframework.transaction.support.TransactionSynchronizationManager;

import java.time.Instant;
import java.util.List;
import java.util.UUID;

@Slf4j
@Service
@RequiredArgsConstructor
@FieldDefaults(level = AccessLevel.PRIVATE, makeFinal = true)
public class ProfileServiceImpl implements ProfileService {
    ProfileRepository profileRepository;
    R2StorageService r2StorageService;
    ProfileMapper profileMapper;
    StreamerRepository streamerRepository;
    UserProfileEventPublisher userProfileEventPublisher;

    @Override
    @Transactional(readOnly = true)
    public List<ChatProfileSnapshot> getChatProfiles(List<UUID> userIds) {
        return profileRepository.findByUserIdIn(userIds).stream()
                .map(profile -> new ChatProfileSnapshot(profile.getUser().getId(), profile.getDisplayName(),
                        profile.getAvatarUrl(), profile.getUser().getUsername()))
                .toList();
    }

    @Override
    @Transactional(readOnly = true)
    public UserProfileResponse getMyProfile(UUID userId) {
        ProfileEntity profile = profileRepository.findByUserId(userId)
                .orElseThrow(() -> new AppException(ErrorCode.PROFILE_NOT_FOUND));

        return profileMapper.toResponse(profile);
    }

    @Override
    @Transactional
    public UserProfileResponse updateMyProfile(UUID userId, UpdateProfileRequest request) {
        ProfileEntity profile = applyProfileUpdate(userId, request);
        return profileMapper.toResponse(profile);
    }

    @Override
    @Transactional(readOnly = true)
    public ChannelProfileSyncResponse getChannelProfileSnapshot(UUID userId) {
        ProfileEntity profile = profileRepository.findByUserId(userId)
                .orElseThrow(() -> new AppException(ErrorCode.PROFILE_NOT_FOUND));

        return toChannelProfileSyncResponse(userId, profile);
    }

    @Override
    @Transactional
    public ChannelProfileSyncResponse updateFromChannel(UUID userId, UpdateProfileRequest request) {
        ProfileEntity profile = applyProfileUpdate(userId, request);
        return toChannelProfileSyncResponse(userId, profile);
    }

    private ProfileEntity applyProfileUpdate(UUID userId, UpdateProfileRequest request) {
        if (request == null
                || (request.getDisplayName() == null && request.getDob() == null && request.getAvatar() == null)) {
            throw new AppException(ErrorCode.PROFILE_UPDATE_EMPTY);
        }
        AvatarImage avatar = request.getAvatar() == null ? null : AvatarValidator.validate(request.getAvatar());
        ProfileEntity profile = profileRepository.findByUserIdForUpdate(userId)
                .orElseThrow(() -> new AppException(ErrorCode.PROFILE_NOT_FOUND));

        if (request.getDisplayName() != null) {
            profile.setDisplayName(request.getDisplayName().strip());
        }
        if (request.getDob() != null) {
            profile.setDob(request.getDob());
        }
        if (avatar != null) {
            replaceAvatar(profile, userId, avatar);
        }

        boolean profileSynced = request.getDisplayName() != null || avatar != null;
        if (profileSynced) {
            profile.setProfileVersion(profile.getProfileVersion() + 1);
        }
        profileRepository.save(profile);

        if (profileSynced) {
            publishProfileUpdatedAfterCommit(userId, profile);
        }
        return profile;
    }

    private ChannelProfileSyncResponse toChannelProfileSyncResponse(UUID userId, ProfileEntity profile) {
        return new ChannelProfileSyncResponse(
                userId,
                profile.getDisplayName(),
                profile.getAvatarUrl(),
                profile.getProfileVersion());
    }

    private void publishProfileUpdatedAfterCommit(UUID userId, ProfileEntity profile) {
        UUID streamerId = streamerRepository.findByUserId(userId)
                .map(StreamerEntity::getId)
                .orElse(null);
        UserProfileUpdatedMessage message = new UserProfileUpdatedMessage(
                1,
                UUID.randomUUID(),
                userId,
                streamerId,
                profile.getDisplayName(),
                profile.getAvatarUrl(),
                profile.getProfileVersion(),
                Instant.now());
        if (TransactionSynchronizationManager.isSynchronizationActive()) {
            TransactionSynchronizationManager.registerSynchronization(new TransactionSynchronization() {
                @Override
                public void afterCommit() {
                    userProfileEventPublisher.publish(message);
                }
            });
        } else {
            userProfileEventPublisher.publish(message);
        }
    }

    private void replaceAvatar(ProfileEntity profile, UUID userId, AvatarImage avatar) {
        String objectKey = "avatars/" + userId + "/" + UUID.randomUUID() + "." + avatar.extension();
        String newAvatarUrl = r2StorageService.getPublicUrl(objectKey);
        if (newAvatarUrl.length() > 500) {
            throw new IllegalStateException("Configured avatar URL exceeds the database column length");
        }
        registerAvatarCleanup(userId, objectKey);
        r2StorageService.upload(objectKey, avatar.content(), avatar.contentType());
        profile.setAvatarUrl(newAvatarUrl);
    }

    /** R2 operations are compensated after the database transaction outcome is known. */
    private void registerAvatarCleanup(UUID userId, String objectKey) {
        TransactionSynchronizationManager.registerSynchronization(new TransactionSynchronization() {
            @Override
            public void afterCompletion(int status) {
                try {
                    // Committed avatars remain available to historical chat snapshots.
                    if (status == STATUS_ROLLED_BACK) {
                        r2StorageService.deleteQuietly(objectKey);
                    } else if (status != STATUS_COMMITTED) {
                        log.warn("Transaction outcome is unknown for avatar {}; manual cleanup may be required", objectKey);
                    }
                } catch (RuntimeException exception) {
                    log.warn("Avatar cleanup failed for user {}; retry cleanup is required", userId);
                }
            }
        });
    }

}
