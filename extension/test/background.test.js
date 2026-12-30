const assert = require('node:assert/strict');
const { test } = require('node:test');

const { SERVER_URL, loadScripts, settle } = require('./harness');

const loadBackground = (options) => loadScripts(['common.js', 'background.js'], options);

const authCookieChange = (overrides = {}) => ({ removed: false, cause: 'overwrite', cookie: { domain: '.youtube.com', name: '__Secure-1PSIDTS', ...overrides } });

test('registers its listeners at load', () => {
    const { listeners } = loadBackground();

    for (const name of ['runtime.onStartup', 'runtime.onInstalled', 'runtime.onMessage', 'storage.onChanged', 'alarms.onAlarm', 'cookies.onChanged', 'contextMenus.onClicked']) {
        assert.equal(typeof listeners[name], 'function', `${name} listener`);
    }
});

test('startup schedules the periodic sync from settings', async () => {
    const { listeners, calls } = loadBackground({ storage: { serverUrl: SERVER_URL, intervalMinutes: 15 } });
    await listeners['runtime.onStartup']();

    assert.deepEqual(calls.alarmsCleared, ['ytdm-sync']);
    assert.deepEqual(calls.alarmsCreated, [{ name: 'ytdm-sync', delayInMinutes: 1, periodInMinutes: 15 }]);
});

test('startup clamps the interval to the minimum', async () => {
    const { listeners, calls } = loadBackground({ storage: { serverUrl: SERVER_URL, intervalMinutes: 0 } });
    await listeners['runtime.onStartup']();

    assert.equal(calls.alarmsCreated[0].periodInMinutes, 1);
});

test('no periodic sync while disabled or without a server', async () => {
    for (const storage of [{ serverUrl: SERVER_URL, enabled: false }, {}]) {
        const { listeners, calls } = loadBackground({ storage });
        await listeners['runtime.onStartup']();

        assert.deepEqual(calls.alarmsCleared, ['ytdm-sync']);
        assert.equal(calls.alarmsCreated.length, 0);
    }
});

test('first install schedules and opens the settings page', async () => {
    const { listeners, calls } = loadBackground({ storage: { serverUrl: SERVER_URL } });
    await listeners['runtime.onInstalled']({ reason: 'install' });

    assert.equal(calls.openOptionsPage, 1);
    assert.equal(calls.alarmsCreated.length, 1);
});

test('an update reschedules without opening the settings page', async () => {
    const { listeners, calls } = loadBackground({ storage: { serverUrl: SERVER_URL } });
    await listeners['runtime.onInstalled']({ reason: 'update' });

    assert.equal(calls.openOptionsPage, 0);
    assert.equal(calls.alarmsCreated.length, 1);
});

test('settings changes reschedule; other storage writes do not', async () => {
    const { listeners, calls } = loadBackground({ storage: { serverUrl: SERVER_URL } });

    listeners['storage.onChanged']({ lastSync: { newValue: {} }, lastPushedHash: { newValue: 'abc' } }, 'local');
    listeners['storage.onChanged']({ intervalMinutes: { newValue: 5 } }, 'sync');
    await settle();
    assert.equal(calls.alarmsCreated.length, 0);

    for (const key of ['serverUrl', 'intervalMinutes', 'enabled']) {
        listeners['storage.onChanged']({ [key]: { newValue: 'x' } }, 'local');
    }
    await settle();
    assert.equal(calls.alarmsCreated.length, 3);
});

test('the periodic and debounced alarms sync, pushing only changed cookies', async () => {
    const { listeners, calls } = loadBackground({ storage: { serverUrl: SERVER_URL } });

    await listeners['alarms.onAlarm']({ name: 'ytdm-sync' });
    await listeners['alarms.onAlarm']({ name: 'ytdm-sync-soon' });
    await listeners['alarms.onAlarm']({ name: 'ytdm-sync' });

    assert.equal(calls.fetch.length, 1);
    assert.equal(calls.fetch[0].url, `${SERVER_URL}/api/cookies`);
});

test('unknown alarms are ignored', async () => {
    const { listeners, calls } = loadBackground({ storage: { serverUrl: SERVER_URL } });
    await listeners['alarms.onAlarm']({ name: 'something-else' });

    assert.equal(calls.fetch.length, 0);
});

test('an auth cookie rotation schedules a debounced sync', async () => {
    const { listeners, calls } = loadBackground({ storage: { serverUrl: SERVER_URL } });
    await listeners['cookies.onChanged'](authCookieChange());
    await listeners['cookies.onChanged'](authCookieChange({ domain: 'www.youtube.com', name: 'SAPISID' }));

    assert.deepEqual(calls.alarmsCreated, [
        { name: 'ytdm-sync-soon', delayInMinutes: 1 },
        { name: 'ytdm-sync-soon', delayInMinutes: 1 },
    ]);
});

test('irrelevant cookie changes are ignored', async () => {
    const { listeners, calls } = loadBackground({ storage: { serverUrl: SERVER_URL } });
    await listeners['cookies.onChanged'](authCookieChange({ name: 'VISITOR_INFO1_LIVE' }));
    await listeners['cookies.onChanged'](authCookieChange({ domain: '.google.com', name: 'SID' }));

    assert.equal(calls.alarmsCreated.length, 0);
});

test('cookie rotations are ignored while disabled or without a server', async () => {
    for (const storage of [{ serverUrl: SERVER_URL, enabled: false }, {}]) {
        const { listeners, calls } = loadBackground({ storage });
        await listeners['cookies.onChanged'](authCookieChange());

        assert.equal(calls.alarmsCreated.length, 0);
    }
});

test('add-video messages are answered asynchronously with the add result', async () => {
    const { listeners, calls } = loadBackground({
        storage: { serverUrl: SERVER_URL },
        fetchImpl: () => ({ ok: true, status: 200, json: async () => ({ success: true, data: { title: 'A video' } }) }),
    });
    let response;
    const keepChannelOpen = listeners['runtime.onMessage']({ type: 'add-video', videoId: 'dQw4w9WgXcQ' }, {}, (value) => {
        response = value;
    });

    assert.equal(keepChannelOpen, true);
    await settle();
    assert.equal(response.ok, true);
    assert.equal(response.message, 'Added "A video"');
    assert.equal(calls.fetch[0].url, `${SERVER_URL}/api/videos`);
});

test('other messages are left alone', () => {
    const { listeners } = loadBackground({ storage: { serverUrl: SERVER_URL } });

    assert.equal(listeners['runtime.onMessage']({ type: 'something-else' }, {}, () => {}), false);
    assert.equal(listeners['runtime.onMessage'](undefined, {}, () => {}), false);
});

test('toggling the YouTube button does not reschedule syncing', async () => {
    const { listeners, calls } = loadBackground({ storage: { serverUrl: SERVER_URL } });
    listeners['storage.onChanged']({ showYouTubeButton: { newValue: false } }, 'local');
    await settle();

    assert.equal(calls.alarmsCreated.length, 0);
});

test('install and startup (re)build the right-click menus', async () => {
    for (const [listener, arg] of [['runtime.onInstalled', { reason: 'update' }], ['runtime.onStartup', undefined]]) {
        const { listeners, calls } = loadBackground({ storage: { serverUrl: SERVER_URL } });
        await listeners[listener](arg);

        assert.equal(calls.menusRemovedAll, 1, listener);
        assert.deepEqual(calls.menusCreated.map(({ id, contexts }) => ({ id, contexts })), [
            { id: 'ytdm-add-video-link', contexts: ['link'] },
            { id: 'ytdm-add-video-page', contexts: ['page', 'video'] },
        ]);
        assert.deepEqual(calls.menusCreated[0].documentUrlPatterns, ['https://www.youtube.com/*']);
    }
});

const addedVideoFetch = () => ({ ok: true, status: 200, json: async () => ({ success: true, data: { title: 'A video' } }) });

test('the link menu adds the linked video and reports back to the tab', async () => {
    const { listeners, calls } = loadBackground({ storage: { serverUrl: SERVER_URL }, fetchImpl: addedVideoFetch });
    await listeners['contextMenus.onClicked'](
        { menuItemId: 'ytdm-add-video-link', linkUrl: 'https://www.youtube.com/watch?v=dQw4w9WgXcQ&pp=abc', pageUrl: 'https://www.youtube.com/' },
        { id: 7 },
    );

    assert.deepEqual(calls.fetch[0].body, { url: 'https://www.youtube.com/watch?v=dQw4w9WgXcQ' });
    assert.deepEqual(calls.tabMessages, [
        { tabId: 7, message: { type: 'add-video-result', result: { ok: true, alreadyTracked: false, message: 'Added "A video"' } } },
    ]);
});

test('the page menu adds the video being watched', async () => {
    const { listeners, calls } = loadBackground({ storage: { serverUrl: SERVER_URL }, fetchImpl: addedVideoFetch });
    await listeners['contextMenus.onClicked']({ menuItemId: 'ytdm-add-video-page', pageUrl: 'https://www.youtube.com/shorts/oHg5SJYRHA0' }, { id: 3 });

    assert.deepEqual(calls.fetch[0].body, { url: 'https://www.youtube.com/watch?v=oHg5SJYRHA0' });
    assert.equal(calls.tabMessages[0].message.result.ok, true);
});

test('a non-video link reports an error without calling ytdm', async () => {
    const { listeners, calls } = loadBackground({ storage: { serverUrl: SERVER_URL } });
    await listeners['contextMenus.onClicked']({ menuItemId: 'ytdm-add-video-link', linkUrl: 'https://www.youtube.com/watch?v=nope' }, { id: 7 });

    assert.equal(calls.fetch.length, 0);
    assert.equal(calls.tabMessages[0].message.result.ok, false);
    assert.match(calls.tabMessages[0].message.result.message, /isn't a YouTube video link/);
});

test('other menu items are ignored, and an unreachable tab does not throw', async () => {
    const ignored = loadBackground({ storage: { serverUrl: SERVER_URL } });
    await ignored.listeners['contextMenus.onClicked']({ menuItemId: 'someone-else' }, { id: 7 });
    assert.equal(ignored.calls.fetch.length, 0);
    assert.equal(ignored.calls.tabMessages.length, 0);

    const closedTab = loadBackground({
        storage: { serverUrl: SERVER_URL },
        fetchImpl: addedVideoFetch,
        tabMessageImpl: () => {
            throw new Error('Could not establish connection. Receiving end does not exist.');
        },
    });
    await closedTab.listeners['contextMenus.onClicked']({ menuItemId: 'ytdm-add-video-link', linkUrl: 'https://youtu.be/dQw4w9WgXcQ' }, { id: 9 });
    assert.equal(closedTab.calls.fetch.length, 1);
});

test('a Patreon session change syncs only when Patreon is enabled', async () => {
    for (const [syncPatreon, alarms] of [[true, 1], [false, 0]]) {
        const { listeners, calls } = loadBackground({ storage: { serverUrl: SERVER_URL, syncPatreon } });
        await listeners['cookies.onChanged'](authCookieChange({ domain: '.patreon.com', name: 'session_id' }));
        await listeners['cookies.onChanged'](authCookieChange({ domain: '.patreon.com', name: 'a_csrf' }));

        assert.equal(calls.alarmsCreated.length, alarms);
    }
});
