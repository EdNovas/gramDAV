-- Integrity (ticket 09): which slice messages are gone from their storage
-- channel, and when the slice messages were last checked.

-- When a check or a read found the location's message gone from its channel,
-- or holding no document. NULL while it is believed to be there. A slice is
-- lost when all its locations are; a file with a lost slice is damaged.
ALTER TABLE slice_locations ADD COLUMN lost_at timestamptz;

-- Finds the few lost locations without reading all of them.
CREATE INDEX slice_locations_lost ON slice_locations (content_id, seq) WHERE lost_at IS NOT NULL;

-- One row per integrity check that ran to its end. The newest finished_at
-- schedules the next periodic check.
CREATE TABLE integrity_checks (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    started_at  timestamptz NOT NULL,
    finished_at timestamptz NOT NULL,
    -- Slice messages asked for, those of them found gone, and those that
    -- could not be checked (no Worker could read their channel).
    checked     bigint      NOT NULL,
    lost        bigint      NOT NULL,
    unchecked   bigint      NOT NULL
);
