package main

import (
	"archive/zip"
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path"
	"sync"
	"time"
)

// The browser extension ships inside the binary so the web UI can offer it for install.
// Chrome's package (and an unsigned Firefox one) is zipped from the source on first request. Firefox only installs
// Mozilla-signed add-ons, which can't be produced at runtime, so CI drops the signed .xpi
// into extension/signed/ before building; without it the UI links to the GitHub release.
//
//go:embed extension/src extension/manifest.chrome.json extension/manifest.firefox.json
var extensionFiles embed.FS

//go:embed extension/signed
var signedExtensionFiles embed.FS

const (
	extensionChromeFile  = "ytdm-cookie-sync-chrome.zip"
	extensionFirefoxFile = "ytdm-cookie-sync-firefox.xpi"
	// Unsigned Firefox package: loads as a temporary add-on (removed when Firefox restarts),
	// or permanently in Developer Edition, Nightly, and ESR with signature checks turned off.
	extensionFirefoxUnsignedFile = "ytdm-cookie-sync-firefox-unsigned.zip"
	extensionReleaseURL          = "https://github.com/FizzyGalacticus/ytdm/releases/download/latest/"
)

// extensionBundle holds the packages served under /extension/, built once on first use.
type extensionBundle struct {
	once    sync.Once
	err     error
	version string
	chrome  []byte
	firefox []byte // signed .xpi, or nil when none was bundled
	// unsigned Firefox package, always available
	firefoxUnsigned []byte
	builtAt         time.Time
}

var bundledExtension = &extensionBundle{}

func (b *extensionBundle) load() error {
	b.once.Do(func() {
		b.builtAt = time.Now()
		b.firefox, _ = signedExtensionFiles.ReadFile("extension/signed/" + extensionFirefoxFile)

		// Version the Chrome package like the signed Firefox build so both report the same
		// version; fall back to the source manifest's version.
		if b.firefox != nil {
			if v, err := zipManifestVersion(b.firefox); err == nil {
				b.version = v
			}
		}
		b.chrome, b.version, b.err = buildExtensionZip(extensionFiles, "extension/manifest.chrome.json", b.version)
		if b.err == nil {
			b.firefoxUnsigned, _, b.err = buildExtensionZip(extensionFiles, "extension/manifest.firefox.json", b.version)
		}
	})
	return b.err
}

// buildExtensionZip packages extension/src with the given manifest as manifest.json, the
// same layout extension/build.sh produces. An empty version keeps the manifest's own.
func buildExtensionZip(files fs.FS, manifestPath, version string) ([]byte, string, error) {
	raw, err := fs.ReadFile(files, manifestPath)
	if err != nil {
		return nil, "", fmt.Errorf("read extension manifest: %w", err)
	}
	var manifest map[string]any
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return nil, "", fmt.Errorf("parse extension manifest: %w", err)
	}
	if version != "" {
		manifest["version"] = version
	}
	version, _ = manifest["version"].(string)
	manifestJSON, err := json.MarshalIndent(manifest, "", "    ")
	if err != nil {
		return nil, "", err
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	if err := addZipFile(zw, "manifest.json", append(manifestJSON, '\n')); err != nil {
		return nil, "", err
	}
	const srcDir = "extension/src"
	err = fs.WalkDir(files, srcDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(files, p)
		if err != nil {
			return err
		}
		return addZipFile(zw, p[len(srcDir)+1:], data)
	})
	if err != nil {
		return nil, "", fmt.Errorf("package extension: %w", err)
	}
	if err := zw.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), version, nil
}

func addZipFile(zw *zip.Writer, name string, data []byte) error {
	w, err := zw.Create(name)
	if err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

// zipManifestVersion reads the version from manifest.json inside an extension package.
func zipManifestVersion(pkg []byte) (string, error) {
	zr, err := zip.NewReader(bytes.NewReader(pkg), int64(len(pkg)))
	if err != nil {
		return "", err
	}
	f, err := zr.Open("manifest.json")
	if err != nil {
		return "", err
	}
	defer f.Close()
	raw, err := io.ReadAll(f)
	if err != nil {
		return "", err
	}
	var manifest struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return "", err
	}
	return manifest.Version, nil
}

// handleExtension reports where each browser's extension package can be downloaded.
func (api *APIServer) handleExtension(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		api.sendError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	if err := bundledExtension.load(); err != nil {
		api.sendError(w, http.StatusInternalServerError, err.Error())
		return
	}
	firefoxURL := extensionReleaseURL + extensionFirefoxFile
	if bundledExtension.firefox != nil {
		firefoxURL = "/extension/" + extensionFirefoxFile
	}
	api.sendSuccess(w, map[string]any{
		"version":              bundledExtension.version,
		"chrome_url":           "/extension/" + extensionChromeFile,
		"firefox_url":          firefoxURL,
		"firefox_bundled":      bundledExtension.firefox != nil,
		"firefox_unsigned_url": "/extension/" + extensionFirefoxUnsignedFile,
	})
}

// handleExtensionDownload serves the extension packages.
func (api *APIServer) handleExtensionDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := bundledExtension.load(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	var data []byte
	switch name := path.Base(r.URL.Path); name {
	case extensionChromeFile:
		data = bundledExtension.chrome
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	case extensionFirefoxUnsignedFile:
		data = bundledExtension.firefoxUnsigned
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	case extensionFirefoxFile:
		data = bundledExtension.firefox
		// This content type makes Firefox offer to install the add-on instead of saving it.
		w.Header().Set("Content-Type", "application/x-xpinstall")
	}
	if data == nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, "", bundledExtension.builtAt, bytes.NewReader(data))
}
