package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	testYouTubeCookie = ".youtube.com\tTRUE\t/\tTRUE\t1999999999\tSID\tyt\n"
	testPatreonCookie = "#HttpOnly_.patreon.com\tTRUE\t/\tTRUE\t1999999999\tsession_id\tpt\n"
)

func TestSiteForURL(t *testing.T) {
	for raw, want := range map[string]string{
		"https://www.patreon.com/posts/123":          sitePatreon,
		"https://patreon.com/creator":                sitePatreon,
		"https://www.youtube.com/watch?v=patreoncom": siteYouTube,
		"https://notpatreon.com/x":                   siteYouTube,
		"dQw4w9WgXcQ":                                siteYouTube,
	} {
		if got := siteForURL(raw); got != want {
			t.Errorf("siteForURL(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestCookiesAreStoredPerSite(t *testing.T) {
	api := newCookiesTestAPI(t)
	postCookies(t, api, map[string]string{"cookie_text": netscapeCookieHeader + testYouTubeCookie})
	postCookies(t, api, map[string]string{"cookie_text": netscapeCookieHeader + testPatreonCookie, "source": "Firefox extension"})

	youtube, _ := os.ReadFile(youTubeCookiesPath)
	patreon, _ := os.ReadFile(patreonCookiesPath)
	if string(youtube) != netscapeCookieHeader+testYouTubeCookie || string(patreon) != netscapeCookieHeader+testPatreonCookie {
		t.Fatalf("youtube = %q, patreon = %q", youtube, patreon)
	}
	if info, err := os.Stat(patreonCookiesPath); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("patreon cookies mode = %v, %v; want 0600", info.Mode(), err)
	}

	cookies := getStatus(t, api)["cookies"].(map[string]any)
	if got := cookies[sitePatreon].(map[string]any)["updated_by"]; got != "Firefox extension" {
		t.Fatalf("patreon updated_by = %v", got)
	}
	if got := cookies[siteYouTube].(map[string]any)["updated_by"]; got != cookiesSourceWebUI {
		t.Fatalf("youtube updated_by = %v", got)
	}

	// One paste with both sites updates both.
	postCookies(t, api, map[string]string{"cookie_text": testYouTubeCookie + strings.Replace(testPatreonCookie, "\tpt\n", "\tnew\n", 1)})
	patreon, _ = os.ReadFile(patreonCookiesPath)
	if !hasCookie(string(patreon), sitePatreon, patreonSessionCookie) || !strings.Contains(string(patreon), "\tnew\n") {
		t.Fatalf("patreon after a combined paste = %q", patreon)
	}
}

func TestClearCookiesForOneSite(t *testing.T) {
	api := newCookiesTestAPI(t)
	postCookies(t, api, map[string]string{"cookie_text": testYouTubeCookie + testPatreonCookie})
	clear := func(body string) int {
		rec := httptest.NewRecorder()
		api.handleClearCookies(rec, httptest.NewRequest(http.MethodPost, "/api/cookies/clear", bytes.NewBufferString(body)))
		return rec.Code
	}

	if code := clear(`{"site":"nope"}`); code != http.StatusBadRequest {
		t.Fatalf("unknown site status = %d", code)
	}
	if code := clear(`{"site":"patreon"}`); code != http.StatusOK {
		t.Fatalf("clear status = %d", code)
	}
	if api.config.YtDlp.PatreonCookiesFile != "" || api.config.YtDlp.CookiesFile == "" {
		t.Fatalf("config after clearing Patreon = %+v", api.config.YtDlp)
	}
	if patreon, _ := os.ReadFile(patreonCookiesPath); hasCookie(string(patreon), sitePatreon, patreonSessionCookie) {
		t.Fatal("Patreon session still stored")
	}
}

// fakeCookieYtDlp logs its arguments and the cookie jar it was given, then rewrites the jar
// the way yt-dlp does.
func fakeCookieYtDlp(t *testing.T, rewrite string) (d *Downloader, dir string) {
	t.Helper()
	dir = t.TempDir()
	script := filepath.Join(dir, "yt-dlp.sh")
	content := `#!/bin/sh
echo "$*" >> "` + dir + `/calls"
while [ $# -gt 0 ]; do
  if [ "$1" = "--cookies" ]; then
    echo "$2" > "` + dir + `/jarpath"
    cat "$2" > "` + dir + `/jar"
    ` + rewrite + `
  fi
  shift
done
echo '{"id":"1"}'
`
	if err := os.WriteFile(script, []byte(content), 0755); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.YtDlp.Path = script
	cfg.YtDlp.CookiesFile = filepath.Join(dir, "youtube.txt")
	cfg.YtDlp.PatreonCookiesFile = filepath.Join(dir, "patreon.txt")
	os.WriteFile(cfg.YtDlp.CookiesFile, []byte(testYouTubeCookie), 0600)
	os.WriteFile(cfg.YtDlp.PatreonCookiesFile, []byte(testPatreonCookie), 0600)
	return NewDownloader(cfg), dir
}

func TestPatreonUsesTemporaryCookieJarFromTheStart(t *testing.T) {
	d, dir := fakeCookieYtDlp(t, `echo "# emptied" > "$2"`)
	if _, _, err := d.runYtDlpWithCookieRetry([]string{"-J", "https://www.patreon.com/creator"}); err != nil {
		t.Fatal(err)
	}

	calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
	if n := strings.Count(string(calls), "\n"); n != 1 || !strings.Contains(string(calls), "--cookies ") {
		t.Fatalf("calls = %q, want one run with cookies", calls)
	}
	jar, _ := os.ReadFile(filepath.Join(dir, "jar"))
	if !strings.Contains(string(jar), testYouTubeCookie) || !strings.Contains(string(jar), testPatreonCookie) {
		t.Fatalf("jar = %q, want both sites' cookies", jar)
	}
	if stored, _ := os.ReadFile(d.config.YtDlp.PatreonCookiesFile); string(stored) != testPatreonCookie {
		t.Fatalf("stored cookies changed to %q", stored)
	}
	jarPath, _ := os.ReadFile(filepath.Join(dir, "jarpath"))
	if _, err := os.Stat(strings.TrimSpace(string(jarPath))); !os.IsNotExist(err) {
		t.Fatalf("temporary jar left behind: %v", err)
	}
}

func TestYouTubeStillTriesWithoutCookiesFirst(t *testing.T) {
	d, dir := fakeCookieYtDlp(t, "")
	if _, _, err := d.runYtDlpWithCookieRetry([]string{"-J", "https://www.youtube.com/watch?v=x"}); err != nil {
		t.Fatal(err)
	}
	if calls, _ := os.ReadFile(filepath.Join(dir, "calls")); strings.Contains(string(calls), "--cookies") {
		t.Fatalf("calls = %q, want no cookies", calls)
	}
}

func TestLostPatreonSessionIsReported(t *testing.T) {
	for name, tc := range map[string]struct {
		rewrite string
		want    bool
	}{
		"dropped": {netscapeCookieHeader, true},
		"kept":    {netscapeCookieHeader + testPatreonCookie, false},
	} {
		t.Run(name, func(t *testing.T) {
			d, _ := fakeCookieYtDlp(t, "")
			cookies, err := d.prepareCookies()
			if err != nil {
				t.Fatal(err)
			}
			os.WriteFile(cookies.jarPath, []byte(tc.rewrite), 0600)
			if got := cookies.finish(); got != tc.want {
				t.Fatalf("session lost = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSiteForFailure(t *testing.T) {
	post := "https://www.patreon.com/posts/1"
	for stderr, want := range map[string]string{
		"ERROR: [youtube] abc: Sign in to confirm you're not a bot": siteYouTube,
		"ERROR: [patreon] 1: HTTP Error 401":                        sitePatreon,
		"HTTP Error 401":                                            sitePatreon,
	} {
		if got := siteForFailure(stderr, post); got != want {
			t.Errorf("siteForFailure(%q) = %q, want %q", stderr, got, want)
		}
	}
}

func TestSaveCookiesForOneSite(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("data", 0755); err != nil {
		t.Fatal(err)
	}
	api := &APIServer{config: DefaultConfig()}
	save := func(site, text string) int {
		body, err := json.Marshal(map[string]string{"site": site, "cookie_text": text})
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		api.handleCookies(rec, httptest.NewRequest(http.MethodPost, "/api/cookies", bytes.NewReader(body)))
		return rec.Code
	}
	const youTube = ".youtube.com\tTRUE\t/\tTRUE\t1800000000\tSID\tyt\n"
	const patreon = ".patreon.com\tTRUE\t/\tTRUE\t1800000000\tsession_id\tpt\n"

	if code := save(siteYouTube, youTube+patreon); code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	if _, err := os.Stat(patreonCookiesPath); !os.IsNotExist(err) {
		t.Errorf("saving YouTube's cookies also wrote Patreon's: %v", err)
	}
	// Nothing that isn't Patreon's cookies may be saved, or replace YouTube's.
	for _, bad := range []string{"not cookies", youTube, ""} {
		if code := save(sitePatreon, bad); code != http.StatusBadRequest {
			t.Errorf("saving %q as Patreon's: status = %d", bad, code)
		}
	}
	if code := save(siteYouTube, "not cookies"); code != http.StatusBadRequest {
		t.Errorf("text without cookies: status = %d", code)
	}
	if code := save("vimeo", youTube); code != http.StatusBadRequest {
		t.Errorf("unknown site: status = %d", code)
	}
	if stored, err := os.ReadFile(youTubeCookiesPath); err != nil || !strings.Contains(string(stored), "SID\tyt") {
		t.Errorf("YouTube's cookies = %q, %v", stored, err)
	}
	if code := save(sitePatreon, youTube+patreon); code != http.StatusOK || !strings.HasSuffix(api.config.YtDlp.PatreonCookiesFile, "cookies-patreon.txt") {
		t.Errorf("status = %d, file %q", code, api.config.YtDlp.PatreonCookiesFile)
	}
}
