// Chrome runs this as a service worker; Firefox loads common.js ahead of it via the manifest.
if (typeof importScripts === 'function') {
    importScripts('common.js');
}

const SETTINGS_KEYS = Object.keys(DEFAULT_SETTINGS);

// Alarms don't reliably survive a browser restart, so this runs on startup, on install, and
// whenever settings change. The first sync fires a minute out rather than a full interval.
const scheduleSync = async () => {
    const { enabled, serverUrl, intervalMinutes } = await getSettings();
    await ext.alarms.clear(SYNC_ALARM);
    if (!enabled || !serverUrl) {
        return;
    }

    await ext.alarms.create(SYNC_ALARM, {
        delayInMinutes: MIN_INTERVAL_MINUTES,
        periodInMinutes: Math.max(intervalMinutes, MIN_INTERVAL_MINUTES),
    });
};

const scheduleSyncLogged = async () => {
    try {
        await scheduleSync();
    } catch (err) {
        console.error('ytdm cookie sync: failed to schedule', err);
    }
};

ext.runtime.onStartup.addListener(scheduleSyncLogged);

ext.runtime.onInstalled.addListener(async ({ reason }) => {
    await scheduleSyncLogged();
    if (reason === 'install') {
        await ext.runtime.openOptionsPage();
    }
});

ext.storage.onChanged.addListener((changes, area) => {
    if (area === 'local' && SETTINGS_KEYS.some((key) => key in changes)) {
        scheduleSyncLogged();
    }
});

ext.alarms.onAlarm.addListener(({ name }) => {
    if ([SYNC_ALARM, SYNC_SOON_ALARM].includes(name)) {
        return syncCookies();
    }
});

// YouTube rotates session cookies while you browse, which is what makes a hand-exported
// cookies.txt go stale. Re-creating the alarm on every change debounces bursts of rotations
// into one check a minute after they settle.
ext.cookies.onChanged.addListener(async ({ cookie }) => {
    if (!cookie.domain.endsWith('youtube.com') || !AUTH_COOKIE_NAMES.includes(cookie.name)) {
        return;
    }

    const { enabled, serverUrl } = await getSettings();
    if (enabled && serverUrl) {
        await ext.alarms.create(SYNC_SOON_ALARM, { delayInMinutes: MIN_INTERVAL_MINUTES });
    }
});
