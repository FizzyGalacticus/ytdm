-- Which copy to use when a channel's YouTube and Patreon links have the same video and
-- neither is downloaded yet. 0 = whichever was found first.
ALTER TABLE channels ADD COLUMN IF NOT EXISTS prefer_patreon INTEGER NOT NULL DEFAULT 0;

-- Length in seconds, 0 = unknown. Used to tell copies of a video from different cuts.
ALTER TABLE videos ADD COLUMN IF NOT EXISTS duration INTEGER NOT NULL DEFAULT 0;

-- Pairs of a channel's videos that may be the same one, for the user to decide. The lower
-- video id comes first. Dismissed pairs are kept so they aren't raised again.
CREATE TABLE IF NOT EXISTS duplicate_reviews (
    video_id        INTEGER NOT NULL REFERENCES videos(id) ON DELETE CASCADE,
    other_video_id  INTEGER NOT NULL REFERENCES videos(id) ON DELETE CASCADE,
    status          TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open','dismissed')),
    created_at      TEXT NOT NULL,
    PRIMARY KEY (video_id, other_video_id)
);
CREATE INDEX IF NOT EXISTS ix_duplicate_reviews_other ON duplicate_reviews(other_video_id);
