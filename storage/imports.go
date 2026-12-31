package storage

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// ImportCandidate is a video a file on disk could be.
type ImportCandidate struct {
	ID          string    `json:"id"`
	PostID      string    `json:"post_id,omitempty"` // Patreon post a YouTube video was embedded in
	Title       string    `json:"title"`
	URL         string    `json:"url"`
	Source      string    `json:"source"`
	PublishDate time.Time `json:"publish_date"`
	Duration    int       `json:"duration"` // seconds, 0 when unknown
	// Quality describes the downloaded file. It isn't stored; the API fills it in.
	Quality string `json:"quality,omitempty"`
}

// ImportFile is a video file in a channel's folder that needs the user's decision.
type ImportFile struct {
	ChannelID   string    `json:"channel_id"`
	ChannelName string    `json:"channel_name"`
	Name        string    `json:"name"`
	Size        int64     `json:"size"`
	ModTime     time.Time `json:"mod_time"`
	Duration    int       `json:"duration"`
	Status      string    `json:"status"` // open or ignored
	Reason      string    `json:"reason"`
	CheckedAt   time.Time `json:"checked_at"`
	Quality     string    `json:"quality,omitempty"` // filled in by the API, not stored
	// DuplicateOf is set when the file is another copy of a video that's already downloaded.
	DuplicateOf *ImportCandidate  `json:"duplicate_of,omitempty"`
	Candidates  []ImportCandidate `json:"candidates,omitempty"`
}

type importDetails struct {
	DuplicateOf *ImportCandidate  `json:"duplicate_of,omitempty"`
	Candidates  []ImportCandidate `json:"candidates,omitempty"`
}

// ImportFiles returns every file waiting for a decision or left alone on purpose.
func (s *Storage) ImportFiles() ([]ImportFile, error) {
	rows, err := s.db.Query(`SELECT cs.source_channel_id, c.name, f.name, f.size, f.mod_time, f.duration, f.status, f.reason, f.details, f.checked_at
		FROM import_files f
		JOIN channels c ON c.id = f.channel_id
		JOIN channel_sources cs ON cs.channel_id = c.id
			AND cs.source_id = (SELECT MIN(source_id) FROM channel_sources WHERE channel_id = c.id)
		ORDER BY c.name, f.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	files := []ImportFile{}
	for rows.Next() {
		var f ImportFile
		var modTime, checkedAt sql.NullString
		var raw string
		if err := rows.Scan(&f.ChannelID, &f.ChannelName, &f.Name, &f.Size, &modTime, &f.Duration, &f.Status, &f.Reason, &raw, &checkedAt); err != nil {
			return nil, err
		}
		var details importDetails
		if err := json.Unmarshal([]byte(raw), &details); err != nil {
			return nil, fmt.Errorf("reading details of %s: %w", f.Name, err)
		}
		f.DuplicateOf, f.Candidates = details.DuplicateOf, details.Candidates
		f.ModTime, f.CheckedAt = nullToTime(modTime), nullToTime(checkedAt)
		files = append(files, f)
	}
	return files, rows.Err()
}

// SaveImportFile records or updates a file that needs a decision.
func (s *Storage) SaveImportFile(f ImportFile) error {
	channelPK, ok, err := resolveChannelPK(s.db, f.ChannelID)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("channel %s not found", f.ChannelID)
	}
	details, err := json.Marshal(importDetails{DuplicateOf: f.DuplicateOf, Candidates: f.Candidates})
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO import_files (channel_id, name, size, mod_time, duration, status, reason, details, checked_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (channel_id, name) DO UPDATE SET size = excluded.size, mod_time = excluded.mod_time,
			duration = excluded.duration, status = excluded.status, reason = excluded.reason,
			details = excluded.details, checked_at = excluded.checked_at`,
		channelPK, f.Name, f.Size, timeToNull(f.ModTime), f.Duration, f.Status, f.Reason, string(details), timeToNull(f.CheckedAt))
	return err
}

// DeleteImportFile forgets a file, because it was dealt with or is gone.
func (s *Storage) DeleteImportFile(channelID, name string) error {
	_, err := s.db.Exec(`DELETE FROM import_files WHERE name = ? AND channel_id = (
		SELECT channel_id FROM channel_sources WHERE source_id = ? AND source_channel_id = ?)`,
		name, sourceIDFor(channelID), channelID)
	return err
}

// RetryImportFiles forgets the undecided files, so the next scan looks at them afresh.
func (s *Storage) RetryImportFiles() error {
	_, err := s.db.Exec(`DELETE FROM import_files WHERE status = 'open'`)
	return err
}
