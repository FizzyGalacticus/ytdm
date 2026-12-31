package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ytdm/storage"
)

func TestPatreonPostID(t *testing.T) {
	for url, want := range map[string]string{
		"https://www.patreon.com/posts/170723691":                          "patreon-170723691",
		"https://www.patreon.com/patreon/posts/one-roll-to-rule-170723691": "patreon-170723691",
		"https://www.patreon.com/posts/episode-166-of-743933?utm=1":        "patreon-743933",
		"https://www.patreon.com/creation?hid=754133":                      "patreon-754133",
		"https://www.patreon.com/patreon":                                  "",
		"https://example.com/posts/123":                                    "",
		"https://www.youtube.com/watch?v=dQw4w9WgXcQ":                      "",
	} {
		if got := patreonPostID(url); got != want {
			t.Errorf("patreonPostID(%q) = %q, want %q", url, got, want)
		}
	}
}

func TestOutputPatternForID(t *testing.T) {
	for pattern, want := range map[string]string{
		"%(title)s-%(id)s.%(ext)s":    "%(title)s-patreon-1-2.%(ext)s",
		"%(id).20s %(title)s.%(ext)s": "patreon-1-2 %(title)s.%(ext)s",
		"%(title)s.%(ext)s":           "%(title)s-patreon-1-2.%(ext)s",
		"":                            "-patreon-1-2.%(ext)s",
	} {
		if got := outputPatternForID(pattern, "patreon-1-2"); got != want {
			t.Errorf("outputPatternForID(%q) = %q, want %q", pattern, got, want)
		}
	}
}

// newPatreonTestAPI has a yt-dlp that lists posts (newest first) for a campaign, answers a
// post lookup with files/<number>, and "downloads" by writing the files yt-dlp would. Every
// call is appended to calls.log.
func newPatreonTestAPI(t *testing.T, posts []string, answers map[string]string) (*APIServer, string) {
	t.Helper()
	api := newLinkTestAPI(t)
	dir := filepath.Dir(api.config.YtDlp.Path)
	var entries []map[string]string
	for _, post := range posts {
		entries = append(entries, map[string]string{"url": "https://www.patreon.com/c/posts/some-title-" + post})
	}
	listing, _ := json.Marshal(map[string]any{"id": "77", "extractor": "patreon:campaign", "entries": entries})
	files := map[string]string{"list": string(listing)}
	for post, answer := range answers {
		files["post-"+post] = answer
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	script := `#!/bin/sh
dir='` + dir + `'
echo "$@" >> "$dir/calls.log"
out=
prev=
for a; do
  [ "$prev" = -o ] && out=$a
  [ "$prev" = --print ] && id=$(echo "${a#after_move:}" | cut -f1)
  prev=$a; url=$a
done
case "$url" in
  */m/*) cat "$dir/list"; exit ;;
esac
if [ -n "$out" ]; then
  base=$(echo "$out" | sed 's/%(title)s/T/; s/%([^)]*)s//; s/\.%(ext)s$//')
  mkdir -p "$(dirname "$base")"
  echo v > "$base.mp4"
  echo '{"id":"999","title":"Post title","timestamp":1790697625,"uploader":"Creator"}' > "$base.info.json"
  printf '%s\tPost title\n' "$id"
  exit
fi
post="$dir/post-${url##*/}"
if [ -f "$post.err" ]; then cat "$post.err" >&2; fi
[ -f "$post" ] && cat "$post"
`
	if err := os.WriteFile(api.config.YtDlp.Path, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	old := channelListingMemory
	channelListingMemory = &listingMemory{outsideWindow: map[string]time.Time{}, unavailableUntil: map[string]time.Time{}, locked: map[string]bool{}}
	t.Cleanup(func() { channelListingMemory = old })
	return api, filepath.Join(dir, "calls.log")
}

func patreonAnswer(post string, at time.Time, extra string) string {
	return fmt.Sprintf(`{"id":%q,"extractor_key":"Patreon","title":"Post %s","timestamp":%d,"channel_id":"77","uploader":"Creator"%s}`, post, post, at.Unix(), extra)
}

func youTubeAnswer(id string, at time.Time) string {
	return fmt.Sprintf(`{"id":%q,"extractor_key":"Youtube","title":"On YouTube","timestamp":%d,"channel_id":"UCboth","uploader":"Creator","uploader_id":"@creator","ext":"mp4","duration":600}`, id, at.Unix())
}

const videoFields = `,"ext":"mp4","duration":600.25`

func lookups(t *testing.T, calls string) (n int) {
	t.Helper()
	data, _ := os.ReadFile(calls)
	return strings.Count(string(data), "--ignore-no-formats-error")
}

func checkOnce(t *testing.T, api *APIServer, channelID string) []DownloadRequest {
	t.Helper()
	queue := make(chan DownloadRequest, 100)
	if !checkAndQueueChannel(context.Background(), channelID, api.storage, NewDownloader(api.config), queue) {
		t.Fatal("the channel is gone")
	}
	close(queue)
	var reqs []DownloadRequest
	for req := range queue {
		reqs = append(reqs, req)
	}
	return reqs
}

func requestIDs(reqs []DownloadRequest) string {
	var ids []string
	for _, req := range reqs {
		ids = append(ids, req.VideoID)
	}
	return strings.Join(ids, " ")
}

func TestPatreonChannelCheck(t *testing.T) {
	now := time.Now()
	days := func(n int) time.Time { return now.AddDate(0, 0, -n) }
	api, calls := newPatreonTestAPI(t, []string{"109", "108", "107", "106", "105", "104", "103", "102", "101"}, map[string]string{
		"109": patreonAnswer("109", days(1), videoFields),
		"108": patreonAnswer("108", days(2), ""), // text
		"107": patreonAnswer("107", days(3), `,"ext":"mp3"`),
		"106": patreonAnswer("106", days(4), ""), "106.err": "WARNING: [patreon] 106: You do not have access to this post",
		"105": youTubeAnswer("ytembed0001", days(400)), // an old video in a new post doesn't end the scan
		"104": youTubeAnswer("ytembed0002", days(6)),
		"103": `{"_type":"playlist","id":"103","extractor_key":"Patreon","timestamp":` + fmt.Sprint(days(7).Unix()) + `,"entries":[` +
			patreonAnswer("103-1", days(7), videoFields) + `,null,` + patreonAnswer("103-3", days(7), `,"ext":"mp4","duration":45.9`) + `]}`,
		"102": patreonAnswer("102", days(300), videoFields),
		"101": patreonAnswer("101", days(301), videoFields),
	})
	if err := api.storage.AddChannel(storage.Channel{ID: "patreon-77", Name: "Creator", URL: "https://www.patreon.com/c", RetentionDays: 60}); err != nil {
		t.Fatal(err)
	}

	reqs := checkOnce(t, api, "patreon-77")
	if got, want := requestIDs(reqs), "patreon-109 ytembed0002 patreon-103-1"; got != want {
		t.Fatalf("queued %q, want %q", got, want)
	}
	if got := lookups(t, calls); got != 8 {
		t.Fatalf("%d posts were looked up, want 8 (stopping at the first old one)", got)
	}
	if reqs[1].VideoURL != "https://www.youtube.com/watch?v=ytembed0002" {
		t.Fatalf("embedded video URL = %s", reqs[1].VideoURL)
	}
	ch, _ := api.storage.GetChannel("patreon-77")
	if !ch.BacklogScanComplete || !strings.Contains(ch.LastError, "1 Patreon post(s) are locked") {
		t.Fatalf("channel after check: complete=%v error=%q", ch.BacklogScanComplete, ch.LastError)
	}
	for _, fv := range ch.FeedVideos {
		if fv.ManualDownloadOnly != (fv.ID == "patreon-103-3") {
			t.Errorf("%s manual only = %v", fv.ID, fv.ManualDownloadOnly)
		}
	}

	// Later checks return what's pending without looking anything up again.
	if got := requestIDs(checkOnce(t, api, "patreon-77")); got != "patreon-109 ytembed0002 patreon-103-1" {
		t.Fatalf("second check queued %q", got)
	}
	if got := lookups(t, calls); got != 8 {
		t.Fatalf("second check raised lookups to %d", got)
	}

	// New cookies give locked posts another try.
	channelListingMemory.retryUnavailable(sitePatreon)
	checkOnce(t, api, "patreon-77")
	if got := lookups(t, calls); got <= 8 {
		t.Fatal("locked posts weren't retried after new cookies")
	}
}

func TestPatreonEmbedOfDownloadedYouTubeVideo(t *testing.T) {
	now := time.Now()
	api, _ := newPatreonTestAPI(t, []string{"105"}, map[string]string{"105": youTubeAnswer("ytembed0001", now.AddDate(0, 0, -2))})
	ch := storage.Channel{Name: "Both", RetentionDays: 60, Links: []storage.ChannelLink{
		{Source: siteYouTube, ID: "UCboth", URL: "https://www.youtube.com/channel/UCboth"},
		{Source: sitePatreon, ID: "patreon-77", URL: "https://www.patreon.com/c"},
	}}
	if err := api.storage.AddChannel(ch); err != nil {
		t.Fatal(err)
	}
	if err := api.storage.MarkVideoAsDownloaded("UCboth", "ytembed0001", "On YouTube", now); err != nil {
		t.Fatal(err)
	}
	stored, _ := api.storage.GetChannel("UCboth")
	link, _ := stored.Link(sitePatreon)
	queue := make(chan DownloadRequest, 10)
	if !checkAndQueueChannelLink(context.Background(), stored, link, api.storage, NewDownloader(api.config), queue) || len(queue) != 0 {
		t.Fatalf("queued %d downloads for a video the channel already has", len(queue))
	}
	if !api.storage.IsVideoDownloaded("UCboth", "patreon-105") {
		t.Fatal("the post wasn't linked to the downloaded video")
	}
}

func TestPatreonBacklogContinuesAcrossChecks(t *testing.T) {
	var posts []string
	answers := map[string]string{}
	for i := 0; i < channelListingMaxExtractions+5; i++ {
		post := fmt.Sprint(9000 - i)
		posts = append(posts, post)
		answers[post] = patreonAnswer(post, time.Now().Add(-time.Duration(i)*time.Hour), videoFields)
	}
	api, calls := newPatreonTestAPI(t, posts, answers)
	if err := api.storage.AddChannel(storage.Channel{ID: "patreon-77", Name: "C", URL: "https://www.patreon.com/c", SkipAutoDownload: true, CutoffDate: time.Now().AddDate(-1, 0, 0)}); err != nil {
		t.Fatal(err)
	}
	checkOnce(t, api, "patreon-77")
	if ch, _ := api.storage.GetChannel("patreon-77"); ch.BacklogScanComplete || len(ch.FeedVideos) != channelListingMaxExtractions {
		t.Fatalf("after the first check: complete=%v, %d videos", ch.BacklogScanComplete, len(ch.FeedVideos))
	}
	checkOnce(t, api, "patreon-77")
	if ch, _ := api.storage.GetChannel("patreon-77"); !ch.BacklogScanComplete || len(ch.FeedVideos) != len(posts) {
		t.Fatalf("after the second check: complete=%v, %d videos", ch.BacklogScanComplete, len(ch.FeedVideos))
	}
	if data, _ := os.ReadFile(calls); !strings.Contains(string(data), "--playlist-end 1000") {
		t.Fatal("the first scan should list far back")
	}
}

func TestPatreonDownloadNaming(t *testing.T) {
	api, calls := newPatreonTestAPI(t, nil, nil)
	d := NewDownloader(api.config)
	for _, id := range []string{"patreon-103-1", "patreon-103-2"} {
		result, err := d.DownloadVideoWithOptions(storage.VideoURL(id), id, "Creator", "", "", false, true, DownloadOptions{})
		if err != nil || !result.Downloaded || result.VideoID != id {
			t.Fatalf("%s: result %+v, err %v", id, result, err)
		}
	}
	files := listFileNames(filepath.Join(api.config.DownloadDir, "Creator"))
	for _, name := range []string{
		"S2026E0929160025 Posttitle1-patreon-103-1.mp4", "S2026E0929160025 Posttitle1-patreon-103-1.nfo",
		"S2026E0929160026 Posttitle2-patreon-103-2.mp4", "S2026E0929160026 Posttitle2-patreon-103-2.info.json",
	} {
		if !files[name] {
			t.Errorf("missing %s in %v", name, files)
		}
	}
	data, _ := os.ReadFile(calls)
	for _, want := range []string{"--playlist-items 2", "duration>=?120"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("yt-dlp wasn't given %q", want)
		}
	}
	if strings.Contains(string(data), "--sponsorblock-mark") {
		t.Error("SponsorBlock doesn't cover Patreon")
	}
}

func TestAddPatreonPostAsVideo(t *testing.T) {
	now := time.Now()
	api, _ := newPatreonTestAPI(t, nil, map[string]string{
		"1": patreonAnswer("1", now, videoFields),
		"2": patreonAnswer("2", now, ""), "2.err": "WARNING: [patreon] 2: You do not have access to this post",
		"3": `{"_type":"playlist","id":"3","extractor_key":"Patreon","entries":[` + patreonAnswer("3-1", now, videoFields) + `,` + youTubeAnswer("ytembed0001", now) + `]}`,
	})
	add := func(post string) int {
		code, _ := callChannelAPI(t, api.addVideo, http.MethodPost, "/api/videos", `{"url":"https://www.patreon.com/c/posts/title-`+post+`"}`)
		return code
	}
	if code := add("1"); code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	if code := add("2"); code != http.StatusBadRequest {
		t.Fatalf("locked post status = %d", code)
	}
	if code := add("3"); code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	for _, id := range []string{"patreon-1", "patreon-3-1", "ytembed0001"} {
		if !api.storage.HasVideo(id) {
			t.Errorf("%s isn't tracked", id)
		}
	}
	if v, _ := api.storage.GetVideo("patreon-1"); v.UploaderID != "patreon-77" || v.Uploader != "Creator" || v.URL != "https://www.patreon.com/posts/1" {
		t.Errorf("video = %+v", v)
	}
}

// Adding Patreon to a channel replaces the YouTube videos it already has with uncensored
// copies, however old, without fetching the rest of Patreon's old posts.
func TestNewPatreonLinkReplacesCensoredVideos(t *testing.T) {
	now := time.Now()
	days := func(n int) time.Time { return now.AddDate(0, 0, -n) }
	titled := func(post, title string, at time.Time, seconds int) string {
		return fmt.Sprintf(`{"id":%q,"extractor_key":"Patreon","title":%q,"timestamp":%d,"channel_id":"77","uploader":"Creator","ext":"mp4","duration":%d}`, post, title, at.Unix(), seconds)
	}
	api, calls := newPatreonTestAPI(t, []string{"109", "108", "107", "106", "105"}, map[string]string{
		"109": titled("109", "Something new", days(1), 600),
		"108": titled("108", "Old and only on Patreon (Uncensored)", days(100), 600),
		"107": titled("107", "My example video (uncensored)", days(200), 660), // a longer cut
		"106": titled("106", "Another old one", days(201), 600),               // the same as YouTube's
		"105": titled("105", "Far too old (uncensored)", days(400), 600),
	})
	ch := storage.Channel{Name: "Creator", RetentionDays: 30, DisablePruning: true, Links: []storage.ChannelLink{
		{Source: siteYouTube, ID: "UCboth", URL: "https://www.youtube.com/channel/UCboth"},
		{Source: sitePatreon, ID: "patreon-77", URL: "https://www.patreon.com/c"},
	}}
	if err := api.storage.AddChannel(ch); err != nil {
		t.Fatal(err)
	}
	for id, title := range map[string]string{"ytvideo0001": "My example video", "ytvideo0002": "Another old one"} {
		if err := api.storage.MarkVideoAsDownloaded("UCboth", id, title, days(199)); err != nil {
			t.Fatal(err)
		}
		if err := api.storage.SetVideoDuration(id, 600); err != nil {
			t.Fatal(err)
		}
	}
	check := func() string {
		stored, _ := api.storage.GetChannel("UCboth")
		link, _ := stored.Link(sitePatreon)
		queue := make(chan DownloadRequest, 10)
		if !checkAndQueueChannelLink(context.Background(), stored, link, api.storage, NewDownloader(api.config), queue) {
			t.Fatal("the check failed")
		}
		close(queue)
		var reqs []DownloadRequest
		for req := range queue {
			reqs = append(reqs, req)
		}
		return requestIDs(reqs)
	}
	if got, want := check(), "patreon-109 patreon-107"; got != want {
		t.Fatalf("queued %q, want %q", got, want)
	}
	if got := lookups(t, calls); got != 5 {
		t.Errorf("%d posts were looked up, want 5", got)
	}
	open, err := api.storage.OpenDuplicates()
	if err != nil || len(open) != 1 {
		t.Fatalf("open = %+v, %v", open, err)
	}

	// Not downloaded yet: later scans and cleanups don't lose it.
	if _, err := api.storage.PurgeExpiredVideos(now, 30); err != nil {
		t.Fatal(err)
	}
	if got := check(); got != "patreon-109 patreon-107" {
		t.Fatalf("second check queued %q", got)
	}
	if got := lookups(t, calls); got != 5 {
		t.Errorf("the second check raised lookups to %d", got)
	}

	// Nothing to replace anymore, so it's cleaned up like any old pending video.
	if err := api.storage.DismissDuplicate("patreon-107", "ytvideo0001"); err != nil {
		t.Fatal(err)
	}
	if got := check(); got != "patreon-109" {
		t.Fatalf("after keeping only YouTube's, queued %q", got)
	}
}
