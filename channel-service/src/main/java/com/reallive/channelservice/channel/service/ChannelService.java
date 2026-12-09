package com.reallive.channelservice.channel.service;

import com.reallive.channelservice.channel.dto.ProfileSyncOutcome;
import com.reallive.channelservice.channel.dto.UserProfileSyncCommand;
import com.reallive.channelservice.channel.dto.request.FollowingChannelListRequest;
import com.reallive.channelservice.channel.dto.request.UnfollowedChannelListRequest;
import com.reallive.channelservice.channel.dto.request.UpdateChannelRequest;
import com.reallive.channelservice.channel.dto.response.ChannelListResponse;
import com.reallive.channelservice.channel.dto.response.ChannelResponse;
import com.reallive.channelservice.channel.dto.response.OwnChannelResponse;
import com.reallive.channelservice.channel.dto.response.StreamingChannelContextResponse;
import com.reallive.channelservice.common.dto.PageResponse;
import com.reallive.channelservice.common.exception.AppException;

import java.util.UUID;

public interface ChannelService {

    /**
     * Retrieves the non-deleted channel owned by the authenticated user with its assigned categories.
     *
     * @param userId the authenticated owner's user ID
     * @return the channel profile, category IDs and names, and stored follower count
     * @throws AppException if the user ID is missing or the channel does not exist
     */
    OwnChannelResponse getOwnChannel(UUID userId);

    /**
     * Retrieves active, non-deleted channels followed by the authenticated user, excluding their own channels.
     *
     * <p>Exactly one business sort is applied: follower count (descending by default) or the current
     * user's follow timestamp, in either direction. Creation time and ID descending break ties.
     * Keyword, category and interest filtering are not supported. Pagination totals include the same
     * eligibility and ownership rules. No remote service is called and no data is changed.</p>
     *
     * @param userId the required authenticated user UUID
     * @param request the validated single sort criterion, direction, zero-based page and page size from 1 to 100
     * @return the channel summaries and pagination totals, including an empty page when no channels match
     * @throws AppException if the identity is missing or the page offset exceeds the supported integer range
     */
    PageResponse<ChannelListResponse> getFollowingChannels(UUID userId, FollowingChannelListRequest request);

    /**
     * Retrieves active, non-deleted channels not followed by the authenticated user, excluding their own channels.
     *
     * <p>When the user ID is null, all active, non-deleted channels are eligible and user interests
     * are not read. Optional keyword and category filters still apply, with follower order alone.</p>
     *
     * <p>Supplied keyword and active-category filters combine with AND; categories use any-match.
     * Null or blank keywords disable text filtering. With either filter present, only matching
     * channels are returned, ordered by follower count descending without reading user interests.
     * With no filters and an authenticated user, User Service supplies interests and matching channels precede all other
     * eligible channels. Interests never exclude channels. Empty interests or a temporary upstream
     * outage use follower order alone. Each group uses follower count descending, then creation time
     * and ID descending. Ordering precedes pagination; totals include all eligible channels.
     * Legacy channels with a null owner remain eligible. This operation changes no data.</p>
     *
     * @param userId the authenticated user UUID, or {@code null} for an anonymous request
     * @param request the validated optional filters, DESC direction, zero-based page and page size from 1 to 100
     * @return the channel summaries and pagination totals, including an empty page when filters have no matches
     * @throws AppException if the offset is invalid, the authenticated user is missing,
     *                      or the upstream response is invalid
     */
    PageResponse<ChannelListResponse> getUnfollowedChannels(UUID userId, UnfollowedChannelListRequest request);

    /**
     * Returns the owner's existing channel or idempotently creates an active channel from their user profile.
     *
     * <p>Existing non-deleted channels are returned unchanged without calling User Service. Otherwise,
     * User Service must resolve an active streamer and supply the owner's channel profile and monotonic
     * {@code profileVersion} via {@code GET /internal/api/users/{userId}/channel-profile} before the
     * short local creation transaction starts. The returned {@code profileVersion} seeds the channel's
     * {@code synced_profile_version} so later asynchronous Kafka profile updates only apply newer
     * versions. Concurrent requests return the same channel through database uniqueness constraints. A
     * soft-deleted channel cannot be recreated. No remote call holds a database transaction or row
     * lock. An ambient caller transaction is suspended, and channel creation commits independently.</p>
     *
     * @param userId the authenticated owner's user UUID
     * @return the existing or newly created channel with its assigned categories and follower count
     * @throws AppException if the identity is missing, the streamer or user is missing or inactive,
     *                      the channel is soft-deleted, User Service is unavailable, or the inserted
     *                      channel cannot be read
     */
    OwnChannelResponse createOwnChannel(UUID userId);

    /**
     * Applies an asynchronous user profile synchronization command to the user's non-deleted channel.
     *
     * <p>Updates are serialized under a pessimistic row lock and execute regardless of channel status.
     * Events without a {@code streamerId} or without a matching non-deleted channel return
     * {@link ProfileSyncOutcome#IGNORED_NO_CHANNEL}. Events whose {@code profileVersion} is less than or
     * equal to the channel's stored {@code synced_profile_version} are idempotently ignored with
     * {@link ProfileSyncOutcome#IGNORED_STALE_VERSION} without modifying the channel. Newer versions
     * copy non-blank {@code displayName} (trimmed) and non-blank {@code avatarUrl}, advance
     * {@code synced_profile_version}, and return {@link ProfileSyncOutcome#APPLIED}; null or blank
     * profile fields preserve existing channel values. This operation reconciles profile edits when
     * {@link #updateChannel(UUID, UpdateChannelRequest)} commits in User Service before a local channel
     * failure or out-of-order delivery.</p>
     *
     * @param command the validated user profile update command containing identity, optional profile
     *                fields, and positive monotonic {@code profileVersion}
     * @return {@link ProfileSyncOutcome#APPLIED} when the channel was updated,
     *         {@link ProfileSyncOutcome#IGNORED_NO_CHANNEL} when {@code streamerId} is null or no
     *         non-deleted channel exists, or {@link ProfileSyncOutcome#IGNORED_STALE_VERSION} when
     *         the version is already synced or older
     * @throws AppException if {@code command} is null, {@code userId} is null, or
     *                      {@code profileVersion} is less than {@code 1}
     */
    ProfileSyncOutcome applyUserProfileUpdate(UserProfileSyncCommand command);

    /**
     * Updates the supplied profile fields and categories of the active channel owned by the user.
     *
     * <p>User Service must resolve an active streamer for the user before any local changes are made.
     * The channel must be active and not deleted. Null request fields preserve their current values.
     * A supplied category list must be nonempty and its categories must exist and be active;
     * duplicate category IDs are collapsed. Supplied descriptions must not be blank and supplied
     * banner files must not be empty. Banner files must be JPEG, PNG or WebP images within the size and pixel limits;
     * uploads are stored in R2 and only their public URL is persisted. Channel updates are serialized
     * by a row lock and profile/category changes commit atomically. Cleanup of the previous managed
     * banner after commit, or the new upload after rollback, is best effort.</p>
     *
     * <p>Supplied display names and avatar files are first applied in User Service without a synchronous
     * callback, returning the canonical profile snapshot and monotonic {@code profileVersion} while
     * emitting a post-commit Kafka profile-updated event. No channel row lock is held during the profile
     * call. Inside the local transaction, the returned canonical profile fields and
     * {@code synced_profile_version} are updated only if the returned {@code profileVersion} is strictly
     * greater than the channel's stored {@code synced_profile_version}, preventing stale overwrites if
     * a newer Kafka event already committed. If the local channel commit fails after User Service
     * commits, Kafka reconciliation via {@link #applyUserProfileUpdate(UserProfileSyncCommand)} converges
     * the channel copy.</p>
     *
     * @param userId the user ID extracted from the authenticated principal
     * @param request the validated optional display name, avatar, description, banner and categories
     * @return the updated channel profile and distinct assigned category IDs
     * @throws AppException if the streamer, user or channel is missing or inactive, User Service is
     *                      unavailable, a requested category is missing or inactive, or banner validation,
     *                      storage configuration or upload fails
     */
    ChannelResponse updateChannel(UUID userId, UpdateChannelRequest request);

    /**
     * Resolves an active, non-deleted channel with an explicit owner for a trusted streamer lookup.
     *
     * @param streamerId the streamer identifier already resolved by User Service
     * @return channel, streamer and owner identifiers with the ACTIVE channel status
     * @throws AppException if the channel is absent, inactive or has no recorded owner
     */
    StreamingChannelContextResponse getStreamingContext(UUID streamerId);
}
