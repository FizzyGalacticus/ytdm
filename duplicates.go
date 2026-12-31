package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"ytdm/storage"
)

// Matching a channel's YouTube videos with its Patreon ones.
//
// A YouTube video embedded in a Patreon post has the same ID on both, which is exact.
// Separate uploads can only be compared by title, length, and date. Only a pair that agrees
// on all three is treated as one video automatically: the second copy isn't downloaded, or
// when both are on disk, the better one is kept (settleDuplicates). Anything less certain is
// downloaded and listed for the user to decide.

type duplicateVerdict int

const (
	notDuplicate duplicateVerdict = iota
	maybeDuplicate
	sameVideo
)

const (
	sameLengthSeconds    = 5 // re-encodes of one video differ by a second or two
	sameVideoMaxGap      = 30 * 24 * time.Hour
	maybeDuplicateMaxGap = 120 * 24 * time.Hour
	// maxDuplicateLookups bounds the yt-dlp calls made to learn missing lengths per video.
	maxDuplicateLookups = 3
)

// titleNoise are words that say how a copy was published rather than what it is.
var titleNoise = map[string]bool{
	"early": true, "access": true, "ad": true, "ads": true, "free": true, "adfree": true, "patreon": true,
	"patron": true, "patrons": true, "exclusive": true, "extended": true, "uncut": true, "uncensored": true,
	"full": true, "version": true, "video": true, "the": true, "a": true, "an": true, "of": true, "and": true,
	"to": true, "in": true, "on": true, "for": true, "with": true,
}

// titleNumbers spells out numbers, which tell the parts of a series apart.
var titleNumbers = map[string]string{
	"one": "1", "two": "2", "three": "3", "four": "4", "five": "5", "six": "6", "seven": "7", "eight": "8",
	"nine": "9", "ten": "10", "ii": "2", "iii": "3", "iv": "4", "vi": "6", "vii": "7", "viii": "8", "ix": "9",
}

type titleMatch struct {
	score        float64 // share of words in common, 0 to 1
	words        int     // words in the shorter title
	sameNumbers  bool
	otherNumbers bool // both have numbers, and they contradict each other
}

func titleWords(title string) (words, numbers map[string]bool) {
	words, numbers = map[string]bool{}, map[string]bool{}
	clean := strings.NewReplacer("'", "", "’", "").Replace(strings.ToLower(title))
	for _, w := range strings.FieldsFunc(clean, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if n, ok := titleNumbers[w]; ok {
			w = n
		}
		if strings.IndexFunc(w, unicode.IsDigit) >= 0 {
			if trimmed := strings.TrimLeft(w, "0"); trimmed != "" {
				w = trimmed
			}
			numbers[w] = true
		}
		if !titleNoise[w] {
			words[w] = true
		}
	}
	return words, numbers
}

func compareTitles(a, b string) titleMatch {
	wordsA, numbersA := titleWords(a)
	wordsB, numbersB := titleWords(b)
	shared := func(x, y map[string]bool) (n int) {
		for w := range x {
			if y[w] {
				n++
			}
		}
		return n
	}
	common := shared(numbersA, numbersB)
	m := titleMatch{
		words:        min(len(wordsA), len(wordsB)),
		sameNumbers:  common == len(numbersA) && common == len(numbersB),
		otherNumbers: common < len(numbersA) && common < len(numbersB),
	}
	if m.words > 0 {
		m.score = 2 * float64(shared(wordsA, wordsB)) / float64(len(wordsA)+len(wordsB))
	}
	return m
}

// worthComparing is the cheap first pass, before any missing lengths are looked up.
func worthComparing(m titleMatch, gap time.Duration) bool {
	return !m.otherNumbers && m.score >= 0.3 && gap <= maybeDuplicateMaxGap
}

// judgeDuplicate decides from the titles, the time between the publish dates, and the
// lengths in seconds (0 when unknown).
func judgeDuplicate(m titleMatch, gap time.Duration, lengthA, lengthB int) duplicateVerdict {
	if !worthComparing(m, gap) {
		return notDuplicate
	}
	lengthsKnown := lengthA > 0 && lengthB > 0
	longer, diff := max(lengthA, lengthB), max(lengthA, lengthB)-min(lengthA, lengthB)
	switch {
	case lengthsKnown && diff <= sameLengthSeconds && m.score == 1 && m.words >= 2 && m.sameNumbers && gap <= sameVideoMaxGap:
		return sameVideo
	case lengthsKnown && diff > max(10, longer/10):
		return notDuplicate // a different cut, such as an extended one; both are wanted
	case m.score >= 0.9, m.score >= 0.6 && gap <= 14*24*time.Hour:
		return maybeDuplicate
	case lengthsKnown && diff <= 2 && longer >= minAutoDownloadSeconds && gap <= 3*24*time.Hour:
		return maybeDuplicate // renamed, but otherwise too alike to be chance
	}
	return notDuplicate
}

func publishGap(a, b time.Time) time.Duration {
	if a.IsZero() || b.IsZero() {
		return maybeDuplicateMaxGap // unknown; never enough for an automatic match
	}
	return a.Sub(b).Abs()
}

// findDuplicate looks for a video among the channel's videos from other sources. lengthOf
// finds a length that isn't known yet.
func findDuplicate(video storage.ChannelVideo, others []storage.ChannelVideo, lengthOf func(storage.ChannelVideo) int) (storage.ChannelVideo, duplicateVerdict) {
	type candidate struct {
		storage.ChannelVideo
		match titleMatch
		gap   time.Duration
	}
	var candidates []candidate
	for _, other := range others {
		// Already matched with a video on this source, or from it.
		if other.OnSource(video.Source) {
			continue
		}
		match, gap := compareTitles(video.Title, other.Title), publishGap(video.PublishDate, other.PublishDate)
		if worthComparing(match, gap) {
			candidates = append(candidates, candidate{other, match, gap})
		}
	}
	slices.SortStableFunc(candidates, func(a, b candidate) int {
		if a.match.score != b.match.score {
			if a.match.score > b.match.score {
				return -1
			}
			return 1
		}
		return int((a.gap - b.gap) / time.Second)
	})
	if len(candidates) > maxDuplicateLookups {
		candidates = candidates[:maxDuplicateLookups]
	}

	var maybe storage.ChannelVideo
	verdict := notDuplicate
	for _, c := range candidates {
		if video.Duration == 0 {
			if video.Duration = lengthOf(video); video.Duration == 0 {
				video.Duration = -1 // looked up without success; don't repeat it
			}
		}
		if c.Duration == 0 {
			c.Duration = lengthOf(c.ChannelVideo)
		}
		switch judgeDuplicate(c.match, c.gap, video.Duration, c.Duration) {
		case sameVideo:
			return c.ChannelVideo, sameVideo
		case maybeDuplicate:
			if verdict == notDuplicate {
				maybe, verdict = c.ChannelVideo, maybeDuplicate
			}
		}
	}
	return maybe, verdict
}

// videoLength returns a video's length in seconds from its files or, failing that, its
// site, and stores it. It returns 0 when it can't be found out.
func (d *Downloader) videoLength(store *storage.Storage, channelName string, video storage.ChannelVideo) int {
	channelDir := filepath.Join(d.config.DownloadDir, sanitizeFilename(channelName))
	seconds := 0
	if video.Status == "downloaded" {
		if metadata, err := d.loadMetadataFromInfoJSON(channelDir, video.ID); err == nil {
			seconds = metadata.Duration
		}
		if seconds == 0 {
			seconds = probeDuration(findVideoFileForID(channelDir, video.ID))
		}
	}
	if seconds == 0 && storage.SourceForID(video.ID) == siteYouTube {
		if info, err := d.GetVideoInfo(storage.VideoURL(video.ID)); err == nil {
			seconds = info.Duration
		}
	}
	if err := store.SetVideoDuration(video.ID, seconds); err != nil {
		log.Printf("Failed to store the length of %s: %v", video.ID, err)
	}
	return seconds
}

// leftToOtherLink reports a video that another of the channel's links takes care of: it's
// also there, and that copy is the one to download. A link that's failing doesn't count, so
// the copy at hand can step in.
func leftToOtherLink(ch storage.Channel, videoID, primaryID string) bool {
	if videoID == primaryID {
		return false
	}
	link, ok := ch.Link(storage.SourceForID(primaryID))
	return ok && link.LastError == ""
}

// matchDuplicates compares newly found videos with the ones the channel has from its other
// sources. It returns the videos still to be downloaded, and the pairs to ask the user
// about once those are stored.
func matchDuplicates(ch storage.Channel, videos []VideoInfo, store *storage.Storage, downloader *Downloader) ([]VideoInfo, [][2]string) {
	existing, err := store.ChannelVideos(ch.ID)
	if err != nil {
		logScopef("channel", ch.ID, ch.Name, "Failed to load videos for duplicate matching: %v", err)
		return videos, nil
	}
	primaryOf := map[string]string{}
	for _, v := range existing {
		for _, id := range v.IDs {
			primaryOf[id] = v.ID
		}
	}

	var keep []VideoInfo
	var review [][2]string
	for _, video := range videos {
		if primary, known := primaryOf[video.ID]; known {
			if !leftToOtherLink(ch, video.ID, primary) {
				keep = append(keep, video)
			}
			continue
		}
		candidate := storage.ChannelVideo{
			ID: video.ID, IDs: []string{video.ID}, Title: video.Title, Source: storage.SourceForID(video.ID),
			Status: "pending", PublishDate: video.PublishTime, Duration: video.Duration,
		}
		other, verdict := findDuplicate(candidate, existing, func(v storage.ChannelVideo) int {
			return downloader.videoLength(store, ch.Name, v)
		})
		preferNew := ch.PreferPatreon && candidate.Source == sitePatreon
		switch {
		case verdict == notDuplicate:
			keep = append(keep, video)
		case verdict == maybeDuplicate, preferNew && other.Status == "downloaded":
			// With Patreon preferred, its copy is fetched even though YouTube's is there, but
			// replacing a file is the user's call.
			keep = append(keep, video)
			review = append(review, [2]string{video.ID, other.ID})
		default:
			if err := store.LinkVideo(ch.ID, other.ID, video.ID); err != nil {
				logScopef("channel", ch.ID, ch.Name, "Failed to link %s to %s: %v", video.ID, other.ID, err)
				keep = append(keep, video)
				continue
			}
			logScopef("channel", ch.ID, ch.Name, "%s (%s) on %s is the same video as %s on %s", video.ID, video.Title, siteLabel(candidate.Source), other.ID, siteLabel(other.Source))
			// It now has this source too, so it can't match another of its videos.
			for i := range existing {
				if existing[i].ID == other.ID {
					existing[i].IDs = append(existing[i].IDs, video.ID)
				}
			}
			if preferNew && other.Status == "pending" && !downloads.Has(other.ID) {
				if err := store.SetPrimarySource(video.ID); err != nil {
					logScopef("channel", ch.ID, ch.Name, "Failed to switch to the Patreon copy of %s: %v", video.ID, err)
				}
				keep = append(keep, video)
			}
		}
	}
	return keep, review
}

// dropDuplicate deletes one copy's files and makes both one video from then on.
func (d *Downloader) dropDuplicate(store *storage.Storage, keep, drop storage.ChannelVideo) error {
	if drop.Status == "downloaded" {
		if err := d.RemoveVideoResources(storage.Video{ID: drop.ID}); err != nil {
			return err
		}
	}
	return store.MergeVideos(keep.ID, drop.ID)
}

// handleDuplicates lists the pairs of videos that may be the same (GET), or takes the
// user's answer for one (POST): {"video_ids": [a, b], "keep": a} deletes b's files and
// treats both as one video from then on. Without "keep", both stay and the pair isn't
// raised again.
func (api *APIServer) handleDuplicates(w http.ResponseWriter, r *http.Request) {
	reviews, err := api.storage.OpenDuplicates()
	if err != nil {
		api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to load duplicates: %v", err))
		return
	}
	if r.Method == http.MethodGet {
		downloader := NewDownloader(api.config)
		for i := range reviews {
			for j := range reviews[i].Videos {
				if v := &reviews[i].Videos[j]; v.Status == "downloaded" {
					v.Quality = qualityText(findVideoFileForID(downloader.channelDir(reviews[i].ChannelName), v.ID))
				}
			}
		}
		api.sendSuccess(w, reviews)
		return
	}
	if r.Method != http.MethodPost {
		api.sendError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	var req struct {
		VideoIDs []string `json:"video_ids"`
		Keep     string   `json:"keep"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.VideoIDs) != 2 {
		api.sendError(w, http.StatusBadRequest, "video_ids must name the two videos")
		return
	}
	at := slices.IndexFunc(reviews, func(review storage.DuplicateReview) bool {
		a, b := review.Videos[0].ID, review.Videos[1].ID
		return (a == req.VideoIDs[0] && b == req.VideoIDs[1]) || (a == req.VideoIDs[1] && b == req.VideoIDs[0])
	})
	if at < 0 {
		api.sendError(w, http.StatusNotFound, "These videos aren't waiting for a decision")
		return
	}
	review := reviews[at]

	if req.Keep == "" {
		if err := api.storage.DismissDuplicate(req.VideoIDs[0], req.VideoIDs[1]); err != nil {
			api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to save: %v", err))
			return
		}
		logScopef("channel", review.ChannelID, review.ChannelName, "Keeping both %s and %s", req.VideoIDs[0], req.VideoIDs[1])
		api.sendSuccess(w, map[string]string{"message": "Both videos are kept"})
		return
	}

	keep, drop := review.Videos[0], review.Videos[1]
	if req.Keep == drop.ID {
		keep, drop = drop, keep
	}
	switch {
	case req.Keep != keep.ID:
		api.sendError(w, http.StatusBadRequest, "keep must be one of the two videos")
		return
	case downloads.Has(keep.ID) || downloads.Has(drop.ID):
		api.sendError(w, http.StatusConflict, "One of these videos is downloading. Try again when it's done")
		return
	case drop.Status == "downloaded" && keep.Status != "downloaded":
		api.sendError(w, http.StatusConflict, "The copy to keep isn't downloaded yet, so the other one can't be deleted")
		return
	}
	if err := NewDownloader(api.config).dropDuplicate(api.storage, keep, drop); err != nil {
		api.sendError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to remove %s: %v", drop.ID, err))
		return
	}
	logScopef("channel", review.ChannelID, review.ChannelName, "Kept %s and removed its duplicate %s", keep.ID, drop.ID)
	api.sendSuccess(w, map[string]string{"message": "Duplicate removed"})
}
