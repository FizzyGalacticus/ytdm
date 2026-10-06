const assert = require('node:assert/strict');
const { test } = require('node:test');

const { SERVER_URL, loadScripts, settle } = require('./harness');

const loadBackground = (options) => loadScripts(['common.js', 'background.js'], options);

const authCookieChange = (overrides = {}) => ({ removed: false, cause: 'overwrite', cookie: { domain: '.youtube.com', name: '__Secure-1PSIDTS', ...overrides } });

test('registers its listeners at load', () => {
    const { listeners } = loadBackground();

    for (const name of ['runtime.onStartup', 'runtime.onInstalled', 'storage.onChanged', 'alarms.onAlarm', 'cookies.onChanged']) {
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
