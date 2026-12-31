package storage

import (
	"reflect"
	"testing"
	"time"
)

func TestImportFiles(t *testing.T) {
	s := newTestStore(t)
	must(t, s.AddChannel(Channel{Name: "Both", Links: bothLinks()}))
	at := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	want := ImportFile{
		ChannelID: ytChannel, ChannelName: "Both", Name: "Clip 1.mp4", Size: 5_000_000_000, ModTime: at, Duration: 61,
		Status: "open", Reason: "why", CheckedAt: at,
		DuplicateOf: &ImportCandidate{ID: "patreon-5", Title: "T", PublishDate: at, Source: "patreon"},
		Candidates:  []ImportCandidate{{ID: "ytvideo0001", Title: "Y", Duration: 60}},
	}
	// Any of the channel's links finds it.
	saved := want
	saved.ChannelID = ptChannel
	must(t, s.SaveImportFile(saved))
	must(t, s.SaveImportFile(saved))
	got, err := s.ImportFiles()
	must(t, err)
	if len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Fatalf("files = %+v\nwant %+v", got, want)
	}

	ignored := want
	ignored.Name, ignored.Status = "Clip 2.mp4", "ignored"
	must(t, s.SaveImportFile(ignored))
	must(t, s.RetryImportFiles())
	if got, err = s.ImportFiles(); err != nil || len(got) != 1 || got[0].Name != "Clip 2.mp4" {
		t.Fatalf("after retry = %+v, %v", got, err)
	}
	must(t, s.DeleteImportFile(ytChannel, "Clip 2.mp4"))
	if got, err = s.ImportFiles(); err != nil || len(got) != 0 {
		t.Fatalf("after delete = %+v, %v", got, err)
	}
}
