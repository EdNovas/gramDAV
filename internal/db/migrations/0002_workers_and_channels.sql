-- Workers: the Telegram user accounts gramDAV uploads and downloads with.
CREATE TABLE workers (
    id                bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name              text        NOT NULL UNIQUE,
    telegram_user_id  bigint      NOT NULL UNIQUE,
    -- The Telegram session, sealed with the master key (masterkey.Key.Seal,
    -- additional data "worker session <name>"). It gives full access to the
    -- account. NULL once deleted.
    session           bytea,
    -- What Telegram said at the last refresh: home DC, Premium, and the
    -- largest file the account may upload, in bytes.
    dc                integer     NOT NULL,
    premium           boolean     NOT NULL,
    upload_limit      bigint      NOT NULL CHECK (upload_limit > 0),
    limits_checked_at timestamptz NOT NULL,
    -- NULL while the Worker is active. Set when gramDAV stops using it
    -- because its authorization was lost (revoked, banned, ...).
    disabled_reason   text,
    disabled_at       timestamptz,
    created_at        timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT workers_disabled CHECK ((disabled_reason IS NULL) = (disabled_at IS NULL))
);

-- Storage channels: private broadcast channels that hold slices.
CREATE TABLE storage_channels (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    -- The channel's Telegram ID, the same for every account.
    telegram_id bigint      NOT NULL UNIQUE,
    title       text        NOT NULL,
    -- The Worker that created the channel. While it is disabled, the
    -- channel takes no new files.
    creator_id  bigint      NOT NULL REFERENCES workers (id),
    created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX storage_channels_creator ON storage_channels (creator_id);

-- Which Workers are members of which storage channels, with each Worker's
-- own access hash for the channel (access hashes are per account).
CREATE TABLE channel_members (
    channel_id  bigint NOT NULL REFERENCES storage_channels (id),
    worker_id   bigint NOT NULL REFERENCES workers (id),
    access_hash bigint NOT NULL,
    PRIMARY KEY (channel_id, worker_id)
);
