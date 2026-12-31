package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"ytdm/storage"
)

var jitterRand = rand.New(rand.NewSource(time.Now().UnixNano()))
var jitterMu sync.Mutex

// RSSFeed represents a YouTube RSS feed structure
type RSSFeed struct {
	Entries []RSSEntry `xml:"entry"`
}

// RSSEntry represents a single video entry in an RSS feed
type RSSEntry struct {
	ID        string    `xml:"id"`
	Title     string    `xml:"title"`
	Published time.Time `xml:"published"`
	VideoID   string    `xml:"http://www.youtube.com/xml/schemas/2015 videoId"`
	Links     []RSSLink `xml:"link"`
}

// RSSLink represents an Atom link element in a feed entry.
type RSSLink struct {
	Rel  string `xml:"rel,attr"`
	Href string `xml:"href,attr"`
}

// VideoInfo represents metadata about a video
type VideoInfo struct {
	ID          string    `json:"id"`
	Title       string    `json:"title"`
	UploadDate  string    `json:"upload_date"`
	Uploader    string    `json:"uploader"`
	UploaderID  string    `json:"uploader_id"`
	ChannelID   string    `json:"channel_id"`
	WebpageURL  string    `json:"webpage_url"` // populated from yt-dlp JSON, used for shorts detection
	Duration    int       `json:"duration"`    // video duration in seconds, populated from yt-dlp JSON
	PublishTime time.Time `json:"-"`
	IsShort     bool      `json:"-"`
	PostID      string    `json:"-"` // the Patreon post a YouTube video was embedded in
}

// Downloader handles yt-dlp operations
type Downloader struct {
	config *Config
}

// DownloadResult captures the outcome of a download attempt.
type DownloadResult struct {
	Downloaded  bool
	Skipped     bool
	IsShort     bool // true when the video was identified as a YouTube Short at download time
	IsTooShort  bool // true when the video was skipped because its duration is under the 2-minute minimum
	SkipReason  string
	VideoID     string
	VideoTitle  string
	ChannelIcon string // channel_thumbnail URL from info.json, if available
	// Filled after a successful download, for notifications.
	Duration      int    // seconds, 0 when unknown
	ThumbnailURL  string // remote thumbnail URL from info.json
	ThumbnailPath string // local thumbnail file written next to the video
	ChannelURL    string
}

// NewDownloader creates a new Downloader instance
func NewDownloader(config *Config) *Downloader {
	return &Downloader{config: config}
}

// buildBaseOptions returns the common yt-dlp flags, reading all config fields under the
// config's RLock to prevent races with concurrent config updates.
func (d *Downloader) buildBaseOptions() []string {
	d.config.RLock()
	restrictFilenames := d.config.YtDlp.RestrictFilenames
	cacheDir := d.config.YtDlp.CacheDir
	throughputLimit := d.config.YtDlp.DownloadThroughputLimit
	d.config.RUnlock()

	options := []string{
		"--user-agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36",
		"--socket-timeout", "30",
		"--extractor-args", "youtube:lang=en",
		"--windows-filenames",
		"--quiet",
	}

	if restrictFilenames {
		options = append(options, "--restrict-filenames")
	}
	if cacheDir != "" {
		options = append(options, "--cache-dir", cacheDir)
	}
	if throughputLimit != "" {
		options = append(options, "--limit-rate", throughputLimit)
	}

	sleepInterval := d.config.GetExtractorSleepInterval()
	if sleepInterval > 0 {
		sleepSeconds := int(sleepInterval.Seconds())
		jittered := addJitterSeconds(sleepSeconds, 0.5)
		options = append(options,
			"--sleep-requests", fmt.Sprintf("%d", jittered),
			"--sleep-interval", fmt.Sprintf("%d", jittered),
			"--sleep-subtitles", fmt.Sprintf("%d", jittered),
		)
	}

	return options
}

// buildYtDlpCommandNoCookies creates a yt-dlp command without any cookie arguments.
func (d *Downloader) buildYtDlpCommandNoCookies(args ...string) *exec.Cmd {
	d.config.RLock()
	path := d.config.YtDlp.Path
	d.config.RUnlock()

	cmdArgs := append(d.buildBaseOptions(), jsRuntimeArgs(path)...)
	cmdArgs = append(cmdArgs, args...)
	return exec.Command(path, cmdArgs...)
}

// isAuthError returns true when yt-dlp stderr suggests that authentication or
// cookie-based access is required. Used to decide whether to retry with cookies.
func isAuthError(stderr string) bool {
	lower := strings.ToLower(stderr)
	for _, indicator := range []string{
		"sign in",
		"login required",
		"requires authentication",
		"http error 401",
		"age-restricted",
		"age restricted",
		"members only",
		"members-only",
		"premium",
		"private video",
		"not a bot",
	} {
		if strings.Contains(lower, indicator) {
			return true
		}
	}
	return false
}

// runYtDlpWithCookieRetry runs yt-dlp without cookies first. If the command fails
// with an auth-related error and cookies are configured, it retries automatically
// with cookies. A failed run that still produced output is a partial success (e.g. a
// listing where some videos are members-only) and is not retried: re-running the whole
// command with cookies doubles the cost and rarely unlocks the failed items. Sites that
// need cookies from the start (see cookiesFirst) run once, with them. args must end with
// the URL. Returns stdout, stderr, and the exec error from the final attempt.
func (d *Downloader) runYtDlpWithCookieRetry(args []string) (stdout bytes.Buffer, stderr bytes.Buffer, err error) {
	targetURL := args[len(args)-1]
	site := siteForURL(targetURL)

	if !d.cookiesFirst(site) {
		cmd := d.buildYtDlpCommandNoCookies(args...)
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err = cmd.Run()
		if err == nil || !d.hasCookiesFor(site) || stdout.Len() > 0 || !isAuthError(stderr.String()) {
			return
		}

		log.Printf("Auth-related error detected, retrying with cookies...")
		stdout.Reset()
		stderr.Reset()
	}

	cmd, done := d.ytDlpCommandWithCookies(args...)
	defer done()
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	if err != nil && stdout.Len() == 0 {
		notifyIfCookieProblem(d.config, stderr.String(), targetURL)
	}
	return
}

func addJitterSeconds(baseSeconds int, jitterPercent float64) int {
	if baseSeconds <= 0 {
		return 0
	}

	maxJitter := int(float64(baseSeconds) * jitterPercent)
	if maxJitter <= 0 {
		return baseSeconds
	}

	jitterMu.Lock()
	jitter := jitterRand.Intn(maxJitter + 1)
	jitterMu.Unlock()

	return baseSeconds + jitter
}

// GetChannelVideosFromRSS fetches recent videos from a channel using YouTube's public RSS feed
// This is much faster than yt-dlp but may miss videos in edge cases
// Returns VideoInfo for videos published after 'since' time
func (d *Downloader) GetChannelVideosFromRSS(channelID, channelURL string, since time.Time) ([]VideoInfo, error) {
	resolvedChannelID, err := resolveRSSChannelID(channelID, channelURL)
	if err != nil {
		return nil, fmt.Errorf("failed to extract channel ID: %v", err)
	}

	// Construct RSS feed URL
	rssURL := fmt.Sprintf("https://www.youtube.com/feeds/videos.xml?channel_id=%s", resolvedChannelID)

	// Fetch RSS feed with timeout
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "GET", rssURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %v", err)
	}

	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch RSS feed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("RSS feed returned status %d", resp.StatusCode)
	}

	// Parse RSS feed
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read RSS response: %v", err)
	}

	var feed RSSFeed
	if err := xml.Unmarshal(data, &feed); err != nil {
		return nil, fmt.Errorf("failed to parse RSS feed: %v", err)
	}

	// Convert RSS entries to VideoInfo
	var videos []VideoInfo
	for _, entry := range feed.Entries {
		isShort := isShortRSSEntry(entry)

		// Extract video ID from entry.ID which looks like "yt:video:VIDEO_ID"
		videoID := extractVideoIDFromRSSEntry(entry)
		if videoID == "" {
			continue
		}

		// Only include videos published after 'since' time
		publishedUTC := NormalizeToUTC(entry.Published)
		if publishedUTC.After(since) {
			videos = append(videos, VideoInfo{
				ID:          videoID,
				Title:       entry.Title,
				PublishTime: publishedUTC,
				IsShort:     isShort,
			})
		}
	}

	return videos, nil
}

func resolveRSSChannelID(channelID, channelURL string) (string, error) {
	if strings.HasPrefix(channelID, "UC") {
		return channelID, nil
	}

	// Backward compatibility for legacy entries where ID wasn't canonical.
	return extractChannelID(channelURL)
}

// extractChannelID attempts to extract the channel ID from various YouTube channel URL formats
func extractChannelID(channelURL string) (string, error) {
	// Try to match /channel/CHANNEL_ID format
	re := regexp.MustCompile(`/channel/([A-Za-z0-9_-]+)`)
	if matches := re.FindStringSubmatch(channelURL); len(matches) > 1 {
		return matches[1], nil
	}

	// Try to match /@HANDLE format (custom URL)
	re = regexp.MustCompile(`/@([A-Za-z0-9_-]+)/?$`)
	if matches := re.FindStringSubmatch(channelURL); len(matches) > 1 {
		// RSS doesn't work with custom handles; need to resolve to channel ID
		// For now, return error - could be enhanced with a separate API call
		return "", fmt.Errorf("custom channel handle not supported for RSS (use /channel/ID format)")
	}

	return "", fmt.Errorf("could not extract channel ID from URL: %s", channelURL)
}

// extractVideoIDFromRSSEntry extracts the video ID from an RSS entry
func extractVideoIDFromRSSEntry(entry RSSEntry) string {
	// First try the dedicated videoId field
	if entry.VideoID != "" {
		return entry.VideoID
	}

	// Fall back to parsing from ID field which looks like "yt:video:dQw4w9WgXcQ"
	if entry.ID != "" {
		parts := strings.Split(entry.ID, ":")
		if len(parts) >= 3 {
			return parts[len(parts)-1]
		}
	}

	return ""
}

func isShortRSSEntry(entry RSSEntry) bool {
	lowerID := strings.ToLower(strings.TrimSpace(entry.ID))
	if strings.HasPrefix(lowerID, "yt:shorts:") {
		return true
	}

	for _, link := range entry.Links {
		if isShortYouTubeURL(link.Href) {
			return true
		}
	}

	return false
}

func isShortYouTubeURL(rawURL string) bool {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return false
	}

	parsed, err := url.Parse(trimmed)
	if err != nil {
		return false
	}

	host := strings.ToLower(parsed.Host)
	host = strings.TrimPrefix(host, "www.")
	if host != "youtube.com" && host != "m.youtube.com" {
		return false
	}

	path := strings.ToLower(strings.TrimSpace(parsed.Path))
	return strings.HasPrefix(path, "/shorts/")
}

// GetVideoInfoLite retrieves basic metadata via YouTube oEmbed without invoking yt-dlp.
// This is preferred for title/uploader lookup when possible.
func (d *Downloader) GetVideoInfoLite(videoURL string) (*VideoInfo, error) {
	normalizedURL := normalizeChannelVideoURL(videoURL)
	oembedURL := "https://www.youtube.com/oembed?format=json&url=" + url.QueryEscape(normalizedURL)

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, oembedURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create oembed request: %v", err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch oembed metadata: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("oembed returned status %d", resp.StatusCode)
	}

	var payload struct {
		Title      string `json:"title"`
		AuthorName string `json:"author_name"`
		AuthorURL  string `json:"author_url"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("failed to decode oembed metadata: %v", err)
	}

	info := &VideoInfo{
		ID:       extractYouTubeVideoID(videoURL),
		Title:    strings.TrimSpace(payload.Title),
		Uploader: strings.TrimSpace(payload.AuthorName),
	}

	if uploaderID := extractChannelIDFromAuthorURL(payload.AuthorURL); uploaderID != "" {
		info.UploaderID = uploaderID
	}

	if info.Title == "" {
		return nil, fmt.Errorf("oembed response missing title")
	}

	return info, nil
}

func extractChannelIDFromAuthorURL(authorURL string) string {
	trimmed := strings.TrimSpace(authorURL)
	if trimmed == "" {
		return ""
	}

	parsed, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}

	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if len(parts) >= 2 && parts[0] == "channel" {
		return strings.TrimSpace(parts[1])
	}
	if len(parts) >= 1 && strings.HasPrefix(parts[0], "@") {
		return strings.TrimSpace(parts[0])
	}

	return ""
}

// GetVideoInfo retrieves metadata for a specific video
func (d *Downloader) GetVideoInfo(videoURL string) (*VideoInfo, error) {
	stdout, stderr, err := d.runYtDlpWithCookieRetry([]string{"--dump-json", videoURL})
	if err != nil {
		return nil, fmt.Errorf("yt-dlp failed: %v, stderr: %s", err, stderr.String())
	}

	var info VideoInfo
	if err := json.Unmarshal(stdout.Bytes(), &info); err != nil {
		return nil, fmt.Errorf("failed to parse video info: %v", err)
	}

	// Parse upload date in UTC for consistent retention comparisons.
	if info.UploadDate != "" {
		t, err := ParseYouTubeUploadDateUTC(info.UploadDate)
		if err == nil {
			info.PublishTime = t
		}
	}

	return &info, nil
}

// ResolveChannelID resolves a YouTube channel URL to a canonical channel ID (UC...)
// using yt-dlp metadata, falling back to URL extraction if needed.
func (d *Downloader) ResolveChannelID(channelURL string) (string, error) {
	stdout, stderr, err := d.runYtDlpWithCookieRetry([]string{
		"--dump-single-json",
		"--skip-download",
		"--playlist-end", "1",
		channelURL,
	})
	if err != nil {
		return "", fmt.Errorf("yt-dlp failed resolving channel id: %v, stderr: %s", err, stderr.String())
	}

	var info VideoInfo
	if err := json.Unmarshal(stdout.Bytes(), &info); err != nil {
		return "", fmt.Errorf("failed to parse yt-dlp channel info: %v", err)
	}

	if strings.HasPrefix(info.ChannelID, "UC") {
		return info.ChannelID, nil
	}

	if strings.HasPrefix(info.UploaderID, "UC") {
		return info.UploaderID, nil
	}

	if extracted, err := extractChannelID(channelURL); err == nil {
		return extracted, nil
	}

	return "", fmt.Errorf("could not resolve canonical channel id from url: %s", channelURL)
}

// buildFormatString constructs a yt-dlp format string based on desired quality and format.
// quality can be "best", a specific height like "720", "480", "360", or empty (falls back to
// the global config default). format can be "mp4", "webm", "mkv", or empty (falls back to the
// global config default).
//
// For mp4, H.264 video and AAC audio are preferred: yt-dlp otherwise ranks AV1/VP9 and Opus
// highest and muxes them into the .mp4, which many players and media-server clients can't
// play directly. Falls back to the best available streams when a video has no H.264/AAC.
func (d *Downloader) buildFormatString(quality, format string) string {
	quality = strings.TrimSpace(quality)
	format = strings.TrimSpace(format)

	if quality == "" {
		d.config.RLock()
		quality = strings.TrimSpace(d.config.DefaultVideoQuality)
		d.config.RUnlock()
	}
	if format == "" {
		d.config.RLock()
		format = strings.TrimSpace(d.config.DefaultVideoFormat)
		d.config.RUnlock()
	}

	height := ""
	if quality != "" && quality != "best" {
		height = "[height<=" + quality + "]"
	}

	general := "bestvideo" + height + "+bestaudio/best"
	if height != "" {
		// Patreon's own videos only come with picture and sound combined, which bestvideo
		// doesn't match. The last resort is for videos with nothing this small.
		general = "bestvideo" + height + "+bestaudio/best" + height + "/best"
	}
	if !strings.EqualFold(format, "mp4") {
		return general
	}

	h264 := "bestvideo" + height + "[vcodec^=avc1]"
	return h264 + "+bestaudio[acodec^=mp4a]/" + h264 + "+bestaudio/" + general
}

// DownloadVideo downloads a video to the specified directory.
// expectedVideoID should be provided when known so we can reliably detect whether
// a file was actually created. If empty, metadata ID is used when available.
// enforceMinDuration, when true, adds a duration>=120 match-filter so videos under
// 2 minutes are skipped for auto-downloads; pass false for manual downloads.
func (d *Downloader) DownloadVideo(videoURL, expectedVideoID, channelName, quality, format string, downloadShorts bool, enforceMinDuration bool) (*DownloadResult, error) {
	return d.DownloadVideoWithOptions(videoURL, expectedVideoID, channelName, quality, format, downloadShorts, enforceMinDuration, DownloadOptions{})
}

// DownloadOptions are per-download extras on top of an entry's quality and format.
type DownloadOptions struct {
	// OnProgress, when set, receives live progress parsed from yt-dlp's output. It may
	// be called from several goroutines at once.
	OnProgress func(DownloadProgress)
}

// sponsorBlockMarkCategories are the SponsorBlock categories marked as chapters on every
// download (the video itself is never cut). The
// highlight point and community chapter titles are left out: they aren't segments to
// skip and would only clutter the chapter list.
const sponsorBlockMarkCategories = "all,-poi_highlight,-chapter"

// subtitleArgs returns the yt-dlp flags that save subtitle files for cfg, or nil when
// subtitles are off. Whatever format YouTube serves is converted to SubRip, the most
// widely supported text format, so media servers such as Jellyfin can show it on any
// client without transcoding. Files keep yt-dlp's "<name>.<lang>.srt" naming, which
// Jellyfin picks up automatically.
func subtitleArgs(cfg SubtitlesConfig) []string {
	if !cfg.Enabled {
		return nil
	}
	langs := strings.TrimSpace(cfg.Languages)
	if langs == "" {
		langs = "en"
	}
	args := []string{"--write-subs"}
	if cfg.AutoGenerated {
		args = append(args, "--write-auto-subs")
	}
	return append(args, "--sub-langs", langs, "--sub-format", "srt/vtt/best", "--convert-subs", "srt")
}

// isSubtitleFailure reports a yt-dlp error caused by the subtitle download (for
// example YouTube rate-limiting caption requests), which yt-dlp treats as fatal.
func isSubtitleFailure(stderr string) bool {
	return strings.Contains(strings.ToLower(stderr), "unable to download video subtitles")
}

// isSponsorBlockFailure reports a yt-dlp error caused by the SponsorBlock API being
// unreachable, which yt-dlp treats as fatal.
func isSponsorBlockFailure(stderr string) bool {
	return strings.Contains(strings.ToLower(stderr), "sponsorblock api")
}

// lineContaining returns the last line of output that contains substr (ignoring case),
// so logs show the relevant yt-dlp error rather than an unrelated warning before it.
func lineContaining(output, substr string) string {
	lines := strings.Split(output, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.Contains(strings.ToLower(lines[i]), strings.ToLower(substr)) {
			return strings.TrimSpace(lines[i])
		}
	}
	return firstLines(output, 1, 300)
}

// DownloadVideoWithOptions is DownloadVideo with per-download extras.
func (d *Downloader) DownloadVideoWithOptions(videoURL, expectedVideoID, channelName, quality, format string, downloadShorts bool, enforceMinDuration bool, opts DownloadOptions) (*DownloadResult, error) {
	result := &DownloadResult{}

	// Compute channel directory path (but don't create yet)
	channelDir := filepath.Join(d.config.DownloadDir, sanitizeFilename(channelName))

	videoID := strings.TrimSpace(expectedVideoID)
	result.VideoID = videoID

	// yt-dlp's own ID for a Patreon video is a bare number, or another site's ID for an
	// embed, so ytdm's goes into the file name and output instead.
	fromPatreon := storage.SourceForID(videoID) == sitePatreon

	beforeCount := -1
	if videoID != "" {
		beforeCount = d.countVideoFiles(channelDir, videoID)
	}
	// Only files this download creates get the episode-style names below; anything
	// already on disk keeps its name.
	existingFiles := listFileNames(channelDir)

	// Build format string based on desired quality and format
	formatStr := d.buildFormatString(quality, format)

	matchFilter := "!is_live"
	if !downloadShorts {
		matchFilter += " & webpage_url!*=/shorts/"
	}
	if enforceMinDuration {
		if fromPatreon {
			matchFilter += " & duration>=?120" // uploaded files may not say how long they are
		} else {
			matchFilter += " & duration>=120"
		}
	}

	outputPattern := d.config.FileNamePattern
	printedIDField := "%(id)s"
	if fromPatreon {
		outputPattern = outputPatternForID(outputPattern, videoID)
		printedIDField = videoID
	}

	// Build yt-dlp command for download
	cmdArgs := []string{
		"-o", filepath.Join(channelDir, outputPattern),
		"--no-playlist",
		"-f", formatStr,
	}
	if fromPatreon {
		cmdArgs = append(cmdArgs, "--playlist-items", strconv.Itoa(max(patreonItem(videoID), 1)))
	}

	// --merge-output-format controls the container when muxing separate streams.
	// Fall back to the global config default so the output format is consistent.
	normalizedFormat := strings.TrimSpace(format)
	if normalizedFormat == "" {
		d.config.RLock()
		normalizedFormat = strings.TrimSpace(d.config.DefaultVideoFormat)
		d.config.RUnlock()
	}
	if normalizedFormat == "" {
		normalizedFormat = "mp4"
	}
	cmdArgs = append(cmdArgs, "--merge-output-format", normalizedFormat)

	cmdArgs = append(cmdArgs,
		"--match-filters", matchFilter,
		"--embed-chapters",
		"--add-metadata",
		"--write-info-json",
		"--write-thumbnail",
		"--convert-thumbnails", "jpg",
	)
	if opts.OnProgress != nil {
		cmdArgs = append(cmdArgs, progressTemplateArgs()...)
	}

	d.config.RLock()
	subsArgs := subtitleArgs(d.config.Subtitles)
	d.config.RUnlock()

	// Subtitles and SponsorBlock chapters are extras: when one of them is what made
	// yt-dlp fail, the download is retried without it rather than lost.
	withSubs := len(subsArgs) > 0
	withSponsorBlock := !fromPatreon // SponsorBlock only covers YouTube
	argsFor := func() []string {
		args := append([]string{}, cmdArgs...)
		if withSubs {
			args = append(args, subsArgs...)
		}
		if withSponsorBlock {
			args = append(args, "--sponsorblock-mark", sponsorBlockMarkCategories)
		}
		return append(args, "--print", "after_move:"+printedIDField+"\t%(title)s", videoURL)
	}

	// Try without cookies first (unless the site needs them from the start); on auth
	// errors retry with cookies if configured
	site := siteForURL(videoURL)
	hasCookies := d.hasCookiesFor(site)
	var runErr error
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	usedCookies := false
	tryDownload := func(withCookies bool) {
		stdout.Reset()
		stderr.Reset()
		usedCookies = withCookies
		var cmd *exec.Cmd
		if withCookies {
			var done func()
			cmd, done = d.ytDlpCommandWithCookies(argsFor()...)
			defer done()
		} else {
			cmd = d.buildYtDlpCommandNoCookies(argsFor()...)
		}
		if opts.OnProgress != nil {
			outW := &lineSplitWriter{buf: &stdout, prefix: progressLinePrefix, onLine: func(line string) {
				if p, ok := parseProgressLine(line); ok {
					opts.OnProgress(p)
				}
			}}
			errW := &lineSplitWriter{buf: &stderr, prefix: postprocessLinePrefix, onLine: func(line string) {
				if p, ok := parsePostprocessLine(line); ok {
					opts.OnProgress(p)
				}
			}}
			cmd.Stdout = outW
			cmd.Stderr = errW
			runErr = cmd.Run()
			outW.Flush()
			errW.Flush()
			return
		}
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		runErr = cmd.Run()
	}

	tryDownload(d.cookiesFirst(site))
	if runErr != nil {
		errOutput := strings.TrimSpace(stderr.String())

		if hasCookies && !usedCookies && isAuthError(errOutput) {
			log.Printf("Auth error on download, retrying with cookies...")
			tryDownload(true)
			errOutput = strings.TrimSpace(stderr.String())
		}

		if runErr != nil && ((withSubs && isSubtitleFailure(errOutput)) || (withSponsorBlock && isSponsorBlockFailure(errOutput))) {
			if withSubs && isSubtitleFailure(errOutput) {
				log.Printf("Subtitle download failed for %s, retrying without subtitles: %s", videoURL, lineContaining(errOutput, "subtitles"))
				withSubs = false
			}
			if withSponsorBlock && isSponsorBlockFailure(errOutput) {
				log.Printf("SponsorBlock lookup failed for %s, retrying without SponsorBlock chapters: %s", videoURL, lineContaining(errOutput, "sponsorblock api"))
				withSponsorBlock = false
			}
			tryDownload(usedCookies)
			errOutput = strings.TrimSpace(stderr.String())
			if runErr != nil && !usedCookies && hasCookies && isAuthError(errOutput) {
				tryDownload(true)
				errOutput = strings.TrimSpace(stderr.String())
			}
		}

		if runErr != nil {
			if isSkippableYtDlpOutput(errOutput) {
				reason := extractSkipReason(errOutput)
				result.Skipped = true
				result.SkipReason = reason
				if enforceMinDuration {
					combined := strings.ToLower(errOutput + " " + stdout.String())
					if strings.Contains(combined, "duration") && strings.Contains(combined, "filter") {
						result.IsTooShort = true
					}
				}
				return result, nil
			}
			notifyIfCookieProblem(d.config, errOutput, videoURL)
			return result, fmt.Errorf("yt-dlp download failed: %v, stderr: %s", runErr, errOutput)
		}
	}

	printedID, printedTitle := parseDownloadedVideoInfo(stdout.String())
	if printedID != "" {
		result.VideoID = printedID
		if videoID == "" {
			videoID = printedID
		}
	}
	if printedTitle != "" {
		result.VideoTitle = patreonTitle(printedTitle, videoID)
	}

	if videoID != "" {
		afterCount := d.countVideoFiles(channelDir, videoID)
		if beforeCount >= 0 && afterCount <= beforeCount {
			reason := extractSkipReason(strings.TrimSpace(stderr.String()))
			if reason == "" {
				reason = "no downloadable file was produced"
			}
			result.Skipped = true
			result.SkipReason = reason
			// With --quiet, yt-dlp writes match-filter rejections to stdout via
			// to_stdout(); some versions may use stderr instead. Check both so
			// callers can always clean up shorts that reach the download stage.
			if !downloadShorts && (strings.Contains(stdout.String(), "/shorts/") || strings.Contains(stderr.String(), "/shorts/")) {
				result.IsShort = true
			}
			if enforceMinDuration && !result.IsShort {
				combined := strings.ToLower(stdout.String() + " " + strings.TrimSpace(stderr.String()))
				if strings.Contains(combined, "duration") && strings.Contains(combined, "filter") {
					result.IsTooShort = true
				}
			}
			return result, nil
		}
	}

	log.Printf("Successfully downloaded video: %s", videoURL)
	result.Downloaded = true

	normalizeID := result.VideoID
	if normalizeID == "" {
		normalizeID = videoID
	}
	if normalizeID != "" {
		d.nameDownloadedFiles(channelDir, normalizeID, existingFiles)
	}

	if result.VideoID != "" {
		if metadata, metaErr := d.loadMetadataFromInfoJSON(channelDir, result.VideoID); metaErr != nil {
			log.Printf("Warning: failed to load info json for NFO (%s): %v", result.VideoID, metaErr)
		} else {
			result.ChannelIcon = metadata.ChannelIcon
			result.ThumbnailURL = metadata.Thumbnail
			result.Duration = metadata.Duration
			result.ChannelURL = metadata.ChannelURL
			if withSponsorBlock {
				// yt-dlp adds the SponsorBlock chapters to the file after writing the
				// .info.json, so read the final chapter list back from the file.
				if chapters, err := readEmbeddedChapters(findVideoFileForID(channelDir, result.VideoID)); err == nil && len(chapters) > 0 {
					metadata.Chapters = chapters
				} else if err != nil {
					log.Printf("Warning: could not read chapters from %s: %v", result.VideoID, err)
				}
			}
			if err := d.generateNFOFile(channelDir, metadata); err != nil {
				log.Printf("Warning: failed to generate NFO file: %v", err)
			}
		}
		result.ThumbnailPath = d.findLocalThumbnailForVideo(channelDir, result.VideoID)
	}

	return result, nil
}

// nameDownloadedFiles renames a fresh download's files to the episode-style scheme
// (see episodeVideoFilenameStem). If the upload date can't be read from the info.json,
// it falls back to the legacy date-prefixed normalization.
func (d *Downloader) nameDownloadedFiles(channelDir, videoID string, existing map[string]bool) {
	if metadata, err := d.loadMetadataFromInfoJSON(channelDir, videoID); err == nil {
		if stem, ok := episodeVideoFilenameStem(metadata); ok {
			if err := renameNewDownloadFiles(channelDir, videoID, stem, existing); err != nil {
				log.Printf("Warning: failed to name downloaded files for %s: %v", videoID, err)
			}
			return
		}
	}

	if err := d.normalizeDownloadedFilenames(channelDir, videoID); err != nil {
		log.Printf("Warning: failed to normalize downloaded filenames for %s: %v", videoID, err)
	}
}

func parseDownloadedVideoInfo(output string) (string, string) {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}

		parts := strings.SplitN(line, "\t", 2)
		id := strings.TrimSpace(parts[0])
		title := ""
		if len(parts) > 1 {
			title = strings.TrimSpace(parts[1])
		}

		if id != "" {
			return id, title
		}
	}

	return "", ""
}

func (d *Downloader) loadMetadataFromInfoJSON(channelDir, videoID string) (*VideoMetadata, error) {
	if videoID == "" {
		return nil, fmt.Errorf("empty video id")
	}

	files := videoFilesWithSuffix(channelDir, videoID, ".info.json")
	if len(files) == 0 {
		return nil, fmt.Errorf("no info json file found for %s", videoID)
	}

	data, err := os.ReadFile(files[0])
	if err != nil {
		return nil, fmt.Errorf("failed to read info json: %v", err)
	}

	var raw map[string]interface{}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("failed to parse info json: %v", err)
	}

	metadata := &VideoMetadata{
		ID:          videoID,
		Title:       getStringField(raw, "title"),
		Description: getStringField(raw, "description"),
		Uploader:    getStringField(raw, "uploader"),
		ChannelURL:  getStringField(raw, "channel_url"),
		ChannelIcon: getStringField(raw, "channel_thumbnail"),
	}

	if uploadDate, ok := raw["upload_date"].(string); ok && len(uploadDate) >= 8 {
		metadata.UploadDate = uploadDate[:4] + "-" + uploadDate[4:6] + "-" + uploadDate[6:8]
	}

	if duration, ok := raw["duration"].(float64); ok {
		metadata.Duration = int(duration)
	}

	for _, key := range []string{"timestamp", "release_timestamp"} {
		if ts, ok := raw[key].(float64); ok && ts > 0 {
			metadata.Timestamp = time.Unix(int64(ts), 0).UTC()
			break
		}
	}

	if thumbnail, ok := raw["thumbnail"].(string); ok {
		metadata.Thumbnail = strings.TrimSpace(thumbnail)
	}

	metadata.Chapters = extractVideoChapters(raw)

	if metadata.UploadDate == "" {
		metadata.UploadDate = time.Now().Format("2006-01-02")
	}
	if metadata.Title == "" {
		metadata.Title = videoID
	}
	if n := patreonItem(videoID); n > 0 {
		// A post's videos share its title and time; a second apart keeps their episode
		// numbers distinct.
		metadata.Title = patreonTitle(metadata.Title, videoID)
		if !metadata.Timestamp.IsZero() {
			metadata.Timestamp = metadata.Timestamp.Add(time.Duration(n-1) * time.Second)
		}
	}
	if metadata.Uploader == "" {
		metadata.Uploader = "unknown"
	}

	return metadata, nil
}

// GetChannelThumbnailFromInfoJSON scans a channel directory for info.json files and returns
// the first channel_thumbnail URL found.
func (d *Downloader) GetChannelThumbnailFromInfoJSON(channelDir string) string {
	entries, err := os.ReadDir(channelDir)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".info.json") {
			continue
		}
		data, readErr := os.ReadFile(filepath.Join(channelDir, entry.Name()))
		if readErr != nil {
			continue
		}
		var raw map[string]interface{}
		if json.Unmarshal(data, &raw) != nil {
			continue
		}
		if icon := getStringField(raw, "channel_thumbnail"); icon != "" {
			return icon
		}
	}
	return ""
}

// GetChannelThumbnailForChannel resolves the channel directory from the channel name and
// delegates to GetChannelThumbnailFromInfoJSON.
func (d *Downloader) GetChannelThumbnailForChannel(channelName string) string {
	channelDir := filepath.Join(d.config.DownloadDir, sanitizeFilename(channelName))
	return d.GetChannelThumbnailFromInfoJSON(channelDir)
}

func (d *Downloader) countVideoFiles(channelDir, videoID string) int {
	if videoID == "" {
		return 0
	}

	entries, err := os.ReadDir(channelDir)
	if err != nil {
		return 0
	}

	count := 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if storage.FileNameHasVideoID(name, videoID) && !isSidecarFile(name) {
			count++
		}
	}

	return count
}

// isSidecarFile reports files that accompany a video (metadata, thumbnails) rather
// than being the media itself.
func isSidecarFile(name string) bool {
	lowerName := strings.ToLower(name)
	for _, suffix := range append([]string{".nfo", ".info.json", ".jpg", ".jpeg", ".png", ".webp"}, subtitleExtensions...) {
		if strings.HasSuffix(lowerName, suffix) {
			return true
		}
	}
	return false
}

// videoFilesWithSuffix returns the paths of a video's files with the given name ending, in
// name order.
func videoFilesWithSuffix(channelDir, videoID, suffix string) []string {
	var paths []string
	for name := range listFileNames(channelDir) {
		if strings.HasSuffix(name, suffix) && storage.FileNameHasVideoID(name, videoID) {
			paths = append(paths, filepath.Join(channelDir, name))
		}
	}
	sort.Strings(paths)
	return paths
}

// findVideoFileForID returns the path of videoID's media file in channelDir, preferring
// an episode-style name when an older copy with a legacy name also exists.
func findVideoFileForID(channelDir, videoID string) string {
	var names []string
	for name := range listFileNames(channelDir) {
		names = append(names, name)
	}
	sort.Strings(names)
	if name := mainVideoFile(names, videoID); name != "" {
		return filepath.Join(channelDir, name)
	}
	return ""
}

// mainVideoFile picks a video's media file from sorted names, or returns "".
func mainVideoFile(names []string, videoID string) string {
	legacy := ""
	for _, name := range names {
		if !storage.FileNameHasVideoID(name, videoID) || isSidecarFile(name) || strings.HasSuffix(name, ".part") {
			continue
		}
		if _, _, ok := parseEpisodeFilename(name); ok {
			return name
		}
		if legacy == "" {
			legacy = name
		}
	}
	return legacy
}

func (d *Downloader) deleteInfoJSONFilesForVideo(channelDir, videoID string) error {
	if videoID == "" {
		return fmt.Errorf("empty video id")
	}

	var firstErr error
	for _, file := range videoFilesWithSuffix(channelDir, videoID, ".info.json") {
		if rmErr := os.Remove(file); rmErr != nil {
			if firstErr == nil {
				firstErr = rmErr
			}
			continue
		}
		log.Printf("Deleted metadata JSON: %s", file)
	}

	return firstErr
}

// MigrateUnknownVideos relocates files from the legacy "unknown" folder into
// channel-named folders using uploader metadata from existing info.json files.
func (d *Downloader) MigrateUnknownVideos() (migratedVideos int, movedFiles int, errors []string) {
	unknownDir := filepath.Join(d.config.DownloadDir, sanitizeFilename("unknown"))
	if stat, err := os.Stat(unknownDir); err != nil || !stat.IsDir() {
		return 0, 0, nil
	}

	infoFiles, err := filepath.Glob(filepath.Join(unknownDir, "*.info.json"))
	if err != nil {
		return 0, 0, []string{fmt.Sprintf("failed to list info json files in %s: %v", unknownDir, err)}
	}

	processedVideoIDs := map[string]struct{}{}
	for _, infoPath := range infoFiles {
		meta, metaErr := d.loadVideoMetadataFromInfoJSONFile(infoPath)
		if metaErr != nil {
			errors = append(errors, fmt.Sprintf("failed reading %s: %v", infoPath, metaErr))
			continue
		}

		videoID := strings.TrimSpace(meta.ID)
		if videoID == "" {
			errors = append(errors, fmt.Sprintf("missing video id in %s", infoPath))
			continue
		}

		if _, seen := processedVideoIDs[videoID]; seen {
			continue
		}
		processedVideoIDs[videoID] = struct{}{}

		channelName := strings.TrimSpace(meta.Uploader)
		if channelName == "" || strings.EqualFold(channelName, "unknown") {
			errors = append(errors, fmt.Sprintf("missing uploader metadata for video %s in %s", videoID, infoPath))
			continue
		}

		targetDir := filepath.Join(d.config.DownloadDir, sanitizeFilename(channelName))
		if targetDir == unknownDir {
			continue
		}

		if mkErr := os.MkdirAll(targetDir, 0755); mkErr != nil {
			errors = append(errors, fmt.Sprintf("failed to create target dir %s for %s: %v", targetDir, videoID, mkErr))
			continue
		}

		movedForVideo, moveErr := moveFilesForVideoID(unknownDir, targetDir, videoID)
		if moveErr != nil {
			errors = append(errors, fmt.Sprintf("failed moving files for %s: %v", videoID, moveErr))
			continue
		}

		if movedForVideo > 0 {
			migratedVideos++
			movedFiles += movedForVideo
		}
	}

	return migratedVideos, movedFiles, errors
}

func (d *Downloader) loadVideoMetadataFromInfoJSONFile(infoPath string) (*VideoMetadata, error) {
	data, err := os.ReadFile(infoPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read info json: %v", err)
	}

	var raw map[string]interface{}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("failed to parse info json: %v", err)
	}

	metadata := &VideoMetadata{
		ID:          getStringField(raw, "id"),
		Title:       getStringField(raw, "title"),
		Description: getStringField(raw, "description"),
		Uploader:    getStringField(raw, "uploader"),
		ChannelURL:  getStringField(raw, "channel_url"),
		ChannelIcon: getStringField(raw, "channel_thumbnail"),
	}

	if metadata.Uploader == "" {
		metadata.Uploader = getStringField(raw, "channel")
	}
	if metadata.Uploader == "" {
		metadata.Uploader = getStringField(raw, "uploader_id")
	}

	if uploadDate, ok := raw["upload_date"].(string); ok && len(uploadDate) >= 8 {
		metadata.UploadDate = uploadDate[:4] + "-" + uploadDate[4:6] + "-" + uploadDate[6:8]
	}

	if duration, ok := raw["duration"].(float64); ok {
		metadata.Duration = int(duration)
	}

	if thumbnail, ok := raw["thumbnail"].(string); ok {
		metadata.Thumbnail = strings.TrimSpace(thumbnail)
	}

	metadata.Chapters = extractVideoChapters(raw)

	return metadata, nil
}

func moveFilesForVideoID(fromDir, toDir, videoID string) (int, error) {
	if strings.TrimSpace(videoID) == "" {
		return 0, fmt.Errorf("empty video id")
	}

	entries, err := os.ReadDir(fromDir)
	if err != nil {
		return 0, err
	}

	moved := 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !storage.FileNameHasVideoID(name, videoID) {
			continue
		}

		src := filepath.Join(fromDir, name)
		dst := filepath.Join(toDir, name)

		if _, statErr := os.Stat(dst); statErr == nil {
			return moved, fmt.Errorf("destination already exists: %s", dst)
		}

		if err := os.Rename(src, dst); err != nil {
			return moved, err
		}
		moved++
	}

	return moved, nil
}

func getStringField(raw map[string]interface{}, key string) string {
	val, ok := raw[key]
	if !ok || val == nil {
		return ""
	}

	if s, ok := val.(string); ok {
		return strings.TrimSpace(s)
	}

	str := strings.TrimSpace(fmt.Sprintf("%v", val))
	if str == "<nil>" {
		return ""
	}

	return str
}

func extractVideoChapters(raw map[string]interface{}) []VideoChapter {
	chaptersRaw, ok := raw["chapters"].([]interface{})
	if !ok || len(chaptersRaw) == 0 {
		return nil
	}

	chapters := make([]VideoChapter, 0, len(chaptersRaw))
	for _, entry := range chaptersRaw {
		chapterMap, ok := entry.(map[string]interface{})
		if !ok {
			continue
		}

		title := getStringField(chapterMap, "title")
		if title == "" {
			title = "Chapter"
		}

		var startTime float64
		if start, ok := chapterMap["start_time"].(float64); ok {
			startTime = start
		}

		var endTime float64
		if end, ok := chapterMap["end_time"].(float64); ok {
			endTime = end
		}

		chapters = append(chapters, VideoChapter{
			Title:     title,
			StartTime: startTime,
			EndTime:   endTime,
		})
	}

	if len(chapters) == 0 {
		return nil
	}

	return chapters
}

func isSkippableYtDlpOutput(output string) bool {
	if output == "" {
		return false
	}

	lower := strings.ToLower(output)
	skippableSignals := []string{
		"does not pass filter",
		"video unavailable",
		"this video is unavailable",
		"private video",
		"members-only",
		"requested format is not available",
		"no video formats found",
		strings.ToLower(patreonNoAccess),
		strings.ToLower(patreonNoMedia),
	}

	for _, sig := range skippableSignals {
		if strings.Contains(lower, sig) {
			return true
		}
	}

	return false
}

func extractSkipReason(output string) string {
	trimmed := strings.TrimSpace(output)
	if trimmed == "" {
		return "filtered out or unavailable"
	}

	lines := strings.Split(trimmed, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		if strings.Contains(lower, "does not pass filter") ||
			strings.Contains(lower, "unavailable") ||
			strings.Contains(lower, "private") ||
			strings.Contains(lower, "members-only") ||
			strings.Contains(lower, "no video formats") ||
			strings.Contains(lower, "requested format") {
			return line
		}
	}

	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" && !strings.HasPrefix(line, "WARNING:") {
			return line
		}
	}

	return "filtered out or unavailable"
}

// CleanOldVideosForChannel removes channel videos whose download age exceeds
// retention days.
func (d *Downloader) CleanOldVideosForChannel(channelName, channelID string, retentionDays int, cutoffDate time.Time, store *storage.Storage) error {
	if retentionDays <= 0 {
		return nil
	}

	_ = cutoffDate // Channel cutoff affects download eligibility, not pruning.

	channelDir := filepath.Join(d.config.DownloadDir, sanitizeFilename(channelName))
	if _, err := os.Stat(channelDir); os.IsNotExist(err) {
		return nil // Channel directory doesn't exist yet
	}

	cutoffTime := RetentionCutoff(time.Now(), retentionDays)

	// Get the channel's downloaded videos to check against. Look it up directly rather
	// than scanning store.GetChannels(), which reconstructs every channel's full
	// downloaded/feed/pruned video lists -- expensive under SQLite, and run here once per
	// channel on every check cycle.
	ch, ok := store.GetChannel(channelID)
	if !ok {
		return nil // Channel not found
	}
	channelData := &ch

	trackedVideos := channelData.DownloadedVideos

	// First pass: collect all on-disk files grouped by video ID for each video that is
	// past retention. Processing them as a group ensures we only move a video to the
	// pruned list once ALL of its files (mp4, info.json, thumbnail, …) are gone — not
	// after the first file alphabetically is deleted.
	type pendingVideo struct {
		tracked storage.DownloadedVideo
		paths   []string
	}
	pending := map[string]*pendingVideo{}

	walkErr := filepath.Walk(channelDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info == nil || info.IsDir() {
			return nil
		}
		baseName := filepath.Base(path)
		trackedVideo, tracked := findTrackedVideo(baseName, trackedVideos)
		if !tracked || trackedVideo.DisablePruning {
			return nil
		}
		if trackedVideo.DownloadDate.IsZero() || !trackedVideo.DownloadDate.Before(cutoffTime) {
			return nil
		}
		if _, ok := pending[trackedVideo.ID]; !ok {
			pending[trackedVideo.ID] = &pendingVideo{tracked: trackedVideo}
		}
		pending[trackedVideo.ID].paths = append(pending[trackedVideo.ID].paths, path)
		return nil
	})
	if walkErr != nil {
		return walkErr
	}

	// Second pass: delete every file for each expired video. Only move the video to the
	// pruned list when ALL of its files were successfully removed — if any deletion fails
	// the entry stays in DownloadedVideos so future cycles can retry.
	for videoID, pv := range pending {
		allDeleted := true
		for _, path := range pv.paths {
			if err := os.Remove(path); err != nil {
				logScopef("channel", channelID, channelName, "Failed to prune file %s: %v", path, err)
				allDeleted = false
			} else {
				logScopef("channel", channelID, channelName, "Pruned video file %s (reason: retention, download_date: %s)", path, pv.tracked.DownloadDate)
			}
		}
		if allDeleted {
			if err := store.RemoveDownloadedVideo(channelID, videoID); err != nil {
				logScopef("channel", channelID, channelName, "Failed to move pruned video %s to pruned list: %v", videoID, err)
			}
		}
	}

	return nil
}

// CleanOldVideosForVideo removes standalone video files outside retention and
// reports whether the video entry should be removed permanently.
func (d *Downloader) CleanOldVideosForVideo(_ string, videoID string, retentionDays int, store *storage.Storage) (bool, error) {
	if retentionDays <= 0 {
		return false, nil
	}

	cutoffTime := RetentionCutoff(time.Now(), retentionDays)

	// Get the video entry to check its downloaded videos
	videos := store.GetVideos()
	var videoEntry *storage.Video
	for i := range videos {
		if videos[i].ID == videoID {
			videoEntry = &videos[i]
			break
		}
	}

	if videoEntry == nil {
		return false, nil // Video entry not found
	}

	entryShouldBeRemoved := false

	trackedVideos := videoEntry.DownloadedVideos

	// Then, delete old tracked files from disk
	err := filepath.Walk(d.config.DownloadDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil // Skip files with errors
		}

		// Skip directories
		if info.IsDir() {
			return nil
		}

		baseName := filepath.Base(path)
		trackedVideo, tracked := findTrackedVideo(baseName, trackedVideos)
		if !tracked || trackedVideo.DownloadDate.IsZero() {
			return nil
		}

		if trackedVideo.DisablePruning {
			return nil
		}

		if trackedVideo.DownloadDate.Before(cutoffTime) {
			if removeErr := os.Remove(path); removeErr != nil {
				log.Printf("Failed to remove %s: %v", path, removeErr)
			} else {
				entryShouldBeRemoved = true
				log.Printf("Pruned video file: %s (download date: %s)", path, trackedVideo.DownloadDate)
				// Check if parent directory is now empty and remove it
				parentDir := filepath.Dir(path)
				if parentDir != d.config.DownloadDir {
					if entries, readErr := os.ReadDir(parentDir); readErr == nil && len(entries) == 0 {
						log.Printf("Removing empty directory: %s", parentDir)
						if rmErr := os.Remove(parentDir); rmErr != nil {
							log.Printf("Failed to remove empty directory %s: %v", parentDir, rmErr)
						}
					}
				}
			}
		}

		return nil
	})

	if err != nil {
		return false, err
	}

	return entryShouldBeRemoved, nil
}

func findTrackedVideo(baseName string, videos []storage.DownloadedVideo) (storage.DownloadedVideo, bool) {
	for _, vid := range videos {
		if storage.FileNameHasVideoID(baseName, vid.ID) {
			return vid, true
		}
	}

	return storage.DownloadedVideo{}, false
}

// RemoveChannelResources deletes all downloaded files/resources for a channel.
// It removes the channel directory and any tracked files that may exist elsewhere.
func (d *Downloader) RemoveChannelResources(channel storage.Channel) error {
	var firstErr error

	channelDir := filepath.Join(d.config.DownloadDir, sanitizeFilename(channel.Name))
	if err := os.RemoveAll(channelDir); err != nil {
		firstErr = err
	}

	trackedIDs := map[string]struct{}{}
	for _, vid := range channel.DownloadedVideos {
		if vid.ID != "" {
			trackedIDs[vid.ID] = struct{}{}
		}
	}

	if len(trackedIDs) == 0 {
		return firstErr
	}

	_ = filepath.Walk(d.config.DownloadDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info == nil || info.IsDir() {
			return nil
		}
		name := filepath.Base(path)
		for id := range trackedIDs {
			if storage.FileNameHasVideoID(name, id) {
				if rmErr := os.Remove(path); rmErr != nil && firstErr == nil {
					firstErr = rmErr
				}
				break
			}
		}
		return nil
	})

	return firstErr
}

// RemoveVideoResources deletes all downloaded files/resources for an individual video entry.
func (d *Downloader) RemoveVideoResources(video storage.Video) error {
	var firstErr error

	trackedIDs := map[string]struct{}{}
	if video.ID != "" {
		trackedIDs[video.ID] = struct{}{}
	}
	for _, vid := range video.DownloadedVideos {
		if vid.ID != "" {
			trackedIDs[vid.ID] = struct{}{}
		}
	}

	if len(trackedIDs) == 0 {
		return nil
	}

	_ = filepath.Walk(d.config.DownloadDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info == nil || info.IsDir() {
			return nil
		}
		name := filepath.Base(path)
		for id := range trackedIDs {
			if storage.FileNameHasVideoID(name, id) {
				if rmErr := os.Remove(path); rmErr != nil && firstErr == nil {
					firstErr = rmErr
				}
				break
			}
		}
		return nil
	})

	// Remove any empty subdirectories left behind
	_ = filepath.Walk(d.config.DownloadDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info == nil || !info.IsDir() || path == d.config.DownloadDir {
			return nil
		}
		entries, readErr := os.ReadDir(path)
		if readErr == nil && len(entries) == 0 {
			_ = os.Remove(path)
		}
		return nil
	})

	return firstErr
}

// VideoMetadata holds metadata about a video for NFO generation
type VideoMetadata struct {
	ID          string
	Title       string
	Description string
	Uploader    string
	ChannelURL  string
	ChannelIcon string
	UploadDate  string    // YYYY-MM-DD
	Timestamp   time.Time // upload time, when yt-dlp knows it
	Duration    int       // seconds
	Thumbnail   string
	Chapters    []VideoChapter
}

type VideoChapter struct {
	Title     string
	StartTime float64
	EndTime   float64
}

// fetchVideoMetadata fetches video metadata using yt-dlp
func (d *Downloader) fetchVideoMetadata(videoURL string) (*VideoMetadata, error) {
	stdout, _, err := d.runYtDlpWithCookieRetry([]string{
		"--dump-json",
		"--no-warnings",
		"--skip-download",
		videoURL,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to fetch metadata: %v", err)
	}

	var data map[string]interface{}
	if err := json.Unmarshal(stdout.Bytes(), &data); err != nil {
		return nil, fmt.Errorf("failed to parse metadata JSON: %v", err)
	}

	metadata := &VideoMetadata{
		ID:          fmt.Sprintf("%v", data["id"]),
		Title:       fmt.Sprintf("%v", data["title"]),
		Description: fmt.Sprintf("%v", data["description"]),
		Uploader:    fmt.Sprintf("%v", data["uploader"]),
		ChannelURL:  fmt.Sprintf("%v", data["channel_url"]),
		ChannelIcon: fmt.Sprintf("%v", data["channel_thumbnail"]),
	}

	if uploadDate, ok := data["upload_date"].(string); ok && len(uploadDate) >= 8 {
		// Convert YYYYMMDD to YYYY-MM-DD
		metadata.UploadDate = uploadDate[:4] + "-" + uploadDate[4:6] + "-" + uploadDate[6:8]
	}

	if duration, ok := data["duration"].(float64); ok {
		metadata.Duration = int(duration)
	}

	if thumbnail, ok := data["thumbnail"].(string); ok {
		metadata.Thumbnail = thumbnail
	}

	return metadata, nil
}

// generateNFOFile creates an NFO XML file for a video
// generateNFOFile writes "<video file stem>.nfo", the name media servers look for next to
// a video, as Kodi/Jellyfin episode metadata. Episode-style files also get their season
// and episode numbers, matching the filename.
func (d *Downloader) generateNFOFile(channelDir string, metadata *VideoMetadata) error {
	videoFile := findVideoFileForID(channelDir, metadata.ID)
	if videoFile == "" {
		return fmt.Errorf("could not find downloaded video file for %s", metadata.ID)
	}

	videoStem, _ := splitPortableFilename(filepath.Base(videoFile))
	nfoPath := filepath.Join(channelDir, videoStem+".nfo")
	localThumbnail := d.findLocalThumbnailForVideo(channelDir, metadata.ID)
	sameStemThumbnail := filepath.Join(channelDir, videoStem+".jpg")
	if _, err := os.Stat(sameStemThumbnail); err == nil {
		localThumbnail = sameStemThumbnail
	}

	episodeXML := ""
	if season, episode, ok := parseEpisodeFilename(filepath.Base(videoFile)); ok {
		episodeXML = "\n  <season>" + season + "</season>\n  <episode>" + episode + "</episode>"
	}

	chaptersXML := ""
	if len(metadata.Chapters) > 0 {
		chapterLines := make([]string, 0, len(metadata.Chapters)+2)
		chapterLines = append(chapterLines, "  <chapters>")
		for _, chapter := range metadata.Chapters {
			chapterLines = append(chapterLines,
				"    <chapter>",
				"      <title>"+escapeXML(chapter.Title)+"</title>",
				"      <start>"+fmt.Sprintf("%.3f", chapter.StartTime)+"</start>",
				"      <end>"+fmt.Sprintf("%.3f", chapter.EndTime)+"</end>",
				"    </chapter>",
			)
		}
		chapterLines = append(chapterLines, "  </chapters>")
		chaptersXML = "\n" + strings.Join(chapterLines, "\n")
	}

	thumbXML := ""
	if localThumbnail != "" {
		// Jellyfin rejects relative image paths, so write the absolute path it sees.
		d.config.RLock()
		thumbPath := mediaServerPath(d.config.DownloadDir, d.config.MediaServerDownloadDir, localThumbnail)
		d.config.RUnlock()
		thumbXML += "  <thumb>" + escapeXML(thumbPath) + "</thumb>\n"
	}
	if metadata.Thumbnail != "" {
		thumbXML += "  <thumb aspect=\"poster\">" + escapeXML(metadata.Thumbnail) + "</thumb>\n"
	}

	actorThumbXML := ""
	if metadata.ChannelIcon != "" {
		actorThumbXML = "\n    <thumb>" + escapeXML(metadata.ChannelIcon) + "</thumb>"
	}

	studioXML := ""
	if metadata.Uploader != "" {
		studioXML = "\n  <studio>" + escapeXML(metadata.Uploader) + "</studio>"
	}

	channelURLXML := ""
	if metadata.ChannelURL != "" {
		channelURLXML = "\n  <url>" + escapeXML(metadata.ChannelURL) + "</url>"
	}

	// Create NFO XML content
	nfoContent := `<?xml version="1.0" encoding="UTF-8"?>
<episodedetails>
  <title>` + escapeXML(metadata.Title) + `</title>
  <showtitle>` + escapeXML(metadata.Uploader) + `</showtitle>` + episodeXML + `
  <plot>` + escapeXML(metadata.Description) + `</plot>
  <director>` + escapeXML(metadata.Uploader) + `</director>
  <actor>
    <name>` + escapeXML(metadata.Uploader) + `</name>` + actorThumbXML + `
  </actor>
  <credits>` + escapeXML(metadata.Uploader) + `</credits>
  <year>` + strings.Split(metadata.UploadDate, "-")[0] + `</year>
  <premiered>` + metadata.UploadDate + `</premiered>
  <aired>` + metadata.UploadDate + `</aired>
  <runtime>` + fmt.Sprintf("%d", metadata.Duration/60) + `</runtime>
  <uniqueid type="` + storage.SourceForID(metadata.ID) + `" default="true">` + escapeXML(metadata.ID) + `</uniqueid>
` + thumbXML + studioXML + channelURLXML + `
` + chaptersXML + `
</episodedetails>`

	if err := os.WriteFile(nfoPath, []byte(nfoContent), 0644); err != nil {
		return fmt.Errorf("failed to write NFO file: %v", err)
	}

	log.Printf("Generated NFO file: %s", nfoPath)
	return nil
}

func (d *Downloader) findLocalThumbnailForVideo(channelDir, videoID string) string {
	if videoID == "" {
		return ""
	}

	for _, suffix := range []string{".jpg", ".jpeg", ".png", ".webp"} {
		if matches := videoFilesWithSuffix(channelDir, videoID, suffix); len(matches) > 0 {
			return matches[0]
		}
	}

	return ""
}

// escapeXML escapes special XML characters
func escapeXML(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	s = strings.ReplaceAll(s, "\"", "&quot;")
	s = strings.ReplaceAll(s, "'", "&apos;")
	return s
}

// ffprobePath is the ffprobe binary used to read chapters back from downloaded files.
var ffprobePath = "ffprobe"

// probeDuration returns a media file's length in seconds, or 0 when it can't be read.
func probeDuration(path string) int {
	if path == "" {
		return 0
	}
	out, err := exec.Command(ffprobePath, "-v", "quiet", "-show_entries", "format=duration", "-of", "csv=p=0", path).Output()
	if err != nil {
		return 0
	}
	seconds, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil {
		return 0
	}
	return int(seconds)
}

// readEmbeddedChapters returns the chapters stored in a media file, using ffprobe.
func readEmbeddedChapters(path string) ([]VideoChapter, error) {
	if path == "" {
		return nil, fmt.Errorf("no video file")
	}
	out, err := exec.Command(ffprobePath, "-v", "quiet", "-print_format", "json", "-show_chapters", path).Output()
	if err != nil {
		return nil, fmt.Errorf("ffprobe: %w", err)
	}
	var parsed struct {
		Chapters []struct {
			StartTime string            `json:"start_time"`
			EndTime   string            `json:"end_time"`
			Tags      map[string]string `json:"tags"`
		} `json:"chapters"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return nil, fmt.Errorf("parse ffprobe output: %w", err)
	}
	chapters := make([]VideoChapter, 0, len(parsed.Chapters))
	for _, c := range parsed.Chapters {
		title := strings.TrimSpace(c.Tags["title"])
		if title == "" {
			title = "Chapter"
		}
		start, _ := strconv.ParseFloat(c.StartTime, 64)
		end, _ := strconv.ParseFloat(c.EndTime, 64)
		chapters = append(chapters, VideoChapter{Title: title, StartTime: start, EndTime: end})
	}
	return chapters, nil
}
