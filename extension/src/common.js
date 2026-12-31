// Shared by the background script, popup, and options page. Loaded as a classic script so
// the same file works in Firefox's event page, Chrome's service worker (importScripts), and
// plain extension pages.

const ext = globalThis.browser ?? globalThis.chrome;

const SYNC_ALARM = 'ytdm-sync';
const SYNC_SOON_ALARM = 'ytdm-sync-soon';
const MIN_INTERVAL_MINUTES = 1;
const DEFAULT_SETTINGS = { serverUrl: '', intervalMinutes: 30, enabled: true, syncPatreon: false, showYouTubeButton: true };
const YOUTUBE_ORIGINS = ['*://*.youtube.com/*'];
// Firefox refuses to request *:// unless the manifest has it in one pattern, and
// optional_host_permissions lists http and https separately.
const PATREON_ORIGINS = ['http://*.patreon.com/*', 'https://*.patreon.com/*'];
const SOURCE = `${globalThis.navigator?.userAgent.includes('Firefox') ? 'Firefox' : 'Chrome'} extension`;

// Cookies YouTube only sets for a signed-in session. Their presence gates a push (so signing
// out never wipes working cookies on the server) and their rotation triggers an early push.
const AUTH_COOKIE_NAMES = [
    'SID',
    'HSID',
    'SSID',
    'APISID',
    'SAPISID',
    'LOGIN_INFO',
    '__Secure-1PSID',
    '__Secure-3PSID',
    '__Secure-1PAPISID',
    '__Secure-3PAPISID',
    '__Secure-1PSIDTS',
    '__Secure-3PSIDTS',
];

// Sites whose cookies are synced. authCookieNames play the same role as for YouTube above.
// YouTube keeps the storage keys it had before other sites were supported.
const SITES = [
    {
        key: 'youtube',
        label: 'YouTube',
        domain: 'youtube.com',
        origins: YOUTUBE_ORIGINS,
        authCookieNames: AUTH_COOKIE_NAMES,
        hashKey: 'lastPushedHash',
        pushedAtKey: 'lastPushedAt',
    },
    {
        key: 'patreon',
        label: 'Patreon',
        domain: 'patreon.com',
        origins: PATREON_ORIGINS,
        authCookieNames: ['session_id'],
        hashKey: 'lastPushedHashPatreon',
        pushedAtKey: 'lastPushedAtPatreon',
    },
];

const enabledSites = ({ syncPatreon }) => SITES.filter(({ key }) => key === 'youtube' || syncPatreon);

const VIDEO_ID_PATTERN = /^[\w-]{11}$/;

// Pulls the video ID out of a watch, Shorts, or youtu.be link (relative links resolve
// against youtube.com, as they do on its pages). Null for anything else.
const videoIdFromUrl = (value) => {
    let url;
    try {
        url = new URL(value, 'https://www.youtube.com');
    } catch (err) {
        console.debug(`ytdm: not a URL: ${value}`, err.message);

        return null;
    }

    const host = url.hostname.replace(/^(www|m)\./, '');
    let videoId = null;
    if (host === 'youtu.be') {
        videoId = url.pathname.slice(1);
    } else if (host === 'youtube.com') {
        videoId = url.pathname === '/watch' ? url.searchParams.get('v') : url.pathname.match(/^\/shorts\/([^/]+)/)?.[1];
    }

    return videoId && VIDEO_ID_PATTERN.test(videoId) ? videoId : null;
};

const getSettings = () => ext.storage.local.get(DEFAULT_SETTINGS);

// Accepts "nas.local:8080", "http://10.0.0.5:8080/some/page", etc. and returns the bare origin.
const normalizeServerUrl = (input) => {
    const trimmed = input.trim();
    const url = new URL(/^[a-z][a-z0-9+.-]*:\/\//i.test(trimmed) ? trimmed : `http://${trimmed}`);
    if (!['http:', 'https:'].includes(url.protocol)) {
        throw new Error(`Unsupported protocol ${url.protocol}`);
    }

    return url.origin;
};

// Match patterns can't carry a port, so this grants every port on the server's host.
const serverOriginPattern = (serverUrl) => {
    const { protocol, hostname } = new URL(serverUrl);

    return `${protocol}//${hostname}/*`;
};

const toNetscape = (cookies) => {
    let text = '# Netscape HTTP Cookie File\n# Synced by the ytdm Cookie Sync extension\n\n';
    for (const cookie of cookies) {
        // yt-dlp rejects a line whose subdomain flag disagrees with the domain's leading dot.
        const domain = cookie.hostOnly || cookie.domain.startsWith('.') ? cookie.domain : `.${cookie.domain}`;
        const expiry = cookie.session ? 0 : Math.trunc(cookie.expirationDate);

        text += `${cookie.httpOnly ? '#HttpOnly_' : ''}${domain}\t${domain.startsWith('.') ? 'TRUE' : 'FALSE'}\t${cookie.path}\t${cookie.secure ? 'TRUE' : 'FALSE'}\t${expiry}\t${cookie.name}\t${cookie.value}\n`;
    }

    return text;
};

const getSiteCookies = async (domain) => {
    try {
        return await ext.cookies.getAll({ domain });
    } catch (err) {
        // Firefox with first-party isolation refuses getAll without firstPartyDomain (null
        // means any). Chrome rejects the unknown key, so it's only sent on this retry.
        if (!String(err?.message).includes('firstPartyDomain')) {
            throw err;
        }

        return ext.cookies.getAll({ domain, firstPartyDomain: null });
    }
};

const sha256 = async (text) => {
    const digest = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(text));
    let hex = '';
    for (const byte of new Uint8Array(digest)) {
        hex += byte.toString(16).padStart(2, '0');
    }

    return hex;
};

const recordSync = async (ok, message) => {
    const lastSync = { at: Date.now(), ok, message };
    await Promise.all([
        ext.storage.local.set({ lastSync }),
        ext.action.setBadgeText({ text: ok ? '' : '!' }),
        ext.action.setBadgeBackgroundColor({ color: '#d93025' }),
    ]);

    return lastSync;
};

const pushCookies = async (serverUrl, cookieText) => {
    let response;
    try {
        response = await fetch(`${serverUrl}/api/cookies`, {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ cookie_text: cookieText, source: SOURCE }),
        });
    } catch (err) {
        throw new Error(`Could not reach ${serverUrl}`, { cause: err });
    }

    const data = await response.json();
    if (!response.ok || !data.success) {
        throw new Error(`Server rejected the cookies: ${data.message || `HTTP ${response.status}`}`);
    }
};

// A server from before cookies were stored per site would replace its YouTube cookies with
// whatever is pushed, so other sites are only pushed to a server that lists them.
const serverSupportsSite = async (serverUrl, siteKey) => {
    if (siteKey === 'youtube') {
        return true;
    }

    let response;
    try {
        response = await fetch(`${serverUrl}/api/ping`);
    } catch (err) {
        throw new Error(`Could not reach ${serverUrl}`, { cause: err });
    }
    const { data } = await response.json();

    return Boolean(data?.cookie_sites?.includes(siteKey));
};

// Pushes one site's cookies if they differ from its last successful push; the hash covers
// the server URL too, so pointing at a new server counts as a change. Never rejects, so one
// site's failure doesn't stop the others.
const syncSite = async (site, serverUrl, force) => {
    const { key, label, domain, origins, authCookieNames, hashKey, pushedAtKey } = site;
    try {
        if (key !== 'youtube' && !(await ext.permissions.contains({ origins }))) {
            return { ok: false, message: `Access to ${domain} hasn't been granted; save the settings again` };
        }

        const cookies = await getSiteCookies(domain);
        if (!cookies.some((cookie) => authCookieNames.includes(cookie.name))) {
            return { ok: false, message: `Not signed in to ${label}; left the server cookies alone` };
        }

        const cookieText = toNetscape(cookies);
        const [hash, pushed] = await Promise.all([
            sha256(`${serverUrl}\n${cookieText}`),
            ext.storage.local.get([hashKey, pushedAtKey]),
        ]);
        if (!force && hash === pushed[hashKey]) {
            return { ok: true, message: `Cookies unchanged since the last push (${new Date(pushed[pushedAtKey]).toLocaleString()})` };
        }

        if (!(await serverSupportsSite(serverUrl, key))) {
            return { ok: false, message: `This ytdm server is too old for ${label} cookies; update it` };
        }

        await pushCookies(serverUrl, cookieText);
        await ext.storage.local.set({ [hashKey]: hash, [pushedAtKey]: Date.now() });

        return { ok: true, message: `Pushed ${cookies.length} cookies to ${serverUrl}` };
    } catch (err) {
        console.error(`ytdm ${label} cookie sync failed`, err);

        return { ok: false, message: err.message };
    }
};

// Never rejects: the outcome is stored as lastSync (and returned) for the popup/options page.
// Automatic syncs only push cookies that changed. force is for the "Sync now" buttons, e.g.
// to restore cookies someone cleared on the server.
const syncCookies = async ({ force = false } = {}) => {
    try {
        const settings = await getSettings();
        const { serverUrl } = settings;
        if (!serverUrl) {
            return recordSync(false, 'No ytdm server configured');
        }
        if (!(await ext.permissions.contains({ origins: [serverOriginPattern(serverUrl)] }))) {
            return recordSync(false, `Access to ${serverUrl} hasn't been granted; save the server again in settings`);
        }

        const sites = enabledSites(settings);
        const results = [];
        for (const site of sites) {
            results.push(await syncSite(site, serverUrl, force));
        }
        const message = sites.length === 1
            ? results[0].message
            : results.map((result, i) => `${sites[i].label}: ${result.message}`).join(' · ');

        return recordSync(results.every(({ ok }) => ok), message);
    } catch (err) {
        console.error('ytdm cookie sync failed', err);

        return recordSync(false, err.message);
    }
};

// Asks ytdm to download one video as an individual video (ytdm files it under the channel
// instead if that channel is already tracked). Never rejects; resolves to
// { ok, alreadyTracked, message } for the YouTube page button.
const addVideo = async (videoId) => {
    try {
        if (!VIDEO_ID_PATTERN.test(videoId)) {
            throw new Error(`"${videoId}" isn't a YouTube video ID`);
        }

        const { serverUrl } = await getSettings();
        if (!serverUrl) {
            throw new Error('No ytdm server configured; set one in the extension settings');
        }
        if (!(await ext.permissions.contains({ origins: [serverOriginPattern(serverUrl)] }))) {
            throw new Error(`Access to ${serverUrl} hasn't been granted; save the server again in settings`);
        }

        let response;
        try {
            response = await fetch(`${serverUrl}/api/videos`, {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({ url: `https://www.youtube.com/watch?v=${videoId}` }),
            });
        } catch (err) {
            throw new Error(`Could not reach ${serverUrl}`, { cause: err });
        }

        const data = await response.json();
        if (!response.ok || !data.success) {
            throw new Error(`ytdm couldn't add the video: ${data.message || `HTTP ${response.status}`}`);
        }

        const { already_tracked: alreadyTracked = false, message, title } = data.data;

        return { ok: true, alreadyTracked, message: message || `Added "${title}"` };
    } catch (err) {
        console.error(`ytdm: failed to add video ${videoId}`, err);

        return { ok: false, alreadyTracked: false, message: err.message };
    }
};

const describeSync = (lastSync) => {
    if (!lastSync) {
        return 'Not synced yet';
    }

    return `${lastSync.ok ? 'OK' : 'Failed'} · ${new Date(lastSync.at).toLocaleString()} · ${lastSync.message}`;
};
