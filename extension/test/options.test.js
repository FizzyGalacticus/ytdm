const assert = require('node:assert/strict');
const { test } = require('node:test');

const { SERVER_URL, loadScripts, okResponse, settle, waitFor } = require('./harness');

const DISCOVERED_ORIGIN = 'http://192.168.1.42:8080';

const pingResponse = (app) => ({ ok: true, status: 200, json: async () => ({ success: true, data: { app, app_commit_short: 'abc1234' } }) });

// Answers the ytdm ping on DISCOVERED_ORIGIN, a different app's ping on .43, and fails
// everything else the way unreachable hosts do.
const lanFetch = (url) => {
    if (url === `${DISCOVERED_ORIGIN}/api/ping`) {
        return pingResponse('ytdm');
    }
    if (url === 'http://192.168.1.43:8080/api/ping') {
        return pingResponse('something-else');
    }
    if (url.endsWith('/api/cookies')) {
        return okResponse();
    }

    throw new TypeError('NetworkError when attempting to fetch resource.');
};

const loadOptions = async (options = {}) => {
    const page = loadScripts(['common.js', 'options.js'], {
        fetchImpl: lanFetch,
        ...options,
        elements: { discoverPort: { value: '8080' }, discovery: { hidden: true }, ...options.elements },
    });
    await settle();

    return page;
};

const cookiePushes = (calls) => calls.fetch.filter(({ url }) => url.endsWith('/api/cookies'));

test('shows saved settings and the last sync', async () => {
    const { elements } = await loadOptions({
        storage: { serverUrl: SERVER_URL, intervalMinutes: 10, enabled: false, lastSync: { at: Date.now(), ok: false, message: 'boom' } },
    });

    assert.equal(elements.serverUrl.value, SERVER_URL);
    assert.equal(elements.intervalMinutes.value, 10);
    assert.equal(elements.enabled.checked, false);
    assert.match(elements.lastSync.textContent, /^Failed · .+ · boom$/);
    assert.equal(elements.lastSync.className, 'error');
    assert.equal(elements.youtubeAccess.hidden, true);
    assert.equal(elements.discovery.hidden, true);
});

test('warns when youtube.com access is missing and can grant it', async () => {
    const { elements, calls } = await loadOptions({ storage: { serverUrl: SERVER_URL }, hasYouTubeAccess: false });
    assert.equal(elements.youtubeAccess.hidden, false);

    await elements.grantYouTubeBtn.click();
    assert.deepEqual(calls.permissionRequests, [{ origins: ['*://*.youtube.com/*'] }]);
    assert.equal(elements.youtubeAccess.hidden, true);
});

test('save requests host access within the click, then stores settings and force-syncs', async () => {
    const { elements, storage, calls } = await loadOptions({ storage: { serverUrl: SERVER_URL } });
    elements.serverUrl.value = ' 10.0.0.5:9000/whatever ';
    elements.intervalMinutes.value = '0';
    elements.enabled.checked = true;

    const saving = elements.saveBtn.click();
    // Firefox only honors permissions.request synchronously inside the user gesture.
    assert.deepEqual(calls.permissionRequests, [{ origins: ['http://10.0.0.5/*'] }]);
    await saving;

    assert.equal(storage.serverUrl, 'http://10.0.0.5:9000');
    assert.equal(storage.intervalMinutes, 1);
    assert.equal(storage.enabled, true);
    assert.equal(elements.serverUrl.value, 'http://10.0.0.5:9000');
    assert.deepEqual(cookiePushes(calls).map(({ url }) => url), ['http://10.0.0.5:9000/api/cookies']);
    assert.equal(elements.saveStatus.textContent, 'Saved');
    assert.match(elements.lastSync.textContent, /^OK · /);

    // Saving again with unchanged cookies still pushes, since the user asked for it.
    await elements.saveBtn.click();
    assert.equal(cookiePushes(calls).length, 2);
});

test('save also requests youtube.com access when it is missing', async () => {
    const { elements, calls } = await loadOptions({ storage: { serverUrl: SERVER_URL }, hasYouTubeAccess: false });
    await elements.saveBtn.click();

    assert.deepEqual(calls.permissionRequests, [{ origins: ['http://nas.local/*', '*://*.youtube.com/*'] }]);
    assert.equal(elements.youtubeAccess.hidden, true);
});

test('save rejects an invalid address without prompting', async () => {
    const { elements, storage, calls } = await loadOptions({ storage: { serverUrl: SERVER_URL } });
    elements.serverUrl.value = 'ftp://nas.local';
    await elements.saveBtn.click();

    assert.equal(calls.permissionRequests.length, 0);
    assert.equal(storage.serverUrl, SERVER_URL);
    assert.match(elements.saveStatus.textContent, /isn't a valid address/);
});

test('save stops when host access is refused', async () => {
    const { elements, storage, calls } = await loadOptions({ storage: { serverUrl: SERVER_URL }, permissionGranted: false });
    elements.serverUrl.value = 'http://10.0.0.5:9000';
    await elements.saveBtn.click();

    assert.equal(storage.serverUrl, SERVER_URL);
    assert.equal(cookiePushes(calls).length, 0);
    assert.match(elements.saveStatus.textContent, /Access to http:\/\/10\.0\.0\.5:9000 is needed/);
});

test('save shows why asking for access failed', async () => {
    const { elements, storage, run } = await loadOptions({ storage: { serverUrl: SERVER_URL } });
    run("PATREON_ORIGINS.splice(0, 2, '*://*.patreon.com/*')");
    elements.syncPatreon.checked = true;
    await elements.saveBtn.click();

    assert.equal(storage.syncPatreon, undefined);
    assert.match(elements.saveStatus.textContent, /^Not saved: Cannot request origin permission/);
});

test('save reports a failed sync', async () => {
    const { elements } = await loadOptions({
        storage: { serverUrl: SERVER_URL },
        fetchImpl: () => {
            throw new TypeError('Failed to fetch');
        },
    });
    await elements.saveBtn.click();

    assert.equal(elements.saveStatus.textContent, 'Saved, but the sync failed');
    assert.equal(elements.lastSync.className, 'error');
});

test('discovers ytdm servers and ignores other apps', async () => {
    const { run, elements, calls } = await loadOptions({ storage: { serverUrl: SERVER_URL } });
    await run('discover')();

    const probes = calls.fetch.filter(({ url }) => url.endsWith('/api/ping'));
    assert.equal(probes.length, 6 + 10 * 254);
    assert.deepEqual(
        probes.slice(0, 7).map(({ url }) => url),
        ['localhost', '127.0.0.1', 'ytdm', 'ytdm.local', 'ytdm.lan', 'ytdm.home', '192.168.1.1'].map((host) => `http://${host}:8080/api/ping`),
    );
    assert.equal(elements.discoverResults.children.length, 1);
    assert.equal(elements.discoverResults.children[0].children[0].textContent, `${DISCOVERED_ORIGIN} (abc1234)`);
    assert.equal(elements.discoverStatus.textContent, 'Found 1 server.');
    assert.equal(elements.discoverProgress.value, probes.length);
    assert.equal(elements.discoverBtn.disabled, false);
    assert.equal(elements.stopDiscoverBtn.disabled, true);
});

test('discovery scans the extra subnet first on the chosen port', async () => {
    const { run, elements, calls } = await loadOptions({ storage: { serverUrl: SERVER_URL } });
    elements.discoverPort.value = '9000';
    elements.discoverSubnet.value = '192.168.1.';
    await run('discover')();

    const probes = calls.fetch.filter(({ url }) => url.endsWith('/api/ping'));
    // The extra subnet duplicates a default one here, so it is moved, not scanned twice.
    assert.equal(probes.length, 6 + 10 * 254);
    assert.equal(probes[6].url, 'http://192.168.1.1:9000/api/ping');
    assert.ok(probes.every(({ url }) => url.includes(':9000/')));
    assert.match(elements.discoverStatus.textContent, /No ytdm server found on port 9000/);
});

test('using a discovered server saves it', async () => {
    const { run, elements, storage, calls } = await loadOptions({ storage: { serverUrl: SERVER_URL } });
    await run('discover')();

    const useBtn = elements.discoverResults.children[0].children[1];
    useBtn.click();
    assert.deepEqual(calls.permissionRequests, [{ origins: ['http://192.168.1.42/*'] }]);
    await waitFor(() => elements.saveStatus.textContent === 'Saved');

    assert.equal(storage.serverUrl, DISCOVERED_ORIGIN);
    assert.equal(cookiePushes(calls).at(-1).url, `${DISCOVERED_ORIGIN}/api/cookies`);
});

test('discovery starts by itself when no server is configured, and can be stopped', async () => {
    const { elements } = await loadOptions({ fetchImpl: () => new Promise(() => {}) });

    assert.equal(elements.discovery.hidden, false);
    assert.equal(elements.discoverBtn.disabled, true);
    elements.stopDiscoverBtn.click();
    await waitFor(() => elements.discoverStatus.textContent === 'Stopped.');
    assert.equal(elements.discoverBtn.disabled, false);
});

test('follows lastSync updates made by the background script', async () => {
    const { listeners, elements } = await loadOptions({ storage: { serverUrl: SERVER_URL } });
    listeners['storage.onChanged']({ lastSync: { newValue: { at: Date.now(), ok: true, message: 'Pushed 2 cookies' } } }, 'local');

    assert.match(elements.lastSync.textContent, /^OK · .+ · Pushed 2 cookies$/);
    assert.equal(elements.lastSync.className, 'muted');
});

test('save falls back to the default interval when it is blank or invalid', async () => {
    for (const value of ['', 'abc']) {
        const { elements, storage } = await loadOptions({ storage: { serverUrl: SERVER_URL, intervalMinutes: 10 } });
        elements.intervalMinutes.value = value;
        await elements.saveBtn.click();

        assert.equal(storage.intervalMinutes, 30, `interval ${JSON.stringify(value)}`);
        assert.equal(elements.intervalMinutes.value, 30);
    }
});

test('shows and saves the YouTube button setting', async () => {
    const { elements, storage } = await loadOptions({ storage: { serverUrl: SERVER_URL, showYouTubeButton: false } });
    assert.equal(elements.showYouTubeButton.checked, false);

    elements.showYouTubeButton.checked = true;
    await elements.saveBtn.click();
    assert.equal(storage.showYouTubeButton, true);
});

test('enabling Patreon sync asks for patreon.com access and is saved', async () => {
    const { elements, storage, calls } = await loadOptions({ storage: { serverUrl: SERVER_URL } });
    assert.equal(elements.syncPatreon.checked, false);

    elements.syncPatreon.checked = true;
    await elements.saveBtn.click();
    await elements.saveBtn.click();
    assert.deepEqual(calls.permissionRequests, [
        { origins: ['http://nas.local/*', 'http://*.patreon.com/*', 'https://*.patreon.com/*'] },
        { origins: ['http://nas.local/*'] },
    ]);
    assert.equal(storage.syncPatreon, true);
});
