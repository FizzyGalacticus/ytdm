package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ytdm/storage"
)

func TestJudgeDuplicate(t *testing.T) {
	const day = 24 * time.Hour
	for _, tc := range []struct {
		name             string
		a, b             string
		gap              time.Duration
		lengthA, lengthB int
		want             duplicateVerdict
	}{
		{"same upload", "Building a Shed!", "Building a shed", 3 * day, 600, 602, sameVideo},
		{"early access label", "[Early Access] Building a Shed", "Building a Shed", 7 * day, 600, 600, sameVideo},
		{"extended cut", "Building a Shed (Extended)", "Building a Shed", 0, 1500, 900, notDuplicate},
		{"slightly longer cut", "Building a Shed (Ad-Free)", "Building a Shed", 0, 600, 640, maybeDuplicate},
		{"unknown length", "Building a Shed", "Building a Shed", 0, 0, 600, maybeDuplicate},
		{"too far apart for certainty", "Building a Shed", "Building a Shed", 45 * day, 600, 600, maybeDuplicate},
		{"far too far apart", "Building a Shed", "Building a Shed", 200 * day, 600, 600, notDuplicate},
		{"different episodes", "Homestead Life Episode 12", "Homestead Life Episode 13", 0, 600, 600, notDuplicate},
		{"parts as words", "Homestead Life Part One", "Homestead Life Part II", 0, 600, 600, notDuplicate},
		{"padded number", "Homestead Life #07", "Homestead Life 7", 0, 600, 600, sameVideo},
		{"number on one side", "Homestead Life 7", "Homestead Life", 0, 600, 600, maybeDuplicate},
		{"one-word title", "Vlog", "Vlog", 0, 600, 600, maybeDuplicate},
		{"partly renamed", "I built a shed from scratch", "Building my dream shed", day, 600, 601, notDuplicate},
		{"renamed, same day and length", "I built a huge shed", "Why I built a shed myself", day, 600, 601, maybeDuplicate},
		{"unrelated", "Cooking pasta", "Building a Shed", 0, 600, 600, notDuplicate},
		{"uncensored at the end", "My example video", "My example video (uncensored)", 2 * day, 600, 601, sameVideo},
		{"uncensored at the start", "[UNCENSORED] My example video", "My example video", 2 * day, 600, 601, sameVideo},
		{"uncensored in the middle", "My Un-Censored example video", "My example video (Censored)", 2 * day, 600, 601, sameVideo},
		{"uncensored with more in it", "My example video (uncensored)", "My example video", 2 * day, 750, 600, sameVideo},
		{"uncensored with much more in it", "My example video (uncensored)", "My example video", 2 * day, 1000, 600, maybeDuplicate},
		{"uncensored on YouTube, other length", "My example video", "My example video (uncensored)", 2 * day, 600, 750, maybeDuplicate},
		{"uncensored, far longer", "My example video (uncensored)", "My example video", 2 * day, 3000, 600, notDuplicate},
		{"uncensored, other episode", "Homestead Life 12 (uncensored)", "Homestead Life 13", 0, 600, 600, notDuplicate},
		{"no words", "🎉", "🎉", 0, 600, 600, notDuplicate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The first is Patreon's.
			m := compareVideos(storage.ChannelVideo{Title: tc.a, Source: sitePatreon}, storage.ChannelVideo{Title: tc.b, Source: siteYouTube})
			if got := judgeDuplicate(m, tc.gap, tc.lengthA, tc.lengthB); got != tc.want {
				t.Errorf("verdict = %d, want %d (%+v)", got, tc.want, m)
			}
		})
	}
}

// newBothLinksChannel has one YouTube video, ytvideo0001, in the given state.
func newBothLinksChannel(t *testing.T, status string) (*APIServer, storage.Channel) {
	t.Helper()
	api := newLinkTestAPI(t)
	now := time.Now()
	ch := storage.Channel{Name: "Both", Links: []storage.ChannelLink{
		{Source: siteYouTube, ID: "UCboth", URL: "https://www.youtube.com/channel/UCboth"},
		{Source: sitePatreon, ID: "patreon-77", URL: "https://www.patreon.com/both"},
	}}
	if err := api.storage.AddChannel(ch); err != nil {
		t.Fatal(err)
	}
	if err := api.storage.UpsertFeedVideo("UCboth", storage.FeedVideo{ID: "ytvideo0001", Title: "Building a Shed", PublishedAt: now, Duration: 600}); err != nil {
		t.Fatal(err)
	}
	if status == "downloaded" {
		if err := api.storage.MarkVideoAsDownloaded("UCboth", "ytvideo0001", "Building a Shed", now); err != nil {
			t.Fatal(err)
		}
	}
	stored, _ := api.storage.GetChannel("UCboth")
	return api, stored
}

func patreonVideo(title string, seconds int) VideoInfo {
	return VideoInfo{ID: "patreon-5", Title: title, Duration: seconds, PublishTime: time.Now().AddDate(0, 0, -2)}
}

func TestMatchDuplicates(t *testing.T) {
	patreonShort := patreonVideo("Building a Shed", 90)
	for _, tc := range []struct {
		name            string
		status          string
		video           VideoInfo
		wantKept        bool
		wantReview      bool
		wantLinked      bool
		wantPrimaryYT   bool
		wantStoredCount int
	}{
		{"replaces YouTube's while pending", "pending", patreonVideo("Building a Shed (Uncensored)", 601), true, false, true, false, 1},
		{"YouTube's is downloaded", "downloaded", patreonVideo("Building a Shed (Uncensored)", 601), true, true, false, true, 1},
		{"YouTube's is downloading", "downloading", patreonVideo("Building a Shed", 601), true, true, false, true, 1},
		{"only downloaded on request", "pending", patreonShort, false, false, true, true, 1},
		{"uncertain", "downloaded", patreonVideo("Building a Shed", 630), true, true, false, true, 1},
		{"extended cut", "downloaded", patreonVideo("Building a Shed (Extended)", 1200), true, false, false, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api, ch := newBothLinksChannel(t, tc.status)
			if tc.video == patreonShort {
				if err := api.storage.SetVideoDuration("ytvideo0001", 90); err != nil {
					t.Fatal(err)
				}
			}
			if tc.status == "downloading" {
				downloads.Start(ActiveDownload{VideoID: "ytvideo0001", ScopeType: "channel", ScopeID: "UCboth"})
				defer downloads.Finish("ytvideo0001")
			}
			keep, review := matchDuplicates(ch, []VideoInfo{tc.video}, api.storage, NewDownloader(api.config))
			if (len(keep) == 1) != tc.wantKept || (len(review) == 1) != tc.wantReview {
				t.Fatalf("keep = %v, review = %v", keep, review)
			}
			videos, err := api.storage.ChannelVideos("UCboth")
			if err != nil || len(videos) != tc.wantStoredCount {
				t.Fatalf("videos = %+v, err %v", videos, err)
			}
			if videos[0].OnSource(sitePatreon) != tc.wantLinked || (videos[0].Source == siteYouTube) != tc.wantPrimaryYT {
				t.Fatalf("video = %+v", videos[0])
			}
		})
	}
}

// The usual order: Patreon gets a video first and YouTube's copy shows up days later.
func TestYouTubeCopyAppearingLater(t *testing.T) {
	api, ch := newBothLinksChannel(t, "pending")
	if err := api.storage.MarkVideoAsDownloaded("UCboth", "patreon-8", "Fixing the Roof (Early Access)", time.Now().AddDate(0, 0, -7)); err != nil {
		t.Fatal(err)
	}
	if err := api.storage.SetVideoDuration("patreon-8", 900); err != nil {
		t.Fatal(err)
	}
	// The feed doesn't say how long a video is, so that's looked up.
	script := "#!/bin/sh\necho '{\"id\":\"ytvideo0002\",\"duration\":901}'\n"
	if err := os.WriteFile(api.config.YtDlp.Path, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	video := VideoInfo{ID: "ytvideo0002", Title: "Fixing the roof", PublishTime: time.Now()}
	keep, review := matchDuplicates(ch, []VideoInfo{video}, api.storage, NewDownloader(api.config))
	if len(keep) != 0 || len(review) != 0 {
		t.Fatalf("keep = %v, review = %v", keep, review)
	}
	if !api.storage.IsVideoDownloaded("UCboth", "ytvideo0002") {
		t.Fatal("the YouTube copy isn't recognized as downloaded")
	}
}

func TestLinkedVideoIsLeftToTheHealthyLink(t *testing.T) {
	api, ch := newBothLinksChannel(t, "pending")
	matchDuplicates(ch, []VideoInfo{patreonVideo("Building a Shed", 601)}, api.storage, NewDownloader(api.config))
	youTubeCopy := []VideoInfo{{ID: "ytvideo0001", Title: "Building a Shed", PublishTime: time.Now()}}

	ch, _ = api.storage.GetChannel("UCboth")
	if keep, _ := matchDuplicates(ch, youTubeCopy, api.storage, NewDownloader(api.config)); len(keep) != 0 {
		t.Fatal("the YouTube copy should wait for Patreon's")
	}
	if err := api.storage.SetChannelError("patreon-77", "signed out"); err != nil {
		t.Fatal(err)
	}
	ch, _ = api.storage.GetChannel("UCboth")
	if keep, _ := matchDuplicates(ch, youTubeCopy, api.storage, NewDownloader(api.config)); len(keep) != 1 {
		t.Fatal("the YouTube copy should step in when Patreon is failing")
	}
}

func TestResolveDuplicate(t *testing.T) {
	setup := func(t *testing.T, patreonDownloaded bool) (*APIServer, string) {
		api, _ := newBothLinksChannel(t, "downloaded")
		video := storage.FeedVideo{ID: "patreon-5", Title: "Building a Shed", PublishedAt: time.Now()}
		if err := api.storage.UpsertFeedVideo("UCboth", video); err != nil {
			t.Fatal(err)
		}
		if patreonDownloaded {
			if err := api.storage.MarkVideoAsDownloaded("UCboth", video.ID, video.Title, video.PublishedAt); err != nil {
				t.Fatal(err)
			}
		}
		if err := api.storage.FlagDuplicate("patreon-5", "ytvideo0001"); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(api.config.DownloadDir, "Both")
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"Shed-ytvideo0001.mp4", "Shed-ytvideo0001.nfo", "Shed-patreon-5.mp4", "Other-patreon-55.mp4"} {
			if err := os.WriteFile(filepath.Join(dir, name), nil, 0644); err != nil {
				t.Fatal(err)
			}
		}
		return api, dir
	}
	answer := func(api *APIServer, body string) int {
		rec := httptest.NewRecorder()
		api.handleDuplicates(rec, httptest.NewRequest(http.MethodPost, "/api/duplicates", strings.NewReader(body)))
		return rec.Code
	}

	t.Run("keep one", func(t *testing.T) {
		api, dir := setup(t, true)
		if code := answer(api, `{"video_ids":["ytvideo0001","patreon-5"],"keep":"patreon-5"}`); code != http.StatusOK {
			t.Fatalf("status = %d", code)
		}
		files := listFileNames(dir)
		if len(files) != 2 || !files["Shed-patreon-5.mp4"] || !files["Other-patreon-55.mp4"] {
			t.Fatalf("files left = %v", files)
		}
		videos, _ := api.storage.ChannelVideos("UCboth")
		if len(videos) != 1 || videos[0].ID != "patreon-5" || !api.storage.IsVideoDownloaded("UCboth", "ytvideo0001") {
			t.Fatalf("videos = %+v", videos)
		}
	})
	t.Run("keep both", func(t *testing.T) {
		api, dir := setup(t, true)
		if code := answer(api, `{"video_ids":["ytvideo0001","patreon-5"]}`); code != http.StatusOK {
			t.Fatalf("status = %d", code)
		}
		if n := len(listFileNames(dir)); n != 4 {
			t.Fatalf("%d files left, want all 4", n)
		}
		if err := api.storage.FlagDuplicate("patreon-5", "ytvideo0001"); err != nil {
			t.Fatal(err)
		}
		if open, _ := api.storage.OpenDuplicates(); len(open) != 0 {
			t.Fatal("an answered pair was raised again")
		}
	})
	t.Run("the kept copy must exist", func(t *testing.T) {
		api, dir := setup(t, false)
		if code := answer(api, `{"video_ids":["ytvideo0001","patreon-5"],"keep":"patreon-5"}`); code != http.StatusConflict {
			t.Fatalf("status = %d, want 409", code)
		}
		if n := len(listFileNames(dir)); n != 4 {
			t.Fatalf("%d files left, want all 4", n)
		}
	})
	t.Run("only flagged pairs", func(t *testing.T) {
		api, _ := setup(t, true)
		if code := answer(api, `{"video_ids":["ytvideo0001","patreon-55"],"keep":"patreon-55"}`); code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", code)
		}
		if code := answer(api, `{"video_ids":["ytvideo0001","patreon-5"],"keep":"other"}`); code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", code)
		}
	})
}
