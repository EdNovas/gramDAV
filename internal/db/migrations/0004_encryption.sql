-- Encrypted content (ADR-0006). contents.format says how a content's slices
-- hold its bytes (tree.Format): 1 = as they are, 2 = encrypted in 64 KiB
-- AES-256-GCM segments (package encryption). Every encrypted content has its
-- own random file key, stored here sealed with the master key; unencrypted
-- content has none. slices.file_offset and slices.size stay file
-- (plaintext) bytes for every format.
ALTER TABLE contents
    ADD COLUMN file_key bytea,
    ADD CONSTRAINT contents_file_key CHECK ((file_key IS NULL) = (format = 1));
