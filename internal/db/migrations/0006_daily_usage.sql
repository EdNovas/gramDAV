-- Scheduling (ticket 06): how much each Worker uploaded each day, for the
-- daily cap. A day is a calendar day in worker.daily_cap_timezone.
CREATE TABLE worker_uploads (
    worker_id bigint NOT NULL REFERENCES workers (id),
    day       date   NOT NULL,
    -- Bytes Telegram accepted from the Worker that day (upload parts,
    -- encryption overhead included), also of slices that failed later.
    bytes     bigint NOT NULL CHECK (bytes >= 0),
    PRIMARY KEY (worker_id, day)
);
