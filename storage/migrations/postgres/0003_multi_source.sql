-- Channels can have a link per source (e.g. YouTube and Patreon), each checked on its own.
INSERT INTO sources (id, name) VALUES (2, 'patreon') ON CONFLICT DO NOTHING;

-- Check state moves from the channel to each of its links. The channels columns of the same
-- names are left behind, unused, so an older ytdm can still open the database.
ALTER TABLE channel_sources ADD COLUMN last_checked TEXT;
ALTER TABLE channel_sources ADD COLUMN last_error TEXT NOT NULL DEFAULT '';
ALTER TABLE channel_sources ADD COLUMN last_error_time TEXT;
ALTER TABLE channel_sources ADD COLUMN backlog_scan_complete INTEGER NOT NULL DEFAULT 0;
UPDATE channel_sources SET
    last_checked = (SELECT c.last_checked FROM channels c WHERE c.id = channel_sources.channel_id),
    last_error = (SELECT c.last_error FROM channels c WHERE c.id = channel_sources.channel_id),
    last_error_time = (SELECT c.last_error_time FROM channels c WHERE c.id = channel_sources.channel_id),
    backlog_scan_complete = (SELECT c.backlog_scan_complete FROM channels c WHERE c.id = channel_sources.channel_id);

-- The source whose copy of the video is downloaded; its ID is the one in the file names.
ALTER TABLE videos ADD COLUMN primary_source_id INTEGER NOT NULL DEFAULT 1;
