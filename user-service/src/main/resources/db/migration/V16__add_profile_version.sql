ALTER TABLE profiles
    ADD COLUMN profile_version BIGINT NOT NULL DEFAULT 0;

ALTER TABLE profiles
    ADD CONSTRAINT ck_profiles_profile_version CHECK (profile_version >= 0);
