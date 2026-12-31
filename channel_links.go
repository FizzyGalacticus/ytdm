package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"

	"ytdm/storage"
)

// resolvedLink is a channel URL turned into a link ytdm can check, plus what the lookup
// learned about the channel.
type resolvedLink struct {
	storage.ChannelLink
	Name         string
	ThumbnailURL string
}

// ResolveChannelLink identifies the channel behind a YouTube or Patreon URL.
func (d *Downloader) ResolveChannelLink(rawURL string) (resolvedLink, error) {
	rawURL = strings.TrimSpace(rawURL)
	if siteForURL(rawURL) == sitePatreon {
		return d.resolvePatreonLink(rawURL)
	}

	link := resolvedLink{ChannelLink: storage.ChannelLink{Source: siteYouTube, URL: rawURL}}
	if id, err := extractChannelID(rawURL); err == nil && strings.HasPrefix(id, "UC") {
		link.ID = id
		return link, nil
	}
	id, err := d.ResolveChannelID(rawURL)
	if err != nil {
		return link, err
	}
	link.ID = id
	return link, nil
}

// resolvePatreonLink looks up a creator page's campaign, whose number identifies it even if
// the creator renames the page.
func (d *Downloader) resolvePatreonLink(rawURL string) (resolvedLink, error) {
	stdout, stderr, err := d.runYtDlpWithCookieRetry([]string{
		"--flat-playlist", "--dump-single-json", "--playlist-end", "1", rawURL,
	})
	if err != nil && stdout.Len() == 0 {
		return resolvedLink{}, fmt.Errorf("could not look up the Patreon page: %v, stderr: %s", err, strings.TrimSpace(stderr.String()))
	}
	var page struct {
		ID         string `json:"id"`
		Title      string `json:"title"`
		ChannelURL string `json:"channel_url"`
		Thumbnail  string `json:"thumbnail"`
		Extractor  string `json:"extractor"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &page); err != nil {
		return resolvedLink{}, fmt.Errorf("could not read the Patreon page: %v", err)
	}
	id := storage.PatreonIDPrefix + page.ID
	if page.Extractor != "patreon:campaign" || storage.PatreonNumber(id) == "" {
		return resolvedLink{}, fmt.Errorf("%s isn't a Patreon creator page", rawURL)
	}
	link := resolvedLink{
		ChannelLink:  storage.ChannelLink{Source: sitePatreon, ID: id, URL: rawURL},
		Name:         strings.TrimSpace(page.Title),
		ThumbnailURL: page.Thumbnail,
	}
	if page.ChannelURL != "" {
		link.URL = page.ChannelURL
	}
	return link, nil
}

// resolveNewChannelLinks fills a new channel's links from its URL and any links in the
// request, along with its name and picture when they aren't set.
func resolveNewChannelLinks(downloader *Downloader, channel *storage.Channel) error {
	var urls []string
	for _, link := range append([]storage.ChannelLink{{URL: channel.URL}}, channel.Links...) {
		if u := strings.TrimSpace(link.URL); u != "" {
			urls = append(urls, u)
		}
	}
	if len(urls) == 0 {
		if channel.ID == "" {
			return fmt.Errorf("a channel URL is required")
		}
		return nil // identified by ID alone
	}

	channel.Links = nil
	seen := map[string]bool{}
	for _, u := range urls {
		link, err := downloader.ResolveChannelLink(u)
		if err != nil {
			if siteForURL(u) != siteYouTube {
				return err
			}
			// Keep an unresolvable YouTube URL under a makeshift ID; startup retries it.
			link.ID = channel.ID
			if link.ID == "" || storage.SourceForID(link.ID) != siteYouTube {
				link.ID = extractIDFromURL(u)
			}
			log.Printf("Warning: failed to resolve canonical channel ID for %s, using fallback id %s: %v", u, link.ID, err)
		}
		if link.ID == "" {
			return fmt.Errorf("could not determine channel ID from URL")
		}
		if seen[link.Source] {
			return fmt.Errorf("a channel can only have one %s link", siteLabel(link.Source))
		}
		seen[link.Source] = true
		channel.Links = append(channel.Links, link.ChannelLink)
		if channel.Name == "" {
			channel.Name = link.Name
		}
		if channel.ThumbnailURL == "" {
			channel.ThumbnailURL = link.ThumbnailURL
		}
	}

	// The YouTube link, if any, is the channel's main one.
	primary := channel.Links[0]
	if youtube, ok := channel.Link(siteYouTube); ok {
		primary = youtube
	}
	channel.ID, channel.URL = primary.ID, primary.URL
	return nil
}

// handleChannelLinks adds a link (POST /api/channels/{id}/links) or removes one
// (DELETE /api/channels/{id}/links/{source}).
func (api *APIServer) handleChannelLinks(w http.ResponseWriter, r *http.Request, channelID, source string) {
	ch, ok := api.storage.GetChannel(channelID)
	if !ok {
		api.sendError(w, http.StatusNotFound, "Channel not found")
		return
	}

	switch {
	case r.Method == http.MethodPost && source == "":
		var req struct {
			URL string `json:"url"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.URL) == "" {
			api.sendError(w, http.StatusBadRequest, "A channel URL is required")
			return
		}
		link, err := NewDownloader(api.config).ResolveChannelLink(req.URL)
		if err != nil {
			api.sendError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := api.storage.AddChannelLink(ch.ID, link.ChannelLink); err != nil {
			api.sendError(w, http.StatusConflict, fmt.Sprintf("Failed to add link: %v", err))
			return
		}
		if err := api.storage.SetChannelThumbnailIfEmpty(ch.ID, link.ThumbnailURL); err != nil {
			log.Printf("Failed to set channel thumbnail: %v", err)
		}
		recheckImports(link.ID)
		logScopef("channel", ch.ID, ch.Name, "%s link added via API: %s", siteLabel(link.Source), link.URL)
	case r.Method == http.MethodDelete && source != "":
		if err := api.storage.RemoveChannelLink(ch.ID, source); err != nil {
			api.sendError(w, http.StatusConflict, fmt.Sprintf("Failed to remove link: %v", err))
			return
		}
		logScopef("channel", ch.ID, ch.Name, "%s link removed via API", siteLabel(source))
	default:
		api.sendError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	// The channel's ID changes when a YouTube link is added to or removed from it, so it is
	// looked up again through a link it still has.
	for _, link := range ch.Links {
		if updated, ok := api.storage.GetChannel(link.ID); ok {
			api.sendSuccess(w, updated)
			return
		}
	}
	api.sendError(w, http.StatusNotFound, "Channel not found")
}
