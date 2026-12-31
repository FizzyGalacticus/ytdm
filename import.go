package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"ytdm/storage"
)

// Importing video files ytdm didn't create.
//
// A file in a channel's folder that no downloaded video accounts for is matched with one of
// the channel's videos: exactly, when the file, its tags, or its .info.json name the video,
// or else by title and length against everything the channel has published. A match is
// renamed like a download, gets the companion files it lacks, and is tracked from then on.
// Anything uncertain waits for the user. Of two copies of one video one is kept
// (the better, or Patreon's over YouTube's), and the other is deleted; that's the only thing deleted without asking.

const (
	importScanInterval = time.Minute
	// importSettleTime keeps files that are still being copied from being picked up.
	importSettleTime = 2 * time.Minute
	// importRetryAfter is when an undecided file is looked at again.
	importRetryAfter = 6 * time.Hour
	// importListingAge is how long a channel's full video list is reused.
	importListingAge     = time.Hour
	importMaxCandidates  = 5
	importMaxPostLookups = 4 // per file
	importTempPrefix     = ".ytdm-import-"
)

var (
	videoExtensions = map[string]bool{
		".mp4": true, ".mkv": true, ".webm": true, ".mov": true, ".m4v": true, ".avi": true, ".flv": true,
		".ts": true, ".m2ts": true, ".wmv": true, ".mpg": true, ".mpeg": true, ".3gp": true,
	}
	// partialDownloadRe matches yt-dlp's intermediate files.
	partialDownloadRe  = regexp.MustCompile(`\.(?:temp|f\d+(?:-\w+)?)\.\w+$`)
	bracketedIDRe      = regexp.MustCompile(`\[([\w-]{11})\]`)
	trailingIDRe       = regexp.MustCompile(`[-_ ]([\w-]{11})$`)
	patreonNumberRe    = regexp.MustCompile(`(?:\[|patreon-)(\d{4,})(?:-(\d+))?`)
	youTubeIDRe        = regexp.MustCompile(`^[\w-]{11}$`)
	patreonSlugRe      = regexp.MustCompile(`posts/(?:([\w-]+)-)?\d+`)
	fileDateRe         = regexp.MustCompile(`(?:^|[^\d])(?:19|20)\d{2}[-_. ]?[01]\d[-_. ]?[0-3]\d(?:$|[^\d])`)
	fileQualityRe      = regexp.MustCompile(`(?i)\b(?:\d{3,4}p(?:\d\d)?|[48]k|f?hd|uhd|[xh]\.?26[45]|hevc|web-?(?:dl|rip))\b`)
	urlInTextRe        = regexp.MustCompile(`https?://\S+`)
	companionStemParts = []string{"", ".info", "-thumb", "-poster", "-fanart", "-landscape"}
)

// importShared is what scans and API calls have in common.
var importShared = struct {
	// files is held while a file is examined or changed.
	files    sync.Mutex
	wake     chan struct{}
	mu       sync.Mutex
	listings map[string]*importListing // by channelWorkerKey
	linked   map[string]time.Time      // when a link was added to a channel, by link ID
}{wake: make(chan struct{}, 1), listings: map[string]*importListing{}, linked: map[string]time.Time{}}

// recheckImports has a channel's undecided files looked at again now that a new link gives
// them more videos to match.
func recheckImports(linkID string) {
	importShared.mu.Lock()
	importShared.linked[linkID] = time.Now()
	importShared.mu.Unlock()
	wakeImporter()
}

func wakeImporter() {
	select {
	case importShared.wake <- struct{}{}:
	default:
	}
}

// linkedSince reports whether the channel got a link after a file was checked. The check's
// time is when its scan began, so this also covers a scan that was running at the time.
func linkedSince(ch storage.Channel, checked time.Time) bool {
	importShared.mu.Lock()
	defer importShared.mu.Unlock()
	return slices.ContainsFunc(ch.Links, func(link storage.ChannelLink) bool { return importShared.linked[link.ID].After(checked) })
}

type importer struct {
	store      *storage.Storage
	downloader *Downloader
}

// RunImporter scans the channel folders for files to import until ctx is done.
func RunImporter(ctx context.Context, config *Config, store *storage.Storage) {
	im := importer{store: store, downloader: NewDownloader(config)}
	ticker := time.NewTicker(importScanInterval)
	defer ticker.Stop()
	for {
		config.RLock()
		enabled := config.ImportFiles
		config.RUnlock()
		if enabled {
			im.scan(ctx, time.Now())
		}
		im.settleDuplicates()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-importShared.wake:
		}
	}
}

func (im importer) scan(ctx context.Context, now time.Time) {
	saved, err := im.store.ImportFiles()
	if err != nil {
		log.Printf("Failed to load the files waiting for import: %v", err)
		return
	}
	for _, ch := range im.store.GetChannels() {
		if ctx.Err() != nil {
			return
		}
		if err := im.scanChannel(ctx, ch, saved, now); err != nil {
			logScopef("channel", ch.ID, ch.Name, "Failed to look for files to import: %v", err)
		}
	}
}

// localFile is a video file to import, with what it says about itself.
type localFile struct {
	name     string
	size     int64
	modTime  time.Time
	duration int
	quality  mediaQuality
	titles   []string
	ids      []string // videos named by its tags or .info.json
	group    []string // the file and its companions
	infoJSON string   // its own .info.json, when usable
	problem  string   // why it can't be imported automatically
}

func (im importer) scanChannel(ctx context.Context, ch storage.Channel, saved []storage.ImportFile, now time.Time) error {
	// A finished download is complete on disk a moment before it's recorded.
	for _, d := range downloads.Snapshot() {
		if d.ScopeID == ch.ID && d.Phase != DownloadPhaseQueued {
			return nil
		}
	}

	dir := im.downloader.channelDir(ch.Name)
	names := listFileNames(dir)
	previous := map[string]storage.ImportFile{}
	for _, f := range saved {
		if f.ChannelID != ch.ID {
			continue
		}
		if !names[f.Name] {
			if err := im.store.DeleteImportFile(ch.ID, f.Name); err != nil {
				return err
			}
			continue
		}
		previous[f.Name] = f
	}

	untracked, err := im.untrackedFiles(ch, names)
	if err != nil {
		return err
	}
	imported := 0
	for _, name := range untracked {
		if ctx.Err() != nil {
			return nil
		}
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil || now.Sub(info.ModTime()) < importSettleTime {
			continue
		}
		if f, ok := previous[name]; ok && f.Size == info.Size() && f.ModTime.Equal(info.ModTime().UTC().Truncate(time.Second)) &&
			(f.Status == "ignored" || (now.Sub(f.CheckedAt) < importRetryAfter && !linkedSince(ch, f.CheckedAt))) {
			continue
		}
		done, err := im.importAutomatically(ch, name, now)
		if err != nil {
			return err
		}
		if done {
			imported++
		}
	}
	if imported > 0 {
		logScopef("channel", ch.ID, ch.Name, "Imported %d existing file(s)", imported)
		if fresh, ok := im.store.GetChannel(ch.ID); ok {
			matchExistingDuplicates(fresh, im.store, im.downloader)
		}
	}
	return nil
}

// untrackedFiles returns the video files in a channel's folder that aren't the file of a
// downloaded video, including extra copies of one.
func (im importer) untrackedFiles(ch storage.Channel, names map[string]bool) ([]string, error) {
	media := importableNames(names)
	if len(media) == 0 {
		return nil, nil
	}
	var ids []string
	// Channels can share a folder, and so can individually tracked videos.
	for _, other := range im.store.GetChannels() {
		if sanitizeFilename(other.Name) == sanitizeFilename(ch.Name) {
			for _, v := range other.DownloadedVideos {
				ids = append(ids, v.ID)
			}
		}
	}
	for _, v := range im.store.GetVideos() {
		ids = append(ids, v.ID)
		for _, dv := range v.DownloadedVideos {
			ids = append(ids, dv.ID)
		}
	}
	for _, d := range downloads.Snapshot() {
		if d.Phase != DownloadPhaseQueued {
			ids = append(ids, d.VideoID)
		}
	}
	managed := map[string]bool{}
	for _, id := range ids {
		managed[mainVideoFile(media, id)] = true
	}
	return slices.DeleteFunc(media, func(name string) bool { return managed[name] }), nil
}

// importableNames returns the finished video files among names, sorted.
func importableNames(names map[string]bool) []string {
	var media []string
	for name := range names {
		if videoExtensions[strings.ToLower(filepath.Ext(name))] && !strings.HasPrefix(name, ".") && !partialDownloadRe.MatchString(name) {
			media = append(media, name)
		}
	}
	sort.Strings(media)
	return media
}

// companionGroup returns a video file and the files that belong to it by name. When another
// video shares the name, the others can't be told apart and stay out of it.
func companionGroup(names map[string]bool, name string) []string {
	group := []string{name}
	stem := strings.TrimSuffix(name, filepath.Ext(name))
	for _, other := range importableNames(names) {
		if other != name && strings.TrimSuffix(other, filepath.Ext(other)) == stem {
			return group
		}
	}
	for other := range names {
		otherStem, _ := splitPortableFilename(other)
		if other != name && isSidecarFile(other) && strings.HasPrefix(otherStem, stem) && slices.Contains(companionStemParts, otherStem[len(stem):]) {
			group = append(group, other)
		}
	}
	sort.Strings(group[1:])
	return group
}

// inspect reads what's known about a file from its name, its tags, and its .info.json.
func (im importer) inspect(ch storage.Channel, name string) (localFile, error) {
	dir := im.downloader.channelDir(ch.Name)
	info, err := os.Stat(filepath.Join(dir, name))
	if err != nil {
		return localFile{}, err
	}
	f := localFile{name: name, size: info.Size(), modTime: info.ModTime(), group: companionGroup(listFileNames(dir), name)}

	if _, err := exec.LookPath(ffprobePath); err != nil {
		f.problem = "ffprobe (part of ffmpeg) isn't installed, so the video's length is unknown"
	} else {
		media := probeMedia(filepath.Join(dir, name))
		tags := media.tags
		f.duration, f.quality = media.seconds, media.quality
		if f.duration == 0 {
			f.problem = "This file can't be read as a video. It may be damaged or incomplete"
		}
		for _, key := range []string{"purl", "comment"} {
			for _, link := range urlInTextRe.FindAllString(tags[key], -1) {
				if id := videoIDFromURL(link); id != "" && !slices.Contains(f.ids, id) {
					f.ids = append(f.ids, id)
				}
			}
		}
		if title := strings.TrimSpace(tags["title"]); title != "" {
			f.titles = append(f.titles, title)
		}
	}

	for _, companion := range f.group {
		if !strings.HasSuffix(strings.ToLower(companion), ".info.json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, companion))
		if err != nil {
			continue
		}
		var raw struct {
			Title      string  `json:"title"`
			WebpageURL string  `json:"webpage_url"`
			Timestamp  float64 `json:"timestamp"`
			UploadDate string  `json:"upload_date"`
		}
		if json.Unmarshal(data, &raw) != nil {
			continue
		}
		if id := videoIDFromURL(raw.WebpageURL); id != "" {
			f.ids = append([]string{id}, f.ids...)
		}
		if raw.Title != "" {
			f.titles = append(f.titles, raw.Title)
			if raw.Timestamp > 0 || raw.UploadDate != "" {
				f.infoJSON = companion
			}
		}
	}
	f.titles = append(f.titles, titleFromFilename(name, ch.Name))
	return f, nil
}

// videoIDFromURL returns the ID of the YouTube video or Patreon post a URL points at.
func videoIDFromURL(link string) string {
	if id := patreonPostID(link); id != "" {
		return id
	}
	if !strings.HasPrefix(link, "http") {
		return ""
	}
	if id := extractYouTubeVideoID(link); youTubeIDRe.MatchString(id) {
		return id
	}
	return ""
}

// titleFromFilename drops what file names add to a title: IDs, dates, the picture quality,
// and the channel's name in front.
func titleFromFilename(name, channelName string) string {
	title := strings.TrimSuffix(name, filepath.Ext(name))
	title = episodeNamePrefixRe.ReplaceAllString(title, "")
	title = bracketedIDRe.ReplaceAllString(title, " ")
	title = patreonNumberRe.ReplaceAllString(title, " ")
	title = fileDateRe.ReplaceAllString(title, " ")
	title = fileQualityRe.ReplaceAllString(title, " ")
	title = strings.Trim(strings.ReplaceAll(title, "_", " "), " -.[]()")
	if rest, ok := strings.CutPrefix(strings.ToLower(title), strings.ToLower(channelName)); ok && strings.HasPrefix(strings.TrimSpace(rest), "-") {
		title = strings.Trim(title[len(title)-len(rest):], " -")
	}
	return title
}

// importListing is everything a channel has published, as far as a listing tells.
type importListing struct {
	loaded  time.Time
	youTube []storage.ImportCandidate
	posts   map[string]string      // Patreon post ID to the title in its URL, often cut short
	details map[string]patreonPost // posts looked up so far
	problem string
}

func (im importer) listing(ch storage.Channel) *importListing {
	key := channelWorkerKey(ch)
	importShared.mu.Lock()
	l := importShared.listings[key]
	importShared.mu.Unlock()
	if l != nil && time.Since(l.loaded) < importListingAge {
		return l
	}
	l = &importListing{loaded: time.Now(), posts: map[string]string{}, details: map[string]patreonPost{}}
	for _, link := range ch.Links {
		args := []string{"--flat-playlist", "--dump-single-json"}
		if link.Source == sitePatreon {
			args = append(args, "--playlist-end", strconv.Itoa(patreonBacklogLimit), "https://www.patreon.com/m/"+storage.PatreonNumber(link.ID))
		} else {
			args = append(args, channelListingURL(link))
		}
		stdout, stderr, err := im.downloader.runYtDlpWithCookieRetry(args)
		var root flatListingEntry
		if jsonErr := json.Unmarshal(stdout.Bytes(), &root); jsonErr != nil {
			if err == nil {
				err = jsonErr
			}
			logScopef("channel", ch.ID, ch.Name, "Failed to list %s videos for importing files: %v, stderr: %s", siteLabel(link.Source), err, firstLines(stderr.String(), 2, 300))
			l.problem = fmt.Sprintf("The channel's %s videos couldn't be listed, so not all were compared", siteLabel(link.Source))
			continue
		}
		for _, tab := range listingTabs(root) {
			for _, entry := range tab {
				if link.Source == siteYouTube && entry.ID != "" {
					l.youTube = append(l.youTube, storage.ImportCandidate{
						ID: entry.ID, Title: entry.Title, URL: storage.VideoURL(entry.ID), Source: siteYouTube, Duration: int(entry.Duration),
					})
				} else if postID := patreonPostID(entry.URL); postID != "" {
					if m := patreonSlugRe.FindStringSubmatch(entry.URL); m != nil {
						l.posts[postID] = strings.ReplaceAll(m[1], "-", " ")
					}
				}
			}
		}
	}
	importShared.mu.Lock()
	importShared.listings[key] = l
	importShared.mu.Unlock()
	return l
}

// post looks up a Patreon post once per listing.
func (im importer) post(l *importListing, postID string) (patreonPost, error) {
	if l != nil {
		if post, ok := l.details[postID]; ok {
			return post, nil
		}
	}
	post, err := im.downloader.GetPatreonPost(postID)
	if err == nil && l != nil {
		l.details[postID] = post
	}
	return post, err
}

// postCandidates returns the videos of a post. A post the account can't view still counts,
// since its video may have been saved while it could.
func postCandidates(postID string, post patreonPost) []storage.ImportCandidate {
	if len(post.Videos) == 0 && post.Locked {
		return []storage.ImportCandidate{{ID: postID, Title: post.Title, URL: storage.VideoURL(postID), Source: sitePatreon, PublishDate: post.Published}}
	}
	var candidates []storage.ImportCandidate
	for _, v := range post.Videos {
		candidates = append(candidates, storage.ImportCandidate{
			ID: v.ID, PostID: v.PostID, Title: v.Title, URL: storage.VideoURL(v.ID), Source: storage.SourceForID(v.ID),
			PublishDate: v.PublishTime, Duration: v.Duration,
		})
	}
	return candidates
}

// lookUp finds the video an ID stands for. For a post with several videos and no number in
// the ID, that's the one closest in length.
func (im importer) lookUp(l *importListing, id string, seconds int) (c storage.ImportCandidate, channelID string, err error) {
	if storage.SourceForID(id) == siteYouTube {
		info, err := im.downloader.GetVideoInfo(storage.VideoURL(id))
		if err != nil {
			return c, "", err
		}
		return storage.ImportCandidate{
			ID: id, Title: info.Title, URL: storage.VideoURL(id), Source: siteYouTube, PublishDate: info.PublishTime, Duration: info.Duration,
		}, info.ChannelID, nil
	}
	postID := storage.PatreonIDPrefix + storage.PatreonNumber(id)
	post, err := im.post(l, postID)
	if err != nil {
		return c, "", err
	}
	candidates := postCandidates(postID, post)
	if len(candidates) == 0 {
		return c, "", fmt.Errorf("this Patreon post has no video")
	}
	best := candidates[0]
	for _, candidate := range candidates[1:] {
		if absInt(candidate.Duration-seconds) < absInt(best.Duration-seconds) {
			best = candidate
		}
	}
	for _, candidate := range candidates {
		if candidate.ID == id || candidate.PostID == id {
			best = candidate
		}
	}
	return best, post.ChannelID, nil
}

func absInt(n int) int { return max(n, -n) }

// matchFileTitle compares titles like compareTitles, but also recognizes a title written
// without any spaces or punctuation, as in ytdm's own file names.
func matchFileTitle(titles []string, title string) titleMatch {
	var best titleMatch
	for _, t := range titles {
		m := compareTitles(t, title)
		if a, b := squashTitle(t), squashTitle(title); a == b && len(a) >= 8 {
			m.score, m.sameNumbers, m.otherNumbers, m.words = 1, true, false, max(m.words, 3)
		}
		if m.score > best.score {
			best = m
		}
	}
	return best
}

func squashTitle(title string) string {
	return strings.ToLower(nonAlphanumericRe.ReplaceAllString(title, ""))
}

// slugFits reports whether a post's URL title could be the start of one of the titles.
func slugFits(slug string, titles []string) bool {
	squashed := squashTitle(slug)
	if squashed == "" {
		return true // nothing to rule it out by
	}
	words := strings.Fields(slug)
	if len(words) > 1 {
		words = words[:len(words)-1] // may be cut off
	}
	for _, title := range titles {
		if strings.HasPrefix(squashTitle(title), squashed) {
			return true
		}
		have, _ := titleWords(title)
		want, _ := titleWords(strings.Join(words, " "))
		shared := 0
		for w := range want {
			if have[w] {
				shared++
			}
		}
		if len(want) > 0 && float64(shared) >= 0.75*float64(len(want)) {
			return true
		}
	}
	return false
}

// identify finds the video a file is. Without a certain answer it returns the likely ones.
func (im importer) identify(ch storage.Channel, f localFile, l *importListing) (match *storage.ImportCandidate, likely []storage.ImportCandidate, err error) {
	known, err := im.store.ChannelVideos(ch.ID)
	if err != nil {
		return nil, nil, err
	}
	byID := map[string]storage.ImportCandidate{}
	downloaded := map[string]bool{}
	var all []storage.ImportCandidate
	for _, v := range known {
		c := storage.ImportCandidate{ID: v.ID, Title: v.Title, URL: v.URL, Source: v.Source, PublishDate: v.PublishDate, Duration: v.Duration}
		for _, id := range v.IDs {
			byID[id] = c
		}
		downloaded[v.ID] = v.Status == "downloaded"
		all = append(all, c)
	}
	for _, c := range l.youTube {
		if k, ok := byID[c.ID]; !ok {
			byID[c.ID] = c
			all = append(all, c)
		} else if k.ID == c.ID && k.Duration == 0 {
			k.Duration = c.Duration
			byID[c.ID] = k
			for i := range all {
				if all[i].ID == c.ID {
					all[i].Duration = c.Duration
				}
			}
		}
	}

	// Exact: something names the video.
	stem := strings.TrimSuffix(f.name, filepath.Ext(f.name))
	named := slices.Clone(f.ids)
	for id := range byID {
		if storage.FileNameHasVideoID(f.name, id) {
			named = append(named, id)
		}
	}
	for _, m := range patreonNumberRe.FindAllStringSubmatch(stem, -1) {
		if id := storage.PatreonIDPrefix + m[1]; l.posts[id] != "" || strings.Contains(stem, storage.PatreonIDPrefix) {
			if m[2] != "" {
				id += "-" + m[2]
			}
			named = append(named, id)
		}
	}
	for _, m := range bracketedIDRe.FindAllStringSubmatch(stem, -1) {
		named = append(named, m[1])
	}
	if m := trailingIDRe.FindStringSubmatch(stem); m != nil && strings.ContainsAny(m[1], "0123456789_-") {
		named = append(named, m[1])
	}
	seen := map[string]bool{}
	for _, id := range named {
		if seen[id] {
			continue
		}
		seen[id] = true
		if c, ok := byID[id]; ok {
			return &c, nil, nil
		}
		c, channelID, err := im.lookUp(l, id, f.duration)
		if err != nil {
			continue
		}
		if k, ok := byID[c.ID]; ok {
			c.ID, c.PostID = k.ID, ""
			return &c, nil, nil
		}
		if _, listed := l.posts[storage.PatreonIDPrefix+storage.PatreonNumber(id)]; listed || (channelID != "" && slices.ContainsFunc(ch.Links, func(link storage.ChannelLink) bool { return link.ID == channelID })) {
			return &c, nil, nil
		}
		likely = append(likely, c) // a real video, but not one of this channel's
	}

	// By title and length. A Patreon listing only has the start of each title, so the posts
	// it could be are looked up.
	lookups := 0
	postIDs := make([]string, 0, len(l.posts))
	for id := range l.posts {
		postIDs = append(postIDs, id)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(postIDs)))
	for _, id := range postIDs {
		if _, ok := byID[id]; ok || !slugFits(l.posts[id], f.titles) {
			continue
		}
		if _, cached := l.details[id]; !cached {
			if lookups >= importMaxPostLookups {
				continue
			}
			lookups++
		}
		post, err := im.post(l, id)
		if err != nil {
			continue
		}
		for _, c := range postCandidates(id, post) {
			if _, ok := byID[c.ID]; !ok {
				byID[c.ID] = c
				all = append(all, c)
			}
		}
	}

	type scored struct {
		storage.ImportCandidate
		score float64
	}
	var certain, possible []scored
	for _, c := range all {
		m := matchFileTitle(f.titles, c.Title)
		lengthsKnown, diff := f.duration > 0 && c.Duration > 0, absInt(f.duration-c.Duration)
		sameTitle := m.score == 1 && m.sameNumbers
		switch {
		case sameTitle && lengthsKnown && diff <= sameLengthSeconds && m.words >= 2,
			sameTitle && c.Duration == 0 && m.words >= 3:
			certain = append(certain, scored{c, m.score})
		case !m.otherNumbers && m.score >= 0.4, lengthsKnown && diff <= 2 && f.duration >= minAutoDownloadSeconds:
			score := m.score
			if lengthsKnown && diff <= sameLengthSeconds {
				score++
			}
			possible = append(possible, scored{c, score})
		}
	}
	if len(certain) > 0 && f.duration > 0 {
		perSource := map[string]int{}
		for _, c := range certain {
			perSource[c.Source]++
		}
		if perSource[siteYouTube] <= 1 && perSource[sitePatreon] <= 1 {
			// On both sites it's the same video: use the one that's uncensored if the file is,
			// then the copy ytdm has, or Patreon's.
			uncensored := slices.ContainsFunc(f.titles, isUncensored)
			slices.SortStableFunc(certain, func(a, b scored) int {
				rank := func(c scored) int {
					r := 2
					switch {
					case downloaded[c.ID]:
						r = 0
					case c.Source == sitePatreon:
						r = 1
					}
					if isUncensored(c.Title) != uncensored {
						r += 3
					}
					return r
				}
				return rank(a) - rank(b)
			})
			return &certain[0].ImportCandidate, nil, nil
		}
	}
	slices.SortStableFunc(possible, func(a, b scored) int {
		switch {
		case a.score > b.score:
			return -1
		case a.score < b.score:
			return 1
		}
		return 0
	})
	for _, c := range append(certain, possible...) {
		if len(likely) < importMaxCandidates {
			likely = append(likely, c.ImportCandidate)
		}
	}
	return nil, likely, nil
}

// importAutomatically imports a file if it's certain which video it is, and otherwise
// leaves it to the user. It reports whether the file was imported.
func (im importer) importAutomatically(ch storage.Channel, name string, now time.Time) (bool, error) {
	l := im.listing(ch) // can take a while, so not under the lock
	importShared.files.Lock()
	defer importShared.files.Unlock()
	f, err := im.inspect(ch, name)
	if err != nil {
		return false, nil // gone since it was listed
	}
	match, likely, err := im.identify(ch, f, l)
	if err != nil {
		return false, err
	}
	switch {
	case f.problem != "" && match != nil:
		likely = append([]storage.ImportCandidate{*match}, likely...)
		fallthrough
	case f.problem != "":
		return false, im.askUser(ch, f, now, f.problem, nil, likely)
	case match == nil:
		reason := "No video of this channel clearly matches"
		if len(likely) > 0 {
			reason = "It isn't certain which video this is"
		}
		if l.problem != "" {
			reason += ". " + l.problem
		}
		return false, im.askUser(ch, f, now, reason, nil, likely)
	}
	return im.importOrAsk(ch, f, *match, now)
}

func (im importer) askUser(ch storage.Channel, f localFile, now time.Time, reason string, duplicateOf *storage.ImportCandidate, likely []storage.ImportCandidate) error {
	return im.store.SaveImportFile(storage.ImportFile{
		ChannelID: ch.ID, Name: f.name, Size: f.size, ModTime: f.modTime.UTC().Truncate(time.Second), Duration: f.duration,
		Status: "open", Reason: reason, CheckedAt: now.UTC(), DuplicateOf: duplicateOf, Candidates: likely,
	})
}

// importOrAsk imports a file as a video, unless ytdm already has a copy of it.
func (im importer) importOrAsk(ch storage.Channel, f localFile, c storage.ImportCandidate, now time.Time) (bool, error) {
	if existing, ok, err := im.downloadedCopy(ch, c); err != nil {
		return false, err
	} else if ok {
		_, err := im.keepBetterCopy(ch, f, existing, now)
		return false, err
	}
	if downloads.Has(c.ID) {
		return false, nil // once that's done, this is a second copy
	}
	if err := im.importFile(ch, f, c, ""); err != nil {
		logScopef("channel", ch.ID, ch.Name, "Failed to import %s as %s: %v", f.name, c.ID, err)
		return false, im.askUser(ch, f, now, "Importing it failed: "+err.Error(), nil, []storage.ImportCandidate{c})
	}
	return true, nil
}

// keepBetterCopy settles a file being another copy of a downloaded video: the better one
// stays, or ytdm's when they're equal. If it isn't clear that they're the same recording,
// or which is better, the user is asked. It returns what happened.
func (im importer) keepBetterCopy(ch storage.Channel, f localFile, existing storage.ImportCandidate, now time.Time) (string, error) {
	if downloads.Has(existing.ID) {
		return "That video is downloading. The copies are compared when it's done", nil
	}
	dir := im.downloader.channelDir(ch.Name)
	var names []string
	for name := range listFileNames(dir) {
		if name != f.name {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	current := mainVideoFile(names, existing.ID)
	media := mediaInfo{}
	if current != "" {
		media = probeMedia(filepath.Join(dir, current))
	}
	ask := func(reason string) (string, error) {
		return reason + ". Choose which copy to keep", im.askUser(ch, f, now, reason, &existing, nil)
	}
	switch {
	case f.problem != "":
		return ask(f.problem)
	case !f.quality.known() || !media.quality.known():
		return ask("ytdm already has this video, but the copies' quality can't be compared")
	case absInt(f.duration-media.seconds) > sameLengthSeconds:
		return ask("ytdm already has this video, but the copies differ in length")
	case slices.ContainsFunc(f.titles, isUncensored) != isUncensored(existing.Title):
		return ask("ytdm already has this video, but only one of the copies is marked uncensored")
	}

	if compareQuality(f.quality, media.quality) > 0 {
		if err := im.importFile(ch, f, existing, existing.ID); err != nil {
			return ask("ytdm already has this video, and replacing it with this better copy failed: " + err.Error())
		}
		logScopef("channel", ch.ID, ch.Name, "Replaced %s (%s) with the better copy %s (%s)", current, media.quality, f.name, f.quality)
		return "Your file is better than ytdm's copy, so it's used instead", nil
	}
	if err := im.deleteFile(ch, f); err != nil {
		return "", err
	}
	logScopef("channel", ch.ID, ch.Name, "Deleted %s (%s): %s is as good or better (%s)", f.name, f.quality, current, media.quality)
	return "ytdm's copy is as good or better, so your file was deleted", nil
}

// deleteFile deletes a file and its companions.
func (im importer) deleteFile(ch storage.Channel, f localFile) error {
	for _, name := range f.group {
		if err := os.Remove(filepath.Join(im.downloader.channelDir(ch.Name), name)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return im.store.DeleteImportFile(ch.ID, f.name)
}

// settleDuplicates keeps Patreon's copy of videos that were downloaded from both YouTube
// and Patreon, when it's certain that they're the same. Other pairs stay with the user.
func (im importer) settleDuplicates() {
	importShared.files.Lock()
	defer importShared.files.Unlock()
	reviews, err := im.store.OpenDuplicates()
	if err != nil {
		log.Printf("Failed to load duplicates: %v", err)
		return
	}
	settled := map[string]bool{}
	for _, review := range reviews {
		a, b := review.Videos[0], review.Videos[1]
		if a.Status != "downloaded" || b.Status != "downloaded" || settled[a.ID] || settled[b.ID] || downloads.Has(a.ID) || downloads.Has(b.ID) {
			continue
		}
		ch, ok := im.store.GetChannel(review.ChannelID)
		if !ok {
			continue
		}
		dir := im.downloader.channelDir(ch.Name)
		// The files' own lengths, since the sites' can be missing.
		mediaA, mediaB := probeMedia(findVideoFileForID(dir, a.ID)), probeMedia(findVideoFileForID(dir, b.ID))
		if !mediaA.quality.known() || !mediaB.quality.known() ||
			judgeDuplicate(compareVideos(a, b), publishGap(a.PublishDate, b.PublishDate), mediaA.seconds, mediaB.seconds) != sameVideo {
			continue
		}
		keep, drop := a, b
		if b.Source == sitePatreon {
			keep, drop = b, a
		}
		if err := im.downloader.dropDuplicate(im.store, keep, drop); err != nil {
			logScopef("channel", ch.ID, ch.Name, "Failed to remove %s, a duplicate of %s: %v", drop.ID, keep.ID, err)
			continue
		}
		settled[a.ID], settled[b.ID] = true, true
		logScopef("channel", ch.ID, ch.Name, "%s (%s) and %s (%s) are the same video; kept %s", a.ID, mediaA.quality, b.ID, mediaB.quality, keep.ID)
	}
}

// downloadedCopy finds the downloaded video a candidate is, whichever site its copy is from.
func (im importer) downloadedCopy(ch storage.Channel, c storage.ImportCandidate) (storage.ImportCandidate, bool, error) {
	videos, err := im.store.ChannelVideos(ch.ID)
	if err != nil {
		return storage.ImportCandidate{}, false, err
	}
	for _, v := range videos {
		if v.Status == "downloaded" && (slices.Contains(v.IDs, c.ID) || (c.PostID != "" && slices.Contains(v.IDs, c.PostID))) {
			return storage.ImportCandidate{ID: v.ID, Title: v.Title, URL: v.URL, Source: v.Source, PublishDate: v.PublishDate, Duration: v.Duration}, true, nil
		}
	}
	for _, v := range im.store.GetVideos() {
		if v.ID == c.ID && len(v.DownloadedVideos) > 0 {
			return storage.ImportCandidate{ID: v.ID, Title: v.Title, URL: v.URL, Source: storage.SourceForID(v.ID), PublishDate: v.DownloadedVideos[0].PublishDate}, true, nil
		}
	}
	return storage.ImportCandidate{}, false, nil
}

// fetchCompanions writes what a download would put next to the video into dir, as
// "<id>.<ext>": the .info.json, thumbnail, and subtitles.
func (d *Downloader) fetchCompanions(dir string, videoID string) error {
	args := []string{
		"-o", filepath.Join(dir, videoID+".%(ext)s"), "--no-playlist", "--skip-download", "--ignore-no-formats-error",
		"--write-info-json", "--write-thumbnail", "--convert-thumbnails", "jpg",
	}
	if storage.SourceForID(videoID) == sitePatreon {
		args = append(args, "--playlist-items", strconv.Itoa(max(patreonItem(videoID), 1)))
	}
	d.config.RLock()
	subs := subtitleArgs(d.config.Subtitles)
	d.config.RUnlock()

	_, stderr, err := d.runYtDlpWithCookieRetry(append(slices.Concat(args, subs), storage.VideoURL(videoID)))
	if err != nil && len(subs) > 0 && isSubtitleFailure(stderr.String()) {
		_, stderr, err = d.runYtDlpWithCookieRetry(append(args, storage.VideoURL(videoID)))
	}
	// A missing thumbnail or subtitle doesn't matter as long as the video was found.
	if _, statErr := os.Stat(filepath.Join(dir, videoID+".info.json")); statErr == nil {
		return nil
	}
	if err == nil {
		err = fmt.Errorf("yt-dlp wrote no .info.json")
	}
	return fmt.Errorf("could not look up the video: %v, stderr: %s", err, firstLines(stderr.String(), 2, 300))
}

// importFile renames a file and its companions to ytdm's names, adds the companions it
// lacks, and records it as downloaded now. With replaces set, that video's files make way
// for it. When any step fails, every file is put back.
func (im importer) importFile(ch storage.Channel, f localFile, c storage.ImportCandidate, replaces string) (err error) {
	dir := im.downloader.channelDir(ch.Name)
	tmp, err := os.MkdirTemp(dir, importTempPrefix)
	if err != nil {
		return err
	}
	type move struct{ from, to string }
	var moved []move
	rename := func(from, to string) error {
		if _, err := os.Lstat(to); err == nil {
			return fmt.Errorf("%s already exists", filepath.Base(to))
		}
		if err := os.Rename(from, to); err != nil {
			return err
		}
		moved = append(moved, move{from, to})
		return nil
	}
	defer func() {
		restored := true
		if err != nil {
			for _, m := range slices.Backward(moved) {
				if undoErr := os.Rename(m.to, m.from); undoErr != nil {
					restored = false
					log.Printf("Warning: could not move %s back to %s: %v", m.to, m.from, undoErr)
				}
			}
		}
		// Anything that couldn't be put back may be in there.
		if restored {
			os.RemoveAll(tmp)
		}
	}()

	fetched := filepath.Join(tmp, "fetched")
	if err := os.Mkdir(fetched, 0755); err != nil {
		return err
	}
	infoPath := filepath.Join(fetched, c.ID+".info.json")
	fetchErr := im.downloader.fetchCompanions(fetched, c.ID)
	switch ownInfo := f.infoJSON != "" && slices.ContainsFunc(f.ids, func(id string) bool {
		return id == c.ID || id == c.PostID || (storage.PatreonNumber(id) != "" && storage.PatreonNumber(id) == storage.PatreonNumber(c.ID))
	}); {
	case ownInfo:
		data, err := os.ReadFile(filepath.Join(dir, f.infoJSON))
		if err != nil {
			return err
		}
		if err := os.WriteFile(infoPath, data, 0644); err != nil {
			return err
		}
	case fetchErr != nil && c.PublishDate.IsZero():
		return fetchErr
	case fetchErr != nil:
		// The video may be gone from the site, but enough is known about it.
		data, err := json.MarshalIndent(map[string]any{
			"id": c.ID, "title": c.Title, "uploader": ch.Name, "webpage_url": c.URL, "duration": f.duration,
			"timestamp": c.PublishDate.Unix(), "upload_date": c.PublishDate.UTC().Format("20060102"),
		}, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(infoPath, data, 0644); err != nil {
			return err
		}
	}
	metadata, err := im.downloader.loadMetadataFromInfoJSON(fetched, c.ID)
	if err != nil {
		return err
	}
	metadata.Duration = f.duration // sites don't always give it
	stem, ok := episodeVideoFilenameStem(metadata)
	if !ok {
		return fmt.Errorf("the video's upload date is unknown")
	}

	if replaces != "" {
		old := filepath.Join(tmp, "replaced")
		if err := os.Mkdir(old, 0755); err != nil {
			return err
		}
		for name := range listFileNames(dir) {
			if storage.FileNameHasVideoID(name, replaces) && !slices.Contains(f.group, name) {
				if err := rename(filepath.Join(dir, name), filepath.Join(old, name)); err != nil {
					return err
				}
			}
		}
	}

	ownStem := strings.TrimSuffix(f.name, filepath.Ext(f.name))
	hasImage := false
	for _, name := range f.group {
		if name == f.infoJSON || strings.HasSuffix(strings.ToLower(name), ".info.json") {
			// Its content is in the fetched one's place, or was unusable.
			if err := rename(filepath.Join(dir, name), filepath.Join(tmp, "own.info.json")); err != nil {
				return err
			}
			continue
		}
		suffix := name[len(ownStem):]
		switch strings.ToLower(suffix) {
		case ".jpg", ".jpeg", ".png", ".webp":
			hasImage = true
		}
		if stem+suffix == name {
			continue
		}
		if err := rename(filepath.Join(dir, name), filepath.Join(dir, stem+suffix)); err != nil {
			return err
		}
	}
	for name := range listFileNames(fetched) {
		suffix := strings.TrimPrefix(name, c.ID)
		target := filepath.Join(dir, stem+suffix)
		if _, err := os.Lstat(target); err == nil || (hasImage && suffix == ".jpg") {
			continue // the user's own stays
		}
		if err := rename(filepath.Join(fetched, name), target); err != nil {
			return err
		}
	}

	published := metadata.Timestamp
	if published.IsZero() {
		if published = c.PublishDate; published.IsZero() {
			published, _ = time.Parse("2006-01-02", metadata.UploadDate)
		}
	}
	if replaces != "" {
		// Frees the entry, so the new copy is recorded as downloaded now.
		if err := im.store.RemoveDownloadedVideo(ch.ID, replaces); err != nil {
			return err
		}
	}
	if err := im.store.MarkVideoAsDownloaded(ch.ID, c.ID, metadata.Title, published); err != nil {
		return err
	}

	// The file is ytdm's from here on; what's left can't undo that.
	warn := func(what string, err error) {
		if err != nil {
			logScopef("channel", ch.ID, ch.Name, "Imported %s, but %s failed: %v", c.ID, what, err)
		}
	}
	if c.PostID != "" {
		warn("linking its Patreon post", im.store.LinkVideo(ch.ID, c.ID, c.PostID))
	}
	warn("saving its length", im.store.SetVideoDuration(c.ID, f.duration))
	warn("updating the import list", im.store.DeleteImportFile(ch.ID, f.name))
	nfo := filepath.Join(dir, stem+".nfo")
	if _, statErr := os.Stat(nfo); statErr == nil {
		im.downloader.config.RLock()
		downloadDir, mediaDir := im.downloader.config.DownloadDir, im.downloader.config.MediaServerDownloadDir
		im.downloader.config.RUnlock()
		_, nfoErr := repairNFOThumb(nfo, downloadDir, mediaDir)
		warn("updating its .nfo", nfoErr)
	} else {
		warn("writing its .nfo", im.downloader.generateNFOFile(dir, metadata))
	}
	logScopef("channel", ch.ID, ch.Name, "Imported %s as %s (%s)", f.name, c.ID, metadata.Title)
	return nil
}
