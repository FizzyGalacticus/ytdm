package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"ytdm/storage"
)

//go:embed static/*
var staticFiles embed.FS

// APIResponse is a generic response structure
type APIResponse struct {
	Success bool        `json:"success"`
	Message string      `json:"message,omitempty"`
	Data    interface{} `json:"data,omitempty"`
}

// APIServer holds the server state
type APIServer struct {
	config  *Config
	storage *storage.Storage
	server  *http.Server
	logs    *LogBuffer

	cookiesMu      sync.Mutex
	cookiesUpdates map[string]cookiesUpdateInfo // by site
}

// cookiesSourceWebUI is recorded when a cookies POST doesn't name its source.
const cookiesSourceWebUI = "web UI"

// StartAPIServer starts the HTTP API server
func StartAPIServer(ctx context.Context, config *Config, store *storage.Storage, logs *LogBuffer) {
	api := &APIServer{
		config:  config,
		storage: store,
		logs:    logs,
	}

	api.server = &http.Server{
		Addr:    fmt.Sprintf(":%d", config.APIPort),
		Handler: api.routes(),
	}

	// Start server in goroutine
	go func() {
		log.Printf("API server listening on :%d", config.APIPort)
		if err := api.server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("API server error: %v", err)
		}
	}()

	// Wait for context cancellation
	<-ctx.Done()

	// Graceful shutdown
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := api.server.Shutdown(shutdownCtx); err != nil {
		log.Printf("API server shutdown error: %v", err)
	}
	log.Println("API server stopped")
}

// routes registers the API endpoints and the embedded web UI.
func (api *APIServer) routes() http.Handler {
	mux := http.NewServeMux()

	// API endpoints
	mux.HandleFunc("/api/channels", api.handleChannels)
	mux.HandleFunc("/api/channels/", api.handleChannelByID)
	mux.HandleFunc("/api/duplicates", api.handleDuplicates)
	mux.HandleFunc("/api/imports", api.handleImports)
	mux.HandleFunc("/api/imports/scan", api.handleImportScan)
	mux.HandleFunc("/api/videos/convert-to-channel", api.handleConvertToChannel)
	mux.HandleFunc("/api/videos", api.handleVideos)
	mux.HandleFunc("/api/videos/", api.handleVideoByID)
	mux.HandleFunc("/api/config", api.handleConfig)
	mux.HandleFunc("/api/cookies", api.handleCookies)
	mux.HandleFunc("/api/cookies/clear", api.handleClearCookies)
	mux.HandleFunc("/api/status", api.handleStatus)
	mux.HandleFunc("/api/downloads", api.handleDownloads)
	mux.HandleFunc("/api/downloads/recent", api.handleRecentDownloads)
	mux.HandleFunc("/health", api.handleHealth)
	mux.HandleFunc("/api/ping", api.handlePing)
	mux.HandleFunc("/api/logs", api.handleLogs)
	mux.HandleFunc("/api/notifications/test", api.handleNotificationTest)
	mux.HandleFunc("/api/database", api.handleDatabase)
	mux.HandleFunc("/api/database/migrate", api.handleDatabaseMigrate)
	mux.HandleFunc("/api/extension", api.handleExtension)
	mux.HandleFunc("/extension/", api.handleExtensionDownload)

	// Static file server from embedded files
	staticFS, err := fs.Sub(staticFiles, "static")
	if err != nil {
		log.Fatalf("Failed to load embedded static files: %v", err)
	}
	fs := http.FileServer(http.FS(staticFS))
	mux.Handle("/", fs)

	return mux
}

// handleLogs returns recent in-memory log lines
func (api *APIServer) handleLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		api.sendError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	entries := []string{}
	structuredEntries := []LogEntry{}
	scopes := []LogScope{}
	scopeType := strings.TrimSpace(r.URL.Query().Get("scope_type"))
	scopeID := strings.TrimSpace(r.URL.Query().Get("scope_id"))
	if api.logs != nil {
		structuredEntries = api.logs.GetStructuredEntries(scopeType, scopeID)
		entries = make([]string, 0, len(structuredEntries))
		for _, entry := range structuredEntries {
			entries = append(entries, entry.Line)
		}

		// Start with scopes that have log entries, then fill in any remaining channels.
		logScopes := api.logs.GetScopes()
		seen := make(map[string]bool, len(logScopes))
		for _, s := range logScopes {
			seen[s.Type+":"+s.ID] = true
		}
		scopes = logScopes
		for _, ch := range api.storage.GetChannels() {
			if !seen["channel:"+ch.ID] {
				scopes = append(scopes, LogScope{Type: "channel", ID: ch.ID, Name: ch.Name})
			}
		}
		sort.Slice(scopes, func(i, j int) bool {
			ni, nj := scopes[i].Name, scopes[j].Name
			if ni == "" {
				ni = scopes[i].ID
			}
			if nj == "" {
				nj = scopes[j].ID
			}
			return strings.ToLower(ni) < strings.ToLower(nj)
		})
	}

	api.sendSuccess(w, map[string]interface{}{
		"entries":            entries,
		"structured_entries": structuredEntries,
		"scopes":             scopes,
		"count":              len(entries),
	})
}

// handleChannels handles GET and POST for channels
func (api *APIServer) handleChannels(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		api.getChannels(w, r)
	case http.MethodPost:
		api.addChannel(w, r)
	default:
		api.sendError(w, http.StatusMethodNotAllowed, "Method not allowed")
	}
}

// getChannels returns all channels
func (api *APIServer) getChannels(w http.ResponseWriter, r *http.Request) {
	channels := api.storage.GetChannels()
	api.sendSuccess(w, channels)
}

// addChannel adds a new channel
func (api *APIServer) addChannel(w http.ResponseWriter, r *http.Request) {
	var channel storage.Channel
	if err := json.NewDecoder(r.Body).Decode(&channel); err != nil {
		api.sendError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	if err := resolveNewChannelLinks(NewDownloader(api.config), &channel); err != nil {
		api.sendError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Use default retention if not specified
	if channel.RetentionDays == 0 {
		channel.RetentionDays = api.config.RetentionDays
	}

	// Use default format if not specified
	if channel.VideoFormat == "" {
		channel.VideoFormat = api.config.DefaultVideoFormat
	}

	if err := api.storage.AddChannel(channel); err != nil {
		api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to add channel: %v", err))
		return
	}

	logScopef("channel", channel.ID, channel.Name, "Channel added via API: %s", channel.Name)
	api.sendSuccess(w, channel)
}

// handleChannelByID handles DELETE and PUT for a specific channel
func (api *APIServer) handleChannelByID(w http.ResponseWriter, r *http.Request) {
	// Extract ID from path
	parts := strings.Split(r.URL.Path, "/")
	if len(parts) < 4 {
		api.sendError(w, http.StatusBadRequest, "Invalid channel ID")
		return
	}
	id := parts[3]

	// Handle channel downloaded-video subresource: /api/channels/{id}/videos/{videoId}
	if len(parts) >= 6 && parts[4] == "videos" {
		videoID := parts[5]
		switch r.Method {
		case http.MethodPut:
			api.updateChannelDownloadedVideo(w, r, id, videoID)
		case http.MethodDelete:
			api.deleteChannelDownloadedVideo(w, id, videoID)
		default:
			api.sendError(w, http.StatusMethodNotAllowed, "Method not allowed")
		}
		return
	}

	// Handle manual feed-video download: POST /api/channels/{id}/feed-videos/{videoId}/download
	if len(parts) >= 7 && parts[4] == "feed-videos" && parts[6] == "download" {
		videoID := parts[5]
		if r.Method == http.MethodPost {
			api.handleManualFeedVideoDownload(w, r, id, videoID)
		} else {
			api.sendError(w, http.StatusMethodNotAllowed, "Method not allowed")
		}
		return
	}

	// Handle feed-video dismissal: POST /api/channels/{id}/feed-videos/{videoId}/dismiss
	if len(parts) >= 7 && parts[4] == "feed-videos" && parts[6] == "dismiss" {
		videoID := parts[5]
		if r.Method == http.MethodPost {
			api.handleDismissFeedVideo(w, r, id, videoID)
		} else {
			api.sendError(w, http.StatusMethodNotAllowed, "Method not allowed")
		}
		return
	}

	// Handle dismiss-all: POST /api/channels/{id}/feed-videos/dismiss-all
	if len(parts) >= 6 && parts[4] == "feed-videos" && parts[5] == "dismiss-all" {
		if r.Method == http.MethodPost {
			api.handleDismissAllFeedVideos(w, r, id)
		} else {
			api.sendError(w, http.StatusMethodNotAllowed, "Method not allowed")
		}
		return
	}

	// Handle merging: POST /api/channels/{id}/merge
	if len(parts) == 5 && parts[4] == "merge" {
		api.handleMergeChannel(w, r, id)
		return
	}

	// Handle channel links: POST /api/channels/{id}/links, DELETE /api/channels/{id}/links/{source}
	if len(parts) >= 5 && parts[4] == "links" {
		source := ""
		if len(parts) >= 6 {
			source = parts[5]
		}
		api.handleChannelLinks(w, r, id, source)
		return
	}

	switch r.Method {
	case http.MethodDelete:
		if target, ok := api.storage.GetChannel(id); ok {
			downloader := NewDownloader(api.config)
			if err := downloader.RemoveChannelResources(target); err != nil {
				api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to remove channel resources: %v", err))
				return
			}
		}

		if err := api.storage.RemoveChannel(id); err != nil {
			api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to remove channel: %v", err))
			return
		}
		logScopef("channel", id, id, "Channel removed via API: %s", id)
		api.sendSuccess(w, map[string]string{"id": id})
	case http.MethodPut:
		api.updateChannel(w, r, id)
	default:
		api.sendError(w, http.StatusMethodNotAllowed, "Method not allowed")
	}
}

// updateChannelDownloadedVideo updates per-downloaded-video settings for a channel entry.
func (api *APIServer) updateChannelDownloadedVideo(w http.ResponseWriter, r *http.Request, channelID, videoID string) {
	var updateData struct {
		DisablePruning bool `json:"disable_pruning"`
	}

	if err := json.NewDecoder(r.Body).Decode(&updateData); err != nil {
		api.sendError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	if err := api.storage.UpdateChannelDownloadedVideoPruning(channelID, videoID, updateData.DisablePruning); err != nil {
		api.sendError(w, http.StatusNotFound, fmt.Sprintf("Failed to update channel downloaded video: %v", err))
		return
	}

	logScopef("channel", channelID, channelID, "Channel downloaded video updated via API: channel=%s video=%s disable_pruning=%v", channelID, videoID, updateData.DisablePruning)
	api.sendSuccess(w, map[string]interface{}{
		"channel_id":      channelID,
		"video_id":        videoID,
		"disable_pruning": updateData.DisablePruning,
	})
}

// updateChannel updates channel settings (retention days, pruning, cutoff date, video quality, video format, shorts preference, auto-download)
func (api *APIServer) updateChannel(w http.ResponseWriter, r *http.Request, id string) {
	var updateData struct {
		RetentionDays    int       `json:"retention_days"`
		DisablePruning   bool      `json:"disable_pruning"`
		CutoffDate       time.Time `json:"cutoff_date"`
		VideoQuality     string    `json:"video_quality"`
		VideoFormat      string    `json:"video_format"`
		DownloadShorts   bool      `json:"download_shorts"`
		SkipAutoDownload bool      `json:"skip_auto_download"`
		// Pointer so clients that predate the field don't silently re-enable
		// notifications for a channel that opted out.
		DisableNotifications *bool `json:"disable_notifications"`
	}

	if err := json.NewDecoder(r.Body).Decode(&updateData); err != nil {
		api.sendError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	if err := api.storage.UpdateChannel(id, updateData.RetentionDays, updateData.DisablePruning, updateData.CutoffDate, updateData.VideoQuality, updateData.VideoFormat, updateData.DownloadShorts, updateData.SkipAutoDownload); err != nil {
		api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to update channel: %v", err))
		return
	}
	if updateData.DisableNotifications != nil {
		if err := api.storage.SetChannelNotificationsDisabled(id, *updateData.DisableNotifications); err != nil {
			api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to update channel notifications: %v", err))
			return
		}
	}

	logScopef("channel", id, id, "Channel updated via API: %s", id)
	api.sendSuccess(w, map[string]string{"id": id})
}

// deleteChannelDownloadedVideo deletes one of a channel's downloaded videos from disk. Like
// a pruned one, it isn't downloaded again. Asking for it works even if pruning is off.
func (api *APIServer) deleteChannelDownloadedVideo(w http.ResponseWriter, channelID, videoID string) {
	// Importing and settling duplicates work on the same files.
	importShared.files.Lock()
	defer importShared.files.Unlock()

	ch, ok := api.storage.GetChannel(channelID)
	if !ok {
		api.sendError(w, http.StatusNotFound, "Channel not found")
		return
	}
	if !slices.ContainsFunc(ch.DownloadedVideos, func(v storage.DownloadedVideo) bool { return v.ID == videoID }) {
		api.sendError(w, http.StatusNotFound, "Downloaded video not found")
		return
	}
	if downloads.Has(videoID) {
		api.sendError(w, http.StatusConflict, "This video is downloading. Try again when it's done")
		return
	}
	if err := NewDownloader(api.config).RemoveVideoResources(storage.Video{ID: videoID}); err != nil {
		api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to delete the video's files: %v", err))
		return
	}
	if err := api.storage.RemoveDownloadedVideo(channelID, videoID); err != nil {
		api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to delete video: %v", err))
		return
	}
	logScopef("channel", ch.ID, ch.Name, "Downloaded video deleted via API: %s", videoID)
	api.sendSuccess(w, map[string]string{"video_id": videoID, "message": "Video deleted"})
}

// handleManualFeedVideoDownload triggers a manual download for a specific feed video.
// The download runs asynchronously; a 200 response means the job was queued.
func (api *APIServer) handleManualFeedVideoDownload(w http.ResponseWriter, r *http.Request, channelID, videoID string) {
	ch, ok := api.storage.GetChannel(channelID)
	if !ok {
		api.sendError(w, http.StatusNotFound, "Channel not found")
		return
	}

	var feedVideo *storage.FeedVideo
	for _, fv := range ch.FeedVideos {
		if fv.ID == videoID {
			v := fv
			feedVideo = &v
			break
		}
	}
	if feedVideo == nil {
		api.sendError(w, http.StatusNotFound, "Feed video not found or already downloaded")
		return
	}

	fv := *feedVideo
	tracked := ActiveDownload{VideoID: fv.ID, Title: fv.Title, ScopeType: "channel", ScopeID: ch.ID, ScopeName: ch.Name, Manual: true}
	if !downloads.Start(tracked) {
		api.sendError(w, http.StatusConflict, "This video is already downloading")
		return
	}
	go func() {
		defer downloads.Finish(fv.ID)
		dl := NewDownloader(api.config)
		result, err := dl.DownloadVideoWithOptions(fv.URL, fv.ID, ch.Name, ch.VideoQuality, ch.VideoFormat, true, false, downloadOptionsFor(fv.ID))
		if err != nil {
			logScopef("channel", ch.ID, ch.Name, "Manual download failed for video %s: %v", fv.ID, err)
			if setErr := api.storage.SetChannelVideoError(ch.ID, fv.ID, fmt.Sprintf("Manual download of %q failed: %v", fv.Title, err)); setErr != nil {
				log.Printf("Failed to set channel error after manual download failure: %v", setErr)
			}
			return
		}
		if result != nil && result.Skipped {
			logScopef("channel", ch.ID, ch.Name, "Manual download skipped for video %s: %s", fv.ID, result.SkipReason)
			return
		}
		if err := api.storage.MarkVideoAsDownloaded(ch.ID, fv.ID, fv.Title, fv.PublishedAt); err != nil {
			logScopef("channel", ch.ID, ch.Name, "Failed to mark manually downloaded video %s: %v", fv.ID, err)
		}
		if err := api.storage.RemoveFeedVideo(ch.ID, fv.ID); err != nil {
			logScopef("channel", ch.ID, ch.Name, "Failed to remove feed video %s after manual download: %v", fv.ID, err)
		}
		if result != nil && result.ChannelIcon != "" {
			if err := api.storage.SetChannelThumbnailIfEmpty(ch.ID, result.ChannelIcon); err != nil {
				logScopef("channel", ch.ID, ch.Name, "Failed to update thumbnail after manual download: %v", err)
			}
		}
		logScopef("channel", ch.ID, ch.Name, "Manual download completed for video %s (%s)", fv.ID, fv.Title)
		ev := downloadedEvent(result, fv.ID, fv.Title, fv.PublishedAt)
		ev.ChannelID, ev.ChannelName = ch.ID, ch.Name
		notifyChannelEvent(api.config, api.storage, ev, "")
	}()

	logScopef("channel", ch.ID, ch.Name, "Manual download queued for video %s (%s)", fv.ID, fv.Title)
	api.sendSuccess(w, map[string]string{"video_id": fv.ID, "message": "Download started"})
}

// handleDismissFeedVideo permanently dismisses a pending feed video: it is removed
// from the channel's pending list and recorded as pruned so it is never re-downloaded
// or re-surfaced by future RSS scans.
func (api *APIServer) handleDismissFeedVideo(w http.ResponseWriter, r *http.Request, channelID, videoID string) {
	var feedVideo *storage.FeedVideo
	if ch, ok := api.storage.GetChannel(channelID); ok {
		for _, fv := range ch.FeedVideos {
			if fv.ID == videoID {
				v := fv
				feedVideo = &v
			}
		}
	}
	if feedVideo == nil {
		api.sendError(w, http.StatusNotFound, "Feed video not found")
		return
	}

	if err := api.storage.AddPrunedVideo(channelID, videoID, feedVideo.PublishedAt); err != nil {
		api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to dismiss video: %v", err))
		return
	}
	if err := api.storage.RemoveFeedVideo(channelID, videoID); err != nil {
		api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to dismiss video: %v", err))
		return
	}

	logScopef("channel", channelID, channelID, "Feed video dismissed via API: %s", videoID)
	api.sendSuccess(w, map[string]string{"video_id": videoID, "message": "Video dismissed"})
}

// handleDismissAllFeedVideos permanently dismisses every pending feed video for a
// channel in one action: each is treated as pruned so it is never re-downloaded or
// re-surfaced by future RSS scans.
func (api *APIServer) handleDismissAllFeedVideos(w http.ResponseWriter, r *http.Request, channelID string) {
	count, err := api.storage.DismissAllFeedVideos(channelID)
	if err != nil {
		api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to dismiss videos: %v", err))
		return
	}

	logScopef("channel", channelID, channelID, "All pending feed videos dismissed via API: %d video(s)", count)
	api.sendSuccess(w, map[string]interface{}{
		"channel_id":      channelID,
		"dismissed_count": count,
		"message":         fmt.Sprintf("Dismissed %d video(s)", count),
	})
}

// handleConvertToChannel converts a group of individual video entries into a channel subscription.
// The individual video files remain on disk; only the storage entries are migrated.
func (api *APIServer) handleConvertToChannel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		api.sendError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	var req struct {
		UploaderName  string   `json:"uploader_name"`
		UploaderID    string   `json:"uploader_id"`
		VideoIDs      []string `json:"video_ids"`
		VideoQuality  string   `json:"video_quality"`
		VideoFormat   string   `json:"video_format"`
		RetentionDays int      `json:"retention_days"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		api.sendError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	if len(req.VideoIDs) == 0 {
		api.sendError(w, http.StatusBadRequest, "No video IDs provided")
		return
	}
	if req.UploaderID == "" {
		api.sendError(w, http.StatusBadRequest, "Uploader ID is required")
		return
	}

	// Collect DownloadedVideos entries from the individual video records so the
	// new channel does not re-download content that is already on disk.
	allVideos := api.storage.GetVideos()
	videoMap := make(map[string]storage.Video, len(allVideos))
	for _, v := range allVideos {
		videoMap[v.ID] = v
	}

	var downloadedVideos []storage.DownloadedVideo
	// A video that hasn't finished downloading yet has no DownloadedVideos entry to
	// carry over; without an explicit pending record it would just be dropped by the
	// RemoveVideo calls below -- silently losing its tracking rather than moving it,
	// exactly the kind of data loss "convert to channel" must never cause. It becomes a
	// normal pending FeedVideo under the destination channel instead, so the next scan
	// picks it up and downloads it using the channel's own settings.
	var pendingVideos []storage.FeedVideo
	var earliestPublishDate time.Time
	// Only inherit the no-prune flag if every video being converted has it set;
	// a single prunable video means the channel should remain prunable.
	disablePruning := true
	matchedAny := false
	for _, videoID := range req.VideoIDs {
		if v, ok := videoMap[videoID]; ok {
			matchedAny = true
			// A video's own DisablePruning flag only ever gated its whole standalone
			// prune cycle; it was never stamped onto its DownloadedVideo records. Do
			// that here so per-video protection survives the move into a channel,
			// where pruning is decided per-record rather than per-video.
			for _, dv := range v.DownloadedVideos {
				if v.DisablePruning {
					dv.DisablePruning = true
				}
				downloadedVideos = append(downloadedVideos, dv)
				if !dv.PublishDate.IsZero() && (earliestPublishDate.IsZero() || dv.PublishDate.Before(earliestPublishDate)) {
					earliestPublishDate = dv.PublishDate
				}
			}
			if len(v.DownloadedVideos) == 0 {
				url := v.URL
				if url == "" {
					url = normalizeChannelVideoURL(v.ID)
				}
				pendingVideos = append(pendingVideos, storage.FeedVideo{
					ID:      v.ID,
					Title:   v.Title,
					URL:     url,
					AddedAt: v.AddedDate,
				})
			}
			if !v.DisablePruning {
				disablePruning = false
			}
		}
	}
	if !matchedAny {
		disablePruning = false
	}

	var channelURL string
	switch {
	case storage.SourceForID(req.UploaderID) == sitePatreon:
		channelURL = "https://www.patreon.com/m/" + storage.PatreonNumber(req.UploaderID)
	case strings.HasPrefix(req.UploaderID, "UC"):
		channelURL = "https://www.youtube.com/channel/" + req.UploaderID
	case strings.HasPrefix(req.UploaderID, "@"):
		channelURL = "https://www.youtube.com/" + req.UploaderID
	default:
		channelURL = "https://www.youtube.com/channel/" + req.UploaderID
	}

	channelName := req.UploaderName
	if channelName == "" {
		channelName = req.UploaderID
	}

	dl := NewDownloader(api.config)

	var channelID string
	if storage.SourceForID(req.UploaderID) == sitePatreon {
		channelID = req.UploaderID
	} else if extractedID, err := extractChannelID(channelURL); err == nil && strings.HasPrefix(extractedID, "UC") {
		channelID = extractedID
	} else {
		resolvedID, resolveErr := dl.ResolveChannelID(channelURL)
		if resolveErr == nil && resolvedID != "" {
			channelID = resolvedID
		} else {
			channelID = extractIDFromURL(channelURL)
			if resolveErr != nil {
				log.Printf("Warning: failed to resolve channel ID for %s, using fallback %s: %v", channelURL, channelID, resolveErr)
			}
		}
	}

	if channelID == "" {
		api.sendError(w, http.StatusBadRequest, "Could not determine channel ID from uploader ID")
		return
	}

	if api.storage.HasChannel(channelID) {
		// Channel already exists: merge pre-tracked downloads then remove individual entries.
		if len(downloadedVideos) > 0 {
			if err := api.storage.MergeChannelDownloadedVideos(channelID, downloadedVideos); err != nil {
				api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to merge channel videos: %v", err))
				return
			}
		}
		if len(pendingVideos) > 0 {
			if err := api.storage.MergeChannelPendingVideos(channelID, pendingVideos); err != nil {
				api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to merge pending videos: %v", err))
				return
			}
		}
		logScopef("channel", channelID, channelName, "Merged %d pre-tracked video(s) and %d pending video(s) into existing channel during convert-to-channel", len(downloadedVideos), len(pendingVideos))
		for _, videoID := range req.VideoIDs {
			if err := api.storage.RemoveVideo(videoID); err != nil {
				log.Printf("Warning: failed to remove video entry %s during convert-to-channel merge: %v", videoID, err)
			}
		}
		if ch, ok := api.storage.GetChannel(channelID); ok {
			api.sendSuccess(w, ch)
			return
		}
		api.sendSuccess(w, map[string]string{"id": channelID})
		return
	}

	retentionDays := req.RetentionDays
	if retentionDays == 0 {
		retentionDays = api.config.RetentionDays
	}
	videoFormat := req.VideoFormat
	if videoFormat == "" {
		videoFormat = api.config.DefaultVideoFormat
	}

	channelDir := filepath.Join(api.config.DownloadDir, sanitizeFilename(channelName))
	thumbnailURL := dl.GetChannelThumbnailFromInfoJSON(channelDir)

	cutoffDate := earliestPublishDate
	if cutoffDate.IsZero() {
		cutoffDate = time.Now()
	}

	channel := storage.Channel{
		ID:               channelID,
		URL:              channelURL,
		Name:             channelName,
		RetentionDays:    retentionDays,
		DisablePruning:   disablePruning,
		VideoQuality:     req.VideoQuality,
		VideoFormat:      videoFormat,
		ThumbnailURL:     thumbnailURL,
		DownloadedVideos: downloadedVideos,
		FeedVideos:       pendingVideos,
		CutoffDate:       cutoffDate,
	}

	if err := api.storage.AddChannel(channel); err != nil {
		api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to add channel: %v", err))
		return
	}

	logScopef("channel", channel.ID, channel.Name, "Channel created via convert-to-channel: %s (%d downloaded, %d pending video(s) pre-tracked)", channel.Name, len(downloadedVideos), len(pendingVideos))

	for _, videoID := range req.VideoIDs {
		if err := api.storage.RemoveVideo(videoID); err != nil {
			log.Printf("Warning: failed to remove video entry %s during convert-to-channel: %v", videoID, err)
		}
	}

	api.sendSuccess(w, channel)
}

// handleVideos handles GET and POST for videos
func (api *APIServer) handleVideos(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		api.getVideos(w, r)
	case http.MethodPost:
		api.addVideo(w, r)
	default:
		api.sendError(w, http.StatusMethodNotAllowed, "Method not allowed")
	}
}

// getVideos returns all videos
func (api *APIServer) getVideos(w http.ResponseWriter, r *http.Request) {
	videos := api.storage.GetVideos()
	api.sendSuccess(w, videos)
}

// addVideo adds a new video
func (api *APIServer) addVideo(w http.ResponseWriter, r *http.Request) {
	var video storage.Video
	if err := json.NewDecoder(r.Body).Decode(&video); err != nil {
		api.sendError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	if video.AddedDate.IsZero() {
		video.AddedDate = time.Now().UTC()
	}

	if postID := patreonPostID(video.URL); postID != "" {
		api.addPatreonPost(w, video, postID)
		return
	}

	// Generate ID from URL if not provided
	if video.ID == "" {
		video.ID = extractYouTubeVideoID(video.URL)
		if video.ID == "" {
			video.ID = extractIDFromURL(video.URL)
		}
	}

	// Re-adding a standalone video that's already tracked is a no-op (the browser
	// extension's one-click button makes repeats likely). Checked before any metadata
	// fetch so it's cheap, and so it doesn't fall through to a duplicate-row insert error.
	if video.ID != "" && api.storage.HasVideo(video.ID) {
		api.sendSuccess(w, map[string]any{"video_id": video.ID, "already_tracked": true, "message": "Video is already being tracked"})
		return
	}

	// Fetch video title/uploader via oEmbed first, then fall back to yt-dlp.
	var fetchedInfo *VideoInfo
	if video.Title == "" {
		downloader := NewDownloader(api.config)

		if liteInfo, liteErr := downloader.GetVideoInfoLite(video.URL); liteErr == nil {
			fetchedInfo = liteInfo
			video.Title = strings.TrimSpace(liteInfo.Title)
			if video.ID == "" && strings.TrimSpace(liteInfo.ID) != "" {
				video.ID = strings.TrimSpace(liteInfo.ID)
			}
			if video.Uploader == "" {
				video.Uploader = strings.TrimSpace(liteInfo.Uploader)
			}
			if video.UploaderID == "" {
				video.UploaderID = strings.TrimSpace(liteInfo.UploaderID)
			}
		} else {
			info, err := downloader.GetVideoInfo(video.URL)
			if err != nil {
				api.sendError(w, http.StatusBadRequest, fmt.Sprintf("Failed to fetch video info: %v", err))
				return
			}
			fetchedInfo = info
			video.Title = strings.TrimSpace(info.Title)
			if video.ID == "" || video.ID == extractIDFromURL(video.URL) {
				video.ID = strings.TrimSpace(info.ID) // Use the more reliable ID from yt-dlp
			}
			if video.Uploader == "" {
				video.Uploader = strings.TrimSpace(info.Uploader)
			}
			if video.UploaderID == "" {
				video.UploaderID = strings.TrimSpace(info.UploaderID)
			}
		}

		if video.Title == "" {
			api.sendError(w, http.StatusBadRequest, "Failed to determine video title")
			return
		}
	}

	api.applyVideoDefaults(&video)

	// If the uploader's channel is already tracked, this video belongs under
	// that channel rather than as a standalone individual-video entry. UploaderID
	// alone is not reliable for this check: oEmbed and modern yt-dlp both commonly
	// report the @handle form rather than the canonical UC... ID that tracked
	// channels are keyed by, so resolve a canonical ID before matching.
	canonicalChannelID, resolvedInfo := api.resolveCanonicalChannelID(video.URL, fetchedInfo, video.UploaderID)
	if resolvedInfo != nil {
		fetchedInfo = resolvedInfo
	}
	if canonicalChannelID != "" && api.storage.HasChannel(canonicalChannelID) {
		api.addVideoUnderTrackedChannel(w, video, canonicalChannelID, fetchedInfo)
		return
	}

	if err := api.storage.AddVideo(video); err != nil {
		api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to add video: %v", err))
		return
	}

	logScopef("video", video.ID, video.Title, "Video added via API: %s", video.Title)
	api.sendSuccess(w, video)
}

// applyVideoDefaults fills the settings a new individual video leaves out.
func (api *APIServer) applyVideoDefaults(video *storage.Video) {
	if video.RetentionDays == 0 {
		video.RetentionDays = api.config.RetentionDays
	}
	if video.VideoFormat == "" {
		video.VideoFormat = api.config.DefaultVideoFormat
	}
	// Explicit single-video requests should not be blocked by shorts filtering.
	video.DownloadShorts = true
}

// addPatreonPost adds the video in a Patreon post, or each of them when there are several.
// A video goes under its channel when that's tracked, like any other added video.
func (api *APIServer) addPatreonPost(w http.ResponseWriter, request storage.Video, postID string) {
	if api.storage.HasVideo(postID) {
		api.sendSuccess(w, map[string]any{"video_id": postID, "already_tracked": true, "message": "Video is already being tracked"})
		return
	}
	post, err := NewDownloader(api.config).GetPatreonPost(postID)
	if err != nil {
		api.sendError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(post.Videos) == 0 {
		message := "This Patreon post has no video"
		if post.Locked {
			message = "This Patreon post is locked. Sync or paste cookies from an account that can view it"
		}
		api.sendError(w, http.StatusBadRequest, message)
		return
	}

	var first any
	for i := range post.Videos {
		info := post.Videos[i]
		video := request
		video.ID, video.URL = info.ID, storage.VideoURL(info.ID)
		if video.Title == "" || len(post.Videos) > 1 {
			video.Title = info.Title
		}
		if video.Title == "" {
			video.Title = info.ID
		}
		video.Uploader, video.UploaderID = info.Uploader, info.UploaderID
		api.applyVideoDefaults(&video)

		result, err := api.trackPatreonVideo(video, &info)
		if err != nil {
			api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to add video: %v", err))
			return
		}
		if first == nil {
			first = result
		}
	}
	api.sendSuccess(w, first)
}

func (api *APIServer) trackPatreonVideo(video storage.Video, info *VideoInfo) (any, error) {
	if api.storage.HasVideo(video.ID) {
		return map[string]any{"video_id": video.ID, "already_tracked": true, "message": "Video is already being tracked"}, nil
	}
	if info.ChannelID != "" && api.storage.HasChannel(info.ChannelID) {
		return api.trackVideoUnderChannel(video, info.ChannelID, info)
	}
	if err := api.storage.AddVideo(video); err != nil {
		return nil, err
	}
	logScopef("video", video.ID, video.Title, "Video added via API: %s", video.Title)
	return video, nil
}

// resolveCanonicalChannelID returns a canonical (UC...) channel ID for a video, reusing
// already-fetched metadata when possible. oEmbed's author_url and yt-dlp's own uploader_id
// commonly report the @handle form rather than the canonical ID that tracked channels are
// keyed by, so a dedicated yt-dlp lookup (whose result is returned for callers to reuse,
// e.g. for publish date) is used only when the info on hand doesn't already have one.
func (api *APIServer) resolveCanonicalChannelID(videoURL string, info *VideoInfo, uploaderID string) (string, *VideoInfo) {
	if info != nil && strings.HasPrefix(info.ChannelID, "UC") {
		return info.ChannelID, nil
	}
	if strings.HasPrefix(uploaderID, "UC") {
		return uploaderID, nil
	}

	downloader := NewDownloader(api.config)
	fullInfo, err := downloader.GetVideoInfo(videoURL)
	if err != nil {
		return "", nil
	}
	if strings.HasPrefix(fullInfo.ChannelID, "UC") {
		return fullInfo.ChannelID, fullInfo
	}
	if strings.HasPrefix(fullInfo.UploaderID, "UC") {
		return fullInfo.UploaderID, fullInfo
	}
	return "", fullInfo
}

// addVideoUnderTrackedChannel handles a manually-added video whose uploader channel is
// already tracked: it registers the video against that channel and downloads it using
// the channel's quality/format settings, rather than creating a separate individual entry.
func (api *APIServer) addVideoUnderTrackedChannel(w http.ResponseWriter, video storage.Video, channelID string, fetchedInfo *VideoInfo) {
	result, err := api.trackVideoUnderChannel(video, channelID, fetchedInfo)
	if err != nil {
		api.sendError(w, http.StatusInternalServerError, err.Error())
		return
	}
	api.sendSuccess(w, result)
}

func (api *APIServer) trackVideoUnderChannel(video storage.Video, channelID string, fetchedInfo *VideoInfo) (map[string]any, error) {
	// The video may already be tracked under this channel -- downloaded, or (just as
	// importantly) pruned, meaning it was deliberately handled once already and must
	// never be redownloaded (see storage.AddPrunedVideo). Re-pasting a URL the app has
	// already seen must be a no-op, not a fresh download attempt.
	if api.storage.IsVideoDownloaded(channelID, video.ID) {
		logScopef("channel", channelID, channelID, "Manual add-video skipped for %s: already downloaded or pruned under this channel", video.ID)
		return map[string]any{"video_id": video.ID, "channel_id": channelID, "already_tracked": true, "message": "Video is already tracked under this channel"}, nil
	}

	var channelName, quality, format string
	if ch, ok := api.storage.GetChannel(channelID); ok {
		channelID = ch.ID
		channelName = ch.Name
		quality = ch.VideoQuality
		format = ch.VideoFormat
	}

	publishTime := time.Time{}
	if fetchedInfo != nil {
		publishTime = fetchedInfo.PublishTime
	}
	if publishTime.IsZero() {
		downloader := NewDownloader(api.config)
		if info, err := downloader.GetVideoInfo(video.URL); err == nil {
			publishTime = info.PublishTime
		}
	}

	feedVideo := storage.FeedVideo{
		ID:          video.ID,
		Title:       video.Title,
		URL:         normalizeChannelVideoURL(video.ID),
		PublishedAt: publishTime,
		AddedAt:     time.Now().UTC(),
	}

	if err := api.storage.UpsertFeedVideo(channelID, feedVideo); err != nil {
		return nil, fmt.Errorf("failed to add video under channel: %v", err)
	}

	disablePruning := video.DisablePruning

	tracked := ActiveDownload{VideoID: feedVideo.ID, Title: feedVideo.Title, ScopeType: "channel", ScopeID: channelID, ScopeName: channelName, Manual: true}
	if !downloads.Start(tracked) {
		logScopef("channel", channelID, channelName, "Video %s added under tracked channel; a download for it is already running", feedVideo.ID)
		return map[string]any{"video_id": feedVideo.ID, "channel_id": channelID, "message": "Video added under existing channel (already downloading)"}, nil
	}
	go func() {
		defer downloads.Finish(feedVideo.ID)
		dl := NewDownloader(api.config)
		result, err := dl.DownloadVideoWithOptions(feedVideo.URL, feedVideo.ID, channelName, quality, format, true, false, downloadOptionsFor(feedVideo.ID))
		if err != nil {
			logScopef("channel", channelID, channelName, "Manually added video download failed for %s: %v", feedVideo.ID, err)
			if setErr := api.storage.SetChannelVideoError(channelID, feedVideo.ID, fmt.Sprintf("Manual add-video download of %q failed: %v", feedVideo.Title, err)); setErr != nil {
				log.Printf("Failed to set channel error after manual add-video download failure: %v", setErr)
			}
			return
		}
		if result != nil && result.Skipped {
			logScopef("channel", channelID, channelName, "Manually added video download skipped for %s: %s", feedVideo.ID, result.SkipReason)
			return
		}
		if err := api.storage.MarkVideoAsDownloaded(channelID, feedVideo.ID, feedVideo.Title, feedVideo.PublishedAt); err != nil {
			logScopef("channel", channelID, channelName, "Failed to mark manually added video %s as downloaded: %v", feedVideo.ID, err)
		}
		if disablePruning {
			if err := api.storage.UpdateChannelDownloadedVideoPruning(channelID, feedVideo.ID, true); err != nil {
				logScopef("channel", channelID, channelName, "Failed to set disable_pruning for manually added video %s: %v", feedVideo.ID, err)
			}
		}
		if err := api.storage.RemoveFeedVideo(channelID, feedVideo.ID); err != nil {
			logScopef("channel", channelID, channelName, "Failed to remove feed video %s after manual add-video download: %v", feedVideo.ID, err)
		}
		if result != nil && result.ChannelIcon != "" {
			if err := api.storage.SetChannelThumbnailIfEmpty(channelID, result.ChannelIcon); err != nil {
				logScopef("channel", channelID, channelName, "Failed to update thumbnail after manual add-video download: %v", err)
			}
		}
		logScopef("channel", channelID, channelName, "Manually added video downloaded under channel: %s (%s)", feedVideo.ID, feedVideo.Title)
		ev := downloadedEvent(result, feedVideo.ID, feedVideo.Title, feedVideo.PublishedAt)
		ev.ChannelID, ev.ChannelName = channelID, channelName
		notifyChannelEvent(api.config, api.storage, ev, "")
	}()

	logScopef("channel", channelID, channelName, "Video added via API under tracked channel: %s (%s)", feedVideo.ID, feedVideo.Title)
	return map[string]any{"video_id": feedVideo.ID, "channel_id": channelID, "message": "Video added under existing channel"}, nil
}

// handleVideoByID handles DELETE and PUT for a specific video
func (api *APIServer) handleVideoByID(w http.ResponseWriter, r *http.Request) {
	// Extract ID from path
	parts := strings.Split(r.URL.Path, "/")
	if len(parts) < 4 {
		api.sendError(w, http.StatusBadRequest, "Invalid video ID")
		return
	}
	id := parts[3]

	switch r.Method {
	case http.MethodDelete:
		var target *storage.Video
		for _, v := range api.storage.GetVideos() {
			if v.ID == id {
				vv := v
				target = &vv
				break
			}
		}

		if target != nil {
			downloader := NewDownloader(api.config)
			if err := downloader.RemoveVideoResources(*target); err != nil {
				api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to remove video resources: %v", err))
				return
			}
		}

		if err := api.storage.RemoveVideo(id); err != nil {
			api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to remove video: %v", err))
			return
		}
		logScopef("video", id, id, "Video removed via API: %s", id)
		api.sendSuccess(w, map[string]string{"id": id})
	case http.MethodPut:
		api.updateVideo(w, r, id)
	default:
		api.sendError(w, http.StatusMethodNotAllowed, "Method not allowed")
	}
}

// updateVideo updates video settings (retention days, pruning, video quality, video format, shorts preference)
func (api *APIServer) updateVideo(w http.ResponseWriter, r *http.Request, id string) {
	var updateData struct {
		RetentionDays  int    `json:"retention_days"`
		DisablePruning bool   `json:"disable_pruning"`
		VideoQuality   string `json:"video_quality"`
		VideoFormat    string `json:"video_format"`
		DownloadShorts bool   `json:"download_shorts"`
	}

	if err := json.NewDecoder(r.Body).Decode(&updateData); err != nil {
		api.sendError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	if err := api.storage.UpdateVideo(id, updateData.RetentionDays, updateData.DisablePruning, updateData.VideoQuality, updateData.VideoFormat, true); err != nil {
		api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to update video: %v", err))
		return
	}

	logScopef("video", id, id, "Video updated via API: %s", id)
	api.sendSuccess(w, map[string]string{"id": id})
}

// handleConfig handles GET and PUT for configuration
func (api *APIServer) handleConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		api.getConfig(w, r)
	case http.MethodPut:
		api.updateConfig(w, r)
	default:
		api.sendError(w, http.StatusMethodNotAllowed, "Method not allowed")
	}
}

// getConfig returns the current configuration
func (api *APIServer) getConfig(w http.ResponseWriter, r *http.Request) {
	configData := map[string]interface{}{
		"check_interval_seconds":    api.config.CheckInterval,
		"retention_days":            api.config.RetentionDays,
		"disable_pruning":           api.config.DisablePruning,
		"download_dir":              api.config.DownloadDir,
		"media_server_download_dir": api.config.MediaServerDownloadDir,
		"file_name_pattern":         api.config.FileNamePattern,
		"api_port":                  api.config.APIPort,
		"max_concurrent_downloads":  api.config.MaxConcurrent,
		"default_video_format":      api.config.DefaultVideoFormat,
		"default_video_quality":     api.config.DefaultVideoQuality,
		"max_log_entries":           api.config.MaxLogEntries,
		"yt_dlp": map[string]interface{}{
			"path":                             api.config.YtDlp.Path,
			"update_interval_seconds":          api.config.YtDlp.UpdateInterval,
			"cookies_browser":                  api.config.YtDlp.CookiesBrowser,
			"cookies_file":                     api.config.YtDlp.CookiesFile,
			"patreon_cookies_file":             api.config.YtDlp.PatreonCookiesFile,
			"extractor_sleep_interval_seconds": api.config.YtDlp.ExtractorSleepInterval,
			"download_throughput_limit":        api.config.YtDlp.DownloadThroughputLimit,
			"restrict_filenames":               api.config.YtDlp.RestrictFilenames,
			"cache_dir":                        api.config.YtDlp.CacheDir,
		},
		"notifications":       snapshotNotifications(api.config),
		"notification_events": NotificationEvents,
	}
	api.config.RLock()
	configData["subtitles"] = api.config.Subtitles
	configData["import_files"] = api.config.ImportFiles
	api.config.RUnlock()
	api.sendSuccess(w, configData)
}

// updateConfig updates the configuration
func (api *APIServer) updateConfig(w http.ResponseWriter, r *http.Request) {
	var updates map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&updates); err != nil {
		api.sendError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	// Update config fields
	if val, ok := updates["check_interval_seconds"].(string); ok {
		api.config.CheckInterval = val
	}
	if val, ok := updates["retention_days"].(float64); ok {
		api.config.RetentionDays = int(val)
	}
	if val, ok := updates["disable_pruning"].(bool); ok {
		api.config.DisablePruning = val
	}
	if val, ok := updates["import_files"].(bool); ok {
		api.config.Lock()
		api.config.ImportFiles = val
		api.config.Unlock()
	}
	if val, ok := updates["download_dir"].(string); ok {
		api.config.DownloadDir = val
	}
	mediaDirChanged := false
	if val, ok := updates["media_server_download_dir"].(string); ok {
		val = strings.TrimSpace(val)
		if val != "" && !filepath.IsAbs(val) && !isWindowsAbsPath(val) {
			api.sendError(w, http.StatusBadRequest, "Media server download path must be an absolute path")
			return
		}
		api.config.Lock()
		mediaDirChanged = api.config.MediaServerDownloadDir != val
		api.config.MediaServerDownloadDir = val
		api.config.Unlock()
	}
	if val, ok := updates["file_name_pattern"].(string); ok {
		api.config.FileNamePattern = val
	}
	if val, ok := updates["max_concurrent_downloads"].(float64); ok {
		api.config.MaxConcurrent = int(val)
	}
	if val, ok := updates["default_video_format"].(string); ok {
		api.config.DefaultVideoFormat = val
	}
	if val, ok := updates["default_video_quality"].(string); ok {
		api.config.DefaultVideoQuality = val
	}
	if val, ok := updates["max_log_entries"].(float64); ok {
		api.config.MaxLogEntries = int(val)
	}
	if ytDlpRaw, ok := updates["yt_dlp"].(map[string]interface{}); ok {
		if val, ok := ytDlpRaw["path"].(string); ok {
			api.config.YtDlp.Path = val
		}
		if val, ok := ytDlpRaw["update_interval_seconds"].(string); ok {
			api.config.YtDlp.UpdateInterval = val
		}
		if val, ok := ytDlpRaw["cookies_browser"].(string); ok {
			api.config.YtDlp.CookiesBrowser = val
		}
		if val, ok := ytDlpRaw["cookies_file"].(string); ok {
			api.config.YtDlp.CookiesFile = val
		}
		if val, ok := ytDlpRaw["patreon_cookies_file"].(string); ok {
			api.config.YtDlp.PatreonCookiesFile = val
		}
		if val, ok := ytDlpRaw["extractor_sleep_interval_seconds"].(string); ok {
			api.config.YtDlp.ExtractorSleepInterval = val
		}
		if val, ok := ytDlpRaw["download_throughput_limit"].(string); ok {
			api.config.YtDlp.DownloadThroughputLimit = val
		}
		if val, ok := ytDlpRaw["restrict_filenames"].(bool); ok {
			api.config.YtDlp.RestrictFilenames = val
		}
		if val, ok := ytDlpRaw["cache_dir"].(string); ok {
			api.config.YtDlp.CacheDir = val
		}
	}

	if subsRaw, ok := updates["subtitles"].(map[string]interface{}); ok {
		subs := api.config.Subtitles
		if val, ok := subsRaw["enabled"].(bool); ok {
			subs.Enabled = val
		}
		if val, ok := subsRaw["auto_generated"].(bool); ok {
			subs.AutoGenerated = val
		}
		if val, ok := subsRaw["languages"].(string); ok {
			langs, err := normalizeSubtitleLanguages(val)
			if err != nil {
				api.sendError(w, http.StatusBadRequest, fmt.Sprintf("Invalid subtitle languages: %v", err))
				return
			}
			subs.Languages = langs
		}
		api.config.Lock()
		api.config.Subtitles = subs
		api.config.Unlock()
	}

	if raw, ok := updates["notifications"]; ok {
		encoded, err := json.Marshal(raw)
		if err != nil {
			api.sendError(w, http.StatusBadRequest, "Invalid notifications settings")
			return
		}
		var nc NotificationsConfig
		if err := json.Unmarshal(encoded, &nc); err != nil {
			api.sendError(w, http.StatusBadRequest, fmt.Sprintf("Invalid notifications settings: %v", err))
			return
		}
		applyNotificationDefaults(&nc)
		if err := validateNotificationsConfig(nc); err != nil {
			api.sendError(w, http.StatusBadRequest, fmt.Sprintf("Invalid notifications settings: %v", err))
			return
		}
		api.config.Lock()
		api.config.Notifications = nc
		api.config.Unlock()
	}

	// Save config
	if err := api.config.Save("data/config.json"); err != nil {
		api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to save config: %v", err))
		return
	}

	// Reload config from disk to ensure consistency
	if err := api.config.ReloadFromDisk("data/config.json"); err != nil {
		log.Printf("Warning: Failed to reload config from disk: %v", err)
	}

	if api.logs != nil {
		api.logs.SetMaxEntries(api.config.MaxLogEntries)
	}

	if mediaDirChanged {
		// Point existing NFOs at the new location in the background; it walks the
		// whole download directory.
		go func() {
			if fixed := RepairNFOThumbPaths(api.config); fixed > 0 {
				log.Printf("Updated the thumbnail path in %d NFO file(s)", fixed)
			}
		}()
	}

	log.Println("Configuration updated via API and reloaded")
	api.sendSuccess(w, map[string]string{"message": "Configuration updated and reloaded"})
}

// handleCookies handles POST requests to save Netscape format cookies. Cookies are stored
// per site, and only the sites present in the request are replaced.
func (api *APIServer) handleCookies(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		api.sendError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	type cookieRequest struct {
		CookieText string `json:"cookie_text"`
		Source     string `json:"source"` // who pushed the cookies, e.g. "Firefox extension"
		Site       string `json:"site"`   // optional: save only this site's cookies
	}

	var req cookieRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		api.sendError(w, http.StatusBadRequest, fmt.Sprintf("Invalid request: %v", err))
		return
	}

	source := strings.TrimSpace(req.Source)
	if source == "" {
		source = cookiesSourceWebUI
	}

	parts := splitCookiesBySite(req.CookieText)
	if req.Site != "" {
		if !slices.Contains(cookieSites, req.Site) {
			api.sendError(w, http.StatusBadRequest, fmt.Sprintf("Unknown site %q", req.Site))
			return
		}
		text := parts[req.Site]
		if !hasCookieLines(text) {
			api.sendError(w, http.StatusBadRequest, fmt.Sprintf("No %s cookies found in that text. Paste them in Netscape format", siteLabel(req.Site)))
			return
		}
		parts = map[string]string{req.Site: text}
	}
	saved := []string{}
	for _, site := range cookieSites {
		text, ok := parts[site]
		if !ok {
			continue
		}
		path, err := writeCookiesFile(site, text)
		if err != nil {
			api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to save cookies: %v", err))
			return
		}
		api.config.Lock()
		if site == sitePatreon {
			api.config.YtDlp.PatreonCookiesFile = path
		} else {
			api.config.YtDlp.CookiesBrowser = ""
			api.config.YtDlp.CookiesFile = path
		}
		api.config.Unlock()
		api.recordCookiesUpdate(site, time.Now(), source)
		channelListingMemory.retryUnavailable(site)
		saved = append(saved, site)
	}

	// Save config to disk
	if err := api.config.Save("data/config.json"); err != nil {
		log.Printf("Warning: Failed to save config: %v", err)
	}

	api.sendSuccess(w, map[string]any{"message": "Cookies saved successfully", "sites": saved})
}

// handleClearCookies handles POST requests to clear cookies: one site's when the body
// names it ({"site": "patreon"}), otherwise every site's.
func (api *APIServer) handleClearCookies(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		api.sendError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	var req struct {
		Site string `json:"site"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		api.sendError(w, http.StatusBadRequest, fmt.Sprintf("Invalid request: %v", err))
		return
	}
	sites := cookieSites
	if req.Site != "" {
		if !slices.Contains(cookieSites, req.Site) {
			api.sendError(w, http.StatusBadRequest, fmt.Sprintf("Unknown site %q", req.Site))
			return
		}
		sites = []string{req.Site}
	}

	for _, site := range sites {
		if _, err := writeCookiesFile(site, netscapeCookieHeader+"# Cookies cleared\n"); err != nil {
			api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to clear cookies: %v", err))
			return
		}
		api.config.Lock()
		if site == sitePatreon {
			api.config.YtDlp.PatreonCookiesFile = ""
		} else {
			api.config.YtDlp.CookiesBrowser = ""
			api.config.YtDlp.CookiesFile = ""
		}
		api.config.Unlock()
		api.recordCookiesUpdate(site, time.Time{}, "")
	}

	// Save config to disk
	if err := api.config.Save("data/config.json"); err != nil {
		log.Printf("Warning: Failed to save config: %v", err)
	}

	api.sendSuccess(w, map[string]string{"message": "Cookies cleared successfully"})
}

// recordCookiesUpdate remembers when and by whom a site's cookies were last written, so the
// UI can show whether a browser extension is keeping them fresh. A zero time clears it.
func (api *APIServer) recordCookiesUpdate(site string, at time.Time, source string) {
	api.cookiesMu.Lock()
	defer api.cookiesMu.Unlock()
	if api.cookiesUpdates == nil {
		api.cookiesUpdates = map[string]cookiesUpdateInfo{}
	}
	api.cookiesUpdates[site] = cookiesUpdateInfo{at: at, source: source}
}

// cookiesUpdate returns a site's last recorded cookies write. Before anything is pushed in
// this process (e.g. right after a restart) it falls back to the cookies file's mtime with
// an unknown source.
func (api *APIServer) cookiesUpdate(site string) (time.Time, string) {
	api.cookiesMu.Lock()
	update := api.cookiesUpdates[site]
	api.cookiesMu.Unlock()
	if !update.at.IsZero() {
		return update.at, update.source
	}

	api.config.RLock()
	cookiesFile := api.config.cookiesFileFor(site)
	api.config.RUnlock()
	if cookiesFile == "" {
		return time.Time{}, ""
	}
	info, err := os.Stat(cookiesFile)
	if err != nil {
		return time.Time{}, ""
	}
	return info.ModTime(), ""
}

// handlePing is a cheap identity endpoint the browser extension probes while scanning the
// LAN for a ytdm server. CORS is open so the probe works before the extension has been
// granted access to the host.
func (api *APIServer) handlePing(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	if r.Method != http.MethodGet {
		api.sendError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	api.sendSuccess(w, map[string]any{
		"app":              "ytdm",
		"app_commit_short": getShortAppCommit(),
		// Sites whose cookies are stored separately. Older servers don't send this and
		// would overwrite the YouTube cookies with another site's.
		"cookie_sites": cookieSites,
	})
}

// handleStatus returns the current status
func (api *APIServer) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		api.sendError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	api.config.RLock()
	ytDlpPath := api.config.YtDlp.Path
	api.config.RUnlock()

	status := map[string]interface{}{
		"channels_count":   len(api.storage.GetChannels()),
		"videos_count":     len(api.storage.GetVideos()),
		"started_at":       appStartedAt.UTC().Format(time.RFC3339),
		"uptime":           time.Since(appStartedAt).Round(time.Second).String(),
		"uptime_seconds":   int64(time.Since(appStartedAt).Seconds()),
		"yt_dlp_version":   ytDlpVersion.get(ytDlpPath),
		"app_commit":       getAppCommit(),
		"app_commit_short": getShortAppCommit(),
		"database":         dbManager.get().Dialect,
	}
	if w := dbManager.get().Warning; w != "" {
		status["database_warning"] = w
	}

	cookies := map[string]map[string]string{}
	for _, site := range cookieSites {
		at, by := api.cookiesUpdate(site)
		cookies[site] = map[string]string{"updated_at": "", "updated_by": by}
		if !at.IsZero() {
			cookies[site]["updated_at"] = at.Format(time.RFC3339)
		}
	}
	status["cookies"] = cookies
	// The YouTube cookies' fields, from before cookies were tracked per site.
	status["cookies_updated_at"] = cookies[siteYouTube]["updated_at"]
	status["cookies_updated_by"] = cookies[siteYouTube]["updated_by"]

	api.sendSuccess(w, status)
}

// handleDownloads lists queued and running downloads with their live progress.
func (api *APIServer) handleDownloads(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		api.sendError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	api.sendSuccess(w, downloads.Snapshot())
}

const (
	recentDownloadsDefaultLimit = 50
	recentDownloadsMaxLimit     = 500
)

// handleRecentDownloads lists videos that are currently downloaded, newest download first.
// ?limit=N caps the list (default 50, at most 500).
func (api *APIServer) handleRecentDownloads(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		api.sendError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	limit := recentDownloadsDefaultLimit
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			api.sendError(w, http.StatusBadRequest, "limit must be a positive number")
			return
		}
		limit = min(n, recentDownloadsMaxLimit)
	}
	recent, err := api.storage.RecentDownloads(limit)
	if err != nil {
		api.sendError(w, http.StatusInternalServerError, "Failed to load recent downloads: "+err.Error())
		return
	}
	api.sendSuccess(w, recent)
}

func getYtDlpVersion(ytDlpPath string) string {
	if ytDlpPath == "" {
		return "unknown"
	}

	cmd := exec.Command(ytDlpPath, "--version")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		log.Printf("Failed to get yt-dlp version: %v, stderr: %s", err, stderr.String())
		return "unknown"
	}

	version := strings.TrimSpace(stdout.String())
	if version == "" {
		return "unknown"
	}

	return version
}

// sendSuccess sends a successful JSON response
func (api *APIServer) sendSuccess(w http.ResponseWriter, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(APIResponse{
		Success: true,
		Data:    data,
	})
}

// sendError sends an error JSON response
func (api *APIServer) sendError(w http.ResponseWriter, statusCode int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	json.NewEncoder(w).Encode(APIResponse{
		Success: false,
		Message: message,
	})
}

// extractIDFromURL extracts the video/channel ID from a YouTube URL
func extractIDFromURL(url string) string {
	// Simple extraction - works for most YouTube URLs
	parts := strings.Split(url, "/")
	if len(parts) > 0 {
		lastPart := parts[len(parts)-1]
		// Remove query parameters
		if idx := strings.Index(lastPart, "?"); idx != -1 {
			return lastPart[:idx]
		}
		return lastPart
	}
	return url
}

// handleNotificationTest sends a test notification. The body may carry a "webhook"
// object (to test unsaved settings from the UI) or an "index" into the saved webhooks;
// an empty body tests every saved webhook, including disabled ones. The test uses the
// most recently downloaded video as sample data so thumbnails and actions show up.
func (api *APIServer) handleNotificationTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		api.sendError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	var body struct {
		Webhook *WebhookConfig `json:"webhook"`
		Index   *int           `json:"index"`
	}
	if r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil && err != io.EOF {
			api.sendError(w, http.StatusBadRequest, "Invalid request body")
			return
		}
	}

	nc := snapshotNotifications(api.config)
	var targets []WebhookConfig
	switch {
	case body.Webhook != nil:
		check := nc
		check.Webhooks = []WebhookConfig{*body.Webhook}
		if err := validateNotificationsConfig(check); err != nil {
			api.sendError(w, http.StatusBadRequest, err.Error())
			return
		}
		targets = check.Webhooks
	case body.Index != nil:
		if *body.Index < 0 || *body.Index >= len(nc.Webhooks) {
			api.sendError(w, http.StatusBadRequest, "Webhook index out of range")
			return
		}
		targets = []WebhookConfig{nc.Webhooks[*body.Index]}
	default:
		targets = nc.Webhooks
	}
	if len(targets) == 0 {
		api.sendError(w, http.StatusBadRequest, "No webhooks configured")
		return
	}

	ev := sampleNotificationEvent(api.storage)
	if ev.VideoID != "" && ev.ChannelName != "" {
		dl := NewDownloader(api.config)
		ev.ThumbnailPath = dl.findLocalThumbnailForVideo(filepath.Join(api.config.DownloadDir, sanitizeFilename(ev.ChannelName)), ev.VideoID)
	}
	errs := notifier.SendNow(nc, targets, ev)

	type result struct {
		Name  string `json:"name"`
		OK    bool   `json:"ok"`
		Error string `json:"error,omitempty"`
	}
	results := make([]result, len(targets))
	allOK := true
	for i, t := range targets {
		results[i] = result{Name: t.label(), OK: errs[i] == nil}
		if errs[i] != nil {
			results[i].Error = errs[i].Error()
			allOK = false
		}
	}
	api.sendSuccess(w, map[string]any{"ok": allOK, "results": results})
}

// handleDatabase reports the active database and what it can be migrated to.
func (api *APIServer) handleDatabase(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		api.sendError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	api.sendSuccess(w, dbManager.info())
}

// handleDatabaseMigrate moves the running app to the other database backend. Body:
// {"to": "postgres"|"sqlite", "mode": "merge"|"replace"}. Writes pause while data is
// copied; afterwards ytdm keeps running on the new database without a restart.
func (api *APIServer) handleDatabaseMigrate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		api.sendError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	var body struct {
		To   string `json:"to"`
		Mode string `json:"mode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		api.sendError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	to, err := parseDialect(body.To)
	if err != nil || to == "" {
		api.sendError(w, http.StatusBadRequest, `"to" must be "postgres" or "sqlite"`)
		return
	}
	mode, err := storage.ParseCopyMode(body.Mode)
	if err != nil {
		api.sendError(w, http.StatusBadRequest, err.Error())
		return
	}

	log.Printf("Database migration to %s (%s) requested via API", to, mode)
	result, err := dbManager.migrate(api.storage, to, mode)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errMigrationRunning) {
			status = http.StatusConflict
		}
		log.Printf("Database migration to %s failed: %v", to, err)
		api.sendError(w, status, fmt.Sprintf("Migration failed: %v", err))
		return
	}
	log.Printf("Database migration to %s complete; now running on %s", to, dbManager.get().describe(to))
	api.sendSuccess(w, map[string]any{"database": dbManager.info(), "result": result})
}
