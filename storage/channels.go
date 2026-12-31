package storage

import (
	"time"
)

// HasChannel returns true if a channel with the given link ID exists.
func (s *Storage) HasChannel(id string) bool {
	_, ok, err := resolveChannelPK(s.db, id)
	return err == nil && ok
}

// AddChannel adds a new channel, along with any pre-populated DownloadedVideos,
// FeedVideos, or PrunedVideos it carries (e.g. from converting individually-tracked
// videos into a new channel).
func (s *Storage) AddChannel(channel Channel) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := importChannel(tx, channel); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	s.notify()
	return nil
}

// RemoveChannel removes a channel by ID, along with every video linked to it (matching
// the old flat-JSON model, where a channel's downloaded/feed/pruned videos were embedded
// directly in the Channel struct and vanished with it). channel_sources cascades
// automatically via its FK to channels; the linked videos do not, since videos has no
// direct FK to channels (only the channel_videos join table does), so they are deleted
// explicitly here -- which then cascades their own video_sources/channel_videos rows.
func (s *Storage) RemoveChannel(id string) error {
	pk, ok, err := resolveChannelPK(s.db, id)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`DELETE FROM videos WHERE id IN (SELECT video_id FROM channel_videos WHERE channel_id = ?)`, pk); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM channels WHERE id = ?`, pk); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.notify()
	return nil
}

// UpdateChannelLastChecked updates the last checked time for a channel link.
func (s *Storage) UpdateChannelLastChecked(id string, t time.Time) error {
	_, err := s.db.Exec(`UPDATE channel_sources SET last_checked = ?
		WHERE source_id = ? AND source_channel_id = ?`,
		timeToNull(t), sourceIDFor(id), id)
	return err
}

// MarkChannelBacklogScanComplete records that a channel link has successfully fetched feed
// data at least once, so future scans use the bounded retention window instead of the
// wide cutoff-based backlog window. Only call this after a scan actually succeeds.
func (s *Storage) MarkChannelBacklogScanComplete(channelID string) error {
	_, err := s.db.Exec(`UPDATE channel_sources SET backlog_scan_complete = 1
		WHERE source_id = ? AND source_channel_id = ? AND backlog_scan_complete = 0`,
		sourceIDFor(channelID), channelID)
	return err
}

// UpdateChannel updates retention days, pruning behavior, cutoff date, video quality,
// video format, and shorts preference for a channel.
func (s *Storage) UpdateChannel(id string, retentionDays int, disablePruning bool, cutoffDate time.Time, videoQuality, videoFormat string, downloadShorts, skipAutoDownload bool) error {
	_, err := s.db.Exec(`UPDATE channels SET
		retention_days = ?, disable_pruning = ?, cutoff_date = ?, video_quality = ?,
		video_format = ?, download_shorts = ?, skip_auto_download = ?
		WHERE id = (SELECT channel_id FROM channel_sources WHERE source_id = ? AND source_channel_id = ?)`,
		retentionDays, disablePruning, timeToNull(cutoffDate), videoQuality, videoFormat,
		downloadShorts, skipAutoDownload, sourceIDFor(id), id)
	return err
}

// UpsertFeedVideo adds or updates a video in the channel's pending list. ManualDownloadOnly
// is preserved from the existing entry so that a duration-based skip flag is not
// overwritten when the RSS feed re-discovers the same video. The update only applies to
// rows still in 'pending' status, guarding against ever regressing an already
// downloaded/pruned video back to pending.
func (s *Storage) UpsertFeedVideo(channelID string, video FeedVideo) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	channelPK, ok, err := resolveChannelPK(tx, channelID)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}

	existingPK, ok, err := resolveVideoPK(tx, video.ID)
	if err != nil {
		return err
	}
	if !ok {
		if _, err := insertChannelVideo(tx, channelPK, importVideoRow{
			sourceVideoID: video.ID, title: video.Title, publishDate: video.PublishedAt,
			status: "pending", addedAt: video.AddedAt, isShort: video.IsShort,
			manualDownloadOnly: video.ManualDownloadOnly, url: video.URL, duration: video.Duration,
		}); err != nil {
			return err
		}
		return tx.Commit()
	}

	res, err := tx.Exec(`UPDATE videos SET
		title = ?, publish_date = ?, added_at = ?, is_short = ?,
		manual_download_only = CASE WHEN ? <> 0 THEN 1 ELSE manual_download_only END,
		duration = CASE WHEN ? > 0 THEN ? ELSE duration END
		WHERE id = ? AND status = 'pending'`,
		video.Title, timeToNull(video.PublishedAt), timeToNull(video.AddedAt), video.IsShort,
		video.ManualDownloadOnly, video.Duration, video.Duration, existingPK)
	if err != nil {
		return err
	}
	if rows, err := res.RowsAffected(); err == nil && rows > 0 {
		if _, err := tx.Exec(`UPDATE video_sources SET url = ? WHERE video_id = ? AND source_id = ?`,
			nullableURL(video.URL), existingPK, sourceIDFor(video.ID)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func nullableURL(url string) any {
	if url == "" {
		return nil
	}
	return url
}

// MarkFeedVideoManualOnly sets ManualDownloadOnly=true on a pending video entry,
// indicating it should not be auto-downloaded (e.g. because it's under 2 minutes).
func (s *Storage) MarkFeedVideoManualOnly(channelID, videoID string) error {
	_, err := s.db.Exec(`UPDATE videos SET manual_download_only = 1
		WHERE id = (SELECT video_id FROM video_sources WHERE source_id = ? AND source_video_id = ?)
		AND id IN (SELECT video_id FROM channel_videos WHERE channel_id = (
			SELECT channel_id FROM channel_sources WHERE source_id = ? AND source_channel_id = ?
		))
		AND manual_download_only = 0`,
		sourceIDFor(videoID), videoID, sourceIDFor(channelID), channelID)
	return err
}

// RemoveFeedVideo removes a video from the channel's pending list.
func (s *Storage) RemoveFeedVideo(channelID, videoID string) error {
	_, err := s.db.Exec(`DELETE FROM videos WHERE id = (
		SELECT video_id FROM video_sources WHERE source_id = ? AND source_video_id = ?
	) AND status = 'pending' AND id IN (
		SELECT video_id FROM channel_videos WHERE channel_id = (
			SELECT channel_id FROM channel_sources WHERE source_id = ? AND source_channel_id = ?
		)
	)`, sourceIDFor(videoID), videoID, sourceIDFor(channelID), channelID)
	return err
}

// PruneFeedVideos removes a channel link's pending video entries published before the given
// cutoff time. Other links' entries are left alone: their first scan may use a wider window.
// This is a hard delete with no memory kept -- matching the original behavior, a video
// dropped here can legitimately resurface later (e.g. if retention widens).
func (s *Storage) PruneFeedVideos(channelID string, cutoff time.Time) error {
	// A video from a site the channel has no link for (a YouTube video embedded in a Patreon
	// post) goes with whichever link is being checked. One that may replace a downloaded
	// video stays until that's settled.
	source := sourceIDFor(channelID)
	_, err := s.db.Exec(`DELETE FROM videos WHERE status = 'pending' AND publish_date < ? AND `+notReplacing+`
		AND id IN (SELECT cv.video_id FROM channel_videos cv
			JOIN channel_sources own ON own.channel_id = cv.channel_id
			WHERE own.source_id = ? AND own.source_channel_id = ?)
		AND (primary_source_id = ? OR NOT EXISTS (
			SELECT 1 FROM channel_videos cv JOIN channel_sources cs ON cs.channel_id = cv.channel_id
			WHERE cv.video_id = videos.id AND cs.source_id = videos.primary_source_id))`,
		timeToNull(cutoff), source, channelID, source)
	return err
}

// notReplacing is a condition for videos that aren't waiting to be compared with a
// downloaded one.
const notReplacing = `NOT EXISTS (
	SELECT 1 FROM duplicate_reviews d JOIN videos o ON o.id = CASE WHEN d.video_id = videos.id THEN d.other_video_id ELSE d.video_id END
	WHERE d.status = 'open' AND (d.video_id = videos.id OR d.other_video_id = videos.id) AND o.status = 'downloaded')`

// AddPrunedVideo adds a video directly to a channel's pruned list without requiring it
// to have been downloaded first. Used for shorts rejected at download time so they are
// not re-discovered on the next scheduler run.
//
// A pruned entry is never redownloaded automatically: nothing in this package deletes
// it based on the channel's CURRENT retention/cutoff window (that was an actual bug --
// see PurgeExpiredVideos and the reasoning below). It is eventually eligible for hard
// deletion, but only via a boundary that can't be silently invalidated by an ordinary
// later settings change: PurgeExpiredVideos's permanentBookkeepingGraceDays.
//
// retention_days and cutoff_date are user-editable at any time, and the RSS discovery
// window (BuildChannelSinceTime) is derived from whatever they're currently set to. If a
// pruned video's bookkeeping were trimmed the moment it fell outside TODAY's window,
// then that window widened later (e.g. the user raises retention), the video could
// resurface via RSS and genuinely get re-downloaded -- exactly what "pruned" promises
// will never happen. So eviction is instead gated on either the channel's cutoff_date
// (a genuine floor on the window regardless of retention_days -- see
// BuildChannelSinceTime) or a large fixed grace period, neither of which moves just
// because retention_days was edited. Removing the channel entirely (RemoveChannel) is
// the only way to forget a pruned video immediately.
func (s *Storage) AddPrunedVideo(channelID, videoID string, publishDate time.Time) error {
	if videoID == "" {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	channelPK, ok, err := resolveChannelPK(tx, channelID)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}

	// Dismissing a still-pending feed video is a common caller (e.g. the "dismiss"
	// action) transitioning an EXISTING row straight to pruned, not just a brand new
	// insert -- so an existing row must be checked by status, not treated as an
	// unconditional no-op, or the caller's follow-up RemoveFeedVideo call (which only
	// deletes 'pending' rows) would otherwise delete it before it's ever remembered.
	if videoPK, ok, err := resolveVideoPK(tx, videoID); err != nil {
		return err
	} else if ok {
		var status string
		if err := tx.QueryRow(`SELECT status FROM videos WHERE id = ?`, videoPK).Scan(&status); err != nil {
			return err
		}
		if status == "pruned" || status == "downloaded" {
			return nil // already handled
		}
		if _, err := tx.Exec(`UPDATE videos SET status = 'pruned', publish_date = COALESCE(publish_date, ?) WHERE id = ?`,
			timeToNull(publishDate), videoPK); err != nil {
			return err
		}
		return tx.Commit()
	}

	if _, err := insertChannelVideo(tx, channelPK, importVideoRow{
		sourceVideoID: videoID, publishDate: publishDate, status: "pruned",
	}); err != nil {
		return err
	}
	return tx.Commit()
}

// DismissAllFeedVideos moves every pending video in a channel's feed to 'pruned' in one
// batch. Matches the per-video dismiss semantics (AddPrunedVideo + RemoveFeedVideo
// together end at status='pruned') but applied to the whole pending list at once, so
// none of them are re-downloaded or re-surfaced by future feed scans.
func (s *Storage) DismissAllFeedVideos(channelID string) (int64, error) {
	res, err := s.db.Exec(`UPDATE videos SET status = 'pruned'
		WHERE status = 'pending' AND id IN (
			SELECT video_id FROM channel_videos WHERE channel_id = (
				SELECT channel_id FROM channel_sources WHERE source_id = ? AND source_channel_id = ?
			)
		)`, sourceIDFor(channelID), channelID)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if n > 0 {
		s.notify()
	}
	return n, nil
}

// UpdateChannelID updates the cached canonical ID for a channel link (used for
// migrations); the channel's own synthetic PK never changes.
func (s *Storage) UpdateChannelID(oldID, newID string) error {
	_, err := s.db.Exec(`UPDATE channel_sources SET source_channel_id = ?
		WHERE source_id = ? AND source_channel_id = ?`, newID, sourceIDFor(oldID), oldID)
	return err
}

// SetChannelError sets the error message for a channel link.
func (s *Storage) SetChannelError(id string, errMsg string) error {
	_, err := s.db.Exec(`UPDATE channel_sources SET last_error = ?, last_error_time = ?
		WHERE source_id = ? AND source_channel_id = ?`,
		errMsg, timeToNull(time.Now()), sourceIDFor(id), id)
	return err
}

// ClearChannelError clears the error message for a channel link.
func (s *Storage) ClearChannelError(id string) error {
	_, err := s.db.Exec(`UPDATE channel_sources SET last_error = '', last_error_time = NULL
		WHERE source_id = ? AND source_channel_id = ?`,
		sourceIDFor(id), id)
	return err
}

// SetChannelThumbnailIfEmpty sets the channel thumbnail URL only if it is not already populated.
func (s *Storage) SetChannelThumbnailIfEmpty(id, url string) error {
	if url == "" {
		return nil
	}
	_, err := s.db.Exec(`UPDATE channels SET thumbnail_url = ?
		WHERE id = (SELECT channel_id FROM channel_sources WHERE source_id = ? AND source_channel_id = ?)
		AND (thumbnail_url IS NULL OR thumbnail_url = '')`,
		url, sourceIDFor(id), id)
	return err
}

// SetChannelNotificationsDisabled toggles new-video webhook notifications for a channel.
func (s *Storage) SetChannelNotificationsDisabled(id string, disabled bool) error {
	_, err := s.db.Exec(`UPDATE channels SET disable_notifications = ?
		WHERE id = (SELECT channel_id FROM channel_sources WHERE source_id = ? AND source_channel_id = ?)`,
		disabled, sourceIDFor(id), id)
	return err
}

// ChannelNotificationsEnabled reports whether new-video notifications are on for the
// channel. It is a light query meant for the download path, which would otherwise load
// the channel's whole video history through GetChannel.
func (s *Storage) ChannelNotificationsEnabled(id string) bool {
	var disabled bool
	err := s.db.QueryRow(`SELECT c.disable_notifications FROM channels c
		JOIN channel_sources cs ON cs.channel_id = c.id
		WHERE cs.source_id = ? AND cs.source_channel_id = ?`, sourceIDFor(id), id).Scan(&disabled)
	return err == nil && !disabled
}

// ChannelLinks returns a channel's URL and thumbnail URL without loading its videos.
func (s *Storage) ChannelLinks(id string) (url, thumbnailURL string, ok bool) {
	err := s.db.QueryRow(`SELECT cs.url, c.thumbnail_url FROM channels c
		JOIN channel_sources cs ON cs.channel_id = c.id
		WHERE cs.source_id = ? AND cs.source_channel_id = ?`, sourceIDFor(id), id).Scan(&url, &thumbnailURL)
	return url, thumbnailURL, err == nil
}
