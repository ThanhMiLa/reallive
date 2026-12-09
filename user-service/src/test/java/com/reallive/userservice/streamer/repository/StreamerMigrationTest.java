package com.reallive.userservice.streamer.repository;

import com.zaxxer.hikari.HikariConfig;
import com.zaxxer.hikari.HikariDataSource;
import org.flywaydb.core.Flyway;
import org.flywaydb.core.api.configuration.FluentConfiguration;
import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.CsvSource;
import org.springframework.dao.DataIntegrityViolationException;
import org.springframework.jdbc.core.JdbcTemplate;

import java.time.LocalDateTime;
import java.util.List;
import java.util.UUID;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertThrows;

class StreamerMigrationTest {

    private static final List<String> STREAM_PERMISSIONS = List.of(
            "STREAM_CREATE", "STREAM_END", "STREAM_PUBLISH", "STREAM_UPDATE", "STREAM_VIEW_OWN");

    private static final String MODERATION_PERMISSIONS = "name IN ("
            + "'CHANNEL_CHAT_BAN', 'CHANNEL_CHAT_UNBAN', 'CHANNEL_LIVE_VIEW_BAN', 'CHANNEL_LIVE_VIEW_UNBAN', "
            + "'CHANNEL_FULL_BAN', 'CHANNEL_FULL_UNBAN', 'CHANNEL_BAN_VIEW', 'CHANNEL_CHAT_BAN_VIEW')";

    private final String schema = "streamer_migration_" + UUID.randomUUID().toString().replace("-", "");
    private final HikariDataSource dataSource = createDataSource();
    private final JdbcTemplate jdbc = new JdbcTemplate(dataSource);

    @AfterEach
    void dropTestSchema() {
        try {
            jdbc.execute("DROP SCHEMA IF EXISTS \"" + schema + "\" CASCADE");
        } finally {
            dataSource.close();
        }
    }

    @Test
    void migratesFreshDatabaseAndGrantsChannelAndStreamPermissionsToStreamerRole() {
        Flyway flyway = migrations().load();
        assertEquals(16, flyway.migrate().migrationsExecuted);
        flyway.validate();

        assertEquals(1, count("roles", "WHERE name = 'STREAMER'"));
        assertEquals(0, count("user_roles", ""));
        assertEquals(1, count("permissions", "WHERE name = 'CHANNEL_VIEW_OWN'"));
        assertEquals(STREAM_PERMISSIONS, streamerPermissions());
        assertEquals(7, count("role_permissions", ""));
        assertEquals(0, count("permissions", "WHERE " + MODERATION_PERMISSIONS));
        assertEquals(0, count("auth_state_sync_tasks", ""));
        assertEquals(0, count("streamers", ""));
        assertEquals(0, flyway.migrate().migrationsExecuted);
    }

    @Test
    void upgradesV3AndPreservesExistingRolePermissionsAndUsers() {
        migrations().target("3").load().migrate();
        UUID roleId = UUID.randomUUID();
        UUID permissionId = UUID.randomUUID();
        UUID userId = UUID.randomUUID();
        jdbc.update("INSERT INTO " + table("roles") + " (id, name) VALUES (?, 'STREAMER')", roleId);
        jdbc.update("INSERT INTO " + table("permissions") + " (id, name) VALUES (?, 'EXISTING_PERMISSION')", permissionId);
        jdbc.update("INSERT INTO " + table("role_permissions") + " (role_id, permission_id) VALUES (?, ?)",
                roleId, permissionId);
        jdbc.update("INSERT INTO " + table("users") + " (id, username, email, password_hash) VALUES (?, ?, ?, ?)",
                userId, "existing-user", "existing@example.com", "test-hash");
        jdbc.update("INSERT INTO " + table("user_roles") + " (user_id, role_id) VALUES (?, ?)", userId, roleId);

        Flyway flyway = migrations().load();
        assertEquals(13, flyway.migrate().migrationsExecuted);
        flyway.validate();

        assertEquals(1, count("roles", "WHERE name = 'STREAMER'"));
        assertEquals(roleId, jdbc.queryForObject("SELECT id FROM " + table("roles") + " WHERE name = 'STREAMER'", UUID.class));
        assertEquals(8, count("role_permissions", ""));
        assertEquals(1, count("role_permissions", "WHERE permission_id = '" + permissionId + "'"));
        assertEquals(1, count("role_permissions", "WHERE permission_id = (SELECT id FROM "
                + table("permissions") + " WHERE name = 'CHANNEL_VIEW_OWN')"));
        assertEquals(1, count("user_roles", ""));
        assertEquals(1, count("users", ""));
        jdbc.update("INSERT INTO " + table("streamers") + " (user_id, status) VALUES (?, 'ACTIVE')", userId);
        assertNotNull(jdbc.queryForObject("SELECT id FROM " + table("streamers"), UUID.class));
    }

    @Test
    void upgradesHistoricalProfilesV4WithoutReusingItsVersionOrLosingData() {
        migrations().target("4").load().migrate();
        assertEquals(-843705742, jdbc.queryForObject("SELECT \"checksum\" FROM "
                + table("\"flyway_schema_history\"") + " WHERE \"version\" = '4'", Integer.class));
        assertEquals("V4__create_profiles_table.sql", jdbc.queryForObject("SELECT \"script\" FROM "
                + table("\"flyway_schema_history\"") + " WHERE \"version\" = '4'", String.class));
        UUID userId = UUID.randomUUID();
        UUID profileId = UUID.randomUUID();
        jdbc.update("INSERT INTO " + table("users") + " (id, username, email, password_hash) VALUES (?, ?, ?, ?)",
                userId, "legacy-profile-user", "legacy@example.com", "test-hash");
        jdbc.update("INSERT INTO " + table("profiles") + " (id, user_id, display_name) VALUES (?, ?, NULL)",
                profileId, userId);

        Flyway flyway = migrations().load();
        assertEquals(12, flyway.migrate().migrationsExecuted);
        flyway.validate();

        assertEquals(1, count("users", ""));
        assertEquals(1, count("profiles", ""));
        assertNull(jdbc.queryForObject("SELECT display_name FROM " + table("profiles") + " WHERE id = ?",
                String.class, profileId));
        assertEquals(0, count("streamers", ""));
        assertEquals(1, count("roles", "WHERE name = 'STREAMER'"));
        assertEquals(-843705742, jdbc.queryForObject("SELECT \"checksum\" FROM "
                + table("\"flyway_schema_history\"") + " WHERE \"version\" = '4'", Integer.class));
        assertEquals("V6__create_streamers_table.sql", jdbc.queryForObject("SELECT \"script\" FROM "
                + table("\"flyway_schema_history\"") + " WHERE \"version\" = '6'", String.class));
    }

    @Test
    void upgradesV9WithoutDuplicateGrantsAndQueuesOnlyExistingStreamersForAuthStateSync() {
        migrations().target("9").load().migrate();
        UUID streamerRoleId = jdbc.queryForObject("SELECT id FROM " + table("roles")
                + " WHERE name = 'STREAMER'", UUID.class);
        UUID viewerRoleId = UUID.randomUUID();
        UUID adminRoleId = UUID.randomUUID();
        UUID existingPermissionId = UUID.randomUUID();
        UUID streamerWithPendingTask = UUID.randomUUID();
        UUID streamerWithoutPendingTask = UUID.randomUUID();
        UUID viewer = UUID.randomUUID();
        jdbc.update("INSERT INTO " + table("roles") + " (id, name) VALUES (?, 'USER'), (?, 'ADMIN')",
                viewerRoleId, adminRoleId);
        jdbc.update("INSERT INTO " + table("permissions") + " (id, name) VALUES (?, 'STREAM_CREATE')",
                existingPermissionId);
        jdbc.update("INSERT INTO " + table("role_permissions") + " (role_id, permission_id) VALUES (?, ?)",
                streamerRoleId, existingPermissionId);
        jdbc.update("INSERT INTO " + table("users")
                        + " (id, username, email, password_hash, auth_revision) VALUES"
                        + " (?, 'streamer-one', 'one@example.com', 'hash', 7),"
                        + " (?, 'streamer-two', 'two@example.com', 'hash', 0),"
                        + " (?, 'viewer', 'viewer@example.com', 'hash', 5)",
                streamerWithPendingTask, streamerWithoutPendingTask, viewer);
        jdbc.update("INSERT INTO " + table("user_roles") + " (user_id, role_id) VALUES (?, ?), (?, ?), (?, ?), (?, ?)",
                streamerWithPendingTask, streamerRoleId, streamerWithPendingTask, viewerRoleId,
                streamerWithoutPendingTask, streamerRoleId, viewer, viewerRoleId);
        LocalDateTime nextRetry = LocalDateTime.now().plusDays(1).withNano(0);
        jdbc.update("INSERT INTO " + table("auth_state_sync_tasks")
                        + " (user_id, revision, attempts, next_attempt_at) VALUES (?, 7, 4, ?), (?, 5, 3, ?)",
                streamerWithPendingTask, nextRetry, viewer, nextRetry);

        Flyway flyway = migrations().target("10").load();
        assertEquals(1, flyway.migrate().migrationsExecuted);
        flyway.validate();

        assertEquals(STREAM_PERMISSIONS, streamerPermissions());
        assertEquals(existingPermissionId, jdbc.queryForObject("SELECT id FROM " + table("permissions")
                + " WHERE name = 'STREAM_CREATE'", UUID.class));
        assertEquals(6, count("permissions", ""));
        assertEquals(6, count("role_permissions", ""));
        assertEquals(0, count("role_permissions", "WHERE role_id IN ('" + viewerRoleId + "', '" + adminRoleId + "')"));
        assertEquals(4, count("user_roles", ""));
        assertEquals(8L, jdbc.queryForObject("SELECT auth_revision FROM " + table("users") + " WHERE id = ?",
                Long.class, streamerWithPendingTask));
        assertEquals(1L, jdbc.queryForObject("SELECT auth_revision FROM " + table("users") + " WHERE id = ?",
                Long.class, streamerWithoutPendingTask));
        assertEquals(5L, jdbc.queryForObject("SELECT auth_revision FROM " + table("users") + " WHERE id = ?",
                Long.class, viewer));
        assertEquals(3, count("auth_state_sync_tasks", ""));
        assertEquals(8L, jdbc.queryForObject("SELECT revision FROM " + table("auth_state_sync_tasks")
                + " WHERE user_id = ?", Long.class, streamerWithPendingTask));
        assertEquals(1L, jdbc.queryForObject("SELECT revision FROM " + table("auth_state_sync_tasks")
                + " WHERE user_id = ?", Long.class, streamerWithoutPendingTask));
        assertEquals(2, count("auth_state_sync_tasks", "WHERE attempts = 0 AND next_attempt_at <= CURRENT_TIMESTAMP"));
        assertEquals(3, jdbc.queryForObject("SELECT attempts FROM " + table("auth_state_sync_tasks")
                + " WHERE user_id = ?", Integer.class, viewer));
        assertEquals(nextRetry, jdbc.queryForObject("SELECT next_attempt_at FROM " + table("auth_state_sync_tasks")
                + " WHERE user_id = ?", LocalDateTime.class, viewer));
        assertEquals(0, flyway.migrate().migrationsExecuted);
        assertEquals(8L, jdbc.queryForObject("SELECT auth_revision FROM " + table("users") + " WHERE id = ?",
                Long.class, streamerWithPendingTask));
    }

    @Test
    void moderationMigrationPreservesCustomViewGrantsAndQueuesEachUserOnce() {
        migrations().target("11").load().migrate();
        UUID roleId = UUID.randomUUID();
        UUID userId = UUID.randomUUID();
        UUID streamerRole = jdbc.queryForObject("SELECT id FROM " + table("roles") + " WHERE name = 'STREAMER'", UUID.class);
        UUID oldPermission = jdbc.queryForObject("SELECT id FROM " + table("permissions")
                + " WHERE name = 'CHANNEL_CHAT_BAN_VIEW'", UUID.class);
        jdbc.update("INSERT INTO " + table("roles") + " (id, name) VALUES (?, 'CUSTOM_MODERATOR')", roleId);
        jdbc.update("INSERT INTO " + table("role_permissions") + " (role_id, permission_id) VALUES (?, ?)", roleId, oldPermission);
        jdbc.update("INSERT INTO " + table("users") + " (id, username, email, password_hash) VALUES (?, ?, ?, ?)",
                userId, "moderator-user", "moderator@example.com", "test-hash");
        jdbc.update("INSERT INTO " + table("user_roles") + " (user_id, role_id) VALUES (?, ?), (?, ?)",
                userId, roleId, userId, streamerRole);
        assertEquals(1, migrations().target("12").load().migrate().migrationsExecuted);
        assertEquals(1, count("role_permissions", "WHERE role_id = '" + roleId
                + "' AND permission_id = (SELECT id FROM " + table("permissions") + " WHERE name = 'CHANNEL_BAN_VIEW')"));
        assertEquals(1, count("auth_state_sync_tasks", "WHERE user_id = '" + userId + "'"));
        assertEquals(1L, jdbc.queryForObject("SELECT auth_revision FROM " + table("users") + " WHERE id = ?", Long.class, userId));
    }

    @Test
    void removesLegacyModerationGrantsAndQueuesOnlyAffectedAccounts() {
        migrations().target("12").load().migrate();
        UUID streamerRole = jdbc.queryForObject("SELECT id FROM " + table("roles")
                + " WHERE name = 'STREAMER'", UUID.class);
        UUID customRole = UUID.randomUUID();
        UUID viewerRole = UUID.randomUUID();
        UUID multipleGrants = UUID.randomUUID();
        UUID legacyOnly = UUID.randomUUID();
        UUID viewer = UUID.randomUUID();
        jdbc.update("INSERT INTO " + table("roles") + " (id, name) VALUES (?, 'CUSTOM_MODERATOR'), (?, 'USER')",
                customRole, viewerRole);
        jdbc.update("INSERT INTO " + table("role_permissions") + " (role_id, permission_id)"
                + " SELECT ?, id FROM " + table("permissions") + " WHERE name = 'CHANNEL_CHAT_BAN_VIEW'", customRole);
        jdbc.update("INSERT INTO " + table("users") + " (id, username, email, password_hash, auth_revision) VALUES "
                        + "(?, 'mixed', 'mixed@example.com', 'hash', 7),"
                        + "(?, 'legacy', 'legacy@example.com', 'hash', 0),"
                        + "(?, 'viewer', 'viewer@example.com', 'hash', 5)", multipleGrants, legacyOnly, viewer);
        jdbc.update("INSERT INTO " + table("user_roles") + " (user_id, role_id) VALUES (?, ?), (?, ?), (?, ?), (?, ?)",
                multipleGrants, streamerRole, multipleGrants, customRole, legacyOnly, customRole, viewer, viewerRole);
        LocalDateTime nextRetry = LocalDateTime.now().plusDays(1).withNano(0);
        jdbc.update("INSERT INTO " + table("auth_state_sync_tasks")
                        + " (user_id, revision, attempts, next_attempt_at) VALUES (?, 7, 4, ?), (?, 5, 3, ?)",
                multipleGrants, nextRetry, viewer, nextRetry);

        Flyway flyway = migrations().target("13").load();
        assertEquals(1, flyway.migrate().migrationsExecuted);
        assertEquals(0, count("permissions", "WHERE " + MODERATION_PERMISSIONS));
        assertEquals(6, count("role_permissions", ""));
        assertEquals(1, count("permissions", "WHERE name = 'CHANNEL_VIEW_OWN'"));
        assertEquals(STREAM_PERMISSIONS, streamerPermissions());
        assertEquals(4, count("user_roles", ""));

        assertEquals(8L, jdbc.queryForObject("SELECT auth_revision FROM " + table("users")
                + " WHERE id = ?", Long.class, multipleGrants));
        assertEquals(1L, jdbc.queryForObject("SELECT auth_revision FROM " + table("users")
                + " WHERE id = ?", Long.class, legacyOnly));
        assertEquals(5L, jdbc.queryForObject("SELECT auth_revision FROM " + table("users")
                + " WHERE id = ?", Long.class, viewer));
        assertEquals(3, count("auth_state_sync_tasks", ""));
        assertEquals(1, count("auth_state_sync_tasks", "WHERE user_id = '" + multipleGrants
                + "' AND revision = 8 AND attempts = 0 AND next_attempt_at <= CURRENT_TIMESTAMP"));
        assertEquals(1, count("auth_state_sync_tasks", "WHERE user_id = '" + legacyOnly
                + "' AND revision = 1 AND attempts = 0 AND next_attempt_at <= CURRENT_TIMESTAMP"));
        assertEquals(1, count("auth_state_sync_tasks", "WHERE user_id = '" + viewer + "' AND revision = 5 AND attempts = 3"));
        assertEquals(nextRetry, jdbc.queryForObject("SELECT next_attempt_at FROM " + table("auth_state_sync_tasks")
                + " WHERE user_id = ?", LocalDateTime.class, viewer));
        assertEquals(0, flyway.migrate().migrationsExecuted);
    }

    @Test
    void grantsModeratorManagementOnlyToStreamersAndQueuesExistingStreamers() {
        migrations().target("13").load().migrate();
        UUID streamerRole = jdbc.queryForObject("SELECT id FROM " + table("roles")
                + " WHERE name = 'STREAMER'", UUID.class);
        UUID userRole = UUID.randomUUID();
        UUID streamer = UUID.randomUUID();
        UUID viewer = UUID.randomUUID();
        jdbc.update("INSERT INTO " + table("roles") + " (id, name) VALUES (?, 'USER')", userRole);
        jdbc.update("INSERT INTO " + table("users") + " (id, username, email, password_hash) VALUES "
                + "(?, 'caster', 'caster@example.com', 'hash'), (?, 'viewer', 'viewer@example.com', 'hash')",
                streamer, viewer);
        jdbc.update("INSERT INTO " + table("user_roles") + " (user_id, role_id) VALUES (?, ?), (?, ?), (?, ?)",
                streamer, streamerRole, streamer, userRole, viewer, userRole);
        jdbc.update("INSERT INTO " + table("auth_state_sync_tasks") + " (user_id, revision, attempts) VALUES (?, 0, 2)",
                streamer);

        assertEquals(1, migrations().target("14").load().migrate().migrationsExecuted);
        assertEquals(List.of("STREAMER"), jdbc.queryForList("SELECT role.name FROM " + table("roles") + " role"
                + " JOIN " + table("role_permissions") + " grant_entry ON grant_entry.role_id = role.id"
                + " JOIN " + table("permissions") + " permission ON permission.id = grant_entry.permission_id"
                + " WHERE permission.name = 'CHANNEL_MODERATOR_MANAGE'", String.class));
        assertEquals(1L, jdbc.queryForObject("SELECT auth_revision FROM " + table("users") + " WHERE id = ?",
                Long.class, streamer));
        assertEquals(0L, jdbc.queryForObject("SELECT auth_revision FROM " + table("users") + " WHERE id = ?",
                Long.class, viewer));
        assertEquals(1, count("auth_state_sync_tasks", ""));
        assertEquals(1, count("auth_state_sync_tasks", "WHERE user_id = '" + streamer + "' AND revision = 1 AND attempts = 0"));
    }

    @ParameterizedTest
    @CsvSource({"PENDING,SUSPENDED", "ACTIVE,ACTIVE", "SUSPENDED,SUSPENDED", "BANNED,BANNED"})
    void removesPendingStatusWithoutGrantingAccessOrChangingModerationData(String oldStatus, String expectedStatus) {
        migrations().target("14").load().migrate();
        UUID userId = UUID.randomUUID();
        UUID streamerId = UUID.randomUUID();
        LocalDateTime verifiedAt = LocalDateTime.of(2026, 1, 1, 12, 0);
        LocalDateTime suspendedAt = verifiedAt.plusDays(1);
        LocalDateTime suspendedUntil = verifiedAt.plusDays(2);
        jdbc.update("INSERT INTO " + table("users") + " (id, username, email, password_hash) VALUES (?, ?, ?, ?)",
                userId, "legacy-streamer", "legacy-streamer@example.com", "test-hash");
        jdbc.update("INSERT INTO " + table("streamers")
                        + " (id, user_id, status, verified_at, suspended_at, suspended_until, suspension_reason)"
                        + " VALUES (?, ?, ?, ?, ?, ?, ?)",
                streamerId, userId, oldStatus, verifiedAt, suspendedAt, suspendedUntil, "Existing moderation history");

        Flyway flyway = migrations().target("15").load();
        assertEquals(1, flyway.migrate().migrationsExecuted);
        flyway.validate();

        assertEquals(expectedStatus, jdbc.queryForObject("SELECT status FROM " + table("streamers")
                + " WHERE id = ? AND user_id = ?", String.class, streamerId, userId));
        assertEquals(verifiedAt, jdbc.queryForObject("SELECT verified_at FROM " + table("streamers")
                + " WHERE id = ?", LocalDateTime.class, streamerId));
        assertEquals(suspendedAt, jdbc.queryForObject("SELECT suspended_at FROM " + table("streamers")
                + " WHERE id = ?", LocalDateTime.class, streamerId));
        assertEquals(suspendedUntil, jdbc.queryForObject("SELECT suspended_until FROM " + table("streamers")
                + " WHERE id = ?", LocalDateTime.class, streamerId));
        assertEquals("Existing moderation history", jdbc.queryForObject("SELECT suspension_reason FROM "
                + table("streamers") + " WHERE id = ?", String.class, streamerId));
        assertThrows(DataIntegrityViolationException.class, () -> jdbc.update("UPDATE " + table("streamers")
                + " SET status = 'PENDING' WHERE id = ?", streamerId));
        assertEquals(0, count("streamers", "WHERE status = 'PENDING'"));
        assertEquals(0, flyway.migrate().migrationsExecuted);
    }

    @Test
    void addsProfileVersionDefaultZeroAndRejectsNegativeVersions() {
        migrations().target("15").load().migrate();
        UUID userId = UUID.randomUUID();
        UUID profileId = UUID.randomUUID();
        jdbc.update("INSERT INTO " + table("users") + " (id, username, email, password_hash) VALUES (?, ?, ?, ?)",
                userId, "profile-v16-user", "profile-v16@example.com", "test-hash");
        jdbc.update("INSERT INTO " + table("profiles")
                        + " (id, user_id, display_name, avatar_url) VALUES (?, ?, ?, ?)",
                profileId, userId, "Legacy Display", "https://images.example.com/legacy.png");

        Flyway flyway = migrations().load();
        assertEquals(1, flyway.migrate().migrationsExecuted);
        flyway.validate();

        assertEquals(0L, jdbc.queryForObject("SELECT profile_version FROM " + table("profiles") + " WHERE id = ?",
                Long.class, profileId));
        assertEquals("Legacy Display", jdbc.queryForObject("SELECT display_name FROM " + table("profiles")
                + " WHERE id = ?", String.class, profileId));
        assertEquals("https://images.example.com/legacy.png", jdbc.queryForObject("SELECT avatar_url FROM "
                + table("profiles") + " WHERE id = ?", String.class, profileId));
        assertThrows(DataIntegrityViolationException.class, () -> jdbc.update("UPDATE " + table("profiles")
                + " SET profile_version = -1 WHERE id = ?", profileId));
        assertEquals(0L, jdbc.queryForObject("SELECT profile_version FROM " + table("profiles") + " WHERE id = ?",
                Long.class, profileId));
        assertEquals(0, flyway.migrate().migrationsExecuted);
    }

    private List<String> streamerPermissions() {
        return jdbc.queryForList("SELECT permission.name FROM " + table("permissions") + " permission"
                + " JOIN " + table("role_permissions") + " role_permission ON role_permission.permission_id = permission.id"
                + " JOIN " + table("roles") + " role ON role.id = role_permission.role_id"
                + " WHERE role.name = 'STREAMER' AND permission.name LIKE 'STREAM_%' ORDER BY permission.name", String.class);
    }

    private FluentConfiguration migrations() {
        return Flyway.configure().dataSource(dataSource).locations("classpath:db/migration")
                .schemas(schema).defaultSchema(schema);
    }

    private HikariDataSource createDataSource() {
        HikariConfig config = new HikariConfig();
        config.setJdbcUrl(System.getProperty("streamer.test.database-url",
                "jdbc:h2:mem:streamer_migration;MODE=PostgreSQL;DB_CLOSE_DELAY=-1"));
        config.setUsername(System.getProperty("streamer.test.database-username", "sa"));
        config.setPassword(System.getProperty("streamer.test.database-password", ""));
        config.setMaximumPoolSize(2);
        return new HikariDataSource(config);
    }

    private int count(String tableName, String condition) {
        return jdbc.queryForObject("SELECT COUNT(*) FROM " + table(tableName) + " " + condition, Integer.class);
    }

    private String table(String tableName) {
        return "\"" + schema + "\"." + tableName;
    }
}
