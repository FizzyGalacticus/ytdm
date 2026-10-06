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
	"time"

	"ytdm/storage"
)

// newCookiesTestAPI runs in a temp working dir because the cookie handlers write to the
// relative data/ paths.
func newCookiesTestAPI(t *testing.T) *APIServer {
	t.Helper()
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)
	if err := os.Mkdir("data", 0755); err != nil {
		t.Fatalf("failed to create data dir: %v", err)
	}

	store, err := storage.NewStorage(filepath.Join(tmpDir, "data.db"))
	if err != nil {
		t.Fatalf("NewStorage() error = %v", err)
	}
	cfg := DefaultConfig()
	cfg.YtDlp.Path = ""
	return &APIServer{config: cfg, storage: store}
}

func postCookies(t *testing.T, api *APIServer, payload map[string]string) {
	t.Helper()
	body, _ := json.Marshal(payload)
	rec := httptest.NewRecorder()
	api.handleCookies(rec, httptest.NewRequest(http.MethodPost, "/api/cookies", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("handleCookies status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func getStatus(t *testing.T, api *APIServer) map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	api.handleStatus(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("handleStatus status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to decode status: %v", err)
	}
	return resp.Data
}

func TestHandleCookiesRecordsSource(t *testing.T) {
	api := newCookiesTestAPI(t)

	postCookies(t, api, map[string]string{"cookie_text": "# Netscape HTTP Cookie File\n", "source": "Firefox extension"})

	status := getStatus(t, api)
	if status["cookies_updated_by"] != "Firefox extension" {
		t.Fatalf("cookies_updated_by = %v, want %q", status["cookies_updated_by"], "Firefox extension")
	}
	updatedAt, err := time.Parse(time.RFC3339, status["cookies_updated_at"].(string))
	if err != nil {
		t.Fatalf("cookies_updated_at %v is not RFC3339: %v", status["cookies_updated_at"], err)
	}
	if time.Since(updatedAt) > time.Minute {
		t.Fatalf("cookies_updated_at = %v, want roughly now", updatedAt)
	}
	if api.config.YtDlp.CookiesFile != "data/cookies.txt" {
		t.Fatalf("CookiesFile = %q, want data/cookies.txt", api.config.YtDlp.CookiesFile)
	}
}

func TestHandleCookiesDefaultsSourceToWebUI(t *testing.T) {
	api := newCookiesTestAPI(t)

	postCookies(t, api, map[string]string{"cookie_text": "# Netscape HTTP Cookie File\n"})

	if got := getStatus(t, api)["cookies_updated_by"]; got != cookiesSourceWebUI {
		t.Fatalf("cookies_updated_by = %v, want %q", got, cookiesSourceWebUI)
	}
}

func TestClearCookiesResetsUpdate(t *testing.T) {
	api := newCookiesTestAPI(t)
	postCookies(t, api, map[string]string{"cookie_text": "# Netscape HTTP Cookie File\n", "source": "Chrome extension"})

	rec := httptest.NewRecorder()
	api.handleClearCookies(rec, httptest.NewRequest(http.MethodPost, "/api/cookies/clear", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("handleClearCookies status = %d, body = %s", rec.Code, rec.Body.String())
	}

	status := getStatus(t, api)
	if status["cookies_updated_at"] != "" || status["cookies_updated_by"] != "" {
		t.Fatalf("cookie update after clear = (%v, %v), want empty", status["cookies_updated_at"], status["cookies_updated_by"])
	}
}

func TestStatusFallsBackToCookiesFileModTime(t *testing.T) {
	api := newCookiesTestAPI(t)
	if err := os.WriteFile("data/cookies.txt", []byte("# Netscape HTTP Cookie File\n"), 0644); err != nil {
		t.Fatalf("failed to write cookies: %v", err)
	}
	modTime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes("data/cookies.txt", modTime, modTime); err != nil {
		t.Fatalf("failed to set mtime: %v", err)
	}
	api.config.YtDlp.CookiesFile = "data/cookies.txt"

	status := getStatus(t, api)
	updatedAt, err := time.Parse(time.RFC3339, status["cookies_updated_at"].(string))
	if err != nil || !updatedAt.Equal(modTime) {
		t.Fatalf("cookies_updated_at = %v, want %v", status["cookies_updated_at"], modTime)
	}
	if status["cookies_updated_by"] != "" {
		t.Fatalf("cookies_updated_by = %v, want empty", status["cookies_updated_by"])
	}
}

func TestHandlePing(t *testing.T) {
	api := newCookiesTestAPI(t)

	rec := httptest.NewRecorder()
	api.handlePing(rec, httptest.NewRequest(http.MethodGet, "/api/ping", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("handlePing status = %d", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("Access-Control-Allow-Origin = %q, want *", got)
	}
	var resp struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to decode ping: %v", err)
	}
	if resp.Data["app"] != "ytdm" {
		t.Fatalf("app = %q, want ytdm", resp.Data["app"])
	}
}

func TestHandlePingRejectsNonGet(t *testing.T) {
	api := newCookiesTestAPI(t)

	rec := httptest.NewRecorder()
	api.handlePing(rec, httptest.NewRequest(http.MethodPost, "/api/ping", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("handlePing POST status = %d, want %d", rec.Code, http.StatusMethodNotAllowed)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("Access-Control-Allow-Origin = %q, want * even on errors", got)
	}
}

func TestHandleCookiesBlankSourceDefaultsToWebUI(t *testing.T) {
	api := newCookiesTestAPI(t)

	postCookies(t, api, map[string]string{"cookie_text": "# Netscape HTTP Cookie File\n", "source": "   "})

	if got := getStatus(t, api)["cookies_updated_by"]; got != cookiesSourceWebUI {
		t.Fatalf("cookies_updated_by = %v, want %q", got, cookiesSourceWebUI)
	}
}

func TestHandleCookiesWritesCookieText(t *testing.T) {
	api := newCookiesTestAPI(t)
	cookieText := "# Netscape HTTP Cookie File\n.youtube.com\tTRUE\t/\tTRUE\t1800000000\tSID\tabc\n"

	postCookies(t, api, map[string]string{"cookie_text": cookieText, "source": "Firefox extension"})

	got, err := os.ReadFile("data/cookies.txt")
	if err != nil {
		t.Fatalf("failed to read cookies: %v", err)
	}
	if string(got) != cookieText {
		t.Fatalf("data/cookies.txt = %q, want %q", got, cookieText)
	}
}

func TestStatusCookiesEmptyWithoutCookies(t *testing.T) {
	t.Run("no cookies file configured", func(t *testing.T) {
		api := newCookiesTestAPI(t)
		status := getStatus(t, api)
		if status["cookies_updated_at"] != "" || status["cookies_updated_by"] != "" {
			t.Fatalf("cookie update = (%v, %v), want empty", status["cookies_updated_at"], status["cookies_updated_by"])
		}
	})

	t.Run("configured cookies file missing", func(t *testing.T) {
		api := newCookiesTestAPI(t)
		api.config.YtDlp.CookiesFile = "data/missing-cookies.txt"
		status := getStatus(t, api)
		if status["cookies_updated_at"] != "" || status["cookies_updated_by"] != "" {
			t.Fatalf("cookie update = (%v, %v), want empty", status["cookies_updated_at"], status["cookies_updated_by"])
		}
	})
}

func TestRoutesServePing(t *testing.T) {
	api := newCookiesTestAPI(t)

	rec := httptest.NewRecorder()
	api.routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/ping", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/ping status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"app":"ytdm"`) {
		t.Fatalf("GET /api/ping body = %s, want app ytdm", rec.Body.String())
	}
}

// The web UI's cookie section is filled in by app.js from /api/status; make sure the
// elements it writes to are actually served.
func TestRoutesServeCookieSyncUI(t *testing.T) {
	api := newCookiesTestAPI(t)

	for path, wants := range map[string][]string{
		"/":       {`id="extensionServerUrl"`, `id="cookiesLastUpdated"`, "ytdm-cookie-sync-firefox.xpi", "ytdm-cookie-sync-chrome.zip"},
		"/app.js": {"getElementById('extensionServerUrl')", "getElementById('cookiesLastUpdated')", "cookies_updated_at", "cookies_updated_by"},
	} {
		rec := httptest.NewRecorder()
		api.routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d", path, rec.Code)
		}
		for _, want := range wants {
			if !strings.Contains(rec.Body.String(), want) {
				t.Errorf("GET %s is missing %q", path, want)
			}
		}
	}
}
