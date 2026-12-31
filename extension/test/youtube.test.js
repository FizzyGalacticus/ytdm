const assert = require('node:assert/strict');
const { test } = require('node:test');

const { SERVER_URL, FakeElement, loadScripts, settle } = require('./harness');

const OWNER_SELECTOR = 'ytd-watch-metadata #owner';
const VIDEO_ID = 'dQw4w9WgXcQ';
const OTHER_VIDEO_ID = 'oHg5SJYRHA0';

const youtubeLocation = (pathAndQuery) => {
    const url = new URL(pathAndQuery, 'https://www.youtube.com');

    return { href: url.href, pathname: url.pathname, search: url.search };
};

// A YouTube page; on watch pages the channel/Subscribe row is rendered unless withOwner
// is false. thumbnails are links (with an <img> unless noImage) the page script can find.
const loadYouTube = async ({ storage = { serverUrl: SERVER_URL }, path = `/watch?v=${VIDEO_ID}`, withOwner = true, ...options } = {}) => {
    const page = loadScripts(['common.js', 'youtube.js'], { storage, location: youtubeLocation(path), ...options });
    page.owner = new FakeElement('div');
    if (withOwner) {
        page.document.selectors[OWNER_SELECTOR] = page.owner;
    }
    page.links = [];
    page.document.selectors[page.run('THUMBNAIL_SELECTOR')] = () => page.links.filter((link) => !('ytdmThumb' in link.dataset));
    page.document.selectors['.ytdm-thumb-add'] = () => page.links.flatMap((link) => link.children.filter((child) => child.className === 'ytdm-thumb-add'));
    await settle();

    return page;
};

const addThumbnail = (page, href, { noImage = false } = {}) => {
    const link = new FakeElement('a', { href: new URL(href, 'https://www.youtube.com').href });
    if (!noImage) {
        link.append(new FakeElement('img'));
    }
    page.links.push(link);

    return link;
};

const thumbButton = (link) => link.children.find((child) => child.className === 'ytdm-thumb-add');

// A mouse click as the page sees it, one event at a time. between runs after the press.
const mouseClick = (page, target, { between, releaseOn = target } = {}) => {
    const events = [];
    const fire = (type, on, detail) => {
        const event = {
            type, target: on, detail, clientX: 5, clientY: 5, defaultPrevented: false, stopped: false,
            preventDefault() { this.defaultPrevented = true; },
            stopImmediatePropagation() { this.stopped = true; },
        };
        page.windowListeners[type](event);
        events.push(event);
    };
    fire('pointerdown', target, 0);
    fire('mousedown', target, 1);
    between?.();
    fire('pointerup', releaseOn, 0);
    fire('mouseup', releaseOn, 1);
    fire('click', releaseOn, 1);

    return events;
};

const reachedYouTube = (events) => events.filter(({ stopped }) => !stopped).map(({ type }) => type);

const findPageButton = (page) => page.owner.children.find(({ id }) => id === 'ytdm-add-video') ?? page.document.body.children.find(({ id }) => id === 'ytdm-add-video');

// What YouTube's single-page navigation looks like to the script.
const navigate = async (page, pathAndQuery) => {
    Object.assign(page.location, youtubeLocation(pathAndQuery));
    page.document.listeners['yt-navigate-finish']();
    await settle();
};

test('adds the button next to Subscribe on a watch page', async () => {
    const page = await loadYouTube();
    const button = findPageButton(page);

    assert.equal(button.parentElement, page.owner);
    assert.equal(button.textContent, 'Add to ytdm');
    assert.equal(button.dataset.state, 'idle');
    assert.equal(button.classList.contains('ytdm-floating'), false);
});

test('floats the button on Shorts', async () => {
    const page = await loadYouTube({ path: `/shorts/${VIDEO_ID}` });
    const button = findPageButton(page);

    assert.equal(button.parentElement, page.document.body);
    assert.equal(button.classList.contains('ytdm-floating'), true);
});

test('floats the button until the Subscribe row renders, then moves inline', async () => {
    const page = await loadYouTube({ withOwner: false });
    assert.equal(findPageButton(page).parentElement, page.document.body);

    page.document.selectors[OWNER_SELECTOR] = page.owner;
    page.mutationObservers[0].callback();
    await settle();

    const button = findPageButton(page);
    assert.equal(button.parentElement, page.owner);
    assert.equal(button.classList.contains('ytdm-floating'), false);
    assert.equal(page.document.body.children.length, 0);
});

test('watches the whole page for YouTube re-rendering', async () => {
    const page = await loadYouTube();
    const [observer] = page.mutationObservers;

    assert.equal(observer.target, page.document.body);
    assert.deepEqual({ ...observer.options }, { childList: true, subtree: true });
});

test('no page button off video pages, without a server, or when turned off', async () => {
    const cases = [
        { path: '/' },
        { path: '/results?search_query=cats' },
        { path: '/watch?v=too-short' },
        { storage: {} },
        { storage: { serverUrl: SERVER_URL, showYouTubeButton: false } },
    ];
    for (const options of cases) {
        const page = await loadYouTube(options);

        assert.equal(findPageButton(page), undefined, JSON.stringify(options));
    }
});

test('clicking the page button adds the current video', async () => {
    const page = await loadYouTube();
    const button = findPageButton(page);

    button.click();
    assert.equal(button.textContent, 'Adding…');
    assert.equal(button.disabled, true);
    await settle();

    assert.deepEqual(page.calls.messages, [{ type: 'add-video', videoId: VIDEO_ID }]);
    assert.equal(button.textContent, 'Added to ytdm');
    assert.equal(button.dataset.state, 'done');
    assert.equal(button.title, 'Added "A video"');
    assert.equal(button.disabled, false);
});

test('says when the video was already in ytdm', async () => {
    const page = await loadYouTube({ sendMessageImpl: () => ({ ok: true, alreadyTracked: true, message: 'Video is already being tracked' }) });
    const button = findPageButton(page);
    button.click();
    await settle();

    assert.equal(button.textContent, 'Already in ytdm');
    assert.equal(button.dataset.state, 'done');
});

test('shows failures and allows a retry', async () => {
    let fail = true;
    const page = await loadYouTube({
        sendMessageImpl: () => (fail ? { ok: false, message: 'Could not reach http://nas.local:8080' } : { ok: true, alreadyTracked: false, message: 'Added "A video"' }),
    });
    const button = findPageButton(page);
    button.click();
    await settle();

    assert.equal(button.textContent, 'Add to ytdm failed, retry');
    assert.equal(button.dataset.state, 'error');
    assert.equal(button.title, 'Could not reach http://nas.local:8080');
    assert.equal(button.disabled, false);

    fail = false;
    button.click();
    await settle();
    assert.equal(button.dataset.state, 'done');
});

test('asks for a page reload when the extension was updated underneath it', async () => {
    const page = await loadYouTube({
        sendMessageImpl: () => {
            throw new Error('Extension context invalidated.');
        },
    });
    const button = findPageButton(page);
    button.click();
    await settle();

    assert.equal(button.dataset.state, 'error');
    assert.match(button.title, /reload this page/);
});

test('navigating to another video resets the page button', async () => {
    const page = await loadYouTube();
    const button = findPageButton(page);
    button.click();
    await settle();
    assert.equal(button.dataset.state, 'done');

    await navigate(page, `/watch?v=${OTHER_VIDEO_ID}&list=PL123&t=42s`);
    assert.equal(button.dataset.state, 'idle');
    button.click();
    await settle();
    assert.deepEqual(page.calls.messages.at(-1), { type: 'add-video', videoId: OTHER_VIDEO_ID });
});

test('a result arriving after navigating away does not touch the new video', async () => {
    let finishAdd;
    const page = await loadYouTube({
        sendMessageImpl: () => new Promise((resolve) => {
            finishAdd = resolve;
        }),
    });
    const button = findPageButton(page);
    button.click();

    await navigate(page, `/watch?v=${OTHER_VIDEO_ID}`);
    finishAdd({ ok: true, alreadyTracked: false, message: 'Added "A video"' });
    await settle();

    assert.equal(button.dataset.state, 'idle');
    assert.equal(button.textContent, 'Add to ytdm');
});

test('leaving video pages removes the page button', async () => {
    const page = await loadYouTube();
    await navigate(page, '/feed/subscriptions');

    assert.equal(findPageButton(page), undefined);
});

test('follows setting changes', async () => {
    const page = await loadYouTube();
    page.storage.showYouTubeButton = false;
    page.listeners['storage.onChanged']({ showYouTubeButton: { newValue: false } }, 'local');
    await settle();
    assert.equal(findPageButton(page), undefined);

    page.storage.showYouTubeButton = true;
    page.listeners['storage.onChanged']({ showYouTubeButton: { newValue: true } }, 'local');
    await settle();
    assert.equal(findPageButton(page).parentElement, page.owner);
});

test('adds a + button to each video thumbnail on feed pages', async () => {
    const page = await loadYouTube({ path: '/' });
    const watch = addThumbnail(page, `/watch?v=${VIDEO_ID}&pp=abc`);
    const short = addThumbnail(page, `/shorts/${OTHER_VIDEO_ID}`);
    const titleLink = addThumbnail(page, `/watch?v=${VIDEO_ID}`, { noImage: true });
    page.run('scanThumbnails')();

    for (const link of [watch, short]) {
        const button = thumbButton(link);
        assert.equal(button.textContent, '+');
        assert.equal(button.title, 'Add to ytdm');
        assert.equal(button.dataset.state, 'idle');
        assert.ok('ytdmThumb' in link.dataset);
    }
    assert.equal(thumbButton(titleLink), undefined);
});

test('thumbnail scans skip links that already have a button', async () => {
    const page = await loadYouTube({ path: '/' });
    const link = addThumbnail(page, `/watch?v=${VIDEO_ID}`);
    page.run('scanThumbnails')();
    page.run('scanThumbnails')();

    assert.equal(link.children.filter((child) => child.className === 'ytdm-thumb-add').length, 1);
});

test('page changes trigger a batched thumbnail scan', async () => {
    const page = await loadYouTube({ path: '/' });
    const link = addThumbnail(page, `/watch?v=${VIDEO_ID}`);
    page.mutationObservers[0].callback();
    page.mutationObservers[0].callback();

    assert.equal(thumbButton(link), undefined);
    await new Promise((resolve) => setTimeout(resolve, page.run('THUMBNAIL_SCAN_DELAY_MS') + 50));
    assert.equal(thumbButton(link).textContent, '+');
});

test('clicking a thumbnail button adds that video without opening it', async () => {
    const page = await loadYouTube({ path: '/' });
    const link = addThumbnail(page, `/watch?v=${VIDEO_ID}`);
    page.run('scanThumbnails')();
    const button = thumbButton(link);

    const events = mouseClick(page, button);
    assert.deepEqual(reachedYouTube(events), []);
    assert.equal(events.at(-1).defaultPrevented, true);
    assert.equal(button.textContent, '…');
    await settle();

    assert.deepEqual(page.calls.messages, [{ type: 'add-video', videoId: VIDEO_ID }]);
    assert.equal(button.textContent, '✓');
    assert.equal(button.dataset.state, 'done');
    assert.equal(button.title, 'Added "A video"');
});

test('thumbnail buttons show already-tracked and failed adds', async () => {
    const already = await loadYouTube({ path: '/', sendMessageImpl: () => ({ ok: true, alreadyTracked: true, message: 'Video is already being tracked' }) });
    const alreadyLink = addThumbnail(already, `/watch?v=${VIDEO_ID}`);
    already.run('scanThumbnails')();
    mouseClick(already, thumbButton(alreadyLink));
    await settle();
    assert.equal(thumbButton(alreadyLink).textContent, '✓');
    assert.equal(thumbButton(alreadyLink).title, 'Already in ytdm');

    const failed = await loadYouTube({ path: '/', sendMessageImpl: () => ({ ok: false, message: 'Could not reach http://nas.local:8080' }) });
    const failedLink = addThumbnail(failed, `/watch?v=${VIDEO_ID}`);
    failed.run('scanThumbnails')();
    mouseClick(failed, thumbButton(failedLink));
    await settle();
    assert.equal(thumbButton(failedLink).textContent, '!');
    assert.equal(thumbButton(failedLink).dataset.state, 'error');
    assert.equal(thumbButton(failedLink).title, 'Could not reach http://nas.local:8080');
});

test('a recycled thumbnail drops the previous video result', async () => {
    const page = await loadYouTube({ path: '/' });
    const link = addThumbnail(page, `/watch?v=${VIDEO_ID}`);
    page.run('scanThumbnails')();
    const button = thumbButton(link);
    mouseClick(page, button);
    await settle();
    assert.equal(button.dataset.state, 'done');

    link.listeners.mouseenter();
    assert.equal(button.dataset.state, 'done', 'same video keeps its result');

    link.href = `https://www.youtube.com/watch?v=${OTHER_VIDEO_ID}`;
    link.listeners.mouseenter();
    assert.equal(button.dataset.state, 'idle');
    mouseClick(page, button);
    await settle();
    assert.deepEqual(page.calls.messages.at(-1), { type: 'add-video', videoId: OTHER_VIDEO_ID });
});

test('a thumbnail recycled mid-add keeps showing the new video', async () => {
    let finishAdd;
    const page = await loadYouTube({
        path: '/',
        sendMessageImpl: () => new Promise((resolve) => {
            finishAdd = resolve;
        }),
    });
    const link = addThumbnail(page, `/watch?v=${VIDEO_ID}`);
    page.run('scanThumbnails')();
    const button = thumbButton(link);
    mouseClick(page, button);

    link.href = `https://www.youtube.com/watch?v=${OTHER_VIDEO_ID}`;
    finishAdd({ ok: true, alreadyTracked: false, message: 'Added "A video"' });
    await settle();

    assert.equal(button.dataset.state, 'idle', 'the stale result is not applied');
});

// YouTube's hover preview: a second thumbnail link in a player laid over the first.
const addPreview = (page, href) => {
    const preview = new FakeElement('ytd-video-preview');
    const link = addThumbnail(page, href);
    const video = new FakeElement('video');
    link.append(video);
    preview.append(link);

    return { link, video };
};

test('a click on a + that the hover preview just covered adds the video instead of opening it', async () => {
    const page = await loadYouTube({ path: '/' });
    const link = addThumbnail(page, `/watch?v=${VIDEO_ID}`);
    page.run('scanThumbnails')();
    const preview = addPreview(page, `/watch?v=${VIDEO_ID}`);
    page.document.pointElements = [preview.video, preview.link, thumbButton(link), link];

    assert.deepEqual(reachedYouTube(mouseClick(page, preview.video)), []);
    await settle();
    assert.deepEqual(page.calls.messages, [{ type: 'add-video', videoId: VIDEO_ID }]);

    // The preview's own + then shows the result too.
    page.run('scanThumbnails')();
    assert.equal(thumbButton(preview.link).textContent, '✓');
    assert.equal(thumbButton(link).textContent, '✓');
});

test('the preview appearing or vanishing mid-click does not open the video', async () => {
    const page = await loadYouTube({ path: '/' });
    const link = addThumbnail(page, `/watch?v=${VIDEO_ID}`);
    page.run('scanThumbnails')();
    const preview = addPreview(page, `/watch?v=${VIDEO_ID}`);
    const between = () => {
        page.document.pointElements = [preview.video, thumbButton(link), link];
    };

    assert.deepEqual(reachedYouTube(mouseClick(page, thumbButton(link), { between, releaseOn: preview.video })), []);
    await settle();
    assert.equal(page.calls.messages.length, 1);
    // Released on something that isn't a + at all: nothing opens, nothing is added.
    assert.deepEqual(reachedYouTube(mouseClick(page, thumbButton(link), { releaseOn: link })), []);
    await settle();
    assert.equal(page.calls.messages.length, 1);
});

test('clicks elsewhere on thumbnails and previews still open the video', async () => {
    const page = await loadYouTube({ path: '/' });
    const link = addThumbnail(page, `/watch?v=${VIDEO_ID}`);
    page.run('scanThumbnails')();
    const preview = addPreview(page, `/watch?v=${VIDEO_ID}`);
    page.document.pointElements = [preview.video, preview.link, link];
    const all = ['pointerdown', 'mousedown', 'pointerup', 'mouseup', 'click'];

    assert.deepEqual(reachedYouTube(mouseClick(page, link)), all);
    assert.deepEqual(reachedYouTube(mouseClick(page, preview.video)), all);
    // Once the preview has its own +, one hidden beneath it no longer counts.
    page.run('scanThumbnails')();
    page.document.pointElements = [preview.video, preview.link, thumbButton(link), link];
    assert.deepEqual(reachedYouTube(mouseClick(page, preview.video)), all);
    assert.equal(page.calls.messages.length, 0);
});

test('clicking a + again while it is adding neither opens the video nor adds it twice', async () => {
    const page = await loadYouTube({ path: '/', sendMessageImpl: () => new Promise(() => {}) });
    const link = addThumbnail(page, `/watch?v=${VIDEO_ID}`);
    page.run('scanThumbnails')();
    mouseClick(page, thumbButton(link));

    assert.deepEqual(reachedYouTube(mouseClick(page, thumbButton(link))), []);
    assert.equal(page.calls.messages.length, 1);
});

test('no thumbnail buttons when turned off, and turning off removes them', async () => {
    const off = await loadYouTube({ path: '/', storage: { serverUrl: SERVER_URL, showYouTubeButton: false } });
    const offLink = addThumbnail(off, `/watch?v=${VIDEO_ID}`);
    off.run('scanThumbnails')();
    assert.equal(thumbButton(offLink), undefined);

    const page = await loadYouTube({ path: '/' });
    const link = addThumbnail(page, `/watch?v=${VIDEO_ID}`);
    page.run('scanThumbnails')();
    page.storage.showYouTubeButton = false;
    page.listeners['storage.onChanged']({ showYouTubeButton: { newValue: false } }, 'local');
    await settle();

    assert.equal(thumbButton(link), undefined);
    assert.equal('ytdmThumb' in link.dataset, false);
});

test('shows a toast for right-click menu results', async () => {
    const page = await loadYouTube({ path: '/' });
    page.listeners['runtime.onMessage']({ type: 'add-video-result', result: { ok: true, alreadyTracked: false, message: 'Added "A video"' } });

    const [toast] = page.document.body.children.filter((child) => child.className === 'ytdm-toast');
    assert.equal(toast.textContent, 'ytdm: Added "A video"');
    assert.equal(toast.dataset.state, 'done');

    page.listeners['runtime.onMessage']({ type: 'add-video-result', result: { ok: false, message: 'Could not reach http://nas.local:8080' } });
    assert.equal(page.document.body.children.filter((child) => child.className === 'ytdm-toast').length, 1, 'the toast is reused');
    assert.equal(toast.textContent, 'ytdm: Could not reach http://nas.local:8080');
    assert.equal(toast.dataset.state, 'error');

    page.listeners['runtime.onMessage']({ type: 'add-video-result', result: { ok: true, alreadyTracked: true, message: 'Video is already being tracked' } });
    assert.equal(toast.textContent, 'ytdm: Already in ytdm');
});
