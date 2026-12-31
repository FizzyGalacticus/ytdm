-- Video files in a channel's folder that ytdm didn't create and couldn't import by itself,
-- waiting for the user. Ignored ones are kept so they aren't raised again. details is JSON:
-- the videos it might be, or the downloaded one it duplicates.
CREATE TABLE IF NOT EXISTS import_files (
    channel_id  INTEGER NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
    name        TEXT NOT NULL,
    size        INTEGER NOT NULL,
    mod_time    TEXT,
    duration    INTEGER NOT NULL DEFAULT 0,
    status      TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open','ignored')),
    reason      TEXT NOT NULL DEFAULT '',
    details     TEXT NOT NULL DEFAULT '{}',
    checked_at  TEXT NOT NULL,
    PRIMARY KEY (channel_id, name)
);
