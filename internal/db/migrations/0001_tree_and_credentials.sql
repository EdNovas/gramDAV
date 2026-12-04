-- The directory tree. Every directory and file is one row that points at its
-- parent, so renaming or moving a directory updates a single row no matter
-- how much it contains (ADR-0003).
CREATE TABLE nodes (
    id        bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    -- NULL only for the root directory.
    parent_id bigint REFERENCES nodes (id),
    name      text        NOT NULL,
    is_dir    boolean     NOT NULL,
    -- File size in bytes; always 0 for directories.
    size      bigint      NOT NULL DEFAULT 0,
    mtime     timestamptz NOT NULL,
    CONSTRAINT nodes_root_is_nameless_dir CHECK ((parent_id IS NULL) = (name = '') AND (parent_id IS NOT NULL OR is_dir)),
    CONSTRAINT nodes_name_is_one_component CHECK (parent_id IS NULL OR (name NOT IN ('.', '..') AND strpos(name, '/') = 0)),
    CONSTRAINT nodes_size CHECK (size >= 0 AND (NOT is_dir OR size = 0))
);

-- Looks up a name in a directory and lists a directory.
CREATE UNIQUE INDEX nodes_parent_name ON nodes (parent_id, name);
-- At most one root.
CREATE UNIQUE INDEX nodes_single_root ON nodes ((parent_id IS NULL)) WHERE parent_id IS NULL;

INSERT INTO nodes (parent_id, name, is_dir, mtime) VALUES (NULL, '', true, now());

-- Access credentials: the user names and passwords WebDAV clients log in with.
CREATE TABLE access_credentials (
    id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name          text        NOT NULL UNIQUE,
    -- "<scheme>$<hash>"; see internal/credential.
    password_hash text        NOT NULL,
    read_only     boolean     NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT now()
);
