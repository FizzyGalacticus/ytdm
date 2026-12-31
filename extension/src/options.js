// Hostnames a ytdm box is commonly reachable at, probed before the subnet sweep.
const DISCOVERY_HOSTNAMES = ['localhost', '127.0.0.1', 'ytdm', 'ytdm.local', 'ytdm.lan', 'ytdm.home'];
// Default subnets of common home routers, in rough order of popularity.
const DISCOVERY_SUBNETS = ['192.168.1', '192.168.0', '10.0.0', '192.168.2', '10.0.1', '192.168.50', '192.168.86', '192.168.88', '10.1.1', '172.16.0'];
const PROBE_TIMEOUT_MS = 1500;
const PROBE_CONCURRENCY = 64;

const els = {
    youtubeAccess: document.getElementById('youtubeAccess'),
    grantYouTubeBtn: document.getElementById('grantYouTubeBtn'),
    serverUrl: document.getElementById('serverUrl'),
    discoverBtn: document.getElementById('discoverBtn'),
    discoverPort: document.getElementById('discoverPort'),
    discoverSubnet: document.getElementById('discoverSubnet'),
    discovery: document.getElementById('discovery'),
    discoverProgress: document.getElementById('discoverProgress'),
    stopDiscoverBtn: document.getElementById('stopDiscoverBtn'),
    discoverStatus: document.getElementById('discoverStatus'),
    discoverResults: document.getElementById('discoverResults'),
    enabled: document.getElementById('enabled'),
    syncPatreon: document.getElementById('syncPatreon'),
    showYouTubeButton: document.getElementById('showYouTubeButton'),
    intervalMinutes: document.getElementById('intervalMinutes'),
    saveBtn: document.getElementById('saveBtn'),
    saveStatus: document.getElementById('saveStatus'),
    lastSync: document.getElementById('lastSync'),
};

// Read on load because permissions.request has to be the first thing a click handler calls
// (Firefox drops the user-gesture after any await), so there's no time to check it then.
let hasYouTubeAccess = true;
let hasPatreonAccess = false;
let discoveryAbort = null;

const showLastSync = (lastSync) => {
    els.lastSync.textContent = describeSync(lastSync);
    els.lastSync.className = lastSync && !lastSync.ok ? 'error' : 'muted';
};

const save = async () => {
    let serverUrl;
    try {
        serverUrl = normalizeServerUrl(els.serverUrl.value);
    } catch (err) {
        console.warn('ytdm cookie sync: invalid server address', err);
        els.saveStatus.textContent = `"${els.serverUrl.value}" isn't a valid address`;
        return;
    }

    const syncPatreon = els.syncPatreon.checked;
    const needsPatreonAccess = syncPatreon && !hasPatreonAccess;
    let granted;
    try {
        granted = await ext.permissions.request({
            origins: [
                serverOriginPattern(serverUrl),
                ...(hasYouTubeAccess ? [] : YOUTUBE_ORIGINS),
                ...(needsPatreonAccess ? PATREON_ORIGINS : []),
            ],
        });
    } catch (err) {
        console.error('ytdm cookie sync: could not ask for access', err);
        els.saveStatus.textContent = `Not saved: ${err.message}`;
        return;
    }
    if (!granted) {
        els.saveStatus.textContent = needsPatreonAccess
            ? `Access to ${serverUrl} and patreon.com is needed to sync Patreon cookies`
            : `Access to ${serverUrl} is needed to push cookies to it`;
        return;
    }

    // Blank or garbage falls back to the default; anything else (including 0) is clamped.
    const interval = Number(els.intervalMinutes.value);
    const intervalMinutes = els.intervalMinutes.value === '' || Number.isNaN(interval)
        ? DEFAULT_SETTINGS.intervalMinutes
        : Math.max(interval, MIN_INTERVAL_MINUTES);

    hasYouTubeAccess = true;
    hasPatreonAccess ||= syncPatreon;
    els.youtubeAccess.hidden = true;
    els.serverUrl.value = serverUrl;
    els.intervalMinutes.value = intervalMinutes;
    await ext.storage.local.set({
        serverUrl,
        enabled: els.enabled.checked,
        intervalMinutes,
        syncPatreon,
        showYouTubeButton: els.showYouTubeButton.checked,
    });

    els.saveStatus.textContent = 'Saved, syncing…';
    const lastSync = await syncCookies({ force: true });
    els.saveStatus.textContent = lastSync.ok ? 'Saved' : 'Saved, but the sync failed';
    showLastSync(lastSync);
};

const probe = async (origin, signal) => {
    try {
        const response = await fetch(`${origin}/api/ping`, {
            signal: AbortSignal.any([signal, AbortSignal.timeout(PROBE_TIMEOUT_MS)]),
        });
        const { data } = await response.json();

        return data?.app === 'ytdm' ? data : null;
    } catch (err) {
        // Nearly every probe lands here (no host, refused, timed out); debug keeps it quiet.
        console.debug(`ytdm cookie sync: no server at ${origin}`, err.message);

        return null;
    }
};

const addResult = (origin, commit) => {
    const item = document.createElement('li');
    const label = document.createElement('span');
    label.textContent = commit ? `${origin} (${commit})` : origin;
    const useBtn = document.createElement('button');
    useBtn.type = 'button';
    useBtn.textContent = 'Use';
    useBtn.addEventListener('click', () => {
        els.serverUrl.value = origin;
        discoveryAbort?.abort();
        save();
    });
    item.append(label, useBtn);
    els.discoverResults.append(item);
};

const discover = async () => {
    discoveryAbort?.abort();
    const abort = new AbortController();
    discoveryAbort = abort;

    const port = Number(els.discoverPort.value) || 8080;
    const extraSubnet = els.discoverSubnet.value.trim().replace(/\.$/, '');
    const subnets = extraSubnet ? [extraSubnet, ...DISCOVERY_SUBNETS.filter((subnet) => subnet !== extraSubnet)] : DISCOVERY_SUBNETS;
    const hosts = [...DISCOVERY_HOSTNAMES];
    for (const subnet of subnets) {
        for (let i = 1; i < 255; i++) {
            hosts.push(`${subnet}.${i}`);
        }
    }

    els.discovery.hidden = false;
    els.discoverBtn.disabled = true;
    els.stopDiscoverBtn.disabled = false;
    els.discoverResults.replaceChildren();
    els.discoverProgress.max = hosts.length;
    els.discoverProgress.value = 0;
    els.discoverStatus.textContent = `Scanning port ${port}…`;

    let next = 0;
    let found = 0;
    const worker = async () => {
        while (next < hosts.length && !abort.signal.aborted) {
            const origin = `http://${hosts[next++]}:${port}`;
            const data = await probe(origin, abort.signal);
            els.discoverProgress.value++;
            if (data && !abort.signal.aborted) {
                found++;
                addResult(origin, data.app_commit_short);
            }
        }
    };
    await Promise.all(Array.from({ length: PROBE_CONCURRENCY }, worker));

    // A newer scan took over the UI.
    if (discoveryAbort !== abort) {
        return;
    }

    discoveryAbort = null;
    els.discoverBtn.disabled = false;
    els.stopDiscoverBtn.disabled = true;
    if (found === 0) {
        els.discoverStatus.textContent = abort.signal.aborted
            ? 'Stopped.'
            : `No ytdm server found on port ${port}. Check the port or add your subnet under Discovery options, or type the address.`;
        return;
    }
    els.discoverStatus.textContent = `Found ${found} server${found === 1 ? '' : 's'}${abort.signal.aborted ? ' (stopped early)' : ''}.`;
};

const init = async () => {
    const [settings, { lastSync }, youTubeAccess, patreonAccess] = await Promise.all([
        getSettings(),
        ext.storage.local.get('lastSync'),
        ext.permissions.contains({ origins: YOUTUBE_ORIGINS }),
        ext.permissions.contains({ origins: PATREON_ORIGINS }),
    ]);

    hasYouTubeAccess = youTubeAccess;
    hasPatreonAccess = patreonAccess;
    els.youtubeAccess.hidden = youTubeAccess;
    els.serverUrl.value = settings.serverUrl;
    els.enabled.checked = settings.enabled;
    els.syncPatreon.checked = settings.syncPatreon;
    els.showYouTubeButton.checked = settings.showYouTubeButton;
    els.intervalMinutes.value = settings.intervalMinutes;
    showLastSync(lastSync);

    if (!settings.serverUrl) {
        discover();
    }
};

els.saveBtn.addEventListener('click', save);
els.discoverBtn.addEventListener('click', discover);
els.stopDiscoverBtn.addEventListener('click', () => discoveryAbort?.abort());
els.grantYouTubeBtn.addEventListener('click', async () => {
    hasYouTubeAccess = await ext.permissions.request({ origins: YOUTUBE_ORIGINS });
    els.youtubeAccess.hidden = hasYouTubeAccess;
});
ext.storage.onChanged.addListener((changes, area) => {
    if (area === 'local' && changes.lastSync) {
        showLastSync(changes.lastSync.newValue);
    }
});

init();
