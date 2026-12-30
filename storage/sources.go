package storage

import (
	"database/sql"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Source names, matching the sources table.
const (
	SourceYouTube = "youtube"
	SourcePatreon = "patreon"
)

// sources.id values seeded by the migrations.
const (
	sourceIDYouTube = 1
	sourceIDPatreon = 2
)

// PatreonIDPrefix starts every Patreon channel and video ID ("patreon-<campaign>",
// "patreon-<post>", or "patreon-<post>-<n>" for one of several videos in a post). Patreon's
// own IDs are plain numbers, which could match digits in unrelated file names, and the
// prefix lets an ID on its own say which source it belongs to.
const PatreonIDPrefix = "patreon-"

var patreonIDRe = regexp.MustCompile(`^patreon-(\d+)(-\d+)?$`)

// SourceForID returns the source a channel or video ID belongs to.
func SourceForID(id string) string {
	return sourceName(sourceIDFor(id))
}

func sourceIDFor(id string) int {
	if patreonIDRe.MatchString(id) {
		return sourceIDPatreon
	}
	return sourceIDYouTube
}

func sourceName(sourceID int) string {
	if sourceID == sourceIDPatreon {
		return SourcePatreon
	}
	return SourceYouTube
}

// PatreonNumber returns the campaign or post number in a Patreon ID, or "".
func PatreonNumber(id string) string {
	if m := patreonIDRe.FindStringSubmatch(id); m != nil {
		return m[1]
	}
	return ""
}

// VideoURL returns the page a video ID can be downloaded from.
func VideoURL(id string) string {
	if post := PatreonNumber(id); post != "" {
		return "https://www.patreon.com/posts/" + post
	}
	return "https://www.youtube.com/watch?v=" + id
}

func videoURLOr(url sql.NullString, id string) string {
	if url.Valid {
		return url.String
	}
	return VideoURL(id)
}

// FileNameHasVideoID reports whether a file belongs to a video. YouTube IDs are matched
// anywhere in the name. A Patreon ID has to end where it appears, since one can be the
// start of another ("patreon-123" of "patreon-1234" and "patreon-123-2").
func FileNameHasVideoID(name, videoID string) bool {
	if videoID == "" {
		return false
	}
	if sourceIDFor(videoID) != sourceIDPatreon {
		return strings.Contains(name, videoID)
	}
	isDigit := func(i int) bool { return i < len(name) && name[i] >= '0' && name[i] <= '9' }
	for from := 0; ; {
		at := strings.Index(name[from:], videoID)
		if at < 0 {
			return false
		}
		end := from + at + len(videoID)
		if !isDigit(end) && !(end < len(name) && name[end] == '-' && isDigit(end+1)) {
			return true
		}
		from = end
	}
}

// ChannelLink is one place a channel publishes, checked independently of its others.
type ChannelLink struct {
	Source              string    `json:"source"`
	ID                  string    `json:"id"`
	URL                 string    `json:"url"`
	LastChecked         time.Time `json:"last_checked"`
	LastError           string    `json:"last_error,omitempty"`
	LastErrorTime       time.Time `json:"last_error_time,omitempty"`
	BacklogScanComplete bool      `json:"backlog_scan_complete"`
}

// Link returns the channel's link for a source.
func (ch Channel) Link(source string) (ChannelLink, bool) {
	for _, link := range ch.linksOrOwn() {
		if link.Source == source {
			return link, true
		}
	}
	return ChannelLink{}, false
}

// linksOrOwn returns the channel's links, or the single one described by its own ID and
// URL (legacy data and channels created from one URL).
func (ch Channel) linksOrOwn() []ChannelLink {
	if len(ch.Links) > 0 {
		return ch.Links
	}
	return []ChannelLink{{
		Source: SourceForID(ch.ID), ID: ch.ID, URL: ch.URL, LastChecked: ch.LastChecked,
		LastError: ch.LastError, LastErrorTime: ch.LastErrorTime, BacklogScanComplete: ch.BacklogScanComplete,
	}}
}

// setLinks fills the channel's links and the fields summarizing them: the ID and URL of the
// first link (YouTube's when there is one), the latest check, and any current errors.
func (ch *Channel) setLinks(links []ChannelLink) {
	ch.Links = links
	if len(links) == 0 {
		return
	}
	ch.ID, ch.URL = links[0].ID, links[0].URL
	ch.BacklogScanComplete = true
	var errs []string
	for _, link := range links {
		if link.LastChecked.After(ch.LastChecked) {
			ch.LastChecked = link.LastChecked
		}
		ch.BacklogScanComplete = ch.BacklogScanComplete && link.BacklogScanComplete
		if link.LastError == "" {
			continue
		}
		if len(links) > 1 {
			errs = append(errs, link.Source+": "+link.LastError)
		} else {
			errs = append(errs, link.LastError)
		}
		if link.LastErrorTime.After(ch.LastErrorTime) {
			ch.LastErrorTime = link.LastErrorTime
		}
	}
	ch.LastError = strings.Join(errs, "\n")
}

func insertChannelLink(tx *dbTx, channelPK int64, link ChannelLink) error {
	_, err := tx.Exec(`INSERT INTO channel_sources (channel_id, source_id, source_channel_id, url,
		last_checked, last_error, last_error_time, backlog_scan_complete) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		channelPK, sourceIDFor(link.ID), link.ID, link.URL, timeToNull(link.LastChecked),
		link.LastError, timeToNull(link.LastErrorTime), link.BacklogScanComplete)
	return err
}

// AddChannelLink adds another place to check for a channel's videos. A channel has at most
// one link per source, and a link belongs to one channel.
func (s *Storage) AddChannelLink(channelID string, link ChannelLink) error {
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
		return fmt.Errorf("channel %s not found", channelID)
	}
	if ownerPK, ok, err := resolveChannelPK(tx, link.ID); err != nil {
		return err
	} else if ok {
		if ownerPK == channelPK {
			return nil
		}
		return fmt.Errorf("%s is already tracked by another channel; merge the two channels instead", link.URL)
	}
	source := sourceIDFor(link.ID)
	var taken bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM channel_sources WHERE channel_id = ? AND source_id = ?)`,
		channelPK, source).Scan(&taken); err != nil {
		return err
	}
	if taken {
		return fmt.Errorf("the channel already has a %s link; remove it first", sourceName(source))
	}
	if err := insertChannelLink(tx, channelPK, link); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.notify()
	return nil
}

// RemoveChannelLink stops checking one of a channel's sources. Its downloaded videos stay;
// videos still waiting to be downloaded from it are dropped. A channel's only link can't be
// removed.
func (s *Storage) RemoveChannelLink(channelID, source string) error {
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
		return fmt.Errorf("channel %s not found", channelID)
	}
	var sourceID, total int
	if err := tx.QueryRow(`SELECT COALESCE(MAX(CASE WHEN s.name = ? THEN s.id ELSE 0 END), 0), COUNT(*)
		FROM channel_sources cs JOIN sources s ON s.id = cs.source_id WHERE cs.channel_id = ?`,
		source, channelPK).Scan(&sourceID, &total); err != nil {
		return err
	}
	if sourceID == 0 {
		return fmt.Errorf("the channel has no %s link", source)
	}
	if total == 1 {
		return fmt.Errorf("the channel's only link can't be removed; delete the channel instead")
	}
	// Videos also seen on a source that stays are kept.
	if _, err := tx.Exec(`DELETE FROM videos WHERE status = 'pending' AND primary_source_id = ?
		AND id IN (SELECT video_id FROM channel_videos WHERE channel_id = ?)
		AND id NOT IN (SELECT video_id FROM video_sources WHERE source_id <> ?)`, sourceID, channelPK, sourceID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM channel_sources WHERE channel_id = ? AND source_id = ?`, channelPK, sourceID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.notify()
	return nil
}

// MergeChannels moves a channel's links and videos into another, which keeps its own name
// and settings, and removes it. They can't both have a link for the same source.
func (s *Storage) MergeChannels(intoID, fromID string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	into, ok, err := resolveChannelPK(tx, intoID)
	if err != nil {
		return err
	}
	from, okFrom, err := resolveChannelPK(tx, fromID)
	if err != nil {
		return err
	}
	if !ok || !okFrom || into == from {
		return fmt.Errorf("need two different channels")
	}
	var overlap bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM channel_sources a JOIN channel_sources b ON b.source_id = a.source_id
		WHERE a.channel_id = ? AND b.channel_id = ?)`, into, from).Scan(&overlap); err != nil {
		return err
	}
	if overlap {
		return fmt.Errorf("both channels have a link for the same site")
	}
	// Videos the old channel kept indefinitely stay that way under the new one's settings.
	if _, err := tx.Exec(`UPDATE videos SET disable_pruning = 1
		WHERE id IN (SELECT video_id FROM channel_videos WHERE channel_id = ?)
		AND EXISTS (SELECT 1 FROM channels WHERE id = ? AND disable_pruning <> 0)`, from, from); err != nil {
		return err
	}
	if err := foldEntity(tx, "channel", from, into); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.notify()
	return nil
}

// ChannelSourceVideos returns the IDs a channel's videos have on one source, each with the
// ID the video goes by (the same one, unless the downloaded copy is another source's).
func (s *Storage) ChannelSourceVideos(channelID, source string) (map[string]string, error) {
	rows, err := s.db.Query(`SELECT vs.source_video_id, main.source_video_id
		FROM channel_sources cs
		JOIN channel_videos cv ON cv.channel_id = cs.channel_id
		JOIN videos v ON v.id = cv.video_id
		JOIN video_sources vs ON vs.video_id = v.id
		JOIN sources s ON s.id = vs.source_id
		JOIN video_sources main ON main.video_id = v.id AND main.source_id = v.primary_source_id
		WHERE cs.source_id = ? AND cs.source_channel_id = ? AND s.name = ?`,
		sourceIDFor(channelID), channelID, source)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := map[string]string{}
	for rows.Next() {
		var id, mainID string
		if err := rows.Scan(&id, &mainID); err != nil {
			return nil, err
		}
		ids[id] = mainID
	}
	return ids, rows.Err()
}

// LinkVideo records that one of a channel's videos was also published as otherID on another
// source, so it's recognized there and not downloaded again. It does nothing when the video
// isn't in the channel, already has an ID on that source, or otherID belongs to a video.
func (s *Storage) LinkVideo(channelID, videoID, otherID string) error {
	_, err := s.db.Exec(`INSERT INTO video_sources (video_id, source_id, source_video_id, url)
		SELECT vs.video_id, ?, ?, ? FROM video_sources vs
		JOIN channel_videos cv ON cv.video_id = vs.video_id
		JOIN channel_sources cs ON cs.channel_id = cv.channel_id
		WHERE vs.source_id = ? AND vs.source_video_id = ? AND cs.source_id = ? AND cs.source_channel_id = ?
		ON CONFLICT DO NOTHING`,
		sourceIDFor(otherID), otherID, VideoURL(otherID),
		sourceIDFor(videoID), videoID, sourceIDFor(channelID), channelID)
	return err
}

// SetChannelVideoError records a video's failure on the link the video came from, so a
// problem with one source isn't cleared by another one working. A video from a site the
// channel has no link for counts toward the link it was found through, the only one left.
func (s *Storage) SetChannelVideoError(channelID, videoID, errMsg string) error {
	return s.setLinkErrorForVideo(channelID, videoID, errMsg, time.Now())
}

// ClearChannelVideoError clears the error of the link a video came from.
func (s *Storage) ClearChannelVideoError(channelID, videoID string) error {
	return s.setLinkErrorForVideo(channelID, videoID, "", time.Time{})
}

func (s *Storage) setLinkErrorForVideo(channelID, videoID, errMsg string, at time.Time) error {
	_, err := s.db.Exec(`UPDATE channel_sources SET last_error = ?, last_error_time = ?
		WHERE channel_id = (SELECT channel_id FROM channel_sources WHERE source_id = ? AND source_channel_id = ?)
		AND (source_id = ? OR NOT EXISTS (
			SELECT 1 FROM channel_sources o WHERE o.channel_id = channel_sources.channel_id AND o.source_id = ?))`,
		errMsg, timeToNull(at), sourceIDFor(channelID), channelID, sourceIDFor(videoID), sourceIDFor(videoID))
	return err
}
