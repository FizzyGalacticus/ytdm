const assert = require('node:assert/strict');
const { test } = require('node:test');

const { SERVER_URL, loadScripts, settle } = require('./harness');

const loadPopup = async (options) => {
    const page = loadScripts(['common.js', 'popup.js'], options);
    await settle();

    return page;
};

test('without a server it says so and disables syncing', async () => {
    const { elements } = await loadPopup();

    assert.equal(elements.server.textContent, 'not set');
    assert.equal(elements.syncBtn.disabled, true);
    assert.equal(elements.lastSync.textContent, 'Not synced yet');
});

test('shows the server, whether auto-sync is off, and the last sync', async () => {
    const { elements } = await loadPopup({
        storage: { serverUrl: SERVER_URL, enabled: false, lastSync: { at: Date.now(), ok: false, message: 'boom' } },
    });

    assert.equal(elements.server.textContent, `${SERVER_URL} (auto-sync off)`);
    assert.equal(elements.syncBtn.disabled, false);
    assert.match(elements.lastSync.textContent, /^Failed · .+ · boom$/);
    assert.equal(elements.lastSync.className, 'error');
});

test('Sync now pushes even when the cookies are unchanged', async () => {
    const { elements, calls } = await loadPopup({ storage: { serverUrl: SERVER_URL } });
    await elements.syncBtn.click();
    await elements.syncBtn.click();

    assert.equal(calls.fetch.length, 2);
    assert.match(elements.lastSync.textContent, /^OK · .+ · Pushed 2 cookies/);
    assert.equal(elements.syncBtn.disabled, false);
});

test('Settings opens the options page and closes the popup', async () => {
    const { elements, calls } = await loadPopup({ storage: { serverUrl: SERVER_URL } });
    await elements.settingsBtn.click();

    assert.equal(calls.openOptionsPage, 1);
    assert.equal(calls.windowClosed, 1);
});
