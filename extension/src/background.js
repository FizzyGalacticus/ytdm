// Chrome runs this as a service worker; Firefox loads common.js ahead of it via the manifest.
if (typeof importScripts === 'function') {
    importScripts('common.js');
}

// Settings that affect the sync schedule (showYouTubeButton only matters to the page script).
const SCHEDULE_KEYS = ['serverUrl', 'intervalMinutes', 'enabled'];
const LINK_MENU_ID = 'ytdm-add-video-link';
const PAGE_MENU_ID = 'ytdm-add-video-page';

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

// Right-click "Add to ytdm" on video links anywhere on YouTube, and on the page itself on
// watch/Shorts pages. It works however YouTube lays out its thumbnails, unlike the page
// script's buttons. Menus persist, but are rebuilt on startup in case a browser drops them.
const createMenus = async () => {
    try {
        await ext.contextMenus.removeAll();
        ext.contextMenus.create({
            id: LINK_MENU_ID,
            title: 'Add to ytdm',
            contexts: ['link'],
            documentUrlPatterns: ['https://www.youtube.com/*'],
            targetUrlPatterns: ['*://*.youtube.com/watch*', '*://*.youtube.com/shorts/*', '*://youtu.be/*'],
        });
        ext.contextMenus.create({
            id: PAGE_MENU_ID,
            title: 'Add this video to ytdm',
            contexts: ['page', 'video'],
            documentUrlPatterns: ['https://www.youtube.com/watch*', 'https://www.youtube.com/shorts/*'],
        });
    } catch (err) {
        console.error('ytdm: failed to create the context menus', err);
    }
};

ext.runtime.onStartup.addListener(async () => {
    await Promise.all([scheduleSyncLogged(), createMenus()]);
});

ext.runtime.onInstalled.addListener(async ({ reason }) => {
    await Promise.all([scheduleSyncLogged(), createMenus()]);
    if (reason === 'install') {
        await ext.runtime.openOptionsPage();
    }
});

ext.storage.onChanged.addListener((changes, area) => {
    if (area === 'local' && SCHEDULE_KEYS.some((key) => key in changes)) {
        scheduleSyncLogged();
    }
});

ext.alarms.onAlarm.addListener(({ name }) => {
    if ([SYNC_ALARM, SYNC_SOON_ALARM].includes(name)) {
        return syncCookies();
    }
});

// The YouTube page script can't reach a plain-http LAN server itself (mixed content, and
// content scripts don't get the extension's host access in Chrome), so it asks here.
ext.runtime.onMessage.addListener((message, sender, sendResponse) => {
    if (message?.type !== 'add-video') {
        return false;
    }

    (async () => sendResponse(await addVideo(message.videoId)))();

    return true;
});

// The result is shown as a toast by the page script in the tab the menu was used in.
ext.contextMenus.onClicked.addListener(async (info, tab) => {
    if (![LINK_MENU_ID, PAGE_MENU_ID].includes(info.menuItemId)) {
        return;
    }

    const videoId = videoIdFromUrl(info.menuItemId === LINK_MENU_ID ? info.linkUrl : info.pageUrl);
    const result = videoId ? await addVideo(videoId) : { ok: false, alreadyTracked: false, message: `That isn't a YouTube video link` };
    try {
        await ext.tabs.sendMessage(tab.id, { type: 'add-video-result', result });
    } catch (err) {
        console.error(`ytdm: couldn't show the add result in tab ${tab?.id}`, result, err);
    }
});

// Sites rotate session cookies while you browse, which is what makes a hand-exported
// cookies.txt go stale. Re-creating the alarm on every change debounces bursts of rotations
// into one check a minute after they settle.
ext.cookies.onChanged.addListener(async ({ cookie }) => {
    const site = SITES.find(({ domain, authCookieNames }) => cookie.domain.endsWith(domain) && authCookieNames.includes(cookie.name));
    if (!site) {
        return;
    }

    const settings = await getSettings();
    if (settings.enabled && settings.serverUrl && enabledSites(settings).includes(site)) {
        await ext.alarms.create(SYNC_SOON_ALARM, { delayInMinutes: MIN_INTERVAL_MINUTES });
    }
});
