-- Retention period (ticket 08). Retired content (deleted_at set) remembers
-- the file it was taken from, so that `gramdav restore` can put it back, and
-- is purged once the retention period is over: its slice messages are
-- deleted first, then its rows.
ALTER TABLE contents
    -- The path (components, root first) and modification time of the file
    -- that held the content when it was retired.
    ADD COLUMN deleted_path  text[],
    ADD COLUMN deleted_mtime timestamptz,
    -- Set when purging begins, in its own transaction, before any message is
    -- deleted. Content being purged can no longer be restored, and a purge
    -- that was interrupted (for example by a restart) is finished by the
    -- next one. Its messages may already be gone.
    ADD COLUMN purging       boolean NOT NULL DEFAULT false;

-- Content retired before this migration did not record where it came from.
UPDATE contents SET deleted_path = ARRAY['retired-' || id], deleted_mtime = deleted_at
WHERE deleted_at IS NOT NULL;

ALTER TABLE contents
    ADD CONSTRAINT contents_retired CHECK (
        (deleted_at IS NULL) = (deleted_path IS NULL) AND (deleted_at IS NULL) = (deleted_mtime IS NULL)),
    ADD CONSTRAINT contents_purging CHECK (NOT purging OR deleted_at IS NOT NULL);

-- Finds expired content for the purge, and lists retired content.
CREATE INDEX contents_deleted_at ON contents (deleted_at) WHERE deleted_at IS NOT NULL;
