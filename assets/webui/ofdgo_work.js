const CACHE_PREFIX = `ofdgo:${self.registration.scope}:app:`;
const META_CACHE = `${CACHE_PREFIX}meta`;
const ASSETS = ["./", "ofdgo.css", "ofdgo.ico", "ofdgo.js", "ofdgo.json", "ofdgo.png", "ofdgo.svg", "ofdgo.wasm", "ofdgo_edit.js", "ofdgo_font.js", "ofdgo_host.js", "ofdgo_print.js", "ofdgo_theme.js", "ofdgo_util.js", "ofdgo_view.js", "ofdgo_wasm.js", "ofdgo_work.js", "wasm_exec.js"]
	.map((path) => new URL(path, self.registration.scope).href);
const CLIENT_PREFIX = new URL("__client/", self.registration.scope).href;
let metaCachePromise = null;

function openMetaCache() {
	if (!metaCachePromise) {
		metaCachePromise = caches.open(META_CACHE).catch((err) => {
			metaCachePromise = null;
			throw err;
		});
	}
	return metaCachePromise;
}

self.addEventListener("install", (event) => {
	event.waitUntil(openMetaCache());
});

self.addEventListener("fetch", (event) => {
	const url = resourceURL(event.request.url);
	const navigation = event.request.mode === "navigate";
	if (event.request.method !== "GET" || !url.startsWith(self.registration.scope) || (navigation && url !== self.registration.scope)) {
		return;
	}
	event.respondWith((async () => {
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
					await updateBundle(meta);
					return { reload: true };
				}
				const bundle = await readBundle(meta, CLIENT_PREFIX + event.source.id);
				if (await isBundleComplete(bundle)) {
					const cache = await caches.open(bundle.name);
					const response = await cache.match(self.registration.scope);
					return { reload: false, checksum: response?.headers.get("X-OFDGo-Checksum") || "" };
				}
				if (!await isBundleComplete(await readBundle(meta, self.registration.scope))) await updateBundle(meta);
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
		return await isBundleComplete(current) ? current : updateBundle(meta);
	});
}

async function readResource(event, navigation) {
	const meta = await openMetaCache();
	let bundle = await readBundle(meta, navigation ? self.registration.scope : CLIENT_PREFIX + event.clientId);
	if (!bundle || !await caches.has(bundle.name)) {
		const fallback = navigation ? null : await readBundle(meta, self.registration.scope);
		if (!await isBundleComplete(fallback)) return fetch(event.request);
		bundle = fallback;
		if (event.clientId) await meta.put(CLIENT_PREFIX + event.clientId, Response.json(bundle));
	}
	if (event.resultingClientId) {
		await meta.put(CLIENT_PREFIX + event.resultingClientId, Response.json(bundle));
	}
	const url = resourceURL(event.request.url);
	if (!bundle.assets.includes(url)) {
		return fetch(event.request);
	}
	const cache = await caches.open(bundle.name);
	return await cache.match(url) || fetch(event.request);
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

async function updateBundle(meta) {
	const signal = AbortSignal.timeout(120000);
	const resources = await Promise.all(ASSETS.map(async (url) => {
		const response = await fetch(new Request(url, { cache: "no-store", signal }));
		if (!response.ok || response.redirected) {
			throw new Error("资源下载失败");
		}
		return { url, response };
	}));
	const expected = typeof BUNDLE_CHECKSUM === "string" ? BUNDLE_CHECKSUM : "";
	if (!expected || resources.some(({ response }) => response.headers.get("X-OFDGo-Checksum") !== expected)) {
		throw new Error("资源校验失败");
	}
	const bundle = { name: CACHE_PREFIX + randomID(), assets: ASSETS };
	try {
		const cache = await caches.open(bundle.name);
		for (const { url, response } of resources) {
			await cache.put(url, response);
		}
		await navigator.locks.request(CACHE_PREFIX, async () => {
			await cleanBundles(meta, bundle.name);
			await meta.put(self.registration.scope, Response.json(bundle));
		});
	} catch (err) {
		await caches.delete(bundle.name);
		throw err;
	}
	return bundle;
}

async function cleanBundles(meta, pending) {
	const current = await readBundle(meta, self.registration.scope);
	const keep = new Set([META_CACHE, current?.name, pending].filter(Boolean));
	for (const key of await meta.keys()) {
		if (!key.url.startsWith(CLIENT_PREFIX)) {
			continue;
		}
		const client = await self.clients.get(key.url.slice(CLIENT_PREFIX.length));
		if (client) {
			const bundle = await readBundle(meta, key);
			if (bundle?.name) {
				keep.add(bundle.name);
			} else {
				await meta.delete(key);
			}
		} else {
			await meta.delete(key);
		}
	}
	for (const name of await caches.keys()) {
		if (name.startsWith(CACHE_PREFIX) && !keep.has(name)) {
			await caches.delete(name);
		}
	}
}
