const CACHE_PREFIX = `ofdgo:${self.registration.scope}:app:`;
const META_CACHE = `${CACHE_PREFIX}meta`;
const ASSETS = ["./", "ofdgo.css", "ofdgo.ico", "ofdgo.js", "ofdgo.json", "ofdgo.png", "ofdgo.svg", "ofdgo.wasm", "ofdgo_ai.js", "ofdgo_edit.js", "ofdgo_font.js", "ofdgo_host.js", "ofdgo_print.js", "ofdgo_table.js", "ofdgo_theme.js", "ofdgo_tool.js", "ofdgo_util.js", "ofdgo_view.js", "ofdgo_wasm.js", "ofdgo_work.js", "wasm_exec.js"]
	.map((path) => new URL(path, self.registration.scope).href);
const ASSETS_SET = new Set(ASSETS);
const CLIENT_PREFIX = new URL("__client/", self.registration.scope).href;
const PENDING_BUNDLE_KEY = new URL("__pending", self.registration.scope).href;
let metaCachePromise = null;
let pendingBundlePromise = null;
let activeBundle = null;
const clientBundles = new Map();
const openedCaches = new Map();

function hydrateBundle(bundle) {
	if (!bundle) return null;
	if (!bundle.assetSet) bundle.assetSet = new Set(bundle.assets);
	return bundle;
}

function openBundleCache(name) {
	let pending = openedCaches.get(name);
	if (!pending) {
		pending = caches.open(name).catch((err) => {
			if (openedCaches.get(name) === pending) openedCaches.delete(name);
			throw err;
		});
		openedCaches.set(name, pending);
	}
	return pending;
}

function invalidateBundleCache() {
	clientBundles.clear();
	activeBundle = null;
	pendingBundlePromise = null;
	openedCaches.clear();
}

function openMetaCache() {
	if (!metaCachePromise) {
		metaCachePromise = caches.open(META_CACHE).catch((err) => {
			metaCachePromise = null;
			throw err;
		});
	}
	return metaCachePromise;
}

async function readPendingBundle(meta) {
	const response = await meta.match(PENDING_BUNDLE_KEY);
	if (!response) return null;
	try {
		const pending = await response.json();
		return pending && typeof pending.name === "string" && typeof pending.checksum === "string" ? pending : null;
	} catch {
		return null;
	}
}

function ensurePendingBundle(expected) {
	if (!expected) return Promise.resolve(null);
	if (pendingBundlePromise) return pendingBundlePromise;
	const task = (async () => {
		const meta = await openMetaCache();
		const current = await readBundle(meta, self.registration.scope);
		let pending = await readPendingBundle(meta);
		if (!pending || pending.checksum !== expected || pending.name === current?.name) {
			pending = { name: CACHE_PREFIX + randomID(), checksum: expected };
			await meta.put(PENDING_BUNDLE_KEY, Response.json(pending));
		}
		const cache = await openBundleCache(pending.name);
		return { pending, cache };
	})().catch((err) => {
		if (pendingBundlePromise === task) pendingBundlePromise = null;
		throw err;
	});
	pendingBundlePromise = task;
	return task;
}

async function fetchAndStageAsset(request, url) {
	const response = await fetch(request);
	if (response.status === 200 && !response.redirected && ASSETS_SET.has(url)) {
		const expected = typeof BUNDLE_CHECKSUM === "string" ? BUNDLE_CHECKSUM : "";
		if (expected && response.headers.get("X-OFDGo-Checksum") === expected) {
			const clone = response.clone();
			ensurePendingBundle(expected)
				.then(target => target?.cache.put(url, clone))
				.catch(() => {});
		}
	}
	return response;
}

self.addEventListener("install", (event) => {
	invalidateBundleCache();
	event.waitUntil(openMetaCache());
});

self.addEventListener("activate", () => {
	invalidateBundleCache();
});

self.addEventListener("fetch", (event) => {
	const url = resourceURL(event.request.url);
	const navigation = event.request.mode === "navigate";
	if (event.request.method !== "GET" || !url.startsWith(self.registration.scope) || (navigation && url !== self.registration.scope)) {
		return;
	}
	event.respondWith((async () => {
		if (!navigation && !event.resultingClientId) {
			const cachedBundle = event.clientId ? clientBundles.get(event.clientId) : activeBundle;
			if (cachedBundle) {
				if (!cachedBundle.assetSet.has(url)) return fetch(event.request);
				try {
					const cache = await openBundleCache(cachedBundle.name);
					const response = await cache.match(url);
					if (response) return response;
				} catch {}
				if (event.clientId) clientBundles.delete(event.clientId);
				if (activeBundle === cachedBundle) activeBundle = null;
				openedCaches.delete(cachedBundle.name);
			}
			return readResource(event, false);
		}
		if (navigation) {
			try {
				await currentBundle(await openMetaCache());
			} catch {
				return fetch(event.request);
			}
		}
		return navigator.locks.request(CACHE_PREFIX, { mode: event.resultingClientId ? "exclusive" : "shared" }, () => readResource(event, navigation));
	})());
});

self.addEventListener("message", (event) => {
	const type = event.data?.type;
	const port = event.ports[0];
	if (!port || !event.source || (type !== "prepare" && type !== "refresh")) {
		return;
	}
	event.waitUntil((async () => {
		try {
			const result = await navigator.locks.request(`${CACHE_PREFIX}update`, async () => {
				const meta = await openMetaCache();
				await navigator.locks.request(CACHE_PREFIX, () => cleanBundles(meta));
				if (type === "refresh") {
					await updateBundle(meta, true);
					return { reload: true };
				}
				const bundle = await readBundle(meta, CLIENT_PREFIX + event.source.id);
				if (await isBundleComplete(bundle)) {
					const cache = await caches.open(bundle.name);
					const response = await cache.match(self.registration.scope);
					return { reload: false, checksum: response?.headers.get("X-OFDGo-Checksum") || "" };
				}
				if (!await isBundleComplete(await readBundle(meta, self.registration.scope))) await updateBundle(meta, false);
				return { reload: true };
			});
			if (type === "refresh") {
				await self.skipWaiting();
			}
			port.postMessage({ ok: true, ...result });
		} catch (err) {
			port.postMessage({ error: err.message });
		} finally {
			port.close();
		}
	})());
});

function resourceURL(value) {
	const url = new URL(value);
	url.search = "";
	url.hash = "";
	if (url.href === new URL("index.html", self.registration.scope).href) {
		return self.registration.scope;
	}
	return url.href;
}

async function readBundle(meta, key) {
	const response = await meta.match(key);
	if (!response) return null;
	try {
		const bundle = await response.json();
		return bundle && typeof bundle.name === "string" && Array.isArray(bundle.assets) ? bundle : null;
	} catch {
		return null;
	}
}

async function isBundleComplete(bundle) {
	if (!bundle || !await caches.has(bundle.name)) {
		return false;
	}
	const cache = await caches.open(bundle.name);
	const keys = await cache.keys();
	const urls = new Set(keys.map(key => key.url));
	return bundle.assets.every(url => urls.has(url));
}

async function currentBundle(meta) {
	const bundle = await readBundle(meta, self.registration.scope);
	if (await isBundleComplete(bundle)) return bundle;
	return navigator.locks.request(`${CACHE_PREFIX}update`, async () => {
		const current = await readBundle(meta, self.registration.scope);
		return await isBundleComplete(current) ? current : updateBundle(meta, false);
	});
}

async function readResource(event, navigation) {
	const meta = await openMetaCache();
	const url = resourceURL(event.request.url);
	let bundle = hydrateBundle(await readBundle(meta, navigation ? self.registration.scope : CLIENT_PREFIX + event.clientId));
	if (!bundle || !await caches.has(bundle.name)) {
		const fallback = navigation ? null : hydrateBundle(await readBundle(meta, self.registration.scope));
		if (!await isBundleComplete(fallback)) return fetchAndStageAsset(event.request, url);
		bundle = fallback;
		if (event.clientId) await meta.put(CLIENT_PREFIX + event.clientId, Response.json({ name: bundle.name, assets: bundle.assets }));
	}
	if (navigation) activeBundle = bundle;
	if (event.clientId) clientBundles.set(event.clientId, bundle);
	if (event.resultingClientId) {
		clientBundles.set(event.resultingClientId, bundle);
		await meta.put(CLIENT_PREFIX + event.resultingClientId, Response.json({ name: bundle.name, assets: bundle.assets }));
	}
	if (!bundle.assetSet.has(url)) {
		return fetch(event.request);
	}
	const cache = await openBundleCache(bundle.name);
	const cached = await cache.match(url);
	if (cached) return cached;
	return fetchAndStageAsset(event.request, url);
}

function randomID() {
	if (typeof crypto?.randomUUID === "function") return crypto.randomUUID();
	const bytes = new Uint8Array(16);
	crypto.getRandomValues(bytes);
	bytes[6] = (bytes[6] & 0x0f) | 0x40;
	bytes[8] = (bytes[8] & 0x3f) | 0x80;
	const hex = Array.from(bytes, byte => byte.toString(16).padStart(2, "0")).join("");
	return `${hex.slice(0, 8)}-${hex.slice(8, 12)}-${hex.slice(12, 16)}-${hex.slice(16, 20)}-${hex.slice(20)}`;
}

async function inUseBundleNames(meta) {
	const used = new Set();
	const current = await readBundle(meta, self.registration.scope);
	if (current?.name) used.add(current.name);
	for (const key of await meta.keys()) {
		if (!key.url.startsWith(CLIENT_PREFIX)) continue;
		const clientId = key.url.slice(CLIENT_PREFIX.length);
		const client = await self.clients.get(clientId);
		if (!client) continue;
		const bundle = await readBundle(meta, key);
		if (bundle?.name) used.add(bundle.name);
	}
	return used;
}

async function updateBundle(meta, forceFresh = false) {
	const expected = typeof BUNDLE_CHECKSUM === "string" ? BUNDLE_CHECKSUM : "";
	if (!expected) {
		throw new Error("资源校验失败");
	}
	const controller = new AbortController();
	const timer = setTimeout(() => controller.abort(new DOMException("资源下载超时", "TimeoutError")), 120000);
	let targetName = "";
	let reusedPending = false;
	if (!forceFresh) {
		const target = await ensurePendingBundle(expected).catch(() => null);
		if (target?.pending?.name) {
			const used = await inUseBundleNames(meta);
			if (!used.has(target.pending.name)) {
				targetName = target.pending.name;
				reusedPending = true;
			}
		}
	}
	if (!targetName) {
		targetName = CACHE_PREFIX + randomID();
	}
	const bundle = { name: targetName, assets: ASSETS };
	try {
		const cache = await openBundleCache(bundle.name);
		const fetchAndStore = async (url) => {
			if (reusedPending) {
				const existing = await cache.match(url).catch(() => null);
				if (existing && existing.status === 200 && !existing.redirected && existing.headers.get("X-OFDGo-Checksum") === expected) {
					return;
				}
			}
			let response = await fetch(new Request(url, { cache: "default", signal: controller.signal }));
			if (response.status !== 200 || response.redirected) {
				response.body?.cancel?.().catch(() => {});
				throw new Error("资源下载失败");
			}
			if (response.headers.get("X-OFDGo-Checksum") !== expected) {
				response.body?.cancel?.().catch(() => {});
				response = await fetch(new Request(url, { cache: "reload", signal: controller.signal }));
				if (response.status !== 200 || response.redirected) {
					response.body?.cancel?.().catch(() => {});
					throw new Error("资源下载失败");
				}
				if (response.headers.get("X-OFDGo-Checksum") !== expected) {
					response.body?.cancel?.().catch(() => {});
					throw new Error("资源校验失败");
				}
			}
			await cache.put(url, response);
		};
		let cursor = 0;
		const worker = async () => {
			while (cursor < ASSETS.length) {
				const index = cursor++;
				await fetchAndStore(ASSETS[index]);
			}
		};
		await Promise.all(Array.from({ length: Math.min(3, ASSETS.length) }, worker));
		await navigator.locks.request(CACHE_PREFIX, async () => {
			await meta.delete(PENDING_BUNDLE_KEY).catch(() => {});
			pendingBundlePromise = null;
			await cleanBundles(meta, bundle.name);
			await meta.put(self.registration.scope, Response.json(bundle));
		});
		const hydrated = hydrateBundle(bundle);
		activeBundle = hydrated;
		openedCaches.set(bundle.name, Promise.resolve(cache));
	} catch (err) {
		controller.abort(err);
		openedCaches.delete(bundle.name);
		if (reusedPending) {
			pendingBundlePromise = null;
			await meta.delete(PENDING_BUNDLE_KEY).catch(() => {});
		}
		await caches.delete(bundle.name);
		throw err;
	} finally {
		clearTimeout(timer);
	}
	return bundle;
}

async function cleanBundles(meta, pending) {
	const current = await readBundle(meta, self.registration.scope);
	const expected = typeof BUNDLE_CHECKSUM === "string" ? BUNDLE_CHECKSUM : "";
	const staged = await readPendingBundle(meta);
	const stagedKeep = staged && staged.checksum === expected ? staged.name : "";
	const keep = new Set([META_CACHE, current?.name, pending, stagedKeep].filter(Boolean));
	for (const key of await meta.keys()) {
		if (!key.url.startsWith(CLIENT_PREFIX)) {
			continue;
		}
		const clientId = key.url.slice(CLIENT_PREFIX.length);
		const client = await self.clients.get(clientId);
		if (client) {
			const bundle = await readBundle(meta, key);
			if (bundle?.name) {
				keep.add(bundle.name);
			} else {
				clientBundles.delete(clientId);
				await meta.delete(key);
			}
		} else {
			clientBundles.delete(clientId);
			await meta.delete(key);
		}
	}
	for (const name of await caches.keys()) {
		if (name.startsWith(CACHE_PREFIX) && !keep.has(name)) {
			openedCaches.delete(name);
			await caches.delete(name);
		}
	}
	for (const name of [...openedCaches.keys()]) {
		if (!keep.has(name)) openedCaches.delete(name);
	}
	if (activeBundle && !keep.has(activeBundle.name)) activeBundle = null;
}
