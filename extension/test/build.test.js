// Runs build.sh against a copy of the extension and checks both packages are complete.

const assert = require('node:assert/strict');
const { execFileSync } = require('node:child_process');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { after, before, test } = require('node:test');

const EXTENSION_DIR = path.join(__dirname, '..');

let workDir;
let distDir;

before(() => {
    workDir = fs.mkdtempSync(path.join(os.tmpdir(), 'ytdm-extension-build-'));
    for (const entry of ['build.sh', 'manifest.firefox.json', 'manifest.chrome.json', 'src']) {
        fs.cpSync(path.join(EXTENSION_DIR, entry), path.join(workDir, entry), { recursive: true });
    }
    execFileSync(path.join(workDir, 'build.sh'), { env: { ...process.env, VERSION: '1.2.3' }, stdio: 'pipe' });
    distDir = path.join(workDir, 'dist');
});

after(() => fs.rmSync(workDir, { recursive: true, force: true }));

const readManifest = (browser) => JSON.parse(fs.readFileSync(path.join(distDir, browser, 'manifest.json'), 'utf8'));

// Every file a manifest or page points at, relative to the package root.
const referencedFiles = (browser) => {
    const manifest = readManifest(browser);
    const files = [
        ...Object.values(manifest.icons),
        ...Object.values(manifest.action.default_icon),
        manifest.action.default_popup,
        manifest.options_ui.page,
        ...(manifest.background.scripts ?? [manifest.background.service_worker]),
        ...manifest.content_scripts.flatMap(({ js, css }) => [...js, ...css]),
    ];
    for (const page of [manifest.action.default_popup, manifest.options_ui.page]) {
        const html = fs.readFileSync(path.join(distDir, browser, page), 'utf8');
        for (const [, file] of html.matchAll(/(?:src|href)="([^"]+)"/g)) {
            files.push(file);
        }
    }

    return files;
};

test('both packages and zips are built with the VERSION override', () => {
    for (const browser of ['firefox', 'chrome']) {
        assert.equal(readManifest(browser).version, '1.2.3');
        assert.ok(fs.statSync(path.join(distDir, `ytdm-cookie-sync-${browser}.zip`)).size > 0);
    }
});

test('every referenced file is packaged', () => {
    for (const browser of ['firefox', 'chrome']) {
        for (const file of referencedFiles(browser)) {
            assert.ok(fs.existsSync(path.join(distDir, browser, file)), `${browser} is missing ${file}`);
        }
    }
});

test('Firefox loads common.js before the background script', () => {
    const manifest = readManifest('firefox');

    assert.deepEqual(manifest.background.scripts, ['common.js', 'background.js']);
    assert.equal(manifest.browser_specific_settings.gecko.id, 'cookie-sync@ytdm');
    // Firefox's default MV3 CSP adds upgrade-insecure-requests, which would turn the plain
    // http:// LAN requests into failing https:// ones.
    assert.doesNotMatch(manifest.content_security_policy.extension_pages, /upgrade-insecure-requests/);
});

test('Chrome runs the background script as a service worker', () => {
    const manifest = readManifest('chrome');

    assert.equal(manifest.background.service_worker, 'background.js');
    assert.equal(manifest.browser_specific_settings, undefined);
});

test('both browsers ask for the same permissions', () => {
    const firefox = readManifest('firefox');
    const chrome = readManifest('chrome');

    for (const key of ['permissions', 'host_permissions', 'optional_host_permissions', 'content_scripts']) {
        assert.deepEqual(firefox[key], chrome[key], key);
    }
    assert.deepEqual(firefox.host_permissions, ['*://*.youtube.com/*']);
});

test('the YouTube page script loads the shared code first and stays within the granted host', () => {
    for (const browser of ['firefox', 'chrome']) {
        const [contentScript] = readManifest(browser).content_scripts;

        assert.deepEqual(contentScript.js, ['common.js', 'youtube.js']);
        assert.deepEqual(contentScript.matches, ['https://www.youtube.com/*']);
    }
});
