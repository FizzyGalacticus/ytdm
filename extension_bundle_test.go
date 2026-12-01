package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"testing"
)

func readZip(t *testing.T, data []byte) map[string][]byte {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("zip.NewReader() error = %v", err)
	}
	files := map[string][]byte{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("open %s: %v", f.Name, err)
		}
		files[f.Name], _ = io.ReadAll(rc)
		rc.Close()
	}
	return files
}

func TestBuildExtensionZipMatchesBuildScriptLayout(t *testing.T) {
	data, version, err := buildExtensionZip(extensionFiles, "extension/manifest.chrome.json", "")
	if err != nil {
		t.Fatalf("buildExtensionZip() error = %v", err)
	}
	files := readZip(t, data)

	// Every source file sits at the package root, beside the Chrome manifest.
	err = fs.WalkDir(extensionFiles, "extension/src", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if _, ok := files[p[len("extension/src/"):]]; !ok {
			t.Errorf("package is missing %s", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	var manifest map[string]any
	if err := json.Unmarshal(files["manifest.json"], &manifest); err != nil {
		t.Fatalf("manifest.json is not valid JSON: %v", err)
	}
	if manifest["background"].(map[string]any)["service_worker"] != "background.js" {
		t.Errorf("manifest.json is not the Chrome manifest: %v", manifest["background"])
	}
	if version == "" || manifest["version"] != version {
		t.Errorf("version = %q, manifest version = %v", version, manifest["version"])
	}
}

func TestBuildExtensionZipOverridesVersion(t *testing.T) {
	data, version, err := buildExtensionZip(extensionFiles, "extension/manifest.firefox.json", "1.0.77")
	if err != nil {
		t.Fatalf("buildExtensionZip() error = %v", err)
	}
	if version != "1.0.77" {
		t.Errorf("version = %q, want 1.0.77", version)
	}
	got, err := zipManifestVersion(data)
	if err != nil || got != "1.0.77" {
		t.Errorf("zipManifestVersion() = %q, %v; want 1.0.77", got, err)
	}
}

func TestExtensionEndpointsWithoutSignedFirefoxBuild(t *testing.T) {
	saved := bundledExtension
	t.Cleanup(func() { bundledExtension = saved })
	bundledExtension = &extensionBundle{}

	api := &APIServer{config: DefaultConfig()}
	handler := api.routes()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/extension", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/extension status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data struct {
			Version        string `json:"version"`
			ChromeURL      string `json:"chrome_url"`
			FirefoxURL     string `json:"firefox_url"`
			FirefoxBundled bool   `json:"firefox_bundled"`
			UnsignedURL    string `json:"firefox_unsigned_url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Data.ChromeURL != "/extension/ytdm-cookie-sync-chrome.zip" || resp.Data.Version == "" {
		t.Errorf("unexpected Chrome info: %+v", resp.Data)
	}
	// Source checkouts have no signed .xpi, so Firefox falls back to the GitHub release.
	if resp.Data.FirefoxBundled || resp.Data.FirefoxURL != extensionReleaseURL+extensionFirefoxFile {
		t.Errorf("unexpected Firefox info: %+v", resp.Data)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/extension/ytdm-cookie-sync-chrome.zip", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/zip" {
		t.Fatalf("Chrome download status = %d, type = %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if _, ok := readZip(t, rec.Body.Bytes())["manifest.json"]; !ok {
		t.Error("Chrome download has no manifest.json")
	}

	// The unsigned Firefox package is always served, with the Firefox manifest.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, resp.Data.UnsignedURL, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %q status = %d", resp.Data.UnsignedURL, rec.Code)
	}
	var manifest map[string]any
	if err := json.Unmarshal(readZip(t, rec.Body.Bytes())["manifest.json"], &manifest); err != nil {
		t.Fatalf("unsigned Firefox manifest: %v", err)
	}
	if _, ok := manifest["browser_specific_settings"]; !ok || manifest["version"] != resp.Data.Version {
		t.Errorf("unsigned download isn't the Firefox build at version %s: %v", resp.Data.Version, manifest)
	}

	for _, p := range []string{"/extension/ytdm-cookie-sync-firefox.xpi", "/extension/other.zip"} {
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s status = %d, want 404", p, rec.Code)
		}
	}
}

func TestExtensionDownloadServesSignedFirefoxBuild(t *testing.T) {
	signed, _, err := buildExtensionZip(extensionFiles, "extension/manifest.firefox.json", "1.0.42")
	if err != nil {
		t.Fatal(err)
	}
	saved := bundledExtension
	t.Cleanup(func() { bundledExtension = saved })
	bundledExtension = &extensionBundle{}
	bundledExtension.once.Do(func() {
		bundledExtension.firefox = signed
		bundledExtension.chrome, bundledExtension.version, bundledExtension.err =
			buildExtensionZip(extensionFiles, "extension/manifest.chrome.json", "1.0.42")
	})

	api := &APIServer{config: DefaultConfig()}
	rec := httptest.NewRecorder()
	api.routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/extension/ytdm-cookie-sync-firefox.xpi", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/x-xpinstall" {
		t.Errorf("Content-Type = %q, want application/x-xpinstall", got)
	}
	if !bytes.Equal(rec.Body.Bytes(), signed) {
		t.Error("served .xpi differs from the bundled one")
	}

	rec = httptest.NewRecorder()
	api.handleExtension(rec, httptest.NewRequest(http.MethodGet, "/api/extension", nil))
	var resp struct {
		Data map[string]any `json:"data"`
	}
	json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp.Data["firefox_url"] != "/extension/ytdm-cookie-sync-firefox.xpi" || resp.Data["version"] != "1.0.42" {
		t.Errorf("unexpected info with a signed build: %v", resp.Data)
	}
}
