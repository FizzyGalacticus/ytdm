package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"ytdm/storage"
)

// importTestYtDlp lists files/list-yt or list-pt, answers lookups with files/info-<id>, and
// writes the companions of a video that has an answer.
const importTestYtDlp = `#!/bin/sh
dir='%s'
out=; prev=
for a; do [ "$prev" = -o ] && out=$a; prev=$a; url=$a; done
case "$url" in
  */m/*) cat "$dir/list-pt"; exit ;;
  */channel/*) cat "$dir/list-yt"; exit ;;
esac
id=${url##*[/=]}
[ -f "$dir/info-$id" ] || { echo "ERROR: Video unavailable" >&2; exit 1; }
if [ -n "$out" ]; then
  base=${out%%.%%(ext)s}
  cp "$dir/info-$id" "$base.info.json"; echo jpg > "$base.jpg"; echo sub > "$base.en.srt"
  exit
fi
cat "$dir/info-$id"
`

// importTestFfprobe reports the length and tags a test file has as its content.
const importTestFfprobe = `#!/bin/sh
for a; do f=$a; done
cat "$f"
`

type importTest struct {
	*testing.T
	api *APIServer
	im  importer
	dir string // the channel's folder
	bin string
	now time.Time
}

var importPublished = time.Date(2026, 5, 4, 10, 20, 30, 0, time.UTC)

func newImportTest(t *testing.T) *importTest {
	t.Helper()
	api := newLinkTestAPI(t)
	bin := filepath.Dir(api.config.YtDlp.Path)
	it := &importTest{T: t, api: api, bin: bin, dir: filepath.Join(api.config.DownloadDir, "Both"), now: time.Now()}
	it.im = importer{store: api.storage, downloader: NewDownloader(api.config)}

	old := ffprobePath
	ffprobePath = filepath.Join(bin, "ffprobe")
	t.Cleanup(func() { ffprobePath = old })
	it.write(api.config.YtDlp.Path, fmt.Sprintf(importTestYtDlp, bin), 0755)
	it.write(ffprobePath, importTestFfprobe, 0755)
	clear(importShared.listings)

	it.write(filepath.Join(bin, "list-yt"), `{"id":"UCboth","entries":[
		{"id":"ytvideo0001","title":"Building a Garden Shed","duration":600},
		{"id":"ytvideo0002","title":"Homestead Life Episode 12","duration":900},
		{"id":"ytvideo0003","title":"Homestead Life Episode 13","duration":901},
		{"id":"ytvideo0004","title":"Vlog","duration":300}]}`, 0644)
	it.write(filepath.Join(bin, "list-pt"), `{"id":"77","entries":[
		{"url":"https://www.patreon.com/both/posts/secret-workshop-1001"},
		{"url":"https://www.patreon.com/both/posts/locked-tour-of-1002"},
		{"url":"https://www.patreon.com/both/posts/just-some-news-1003"}]}`, 0644)
	for id, title := range map[string]string{"ytvideo0001": "Building a Garden Shed", "ytvideo0002": "Homestead Life Episode 12", "ytvideo0004": "Vlog"} {
		it.write(filepath.Join(bin, "info-"+id), fmt.Sprintf(`{"id":%q,"title":%q,"timestamp":%d,"channel_id":"UCboth","uploader":"Both","extractor_key":"Youtube","ext":"mp4"}`, id, title, importPublished.Unix()), 0644)
	}
	it.write(filepath.Join(bin, "info-1001"), fmt.Sprintf(`{"id":"1001","title":"Secret Workshop Tour Uncut","timestamp":%d,"channel_id":"77","extractor_key":"Patreon","ext":"mp4","duration":700.5}`, importPublished.Unix()), 0644)

	if err := api.storage.AddChannel(storage.Channel{Name: "Both", Links: []storage.ChannelLink{
		{Source: siteYouTube, ID: "UCboth", URL: "https://www.youtube.com/channel/UCboth"},
		{Source: sitePatreon, ID: "patreon-77", URL: "https://www.patreon.com/both"},
	}}); err != nil {
		t.Fatal(err)
	}
	return it
}

func (it *importTest) write(path, body string, mode os.FileMode) {
	it.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		it.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		it.Fatal(err)
	}
}

// addVideo puts a video file in the channel's folder, last changed an hour ago.
func (it *importTest) addVideo(name string, seconds int, tags string) {
	it.Helper()
	path := filepath.Join(it.dir, name)
	it.write(path, fmt.Sprintf(`{"format":{"duration":"%d.2","tags":{%s}}}`, seconds, tags), 0644)
	at := it.now.Add(-time.Hour)
	if err := os.Chtimes(path, at, at); err != nil {
		it.Fatal(err)
	}
}

func (it *importTest) scan() []storage.ImportFile {
	it.Helper()
	it.im.scan(context.Background(), it.now)
	files, err := it.api.storage.ImportFiles()
	if err != nil {
		it.Fatal(err)
	}
	return files
}

func (it *importTest) files() []string {
	var names []string
	entries, _ := os.ReadDir(it.dir)
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	slices.Sort(names)
	return names
}

func (it *importTest) wantFiles(want ...string) {
	it.Helper()
	slices.Sort(want)
	if got := it.files(); !slices.Equal(got, want) {
		it.Errorf("files:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func (it *importTest) downloaded() map[string]storage.DownloadedVideo {
	ch, _ := it.api.storage.GetChannel("UCboth")
	videos := map[string]storage.DownloadedVideo{}
	for _, v := range ch.DownloadedVideos {
		videos[v.ID] = v
	}
	return videos
}

func (it *importTest) decide(name, action, video string) (int, string) {
	it.Helper()
	body, _ := json.Marshal(map[string]string{"channel_id": "UCboth", "name": name, "action": action, "video": video})
	rec := httptest.NewRecorder()
	it.api.handleImports(rec, httptest.NewRequest(http.MethodPost, "/api/imports", strings.NewReader(string(body))))
	return rec.Code, rec.Body.String()
}

const (
	shedStem = "S2026E0504102030 BuildingaGardenShed-ytvideo0001"
	tourStem = "S2026E0504102030 SecretWorkshopTourUncut-patreon-1001"
)

func withExts(stem string, exts ...string) []string {
	for i := range exts {
		exts[i] = stem + exts[i]
	}
	return exts
}

func TestImportMatchesByTitleAndLength(t *testing.T) {
	it := newImportTest(t)
	it.addVideo("Both - Building a Garden Shed (1080p).mkv", 602, "")
	it.write(filepath.Join(it.dir, "Both - Building a Garden Shed (1080p).nfo"), "mine", 0644)
	it.write(filepath.Join(it.dir, "Both - Building a Garden Shed (1080p).png"), "mine", 0644)
	it.write(filepath.Join(it.dir, "folder.jpg"), "server's", 0644)

	if left := it.scan(); len(left) != 0 {
		t.Fatalf("left over: %+v", left)
	}
	// The user's .nfo and image are kept, so no .jpg is added.
	it.wantFiles(append(withExts(shedStem, ".mkv", ".nfo", ".png", ".info.json", ".en.srt"), "folder.jpg")...)
	if data, _ := os.ReadFile(filepath.Join(it.dir, shedStem+".nfo")); string(data) != "mine" {
		t.Errorf("the user's .nfo was replaced: %q", data)
	}
	v, ok := it.downloaded()["ytvideo0001"]
	if !ok || v.Title != "Building a Garden Shed" || !v.PublishDate.Equal(importPublished) || time.Since(v.DownloadDate) > time.Minute || v.DisablePruning {
		t.Errorf("video = %+v", v)
	}
	// Nothing is left to do.
	before := it.files()
	it.scan()
	it.wantFiles(before...)
}

func TestImportPatreonVideos(t *testing.T) {
	for name, tc := range map[string]struct{ file, tags string }{
		"title from the post's URL": {"Secret workshop tour (uncut).mp4", ""},
		"address in the tags":       {"holiday.mp4", `"comment":"https://www.patreon.com/posts/1001"`},
		"yt-dlp's default name":     {"whatever [1001].mp4", ""},
		"ytdm's own name":           {tourStem + ".mp4", ""},
	} {
		t.Run(name, func(t *testing.T) {
			it := newImportTest(t)
			it.addVideo(tc.file, 700, tc.tags)
			if left := it.scan(); len(left) != 0 {
				t.Fatalf("left over: %+v", left)
			}
			it.wantFiles(withExts(tourStem, ".mp4", ".nfo", ".jpg", ".info.json", ".en.srt")...)
			if _, ok := it.downloaded()["patreon-1001"]; !ok {
				t.Errorf("downloaded = %+v", it.downloaded())
			}
		})
	}
}

func TestImportAsksWhenUncertain(t *testing.T) {
	it := newImportTest(t)
	it.addVideo("Homestead Life.mp4", 900, "")                           // which episode?
	it.addVideo("Building a Garden Shed.mp4", 1500, "")                  // another cut
	it.addVideo("Vlog.mp4", 300, "")                                     // too little to go by
	it.addVideo("Birthday party.mp4", 50, "")                            // nothing like it
	it.addVideo("Secret Workshop Tour Uncut.mp4", 0, "")                 // broken
	it.addVideo("clip.f137.mp4", 600, "")                                // yt-dlp's leftovers
	it.write(filepath.Join(it.dir, "Being copied.mp4"), "partial", 0644) // changed just now
	before := it.files()

	left := map[string]storage.ImportFile{}
	for _, f := range it.scan() {
		left[f.Name] = f
	}
	it.wantFiles(before...)
	if len(left) != 5 || len(it.downloaded()) != 0 {
		t.Fatalf("left = %+v, downloaded %+v", left, it.downloaded())
	}
	ids := func(name string) (ids string) {
		for _, c := range left[name].Candidates {
			ids += c.ID + " "
		}
		return ids
	}
	if got := ids("Homestead Life.mp4"); got != "ytvideo0002 ytvideo0003 " {
		t.Errorf("suggestions for an episode = %q", got)
	}
	if !strings.HasPrefix(ids("Vlog.mp4"), "ytvideo0004 ") || !strings.HasPrefix(ids("Building a Garden Shed.mp4"), "ytvideo0001 ") {
		t.Errorf("suggestions = %q, %q", ids("Vlog.mp4"), ids("Building a Garden Shed.mp4"))
	}
	if ids("Birthday party.mp4") != "" || !strings.Contains(left["Secret Workshop Tour Uncut.mp4"].Reason, "can't be read") {
		t.Errorf("left = %+v", left)
	}

	// A suggestion, an address, leaving it alone, and deleting it.
	it.write(filepath.Join(it.dir, "Birthday party.en.srt"), "sub", 0644)
	for _, step := range [][3]string{
		{"Vlog.mp4", "match", "ytvideo0004"},
		{"Homestead Life.mp4", "match", "https://youtu.be/ytvideo0002?t=5"},
		{"Building a Garden Shed.mp4", "ignore", ""},
		{"Birthday party.mp4", "delete", ""},
	} {
		if code, body := it.decide(step[0], step[1], step[2]); code != http.StatusOK {
			t.Errorf("%v: %d %s", step, code, body)
		}
	}
	got := it.downloaded()
	if _, ok := got["ytvideo0004"]; !ok || len(got) != 2 {
		t.Errorf("downloaded = %+v", got)
	}
	files := it.files()
	if slices.ContainsFunc(files, func(name string) bool { return strings.HasPrefix(name, "Birthday") }) || !slices.Contains(files, "Building a Garden Shed.mp4") {
		t.Errorf("files = %v", files)
	}
	if again := it.scan(); len(again) != 2 { // the broken one and the ignored one
		t.Errorf("after deciding: %+v", again)
	}
	for _, bad := range [][3]string{{"../../etc/passwd", "delete", ""}, {"clip.f137.mp4", "delete", ""}, {"Secret Workshop Tour Uncut.mp4", "match", "nonsense"}, {"Secret Workshop Tour Uncut.mp4", "replace", ""}} {
		if code, _ := it.decide(bad[0], bad[1], bad[2]); code != http.StatusNotFound && code != http.StatusBadRequest {
			t.Errorf("%v: status %d", bad, code)
		}
	}
}

func TestImportLeavesSecondCopiesToTheUser(t *testing.T) {
	for _, action := range []string{"replace", "delete"} {
		t.Run(action, func(t *testing.T) {
			it := newImportTest(t)
			if err := it.api.storage.MarkVideoAsDownloaded("UCboth", "ytvideo0001", "Building a Garden Shed", importPublished); err != nil {
				t.Fatal(err)
			}
			it.addVideo(shedStem+".mp4", 600, "")
			it.write(filepath.Join(it.dir, shedStem+".nfo"), "ytdm's", 0644)
			it.addVideo("Building a Garden Shed [ytvideo0001].webm", 600, "")

			left := it.scan()
			if len(left) != 1 || left[0].DuplicateOf == nil || left[0].DuplicateOf.ID != "ytvideo0001" || left[0].Name != "Building a Garden Shed [ytvideo0001].webm" {
				t.Fatalf("left = %+v", left)
			}
			if code, body := it.decide(left[0].Name, action, ""); code != http.StatusOK {
				t.Fatalf("%d %s", code, body)
			}
			if action == "replace" {
				it.wantFiles(withExts(shedStem, ".webm", ".nfo", ".jpg", ".info.json", ".en.srt")...)
			} else {
				it.wantFiles(withExts(shedStem, ".mp4", ".nfo")...)
			}
			if _, ok := it.downloaded()["ytvideo0001"]; !ok || len(it.scan()) != 0 {
				t.Errorf("downloaded = %+v", it.downloaded())
			}
		})
	}
}

func TestImportedPatreonCopyOfADownloadedYouTubeVideoIsFlagged(t *testing.T) {
	it := newImportTest(t)
	if err := it.api.storage.MarkVideoAsDownloaded("UCboth", "ytvideo0009", "Secret Workshop Tour", importPublished); err != nil {
		t.Fatal(err)
	}
	if err := it.api.storage.SetVideoDuration("ytvideo0009", 700); err != nil {
		t.Fatal(err)
	}
	it.addVideo("S2026E0504102030 SecretWorkshopTour-ytvideo0009.mp4", 700, "")
	it.addVideo("mine.mp4", 700, `"comment":"https://www.patreon.com/posts/1001"`)
	it.scan()
	open, err := it.api.storage.OpenDuplicates()
	if err != nil || len(open) != 1 || len(it.downloaded()) != 2 {
		t.Fatalf("open = %+v, %v; downloaded %+v", open, err, it.downloaded())
	}
}

func TestImportPutsFilesBackWhenItFails(t *testing.T) {
	it := newImportTest(t)
	it.addVideo("Building a Garden Shed.mp4", 600, "")
	it.write(filepath.Join(it.dir, "Building a Garden Shed.srt"), "sub", 0644)
	it.write(filepath.Join(it.dir, "Building a Garden Shed.nfo"), "mine", 0644)
	// In the way of the last rename.
	it.write(filepath.Join(it.dir, shedStem+".srt"), "other", 0644)
	before := it.files()
	left := it.scan()
	it.wantFiles(before...)
	if len(left) != 1 || !strings.Contains(left[0].Reason, "already exists") || len(it.downloaded()) != 0 {
		t.Fatalf("left = %+v, downloaded %+v", left, it.downloaded())
	}
}

func TestImportVideosNoLongerOnTheSite(t *testing.T) {
	it := newImportTest(t)
	// Known from before, but the site no longer has it.
	if err := it.api.storage.MarkVideoAsDownloaded("UCboth", "ytvideo0008", "Deleted Video About Bees", importPublished); err != nil {
		t.Fatal(err)
	}
	if err := it.api.storage.RemoveDownloadedVideo("UCboth", "ytvideo0008"); err != nil {
		t.Fatal(err)
	}
	it.addVideo("Deleted Video About Bees.mp4", 400, "")
	if left := it.scan(); len(left) != 0 {
		t.Fatalf("left = %+v", left)
	}
	stem := "S2026E0504102030 DeletedVideoAboutBees-ytvideo0008"
	if data, _ := os.ReadFile(filepath.Join(it.dir, stem+".nfo")); !strings.Contains(string(data), "<runtime>6</runtime>") {
		t.Errorf("the .nfo lacks the file's length: %s", data)
	}
	it.wantFiles(withExts(stem, ".mp4", ".nfo", ".info.json")...)
	if _, ok := it.downloaded()["ytvideo0008"]; !ok {
		t.Error("not tracked again")
	}
}

func TestImportUsesTheFilesOwnInfoJSON(t *testing.T) {
	it := newImportTest(t)
	it.addVideo("shed.mp4", 610, "")
	it.write(filepath.Join(it.dir, "shed.info.json"), `{"id":"ytvideo0001","title":"Original Shed Title","webpage_url":"https://www.youtube.com/watch?v=ytvideo0001","upload_date":"20260504","timestamp":1777890030}`, 0644)
	if left := it.scan(); len(left) != 0 {
		t.Fatalf("left = %+v", left)
	}
	it.wantFiles(withExts("S2026E0504102030 OriginalShedTitle-ytvideo0001", ".mp4", ".nfo", ".jpg", ".info.json", ".en.srt")...)
}

func TestTitleFromFilename(t *testing.T) {
	for name, want := range map[string]string{
		"2026-05-04 Building_a_Shed-1080p.mp4":            "Building a Shed",
		"Both - Building a Shed [dQw4w9WgXcQ].webm":       "Building a Shed",
		"20260504 - Building a Shed [170723691].mp4":      "Building a Shed",
		"S2026E0504102030 BuildingaShed-patreon-5000.mp4": "BuildingaShed",
		"Homestead Life 12.mp4":                           "Homestead Life 12",
	} {
		if got := titleFromFilename(name, "Both"); got != want {
			t.Errorf("titleFromFilename(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestImportSetting(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("data", 0755); err != nil {
		t.Fatal(err)
	}
	// A config from before the setting existed has it on.
	if err := os.WriteFile("data/config.json", []byte(`{"retention_days":7}`), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig("data/config.json")
	if err != nil || !cfg.ImportFiles {
		t.Fatalf("import_files = %v, %v", cfg, err)
	}
	api := &APIServer{config: cfg}
	shown := func() string {
		rec := httptest.NewRecorder()
		api.handleConfig(rec, httptest.NewRequest(http.MethodGet, "/api/config", nil))
		return rec.Body.String()
	}
	if !strings.Contains(shown(), `"import_files":true`) {
		t.Errorf("config = %s", shown())
	}
	api.handleConfig(httptest.NewRecorder(), httptest.NewRequest(http.MethodPut, "/api/config", strings.NewReader(`{"import_files":false}`)))
	if cfg.ImportFiles || !strings.Contains(shown(), `"import_files":false`) {
		t.Errorf("turning it off didn't stick: %s", shown())
	}
}

func (it *importTest) addQuality(name string, seconds, width, height, kbps int, codec string) {
	it.Helper()
	path := filepath.Join(it.dir, name)
	it.write(path, fmt.Sprintf(`{"format":{"duration":"%d.2"},"streams":[{"codec_type":"video","codec_name":%q,"width":%d,"height":%d,"avg_frame_rate":"30/1","bit_rate":"%d"}]}`,
		seconds, codec, width, height, kbps*1000), 0644)
	at := it.now.Add(-time.Hour)
	if err := os.Chtimes(path, at, at); err != nil {
		it.Fatal(err)
	}
}

func TestImportKeepsTheBetterCopy(t *testing.T) {
	const mine = "Building a Garden Shed [ytvideo0001].webm"
	for name, tc := range map[string]struct {
		seconds, width, height, kbps int
		kept                         string // "mine", "ytdm", or "both"
	}{
		"higher resolution":          {600, 1920, 1080, 2000, "mine"},
		"higher bitrate":             {600, 1280, 720, 4000, "mine"},
		"lower resolution":           {600, 854, 480, 9000, "ytdm"},
		"the same":                   {600, 1280, 720, 2010, "ytdm"},
		"better, but another length": {900, 1920, 1080, 9000, "both"},
	} {
		t.Run(name, func(t *testing.T) {
			it := newImportTest(t)
			if err := it.api.storage.MarkVideoAsDownloaded("UCboth", "ytvideo0001", "Building a Garden Shed", importPublished); err != nil {
				t.Fatal(err)
			}
			it.addQuality(shedStem+".mp4", 600, 1280, 720, 2000, "h264")
			it.addQuality(mine, tc.seconds, tc.width, tc.height, tc.kbps, "h264")
			left := it.scan()
			switch tc.kept {
			case "mine":
				it.wantFiles(withExts(shedStem, ".webm", ".nfo", ".jpg", ".info.json", ".en.srt")...)
			case "ytdm":
				it.wantFiles(shedStem + ".mp4")
			case "both":
				it.wantFiles(shedStem+".mp4", mine)
			}
			if (len(left) == 1) != (tc.kept == "both") {
				t.Errorf("left = %+v", left)
			}
			if _, ok := it.downloaded()["ytvideo0001"]; !ok || len(it.downloaded()) != 1 {
				t.Errorf("downloaded = %+v", it.downloaded())
			}
		})
	}
}

func TestSettleDuplicatesKeepsPatreonsCopy(t *testing.T) {
	for name, tc := range map[string]struct {
		title string
		kept  string
	}{
		"the same video": {"Secret Workshop Tour Uncut", "patreon-1001"},
		"only similar":   {"Secret Workshop Visit Uncut", "both"},
	} {
		t.Run(name, func(t *testing.T) {
			it := newImportTest(t)
			for id, title := range map[string]string{"ytvideo0009": tc.title, "patreon-1001": "Secret Workshop Tour Uncut"} {
				if err := it.api.storage.MarkVideoAsDownloaded("UCboth", id, title, importPublished); err != nil {
					t.Fatal(err)
				}
			}
			it.addQuality("S2026E0504102030 A-ytvideo0009.mp4", 700, 1920, 1080, 4000, "h264")
			it.addQuality("S2026E0504102030 B-patreon-1001.mp4", 700, 1280, 720, 2000, "h264")
			if err := it.api.storage.FlagDuplicate("ytvideo0009", "patreon-1001"); err != nil {
				t.Fatal(err)
			}
			it.im.settleDuplicates()
			open, _ := it.api.storage.OpenDuplicates()
			if tc.kept == "both" {
				if len(it.files()) != 2 || len(open) != 1 {
					t.Errorf("files = %v, open = %+v", it.files(), open)
				}
				return
			}
			it.wantFiles("S2026E0504102030 B-patreon-1001.mp4")
			if _, ok := it.downloaded()[tc.kept]; !ok || len(it.downloaded()) != 1 || len(open) != 0 {
				t.Errorf("downloaded = %+v, open = %+v", it.downloaded(), open)
			}
		})
	}
}

func TestCompareQuality(t *testing.T) {
	hd := mediaQuality{1920, 1080, 30, 4e6, "h264"}
	for name, tc := range map[string]struct {
		other mediaQuality
		want  int
	}{
		"same":                            {hd, 0},
		"720p at a higher bitrate":        {mediaQuality{1280, 720, 30, 9e6, "h264"}, 1},
		"4K":                              {mediaQuality{3840, 2160, 30, 4e6, "h264"}, -1},
		"60 fps":                          {mediaQuality{1920, 1080, 60, 4e6, "h264"}, -1},
		"slightly cropped, same bitrate":  {mediaQuality{1920, 1072, 30, 4e6, "h264"}, 0},
		"AV1 at a somewhat lower bitrate": {mediaQuality{1920, 1080, 30, 3e6, "av1"}, -1},
		"bitrate unknown":                 {mediaQuality{1920, 1080, 30, 0, "h264"}, 0},
	} {
		if got := compareQuality(hd, tc.other); got != tc.want {
			t.Errorf("%s: %d, want %d", name, got, tc.want)
		}
	}
}

func TestAddingALinkRechecksUndecidedFiles(t *testing.T) {
	it := newImportTest(t)
	if err := it.api.storage.RemoveChannelLink("UCboth", sitePatreon); err != nil {
		t.Fatal(err)
	}
	it.addVideo("Secret Workshop Tour Uncut [1001].mp4", 700, "")
	it.addVideo("Birthday party.mp4", 50, "")
	if left := it.scan(); len(left) != 2 || len(it.downloaded()) != 0 {
		t.Fatalf("without the link: %+v", left)
	}
	if code, body := it.decide("Birthday party.mp4", "ignore", ""); code != http.StatusOK {
		t.Fatal(body)
	}

	it.write(filepath.Join(it.bin, "info-both"), `{"id":"77","title":"Both","channel_id":"77","extractor":"patreon:campaign","webpage_url":"https://www.patreon.com/both","entries":[]}`, 0644)
	rec := httptest.NewRecorder()
	it.api.handleChannelLinks(rec, httptest.NewRequest(http.MethodPost, "/api/channels/UCboth/links", strings.NewReader(`{"url":"https://www.patreon.com/both"}`)), "UCboth", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("adding the link: %d %s", rec.Code, rec.Body.String())
	}
	select {
	case <-importShared.wake:
	default:
		t.Error("the importer wasn't woken")
	}
	if left := it.scan(); len(left) != 1 || left[0].Status != "ignored" {
		t.Errorf("left = %+v", left)
	}
	if _, ok := it.downloaded()["patreon-1001"]; !ok {
		t.Errorf("downloaded = %+v", it.downloaded())
	}
}

// setUncensored makes the channel's Patreon post an uncensored copy of ytvideo0001.
func (it *importTest) setUncensored(downloadedID, title string) {
	it.Helper()
	it.write(filepath.Join(it.bin, "list-pt"), `{"id":"77","entries":[{"url":"https://www.patreon.com/both/posts/building-garden-1001"}]}`, 0644)
	it.write(filepath.Join(it.bin, "info-1001"), fmt.Sprintf(`{"id":"1001","title":"Building a Garden Shed (Uncensored)","timestamp":%d,"channel_id":"77","extractor_key":"Patreon","ext":"mp4","duration":600.5}`, importPublished.Unix()), 0644)
	if err := it.api.storage.MarkVideoAsDownloaded("UCboth", downloadedID, title, importPublished); err != nil {
		it.Fatal(err)
	}
}

// An uncensored file replaces YouTube's copy even at a lower quality.
func TestImportUncensoredFile(t *testing.T) {
	it := newImportTest(t)
	it.setUncensored("ytvideo0001", "Building a Garden Shed")
	it.addQuality(shedStem+".mp4", 600, 1920, 1080, 9000, "h264")
	it.addQuality("Building a Garden Shed UNCENSORED.mp4", 600, 1280, 720, 2000, "h264")
	if left := it.scan(); len(left) != 0 {
		t.Errorf("left = %+v", left)
	}
	it.im.settleDuplicates()
	if _, ok := it.downloaded()["patreon-1001"]; !ok || len(it.downloaded()) != 1 {
		t.Errorf("downloaded = %+v, files = %v", it.downloaded(), it.files())
	}
	for _, name := range it.files() {
		if strings.Contains(name, "ytvideo0001") {
			t.Errorf("YouTube's copy is still there: %s", name)
		}
	}
}

// A longer uncensored download replaces YouTube's copy.
func TestSettleDuplicatesWithALongerUncensoredCopy(t *testing.T) {
	it := newImportTest(t)
	it.setUncensored("ytvideo0001", "Building a Garden Shed")
	if err := it.api.storage.MarkVideoAsDownloaded("UCboth", "patreon-1001", "Building a Garden Shed (Uncensored)", importPublished); err != nil {
		t.Fatal(err)
	}
	if err := it.api.storage.FlagDuplicate("ytvideo0001", "patreon-1001"); err != nil {
		t.Fatal(err)
	}
	it.addQuality(shedStem+".mp4", 600, 1920, 1080, 4000, "h264")
	it.addQuality("S2026E0504102030 B-patreon-1001.mp4", 700, 1280, 720, 2000, "h264")
	it.im.settleDuplicates()
	it.wantFiles("S2026E0504102030 B-patreon-1001.mp4")
	if _, ok := it.downloaded()["patreon-1001"]; !ok || len(it.downloaded()) != 1 {
		t.Errorf("downloaded = %+v", it.downloaded())
	}
}

// Neither copy is deleted when a file names a video but only one of them is uncensored.
func TestImportAsksWhenOnlyOneCopyIsUncensored(t *testing.T) {
	for file, title := range map[string]string{
		"Building a Garden Shed (Uncensored) [ytvideo0001].mp4": "Building a Garden Shed",
		"Building a Garden Shed [ytvideo0001].mp4":              "Building a Garden Shed (Uncensored)",
	} {
		it := newImportTest(t)
		if err := it.api.storage.MarkVideoAsDownloaded("UCboth", "ytvideo0001", title, importPublished); err != nil {
			t.Fatal(err)
		}
		it.addQuality(shedStem+".mp4", 600, 1280, 720, 2000, "h264")
		it.addQuality(file, 600, 1920, 1080, 4000, "h264")
		if left := it.scan(); len(left) != 1 || left[0].DuplicateOf == nil {
			t.Errorf("%s: left = %+v", file, left)
		}
		it.wantFiles(shedStem+".mp4", file)
	}
}
