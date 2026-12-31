package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"

	"ytdm/storage"
)

// handleMergeChannel moves another channel into this one:
// POST /api/channels/{id}/merge {"from": "<channel id>"}. For a creator that was added as
// separate YouTube and Patreon channels. This channel keeps its name and settings.
func (api *APIServer) handleMergeChannel(w http.ResponseWriter, r *http.Request, channelID string) {
	if r.Method != http.MethodPost {
		api.sendError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	var req struct {
		From string `json:"from"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.From == "" {
		api.sendError(w, http.StatusBadRequest, "from must name the channel to merge into this one")
		return
	}
	into, ok := api.storage.GetChannel(channelID)
	from, okFrom := api.storage.GetChannel(req.From)
	if !ok || !okFrom {
		api.sendError(w, http.StatusNotFound, "Channel not found")
		return
	}
	if into.ID == from.ID {
		api.sendError(w, http.StatusBadRequest, "A channel can't be merged into itself")
		return
	}
	for _, link := range from.Links {
		if _, taken := into.Link(link.Source); taken {
			api.sendError(w, http.StatusConflict, fmt.Sprintf("Both channels have a %s link, and a channel can only have one", siteLabel(link.Source)))
			return
		}
	}
	for _, d := range downloads.Snapshot() {
		if d.ScopeID == into.ID || d.ScopeID == from.ID {
			api.sendError(w, http.StatusConflict, "One of these channels has downloads queued or running. Try again when they're done")
			return
		}
	}

	downloader := NewDownloader(api.config)
	undo, err := downloader.moveChannelFiles(from, into.Name)
	if err != nil {
		api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to move files: %v", err))
		return
	}
	if err := api.storage.MergeChannels(into.ID, from.ID); err != nil {
		undo()
		api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to merge channels: %v", err))
		return
	}
	// Removes the old folder only when nothing is left in it.
	if dir := downloader.channelDir(from.Name); dir != downloader.channelDir(into.Name) {
		_ = os.Remove(dir)
	}
	RepairNFOThumbPaths(api.config)

	merged, ok := api.storage.GetChannel(into.ID)
	if !ok {
		api.sendError(w, http.StatusInternalServerError, "The merged channel can't be loaded")
		return
	}
	logScopef("channel", merged.ID, merged.Name, "Merged channel %s (%s) into this one", from.Name, from.ID)
	for _, link := range merged.Links {
		recheckImports(link.ID)
	}
	// Comparing may look up lengths online, so it doesn't hold up the answer.
	go matchExistingDuplicates(merged, api.storage, downloader)
	api.sendSuccess(w, merged)
}

func (d *Downloader) channelDir(channelName string) string {
	return filepath.Join(d.config.DownloadDir, sanitizeFilename(channelName))
}

// moveChannelFiles moves the files of a channel's downloaded videos to another channel's
// folder. Files that aren't a known video's stay. If any file can't be moved, those that
// were are put back; undo does the same later on.
func (d *Downloader) moveChannelFiles(from storage.Channel, toName string) (undo func(), err error) {
	fromDir, toDir := d.channelDir(from.Name), d.channelDir(toName)
	var moved []string
	undo = func() {
		for _, name := range moved {
			if err := os.Rename(filepath.Join(toDir, name), filepath.Join(fromDir, name)); err != nil {
				log.Printf("Warning: could not move %s back to %s: %v", name, fromDir, err)
			}
		}
	}
	if fromDir == toDir {
		return undo, nil
	}
	for name := range listFileNames(fromDir) {
		if _, tracked := findTrackedVideo(name, from.DownloadedVideos); !tracked {
			continue
		}
		target := filepath.Join(toDir, name)
		if _, statErr := os.Stat(target); statErr == nil {
			err = fmt.Errorf("%s already exists", target)
		} else if err = os.MkdirAll(toDir, 0755); err == nil {
			err = os.Rename(filepath.Join(fromDir, name), target)
		}
		if err != nil {
			undo()
			return nil, err
		}
		moved = append(moved, name)
	}
	return undo, nil
}

// matchExistingDuplicates compares a channel's Patreon videos with its YouTube ones, for
// videos that didn't come from checking its links: merged from another channel or imported.
// Copies that are both on disk are left to settleDuplicates or the user.
func matchExistingDuplicates(ch storage.Channel, store *storage.Storage, downloader *Downloader) {
	videos, err := store.ChannelVideos(ch.ID)
	if err != nil {
		logScopef("channel", ch.ID, ch.Name, "Failed to load videos for duplicate matching: %v", err)
		return
	}
	lengthOf := func(v storage.ChannelVideo) int { return downloader.videoLength(store, ch.Name, v) }

	var youTube []storage.ChannelVideo
	for _, v := range videos {
		if v.OnSource(siteYouTube) {
			youTube = append(youTube, v)
		}
	}
	linked, flagged := 0, 0
	for _, v := range videos {
		if v.OnSource(siteYouTube) {
			continue
		}
		other, verdict := findDuplicate(v, youTube, lengthOf)
		if verdict == notDuplicate || (v.Status == "pruned" && other.Status == "pruned") {
			continue
		}
		bothOnDisk := v.Status == "downloaded" && other.Status == "downloaded"
		// Patreon's copy is still to be downloaded, and replaces YouTube's after that.
		_, patreonLinked := ch.Link(sitePatreon)
		replaceLater := patreonLinked && v.Status == "pending" && other.Status == "downloaded"
		if verdict == maybeDuplicate || bothOnDisk || replaceLater {
			if v.Status != "pruned" && other.Status != "pruned" && store.FlagDuplicate(v.ID, other.ID) == nil {
				flagged++
			}
			continue
		}

		// One of them isn't downloaded, so there's no file to lose: keep the one that is, or
		// that was handled before, or else Patreon's if it can be downloaded.
		keep, drop := other, v
		if other.Status == "pending" && (v.Status != "pending" || patreonLinked) {
			keep, drop = v, other
		}
		if drop.Status != "pending" || downloads.Has(drop.ID) {
			continue
		}
		if err := store.MergeVideos(keep.ID, drop.ID); err != nil {
			logScopef("channel", ch.ID, ch.Name, "Failed to link %s to %s: %v", drop.ID, keep.ID, err)
			continue
		}
		linked++
		for i := range youTube {
			if youTube[i].ID == other.ID {
				youTube[i].IDs = append(youTube[i].IDs, v.IDs...)
			}
		}
	}
	logScopef("channel", ch.ID, ch.Name, "Duplicate check: %d matched, %d to review", linked, flagged)
}
