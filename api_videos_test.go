package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"ytdm/storage"
)

// newAddVideoTestAPI returns an API whose fake yt-dlp leaves a marker file when invoked,
// so tests can assert a request was answered without fetching any metadata.
func newAddVideoTestAPI(t *testing.T) (*APIServer, *storage.Storage, string) {
	t.Helper()
	tmpDir := t.TempDir()
	store, err := storage.NewStorage(filepath.Join(tmpDir, "data.db"))
	if err != nil {
		t.Fatalf("NewStorage() error = %v", err)
	}

	marker := filepath.Join(tmpDir, "yt-dlp-called")
	script := filepath.Join(tmpDir, "fake-yt-dlp.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch "+marker+"\nexit 1\n"), 0755); err != nil {
		t.Fatalf("failed to create fake yt-dlp: %v", err)
	}

	cfg := DefaultConfig()
	cfg.DownloadDir = tmpDir
	cfg.YtDlp.Path = script
	return &APIServer{config: cfg, storage: store}, store, marker
}

func postVideo(t *testing.T, api *APIServer, payload map[string]any) map[string]any {
	t.Helper()
	body, _ := json.Marshal(payload)
	rec := httptest.NewRecorder()
	api.addVideo(rec, httptest.NewRequest(http.MethodPost, "/api/videos", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("addVideo() status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to decode addVideo response: %v", err)
	}
	return resp.Data
}

func TestAddVideoAlreadyTrackedStandaloneIsNoOp(t *testing.T) {
	api, store, marker := newAddVideoTestAPI(t)
	if err := store.AddVideo(storage.Video{ID: "dupVid12345", URL: "https://www.youtube.com/watch?v=dupVid12345", Title: "Already Here"}); err != nil {
		t.Fatalf("AddVideo() error = %v", err)
	}

	data := postVideo(t, api, map[string]any{"url": "https://www.youtube.com/watch?v=dupVid12345"})

	if data["already_tracked"] != true || data["video_id"] != "dupVid12345" {
		t.Fatalf("response = %v, want already_tracked for dupVid12345", data)
	}
	if got := len(store.GetVideos()); got != 1 {
		t.Fatalf("videos = %d, want 1", got)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("yt-dlp was invoked for an already-tracked video")
	}
}

func TestAddVideoAlreadyDownloadedUnderChannelReportsAlreadyTracked(t *testing.T) {
	api, store, marker := newAddVideoTestAPI(t)
	if err := store.AddChannel(storage.Channel{ID: "UCtracked01", Name: "Tracked", URL: "https://www.youtube.com/channel/UCtracked01"}); err != nil {
		t.Fatalf("AddChannel() error = %v", err)
	}
	if err := store.MarkVideoAsDownloaded("UCtracked01", "chanVid1234", "Old Video", time.Now().UTC()); err != nil {
		t.Fatalf("MarkVideoAsDownloaded() error = %v", err)
	}

	data := postVideo(t, api, map[string]any{
		"url":         "https://www.youtube.com/watch?v=chanVid1234",
		"title":       "Old Video",
		"uploader_id": "UCtracked01",
	})

	if data["already_tracked"] != true || data["channel_id"] != "UCtracked01" {
		t.Fatalf("response = %v, want already_tracked under UCtracked01", data)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("yt-dlp was invoked for an already-downloaded video")
	}
}
