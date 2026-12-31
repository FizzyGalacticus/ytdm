package main

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"ytdm/storage"
)

// Patreon discovery and post lookup.
//
// A campaign's posts are listed newest first, as bare URLs: no titles, dates, or whether
// there's a video at all. Each post ytdm hasn't seen is looked up once, walking back until
// the first post older than the discovery window.

const (
	// patreonBacklogLimit is how many posts are listed while a link's first scan back to
	// the cutoff date is under way. Later checks list channelListingLimit posts.
	patreonBacklogLimit = 1000
	// patreonNoAccess is yt-dlp's message for a post the signed-in account can't view.
	patreonNoAccess = "You do not have access to this post"
	patreonNoMedia  = "No supported media found in this post"
	// minAutoDownloadSeconds matches the length filter channel downloads use.
	minAutoDownloadSeconds = 120
)

var (
	patreonPostURLRe = regexp.MustCompile(`patreon\.com/(?:creation\?hid=|(?:[^/?#]+/)?posts/(?:[\w-]+-)?)(\d+)`)
	outputIDFieldRe  = regexp.MustCompile(`%\(id\)[-.\d]*s`)
	audioExtensions  = map[string]bool{"mp3": true, "m4a": true, "aac": true, "wav": true, "flac": true, "ogg": true, "opus": true, "oga": true, "weba": true, "aiff": true, "mka": true}
)

// patreonPostID returns the ID ("patreon-<number>") of the post a URL points at, or "".
func patreonPostID(rawURL string) string {
	if siteForURL(rawURL) != sitePatreon {
		return ""
	}
	if m := patreonPostURLRe.FindStringSubmatch(rawURL); m != nil {
		return storage.PatreonIDPrefix + m[1]
	}
	return ""
}

// patreonItem returns which of a post's videos an ID means, counting from 1, or 0 when the
// ID stands for the whole post.
func patreonItem(videoID string) int {
	post := storage.PatreonNumber(videoID)
	if post == "" {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimPrefix(strings.TrimPrefix(videoID, storage.PatreonIDPrefix+post), "-"))
	return n
}

// patreonTitle tells apart the videos of a post, which all carry the post's title.
func patreonTitle(title, videoID string) string {
	if n := patreonItem(videoID); n > 0 && title != "" {
		return fmt.Sprintf("%s (%d)", title, n)
	}
	return title
}

// outputPatternForID puts a known video ID into a yt-dlp output pattern in place of
// yt-dlp's own, which for Patreon is a bare number. Files are matched to videos by ID, so
// it is added when the pattern leaves it out.
func outputPatternForID(pattern, videoID string) string {
	if outputIDFieldRe.MatchString(pattern) {
		return outputIDFieldRe.ReplaceAllString(pattern, videoID)
	}
	if strings.HasSuffix(pattern, ".%(ext)s") {
		return strings.TrimSuffix(pattern, ".%(ext)s") + "-" + videoID + ".%(ext)s"
	}
	return pattern + "-" + videoID + ".%(ext)s"
}

// tooShortToAutoDownload reports a Patreon video already known to be under the minimum
// length, so it can be flagged without a download attempt.
func tooShortToAutoDownload(video VideoInfo) bool {
	return storage.SourceForID(video.ID) == sitePatreon && video.Duration > 0 && video.Duration < minAutoDownloadSeconds
}

// patreonPost is what looking up a post found.
type patreonPost struct {
	Title     string
	ChannelID string    // the campaign's
	Published time.Time // zero when the post only embeds a video from another site
	Locked    bool      // the account can't view it
	Videos    []VideoInfo
}

// patreonNode is yt-dlp's description of a post, or of one of several videos in it.
type patreonNode struct {
	Type         string         `json:"_type"`
	ID           string         `json:"id"`
	ExtractorKey string         `json:"extractor_key"`
	Title        string         `json:"title"`
	Timestamp    float64        `json:"timestamp"`
	UploadDate   string         `json:"upload_date"`
	Ext          string         `json:"ext"`
	VideoCodec   string         `json:"vcodec"`
	Duration     float64        `json:"duration"`
	Uploader     string         `json:"uploader"`
	UploaderID   string         `json:"uploader_id"`
	ChannelID    string         `json:"channel_id"`
	WebpageURL   string         `json:"webpage_url"`
	Entries      []*patreonNode `json:"entries"`
}

func (n *patreonNode) published() time.Time {
	if n.Timestamp > 0 {
		return time.Unix(int64(n.Timestamp), 0).UTC()
	}
	if t, err := ParseYouTubeUploadDateUTC(n.UploadDate); err == nil {
		return t
	}
	return time.Time{}
}

// video returns the node as a video found in a post, or ok=false when it has none (text,
// images, audio). An embedded YouTube video goes by its YouTube ID, so it's the same video
// wherever it turns up; PostID then keeps where it was seen.
func (n *patreonNode) video(id string) (info VideoInfo, ok bool) {
	if n.Ext == "" || audioExtensions[strings.ToLower(n.Ext)] || n.VideoCodec == "none" {
		return VideoInfo{}, false
	}
	info = VideoInfo{
		ID: id, Title: patreonTitle(strings.TrimSpace(n.Title), id), Uploader: strings.TrimSpace(n.Uploader),
		UploaderID: n.UploaderID, ChannelID: n.ChannelID, WebpageURL: n.WebpageURL,
		Duration: int(n.Duration), PublishTime: n.published(),
	}
	switch {
	case strings.EqualFold(n.ExtractorKey, "Youtube"):
		info.ID, info.PostID, info.Title = n.ID, id, strings.TrimSpace(n.Title)
		info.IsShort = isShortYouTubeURL(n.WebpageURL)
	case strings.EqualFold(n.ExtractorKey, "Patreon") && n.ChannelID != "":
		info.ChannelID = storage.PatreonIDPrefix + n.ChannelID
		info.UploaderID = info.ChannelID
	}
	return info, true
}

// GetPatreonPost looks up a post and the videos in it.
func (d *Downloader) GetPatreonPost(postID string) (patreonPost, error) {
	var post patreonPost
	stdout, stderr, err := d.runYtDlpWithCookieRetry([]string{
		"--dump-single-json",
		"--skip-download",
		// Report posts without a video instead of failing, since their date is still needed.
		"--ignore-no-formats-error",
		// One broken embed shouldn't hide the post's other videos.
		"--ignore-errors",
		storage.VideoURL(postID),
	})
	var node *patreonNode
	if jsonErr := json.Unmarshal(stdout.Bytes(), &node); jsonErr != nil || node == nil {
		if err == nil {
			err = jsonErr
		}
		return post, fmt.Errorf("could not look up Patreon post: %v, stderr: %s", err, strings.TrimSpace(stderr.String()))
	}

	post.Locked = strings.Contains(stderr.String(), patreonNoAccess)
	post.Title = strings.TrimSpace(node.Title)
	owner := node
	if len(node.Entries) > 0 && node.Entries[0] != nil && node.ChannelID == "" {
		owner = node.Entries[0]
	}
	if owner.ChannelID != "" && strings.EqualFold(owner.ExtractorKey, "Patreon") {
		post.ChannelID = storage.PatreonIDPrefix + owner.ChannelID
	}
	if node.Type == "playlist" {
		post.Published = node.published()
		for i, entry := range node.Entries {
			if entry == nil {
				continue
			}
			if info, ok := entry.video(fmt.Sprintf("%s-%d", postID, i+1)); ok {
				post.Videos = append(post.Videos, info)
			}
		}
		return post, nil
	}
	if !strings.EqualFold(node.ExtractorKey, "Youtube") {
		post.Published = node.published()
	}
	if info, ok := node.video(postID); ok {
		post.Videos = append(post.Videos, info)
	}
	return post, nil
}

// PatreonStats summarizes a Patreon check for logging.
type PatreonStats struct {
	Listed    int
	LookedUp  int
	Locked    int // posts the account can't view
	WithVideo int
	// Complete is false when posts in the window are left for the next check.
	Complete bool
}

// GetPatreonVideos discovers a campaign's videos published after since. backlog widens the
// listing for a link's first scan. known maps the Patreon IDs the channel already has to
// the IDs their videos go by, and pending holds the ones still to be downloaded, which are
// returned again so they keep getting queued. older extends the scan past since.
func (d *Downloader) GetPatreonVideos(link storage.ChannelLink, since time.Time, older olderVideos, backlog bool, pending map[string]VideoInfo, known map[string]string) ([]VideoInfo, PatreonStats, error) {
	return d.getPatreonVideos(channelListingMemory, time.Now(), link, since, older, backlog, pending, known)
}

// olderVideos are the videos to return although they're older than the discovery window:
// those published after since that wanted picks. The zero value is none.
type olderVideos struct {
	since  time.Time
	wanted func(VideoInfo) bool
}

func (d *Downloader) getPatreonVideos(memory *listingMemory, now time.Time, link storage.ChannelLink, since time.Time, older olderVideos, backlog bool, pending map[string]VideoInfo, known map[string]string) ([]VideoInfo, PatreonStats, error) {
	var stats PatreonStats
	end := since // where the scan stops
	if older.wanted != nil && older.since.Before(since) {
		end = older.since
	}
	limit := channelListingLimit
	if backlog && !since.IsZero() {
		limit = patreonBacklogLimit
	}
	stdout, stderr, err := d.runYtDlpWithCookieRetry([]string{
		"--flat-playlist",
		"--dump-single-json",
		"--playlist-end", strconv.Itoa(limit),
		// The page's own name can change and takes an extra lookup; the campaign number doesn't.
		"https://www.patreon.com/m/" + storage.PatreonNumber(link.ID),
	})
	if err != nil && stdout.Len() == 0 {
		return nil, stats, fmt.Errorf("could not list Patreon posts: %v, stderr: %s", err, strings.TrimSpace(stderr.String()))
	}
	var listing flatListingEntry
	if err := json.Unmarshal(stdout.Bytes(), &listing); err != nil {
		return nil, stats, fmt.Errorf("could not read the Patreon post list: %v", err)
	}

	knownByPost := map[string][]string{}
	for id, videoID := range known {
		post := storage.PatreonIDPrefix + storage.PatreonNumber(id)
		knownByPost[post] = append(knownByPost[post], videoID)
	}

	var videos []VideoInfo
	seen := map[string]bool{}
	for _, entry := range listing.Entries {
		postID := patreonPostID(entry.URL)
		if postID == "" || seen[postID] {
			continue
		}
		seen[postID] = true
		stats.Listed++

		if ids := knownByPost[postID]; len(ids) > 0 {
			for _, id := range ids {
				if info, ok := pending[id]; ok {
					videos = append(videos, info)
				}
			}
			continue
		}
		if date, ok := memory.knownDate(postID); ok && !date.After(since) {
			if !date.After(end) {
				break
			}
			continue
		}
		if memory.isUnavailable(postID, now) {
			if memory.isLocked(postID) {
				stats.Locked++
			}
			continue
		}
		if stats.LookedUp >= channelListingMaxExtractions {
			return videos, stats, nil
		}

		stats.LookedUp++
		post, err := d.GetPatreonPost(postID)
		if err != nil {
			memory.rememberUnavailable(postID, now)
			continue
		}
		if !post.Published.IsZero() && !post.Published.After(end) {
			memory.rememberOutsideWindow(postID, post.Published)
			break
		}

		found := 0
		for _, video := range post.Videos {
			// An embedded video keeps its own publish date, which can be older than the post's.
			if video.PublishTime.After(since) || (video.PublishTime.After(end) && older.wanted(video)) {
				videos = append(videos, video)
				found++
			}
		}
		if found > 0 {
			stats.WithVideo++
			continue
		}
		if !post.Locked && !post.Published.IsZero() && !post.Published.After(since) {
			memory.rememberOutsideWindow(postID, post.Published)
			continue
		}
		// Not tracked anywhere, so remember not to look it up on every check. It's tried again
		// later in case a video is added or the account gains access.
		memory.rememberUnavailable(postID, now)
		if post.Locked {
			memory.rememberLocked(postID)
			stats.Locked++
		}
	}
	stats.Complete = true
	return videos, stats, nil
}
