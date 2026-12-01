package storage

import (
	"path/filepath"
	"testing"
	"time"
)

func TestRecentDownloads(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		s, err := NewStorage(filepath.Join(t.TempDir(), "data.db"))
		if err != nil {
			t.Fatal(err)
		}
		testRecentDownloads(t, s)
	})
	t.Run("postgres", func(t *testing.T) {
		testRecentDownloads(t, newPostgresTestStorage(t))
	})
}

func testRecentDownloads(t *testing.T, s *Storage) {
	t.Helper()
	if err := s.AddChannel(Channel{ID: "UCchan", Name: "Some Channel", URL: "https://youtube.com/@some"}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddVideo(Video{ID: "solo1", URL: "https://www.youtube.com/watch?v=solo1"}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateVideoUploaderInfo("solo1", "Uploader", "UCuploader"); err != nil {
		t.Fatal(err)
	}

	published := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	// Downloaded in this order, so the list should come back reversed.
	for _, d := range []struct{ container, id, title string }{
		{"UCchan", "chanvid1", "First"},
		{"UCchan", "gone", "Pruned later"},
		{"solo1", "solo1", "Solo"},
		{"UCchan", "chanvid2", "Latest"},
	} {
		if err := s.MarkVideoAsDownloaded(d.container, d.id, d.title, published); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	if err := s.RemoveDownloadedVideo("UCchan", "gone"); err != nil {
		t.Fatal(err)
	}

	got, err := s.RecentDownloads(10)
	if err != nil {
		t.Fatalf("RecentDownloads() error = %v", err)
	}
	var ids []string
	for _, d := range got {
		ids = append(ids, d.ID)
	}
	want := []string{"chanvid2", "solo1", "chanvid1"}
	if len(ids) != len(want) || ids[0] != want[0] || ids[1] != want[1] || ids[2] != want[2] {
		t.Fatalf("RecentDownloads() IDs = %v, want %v", ids, want)
	}

	latest, solo := got[0], got[1]
	if latest.ChannelID != "UCchan" || latest.ChannelName != "Some Channel" || latest.Individual {
		t.Errorf("channel video = %+v", latest)
	}
	if latest.Title != "Latest" || !latest.PublishDate.Equal(published) || latest.DownloadDate.IsZero() {
		t.Errorf("channel video fields = %+v", latest)
	}
	if latest.URL != "https://www.youtube.com/watch?v=chanvid2" {
		t.Errorf("channel video URL = %q", latest.URL)
	}
	if solo.ChannelID != "UCuploader" || solo.ChannelName != "Uploader" || !solo.Individual {
		t.Errorf("individual video = %+v", solo)
	}

	if got, _ := s.RecentDownloads(1); len(got) != 1 || got[0].ID != "chanvid2" {
		t.Errorf("RecentDownloads(1) = %+v", got)
	}
}
