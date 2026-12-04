-- Uploads (ticket 05): chunked uploads and plain PUTs. Every upload in
-- progress is recorded, with every slice message it has posted, so that
-- nothing it posted is left in a storage channel without the database
-- knowing (ADR-0003): an upload that does not become a file (cancelled,
-- failed, or cut short by a restart) has its messages deleted, and an upload
-- that does has its rows changed in the transaction that commits the file.
-- Uploads are never resumed after a restart: serve marks every active one
-- aborted when it starts.
CREATE TABLE uploads (
    id           bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    -- The access credential whose /dav/uploads/<credential>/<name>/ it is,
    -- and the upload directory's name; both NULL for a plain PUT.
    credential   text,
    name         text,
    CHECK ((credential IS NULL) = (name IS NULL)),
    -- active: in progress in the running serve. aborted: its messages are
    -- to be deleted, then the rows. committed: it became a file; the row
    -- stays for a while so that a repeated MOVE of it succeeds (a plain
    -- PUT's row is deleted when it commits).
    state        text        NOT NULL CHECK (state IN ('active', 'aborted', 'committed')),
    created_at   timestamptz NOT NULL DEFAULT now(),
    -- Where a committed upload went, and when.
    destination  text[],
    committed_at timestamptz,
    CHECK ((state = 'committed') = (destination IS NOT NULL AND committed_at IS NOT NULL)),
    CHECK (state <> 'committed' OR name IS NOT NULL)
);
CREATE INDEX uploads_by_name ON uploads (credential, name);
CREATE INDEX uploads_by_state ON uploads (state);

-- The slice messages an upload has posted. Committing the upload deletes
-- them here: they are the file's slices (slice_locations) from then on.
CREATE TABLE upload_slices (
    upload_id  bigint  NOT NULL REFERENCES uploads (id) ON DELETE CASCADE,
    channel_id bigint  NOT NULL REFERENCES storage_channels (id),
    message_id integer NOT NULL,
    PRIMARY KEY (upload_id, channel_id, message_id)
);
