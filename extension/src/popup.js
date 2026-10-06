const serverEl = document.getElementById('server');
const lastSyncEl = document.getElementById('lastSync');
const syncBtn = document.getElementById('syncBtn');

const showLastSync = (lastSync) => {
    lastSyncEl.textContent = describeSync(lastSync);
    lastSyncEl.className = lastSync && !lastSync.ok ? 'error' : 'muted';
};

const init = async () => {
    const [{ serverUrl, enabled }, { lastSync }] = await Promise.all([getSettings(), ext.storage.local.get('lastSync')]);
    serverEl.textContent = serverUrl ? `${serverUrl}${enabled ? '' : ' (auto-sync off)'}` : 'not set';
    syncBtn.disabled = !serverUrl;
    showLastSync(lastSync);
};

syncBtn.addEventListener('click', async () => {
    syncBtn.disabled = true;
    lastSyncEl.textContent = 'Syncing…';
    showLastSync(await syncCookies({ force: true }));
    syncBtn.disabled = false;
});
document.getElementById('settingsBtn').addEventListener('click', async () => {
    await ext.runtime.openOptionsPage();
    window.close();
});

init();
