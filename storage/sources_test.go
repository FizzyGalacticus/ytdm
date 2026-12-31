package storage

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newTestStore(t *testing.T) *Storage {
	t.Helper()
	s, err := NewStorage(filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

const (
	ytChannel = "UCboth"
	ptChannel = "patreon-14685527"
)

func bothLinks() []ChannelLink {
	return []ChannelLink{
		{ID: ytChannel, URL: "https://www.youtube.com/channel/UCboth"},
		{ID: ptChannel, URL: "https://www.patreon.com/both"},
	}
}

func TestFileNameHasVideoID(t *testing.T) {
	for _, tc := range []struct {
		name, id string
		want     bool
	}{
		{"S2026E1230123456 Title-dQw4w9WgXcQ.mp4", "dQw4w9WgXcQ", true},
		{"S2026E1230123456 Title-patreon-12301234.mp4", "patreon-12301234", true},
		{"Title-patreon-12301234.en.srt", "patreon-12301234", true},
		{"Title-patreon-123012345.mp4", "patreon-12301234", false},
		{"Title-patreon-12301234-2.mp4", "patreon-12301234", false},
		{"Title-patreon-12301234-2.mp4", "patreon-12301234-2", true},
		{"Title-patreon-12301234-21.mp4", "patreon-12301234-2", false},
		{"About patreon-1234 patreon-123.mp4", "patreon-123", true},
		// A bare Patreon number would match this date.
		{"S2026E1230123456 Title-dQw4w9WgXcQ.mp4", "patreon-30123456", false},
		{"anything.mp4", "", false},
	} {
		if got := FileNameHasVideoID(tc.name, tc.id); got != tc.want {
			t.Errorf("FileNameHasVideoID(%q, %q) = %v, want %v", tc.name, tc.id, got, tc.want)
		}
	}
}

func TestChannelWithTwoLinks(t *testing.T) {
	s := newTestStore(t)
	must(t, s.AddChannel(Channel{Name: "Both", Links: bothLinks()}))

	if n := len(s.GetChannels()); n != 1 {
		t.Fatalf("channels = %d, want 1", n)
	}
	for _, id := range []string{ytChannel, ptChannel} {
		ch := channelByID(t, s, id)
		if ch.ID != ytChannel || len(ch.Links) != 2 || ch.Links[1].Source != SourcePatreon {
			t.Fatalf("GetChannel(%s) = %+v", id, ch)
		}
	}

	// Each link keeps its own check state.
	now := time.Now().UTC().Truncate(time.Second)
	must(t, s.MarkChannelBacklogScanComplete(ytChannel))
	must(t, s.UpdateChannelLastChecked(ytChannel, now))
	must(t, s.SetChannelError(ptChannel, "signed out"))
	ch := channelByID(t, s, ytChannel)
	youtube, _ := ch.Link(SourceYouTube)
	patreon, _ := ch.Link(SourcePatreon)
	if !youtube.BacklogScanComplete || patreon.BacklogScanComplete || ch.BacklogScanComplete {
		t.Fatalf("backlog state = %+v", ch.Links)
	}
	if !ch.LastChecked.Equal(now) || !patreon.LastChecked.IsZero() {
		t.Fatalf("last checked = %v, %+v", ch.LastChecked, ch.Links)
	}
	if ch.LastError != "patreon: signed out" {
		t.Fatalf("LastError = %q", ch.LastError)
	}
	must(t, s.ClearChannelVideoError(ytChannel, "dQw4w9WgXcQ"))
	if channelByID(t, s, ytChannel).LastError == "" {
		t.Fatal("a YouTube success cleared the Patreon error")
	}
	must(t, s.ClearChannelVideoError(ytChannel, "patreon-1234"))
	if got := channelByID(t, s, ytChannel).LastError; got != "" {
		t.Fatalf("LastError = %q after clearing", got)
	}
}

func TestVideosFromBothSourcesShareAChannel(t *testing.T) {
	s := newTestStore(t)
	must(t, s.AddChannel(Channel{Name: "Both", Links: bothLinks()}))
	old := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	must(t, s.UpsertFeedVideo(ytChannel, FeedVideo{ID: "ytvideo0001", Title: "YT", PublishedAt: old}))
	must(t, s.UpsertFeedVideo(ptChannel, FeedVideo{ID: "patreon-555", Title: "PT", PublishedAt: old}))

	// One link's window must not drop what the other found.
	must(t, s.PruneFeedVideos(ytChannel, old.AddDate(0, 1, 0)))
	ch := channelByID(t, s, ytChannel)
	if len(ch.FeedVideos) != 1 || ch.FeedVideos[0].ID != "patreon-555" || ch.FeedVideos[0].URL != "https://www.patreon.com/posts/555" {
		t.Fatalf("feed = %+v", ch.FeedVideos)
	}

	must(t, s.MarkVideoAsDownloaded(ytChannel, "patreon-555", "PT", old))
	if !s.IsVideoDownloaded(ytChannel, "patreon-555") || !s.IsVideoDownloaded(ptChannel, "patreon-555") {
		t.Fatal("Patreon video should count as downloaded through either link")
	}
	recent, err := s.RecentDownloads(10)
	must(t, err)
	if len(recent) != 1 || recent[0].ChannelID != ytChannel || recent[0].URL != "https://www.patreon.com/posts/555" {
		t.Fatalf("recent = %+v", recent)
	}
}

func TestAddAndRemoveChannelLink(t *testing.T) {
	s := newTestStore(t)
	links := bothLinks()
	must(t, s.AddChannel(Channel{ID: ytChannel, URL: links[0].URL, Name: "Both"}))
	must(t, s.AddChannel(Channel{ID: "patreon-99", URL: "https://www.patreon.com/other", Name: "Other"}))
	must(t, s.AddChannelLink(ytChannel, links[1]))
	must(t, s.AddChannelLink(ytChannel, links[1])) // repeat is harmless

	if err := s.AddChannelLink(ytChannel, ChannelLink{ID: "patreon-77"}); err == nil || !strings.Contains(err.Error(), "already has a patreon link") {
		t.Fatalf("second Patreon link error = %v", err)
	}
	if err := s.AddChannelLink("patreon-99", links[0]); err == nil || !strings.Contains(err.Error(), "another channel") {
		t.Fatalf("taken link error = %v", err)
	}

	must(t, s.MarkVideoAsDownloaded(ytChannel, "patreon-1000", "Kept", time.Now()))
	must(t, s.UpsertFeedVideo(ytChannel, FeedVideo{ID: "patreon-1001", PublishedAt: time.Now()}))
	must(t, s.RemoveChannelLink(ytChannel, SourcePatreon))
	ch := channelByID(t, s, ytChannel)
	if len(ch.Links) != 1 || len(ch.DownloadedVideos) != 1 || len(ch.FeedVideos) != 0 {
		t.Fatalf("after removing Patreon: %+v", ch)
	}
	if s.HasChannel(ptChannel) {
		t.Fatal("removed link still resolves")
	}
	if err := s.RemoveChannelLink(ytChannel, SourceYouTube); err == nil {
		t.Fatal("the only link was removed")
	}
	if err := s.RemoveChannelLink(ytChannel, SourcePatreon); err == nil {
		t.Fatal("want an error for a link the channel doesn't have")
	}
}

func TestMergeKeepsLinkedChannelsTogether(t *testing.T) {
	src, dst := newTestStore(t), newTestStore(t)
	must(t, src.AddChannel(Channel{Name: "Both", Links: bothLinks()}))
	must(t, src.MarkVideoAsDownloaded(ytChannel, "patreon-1000", "PT", time.Now()))

	for i := 0; i < 2; i++ { // the second run must change nothing
		if _, err := MergeDatabase(src, dst); err != nil {
			t.Fatal(err)
		}
		channels := dst.GetChannels()
		if len(channels) != 1 || len(channels[0].Links) != 2 || len(channels[0].DownloadedVideos) != 1 {
			t.Fatalf("run %d: channels = %+v", i, channels)
		}
	}
}

func TestMergeJoinsChannelsTheSourceLinked(t *testing.T) {
	links := bothLinks()
	setup := func(t *testing.T) (src, dst *Storage) {
		src, dst = newTestStore(t), newTestStore(t)
		must(t, src.AddChannel(Channel{Name: "Both", Links: links}))
		must(t, dst.AddChannel(Channel{ID: links[0].ID, URL: links[0].URL, Name: "YT"}))
		must(t, dst.AddChannel(Channel{ID: links[1].ID, URL: links[1].URL, Name: "PT"}))
		must(t, dst.MarkVideoAsDownloaded(ytChannel, "ytvideo0001", "a", time.Now()))
		must(t, dst.MarkVideoAsDownloaded(ptChannel, "patreon-1000", "b", time.Now()))
		return src, dst
	}

	t.Run("merge", func(t *testing.T) {
		src, dst := setup(t)
		if _, err := MergeDatabase(src, dst); err != nil {
			t.Fatal(err)
		}
		channels := dst.GetChannels()
		if len(channels) != 1 || channels[0].Name != "Both" || len(channels[0].DownloadedVideos) != 2 {
			t.Fatalf("channels = %+v", channels)
		}
	})
	t.Run("reconcile leaves them alone", func(t *testing.T) {
		src, dst := setup(t)
		if _, err := ReconcileInto(src, dst); err != nil {
			t.Fatal(err)
		}
		if channels := dst.GetChannels(); len(channels) != 2 {
			t.Fatalf("channels = %+v", channels)
		}
	})
}

func TestReconcileAddsALinkMadeOnTheFallback(t *testing.T) {
	src, dst := newTestStore(t), newTestStore(t)
	links := bothLinks()
	must(t, src.AddChannel(Channel{Name: "Fallback name", Links: links}))
	must(t, dst.AddChannel(Channel{ID: links[0].ID, URL: links[0].URL, Name: "Main name"}))
	if _, err := ReconcileInto(src, dst); err != nil {
		t.Fatal(err)
	}
	channels := dst.GetChannels()
	if len(channels) != 1 || channels[0].Name != "Main name" || len(channels[0].Links) != 2 {
		t.Fatalf("channels = %+v", channels)
	}
}

// A database from before channels had several links keeps its check state.
func TestMultiSourceMigrationCarriesCheckState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.db")
	old, err := NewStorage(path)
	must(t, err)
	// Undo migration 3, leaving the schema as the version before it had it.
	for _, stmt := range []string{
		`ALTER TABLE channel_sources DROP COLUMN last_checked`,
		`ALTER TABLE channel_sources DROP COLUMN last_error`,
		`ALTER TABLE channel_sources DROP COLUMN last_error_time`,
		`ALTER TABLE channel_sources DROP COLUMN backlog_scan_complete`,
		`ALTER TABLE videos DROP COLUMN primary_source_id`,
		`DELETE FROM sources WHERE id = 2`,
		`DELETE FROM schema_migrations WHERE version = 3`,
		`INSERT INTO channels (id, name, last_checked, last_error, last_error_time, backlog_scan_complete) VALUES (7, 'Old', '2026-05-01T00:00:00Z', 'boom', '2026-05-01T00:00:00Z', 1)`,
		`INSERT INTO channel_sources (channel_id, source_id, source_channel_id, url) VALUES (7, 1, 'UCold', 'https://www.youtube.com/channel/UCold')`,
		`INSERT INTO videos (id, title, status, download_date) VALUES (9, 'V', 'downloaded', '2026-05-01T00:00:00Z')`,
		`INSERT INTO video_sources (video_id, source_id, source_video_id) VALUES (9, 1, 'oldvideo001')`,
		`INSERT INTO channel_videos (channel_id, video_id) VALUES (7, 9)`,
	} {
		_, err := old.db.Exec(stmt)
		must(t, err)
	}
	must(t, old.Close())

	s, err := NewStorage(path)
	must(t, err)
	defer s.Close()
	ch := channelByID(t, s, "UCold")
	if !ch.BacklogScanComplete || ch.LastError != "boom" || ch.LastChecked.IsZero() || len(ch.DownloadedVideos) != 1 {
		t.Fatalf("channel = %+v", ch)
	}
}

func TestLinkVideo(t *testing.T) {
	s := newTestStore(t)
	must(t, s.AddChannel(Channel{ID: "patreon-77", Name: "P", URL: "https://www.patreon.com/p"}))
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	must(t, s.UpsertFeedVideo("patreon-77", FeedVideo{ID: "ytvideo0001", PublishedAt: at}))
	must(t, s.LinkVideo("patreon-77", "ytvideo0001", "patreon-1"))
	must(t, s.LinkVideo("patreon-77", "ytvideo0001", "patreon-2")) // one ID per source; the first stays
	must(t, s.LinkVideo("patreon-77", "missing00001", "patreon-3"))

	ids, err := s.ChannelSourceVideos("patreon-77", SourcePatreon)
	must(t, err)
	if len(ids) != 1 || ids["patreon-1"] != "ytvideo0001" {
		t.Fatalf("ids = %v", ids)
	}

	// A failure of the embedded video shows on the only link the channel has.
	must(t, s.SetChannelVideoError("patreon-77", "ytvideo0001", "boom"))
	if got := channelByID(t, s, "patreon-77").LastError; got != "boom" {
		t.Fatalf("LastError = %q", got)
	}

	// Also seen on Patreon, so it survives losing the YouTube link.
	must(t, s.AddChannelLink("patreon-77", ChannelLink{ID: "UCx", URL: "https://www.youtube.com/channel/UCx"}))
	must(t, s.RemoveChannelLink("patreon-77", SourceYouTube))
	if n := len(channelByID(t, s, "patreon-77").FeedVideos); n != 1 {
		t.Fatalf("%d pending videos left, want 1", n)
	}
	must(t, s.PruneFeedVideos("patreon-77", at.AddDate(0, 0, 1)))
	if n := len(channelByID(t, s, "patreon-77").FeedVideos); n != 0 {
		t.Fatalf("%d pending videos left after pruning", n)
	}
}

func TestMergeChannelsMovesLinksAndVideos(t *testing.T) {
	s := newTestStore(t)
	links := bothLinks()
	must(t, s.AddChannel(Channel{ID: links[0].ID, URL: links[0].URL, Name: "YT"}))
	must(t, s.AddChannel(Channel{ID: links[1].ID, URL: links[1].URL, Name: "PT", DisablePruning: true}))
	must(t, s.MarkVideoAsDownloaded(ptChannel, "patreon-1", "b", time.Now()))
	must(t, s.SetChannelError(ptChannel, "boom"))
	must(t, s.MergeChannels(ytChannel, ptChannel))

	channels := s.GetChannels()
	if len(channels) != 1 || channels[0].Name != "YT" || len(channels[0].Links) != 2 || channels[0].LastError != "patreon: boom" {
		t.Fatalf("channels = %+v", channels)
	}
	if dv := channels[0].DownloadedVideos; len(dv) != 1 || !dv[0].DisablePruning {
		t.Fatalf("downloaded = %+v", dv)
	}

	must(t, s.AddChannel(Channel{ID: "patreon-9", URL: "https://www.patreon.com/x", Name: "X"}))
	if err := s.MergeChannels(ytChannel, "patreon-9"); err == nil {
		t.Fatal("merged two channels that both have a Patreon link")
	}
}
