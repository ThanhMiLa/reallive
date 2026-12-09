package com.reallive.channelservice.channel.service.impl;

import com.reallive.channelservice.channel.dto.ProfileSyncOutcome;
import com.reallive.channelservice.channel.dto.UserProfileSyncCommand;
import com.reallive.channelservice.channel.dto.request.FollowingChannelListRequest;
import com.reallive.channelservice.channel.dto.request.UnfollowedChannelListRequest;
import com.reallive.channelservice.channel.dto.request.UpdateChannelRequest;
import com.reallive.channelservice.channel.dto.response.ChannelResponse;
import com.reallive.channelservice.channel.dto.response.StreamingChannelContextResponse;
import com.reallive.channelservice.channel.dto.response.ChannelListResponse;
import com.reallive.channelservice.channel.dto.response.OwnChannelResponse;
import com.reallive.channelservice.channel.entity.CategoryEntity;
import com.reallive.channelservice.channel.entity.ChannelCategoryEntity;
import com.reallive.channelservice.channel.entity.ChannelCategoryId;
import com.reallive.channelservice.channel.entity.ChannelEntity;
import com.reallive.channelservice.channel.entity.enums.CategoryStatus;
import com.reallive.channelservice.channel.entity.enums.ChannelStatus;
import com.reallive.channelservice.channel.mapper.ChannelMapper;
import com.reallive.channelservice.channel.client.user.UserProfileClient;
import com.reallive.channelservice.channel.client.user.UserProfileResponse;
import com.reallive.channelservice.channel.repository.CategoryRepository;
import com.reallive.channelservice.channel.repository.ChannelCategoryRepository;
import com.reallive.channelservice.channel.repository.ChannelRepository;
import com.reallive.channelservice.channel.repository.specification.ChannelSpecifications;
import com.reallive.channelservice.channel.service.ChannelService;
import com.reallive.channelservice.channel.util.BannerValidator.BannerImage;
import com.reallive.channelservice.channel.util.BannerValidator;
import com.reallive.channelservice.client.streamer.ActiveStreamerResolver;
import com.reallive.channelservice.client.user.UserCategoryPreferenceResolver;
import com.reallive.channelservice.common.dto.PageResponse;
import com.reallive.channelservice.common.exception.AppException;
import com.reallive.channelservice.common.exception.ErrorCode;
import com.reallive.channelservice.common.service.R2StorageService;

import lombok.AccessLevel;
import lombok.RequiredArgsConstructor;
import lombok.experimental.FieldDefaults;
import lombok.extern.slf4j.Slf4j;

import org.springframework.data.domain.Page;
import org.springframework.data.domain.PageRequest;
import org.springframework.data.jpa.domain.Specification;
import org.springframework.stereotype.Service;
import org.springframework.transaction.annotation.Propagation;
import org.springframework.transaction.annotation.Transactional;
import org.springframework.transaction.PlatformTransactionManager;
import org.springframework.transaction.support.TransactionTemplate;
import org.springframework.transaction.support.TransactionSynchronization;
import org.springframework.transaction.support.TransactionSynchronizationManager;
import org.springframework.web.multipart.MultipartFile;

import java.util.LinkedHashSet;
import java.util.List;
import java.util.Set;
import java.util.UUID;
import java.util.stream.Collectors;

@Slf4j
@Service
@RequiredArgsConstructor
@FieldDefaults(level = AccessLevel.PRIVATE, makeFinal = true)
public class ChannelServiceImpl implements ChannelService {

    ChannelRepository channelRepository;
    CategoryRepository categoryRepository;
    ChannelCategoryRepository channelCategoryRepository;
    ActiveStreamerResolver activeStreamerResolver;
    ChannelMapper channelMapper;
    UserCategoryPreferenceResolver userCategoryPreferenceResolver;
    R2StorageService r2StorageService;
    UserProfileClient userProfileClient;
    PlatformTransactionManager transactionManager;

    @Override
    @Transactional(readOnly = true)
    public StreamingChannelContextResponse getStreamingContext(UUID streamerId) {
        ChannelEntity channel = channelRepository.findByStreamerId(streamerId)
                .orElseThrow(() -> new AppException(ErrorCode.CHANNEL_NOT_FOUND));
        if (channel.getStatus() != ChannelStatus.ACTIVE || channel.getDeletedAt() != null) {
            throw new AppException(ErrorCode.CHANNEL_NOT_ACTIVE);
        }
        if (channel.getUserId() == null) {
            throw new AppException(ErrorCode.ACCESS_DENIED);
        }
        return new StreamingChannelContextResponse(channel.getId(), channel.getStreamerId(), channel.getUserId(), channel.getStatus());
    }

    @Override
    @Transactional(readOnly = true)
    public OwnChannelResponse getOwnChannel(UUID userId) {
        if (userId == null) {
            throw new AppException(ErrorCode.UNAUTHENTICATED);
        }
        ChannelEntity channel = channelRepository.findByUserId(userId)
                .orElseThrow(() -> new AppException(ErrorCode.CHANNEL_NOT_FOUND));
        List<CategoryEntity> categories = channelCategoryRepository.findCategoriesByChannelId(channel.getId()).stream()
                .map(ChannelCategoryEntity::getCategory)
                .toList();
        return channelMapper.toOwnChannelResponse(channel, categories);
    }

    @Override
    public PageResponse<ChannelListResponse> getFollowingChannels(UUID userId, FollowingChannelListRequest request) {
        if (userId == null) {
            throw new AppException(ErrorCode.UNAUTHENTICATED);
        }
        validateListOffset(request.getPage(), request.getSize());
        Page<ChannelEntity> channels = channelRepository.findFollowingChannels(
                eligibleChannels(userId, true), userId, request.getSortBy(), request.getSortDirection(),
                PageRequest.of(request.getPage(), request.getSize()));
        return toListPage(channels);
    }

    @Override
    public PageResponse<ChannelListResponse> getUnfollowedChannels(UUID userId, UnfollowedChannelListRequest request) {
        validateListOffset(request.getPage(), request.getSize());
        boolean hasFilters = request.getCategoryIds() != null ||
                (request.getKeyword() != null && !request.getKeyword().isBlank());
        Set<UUID> interests = userId == null || hasFilters
                ? Set.of() : userCategoryPreferenceResolver.getInterestCategoryIds(userId);
        Specification<ChannelEntity> specification = eligibleChannels(userId, false)
                .and(ChannelSpecifications.inActiveCategories(request.getCategoryIds()))
                .and(ChannelSpecifications.matchesKeyword(request.getKeyword()));
        return toListPage(channelRepository.findUnfollowedChannels(specification, interests,
                PageRequest.of(request.getPage(), request.getSize())));
    }

    @Override
    @Transactional(propagation = Propagation.NOT_SUPPORTED)
    public OwnChannelResponse createOwnChannel(UUID userId) {
        if (userId == null) {
            throw new AppException(ErrorCode.UNAUTHENTICATED);
        }
        ChannelEntity existing = channelRepository.findByUserId(userId).orElse(null);
        if (existing != null) {
            return toOwnChannelResponse(existing);
        }
        UUID streamerId = activeStreamerResolver.getActiveStreamerIdByUserId(userId);
        existing = channelRepository.findByStreamerId(streamerId).orElse(null);
        if (existing != null) {
            return toOwnChannelResponse(existing);
        }
        if (channelRepository.existsByStreamerIdIncludingDeleted(streamerId)) {
            throw new AppException(ErrorCode.CHANNEL_NOT_ACTIVE);
        }
        UserProfileResponse profile = userProfileClient.get(userId);
        String name = profile.displayName() == null || profile.displayName().isBlank()
                ? "Streamer" : profile.displayName();
        String avatarUrl = profile.avatarUrl() == null ? "" : profile.avatarUrl();
        return new TransactionTemplate(transactionManager).execute(status -> {
            channelRepository.insertIfAbsent(streamerId, userId, name, "channel-" + streamerId,
                    avatarUrl, ChannelStatus.ACTIVE.name(), profile.profileVersion());
            ChannelEntity channel = channelRepository.findByStreamerId(streamerId)
                    .orElseThrow(() -> new AppException(ErrorCode.CHANNEL_DATA_UNAVAILABLE));
            return toOwnChannelResponse(channel);
        });
    }

    private OwnChannelResponse toOwnChannelResponse(ChannelEntity channel) {
        List<CategoryEntity> categories = channelCategoryRepository.findCategoriesByChannelId(channel.getId()).stream()
                .map(ChannelCategoryEntity::getCategory)
                .toList();
        return channelMapper.toOwnChannelResponse(channel, categories);
    }

    @Override
    public ChannelResponse updateChannel(UUID userId, UpdateChannelRequest request) {
        UUID streamerId = activeStreamerResolver.getActiveStreamerIdByUserId(userId);
        UserProfileResponse profile = null;
        if (request.getDisplayName() != null || request.getAvatar() != null) {
            ChannelEntity existing = channelRepository.findByStreamerId(streamerId)
                    .orElseThrow(() -> new AppException(ErrorCode.CHANNEL_NOT_FOUND));
            if (existing.getStatus() != ChannelStatus.ACTIVE || existing.getDeletedAt() != null) {
                throw new AppException(ErrorCode.CHANNEL_NOT_ACTIVE);
            }
            if (request.getCategoryIds() != null) {
                findActiveCategories(new LinkedHashSet<>(request.getCategoryIds()));
            }
            if (request.getBannerUrl() != null) {
                BannerValidator.validate(request.getBannerUrl());
            }
            // Do not hold a channel row lock while User Service locks the profile.
            profile = userProfileClient.update(userId, request.getDisplayName(), request.getAvatar());
        }
        UserProfileResponse updatedProfile = profile;
        return new TransactionTemplate(transactionManager).execute(
                status -> updateChannelLocally(streamerId, request, updatedProfile));
    }

    private ChannelResponse updateChannelLocally(UUID streamerId, UpdateChannelRequest request, UserProfileResponse profile) {
        ChannelEntity channel = findEditableChannel(streamerId);
        Set<UUID> requestedCategoryIds = request.getCategoryIds() == null
                ? null : new LinkedHashSet<>(request.getCategoryIds());
        List<CategoryEntity> categories = requestedCategoryIds == null
                ? List.of() : findActiveCategories(requestedCategoryIds);

        if (request.getDescription() != null) {
            channel.setDescription(request.getDescription());
        }
        if (request.getBannerUrl() != null) {
            updateBanner(channel, request.getBannerUrl());
        }
        if (requestedCategoryIds != null) {
            updateCategories(channel, categories, requestedCategoryIds);
        }
        if (profile != null) {
            applyProfileSnapshot(channel, profile.displayName(), profile.avatarUrl(), profile.profileVersion());
        }
        channelRepository.save(channel);

        List<UUID> categoryIds = requestedCategoryIds == null
                ? channelCategoryRepository.findAllById_ChannelId(channel.getId()).stream()
                        .map(association -> association.getId().getCategoryId()).toList()
                : List.copyOf(requestedCategoryIds);
        return channelMapper.toResponse(channel, categoryIds);
    }

    @Override
    @Transactional
    public ProfileSyncOutcome applyUserProfileUpdate(UserProfileSyncCommand command) {
        if (command == null || command.userId() == null || command.profileVersion() < 1) {
            throw new AppException(ErrorCode.CHANNEL_REQUEST_INVALID);
        }
        if (command.streamerId() == null) {
            return ProfileSyncOutcome.IGNORED_NO_CHANNEL;
        }
        ChannelEntity channel = channelRepository.findByStreamerIdForUpdate(command.streamerId())
                .or(() -> channelRepository.findByUserIdForUpdate(command.userId()))
                .orElse(null);
        if (channel == null) {
            return ProfileSyncOutcome.IGNORED_NO_CHANNEL;
        }
        if (!applyProfileSnapshot(channel, command.displayName(), command.avatarUrl(), command.profileVersion())) {
            return ProfileSyncOutcome.IGNORED_STALE_VERSION;
        }
        channelRepository.save(channel);
        return ProfileSyncOutcome.APPLIED;
    }

    private boolean applyProfileSnapshot(
            ChannelEntity channel, String displayName, String avatarUrl, long profileVersion) {
        if (profileVersion <= channel.getSyncedProfileVersion()) {
            return false;
        }
        if (displayName != null && !displayName.isBlank()) {
            channel.setName(displayName.strip());
        }
        if (avatarUrl != null && !avatarUrl.isBlank()) {
            channel.setAvatarUrl(avatarUrl);
        }
        channel.setSyncedProfileVersion(profileVersion);
        return true;
    }

    private void validateListOffset(int page, int size) {
        if ((long) page * size > Integer.MAX_VALUE) {
            throw new AppException(ErrorCode.CHANNEL_REQUEST_INVALID);
        }
    }

    private Specification<ChannelEntity> eligibleChannels(UUID userId, boolean following) {
        if (userId == null) {
            return ChannelSpecifications.isActive();
        }
        return ChannelSpecifications.isActive()
                .and(ChannelSpecifications.notOwnedBy(userId))
                .and(ChannelSpecifications.matchesFollowing(userId, following));
    }

    private PageResponse<ChannelListResponse> toListPage(Page<ChannelEntity> channels) {
        return PageResponse.<ChannelListResponse>builder()
                .content(channels.getContent().stream().map(channelMapper::toListResponse).toList())
                .page(channels.getNumber())
                .size(channels.getSize())
                .totalElements(channels.getTotalElements())
                .totalPages(channels.getTotalPages())
                .build();
    }

    private void updateBanner(ChannelEntity channel, MultipartFile banner) {
        String oldBannerUrl = channel.getBannerUrl();
        BannerImage image = BannerValidator.validate(banner);
        String objectKey = "channels/" + channel.getId() + "/banners/" + UUID.randomUUID() + "." + image.extension();
        String newBannerUrl = r2StorageService.getPublicUrl(objectKey);
        if (newBannerUrl.length() > 500) {
            throw new AppException(ErrorCode.BANNER_STORAGE_UNAVAILABLE);
        }
        registerBannerCleanup(channel.getId(), objectKey, oldBannerUrl);
        r2StorageService.upload(objectKey, image.content(), image.contentType());
        channel.setBannerUrl(newBannerUrl);
    }

    /** Compensates R2 operations after the outcome of the local database transaction is known. */
    private void registerBannerCleanup(UUID channelId, String newObjectKey, String oldBannerUrl) {
        TransactionSynchronizationManager.registerSynchronization(new TransactionSynchronization() {
            @Override
            public void afterCompletion(int status) {
                try {
                    if (status == STATUS_COMMITTED) {
                        r2StorageService.deleteManagedBanner(oldBannerUrl, channelId);
                    } else if (status == STATUS_ROLLED_BACK && newObjectKey != null) {
                        r2StorageService.deleteQuietly(newObjectKey);
                    } else if (status == STATUS_UNKNOWN) {
                        log.warn("Transaction outcome is unknown for channel banner {}; cleanup may be required", channelId);
                    }
                } catch (RuntimeException exception) {
                    log.warn("Banner cleanup failed for channel {}; retry cleanup is required", channelId);
                }
            }
        });
    }

    private ChannelEntity findEditableChannel(UUID streamerId) {
        ChannelEntity channel = channelRepository.findByStreamerIdForUpdate(streamerId)
                .orElseThrow(() -> new AppException(ErrorCode.CHANNEL_NOT_FOUND));
        if (channel.getStatus() != ChannelStatus.ACTIVE) {
            throw new AppException(ErrorCode.CHANNEL_NOT_ACTIVE);
        }
        return channel;
    }

    private List<CategoryEntity> findActiveCategories(Set<UUID> categoryIds) {
        List<CategoryEntity> categories = categoryRepository.findAllById(categoryIds);
        if (categories.size() != categoryIds.size()) {
            throw new AppException(ErrorCode.CATEGORY_NOT_FOUND);
        }
        if (categories.stream().anyMatch(category -> category.getStatus() != CategoryStatus.ACTIVE)) {
            throw new AppException(ErrorCode.CATEGORY_NOT_ACTIVE);
        }
        return categories;
    }

    private void updateCategories(ChannelEntity channel, List<CategoryEntity> categories, Set<UUID> categoryIds) {
        List<ChannelCategoryEntity> existingCategories = channelCategoryRepository.findAllById_ChannelId(channel.getId());
        Set<UUID> existingCategoryIds = existingCategories.stream()
                .map(association -> association.getId().getCategoryId())
                .collect(Collectors.toSet());
        List<ChannelCategoryEntity> removedCategories = existingCategories.stream()
                .filter(association -> !categoryIds.contains(association.getId().getCategoryId()))
                .toList();
        List<ChannelCategoryEntity> addedCategories = categories.stream()
                .filter(category -> !existingCategoryIds.contains(category.getId()))
                .map(category -> ChannelCategoryEntity.builder()
                        .id(new ChannelCategoryId(channel.getId(), category.getId()))
                        .channel(channel)
                        .category(category)
                        .build())
                .toList();

        channelCategoryRepository.deleteAll(removedCategories);
        channelCategoryRepository.saveAll(addedCategories);
    }
}

