package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ytdm/storage"
)

// linkTestYtDlp answers like yt-dlp for a YouTube channel and a Patreon creator page.
const linkTestYtDlp = `#!/bin/sh
for url; do :; done
case "$url" in
  *patreon.com/notacreator*) echo '{"id":"1","extractor":"patreon"}' ;;
  *patreon.com*) echo '{"id":"14685527","title":"Patreon Name","channel_url":"https://www.patreon.com/both","thumbnail":"https://img.example/p.jpg","extractor":"patreon:campaign"}' ;;
  *) echo '{"channel_id":"UCresolved123"}' ;;
esac
`

func newLinkTestAPI(t *testing.T) *APIServer {
	t.Helper()
	dir := t.TempDir()
	store, err := storage.NewStorage(filepath.Join(dir, "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	script := filepath.Join(dir, "yt-dlp")
	if err := os.WriteFile(script, []byte(linkTestYtDlp), 0755); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.YtDlp.Path = script
	cfg.DownloadDir = filepath.Join(dir, "downloads")
	return &APIServer{config: cfg, storage: store}
}

func callChannelAPI(t *testing.T, handler http.HandlerFunc, method, path, body string) (int, storage.Channel) {
	t.Helper()
	rec := httptest.NewRecorder()
	handler(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	var resp struct {
		Data storage.Channel `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	return rec.Code, resp.Data
}

func TestAddChannelWithBothLinks(t *testing.T) {
	api := newLinkTestAPI(t)
	code, _ := callChannelAPI(t, api.addChannel, http.MethodPost, "/api/channels",
		`{"links":[{"url":"https://www.patreon.com/both"},{"url":"https://www.youtube.com/@both"}]}`)
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	channels := api.storage.GetChannels()
	if len(channels) != 1 {
		t.Fatalf("channels = %+v", channels)
	}
	ch := channels[0]
	if ch.ID != "UCresolved123" || ch.Name != "Patreon Name" || len(ch.Links) != 2 || ch.Links[1].ID != "patreon-14685527" {
		t.Fatalf("channel = %+v", ch)
	}
}

func TestAddChannelRejectsBadLinks(t *testing.T) {
	for name, body := range map[string]string{
		"two of one site": `{"name":"x","links":[{"url":"https://www.patreon.com/a"},{"url":"https://www.patreon.com/b"}]}`,
		"not a creator":   `{"name":"x","url":"https://www.patreon.com/notacreator"}`,
		"nothing":         `{"name":"x"}`,
	} {
		t.Run(name, func(t *testing.T) {
			api := newLinkTestAPI(t)
			if code, _ := callChannelAPI(t, api.addChannel, http.MethodPost, "/api/channels", body); code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", code)
			}
			if n := len(api.storage.GetChannels()); n != 0 {
				t.Fatalf("%d channels were added", n)
			}
		})
	}
}

func TestChannelLinkEndpoints(t *testing.T) {
	api := newLinkTestAPI(t)
	if err := api.storage.AddChannel(storage.Channel{ID: "patreon-14685527", Name: "Both", URL: "https://www.patreon.com/both"}); err != nil {
		t.Fatal(err)
	}

	code, ch := callChannelAPI(t, api.handleChannelByID, http.MethodPost, "/api/channels/patreon-14685527/links", `{"url":"https://www.youtube.com/@both"}`)
	if code != http.StatusOK || ch.ID != "UCresolved123" || len(ch.Links) != 2 {
		t.Fatalf("add: status %d, channel %+v", code, ch)
	}
	if code, _ := callChannelAPI(t, api.handleChannelByID, http.MethodPost, "/api/channels/UCnope/links", `{"url":"https://www.youtube.com/@both"}`); code != http.StatusNotFound {
		t.Fatalf("unknown channel: status %d", code)
	}
	if code, _ := callChannelAPI(t, api.handleChannelByID, http.MethodPost, "/api/channels/UCresolved123/links", `{}`); code != http.StatusBadRequest {
		t.Fatalf("no url: status %d", code)
	}

	code, ch = callChannelAPI(t, api.handleChannelByID, http.MethodDelete, "/api/channels/UCresolved123/links/youtube", "")
	if code != http.StatusOK || ch.ID != "patreon-14685527" || len(ch.Links) != 1 {
		t.Fatalf("remove: status %d, channel %+v", code, ch)
	}
	if code, _ := callChannelAPI(t, api.handleChannelByID, http.MethodDelete, "/api/channels/patreon-14685527/links/patreon", ""); code != http.StatusConflict {
		t.Fatalf("removing the only link: status %d", code)
	}
}

func TestLinkChangeRestartsMonitor(t *testing.T) {
	ch := storage.Channel{ID: "UC1", Links: []storage.ChannelLink{{ID: "UC1"}}}
	before := channelWorkerKey(ch)
	ch.Links = append(ch.Links, storage.ChannelLink{ID: "patreon-1"})
	if channelWorkerKey(ch) == before {
		t.Fatal("adding a link should change the monitor key")
	}
}

func TestMigrateChannelIDsSkipsPatreon(t *testing.T) {
	api := newLinkTestAPI(t)
	if err := api.storage.AddChannel(storage.Channel{ID: "patreon-5", Name: "P", URL: "https://www.patreon.com/p"}); err != nil {
		t.Fatal(err)
	}
	migrateChannelIDs(api.storage, NewDownloader(api.config))
	if !api.storage.HasChannel("patreon-5") {
		t.Fatal("the Patreon channel's ID was changed")
	}
}

// Pruning one Patreon video must not touch another whose ID starts with the same digits.
func TestPruningMatchesWholePatreonIDs(t *testing.T) {
	api := newLinkTestAPI(t)
	if err := api.storage.AddChannel(storage.Channel{ID: "patreon-5", Name: "P", URL: "https://www.patreon.com/p", DownloadedVideos: []storage.DownloadedVideo{
		{ID: "patreon-123", Title: "old", DownloadDate: time.Now().AddDate(0, 0, -90)},
		{ID: "patreon-1234", Title: "new", DownloadDate: time.Now()},
	}}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(api.config.DownloadDir, "P")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"old-patreon-123.mp4", "new-patreon-1234.mp4"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0644); err != nil {
			t.Fatal(err)
		}
	}
	ch, _ := api.storage.GetChannel("patreon-5")
	doChannelCleanup(context.Background(), ch, api.storage, NewDownloader(api.config))
	files := listFileNames(dir)
	if files["old-patreon-123.mp4"] || !files["new-patreon-1234.mp4"] {
		t.Fatalf("files left = %v", files)
	}
}
