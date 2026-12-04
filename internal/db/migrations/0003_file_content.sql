-- File content. A non-empty file points at one content row; empty files and
-- directories point at none. Content is never changed once written: writing
-- a file creates new content and retires the old one.
CREATE TABLE contents (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    -- How the slices hold the bytes; see tree.Format. 1 = the file's bytes
    -- as they are (unencrypted).
    format     smallint    NOT NULL,
    -- Size and SHA-1 of the file's bytes.
    size       bigint      NOT NULL CHECK (size > 0),
    sha1       bytea       NOT NULL CHECK (length(sha1) = 20),
    created_at timestamptz NOT NULL DEFAULT now(),
    -- NULL while a file in the tree holds this content. Set when that file
    -- was deleted or overwritten: the content's slices then stay in their
    -- storage channel for the retention period (ticket 08).
    deleted_at timestamptz
);

-- Slices: consecutive pieces of a content, each stored as one document
-- message. Each content records its own slicing, so changing the configured
-- slice size only affects new files.
CREATE TABLE slices (
    content_id  bigint  NOT NULL REFERENCES contents (id),
    -- 0, 1, 2, ... in file order.
    seq         integer NOT NULL CHECK (seq >= 0),
    -- The bytes of the file the slice holds: [file_offset, file_offset + size).
    file_offset bigint  NOT NULL CHECK (file_offset >= 0),
    size        bigint  NOT NULL CHECK (size > 0),
    PRIMARY KEY (content_id, seq)
);

-- Where each slice is stored: a message in a storage channel. The model
-- allows several locations (replicas) per slice; v1 writes exactly one, and
-- puts every slice of a content in the same channel (ADR-0005).
CREATE TABLE slice_locations (
    content_id bigint  NOT NULL,
    seq        integer NOT NULL,
    channel_id bigint  NOT NULL REFERENCES storage_channels (id),
    message_id integer NOT NULL,
    PRIMARY KEY (content_id, seq, channel_id),
    FOREIGN KEY (content_id, seq) REFERENCES slices (content_id, seq),
    -- Also serves counting a channel's messages and bytes for placement.
    UNIQUE (channel_id, message_id)
);

ALTER TABLE nodes
    ADD COLUMN content_id bigint UNIQUE REFERENCES contents (id),
    -- Directories have no content; files have content exactly when they are
    -- not empty.
    ADD CONSTRAINT nodes_content CHECK (
        CASE WHEN is_dir THEN content_id IS NULL ELSE (content_id IS NULL) = (size = 0) END);
