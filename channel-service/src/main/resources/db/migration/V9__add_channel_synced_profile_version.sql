ALTER TABLE channels
    ADD COLUMN synced_profile_version BIGINT NOT NULL DEFAULT 0;

ALTER TABLE channels
    ADD CONSTRAINT ck_channels_synced_profile_version CHECK (synced_profile_version >= 0);

CREATE INDEX idx_channels_user_id ON channels (user_id);
