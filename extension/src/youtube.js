// Content script for youtube.com. Adds:
// - an "Add to ytdm" button on video pages, next to Subscribe on watch pages, floating in
//   the corner on Shorts or when YouTube's layout lacks the expected spot;
// - a small "+" button on every video thumbnail (feeds, search, channel pages, sidebar),
//   shown on hover, so videos can be added without opening them;
// - a toast for results of the right-click "Add to ytdm" menu (run by the background).
// YouTube is a single-page app that also recycles thumbnail elements for new videos, so
// everything is kept in sync from a DOM observer and video IDs are read at click time.

const BUTTON_ID = 'ytdm-add-video';
const OWNER_SELECTOR = 'ytd-watch-metadata #owner';
// Links that wrap a thumbnail image; title links have no <img> and are skipped.
const THUMBNAIL_SELECTOR = 'a[href*="/watch?v="]:not([data-ytdm-thumb]), a[href*="/shorts/"]:not([data-ytdm-thumb])';
const THUMBNAIL_BUTTON_SELECTOR = '.ytdm-thumb-add';
// The player YouTube moves over a thumbnail while the mouse is on it.
const PREVIEW_SELECTOR = 'ytd-video-preview';
// Feeds re-render constantly (and the watch page on every playback tick), so thumbnail
// scans are batched rather than run per mutation.
const THUMBNAIL_SCAN_DELAY_MS = 300;
const TOAST_MS = 4000;

const LABELS = {
    page: { idle: 'Add to ytdm', busy: 'Adding…', added: 'Added to ytdm', already: 'Already in ytdm', error: 'Add to ytdm failed, retry' },
    thumb: { idle: '+', busy: '…', added: '✓', already: '✓', error: '!' },
};

let showButtons = false;
let pageButton = null;
let pageVideoId = null;
let renderQueued = false;
let scanQueued = false;
// What the "+" of each video shows, by video ID; videos not in here haven't been added.
const thumbnailStates = new Map();
const IDLE_THUMBNAIL = { state: 'idle', label: 'idle', title: 'Add to ytdm' };
let pressedThumbnailButton = false;
let toast = null;
let toastTimer = null;

// state drives the styling (idle, busy, done, error); title is the hover text.
const setButtonState = (button, state, label, title) => {
    button.dataset.state = state;
    button.textContent = label;
    button.title = title;
    button.disabled = state === 'busy';
};

const setIdle = (button, labels) => setButtonState(button, 'idle', labels.idle, 'Add to ytdm');

const requestAdd = async (videoId) => {
    try {
        return await ext.runtime.sendMessage({ type: 'add-video', videoId });
    } catch (err) {
        // Happens when the extension was reloaded/updated under an open YouTube tab.
        console.error('ytdm: could not reach the extension background', err);

        return { ok: false, message: 'The extension was updated; reload this page' };
    }
};

// isCurrent reports whether the button is still for the same video once the add returns;
// the user may have navigated in the meantime.
const addFromButton = async (button, labels, videoId, isCurrent) => {
    setButtonState(button, 'busy', labels.busy, 'Adding to ytdm…');
    const result = await requestAdd(videoId);
    if (!isCurrent()) {
        return;
    }
    if (!result.ok) {
        setButtonState(button, 'error', labels.error, result.message);
        return;
    }

    setButtonState(button, 'done', result.alreadyTracked ? labels.already : labels.added, result.alreadyTracked ? 'Already in ytdm' : result.message);
};

const createPageButton = () => {
    const button = document.createElement('button');
    button.id = BUTTON_ID;
    button.type = 'button';
    button.className = 'ytdm-add-video';
    button.addEventListener('click', () => {
        const videoId = pageVideoId;
        addFromButton(button, LABELS.page, videoId, () => videoId === pageVideoId);
    });

    return button;
};

const renderPageButton = () => {
    const videoId = showButtons ? videoIdFromUrl(window.location.href) : null;
    if (!videoId) {
        pageButton?.remove();
        return;
    }

    pageButton ??= createPageButton();
    if (videoId !== pageVideoId) {
        pageVideoId = videoId;
        setIdle(pageButton, LABELS.page);
    }

    const owner = window.location.pathname === '/watch' ? document.querySelector(OWNER_SELECTOR) : null;
    const parent = owner ?? document.body;
    pageButton.classList.toggle('ytdm-floating', !owner);
    if (pageButton.parentElement !== parent) {
        parent.append(pageButton);
    }
};

// Brings a thumbnail's button in line with the video it's showing now: YouTube recycles
// thumbnails for other videos, and its hover preview is a second thumbnail of the same one.
// Only touches the page when something changed, since every change triggers another scan.
const paintThumbnailButton = (button) => {
    const videoId = videoIdFromUrl(button.parentElement.href) ?? '';
    const shown = thumbnailStates.get(videoId) ?? IDLE_THUMBNAIL;
    if (button.dataset.videoId === videoId && button.title === shown.title && button.dataset.state === shown.state) {
        return;
    }

    button.dataset.videoId = videoId;
    button.dataset.state = shown.state;
    button.textContent = LABELS.thumb[shown.label];
    button.title = shown.title;
};

const setThumbnailState = (videoId, state, label, title) => {
    thumbnailStates.set(videoId, { state, label, title });
    document.querySelectorAll(THUMBNAIL_BUTTON_SELECTOR).forEach(paintThumbnailButton);
};

const addFromThumbnail = async (button) => {
    const videoId = videoIdFromUrl(button.parentElement?.href ?? '');
    if (!videoId || thumbnailStates.get(videoId)?.state === 'busy') {
        return;
    }

    setThumbnailState(videoId, 'busy', 'busy', 'Adding to ytdm…');
    const result = await requestAdd(videoId);
    if (!result.ok) {
        setThumbnailState(videoId, 'error', 'error', result.message);
        return;
    }

    setThumbnailState(videoId, 'done', result.alreadyTracked ? 'already' : 'added', result.alreadyTracked ? 'Already in ytdm' : result.message);
};

const addThumbnailButton = (link) => {
    const button = document.createElement('button');
    button.type = 'button';
    button.className = 'ytdm-thumb-add';
    link.dataset.ytdmThumb = '';
    link.append(button);
    paintThumbnailButton(button);
    link.addEventListener('mouseenter', () => paintThumbnailButton(button));
};

// Finds the "+" a mouse event is meant for. YouTube lays its hover preview over the
// thumbnail, covering the "+" until the preview has one of its own, so the "+" that was
// under the pointer still counts then.
const thumbnailButtonAt = (event) => {
    const target = event.target?.closest?.(THUMBNAIL_BUTTON_SELECTOR);
    if (target) {
        return target;
    }

    const preview = event.target?.closest?.(PREVIEW_SELECTOR);
    if (!preview || preview.querySelector(THUMBNAIL_BUTTON_SELECTOR)) {
        return null;
    }

    return document.elementsFromPoint(event.clientX, event.clientY).find((element) => element.matches(THUMBNAIL_BUTTON_SELECTOR)) ?? null;
};

// Handled on the window, before anything of YouTube's sees the event: the "+" sits inside
// links and players that react to every part of a click by opening the video.
const handlePress = (event) => {
    if (event.type === 'pointerdown') {
        pressedThumbnailButton = false;
    }
    const button = showButtons ? thumbnailButtonAt(event) : null;
    if (event.type === 'pointerdown') {
        pressedThumbnailButton = Boolean(button);
    }
    // The preview can appear or vanish between pressing and releasing the mouse button.
    // Keyboard clicks (detail 0) don't start with a press.
    const fromKeyboard = event.type === 'click' && event.detail === 0;
    if (!button && (!pressedThumbnailButton || fromKeyboard)) {
        return;
    }

    event.stopImmediatePropagation();
    if (['mousedown', 'click', 'auxclick'].includes(event.type)) {
        event.preventDefault();
    }
    if (event.type === 'click' && button) {
        addFromThumbnail(button);
    }
};

const scanThumbnails = () => {
    scanQueued = false;
    if (!showButtons) {
        return;
    }

    for (const link of document.querySelectorAll(THUMBNAIL_SELECTOR)) {
        if (link.querySelector('img') && videoIdFromUrl(link.href)) {
            addThumbnailButton(link);
        }
    }
    document.querySelectorAll(THUMBNAIL_BUTTON_SELECTOR).forEach(paintThumbnailButton);
};

const removeThumbnailButtons = () => {
    for (const button of document.querySelectorAll(THUMBNAIL_BUTTON_SELECTOR)) {
        delete button.parentElement.dataset.ytdmThumb;
        button.remove();
    }
};

const render = () => {
    renderQueued = false;
    renderPageButton();
};

const queueRender = () => {
    if (!renderQueued) {
        renderQueued = true;
        requestAnimationFrame(render);
    }
    if (!scanQueued) {
        scanQueued = true;
        setTimeout(scanThumbnails, THUMBNAIL_SCAN_DELAY_MS);
    }
};

const showToast = (result) => {
    toast ??= document.createElement('div');
    toast.className = 'ytdm-toast';
    toast.dataset.state = result.ok ? 'done' : 'error';
    toast.textContent = result.ok ? `ytdm: ${result.alreadyTracked ? 'Already in ytdm' : result.message}` : `ytdm: ${result.message}`;
    if (toast.parentElement !== document.body) {
        document.body.append(toast);
    }

    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => toast.remove(), TOAST_MS);
};

const loadSettings = async () => {
    const { serverUrl, showYouTubeButton } = await getSettings();
    showButtons = Boolean(serverUrl) && showYouTubeButton;
    if (!showButtons) {
        removeThumbnailButtons();
    }
    queueRender();
};

ext.storage.onChanged.addListener((changes, area) => {
    if (area === 'local' && (changes.serverUrl || changes.showYouTubeButton)) {
        loadSettings();
    }
});
ext.runtime.onMessage.addListener((message) => {
    if (message?.type === 'add-video-result') {
        showToast(message.result);
    }
});
document.addEventListener('yt-navigate-finish', queueRender);
for (const type of ['pointerdown', 'mousedown', 'pointerup', 'mouseup', 'click', 'auxclick', 'dblclick']) {
    window.addEventListener(type, handlePress, true);
}
new MutationObserver(queueRender).observe(document.body, { childList: true, subtree: true });

loadSettings();
