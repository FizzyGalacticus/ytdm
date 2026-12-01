package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"ytdm/storage"
)

func TestHandleRecentDownloads(t *testing.T) {
	store, err := storage.NewStorage(filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AddChannel(storage.Channel{ID: "UCchan", Name: "Chan", URL: "https://youtube.com/@chan"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"older", "newer"} {
		if err := store.MarkVideoAsDownloaded("UCchan", id, "Video "+id, time.Time{}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	api := &APIServer{config: DefaultConfig(), storage: store}
	handler := api.routes()

	get := func(path string) (*httptest.ResponseRecorder, []storage.RecentDownload) {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		var resp struct {
			Data []storage.RecentDownload `json:"data"`
		}
		json.Unmarshal(rec.Body.Bytes(), &resp)
		return rec, resp.Data
	}

	rec, list := get("/api/downloads/recent")
	if rec.Code != http.StatusOK || len(list) != 2 || list[0].ID != "newer" || list[0].ChannelName != "Chan" {
		t.Fatalf("status = %d, list = %+v", rec.Code, list)
	}

	if rec, list = get("/api/downloads/recent?limit=1"); rec.Code != http.StatusOK || len(list) != 1 {
		t.Errorf("limit=1: status = %d, list = %+v", rec.Code, list)
	}

	for _, bad := range []string{"0", "-3", "abc"} {
		if rec, _ = get("/api/downloads/recent?limit=" + bad); rec.Code != http.StatusBadRequest {
			t.Errorf("limit=%s: status = %d, want 400", bad, rec.Code)
		}
	}

	// The queue endpoint next to it is unaffected.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/downloads", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("/api/downloads status = %d", rec.Code)
	}
}

func TestHandleRecentDownloadsEmptyIsArray(t *testing.T) {
	store, err := storage.NewStorage(filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	api := &APIServer{config: DefaultConfig(), storage: store}
	rec := httptest.NewRecorder()
	api.handleRecentDownloads(rec, httptest.NewRequest(http.MethodGet, "/api/downloads/recent", nil))
	var resp struct {
		Data json.RawMessage `json:"data"`
	}
	json.Unmarshal(rec.Body.Bytes(), &resp)
	if string(resp.Data) != "[]" {
		t.Errorf("empty list = %s, want []", resp.Data)
	}
}
