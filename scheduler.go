package main

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"ytdm/storage"
)

func sanitizeScopeValue(v string) string {
	trimmed := strings.TrimSpace(v)
	trimmed = strings.ReplaceAll(trimmed, "]", "")
	trimmed = strings.ReplaceAll(trimmed, "\n", " ")
	trimmed = strings.ReplaceAll(trimmed, "\r", " ")
	if trimmed == "" {
		return "unknown"
	}
	return trimmed
}

func logScopef(scopeType, scopeID, scopeName, format string, args ...interface{}) {
	prefix := fmt.Sprintf("[scope:%s:%s:%s]", sanitizeScopeValue(scopeType), sanitizeScopeValue(scopeID), sanitizeScopeValue(scopeName))
	log.Printf(prefix+" "+format, args...)
}

// downloadKind distinguishes channel-sourced from standalone video download requests.
type downloadKind int

const (
	downloadKindChannel downloadKind = iota
	downloadKindVideo
)

// DownloadRequest carries everything the download worker needs to execute a single download.
type DownloadRequest struct {
	Kind       downloadKind
	VideoID    string
	VideoURL   string
	VideoTitle string

	// Fields used when Kind == downloadKindChannel
	ChannelID      string
	ChannelName    string
	Quality        string
	Format         string
	DownloadShorts bool
	PublishTime    time.Time

	// Fields used when Kind == downloadKindVideo (snapshot of the Video at enqueue time)
	VideoEntry *storage.Video
}

// downloadExecFn is the type of function the download worker calls per request.
// Accepting it as a parameter lets tests substitute a fake implementation.
type downloadExecFn func(ctx context.Context, req DownloadRequest)

// runDownloadWorker is the single goroutine responsible for all video downloads.
// It deduplicates concurrent requests by VideoID and honours config.MaxConcurrent.
// Pass execFn == nil to use the real download implementation.
func runDownloadWorker(
	ctx context.Context,
	config *Config,
	store *storage.Storage,
	downloader *Downloader,
	queue <-chan DownloadRequest,
	execFn downloadExecFn,
) {
	if execFn == nil {
		execFn = func(ctx context.Context, req DownloadRequest) {
			executeDownload(ctx, req, store, downloader)
		}
	}

	inFlight := map[string]bool{} // video IDs that are currently downloading
	activeCount := 0
	var pending []DownloadRequest
	done := make(chan string, 256) // receives videoID when a download goroutine finishes
	var wg sync.WaitGroup

	dispatch := func(req DownloadRequest) {
		activeCount++
		wg.Add(1)
		go func(r DownloadRequest) {
			defer wg.Done()
			downloads.Start(trackedDownloadFor(r))
			execFn(ctx, r)
			downloads.Finish(r.VideoID)
			select {
			case done <- r.VideoID:
			case <-ctx.Done():
			}
		}(req)
	}

	tryFlush := func() {
		config.RLock()
		max := config.MaxConcurrent
		config.RUnlock()
		if max <= 0 {
			max = 1
		}
		for len(pending) > 0 && activeCount < max {
			req := pending[0]
			pending = pending[1:]
			dispatch(req)
		}
	}

	log.Println("Download worker started")
	defer func() {
		wg.Wait()
		// Requests still waiting when the worker stops will never run.
		for _, req := range pending {
			downloads.Finish(req.VideoID)
		}
		log.Println("Download worker stopped")
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case videoID := <-done:
			delete(inFlight, videoID)
			activeCount--
			tryFlush()
		case req, ok := <-queue:
			if !ok {
				return
			}
			if ctx.Err() != nil {
				continue
			}
			if !inFlight[req.VideoID] {
				// A manual download of the same video may already be running.
				if !downloads.Enqueue(trackedDownloadFor(req)) {
					continue
				}
				inFlight[req.VideoID] = true
				pending = append(pending, req)
				tryFlush()
			}
		}
	}
}

// trackedDownloadFor describes a download request for the download tracker.
func trackedDownloadFor(req DownloadRequest) ActiveDownload {
	d := ActiveDownload{VideoID: req.VideoID, Title: req.VideoTitle}
	switch req.Kind {
	case downloadKindChannel:
		d.ScopeType, d.ScopeID, d.ScopeName = "channel", req.ChannelID, req.ChannelName
	case downloadKindVideo:
		d.ScopeType, d.ScopeID = "video", req.VideoID
		if req.VideoEntry != nil {
			d.ScopeName = req.VideoEntry.Uploader
		}
	}
	return d
}

// downloadOptionsFor returns the per-download options for videoID, reporting progress
// to the download tracker.
func downloadOptionsFor(videoID string) DownloadOptions {
	return DownloadOptions{
		OnProgress: func(p DownloadProgress) {
			downloads.Update(videoID, p)
		},
	}
}

func executeDownload(ctx context.Context, req DownloadRequest, store *storage.Storage, downloader *Downloader) {
	switch req.Kind {
	case downloadKindChannel:
		executeChannelVideoDownload(ctx, req, store, downloader)
	case downloadKindVideo:
		executeStandaloneVideoDownload(ctx, req, store, downloader)
	}
}

func executeChannelVideoDownload(ctx context.Context, req DownloadRequest, store *storage.Storage, downloader *Downloader) {
	if !store.HasChannel(req.ChannelID) || ctx.Err() != nil {
		return
	}
	// Both of a channel's links can find the same video, so it may be done by now.
	if store.IsVideoDownloaded(req.ChannelID, req.VideoID) {
		return
	}

	logScopef("channel", req.ChannelID, req.ChannelName, "Attempting download for video %s (%s)", req.VideoID, req.VideoTitle)

	result, err := downloader.DownloadVideoWithOptions(req.VideoURL, req.VideoID, req.ChannelName, req.Quality, req.Format, req.DownloadShorts, true, downloadOptionsFor(req.VideoID))
	if err != nil {
		logScopef("channel", req.ChannelID, req.ChannelName, "Download failed for video %s (%s): %v", req.VideoID, req.VideoTitle, err)
		_ = store.SetChannelVideoError(req.ChannelID, req.VideoID, fmt.Sprintf("download failed for %s: %v", req.VideoID, err))
		notifyChannelEvent(downloader.config, store, NotificationEvent{
			Event: EventDownloadFailed, ChannelID: req.ChannelID, ChannelName: req.ChannelName,
			VideoID: req.VideoID, Title: req.VideoTitle, PublishDate: req.PublishTime,
			Error: firstLines(err.Error(), 3, 400),
		}, EventDownloadFailed+":"+req.VideoID)
		return
	}

	if result != nil && result.Skipped {
		if result.IsShort {
			logScopef("channel", req.ChannelID, req.ChannelName, "Filtered short video %s (%s): removing from feed", req.VideoID, req.VideoTitle)
			_ = store.RemoveFeedVideo(req.ChannelID, req.VideoID)
			_ = store.AddPrunedVideo(req.ChannelID, req.VideoID, req.PublishTime)
		} else if result.IsTooShort {
			logScopef("channel", req.ChannelID, req.ChannelName, "Video %s (%s) is under 2 minutes: flagging for manual download only", req.VideoID, req.VideoTitle)
			_ = store.MarkFeedVideoManualOnly(req.ChannelID, req.VideoID)
			notifyChannelEvent(downloader.config, store, NotificationEvent{
				Event: EventVideoPending, ChannelID: req.ChannelID, ChannelName: req.ChannelName,
				VideoID: req.VideoID, Title: req.VideoTitle, PublishDate: req.PublishTime, Count: 1,
			}, EventVideoPending+":"+req.VideoID)
		} else {
			logScopef("channel", req.ChannelID, req.ChannelName, "Skipped video %s (%s): %s", req.VideoID, req.VideoTitle, result.SkipReason)
		}
		return
	}

	if err := store.MarkVideoAsDownloaded(req.ChannelID, req.VideoID, req.VideoTitle, req.PublishTime); err != nil {
		logScopef("channel", req.ChannelID, req.ChannelName, "Failed to mark video as downloaded: %v", err)
	}
	if err := store.RemoveFeedVideo(req.ChannelID, req.VideoID); err != nil {
		logScopef("channel", req.ChannelID, req.ChannelName, "Failed to remove feed video after download: %v", err)
	}
	if result != nil && result.ChannelIcon != "" {
		_ = store.SetChannelThumbnailIfEmpty(req.ChannelID, result.ChannelIcon)
	}
	if result != nil {
		_ = store.SetVideoDuration(req.VideoID, result.Duration)
	}
	_ = store.ClearChannelVideoError(req.ChannelID, req.VideoID)
	logScopef("channel", req.ChannelID, req.ChannelName, "Downloaded video %s (%s)", req.VideoID, req.VideoTitle)

	ev := downloadedEvent(result, req.VideoID, req.VideoTitle, req.PublishTime)
	ev.ChannelID, ev.ChannelName = req.ChannelID, req.ChannelName
	notifyChannelEvent(downloader.config, store, ev, "")
}

func executeStandaloneVideoDownload(ctx context.Context, req DownloadRequest, store *storage.Storage, downloader *Downloader) {
	if !store.HasVideo(req.VideoID) || ctx.Err() != nil {
		return
	}

	// Use the snapshot from the request; fall back to a fresh storage read if absent.
	var vid storage.Video
	if req.VideoEntry != nil {
		vid = *req.VideoEntry
	} else {
		v, ok := store.GetVideo(req.VideoID)
		if !ok {
			return
		}
		vid = v
	}

	var channelName string
	var publishTime time.Time

	if vid.Uploader != "" {
		channelName = strings.TrimSpace(vid.Uploader)
	}
	if channelName == "" && vid.UploaderID != "" {
		channelName = strings.TrimSpace(vid.UploaderID)
	}

	if channelName == "" {
		videoInfo, liteErr := downloader.GetVideoInfoLite(vid.URL)
		if liteErr == nil {
			channelName = strings.TrimSpace(videoInfo.Uploader)
			if channelName == "" {
				channelName = strings.TrimSpace(videoInfo.UploaderID)
			}
			vid.Uploader = strings.TrimSpace(videoInfo.Uploader)
			vid.UploaderID = strings.TrimSpace(videoInfo.UploaderID)
		}
	}

	if channelName == "" {
		videoInfo, err := downloader.GetVideoInfo(vid.URL)
		if err != nil {
			logScopef("video", vid.ID, vid.Title, "Failed to resolve channel metadata for video %s: %v", vid.Title, err)
			_ = store.SetVideoError(vid.ID, err.Error())
			return
		}
		channelName = strings.TrimSpace(videoInfo.Uploader)
		if channelName == "" {
			channelName = strings.TrimSpace(videoInfo.UploaderID)
		}
		publishTime = videoInfo.PublishTime
		vid.Uploader = strings.TrimSpace(videoInfo.Uploader)
		vid.UploaderID = strings.TrimSpace(videoInfo.UploaderID)
	}

	if channelName == "" {
		logScopef("video", vid.ID, vid.Title, "Failed to determine channel name for video %s", vid.Title)
		_ = store.SetVideoError(vid.ID, fmt.Sprintf("could not determine channel name for video %s", vid.Title))
		return
	}

	if !store.HasVideo(vid.ID) {
		return
	}

	logScopef("video", vid.ID, vid.Title, "Attempting download for video: %s", vid.Title)

	precheckedVideoID := extractYouTubeVideoID(vid.URL)
	if storage.SourceForID(vid.ID) == sitePatreon {
		precheckedVideoID = vid.ID
	}
	result, err := downloader.DownloadVideoWithOptions(vid.URL, precheckedVideoID, channelName, vid.VideoQuality, vid.VideoFormat, vid.DownloadShorts, false, downloadOptionsFor(req.VideoID))
	if err != nil {
		logScopef("video", vid.ID, vid.Title, "Failed to download video %s: %v", vid.Title, err)
		_ = store.SetVideoError(vid.ID, err.Error())
		notifyVideoEvent(downloader.config, NotificationEvent{
			Event: EventDownloadFailed, VideoID: vid.ID, Title: vid.Title, VideoURL: vid.URL,
			ChannelName: channelName, Error: firstLines(err.Error(), 3, 400),
		}, EventDownloadFailed+":"+vid.ID)
		return
	}

	if result != nil && result.Skipped {
		if result.SkipReason != "" {
			logScopef("video", vid.ID, vid.Title, "Finished video %s (skipped: %s)", vid.Title, result.SkipReason)
		} else {
			logScopef("video", vid.ID, vid.Title, "Finished video %s (skipped)", vid.Title)
		}
		return
	}

	downloadedVideoID := strings.TrimSpace(precheckedVideoID)
	if result != nil && strings.TrimSpace(result.VideoID) != "" {
		downloadedVideoID = strings.TrimSpace(result.VideoID)
	}
	if downloadedVideoID == "" {
		logScopef("video", vid.ID, vid.Title, "Failed to record video %s: could not determine downloaded video ID", vid.Title)
		_ = store.SetVideoError(vid.ID, fmt.Sprintf("could not determine downloaded video ID for %s", vid.Title))
		return
	}

	downloadedTitle := strings.TrimSpace(vid.Title)
	if result != nil && strings.TrimSpace(result.VideoTitle) != "" {
		downloadedTitle = strings.TrimSpace(result.VideoTitle)
	}
	if downloadedTitle == "" {
		downloadedTitle = downloadedVideoID
	}

	if err := store.MarkVideoAsDownloaded(vid.ID, downloadedVideoID, downloadedTitle, publishTime); err != nil {
		logScopef("video", vid.ID, vid.Title, "Failed to mark video %s as downloaded: %v", vid.Title, err)
		_ = store.SetVideoError(vid.ID, err.Error())
		return
	}

	if vid.Uploader != "" || vid.UploaderID != "" {
		if err := store.UpdateVideoUploaderInfo(vid.ID, vid.Uploader, vid.UploaderID); err != nil {
			logScopef("video", vid.ID, vid.Title, "Failed to cache uploader info for video %s: %v", vid.Title, err)
		}
	}

	_ = store.ClearVideoError(vid.ID)
	logScopef("video", vid.ID, vid.Title, "Finished video %s (downloaded)", vid.Title)

	ev := downloadedEvent(result, downloadedVideoID, downloadedTitle, publishTime)
	ev.ChannelName = channelName
	notifyVideoEvent(downloader.config, ev, "")
}

// runChannelMonitor is a long-running goroutine for a single channel.
// It checks the feed on the configured interval and sends download requests to downloadQueue.
// It exits when its context is cancelled or the channel is deleted from storage.
func runChannelMonitor(ctx context.Context, channelID string, config *Config, store *storage.Storage, downloader *Downloader, downloadQueue chan<- DownloadRequest) {
	ch, ok := store.GetChannel(channelID)
	if !ok {
		return
	}
	logScopef("channel", channelID, ch.Name, "Channel monitor started")
	defer logScopef("channel", channelID, ch.Name, "Channel monitor stopped")

	// Run initial check immediately so newly-added channels are acted on right away.
	if !checkAndQueueChannel(ctx, channelID, store, downloader, downloadQueue) {
		return
	}

	lastInterval := config.GetCheckInterval()

	// Stagger this channel's recurring checks to a random phase within the interval.
	// Without this, every channel monitor (there can be dozens) starts within the same
	// instant at scheduler startup and then ticks in lockstep forever after, so every
	// check interval turns into a simultaneous burst of storage queries and RSS/yt-dlp
	// calls across all channels. The initial check above still runs immediately (unaffected
	// by this delay) so a newly-added channel is acted on right away.
	if lastInterval > 0 {
		jitterMu.Lock()
		jitter := jitterRand.Int63n(int64(lastInterval))
		jitterMu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(jitter)):
		}
	}

	ticker := time.NewTicker(lastInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !store.HasChannel(channelID) {
				return
			}
			if interval := config.GetCheckInterval(); interval > 0 && interval != lastInterval {
				ticker.Stop()
				ticker = time.NewTicker(interval)
				lastInterval = interval
			}
			checkAndQueueChannel(ctx, channelID, store, downloader, downloadQueue)
		}
	}
}

// channelNeedsInitialBacklogScan reports whether link has never successfully completed a
// feed scan before, in which case discovery should use the wide cutoff-based window
// instead of the narrower retention-based one. This is deliberately based on
// BacklogScanComplete (stamped once, only after a scan succeeds, never reverts) rather
// than on:
//   - DownloadedVideos/PrunedVideos being empty: those lists can legitimately empty back
//     out via retention trimming, and re-deriving "new" from their length would cause the
//     wide backlog window to re-open, rediscovering videos whose pruned/dismissed record
//     was just trimmed away.
//   - LastChecked: it is stamped on every scan attempt, including failed ones, so using
//     it here would let a transient RSS/yt-dlp failure on a channel's very first scan
//     permanently burn the one-time wide-window opportunity before it ever succeeded.
func channelNeedsInitialBacklogScan(link storage.ChannelLink) bool {
	return !link.BacklogScanComplete
}

// checkAndQueueChannel performs one feed-check cycle for channelID: each of its links is
// checked for new videos, then retention cleanup runs once if any check succeeded.
// Returns false only when the channel no longer exists in storage.
func checkAndQueueChannel(ctx context.Context, channelID string, store *storage.Storage, downloader *Downloader, downloadQueue chan<- DownloadRequest) bool {
	ch, ok := store.GetChannel(channelID)
	if !ok {
		return false
	}

	// Lazy-populate channel thumbnail from existing info.json files if not yet set.
	if ch.ThumbnailURL == "" {
		if icon := downloader.GetChannelThumbnailForChannel(ch.Name); icon != "" {
			if err := store.SetChannelThumbnailIfEmpty(ch.ID, icon); err != nil {
				logScopef("channel", ch.ID, ch.Name, "Failed to set channel thumbnail: %v", err)
			}
		}
	}

	checked := false
	for _, link := range ch.Links {
		if ctx.Err() != nil {
			return true
		}
		if checkAndQueueChannelLink(ctx, ch, link, store, downloader, downloadQueue) {
			checked = true
		}
	}
	if !store.HasChannel(ch.ID) {
		return false
	}
	if checked {
		doChannelCleanup(ctx, ch, store, downloader)
	}
	return true
}

// checkAndQueueChannelLink checks one of a channel's links: it fetches new videos, updates
// FeedVideos in storage, and sends DownloadRequests to downloadQueue. It reports whether
// the check succeeded.
func checkAndQueueChannelLink(ctx context.Context, ch storage.Channel, link storage.ChannelLink, store *storage.Storage, downloader *Downloader, downloadQueue chan<- DownloadRequest) bool {
	effectiveRetention := EffectiveRetentionDays(ch.RetentionDays, getDefaultRetentionDays(downloader))
	logScopef("channel", ch.ID, ch.Name, "Processing channel: %s on %s (retention: %d days)", ch.Name, siteLabel(link.Source), effectiveRetention)

	defer func() {
		if ctx.Err() != nil {
			return
		}
		if err := store.UpdateChannelLastChecked(link.ID, time.Now()); err != nil {
			logScopef("channel", ch.ID, ch.Name, "Failed to update channel last checked time: %v", err)
		}
	}()

	// Discovery window: for a channel that has never been scanned before, with a cutoff
	// date set, use the cutoff so the initial backlog is fetched. For channels that have
	// been scanned at least once, use max(cutoff, retention) so the window stays bounded.
	var since time.Time
	isNewChannel := channelNeedsInitialBacklogScan(link)
	if isNewChannel && !ch.CutoffDate.IsZero() {
		since = NormalizeToUTC(ch.CutoffDate).Add(-time.Second)
	} else {
		since = BuildChannelSinceTime(time.Now(), effectiveRetention, ch.CutoffDate)
	}
	if since.IsZero() {
		logScopef("channel", ch.ID, ch.Name, "Checking channel feed for new videos (since: none)")
	} else {
		logScopef("channel", ch.ID, ch.Name, "Checking channel feed for new videos (since: %s)", since.Format(time.RFC3339))
		// Pending feed entries are safe to hard-prune here: losing one just means it may
		// get freshly re-evaluated on a later scan, which is the intended behavior, not
		// a broken guarantee. Pruned/downloaded bookkeeping is deliberately NOT trimmed
		// this way (or at all, automatically) -- see storage.AddPrunedVideo and
		// PurgeExpiredVideos. `since` is derived from the channel's CURRENT retention
		// setting and is only a valid "will never resurface" boundary for as long as
		// that setting never changes; if a user later widens retention (or removes a
		// cutoff), a video whose pruned-memory was trimmed under the old, narrower
		// window could resurface via RSS and actually be re-downloaded. Since retention
		// is user-editable at any time, pruned/downloaded rows must remain permanent.
		if err := store.PruneFeedVideos(link.ID, since); err != nil {
			logScopef("channel", ch.ID, ch.Name, "Failed to prune feed videos: %v", err)
		}
	}

	var allFeedVideos []VideoInfo
	var feedSource string
	var feedErr error
	backlogDone := true
	linkWarning := "" // shown on the link although the check itself worked
	if link.Source == sitePatreon {
		feedSource = "Patreon posts"
		var known map[string]string
		var stats PatreonStats
		known, feedErr = store.ChannelSourceVideos(ch.ID, sitePatreon)
		var existing []storage.ChannelVideo
		if feedErr == nil {
			existing, feedErr = store.ChannelVideos(ch.ID)
		}
		if feedErr == nil {
			pending := pendingFeedVideos(store, ch.ID)
			// A new link also looks for uncensored copies of what the channel already has from
			// YouTube, however old.
			var older olderVideos
			if reach := replaceableSince(existing); isNewChannel && !reach.IsZero() {
				older = olderVideos{since: reach, wanted: func(video VideoInfo) bool {
					return replacesDownloaded(ch, video, existing, store, downloader)
				}}
			}
			allFeedVideos, stats, feedErr = downloader.GetPatreonVideos(link, since, older, isNewChannel, pending, known)
			// Later scans don't reach those, so they're queued from storage until they're downloaded.
			for id, video := range pending {
				if storage.SourceForID(id) == sitePatreon && !video.PublishTime.After(since) &&
					!slices.ContainsFunc(allFeedVideos, func(v VideoInfo) bool { return v.ID == id }) {
					allFeedVideos = append(allFeedVideos, video)
				}
			}
		}
		if feedErr == nil {
			backlogDone = stats.Complete
			logScopef("channel", ch.ID, ch.Name, "Patreon posts: %d listed, %d looked up, %d with new videos, %d locked", stats.Listed, stats.LookedUp, stats.WithVideo, stats.Locked)
			if !stats.Complete {
				logScopef("channel", ch.ID, ch.Name, "More Patreon posts are left to look up; continuing at the next check")
			}
			if stats.Locked > 0 && !downloader.hasCookiesFor(sitePatreon) {
				linkWarning = fmt.Sprintf("%d Patreon post(s) are locked, and ytdm has no Patreon cookies. Turn on \"Also sync Patreon cookies\" in the browser extension's settings, or paste them under Configuration, to download the ones your membership includes.", stats.Locked)
			}
		}
	} else {
		allFeedVideos, feedSource, feedErr = youTubeFeedVideos(ch, link, since, store, downloader)
	}
	if feedErr != nil {
		_ = store.SetChannelError(link.ID, feedErr.Error())
		notifyChannelEvent(downloader.config, store, NotificationEvent{
			Event: EventChannelCheckFailed, ChannelID: ch.ID, ChannelName: ch.Name,
			ChannelURL: link.URL, ChannelThumbnailURL: ch.ThumbnailURL,
			Error: firstLines(feedErr.Error(), 3, 400),
		}, EventChannelCheckFailed+":"+link.ID)
		return false
	}

	// The feed fetch succeeded (regardless of what it found), so the one-time wide
	// backlog window has served its purpose and should not reopen on later scans.
	if isNewChannel && backlogDone {
		if err := store.MarkChannelBacklogScanComplete(link.ID); err != nil {
			logScopef("channel", ch.ID, ch.Name, "Failed to mark backlog scan complete: %v", err)
		}
	}

	// Retroactively patch IsShort on any existing FeedVideos the RSS scan identified as shorts.
	shortIDsInFeed := make(map[string]bool, len(allFeedVideos))
	for _, v := range allFeedVideos {
		if v.IsShort {
			shortIDsInFeed[v.ID] = true
		}
	}
	if freshCh, ok := store.GetChannel(ch.ID); ok {
		for _, fv := range freshCh.FeedVideos {
			isKnownShort := fv.IsShort || shortIDsInFeed[fv.ID]
			if isKnownShort && !ch.DownloadShorts {
				if err := store.RemoveFeedVideo(ch.ID, fv.ID); err != nil {
					logScopef("channel", ch.ID, ch.Name, "Failed to remove short feed video %s: %v", fv.ID, err)
				}
				if err := store.AddPrunedVideo(ch.ID, fv.ID, fv.PublishedAt); err != nil {
					logScopef("channel", ch.ID, ch.Name, "Failed to prune short video %s: %v", fv.ID, err)
				}
			} else if shortIDsInFeed[fv.ID] && !fv.IsShort {
				patched := fv
				patched.IsShort = true
				if err := store.UpsertFeedVideo(ch.ID, patched); err != nil {
					logScopef("channel", ch.ID, ch.Name, "Failed to update short flag on feed video %s: %v", fv.ID, err)
				}
			}
		}
	}

	// Filter by the channel's shorts preference before any further processing.
	var candidates []VideoInfo
	for _, v := range allFeedVideos {
		if !ch.DownloadShorts && v.IsShort {
			continue
		}
		candidates = append(candidates, v)
	}

	logScopef("channel", ch.ID, ch.Name, "Feed check complete via %s: discovered %d candidate videos", feedSource, len(candidates))

	// Filter to videos not already downloaded.
	var videosToDownload []VideoInfo
	skippedCount := 0
	for _, video := range candidates {
		if !store.IsVideoDownloaded(ch.ID, video.ID) {
			videosToDownload = append(videosToDownload, video)
		} else {
			skippedCount++
			linkPatreonPost(store, ch, video)
		}
	}
	logScopef("channel", ch.ID, ch.Name, "Eligibility result: %d to download, %d already tracked/skipped", len(videosToDownload), skippedCount)
	videosToDownload, possibleDuplicates := matchDuplicates(ch, videosToDownload, store, downloader)

	// Track all newly-discovered videos in FeedVideos so they are visible in the UI
	// regardless of whether auto-download is enabled.
	var alreadyPending map[string]VideoInfo
	if ch.SkipAutoDownload || link.Source == sitePatreon {
		alreadyPending = pendingFeedVideos(store, ch.ID)
	}
	var newPending []VideoInfo
	for _, video := range videosToDownload {
		if ch.SkipAutoDownload || tooShortToAutoDownload(video) {
			if _, seen := alreadyPending[video.ID]; !seen {
				newPending = append(newPending, video)
			}
		}
		fv := storage.FeedVideo{
			ID:          video.ID,
			Title:       video.Title,
			URL:         normalizeChannelVideoURL(video.ID),
			PublishedAt: video.PublishTime,
			AddedAt:     time.Now(),
			IsShort:     video.IsShort,

			ManualDownloadOnly: tooShortToAutoDownload(video),
			Duration:           video.Duration,
		}
		if err := store.UpsertFeedVideo(ch.ID, fv); err != nil {
			logScopef("channel", ch.ID, ch.Name, "Failed to track feed video %s: %v", video.ID, err)
		}
		linkPatreonPost(store, ch, video)
	}

	for _, pair := range possibleDuplicates {
		if err := store.FlagDuplicate(pair[0], pair[1]); err != nil {
			logScopef("channel", ch.ID, ch.Name, "Failed to flag possible duplicates %s and %s: %v", pair[0], pair[1], err)
			continue
		}
		logScopef("channel", ch.ID, ch.Name, "%s and %s may be the same video; both are kept until you decide", pair[0], pair[1])
	}

	if linkWarning != "" {
		_ = store.SetChannelError(link.ID, linkWarning)
	}
	if len(videosToDownload) == 0 {
		if linkWarning == "" {
			_ = store.ClearChannelError(link.ID)
		}
		return true
	}

	// Build the manual-download-only set from fresh storage state.
	manualDownloadOnly := make(map[string]bool)
	if refreshed, ok := store.GetChannel(ch.ID); ok {
		for _, fv := range refreshed.FeedVideos {
			if fv.ManualDownloadOnly {
				manualDownloadOnly[fv.ID] = true
			}
		}
	}

	if ch.SkipAutoDownload {
		logScopef("channel", ch.ID, ch.Name, "Auto-download disabled: %d video(s) tracked in feed, skipping download", len(videosToDownload))
		notifyNewPendingVideos(downloader.config, store, ch, newPending)
		return true
	}
	notifyNewPendingVideos(downloader.config, store, ch, newPending)

	// Enqueue each eligible video for the download worker.
	for _, video := range videosToDownload {
		if !store.HasChannel(ch.ID) {
			return false
		}
		if manualDownloadOnly[video.ID] {
			logScopef("channel", ch.ID, ch.Name, "Skipping auto-download for video %s (%s): manual download only (too short)", video.ID, video.Title)
			continue
		}

		req := DownloadRequest{
			Kind:           downloadKindChannel,
			VideoID:        video.ID,
			VideoURL:       normalizeChannelVideoURL(video.ID),
			VideoTitle:     video.Title,
			ChannelID:      ch.ID,
			ChannelName:    ch.Name,
			Quality:        ch.VideoQuality,
			Format:         ch.VideoFormat,
			DownloadShorts: ch.DownloadShorts,
			PublishTime:    video.PublishTime,
		}

		select {
		case downloadQueue <- req:
			logScopef("channel", ch.ID, ch.Name, "Queued download for video %s (%s)", video.ID, video.Title)
		case <-ctx.Done():
			return true
		}
	}

	if linkWarning == "" {
		_ = store.ClearChannelError(link.ID)
	}
	return true
}

// youTubeFeedVideos finds a YouTube link's videos published after since. It tries the RSS
// feed first (one cheap request), then a flat channel listing. YouTube has been answering
// 404 for many channels' feeds since October 2026, so the fallback is routine rather than
// exceptional.
func youTubeFeedVideos(ch storage.Channel, link storage.ChannelLink, since time.Time, store *storage.Storage, downloader *Downloader) (videos []VideoInfo, feedSource string, err error) {
	videos, err = downloader.GetChannelVideosFromRSS(link.ID, link.URL, since)
	if err == nil {
		return videos, "rss", nil
	}
	logScopef("channel", ch.ID, ch.Name, "RSS feed unavailable (%v), using channel listing", err)
	primaryOf, err := store.ChannelSourceVideos(ch.ID, siteYouTube)
	if err != nil {
		return nil, "", err
	}
	videos, stats, err := downloader.GetChannelVideosFromListing(
		channelListingURL(link),
		since,
		ch.DownloadShorts,
		pendingFeedVideos(store, ch.ID),
		func(videoID string) bool {
			if primary, ok := primaryOf[videoID]; ok && leftToOtherLink(ch, videoID, primary) {
				return true
			}
			return store.IsVideoDownloaded(ch.ID, videoID)
		},
	)
	if err == nil {
		logScopef("channel", ch.ID, ch.Name, "Channel listing: %d listed, %d extracted, %d unavailable", stats.Listed, stats.Extracted, stats.Unavailable)
	}
	return videos, "channel listing", err
}

// linkPatreonPost records the Patreon post a YouTube video was embedded in, so both count
// as the same video.
func linkPatreonPost(store *storage.Storage, ch storage.Channel, video VideoInfo) {
	if video.PostID == "" {
		return
	}
	if err := store.LinkVideo(ch.ID, video.ID, video.PostID); err != nil {
		logScopef("channel", ch.ID, ch.Name, "Failed to link video %s to Patreon post %s: %v", video.ID, video.PostID, err)
	}
}

// channelListingURL is the channel's root page, which lists every tab (Videos, Live,
// Shorts). The canonical /channel/UC... form is used when known, since a stored URL may
// point at a single tab or a handle.
func channelListingURL(link storage.ChannelLink) string {
	if channelID, err := resolveRSSChannelID(link.ID, link.URL); err == nil {
		return "https://www.youtube.com/channel/" + channelID
	}
	return link.URL
}

// pendingFeedVideos returns the channel's discovered-but-not-downloaded videos, keyed by
// video ID, so discovery can return them again (keeping them queued) without re-fetching.
func pendingFeedVideos(store *storage.Storage, channelID string) map[string]VideoInfo {
	pending := map[string]VideoInfo{}
	ch, ok := store.GetChannel(channelID)
	if !ok {
		return pending
	}
	for _, fv := range ch.FeedVideos {
		pending[fv.ID] = VideoInfo{ID: fv.ID, Title: fv.Title, PublishTime: fv.PublishedAt, IsShort: fv.IsShort}
	}
	return pending
}

// doChannelCleanup runs retention cleanup for a single channel.
func doChannelCleanup(ctx context.Context, ch storage.Channel, store *storage.Storage, downloader *Downloader) {
	if ctx.Err() != nil || ch.DisablePruning || configPruningDisabled(downloader) {
		return
	}
	retentionDays := EffectiveRetentionDays(ch.RetentionDays, getDefaultRetentionDays(downloader))
	if retentionDays <= 0 {
		return
	}
	if err := downloader.CleanOldVideosForChannel(ch.Name, ch.ID, retentionDays, ch.CutoffDate, store); err != nil {
		logScopef("channel", ch.ID, ch.Name, "Error cleaning old videos for channel %s: %v", ch.Name, err)
	}
}

// runVideoMonitor is a single goroutine that checks all standalone videos on every interval
// tick and whenever a wakeup signal is received. Receiving on wakeup is how the manager
// notifies the monitor that a new video was just added so it can be queued immediately.
func runVideoMonitor(ctx context.Context, config *Config, store *storage.Storage, downloader *Downloader, downloadQueue chan<- DownloadRequest, wakeup <-chan struct{}) {
	log.Println("Video monitor started")
	defer log.Println("Video monitor stopped")

	// Run an initial check immediately so any existing pending videos are queued on startup.
	checkAndQueueAllVideos(ctx, store, downloader, downloadQueue)

	lastInterval := config.GetCheckInterval()
	ticker := time.NewTicker(lastInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-wakeup:
			checkAndQueueAllVideos(ctx, store, downloader, downloadQueue)
		case <-ticker.C:
			if interval := config.GetCheckInterval(); interval > 0 && interval != lastInterval {
				ticker.Stop()
				ticker = time.NewTicker(interval)
				lastInterval = interval
			}
			checkAndQueueAllVideos(ctx, store, downloader, downloadQueue)
		}
	}
}

// checkAndQueueAllVideos iterates all standalone videos, queuing downloads for any that
// have not yet been downloaded and running retention cleanup for those that have.
func checkAndQueueAllVideos(ctx context.Context, store *storage.Storage, downloader *Downloader, downloadQueue chan<- DownloadRequest) {
	if ctx.Err() != nil {
		return
	}
	for _, vid := range store.GetVideos() {
		if ctx.Err() != nil {
			return
		}
		checkAndQueueVideo(ctx, vid.ID, store, downloader, downloadQueue)
	}
}

// checkAndQueueVideo performs one check cycle for a standalone video.
// If not yet downloaded, it enqueues a download request.
// If already downloaded, it runs retention cleanup.
// Returns false only when the video no longer exists in storage (deleted or pruned).
func checkAndQueueVideo(ctx context.Context, videoID string, store *storage.Storage, downloader *Downloader, downloadQueue chan<- DownloadRequest) bool {
	vid, ok := store.GetVideo(videoID)
	if !ok {
		return false
	}

	if ctx.Err() != nil {
		return true
	}

	defer func() {
		if ctx.Err() != nil {
			return
		}
		_ = store.UpdateVideoLastChecked(vid.ID, time.Now())
	}()

	// Already downloaded: run retention cleanup.
	if len(vid.DownloadedVideos) > 0 {
		if doVideoCleanup(ctx, vid, store, downloader) {
			return false // removed from storage; tell monitor to exit
		}
		return true
	}

	// Not yet downloaded: enqueue for the download worker.
	entry := vid
	req := DownloadRequest{
		Kind:       downloadKindVideo,
		VideoID:    vid.ID,
		VideoURL:   vid.URL,
		VideoTitle: vid.Title,
		VideoEntry: &entry,
	}

	select {
	case downloadQueue <- req:
	case <-ctx.Done():
	}

	return true
}

// doVideoCleanup runs retention cleanup for a standalone video.
// Returns true if the video was removed from storage (the monitor should exit).
func doVideoCleanup(ctx context.Context, vid storage.Video, store *storage.Storage, downloader *Downloader) bool {
	if ctx.Err() != nil || vid.DisablePruning || configPruningDisabled(downloader) {
		return false
	}
	retentionDays := EffectiveRetentionDays(vid.RetentionDays, getDefaultRetentionDays(downloader))
	if retentionDays <= 0 {
		return false
	}
	removed, err := downloader.CleanOldVideosForVideo(vid.Title, vid.ID, retentionDays, store)
	if err != nil {
		logScopef("video", vid.ID, vid.Title, "Error cleaning old videos for video %s: %v", vid.Title, err)
		return false
	}
	if removed {
		if err := store.RemoveVideo(vid.ID); err != nil {
			logScopef("video", vid.ID, vid.Title, "Error removing pruned video entry %s: %v", vid.Title, err)
			return false
		}
		return true
	}
	return false
}

// channelWorkerKey identifies a channel's monitor. It covers the links, so adding or
// removing one restarts the monitor and a new link is checked right away.
func channelWorkerKey(ch storage.Channel) string {
	key := ch.ID
	for _, link := range ch.Links {
		key += "|" + link.ID
	}
	return key
}

// RunScheduler starts the per-channel and per-video monitor goroutines and the download
// worker. It detects channel/video additions and deletions and starts or cancels the
// corresponding goroutines in response.
func RunScheduler(ctx context.Context, config *Config, store *storage.Storage) {
	downloader := NewDownloader(config)
	log.Println("Scheduler started")
	markSchedulerAlive()

	downloadQueue := make(chan DownloadRequest, 256)

	// videoWakeup lets the manager nudge the video monitor immediately when storage changes.
	videoWakeup := make(chan struct{}, 1)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		runDownloadWorker(ctx, config, store, downloader, downloadQueue, nil)
	}()

	// Single video monitor goroutine covers all standalone videos.
	wg.Add(1)
	go func() {
		defer wg.Done()
		runVideoMonitor(ctx, config, store, downloader, downloadQueue, videoWakeup)
	}()

	type workerEntry struct{ cancel context.CancelFunc }
	channelWorkers := map[string]workerEntry{}

	syncChannelWorkers := func() {
		channels := store.GetChannels()

		// Start goroutines for newly-added channels.
		current := make(map[string]bool, len(channels))
		for _, ch := range channels {
			key := channelWorkerKey(ch)
			current[key] = true
			if _, exists := channelWorkers[key]; !exists {
				cctx, cancel := context.WithCancel(ctx)
				channelWorkers[key] = workerEntry{cancel}
				wg.Add(1)
				go func(id string) {
					defer wg.Done()
					runChannelMonitor(cctx, id, config, store, downloader, downloadQueue)
				}(ch.ID)
			}
		}
		// Cancel goroutines for deleted channels.
		for key, e := range channelWorkers {
			if !current[key] {
				e.cancel()
				delete(channelWorkers, key)
			}
		}
	}

	// Reconcile storage with disk periodically (at most once per check interval).
	var lastReconcile time.Time
	reconcile := func() {
		if interval := config.GetCheckInterval(); time.Since(lastReconcile) < interval {
			return
		}
		lastReconcile = time.Now()
		config.RLock()
		dir := config.DownloadDir
		config.RUnlock()
		if err := store.ReconcileDownloadedVideos(dir, sanitizeFilename); err != nil {
			log.Printf("Error reconciling downloaded video entries: %v", err)
		}
	}

	// Backstop hard-delete of video rows that are more than 2x past their retention
	// window (see storage.PurgeExpiredVideos). Runs once shortly after startup, then at
	// most once every 24h -- this is a safety net for rows normal cleanup missed, not
	// part of the regular per-channel scan cycle, so it doesn't need to run often.
	var lastPurge time.Time
	purgeExpiredVideos := func() {
		if time.Since(lastPurge) < 24*time.Hour {
			return
		}
		lastPurge = time.Now()
		config.RLock()
		defaultRetention := config.RetentionDays
		config.RUnlock()
		deleted, err := store.PurgeExpiredVideos(time.Now(), defaultRetention)
		if err != nil {
			log.Printf("Error purging expired video rows: %v", err)
			return
		}
		if deleted > 0 {
			log.Printf("Purged %d video row(s) more than 2x past their retention window", deleted)
		}
	}

	syncChannelWorkers()

	manageTicker := time.NewTicker(5 * time.Second)
	defer manageTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			log.Println("Scheduler stopping...")
			for _, e := range channelWorkers {
				e.cancel()
			}
			wg.Wait()
			log.Println("Scheduler stopped")
			return
		case <-manageTicker.C:
			markSchedulerAlive()
			syncChannelWorkers()
			reconcile()
			purgeExpiredVideos()
		case <-store.NotifyCh():
			syncChannelWorkers()
			// Wake up the video monitor so newly-added videos are queued immediately.
			select {
			case videoWakeup <- struct{}{}:
			default:
			}
		}
	}
}

func normalizeChannelVideoURL(videoIDOrURL string) string {
	trimmed := strings.TrimSpace(videoIDOrURL)
	if strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "https://") {
		return trimmed
	}
	return storage.VideoURL(trimmed)
}

func extractYouTubeVideoID(videoIDOrURL string) string {
	trimmed := strings.TrimSpace(videoIDOrURL)
	if trimmed == "" {
		return ""
	}

	if !strings.HasPrefix(trimmed, "http://") && !strings.HasPrefix(trimmed, "https://") {
		return trimmed
	}

	parsed, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}

	host := strings.ToLower(parsed.Host)
	host = strings.TrimPrefix(host, "www.")

	switch host {
	case "youtu.be":
		id := strings.Trim(parsed.Path, "/")
		if id != "" {
			return id
		}
	case "youtube.com", "m.youtube.com", "youtube-nocookie.com":
		if id := strings.TrimSpace(parsed.Query().Get("v")); id != "" {
			return id
		}
		parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
		if len(parts) >= 2 {
			switch parts[0] {
			case "shorts", "embed", "live":
				return strings.TrimSpace(parts[1])
			}
		}
	}

	return ""
}

func configPruningDisabled(d *Downloader) bool {
	d.config.RLock()
	defer d.config.RUnlock()
	return d.config.DisablePruning
}

func getDefaultRetentionDays(d *Downloader) int {
	d.config.RLock()
	defer d.config.RUnlock()
	return d.config.RetentionDays
}

// notifyNewPendingVideos announces feed entries a channel picked up but will not
// download automatically. A scan that finds many at once (typically a channel's first
// backlog) sends one summary instead of a burst.
func notifyNewPendingVideos(cfg *Config, store *storage.Storage, ch storage.Channel, videos []VideoInfo) {
	if len(videos) == 0 {
		return
	}
	threshold := snapshotNotifications(cfg).PendingSummaryThreshold
	if threshold <= 0 {
		threshold = defaultPendingSummaryThreshold
	}
	base := NotificationEvent{
		Event: EventVideoPending, ChannelID: ch.ID, ChannelName: ch.Name,
		ChannelURL: ch.URL, ChannelThumbnailURL: ch.ThumbnailURL,
	}
	if len(videos) >= threshold {
		ev := base
		ev.Count = len(videos)
		notifyChannelEvent(cfg, store, ev, "")
		return
	}
	for _, v := range videos {
		ev := base
		ev.VideoID, ev.Title, ev.PublishDate, ev.Count = v.ID, v.Title, v.PublishTime, 1
		notifyChannelEvent(cfg, store, ev, "")
	}
}
