package storage

import (
	"database/sql"
	"fmt"
	"slices"
	"time"
)

// ChannelVideo is a channel's video with what's needed to compare it with others.
type ChannelVideo struct {
	ID           string    `json:"id"`
	Title        string    `json:"title"`
	URL          string    `json:"url"`
	Source       string    `json:"source"` // where the downloaded (or to be downloaded) copy is from
	Status       string    `json:"status"` // pending, downloaded, or pruned
	PublishDate  time.Time `json:"publish_date"`
	DownloadDate time.Time `json:"download_date"`
	Duration     int       `json:"duration"` // seconds, 0 when unknown
	// IDs are the video's IDs on every source it was found on, ID included.
	IDs []string `json:"ids"`
	// Quality describes the file. It isn't stored; the API fills it in.
	Quality string `json:"quality,omitempty"`
}

// OnSource reports whether the video was found on a source.
func (v ChannelVideo) OnSource(source string) bool {
	return slices.ContainsFunc(v.IDs, func(id string) bool { return SourceForID(id) == source })
}

// ChannelVideos returns all of a channel's videos, whatever their status.
func (s *Storage) ChannelVideos(channelID string) ([]ChannelVideo, error) {
	videos, _, err := s.queryChannelVideos(`WHERE cv.channel_id = (
		SELECT channel_id FROM channel_sources WHERE source_id = ? AND source_channel_id = ?)`,
		sourceIDFor(channelID), channelID)
	return videos, err
}

// queryChannelVideos returns videos with their primary keys, in primary key order.
func (s *Storage) queryChannelVideos(where string, args ...any) ([]ChannelVideo, []int64, error) {
	rows, err := s.db.Query(`SELECT v.id, v.title, v.status, v.publish_date, v.download_date, v.duration,
		vs.source_video_id, vs.url, CASE WHEN vs.source_id = v.primary_source_id THEN 1 ELSE 0 END
		FROM videos v
		JOIN channel_videos cv ON cv.video_id = v.id
		JOIN video_sources vs ON vs.video_id = v.id `+where+`
		ORDER BY v.id, vs.source_id`, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	var videos []ChannelVideo
	var pks []int64
	for rows.Next() {
		var pk int64
		var v ChannelVideo
		var id string
		var url, published, downloaded sql.NullString
		var primary int
		if err := rows.Scan(&pk, &v.Title, &v.Status, &published, &downloaded, &v.Duration, &id, &url, &primary); err != nil {
			return nil, nil, err
		}
		if len(pks) == 0 || pks[len(pks)-1] != pk {
			v.PublishDate, v.DownloadDate = nullToTime(published), nullToTime(downloaded)
			videos, pks = append(videos, v), append(pks, pk)
		}
		last := &videos[len(videos)-1]
		last.IDs = append(last.IDs, id)
		if primary == 1 {
			last.ID, last.URL, last.Source = id, videoURLOr(url, id), SourceForID(id)
		}
	}
	return videos, pks, rows.Err()
}

// SetVideoDuration records a video's length in seconds.
func (s *Storage) SetVideoDuration(videoID string, seconds int) error {
	if seconds <= 0 {
		return nil
	}
	_, err := s.db.Exec(`UPDATE videos SET duration = ? WHERE id = (
		SELECT video_id FROM video_sources WHERE source_id = ? AND source_video_id = ?)`,
		seconds, sourceIDFor(videoID), videoID)
	return err
}

// SetPrimarySource makes the copy videoID names the one to download, for a video found on
// several sources that isn't downloaded yet.
func (s *Storage) SetPrimarySource(videoID string) error {
	_, err := s.db.Exec(`UPDATE videos SET primary_source_id = ? WHERE status = 'pending' AND id = (
		SELECT video_id FROM video_sources WHERE source_id = ? AND source_video_id = ?)`,
		sourceIDFor(videoID), sourceIDFor(videoID), videoID)
	return err
}

// SetChannelPreferPatreon sets whether the Patreon copy is used when a video is on both
// Patreon and YouTube and neither copy is downloaded yet.
func (s *Storage) SetChannelPreferPatreon(id string, prefer bool) error {
	_, err := s.db.Exec(`UPDATE channels SET prefer_patreon = ?
		WHERE id = (SELECT channel_id FROM channel_sources WHERE source_id = ? AND source_channel_id = ?)`,
		prefer, sourceIDFor(id), id)
	return err
}

// DuplicateReview is a pair of a channel's videos that may be the same one.
type DuplicateReview struct {
	ChannelID   string          `json:"channel_id"`
	ChannelName string          `json:"channel_name"`
	Videos      [2]ChannelVideo `json:"videos"`
}

// FlagDuplicate asks the user whether two videos are the same. A pair that was raised
// before, answered or not, is left as it is.
func (s *Storage) FlagDuplicate(videoID, otherID string) error {
	return s.recordDuplicate(videoID, otherID, "open", "DO NOTHING")
}

// DismissDuplicate records that two videos are different, or that both should be kept.
func (s *Storage) DismissDuplicate(videoID, otherID string) error {
	return s.recordDuplicate(videoID, otherID, "dismissed", "(video_id, other_video_id) DO UPDATE SET status = excluded.status")
}

func (s *Storage) recordDuplicate(videoID, otherID, status, onConflict string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var pks [2]int64
	for i, id := range []string{videoID, otherID} {
		pk, ok, err := resolveVideoPK(tx, id)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("video %s not found", id)
		}
		pks[i] = pk
	}
	if pks[0] == pks[1] {
		return nil
	}
	if _, err := tx.Exec(`INSERT INTO duplicate_reviews (video_id, other_video_id, status, created_at)
		VALUES (?, ?, ?, ?) ON CONFLICT `+onConflict,
		min(pks[0], pks[1]), max(pks[0], pks[1]), status, timeToNull(time.Now().UTC())); err != nil {
		return err
	}
	return tx.Commit()
}

// OpenDuplicates returns the pairs waiting for an answer, newest first. A pair is left out
// once either video's files are gone, since there's nothing left to choose between.
func (s *Storage) OpenDuplicates() ([]DuplicateReview, error) {
	reviews := []DuplicateReview{}
	rows, err := s.db.Query(`SELECT d.video_id, d.other_video_id, cs.source_channel_id, c.name
		FROM duplicate_reviews d
		JOIN videos a ON a.id = d.video_id
		JOIN videos b ON b.id = d.other_video_id
		JOIN channel_videos ca ON ca.video_id = a.id
		JOIN channel_videos cb ON cb.video_id = b.id AND cb.channel_id = ca.channel_id
		JOIN channels c ON c.id = ca.channel_id
		JOIN channel_sources cs ON cs.channel_id = c.id
			AND cs.source_id = (SELECT MIN(source_id) FROM channel_sources WHERE channel_id = c.id)
		WHERE d.status = 'open' AND a.status <> 'pruned' AND b.status <> 'pruned'
		ORDER BY d.created_at DESC, d.video_id DESC, d.other_video_id DESC`)
	if err != nil {
		return nil, err
	}
	var pairs [][2]int64
	var ids []int64
	for rows.Next() {
		var pair [2]int64
		var r DuplicateReview
		if err := rows.Scan(&pair[0], &pair[1], &r.ChannelID, &r.ChannelName); err != nil {
			rows.Close()
			return nil, err
		}
		reviews, pairs, ids = append(reviews, r), append(pairs, pair), append(ids, pair[0], pair[1])
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(reviews) == 0 {
		return reviews, err
	}

	placeholders, args := inClause(ids)
	videos, pks, err := s.queryChannelVideos(`WHERE v.id IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil, err
	}
	for i, pair := range pairs {
		for j, pk := range pair {
			if at := slices.Index(pks, pk); at >= 0 {
				reviews[i].Videos[j] = videos[at]
			}
		}
	}
	return reviews, nil
}

// MergeVideos records that two videos are the same one: dropID's IDs move to keepID's
// video, so neither is downloaded again, and its own entry goes away. The caller deletes
// dropID's files.
func (s *Storage) MergeVideos(keepID, dropID string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	keepPK, ok, err := resolveVideoPK(tx, keepID)
	if err != nil {
		return err
	}
	dropPK, okDrop, err := resolveVideoPK(tx, dropID)
	if err != nil {
		return err
	}
	if !ok || !okDrop {
		return fmt.Errorf("video not found")
	}
	if keepPK == dropPK {
		return nil
	}
	if _, err := tx.Exec(`UPDATE videos SET disable_pruning = 1 WHERE id = ?
		AND EXISTS (SELECT 1 FROM videos WHERE id = ? AND disable_pruning <> 0)`, keepPK, dropPK); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE video_sources SET video_id = ? WHERE video_id = ?
		AND source_id NOT IN (SELECT source_id FROM video_sources WHERE video_id = ?)`, keepPK, dropPK, keepPK); err != nil {
		return err
	}
	// A video has one ID per source. An ID that couldn't move stays behind as handled, so
	// it isn't found again as new.
	var left sql.NullInt64
	if err := tx.QueryRow(`SELECT MIN(source_id) FROM video_sources WHERE video_id = ?`, dropPK).Scan(&left); err != nil {
		return err
	}
	if left.Valid {
		_, err = tx.Exec(`UPDATE videos SET status = 'pruned', primary_source_id = ? WHERE id = ?`, left.Int64, dropPK)
	} else {
		_, err = tx.Exec(`DELETE FROM videos WHERE id = ?`, dropPK)
	}
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.notify()
	return nil
}
