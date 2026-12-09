package com.reallive.userservice.user.service;

import com.reallive.userservice.common.exception.AppException;
import com.reallive.userservice.common.exception.ErrorCode;
import com.reallive.userservice.user.dto.request.UpdateProfileRequest;
import com.reallive.userservice.user.dto.response.ChannelProfileSyncResponse;
import com.reallive.userservice.user.dto.response.ChatProfileSnapshot;
import com.reallive.userservice.user.dto.response.UserProfileResponse;

import java.util.List;
import java.util.UUID;

public interface ProfileService {

    /**
     * Retrieves available chat profiles.
     *
     * @param userIds requested user IDs
     * @return matching profiles
     */
    List<ChatProfileSnapshot> getChatProfiles(List<UUID> userIds);

    /**
     * Retrieves the profile and account details of the specified authenticated user.
     *
     * @param userId the authenticated user whose profile is requested
     * @return the user's profile and account details; avatar URL and date of birth may be {@code null}
     * @throws AppException with {@link ErrorCode#PROFILE_NOT_FOUND} if the profile does not exist
     */
    UserProfileResponse getMyProfile(UUID userId);

    /**
     * Persists changes to the specified authenticated user's profile and returns the updated details.
     *
     * <p>Fields set to {@code null} remain unchanged, and at least one field must be supplied.
     * Display names are stripped of leading and trailing whitespace. A supplied avatar must be
     * a readable JPEG, PNG or WebP image with at most 16 million pixels.</p>
     *
     * <p>Avatar replacement uploads a new image and updates its URL. Cleanup of the new upload
     * after rollback is best effort; cleanup failure does not mask the rollback.</p>
     *
     * <p>When a display name or avatar is supplied, the profile version is incremented and a
     * synchronization event is published asynchronously to Kafka after the database transaction
     * commits. Date-of-birth-only updates do not increment the profile version or publish an event.
     * No synchronous calls are made to Channel Service, and publication failures are logged without
     * failing the committed profile update.</p>
     *
     * @param userId the authenticated user whose profile is updated
     * @param request the profile fields to change, with {@code null} fields left unchanged
     * @return the updated profile and account details; avatar URL and date of birth may be {@code null}
     * @throws AppException with {@link ErrorCode#PROFILE_UPDATE_EMPTY} if no field is supplied,
     *                      {@link ErrorCode#PROFILE_NOT_FOUND} if the profile does not exist,
     *                      {@link ErrorCode#AVATAR_INVALID} if the avatar is invalid, or
     *                      {@link ErrorCode#AVATAR_UPLOAD_FAILED} if uploading the avatar fails
     * @throws IllegalStateException if the configured avatar URL exceeds the supported length
     */
    UserProfileResponse updateMyProfile(UUID userId, UpdateProfileRequest request);

    /**
     * Retrieves the synchronized profile snapshot for Channel Service reconciliation.
     *
     * @param userId the user whose synchronized profile snapshot is requested
     * @return the synchronized profile fields and current profile version; avatar URL may be {@code null}
     * @throws AppException with {@link ErrorCode#PROFILE_NOT_FOUND} if the profile does not exist
     */
    ChannelProfileSyncResponse getChannelProfileSnapshot(UUID userId);

    /**
     * Applies a channel-originated profile edit and returns the synchronized profile snapshot.
     *
     * <p>Avatar validation, upload, rollback cleanup, profile version increment, and post-commit
     * Kafka publication follow the same rules as {@link #updateMyProfile(UUID, UpdateProfileRequest)}.
     * No synchronous calls are made back to Channel Service; callers persist the returned snapshot
     * and version in their own transaction.</p>
     *
     * @param userId the owner resolved from the internal channel request
     * @param request the profile changes; omitted fields remain unchanged
     * @return the updated synchronized profile snapshot including the new profile version
     * @throws AppException with {@link ErrorCode#PROFILE_UPDATE_EMPTY} if no field is supplied,
     *                      {@link ErrorCode#PROFILE_NOT_FOUND} if the profile does not exist,
     *                      {@link ErrorCode#AVATAR_INVALID} if the avatar is invalid, or
     *                      {@link ErrorCode#AVATAR_UPLOAD_FAILED} if uploading the avatar fails
     * @throws IllegalStateException if the configured avatar URL exceeds the supported length
     */
    ChannelProfileSyncResponse updateFromChannel(UUID userId, UpdateProfileRequest request);
}
