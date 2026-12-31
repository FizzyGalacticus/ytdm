package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"ytdm/storage"
)

// handleImportScan looks at every undecided file again: POST /api/imports/scan.
func (api *APIServer) handleImportScan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		api.sendError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	api.config.RLock()
	enabled := api.config.ImportFiles
	api.config.RUnlock()
	if !enabled {
		api.sendError(w, http.StatusConflict, "Importing existing files is turned off in the configuration")
		return
	}
	if err := api.storage.RetryImportFiles(); err != nil {
		api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to start the scan: %v", err))
		return
	}
	importShared.mu.Lock()
	clear(importShared.listings)
	importShared.mu.Unlock()
	select {
	case importShared.wake <- struct{}{}:
	default:
	}
	api.sendSuccess(w, map[string]string{"message": "Looking for files to import"})
}

// handleImports lists the video files in channel folders that need a decision (GET), or
// takes one (POST): {"channel_id", "name", "action"} where action is
//   - "match": import the file as "video" (a URL or ID)
//   - "replace": use the file instead of the copy ytdm has, which is deleted
//   - "delete": delete the file and its companions
//   - "ignore": leave it alone and don't ask again
func (api *APIServer) handleImports(w http.ResponseWriter, r *http.Request) {
	files, err := api.storage.ImportFiles()
	if err != nil {
		api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to load files: %v", err))
		return
	}
	downloader := NewDownloader(api.config)
	if r.Method == http.MethodGet {
		files = slices.DeleteFunc(files, func(f storage.ImportFile) bool {
			_, err := os.Stat(filepath.Join(downloader.channelDir(f.ChannelName), f.Name))
			return f.Status != "open" || err != nil
		})
		for i := range files {
			dir := downloader.channelDir(files[i].ChannelName)
			files[i].Quality = qualityText(filepath.Join(dir, files[i].Name))
			if existing := files[i].DuplicateOf; existing != nil {
				names := importableNames(listFileNames(dir))
				names = slices.DeleteFunc(names, func(name string) bool { return name == files[i].Name })
				existing.Quality = qualityText(filepath.Join(dir, mainVideoFile(names, existing.ID)))
			}
		}
		api.sendSuccess(w, files)
		return
	}
	if r.Method != http.MethodPost {
		api.sendError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	var req struct {
		ChannelID string `json:"channel_id"`
		Name      string `json:"name"`
		Action    string `json:"action"`
		Video     string `json:"video"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		api.sendError(w, http.StatusBadRequest, fmt.Sprintf("Invalid request: %v", err))
		return
	}

	importShared.files.Lock()
	defer importShared.files.Unlock()
	// Only listed files can be acted on, so a request can't name an arbitrary path. Loaded
	// again under the lock, since a scan may just have handled it.
	files, err = api.storage.ImportFiles()
	if err != nil {
		api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to load files: %v", err))
		return
	}
	at := slices.IndexFunc(files, func(f storage.ImportFile) bool { return f.ChannelID == req.ChannelID && f.Name == req.Name })
	ch, ok := api.storage.GetChannel(req.ChannelID)
	if at < 0 || !ok {
		api.sendError(w, http.StatusNotFound, "This file isn't waiting for a decision")
		return
	}
	entry := files[at]
	im := importer{store: api.storage, downloader: downloader}
	file, err := im.inspect(ch, entry.Name)
	if err != nil {
		api.sendError(w, http.StatusNotFound, "This file no longer exists")
		return
	}

	switch req.Action {
	case "ignore":
		entry.Status = "ignored"
		if err := api.storage.SaveImportFile(entry); err != nil {
			api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to save: %v", err))
			return
		}
		api.sendSuccess(w, map[string]string{"message": "The file is left alone"})

	case "delete":
		if err := im.deleteFile(ch, file); err != nil {
			api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to delete the file: %v", err))
			return
		}
		logScopef("channel", ch.ID, ch.Name, "Deleted %s on request (%d file(s))", entry.Name, len(file.group))
		api.sendSuccess(w, map[string]string{"message": "File deleted"})

	case "replace":
		if entry.DuplicateOf == nil {
			api.sendError(w, http.StatusBadRequest, "This file isn't a copy of a downloaded video")
			return
		}
		if downloads.Has(entry.DuplicateOf.ID) {
			api.sendError(w, http.StatusConflict, "That video is downloading. Try again when it's done")
			return
		}
		if err := im.importFile(ch, file, *entry.DuplicateOf, entry.DuplicateOf.ID); err != nil {
			api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to import the file: %v", err))
			return
		}
		api.sendSuccess(w, map[string]string{"message": "Your file is used instead"})

	case "match":
		id := strings.TrimSpace(req.Video)
		if strings.Contains(id, "/") {
			id = videoIDFromURL(id)
		}
		if storage.PatreonNumber(id) == "" && !youTubeIDRe.MatchString(id) {
			api.sendError(w, http.StatusBadRequest, "Enter the address of a YouTube video or Patreon post")
			return
		}
		var video storage.ImportCandidate
		if at := slices.IndexFunc(entry.Candidates, func(c storage.ImportCandidate) bool { return c.ID == id }); at >= 0 {
			video = entry.Candidates[at]
		} else if video, _, err = im.lookUp(nil, id, file.duration); err != nil {
			api.sendError(w, http.StatusBadRequest, fmt.Sprintf("Failed to look up that video: %v", err))
			return
		}
		if downloads.Has(video.ID) {
			api.sendError(w, http.StatusConflict, "That video is downloading. Try again when it's done")
			return
		}
		existing, have, err := im.downloadedCopy(ch, video)
		if err != nil {
			api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to load videos: %v", err))
			return
		}
		if have {
			message, err := im.keepBetterCopy(ch, file, existing, time.Now())
			if err != nil {
				api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to compare the copies: %v", err))
				return
			}
			api.sendSuccess(w, map[string]any{"message": message, "duplicate": true})
			return
		}
		if err := im.importFile(ch, file, video, ""); err != nil {
			api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to import the file: %v", err))
			return
		}
		if fresh, ok := api.storage.GetChannel(ch.ID); ok {
			go matchExistingDuplicates(fresh, api.storage, downloader)
		}
		api.sendSuccess(w, map[string]string{"message": "File imported"})

	default:
		api.sendError(w, http.StatusBadRequest, "action must be match, replace, delete, or ignore")
	}
}
