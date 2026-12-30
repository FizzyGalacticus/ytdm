package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ytdm/storage"
)

func newMergeTest(t *testing.T) *APIServer {
	t.Helper()
	api := newLinkTestAPI(t)
	now := time.Now()
	for _, ch := range []storage.Channel{
		{ID: "UCboth", Name: "Main", URL: "https://www.youtube.com/channel/UCboth", RetentionDays: 7,
			DownloadedVideos: []storage.DownloadedVideo{{ID: "ytvideo0001", Title: "Building a Shed", PublishDate: now, DownloadDate: now}},
			FeedVideos:       []storage.FeedVideo{{ID: "ytvideo0002", Title: "Fixing the Roof", PublishedAt: now, Duration: 900}}},
		{ID: "patreon-77", Name: "On Patreon", URL: "https://www.patreon.com/both", DisablePruning: true,
			DownloadedVideos: []storage.DownloadedVideo{
				{ID: "patreon-1", Title: "Building a Shed", PublishDate: now, DownloadDate: now},
				{ID: "patreon-2", Title: "Fixing the Roof (Early Access)", PublishDate: now, DownloadDate: now},
			}},
	} {
		if err := api.storage.AddChannel(ch); err != nil {
			t.Fatal(err)
		}
	}
	for id, seconds := range map[string]int{"ytvideo0001": 600, "patreon-1": 600, "patreon-2": 901} {
		if err := api.storage.SetVideoDuration(id, seconds); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"Main/Shed-ytvideo0001.mp4", "On_Patreon/Shed-patreon-1.mp4", "On_Patreon/Shed-patreon-1.nfo", "On_Patreon/Roof-patreon-2.mp4"} {
		path := filepath.Join(api.config.DownloadDir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0644); err != nil {
			t.Fatal(err)
		}
	}
	return api
}

func TestMergeChannels(t *testing.T) {
	api := newMergeTest(t)
	code, ch := callChannelAPI(t, api.handleChannelByID, http.MethodPost, "/api/channels/UCboth/merge", `{"from":"patreon-77"}`)
	if code != http.StatusOK || ch.Name != "Main" || ch.RetentionDays != 7 || len(ch.Links) != 2 || len(ch.DownloadedVideos) != 3 {
		t.Fatalf("status %d, channel %+v", code, ch)
	}
	for _, dv := range ch.DownloadedVideos {
		if dv.DisablePruning != strings.HasPrefix(dv.ID, "patreon-") {
			t.Errorf("%s kept indefinitely = %v", dv.ID, dv.DisablePruning)
		}
	}
	if n := len(listFileNames(filepath.Join(api.config.DownloadDir, "Main"))); n != 4 {
		t.Errorf("%d files in the merged folder, want 4", n)
	}
	if _, err := os.Stat(filepath.Join(api.config.DownloadDir, "On_Patreon")); !os.IsNotExist(err) {
		t.Errorf("the empty folder should be gone: %v", err)
	}
	if n := len(api.storage.GetChannels()); n != 1 {
		t.Errorf("%d channels left", n)
	}
}

func TestMatchExistingDuplicates(t *testing.T) {
	api := newMergeTest(t)
	if err := api.storage.MergeChannels("UCboth", "patreon-77"); err != nil {
		t.Fatal(err)
	}
	ch, _ := api.storage.GetChannel("UCboth")
	matchExistingDuplicates(ch, api.storage, NewDownloader(api.config))

	// Both copies of one video are on disk, so it's up to the user.
	open, err := api.storage.OpenDuplicates()
	if err != nil || len(open) != 1 || open[0].Videos[0].ID != "ytvideo0001" || open[0].Videos[1].ID != "patreon-1" {
		t.Fatalf("open = %+v, err %v", open, err)
	}
	// The other is only on disk from Patreon, so YouTube's copy isn't needed.
	if !api.storage.IsVideoDownloaded("UCboth", "ytvideo0002") {
		t.Fatal("the pending YouTube copy would still be downloaded")
	}
}

func TestMergeChannelsRefusals(t *testing.T) {
	merge := func(api *APIServer, into, from string) int {
		code, _ := callChannelAPI(t, api.handleChannelByID, http.MethodPost, "/api/channels/"+into+"/merge", `{"from":"`+from+`"}`)
		return code
	}
	api := newMergeTest(t)
	if err := api.storage.AddChannel(storage.Channel{ID: "UCother", Name: "Other", URL: "https://www.youtube.com/channel/UCother"}); err != nil {
		t.Fatal(err)
	}
	if code := merge(api, "UCboth", "UCother"); code != http.StatusConflict {
		t.Errorf("same site: status = %d", code)
	}
	if code := merge(api, "UCboth", "UCboth"); code != http.StatusBadRequest {
		t.Errorf("itself: status = %d", code)
	}
	if code := merge(api, "UCboth", "patreon-1234"); code != http.StatusNotFound {
		t.Errorf("unknown: status = %d", code)
	}

	downloads.Start(ActiveDownload{VideoID: "patreon-9", ScopeType: "channel", ScopeID: "patreon-77"})
	code := merge(api, "UCboth", "patreon-77")
	downloads.Finish("patreon-9")
	if code != http.StatusConflict {
		t.Errorf("while downloading: status = %d", code)
	}

	// A file in the way stops the merge with everything still in place.
	if err := os.WriteFile(filepath.Join(api.config.DownloadDir, "Main", "Shed-patreon-1.nfo"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	if code := merge(api, "UCboth", "patreon-77"); code != http.StatusInternalServerError {
		t.Errorf("file conflict: status = %d", code)
	}
	if n := len(listFileNames(filepath.Join(api.config.DownloadDir, "On_Patreon"))); n != 3 || len(api.storage.GetChannels()) != 3 {
		t.Errorf("%d files left in the old folder, want 3", n)
	}
}
