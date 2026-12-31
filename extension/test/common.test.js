const assert = require('node:assert/strict');
const { test } = require('node:test');

const { PATREON_COOKIES, SIGNED_IN_COOKIES, loadScripts, okResponse } = require('./harness');

const loadCommon = (options) => loadScripts(['common.js'], options);

test('toNetscape writes yt-dlp compatible lines', () => {
    const { run } = loadCommon();
    const lines = run('toNetscape')(SIGNED_IN_COOKIES).split('\n');

    assert.equal(lines[0], '# Netscape HTTP Cookie File');
    assert.ok(lines.includes('#HttpOnly_.youtube.com\tTRUE\t/\tTRUE\t1800000000\tSID\tsid-value'));
    assert.ok(lines.includes('www.youtube.com\tFALSE\t/\tFALSE\t0\tPREF\tf6=40000000'));
});

test('toNetscape adds the leading dot a domain cookie needs', () => {
    const { run } = loadCommon();
    const text = run('toNetscape')([{ domain: 'youtube.com', hostOnly: false, path: '/', secure: true, httpOnly: false, session: true, name: 'A', value: 'b' }]);

    assert.ok(text.includes('.youtube.com\tTRUE\t/\tTRUE\t0\tA\tb\n'));
});

test('normalizeServerUrl reduces input to an origin', () => {
    const { run } = loadCommon();
    const normalize = run('normalizeServerUrl');

    assert.equal(normalize(' nas.local:8080 '), 'http://nas.local:8080');
    assert.equal(normalize('https://10.0.0.5:9000/some/page?x=1'), 'https://10.0.0.5:9000');
    assert.throws(() => normalize('ftp://nas.local'));
    assert.throws(() => normalize('not a url'));
});

test('serverOriginPattern drops the port', () => {
    const { run } = loadCommon();

    assert.equal(run('serverOriginPattern')('http://192.168.1.10:8080'), 'http://192.168.1.10/*');
});

test('syncCookies pushes cookies with the browser as source', async () => {
    const { run, storage, calls } = loadCommon({ storage: { serverUrl: 'http://nas.local:8080' } });
    const lastSync = await run('syncCookies')();

    assert.equal(lastSync.ok, true);
    assert.equal(calls.fetch.length, 1);
    assert.equal(calls.fetch[0].url, 'http://nas.local:8080/api/cookies');
    assert.equal(calls.fetch[0].body.source, 'Firefox extension');
    assert.ok(calls.fetch[0].body.cookie_text.includes('\tSID\tsid-value'));
    assert.match(storage.lastPushedHash, /^[0-9a-f]{64}$/);
});

test('syncCookies only pushes when the cookies change', async () => {
    const cookies = SIGNED_IN_COOKIES.map((cookie) => ({ ...cookie }));
    const { run, storage, calls } = loadCommon({ cookies, storage: { serverUrl: 'http://nas.local:8080' } });
    await run('syncCookies')();
    const pushedAt = storage.lastPushedAt;

    const unchanged = await run('syncCookies')();
    assert.equal(unchanged.ok, true);
    assert.match(unchanged.message, /unchanged/);
    assert.equal(calls.fetch.length, 1);
    assert.equal(storage.lastPushedAt, pushedAt);

    cookies[0].value = 'rotated-sid';
    await run('syncCookies')();
    assert.equal(calls.fetch.length, 2);
    assert.ok(calls.fetch[1].body.cookie_text.includes('\tSID\trotated-sid'));
});

test('syncCookies force pushes unchanged cookies', async () => {
    const { run, calls } = loadCommon({ storage: { serverUrl: 'http://nas.local:8080' } });
    await run('syncCookies')();
    await run('syncCookies')({ force: true });

    assert.equal(calls.fetch.length, 2);
});

test('syncCookies treats a new server as a change', async () => {
    const { run, storage, calls } = loadCommon({ storage: { serverUrl: 'http://nas.local:8080' } });
    await run('syncCookies')();
    storage.serverUrl = 'http://10.0.0.5:8080';
    await run('syncCookies')();

    assert.equal(calls.fetch.length, 2);
    assert.equal(calls.fetch[1].url, 'http://10.0.0.5:8080/api/cookies');
});

test('syncCookies retries after a failed push', async () => {
    let fail = true;
    const { run, calls } = loadCommon({
        storage: { serverUrl: 'http://nas.local:8080' },
        fetchImpl: () => (fail ? { ok: false, status: 500, json: async () => ({ success: false, message: 'boom' }) } : { ok: true, json: async () => ({ success: true }) }),
    });
    assert.equal((await run('syncCookies')()).ok, false);

    fail = false;
    assert.equal((await run('syncCookies')()).ok, true);
    assert.equal(calls.fetch.length, 2);
});

test('syncCookies leaves the server alone when signed out', async () => {
    const { run, calls } = loadCommon({ storage: { serverUrl: 'http://nas.local:8080' }, cookies: [SIGNED_IN_COOKIES[1]] });
    const lastSync = await run('syncCookies')();

    assert.equal(lastSync.ok, false);
    assert.match(lastSync.message, /Not signed in/);
    assert.equal(calls.fetch.length, 0);
});

test('syncCookies reports missing server access without pushing', async () => {
    const { run, calls } = loadCommon({ storage: { serverUrl: 'http://nas.local:8080' }, hasServerAccess: false });
    const lastSync = await run('syncCookies')();

    assert.equal(lastSync.ok, false);
    assert.match(lastSync.message, /hasn't been granted/);
    assert.equal(calls.fetch.length, 0);
});

test('syncCookies records server and network failures', async () => {
    const rejected = loadCommon({
        storage: { serverUrl: 'http://nas.local:8080' },
        fetchImpl: () => ({ ok: false, status: 400, json: async () => ({ success: false, message: 'Invalid request' }) }),
    });
    assert.match((await rejected.run('syncCookies')()).message, /Server rejected the cookies: Invalid request/);
    assert.equal(rejected.storage.lastPushedHash, undefined);

    const unreachable = loadCommon({
        storage: { serverUrl: 'http://nas.local:8080' },
        fetchImpl: () => {
            throw new TypeError('Failed to fetch');
        },
    });
    assert.equal((await unreachable.run('syncCookies')()).message, 'Could not reach http://nas.local:8080');
});

test('syncCookies needs a configured server', async () => {
    const { run, calls } = loadCommon();
    const lastSync = await run('syncCookies')();

    assert.equal(lastSync.ok, false);
    assert.equal(lastSync.message, 'No ytdm server configured');
    assert.equal(calls.fetch.length, 0);
});

test('toNetscape writes only the header for no cookies', () => {
    const { run } = loadCommon();

    assert.equal(run('toNetscape')([]), '# Netscape HTTP Cookie File\n# Synced by the ytdm Cookie Sync extension\n\n');
});

test('SOURCE names the browser', () => {
    assert.equal(loadCommon().run('SOURCE'), 'Firefox extension');
    assert.equal(loadCommon({ userAgent: 'Mozilla/5.0 Chrome/130.0' }).run('SOURCE'), 'Chrome extension');
});

test('getSiteCookies retries with firstPartyDomain under first-party isolation', async () => {
    const queries = [];
    const { run } = loadCommon({
        getAllImpl: async (query) => {
            queries.push(query);
            if (!('firstPartyDomain' in query)) {
                throw new Error('First-Party Isolation is enabled, but the required \'firstPartyDomain\' attribute was not set.');
            }

            return SIGNED_IN_COOKIES;
        },
    });

    assert.equal((await run('getSiteCookies')('youtube.com')).length, 2);
    assert.equal(queries.length, 2);
    assert.equal(queries[0].domain, 'youtube.com');
    assert.equal(queries[1].firstPartyDomain, null);
});

test('getSiteCookies rethrows unrelated errors', async () => {
    const { run } = loadCommon({
        getAllImpl: async () => {
            throw new Error('cookie store exploded');
        },
    });

    await assert.rejects(run('getSiteCookies')('youtube.com'), /cookie store exploded/);
});

test('syncCookies records cookie read failures', async () => {
    const { run, calls } = loadCommon({
        storage: { serverUrl: 'http://nas.local:8080' },
        getAllImpl: async () => {
            throw new Error('cookie store exploded');
        },
    });
    const lastSync = await run('syncCookies')();

    assert.equal(lastSync.ok, false);
    assert.equal(lastSync.message, 'cookie store exploded');
    assert.equal(calls.fetch.length, 0);
});

test('syncCookies reports a non-JSON response as a failure', async () => {
    const { run, storage } = loadCommon({
        storage: { serverUrl: 'http://nas.local:8080' },
        fetchImpl: () => ({
            ok: true,
            status: 200,
            json: async () => {
                throw new SyntaxError('Unexpected token < in JSON');
            },
        }),
    });

    assert.equal((await run('syncCookies')()).ok, false);
    assert.equal(storage.lastPushedHash, undefined);
});

test('recordSync stores the outcome and flags failures on the badge', async () => {
    const { run, storage, calls } = loadCommon();

    const failed = await run('recordSync')(false, 'nope');
    assert.deepEqual(storage.lastSync, failed);
    assert.equal(failed.message, 'nope');
    assert.equal(typeof failed.at, 'number');
    await run('recordSync')(true, 'yay');

    assert.deepEqual(calls.badgeTexts, ['!', '']);
});

test('describeSync summarizes the last sync', () => {
    const { run } = loadCommon();
    const describe = run('describeSync');

    assert.equal(describe(undefined), 'Not synced yet');
    assert.match(describe({ at: Date.now(), ok: true, message: 'Pushed 2 cookies' }), /^OK · .+ · Pushed 2 cookies$/);
    assert.match(describe({ at: Date.now(), ok: false, message: 'boom' }), /^Failed · .+ · boom$/);
});

test('getSettings fills in defaults', async () => {
    const { run } = loadCommon({ storage: { serverUrl: 'http://nas.local:8080' } });

    assert.deepEqual({ ...(await run('getSettings')()) }, { serverUrl: 'http://nas.local:8080', intervalMinutes: 30, enabled: true, syncPatreon: false, showYouTubeButton: true });
});

const addVideoJson = (status, body) => () => ({ ok: status < 400, status, json: async () => body });

test('addVideo posts a canonical watch URL and reports the title', async () => {
    const { run, calls } = loadCommon({
        storage: { serverUrl: 'http://nas.local:8080' },
        fetchImpl: addVideoJson(200, { success: true, data: { id: 'dQw4w9WgXcQ', title: 'A video' } }),
    });
    const result = await run('addVideo')('dQw4w9WgXcQ');

    assert.deepEqual({ ...result }, { ok: true, alreadyTracked: false, message: 'Added "A video"' });
    assert.deepEqual(calls.fetch, [
        { url: 'http://nas.local:8080/api/videos', method: 'POST', body: { url: 'https://www.youtube.com/watch?v=dQw4w9WgXcQ' } },
    ]);
});

test('addVideo passes through already-tracked and channel messages', async () => {
    const already = loadCommon({
        storage: { serverUrl: 'http://nas.local:8080' },
        fetchImpl: addVideoJson(200, { success: true, data: { video_id: 'dQw4w9WgXcQ', already_tracked: true, message: 'Video is already being tracked' } }),
    });
    assert.deepEqual({ ...(await already.run('addVideo')('dQw4w9WgXcQ')) }, { ok: true, alreadyTracked: true, message: 'Video is already being tracked' });

    const underChannel = loadCommon({
        storage: { serverUrl: 'http://nas.local:8080' },
        fetchImpl: addVideoJson(200, { success: true, data: { video_id: 'dQw4w9WgXcQ', channel_id: 'UCx', message: 'Video added under existing channel' } }),
    });
    assert.deepEqual({ ...(await underChannel.run('addVideo')('dQw4w9WgXcQ')) }, { ok: true, alreadyTracked: false, message: 'Video added under existing channel' });
});

test('addVideo reports failures without throwing', async () => {
    const cases = [
        [{ storage: { serverUrl: 'http://nas.local:8080' } }, 'not-an-id', /isn't a YouTube video ID/],
        [{}, 'dQw4w9WgXcQ', /No ytdm server configured/],
        [{ storage: { serverUrl: 'http://nas.local:8080' }, hasServerAccess: false }, 'dQw4w9WgXcQ', /hasn't been granted/],
        [
            { storage: { serverUrl: 'http://nas.local:8080' }, fetchImpl: addVideoJson(400, { success: false, message: 'Failed to fetch video info: private' }) },
            'dQw4w9WgXcQ',
            /ytdm couldn't add the video: Failed to fetch video info: private/,
        ],
        [
            {
                storage: { serverUrl: 'http://nas.local:8080' },
                fetchImpl: () => {
                    throw new TypeError('Failed to fetch');
                },
            },
            'dQw4w9WgXcQ',
            /Could not reach http:\/\/nas\.local:8080/,
        ],
    ];
    for (const [options, videoId, message] of cases) {
        const { run, calls } = loadCommon(options);
        const result = await run('addVideo')(videoId);

        assert.equal(result.ok, false, String(message));
        assert.match(result.message, message);
        if (!options.fetchImpl) {
            assert.equal(calls.fetch.length, 0, String(message));
        }
    }
});

test('videoIdFromUrl understands watch, Shorts, youtu.be, and relative links', () => {
    const { run } = loadCommon();
    const videoIdFromUrl = run('videoIdFromUrl');

    for (const [url, expected] of [
        ['https://www.youtube.com/watch?v=dQw4w9WgXcQ', 'dQw4w9WgXcQ'],
        ['https://www.youtube.com/watch?v=dQw4w9WgXcQ&list=PL123&t=42s', 'dQw4w9WgXcQ'],
        ['https://m.youtube.com/watch?v=dQw4w9WgXcQ', 'dQw4w9WgXcQ'],
        ['https://youtube.com/shorts/dQw4w9WgXcQ', 'dQw4w9WgXcQ'],
        ['https://youtu.be/dQw4w9WgXcQ?si=abc', 'dQw4w9WgXcQ'],
        ['/watch?v=dQw4w9WgXcQ&pp=xyz', 'dQw4w9WgXcQ'],
        ['/shorts/dQw4w9WgXcQ', 'dQw4w9WgXcQ'],
        ['https://www.youtube.com/', null],
        ['https://www.youtube.com/@somechannel', null],
        ['https://www.youtube.com/watch?v=short', null],
        ['https://example.com/watch?v=dQw4w9WgXcQ', null],
        ['http://[broken', null],
    ]) {
        assert.equal(videoIdFromUrl(url), expected, url);
    }
});

const siteCookies = async ({ domain }) => (domain === 'patreon.com' ? PATREON_COOKIES : SIGNED_IN_COOKIES);
const patreonServerFetch = (url) => (url.endsWith('/api/ping')
    ? { ok: true, status: 200, json: async () => ({ success: true, data: { app: 'ytdm', cookie_sites: ['youtube', 'patreon'] } }) }
    : okResponse());
const pushes = (calls) => calls.fetch.filter(({ url }) => url.endsWith('/api/cookies'));

test('Patreon cookies are pushed separately, and only when enabled', async () => {
    const options = () => ({ hasPatreonAccess: true, getAllImpl: siteCookies, fetchImpl: patreonServerFetch });
    const off = loadCommon({ ...options(), storage: { serverUrl: 'http://nas.local:8080' } });
    await off.run('syncCookies')();
    assert.equal(pushes(off.calls).length, 1);

    const on = loadCommon({ ...options(), storage: { serverUrl: 'http://nas.local:8080', syncPatreon: true } });
    const lastSync = await on.run('syncCookies')();
    assert.equal(lastSync.ok, true);
    assert.match(lastSync.message, /^YouTube: Pushed 2 cookies .+ · Patreon: Pushed 1 cookies /);
    const [youtube, patreon] = pushes(on.calls).map(({ body }) => body.cookie_text);
    assert.ok(youtube.includes('sid-value') && !youtube.includes('patreon.com'));
    assert.ok(patreon.includes('patreon-session') && !patreon.includes('youtube.com'));

    await on.run('syncCookies')();
    assert.equal(pushes(on.calls).length, 2);
});

test('Patreon cookies are not pushed to a server that would mix them up with YouTube', async () => {
    const { run, calls } = loadCommon({
        storage: { serverUrl: 'http://nas.local:8080', syncPatreon: true },
        hasPatreonAccess: true,
        getAllImpl: siteCookies,
    });
    const lastSync = await run('syncCookies')();

    assert.equal(lastSync.ok, false);
    assert.match(lastSync.message, /YouTube: Pushed .+ · Patreon: This ytdm server is too old/);
    assert.equal(pushes(calls).length, 1);
});

test('a Patreon problem does not stop the YouTube push', async () => {
    const signedOut = loadCommon({
        storage: { serverUrl: 'http://nas.local:8080', syncPatreon: true },
        hasPatreonAccess: true,
        getAllImpl: async ({ domain }) => (domain === 'patreon.com' ? [] : SIGNED_IN_COOKIES),
        fetchImpl: patreonServerFetch,
    });
    assert.match((await signedOut.run('syncCookies')()).message, /Patreon: Not signed in to Patreon/);
    assert.equal(pushes(signedOut.calls).length, 1);

    const noAccess = loadCommon({ storage: { serverUrl: 'http://nas.local:8080', syncPatreon: true }, getAllImpl: siteCookies });
    assert.match((await noAccess.run('syncCookies')()).message, /Patreon: Access to patreon.com hasn't been granted/);
});
