// This file reassembles the normalized schema back into the JSON-compatible
// Channel/Video shapes the rest of the application (and static/app.js, via api.go's
// direct JSON serialization) expects. It is not the database's native shape.
package storage

import (
	"database/sql"
	"fmt"
	"strings"
	"time"
)

type channelVideoBuckets struct {
	downloaded []DownloadedVideo
	feed       []FeedVideo
	pruned     []PrunedVideo
}

// GetChannels returns all channels.
func (s *Storage) GetChannels() []Channel {
	channels, err := s.queryChannels("")
	if err != nil {
		return nil
	}
	return channels
}

// GetChannel returns the channel with the given link ID, if it exists.
func (s *Storage) GetChannel(id string) (Channel, bool) {
	pk, ok, err := resolveChannelPK(s.db, id)
	if err != nil || !ok {
		return Channel{}, false
	}
	channels, err := s.queryChannels(" WHERE c.id = ?", pk)
	if err != nil || len(channels) == 0 {
		return Channel{}, false
	}
	return channels[0], true
}

func (s *Storage) queryChannels(whereClause string, args ...any) ([]Channel, error) {
	query := `SELECT c.id, c.name, c.retention_days,
		c.disable_pruning, c.cutoff_date, c.video_quality, c.video_format, c.download_shorts,
		c.skip_auto_download, c.thumbnail_url, c.disable_notifications, c.prefer_patreon
		FROM channels c` + whereClause + `
		ORDER BY c.id`
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type row struct {
		pk int64
		ch Channel
	}
	var results []row
	for rows.Next() {
		var r row
		var cutoffDate sql.NullString
		if err := rows.Scan(&r.pk, &r.ch.Name, &r.ch.RetentionDays,
			&r.ch.DisablePruning, &cutoffDate, &r.ch.VideoQuality, &r.ch.VideoFormat, &r.ch.DownloadShorts,
			&r.ch.SkipAutoDownload, &r.ch.ThumbnailURL, &r.ch.DisableNotifications, &r.ch.PreferPatreon); err != nil {
			return nil, err
		}
		r.ch.CutoffDate = nullToTime(cutoffDate)
		results = append(results, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(results) == 0 {
		return nil, nil
	}

	pks := make([]int64, len(results))
	for i, r := range results {
		pks[i] = r.pk
	}
	links, err := s.fetchChannelLinks(pks)
	if err != nil {
		return nil, err
	}
	buckets, err := s.fetchChannelVideoBuckets(pks)
	if err != nil {
		return nil, err
	}

	channels := make([]Channel, 0, len(results))
	for _, r := range results {
		if len(links[r.pk]) == 0 {
			continue
		}
		b := buckets[r.pk]
		r.ch.setLinks(links[r.pk])
		r.ch.DownloadedVideos = b.downloaded
		r.ch.FeedVideos = b.feed
		r.ch.PrunedVideos = b.pruned
		channels = append(channels, r.ch)
	}
	return channels, nil
}

// inClause returns "?, ?, ..." and the arguments for a list of primary keys.
func inClause(pks []int64) (string, []any) {
	args := make([]any, len(pks))
	for i, pk := range pks {
		args[i] = pk
	}
	return strings.TrimSuffix(strings.Repeat("?, ", len(pks)), ", "), args
}

func (s *Storage) fetchChannelLinks(channelPKs []int64) (map[int64][]ChannelLink, error) {
	placeholders, args := inClause(channelPKs)
	rows, err := s.db.Query(`SELECT channel_id, source_id, source_channel_id, url, last_checked,
		last_error, last_error_time, backlog_scan_complete
		FROM channel_sources WHERE channel_id IN (`+placeholders+`) ORDER BY channel_id, source_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	links := make(map[int64][]ChannelLink, len(channelPKs))
	for rows.Next() {
		var pk int64
		var sourceID int
		var link ChannelLink
		var lastChecked, lastErrorTime sql.NullString
		if err := rows.Scan(&pk, &sourceID, &link.ID, &link.URL, &lastChecked, &link.LastError,
			&lastErrorTime, &link.BacklogScanComplete); err != nil {
			return nil, err
		}
		link.Source = sourceName(sourceID)
		link.LastChecked = nullToTime(lastChecked)
		link.LastErrorTime = nullToTime(lastErrorTime)
		links[pk] = append(links[pk], link)
	}
	return links, rows.Err()
}

func (s *Storage) fetchChannelVideoBuckets(channelPKs []int64) (map[int64]channelVideoBuckets, error) {
	buckets := make(map[int64]channelVideoBuckets, len(channelPKs))
	if len(channelPKs) == 0 {
		return buckets, nil
	}

	placeholders, args := inClause(channelPKs)
	query := fmt.Sprintf(`SELECT cv.channel_id, vs.source_video_id, v.title, v.publish_date,
		v.added_at, v.status, v.download_date, v.disable_pruning, v.is_short,
		v.manual_download_only, v.duration, vs.url
		FROM channel_videos cv
		JOIN videos v ON v.id = cv.video_id
		JOIN video_sources vs ON vs.video_id = v.id AND vs.source_id = v.primary_source_id
		WHERE cv.channel_id IN (%s)
		ORDER BY cv.channel_id, v.id`, placeholders)

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var channelPK int64
		var sourceVideoID, title, status string
		var url, publishDate, addedAt, downloadDate sql.NullString
		var disablePruning, isShort, manualDownloadOnly bool
		var duration int
		if err := rows.Scan(&channelPK, &sourceVideoID, &title, &publishDate, &addedAt, &status,
			&downloadDate, &disablePruning, &isShort, &manualDownloadOnly, &duration, &url); err != nil {
			return nil, err
		}
		b := buckets[channelPK]
		switch status {
		case "downloaded":
			b.downloaded = append(b.downloaded, DownloadedVideo{
				ID: sourceVideoID, Title: title, DownloadDate: nullToTime(downloadDate),
				PublishDate: nullToTime(publishDate), DisablePruning: disablePruning,
			})
		case "pending":
			b.feed = append(b.feed, FeedVideo{
				ID: sourceVideoID, Title: title, URL: videoURLOr(url, sourceVideoID),
				PublishedAt: nullToTime(publishDate), AddedAt: nullToTime(addedAt),
				IsShort: isShort, ManualDownloadOnly: manualDownloadOnly, Duration: duration,
			})
		case "pruned":
			b.pruned = append(b.pruned, PrunedVideo{ID: sourceVideoID, PublishDate: nullToTime(publishDate)})
		}
		buckets[channelPK] = b
	}
	return buckets, rows.Err()
}

// GetVideos returns all standalone (individually-tracked) videos.
func (s *Storage) GetVideos() []Video {
	videos, err := s.queryVideos("")
	if err != nil {
		return nil
	}
	return videos
}

// GetVideo returns the standalone video with the given ID, if it exists.
func (s *Storage) GetVideo(id string) (Video, bool) {
	videos, err := s.queryVideos(" AND vs.source_video_id = ?", id)
	if err != nil || len(videos) == 0 {
		return Video{}, false
	}
	return videos[0], true
}

func (s *Storage) queryVideos(whereClause string, args ...any) ([]Video, error) {
	query := `SELECT vs.source_video_id, vs.url,
		v.title, v.added_at, v.last_checked, ivt.retention_days, v.disable_pruning,
		ivt.video_quality, ivt.video_format, ivt.download_shorts, vs.uploader_name,
		vs.uploader_source_channel_id, v.status, v.download_date, v.publish_date,
		v.last_error, v.last_error_time
		FROM videos v
		JOIN video_sources vs ON vs.video_id = v.id AND vs.source_id = v.primary_source_id
		JOIN individual_video_tracking ivt ON ivt.video_id = v.id` + whereClause + `
		ORDER BY v.id`
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var videos []Video
	for rows.Next() {
		var v Video
		var status string
		var url, addedAt, lastChecked, downloadDate, publishDate, lastErrorTime sql.NullString
		if err := rows.Scan(&v.ID, &url, &v.Title, &addedAt, &lastChecked, &v.RetentionDays,
			&v.DisablePruning, &v.VideoQuality, &v.VideoFormat, &v.DownloadShorts, &v.Uploader,
			&v.UploaderID, &status, &downloadDate, &publishDate, &v.LastError, &lastErrorTime); err != nil {
			return nil, err
		}
		v.URL = videoURLOr(url, v.ID)
		v.AddedDate = nullToTime(addedAt)
		v.LastChecked = nullToTime(lastChecked)
		v.LastErrorTime = nullToTime(lastErrorTime)
		if status == "downloaded" {
			v.DownloadedVideos = []DownloadedVideo{{
				ID: v.ID, Title: v.Title, DownloadDate: nullToTime(downloadDate),
				PublishDate: nullToTime(publishDate), DisablePruning: v.DisablePruning,
			}}
		}
		videos = append(videos, v)
	}
	return videos, rows.Err()
}

// RecentDownload is a downloaded video (from a channel or tracked individually) for the
// recent downloads list.
type RecentDownload struct {
	ID           string    `json:"id"`
	Title        string    `json:"title"`
	URL          string    `json:"url"`
	DownloadDate time.Time `json:"download_date"`
	PublishDate  time.Time `json:"publish_date"`
	// ChannelID and ChannelName are the tracked channel for channel videos, or the cached
	// uploader for individually tracked ones.
	ChannelID   string `json:"channel_id"`
	ChannelName string `json:"channel_name"`
	Individual  bool   `json:"individual"`
}

// RecentDownloads returns up to limit videos that are currently downloaded, most recently
// downloaded first. Pruned videos are left out since their files are gone.
func (s *Storage) RecentDownloads(limit int) ([]RecentDownload, error) {
	rows, err := s.db.Query(`SELECT vs.source_video_id, vs.url,
		v.title, v.download_date, v.publish_date,
		COALESCE(cs.source_channel_id, vs.uploader_source_channel_id),
		COALESCE(c.name, vs.uploader_name),
		CASE WHEN ivt.video_id IS NULL THEN 0 ELSE 1 END
		FROM videos v
		JOIN video_sources vs ON vs.video_id = v.id AND vs.source_id = v.primary_source_id
		LEFT JOIN channel_videos cv ON cv.video_id = v.id
		LEFT JOIN channels c ON c.id = cv.channel_id
		LEFT JOIN channel_sources cs ON cs.channel_id = c.id 
			AND cs.source_id = (SELECT MIN(source_id) FROM channel_sources WHERE channel_id = c.id)
		LEFT JOIN individual_video_tracking ivt ON ivt.video_id = v.id
		WHERE v.status = 'downloaded'
		ORDER BY v.download_date DESC, v.id DESC
		LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	downloads := []RecentDownload{}
	for rows.Next() {
		var d RecentDownload
		var url, downloadDate, publishDate sql.NullString
		var individual int
		if err := rows.Scan(&d.ID, &url, &d.Title, &downloadDate, &publishDate,
			&d.ChannelID, &d.ChannelName, &individual); err != nil {
			return nil, err
		}
		d.URL = videoURLOr(url, d.ID)
		d.DownloadDate = nullToTime(downloadDate)
		d.PublishDate = nullToTime(publishDate)
		d.Individual = individual == 1
		downloads = append(downloads, d)
	}
	return downloads, rows.Err()
}
