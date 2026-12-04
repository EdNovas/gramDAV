-- `gramdav check` while serve runs (ticket 09, after review): serve is
-- connected to the Workers, and no second process may use their Telegram
-- sessions at once, so the command asks serve to check and waits for the
-- result. One row per request; the command deletes it when it has the result.
CREATE TABLE check_requests (
    id           bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    requested_at timestamptz NOT NULL DEFAULT now(),
    -- When serve took the request, and when the check ended.
    started_at   timestamptz,
    finished_at  timestamptz,
    -- What the check found (integrity.Report as JSON) and the error it
    -- ended with, if any. busy: another check was running, so this one
    -- did not run.
    report       jsonb,
    error        text,
    busy         boolean     NOT NULL DEFAULT false
);
