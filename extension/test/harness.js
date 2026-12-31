// Test harness: loads extension scripts into a fresh vm context with a fake browser API,
// fake fetch, and (for the pages) a minimal fake DOM.

const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

const SRC_DIR = path.join(__dirname, '../src');
const SERVER_URL = 'http://nas.local:8080';

const SIGNED_IN_COOKIES = [
    { domain: '.youtube.com', hostOnly: false, path: '/', secure: true, httpOnly: true, session: false, expirationDate: 1800000000.75, name: 'SID', value: 'sid-value' },
    { domain: 'www.youtube.com', hostOnly: true, path: '/', secure: false, httpOnly: false, session: true, name: 'PREF', value: 'f6=40000000' },
];

const PATREON_COOKIES = [
    { domain: '.patreon.com', hostOnly: false, path: '/', secure: true, httpOnly: true, session: false, expirationDate: 1800000000, name: 'session_id', value: 'patreon-session' },
];

const okResponse = () => ({ ok: true, status: 200, json: async () => ({ success: true }) });

// Lets pending promise chains run to completion, including work they queue on a timer or
// animation frame (requestAnimationFrame is a 0ms timer here).
const settle = async () => {
    for (let i = 0; i < 3; i++) {
        await new Promise((resolve) => setTimeout(resolve, 0));
    }
};

const waitFor = async (condition) => {
    for (let i = 0; i < 200; i++) {
        if (condition()) {
            return;
        }
        await settle();
    }

    throw new Error('waitFor timed out');
};

const createEvent = () => ({
    defaultPrevented: false,
    propagationStopped: false,
    preventDefault() {
        this.defaultPrevented = true;
    },
    stopPropagation() {
        this.propagationStopped = true;
    },
});

class FakeElement {
    constructor(tagName, initial = {}) {
        this.tagName = tagName;
        this.children = [];
        this.listeners = {};
        this.parentElement = null;
        this.dataset = {};
        this.classes = new Set();
        this.classList = {
            toggle: (name, force) => {
                const add = force ?? !this.classes.has(name);
                if (add) {
                    this.classes.add(name);
                } else {
                    this.classes.delete(name);
                }

                return add;
            },
            contains: (name) => this.classes.has(name),
        };
        this.id = '';
        this.title = '';
        this.hidden = false;
        this.disabled = false;
        this.checked = false;
        this.value = '';
        this.max = 0;
        this.type = '';
        this.textContent = '';
        this.className = '';
        Object.assign(this, initial);
    }

    addEventListener(type, listener) {
        this.listeners[type] = listener;
    }

    append(...children) {
        for (const child of children) {
            child.remove?.();
            child.parentElement = this;
            this.children.push(child);
        }
    }

    replaceChildren(...children) {
        this.children = [];
        this.append(...children);
    }

    remove() {
        if (!this.parentElement) {
            return;
        }

        this.parentElement.children = this.parentElement.children.filter((child) => child !== this);
        this.parentElement = null;
    }

    // Returns whatever the listener returns, so tests can await async handlers. Pass an
    // event to inspect what the handler did with it.
    click(event = createEvent()) {
        return this.listeners.click?.(event);
    }

    // Supports a single tag name or class (e.g. 'img', '.some-class').
    matches(selector) {
        return selector.startsWith('.') ? this.className === selector.slice(1) : this.tagName === selector;
    }

    closest(selector) {
        return this.matches(selector) ? this : (this.parentElement?.closest(selector) ?? null);
    }

    // Searches descendants depth-first.
    querySelector(selector) {
        for (const child of this.children) {
            if (child.matches?.(selector)) {
                return child;
            }

            const match = child.querySelector?.(selector);
            if (match) {
                return match;
            }
        }

        return null;
    }
}

// selectors maps a CSS selector to what querySelector/querySelectorAll return for it (a
// function is called on each query), so tests can stand in for YouTube's markup.
const createDocument = (initialElements = {}) => {
    const elements = {};
    for (const [id, initial] of Object.entries(initialElements)) {
        elements[id] = new FakeElement('div', initial);
    }
    const listeners = {};

    return {
        elements,
        listeners,
        selectors: {},
        body: new FakeElement('body'),
        getElementById: (id) => (elements[id] ??= new FakeElement('div')),
        querySelector(selector) {
            const match = this.selectors[selector];

            return (typeof match === 'function' ? match() : match) ?? null;
        },
        querySelectorAll(selector) {
            const match = this.selectors[selector];

            return (typeof match === 'function' ? match() : match) ?? [];
        },
        // Set to what is under the pointer, topmost first.
        pointElements: [],
        elementsFromPoint() {
            return this.pointElements;
        },
        createElement: (tagName) => new FakeElement(tagName),
        addEventListener: (type, listener) => {
            listeners[type] = listener;
        },
    };
};

const createFakeExt = ({ cookies, storage, hasServerAccess, hasYouTubeAccess, hasPatreonAccess, permissionGranted, getAllImpl, sendMessageImpl, tabMessageImpl }) => {
    const listeners = {};
    const calls = {
        alarmsCreated: [],
        alarmsCleared: [],
        permissionRequests: [],
        badgeTexts: [],
        messages: [],
        menusCreated: [],
        menusRemovedAll: 0,
        tabMessages: [],
        openOptionsPage: 0,
    };
    const event = (name) => ({
        addListener: (listener) => {
            listeners[name] = listener;
        },
    });

    const ext = {
        storage: {
            local: {
                get: async (keys) => {
                    const result = {};
                    if (typeof keys === 'string' || Array.isArray(keys)) {
                        for (const key of [keys].flat()) {
                            result[key] = storage[key];
                        }

                        return result;
                    }

                    for (const [key, fallback] of Object.entries(keys)) {
                        result[key] = key in storage ? storage[key] : fallback;
                    }

                    return result;
                },
                set: async (values) => {
                    Object.assign(storage, values);
                },
            },
            onChanged: event('storage.onChanged'),
        },
        cookies: {
            getAll: getAllImpl ?? (async () => cookies),
            onChanged: event('cookies.onChanged'),
        },
        permissions: {
            contains: async ({ origins }) => ({
                '*://*.youtube.com/*': hasYouTubeAccess,
                'http://*.patreon.com/*': hasPatreonAccess,
                'https://*.patreon.com/*': hasPatreonAccess,
            })[origins[0]] ?? hasServerAccess,
            request: async (permissions) => {
                // Firefox's rule: each origin must fit in a single pattern from the manifest.
                const refused = permissions.origins.find((origin) => !/^https?:/.test(origin) && origin !== '*://*.youtube.com/*');
                if (refused) {
                    throw new Error(`Cannot request origin permission for ${refused} since it was not declared in the manifest`);
                }
                // Copied out of the vm realm so deepStrictEqual compares it by value.
                calls.permissionRequests.push(JSON.parse(JSON.stringify(permissions)));

                return permissionGranted;
            },
        },
        action: {
            setBadgeText: async ({ text }) => {
                calls.badgeTexts.push(text);
            },
            setBadgeBackgroundColor: async () => {},
        },
        alarms: {
            create: async (name, info) => {
                calls.alarmsCreated.push({ name, ...info });
            },
            clear: async (name) => {
                calls.alarmsCleared.push(name);

                return true;
            },
            onAlarm: event('alarms.onAlarm'),
        },
        contextMenus: {
            removeAll: async () => {
                calls.menusRemovedAll++;
                calls.menusCreated.length = 0;
            },
            create: (properties) => {
                calls.menusCreated.push(JSON.parse(JSON.stringify(properties)));

                return properties.id;
            },
            onClicked: event('contextMenus.onClicked'),
        },
        tabs: {
            sendMessage: async (tabId, message) => {
                calls.tabMessages.push({ tabId, message: JSON.parse(JSON.stringify(message)) });
                if (tabMessageImpl) {
                    return tabMessageImpl(tabId, message);
                }
            },
        },
        runtime: {
            onMessage: event('runtime.onMessage'),
            sendMessage: async (message) => {
                calls.messages.push(JSON.parse(JSON.stringify(message)));

                return sendMessageImpl ? sendMessageImpl(message) : { ok: true, alreadyTracked: false, message: 'Added "A video"' };
            },
            onStartup: event('runtime.onStartup'),
            onInstalled: event('runtime.onInstalled'),
            openOptionsPage: async () => {
                calls.openOptionsPage++;
            },
        },
    };

    return { ext, listeners, calls };
};

// scripts are file names under extension/src, run in order like <script> tags.
const loadScripts = (scripts, options = {}) => {
    const {
        cookies = SIGNED_IN_COOKIES,
        storage = {},
        hasServerAccess = true,
        hasYouTubeAccess = true,
        hasPatreonAccess = false,
        permissionGranted = true,
        getAllImpl,
        sendMessageImpl,
        tabMessageImpl,
        fetchImpl,
        userAgent = 'Mozilla/5.0 Firefox/140.0',
        elements,
        location = { href: 'https://www.youtube.com/', pathname: '/', search: '' },
    } = options;
    const { ext, listeners, calls } = createFakeExt({
        cookies,
        storage,
        hasServerAccess,
        hasYouTubeAccess,
        hasPatreonAccess,
        permissionGranted,
        getAllImpl,
        sendMessageImpl,
        tabMessageImpl,
    });
    calls.fetch = [];
    calls.windowClosed = 0;
    const document = createDocument(elements);
    const mutationObservers = [];
    const windowListeners = {};

    const context = vm.createContext({
        browser: ext,
        navigator: { userAgent },
        document,
        window: {
            location,
            addEventListener: (type, listener) => {
                windowListeners[type] = listener;
            },
            close: () => {
                calls.windowClosed++;
            },
        },
        MutationObserver: class {
            constructor(callback) {
                this.callback = callback;
                mutationObservers.push(this);
            }

            observe(target, options) {
                this.target = target;
                this.options = options;
            }
        },
        requestAnimationFrame: (callback) => setTimeout(callback, 0),
        crypto,
        TextEncoder,
        URL,
        URLSearchParams,
        AbortController,
        AbortSignal,
        setTimeout,
        clearTimeout,
        console: { log: () => {}, error: () => {}, warn: () => {}, debug: () => {} },
        // Rejects on abort like the real fetch, so a hanging fetchImpl can still be stopped.
        fetch: async (url, init = {}) => {
            calls.fetch.push({ url, method: init.method ?? 'GET', body: init.body ? JSON.parse(init.body) : undefined });
            const { signal } = init;
            signal?.throwIfAborted();
            const response = (async () => (fetchImpl ? fetchImpl(url, init) : okResponse()))();
            if (!signal) {
                return response;
            }

            return Promise.race([
                response,
                new Promise((resolve, reject) => {
                    signal.addEventListener('abort', () => reject(signal.reason), { once: true });
                }),
            ]);
        },
    });
    for (const script of scripts) {
        vm.runInContext(fs.readFileSync(path.join(SRC_DIR, script), 'utf8'), context, { filename: script });
    }

    return { run: (expression) => vm.runInContext(expression, context), storage, calls, listeners, document, location, mutationObservers, windowListeners, elements: document.elements };
};

module.exports = { PATREON_COOKIES, SERVER_URL, SIGNED_IN_COOKIES, FakeElement, loadScripts, okResponse, settle, waitFor };
