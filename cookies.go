package main

import (
	"fmt"
	"log"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"ytdm/storage"
)

// Sites ytdm downloads from. The keys are used in API payloads and cookie files.
const (
	siteYouTube = storage.SourceYouTube
	sitePatreon = storage.SourcePatreon
)

const (
	youTubeCookiesPath = "data/cookies.txt"
	patreonCookiesPath = "data/cookies-patreon.txt"

	netscapeCookieHeader = "# Netscape HTTP Cookie File\n"

	// patreonSessionCookie identifies a signed-in Patreon session.
	patreonSessionCookie = "session_id"
)

// cookieSites lists the sites with their own cookies, in display order.
var cookieSites = []string{siteYouTube, sitePatreon}

func siteLabel(site string) string {
	if site == sitePatreon {
		return "Patreon"
	}
	return "YouTube"
}

func isPatreonHost(host string) bool {
	host = strings.TrimPrefix(strings.ToLower(host), ".")
	return host == "patreon.com" || strings.HasSuffix(host, ".patreon.com")
}

// siteForURL returns the site a URL belongs to. Anything that isn't Patreon is treated as
// YouTube, including bare video IDs.
func siteForURL(rawURL string) string {
	if parsed, err := url.Parse(strings.TrimSpace(rawURL)); err == nil && isPatreonHost(parsed.Hostname()) {
		return sitePatreon
	}
	return siteYouTube
}

// cookieLineFields splits a Netscape cookie line into its seven fields, or returns nil
// for comments and blank lines. "#HttpOnly_" lines are cookies, not comments.
func cookieLineFields(line string) []string {
	line = strings.TrimPrefix(strings.TrimRight(line, "\r"), "#HttpOnly_")
	if strings.HasPrefix(line, "#") {
		return nil
	}
	fields := strings.Split(line, "\t")
	if len(fields) < 7 {
		return nil
	}
	return fields
}

// splitCookiesBySite separates Netscape cookie text per site, so a push for one site never
// touches another's cookies. Only sites with cookies in the text are returned; text without
// any cookies counts as YouTube's. Comments are kept in every part.
func splitCookiesBySite(text string) map[string]string {
	found := map[string]bool{}
	parts := map[string]*strings.Builder{siteYouTube: {}, sitePatreon: {}}
	for _, line := range strings.SplitAfter(text, "\n") {
		fields := cookieLineFields(strings.TrimSuffix(line, "\n"))
		if fields == nil {
			for _, part := range parts {
				part.WriteString(line)
			}
			continue
		}
		site := siteYouTube
		if isPatreonHost(fields[0]) {
			site = sitePatreon
		}
		found[site] = true
		parts[site].WriteString(line)
	}
	if len(found) == 0 {
		found[siteYouTube] = true
	}

	result := make(map[string]string, len(found))
	for site := range found {
		result[site] = parts[site].String()
	}
	return result
}

// hasCookieLines reports whether Netscape cookie text holds any cookies.
func hasCookieLines(text string) bool {
	for _, line := range strings.Split(text, "\n") {
		if cookieLineFields(line) != nil {
			return true
		}
	}
	return false
}

// hasCookie reports whether Netscape cookie text holds a non-empty cookie for a site.
func hasCookie(text, site, name string) bool {
	for _, line := range strings.Split(text, "\n") {
		fields := cookieLineFields(line)
		if fields != nil && fields[5] == name && fields[6] != "" && isPatreonHost(fields[0]) == (site == sitePatreon) {
			return true
		}
	}
	return false
}

// cookiesFileFor returns the configured cookies file for a site. The caller holds the
// config lock.
func (c *Config) cookiesFileFor(site string) string {
	if site == sitePatreon {
		return c.YtDlp.PatreonCookiesFile
	}
	return c.YtDlp.CookiesFile
}

// writeCookiesFile stores a site's cookies readable by ytdm's own user only: they are
// login sessions.
func writeCookiesFile(site, text string) (string, error) {
	path := youTubeCookiesPath
	if site == sitePatreon {
		path = patreonCookiesPath
	}
	return path, os.WriteFile(path, []byte(text), 0600)
}

// ytDlpCookies is the cookie setup for one yt-dlp run.
type ytDlpCookies struct {
	args     []string
	jarPath  string
	original string
}

// prepareCookies builds a temporary cookie jar from every configured cookies file. yt-dlp
// writes its jar back when it exits, which would otherwise race between parallel runs and
// lose the stored session (Patreon answers an expired session by deleting its cookie).
// All sites share the jar because a Patreon post can embed a YouTube video; cookies are
// only ever sent to their own domain.
func (d *Downloader) prepareCookies() (*ytDlpCookies, error) {
	d.config.RLock()
	browser := d.config.YtDlp.CookiesBrowser
	var files []string
	for _, site := range cookieSites {
		// A selected browser replaces the YouTube file, as it always has.
		if site == siteYouTube && browser != "" {
			continue
		}
		if file := d.config.cookiesFileFor(site); file != "" {
			files = append(files, file)
		}
	}
	d.config.RUnlock()

	c := &ytDlpCookies{}
	if browser != "" {
		c.args = append(c.args, "--cookies-from-browser", browser)
	}
	if len(files) == 0 {
		return c, nil
	}

	var jar strings.Builder
	jar.WriteString(netscapeCookieHeader)
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			log.Printf("Warning: could not read cookies file %s: %v", file, err)
			continue
		}
		jar.Write(data)
		jar.WriteString("\n")
	}
	c.original = jar.String()

	// CreateTemp makes the file readable by the current user only.
	tmp, err := os.CreateTemp("", "ytdm-cookies-*.txt")
	if err != nil {
		return nil, fmt.Errorf("failed to create temporary cookies file: %w", err)
	}
	c.jarPath = tmp.Name()
	_, err = tmp.WriteString(c.original)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(c.jarPath)
		return nil, fmt.Errorf("failed to write temporary cookies file: %w", err)
	}
	c.args = append(c.args, "--cookies", c.jarPath)
	return c, nil
}

// finish removes the temporary jar. It reports whether Patreon dropped the session during
// the run: an expired one doesn't fail, Patreon just clears the cookie and answers as if
// signed out.
func (c *ytDlpCookies) finish() (patreonSessionLost bool) {
	if c.jarPath == "" {
		return false
	}
	if hasCookie(c.original, sitePatreon, patreonSessionCookie) {
		data, err := os.ReadFile(c.jarPath)
		patreonSessionLost = err == nil && len(data) > 0 && !hasCookie(string(data), sitePatreon, patreonSessionCookie)
	}
	if err := os.Remove(c.jarPath); err != nil && !os.IsNotExist(err) {
		log.Printf("Warning: could not remove temporary cookies file: %v", err)
	}
	return patreonSessionLost
}

// ytDlpCommandWithCookies creates a yt-dlp command with the configured cookies. done must
// be called once the command has finished.
func (d *Downloader) ytDlpCommandWithCookies(args ...string) (cmd *exec.Cmd, done func()) {
	cookies, err := d.prepareCookies()
	if err != nil {
		log.Printf("Warning: running yt-dlp without cookies: %v", err)
		return d.buildYtDlpCommandNoCookies(args...), func() {}
	}
	return d.buildYtDlpCommandNoCookies(append(cookies.args, args...)...), func() {
		if cookies.finish() {
			log.Printf("Patreon rejected the stored session; sign in again and sync its cookies")
			notifyCookieProblem(d.config, sitePatreon, "Patreon ended the stored session, so only public posts are available.")
		}
	}
}

// hasCookiesFor reports whether cookies are configured that a site could use.
func (d *Downloader) hasCookiesFor(site string) bool {
	d.config.RLock()
	defer d.config.RUnlock()
	return d.config.YtDlp.CookiesBrowser != "" || d.config.cookiesFileFor(site) != ""
}

// cookiesFirst reports whether a site's requests should carry cookies from the start.
// YouTube is tried anonymously first; Patreon answers anonymous requests with public posts
// only, which looks like success.
func (d *Downloader) cookiesFirst(site string) bool {
	return site == sitePatreon && d.hasCookiesFor(site)
}

// siteForFailure picks the site whose cookies a failed run points at. yt-dlp tags errors
// with the extractor, which differs from the URL's site for a YouTube video embedded in a
// Patreon post.
func siteForFailure(stderr, videoURL string) string {
	lower := strings.ToLower(stderr)
	switch {
	case strings.Contains(lower, "error: [youtube"):
		return siteYouTube
	case strings.Contains(lower, "error: [patreon"):
		return sitePatreon
	}
	return siteForURL(videoURL)
}

type cookiesUpdateInfo struct {
	at     time.Time
	source string
}
