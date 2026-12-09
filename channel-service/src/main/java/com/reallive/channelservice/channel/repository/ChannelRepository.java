package com.reallive.channelservice.channel.repository;

import com.reallive.channelservice.channel.entity.ChannelEntity;
import jakarta.persistence.LockModeType;
import org.springframework.data.jpa.repository.JpaRepository;
import org.springframework.data.jpa.repository.JpaSpecificationExecutor;
import org.springframework.data.jpa.repository.Lock;
import org.springframework.data.jpa.repository.Modifying;
import org.springframework.data.jpa.repository.Query;
import org.springframework.data.repository.query.Param;

import java.util.Optional;
import java.util.UUID;

public interface ChannelRepository extends JpaRepository<ChannelEntity, UUID>, JpaSpecificationExecutor<ChannelEntity>,
        ChannelListRepository {

    Optional<ChannelEntity> findByStreamerId(UUID streamerId);

    Optional<ChannelEntity> findByUserId(UUID userId);

    @Lock(LockModeType.PESSIMISTIC_WRITE)
    @Query("""
            SELECT channel
            FROM ChannelEntity channel
            WHERE channel.id = :channelId
            """)
    Optional<ChannelEntity> findByIdForUpdate(@Param("channelId") UUID channelId);

    @Lock(LockModeType.PESSIMISTIC_WRITE)
    @Query("""
            SELECT channel
            FROM ChannelEntity channel
            WHERE channel.streamerId = :streamerId
            """)
    Optional<ChannelEntity> findByStreamerIdForUpdate(@Param("streamerId") UUID streamerId);

    @Lock(LockModeType.PESSIMISTIC_WRITE)
    @Query("""
            SELECT channel
            FROM ChannelEntity channel
            WHERE channel.userId = :userId
            """)
    Optional<ChannelEntity> findByUserIdForUpdate(@Param("userId") UUID userId);

    Optional<ChannelEntity> findBySlug(String slug);

    boolean existsByStreamerId(UUID streamerId);

    /**
     * Checks the unique streamer ownership across visible and soft-deleted channel records.
     */
    @Query(value = """
            SELECT EXISTS (
                SELECT 1
                FROM {h-schema}channels
                WHERE streamer_id = :streamerId
            )
            """, nativeQuery = true)
    boolean existsByStreamerIdIncludingDeleted(@Param("streamerId") UUID streamerId);

    @Modifying
    @Query(value = """
            INSERT INTO {h-schema}channels (streamer_id, user_id, name, slug, avatar_url, status, synced_profile_version)
            VALUES (:streamerId, :userId, :name, :slug, :avatarUrl, :status, :syncedProfileVersion)
            ON CONFLICT DO NOTHING
            """, nativeQuery = true)
    int insertIfAbsent(@Param("streamerId") UUID streamerId, @Param("userId") UUID userId,
                       @Param("name") String name, @Param("slug") String slug,
                       @Param("avatarUrl") String avatarUrl, @Param("status") String status,
                       @Param("syncedProfileVersion") long syncedProfileVersion);

    boolean existsBySlug(String slug);

    @Modifying(flushAutomatically = true, clearAutomatically = true)
    @Query(value = """
            UPDATE {h-schema}channels
            SET follower_count = follower_count + 1
            WHERE id = :channelId
              AND deleted_at IS NULL
            """, nativeQuery = true)
    int incrementFollowerCount(@Param("channelId") UUID channelId);

    @Modifying(flushAutomatically = true, clearAutomatically = true)
    @Query(value = """
            UPDATE {h-schema}channels
            SET follower_count = follower_count - 1
            WHERE id = :channelId
              AND deleted_at IS NULL
              AND follower_count > 0
            """, nativeQuery = true)
    int decrementFollowerCount(@Param("channelId") UUID channelId);
}
