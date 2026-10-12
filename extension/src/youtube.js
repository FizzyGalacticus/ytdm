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

// isCurrent reports whether the button still shows the same video once the add returns;
// the user may have navigated, or YouTube recycled the thumbnail, in the meantime.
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

const addThumbnailButton = (link) => {
    const button = document.createElement('button');
    button.type = 'button';
    button.className = 'ytdm-thumb-add';
    setIdle(button, LABELS.thumb);
    button.addEventListener('click', (event) => {
        // The button sits inside the thumbnail link; don't let the click open the video.
        event.preventDefault();
        event.stopPropagation();
        const videoId = videoIdFromUrl(link.href);
        if (!videoId) {
            return;
        }

        button.dataset.videoId = videoId;
        addFromButton(button, LABELS.thumb, videoId, () => videoIdFromUrl(link.href) === videoId);
    });
    // A recycled thumbnail shows a different video; drop the old video's result.
    link.addEventListener('mouseenter', () => {
        if (button.dataset.videoId && button.dataset.videoId !== videoIdFromUrl(link.href)) {
            delete button.dataset.videoId;
            setIdle(button, LABELS.thumb);
        }
    });
    link.dataset.ytdmThumb = '';
    link.append(button);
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
};

const removeThumbnailButtons = () => {
    for (const button of document.querySelectorAll('.ytdm-thumb-add')) {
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
new MutationObserver(queueRender).observe(document.body, { childList: true, subtree: true });

loadSettings();
