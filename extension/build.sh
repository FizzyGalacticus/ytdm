#!/usr/bin/env bash
# Builds the Firefox and Chrome packages into extension/dist/<browser>/ and
# extension/dist/ytdm-cookie-sync-<browser>.zip. VERSION overrides the manifest version
# (CI passes a new one per build, since AMO only signs each version once).
set -euo pipefail

cd "$(dirname "$0")"
rm -rf dist
mkdir -p dist

for browser in firefox chrome; do
    out="dist/$browser"
    mkdir -p "$out"
    cp -r src/. "$out/"
    node -e '
        const fs = require("fs");
        const [source, target, version] = process.argv.slice(1);
        const manifest = JSON.parse(fs.readFileSync(source, "utf8"));
        if (version) {
            manifest.version = version;
        }
        fs.writeFileSync(target, `${JSON.stringify(manifest, null, 4)}\n`);
    ' "manifest.$browser.json" "$out/manifest.json" "${VERSION:-}"
    (cd "$out" && zip -qr "../ytdm-cookie-sync-$browser.zip" .)
done

echo "Built extension/dist/ytdm-cookie-sync-{firefox,chrome}.zip"
