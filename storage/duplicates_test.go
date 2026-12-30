package storage

import (
	"testing"
	"time"
)

func TestMergeVideosKeepsUnmovableIDsHandled(t *testing.T) {
	s := newTestStore(t)
	must(t, s.AddChannel(Channel{Name: "Both", Links: bothLinks()}))
	must(t, s.MarkVideoAsDownloaded(ytChannel, "ytvideo0001", "a", time.Now()))
	must(t, s.LinkVideo(ytChannel, "ytvideo0001", "patreon-1"))
	must(t, s.MarkVideoAsDownloaded(ytChannel, "patreon-2", "a", time.Now()))
	must(t, s.UpdateChannelDownloadedVideoPruning(ytChannel, "patreon-2", true))
	must(t, s.MergeVideos("ytvideo0001", "patreon-2"))

	ch := channelByID(t, s, ytChannel)
	if len(ch.DownloadedVideos) != 1 || ch.DownloadedVideos[0].ID != "ytvideo0001" || !ch.DownloadedVideos[0].DisablePruning {
		t.Fatalf("downloaded = %+v", ch.DownloadedVideos)
	}
	if !s.IsVideoDownloaded(ytChannel, "patreon-2") {
		t.Fatal("the dropped copy would be downloaded again")
	}
}

func TestMergeDatabaseCarriesDuplicateReviews(t *testing.T) {
	src, dst := newTestStore(t), newTestStore(t)
	for i, s := range []*Storage{dst, src} {
		if i == 0 { // shift dst's primary keys
			must(t, s.AddChannel(Channel{ID: "UCother", Name: "Other", URL: "https://www.youtube.com/channel/UCother"}))
			must(t, s.MarkVideoAsDownloaded("UCother", "ytvideo0009", "x", time.Now()))
		}
		must(t, s.AddChannel(Channel{Name: "Both", PreferPatreon: true, Links: bothLinks()}))
		must(t, s.MarkVideoAsDownloaded(ytChannel, "ytvideo0001", "a", time.Now()))
		must(t, s.MarkVideoAsDownloaded(ytChannel, "patreon-2", "a", time.Now()))
	}
	must(t, src.FlagDuplicate("ytvideo0001", "patreon-2"))
	_, err := MergeDatabase(src, dst)
	must(t, err)
	open, err := dst.OpenDuplicates()
	must(t, err)
	if len(open) != 1 || open[0].ChannelID != ytChannel || open[0].Videos[0].ID != "ytvideo0001" || open[0].Videos[1].ID != "patreon-2" {
		t.Fatalf("open = %+v", open)
	}
	if !channelByID(t, dst, ytChannel).PreferPatreon {
		t.Fatal("prefer_patreon was lost")
	}

	// An answer on one side isn't reopened by the other.
	must(t, dst.DismissDuplicate("ytvideo0001", "patreon-2"))
	_, err = MergeDatabase(src, dst)
	must(t, err)
	if open, _ := dst.OpenDuplicates(); len(open) != 0 {
		t.Fatalf("open = %+v", open)
	}
}
