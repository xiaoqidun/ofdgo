importScripts("./wasm_exec.js");

const LARGE_JSON_WORKER_PARSE_BYTES = 16 * 1024;
const MEMORY_METRICS_TTL_MS = 1000;
const MEMORY_FLUSH_OPERATIONS = new Set([
	"ofdgoOpen", "ofdgoOpenSource", "ofdgoCreateDocument", "ofdgoImportImages",
	"ofdgoSaveDocument", "ofdgoSaveSnapshot", "ofdgoSaveSigned", "ofdgoExportDocument",
]);
const SVG_DANGEROUS_STYLE = /\\|javascript\s*:|vbscript\s*:|expression\s*\(|behavior\s*:|-moz-binding|@import|url\s*\(\s*['"]?\s*(?!#)/i;
const SVG_FAST_BLOCK_RE = /<(?:[a-z0-9_-]+:)?(?:script|style|foreignobject|iframe|object|embed|applet|frame|frameset|meta|link|base|animate|set|animatemotion|animatetransform|handler|listener|title|desc)(?=[\s\/>]|$)|(?:^|[^a-z0-9_-])on[a-z0-9_-]*\s*=|(?:^|[^a-z0-9_-])(?:[a-z0-9_-]+:)?(?:src|action|formaction|poster|data|codebase)\s*=|javascript\s*:|vbscript\s*:|data\s*:\s*text\/html|expression\s*\(|behavior\s*:|-moz-binding|@import|<!|<\?/i;
const SVG_HREF_TEST_RE = /href\s*=/i;
const SVG_HREF_COUNT_RE = /href\s*=/gi;
const SVG_HREF_ATTR_RE = /\s(?:xlink:)?href\s*=\s*(?:"([^"]*)"|'([^']*)')/gi;
const SVG_STYLE_TEST_RE = /(?:^|[^a-z0-9_-])style\s*=/i;
const SVG_STYLE_COUNT_RE = /(?:^|[^a-z0-9_-])style\s*=/gi;
const SVG_STYLE_ATTR_RE = /\sstyle\s*=\s*(?:"([^"]*)"|'([^']*)')/gi;
const SVG_URL_TEST_RE = /url\s*\(/i;
const SVG_URL_FUNC_RE = /url\s*\(/gi;
const SVG_SAFE_LOCAL_URL_FUNC_RE = /url\s*\(\s*(?:"#[a-zA-Z0-9_.:-]+"|'#[a-zA-Z0-9_.:-]+'|#[a-zA-Z0-9_.:-]+)\s*\)/iy;
const utf8Decoder = new TextDecoder();
const engines = new Map();
const runtime = {};
const runtimeReady = new Promise((resolve, reject) => { runtime.resolve = resolve; runtime.reject = reject; });
let fontSequence = 0;
let toolFileSequence = 0;
let engineMemory = null;
let sharedCancelBuffer = null;
let cachedMemoryMetrics = null;
let cachedMemoryAt = 0;
let wasmModuleStarted = false;

function memoryMetrics(force = false) {
	const now = performance.now();
	const linearMemory = engineMemory?.buffer?.byteLength || 0;
	if (!force && cachedMemoryMetrics && now - cachedMemoryAt < MEMORY_METRICS_TTL_MS && linearMemory === cachedMemoryMetrics.linearMemory) {
		return cachedMemoryMetrics;
	}
	let heapInuse = 0;
	if (typeof globalThis.ofdgoEngineMemory === "function") {
		try {
			const stats = globalThis.ofdgoEngineMemory();
			if (stats && typeof stats.heapInuse === "number" && stats.heapInuse > 0) heapInuse = stats.heapInuse;
		} catch {}
	}
	cachedMemoryMetrics = { memory: heapInuse || linearMemory, linearMemory };
	cachedMemoryAt = now;
	return cachedMemoryMetrics;
}

function isAtomicFlag(flag) {
	return flag instanceof Int32Array && typeof SharedArrayBuffer === "function" && flag.buffer instanceof SharedArrayBuffer && typeof Atomics === "object";
}

function readCancelFlag(flag) {
	if (!flag) return false;
	return isAtomicFlag(flag) ? Atomics.load(flag, 0) !== 0 : !!flag[0];
}

function writeCancelFlag(flag) {
	if (!flag) return;
	if (isAtomicFlag(flag)) Atomics.store(flag, 0, 1);
	else flag[0] = 1;
}

function createCancelFlag(data) {
	if (typeof SharedArrayBuffer === "function" && sharedCancelBuffer && typeof data.cancelSlot === "number" && data.cancelSlot >= 0) {
		const offset = data.cancelSlot * 4;
		if (offset + 4 <= sharedCancelBuffer.byteLength) return new Int32Array(sharedCancelBuffer, offset, 1);
	}
	return new Uint8Array(1);
}

function decodeWASMPayload(payload) {
	if (typeof payload === "string") return JSON.parse(payload);
	if (payload && typeof payload === "object" && ArrayBuffer.isView(payload.__rawResultBytes)) {
		return JSON.parse(utf8Decoder.decode(payload.__rawResultBytes));
	}
	return payload;
}

function isSafeNativeResourceURL(url) {
	if (!url.startsWith("/__native/resource/") || url.includes("\\")) return false;
	const cut = url.search(/[?#]/);
	const pathPart = cut >= 0 ? url.slice(19, cut) : url.slice(19);
	const suffix = cut >= 0 ? url.slice(cut) : "";
	if (!pathPart || pathPart.includes(":") || pathPart.startsWith("/") || pathPart.endsWith("/")) return false;
	for (let i = 0; i < pathPart.length; i++) {
		if (pathPart.charCodeAt(i) === 37) {
			if (i + 2 >= pathPart.length) return false;
			const hex = pathPart.slice(i + 1, i + 3);
			if (!/^[0-9a-fA-F]{2}$/.test(hex)) return false;
			const code = Number.parseInt(hex, 16);
			if (code <= 0x1f || code === 0x7f || code === 0x2e || code === 0x2f || code === 0x5c || code === 0x25 || code === 0x3a) return false;
			i += 2;
		}
	}
	const segments = pathPart.split("/");
	for (let i = 0; i < segments.length; i++) {
		const seg = segments[i];
		if (!seg || seg === "." || seg === ".." || seg.includes("..")) return false;
	}
	if (suffix) {
		if (suffix.includes("..")) return false;
		for (let i = 0; i < suffix.length; i++) {
			if (suffix.charCodeAt(i) === 37) {
				if (i + 2 >= suffix.length) return false;
				const hex = suffix.slice(i + 1, i + 3);
				if (!/^[0-9a-fA-F]{2}$/.test(hex)) return false;
				const code = Number.parseInt(hex, 16);
				if (code <= 0x1f || code === 0x7f || code === 0x2e || code === 0x2f || code === 0x5c) return false;
				i += 2;
			}
		}
	}
	return true;
}

function safeSVGURL(value) {
	const raw = String(value || "");
	if (!raw || /[\u0000-\u001f\u007f\\]/.test(raw)) return false;
	const cleaned = raw.trim();
	if (!cleaned || /[\u0000-\u0020\u007f\\]/.test(cleaned)) return false;
	if (cleaned.startsWith("#")) return cleaned.length > 1;
	if (cleaned.startsWith("/__native/resource/")) return isSafeNativeResourceURL(cleaned);
	if (/^ofdgo-image-(?:[a-f0-9]{64}|r[0-9a-zA-Z._-]+)$/.test(cleaned) && !cleaned.includes("..")) return true;
	const lower = cleaned.toLowerCase();
	if (lower.startsWith("blob:")) return cleaned.length > 5;
	return /^data:image\/(?:png|jpeg|jpg|gif|webp|bmp);/i.test(cleaned);
}

function isSVGMarkupSafeFast(markup) {
	if (!markup || typeof markup !== "string") return false;
	if (SVG_FAST_BLOCK_RE.test(markup)) return false;
	if (SVG_URL_TEST_RE.test(markup)) {
		SVG_URL_FUNC_RE.lastIndex = 0;
		let match;
		let urlCount = 0;
		while ((match = SVG_URL_FUNC_RE.exec(markup)) !== null) {
			urlCount++;
			SVG_SAFE_LOCAL_URL_FUNC_RE.lastIndex = match.index;
			if (!SVG_SAFE_LOCAL_URL_FUNC_RE.test(markup)) return false;
		}
		if (urlCount === 0) return false;
	}
	if (SVG_HREF_TEST_RE.test(markup)) {
		SVG_HREF_COUNT_RE.lastIndex = 0;
		let expectedCount = 0;
		while (SVG_HREF_COUNT_RE.exec(markup) !== null) expectedCount++;
		SVG_HREF_ATTR_RE.lastIndex = 0;
		let matchedCount = 0;
		let match;
		while ((match = SVG_HREF_ATTR_RE.exec(markup)) !== null) {
			matchedCount++;
			const value = match[1] ?? match[2] ?? "";
			if (value.includes("&") || value.includes("\\") || !safeSVGURL(value)) return false;
		}
		if (matchedCount === 0 || matchedCount !== expectedCount) return false;
	}
	if (SVG_STYLE_TEST_RE.test(markup)) {
		SVG_STYLE_COUNT_RE.lastIndex = 0;
		let expectedCount = 0;
		while (SVG_STYLE_COUNT_RE.exec(markup) !== null) expectedCount++;
		SVG_STYLE_ATTR_RE.lastIndex = 0;
		let matchedCount = 0;
		let match;
		while ((match = SVG_STYLE_ATTR_RE.exec(markup)) !== null) {
			matchedCount++;
			const value = match[1] ?? match[2] ?? "";
			if (value.includes("&") || value.includes("\\") || SVG_DANGEROUS_STYLE.test(value)) return false;
		}
		if (matchedCount === 0 || matchedCount !== expectedCount) return false;
	}
	return true;
}

function revokeRenderResultResources(data) {
	if (!data || typeof data !== "object") return;
	if (data.bitmap && typeof data.bitmap.close === "function") {
		try { data.bitmap.close(); } catch {}
		data.bitmap = null;
	}
	const images = data.images;
	if (!Array.isArray(images)) return;
	for (let i = 0; i < images.length; i++) {
		const url = images[i]?.url;
		if (typeof url === "string" && url.startsWith("blob:")) {
			try { URL.revokeObjectURL(url); } catch {}
			images[i].url = "";
		}
	}
}

async function prepareRenderPageResult(engine, data, isAborted = null) {
	if (!data || typeof data !== "object") return;
	const wasmBuffer = engineMemory?.buffer || null;
	if (data.bitmapMode && ArrayBuffer.isView(data.bitmapBytes) && data.bitmapBytes.byteLength > 0) {
		if (data.bitmapBytes.buffer === wasmBuffer) {
			const copy = new Uint8Array(data.bitmapBytes.byteLength);
			copy.set(new Uint8Array(data.bitmapBytes.buffer, data.bitmapBytes.byteOffset, data.bitmapBytes.byteLength));
			data.bitmapBytes = copy;
		}
		if (typeof createImageBitmap === "function") {
			try {
				const blob = new Blob([data.bitmapBytes], { type: data.bitmapMime || "image/png" });
				const bmp = await createImageBitmap(blob);
				if (isAborted?.()) {
					try { bmp.close(); } catch {}
					return;
				}
				data.bitmap = bmp;
				if (!(data.bitmapWidth > 0)) data.bitmapWidth = bmp.width;
				if (!(data.bitmapHeight > 0)) data.bitmapHeight = bmp.height;
			} catch {}
		}
		return;
	}
	const packed = data.__json;
	if (packed && typeof packed === "object") {
		for (const key of ["objects", "links"]) {
			const raw = packed[key];
			if (ArrayBuffer.isView(raw) && raw.byteLength >= LARGE_JSON_WORKER_PARSE_BYTES) {
				const text = utf8Decoder.decode(raw);
				data[key] = text ? JSON.parse(text) : [];
				delete packed[key];
			}
		}
	}
	const images = data.images;
	if (Array.isArray(images)) {
		const canCreateURL = !engine.transient && typeof URL?.createObjectURL === "function";
		for (let i = 0; i < images.length; i++) {
			const img = images[i];
			if (!img || img.url || !ArrayBuffer.isView(img.bytes) || !img.bytes.byteLength) continue;
			if (canCreateURL) {
				const blob = new Blob([img.bytes], { type: img.mime || "application/octet-stream" });
				img.url = URL.createObjectURL(blob);
				img.size = blob.size;
				delete img.bytes;
			} else {
				img.size = img.bytes.byteLength;
			}
		}
	}
	if (data.svgSafe || data.trustedSvg) {
		return;
	}
	if (typeof data.svg === "string" && data.svg) {
		if (isSVGMarkupSafeFast(data.svg)) data.svgSafe = true;
	} else if (ArrayBuffer.isView(data.__svgBytes) && data.__svgBytes.byteLength) {
		const decodedSvg = utf8Decoder.decode(data.__svgBytes);
		if (isSVGMarkupSafeFast(decodedSvg)) data.svgSafe = true;
		data.svg = decodedSvg;
		delete data.__svgBytes;
	}
}

function extractRenderFrame(payload) {
	if (!payload || typeof payload !== "object") return null;
	if (ArrayBuffer.isView(payload.__frame)) return payload.__frame;
	if (payload.data && typeof payload.data === "object" && ArrayBuffer.isView(payload.data.__frame)) return payload.data.__frame;
	return null;
}

function materializeFontBlobs(fonts, reader = null) {
	if (!Array.isArray(fonts) || !fonts.length) return fonts;
	let hasBlob = false;
	for (let i = 0; i < fonts.length; i++) {
		if (fonts[i]?.data instanceof Blob) {
			hasBlob = true;
			break;
		}
	}
	if (!hasBlob) return fonts;
	const syncReader = reader || new FileReaderSync();
	const out = new Array(fonts.length);
	for (let i = 0; i < fonts.length; i++) {
		const font = fonts[i];
		if (font?.data instanceof Blob) {
			out[i] = { ...font, data: new Uint8Array(syncReader.readAsArrayBuffer(font.data)) };
		} else {
			out[i] = font;
		}
	}
	return out;
}

function prepareRenderFramePayload(rawFrame) {
	if (!rawFrame || rawFrame.byteLength < 4) return null;
	const wasmBuffer = engineMemory?.buffer || null;
	const frame = rawFrame.buffer === wasmBuffer
		? new Uint8Array(rawFrame.buffer.slice(rawFrame.byteOffset, rawFrame.byteOffset + rawFrame.byteLength))
		: new Uint8Array(rawFrame.buffer, rawFrame.byteOffset, rawFrame.byteLength);
	const view = new DataView(frame.buffer, frame.byteOffset, frame.byteLength);
	const metaLen = view.getUint32(0, false);
	if (4 + metaLen > frame.byteLength) throw new Error("响应帧长度越界");
	const meta = JSON.parse(utf8Decoder.decode(frame.subarray(4, 4 + metaLen)));
	if (meta && typeof meta === "object" && meta.ok === false) return { error: meta };
	const data = typeof meta?.ok === "boolean" && meta.data && typeof meta.data === "object" ? meta.data : meta;
	const dataBase = data?.relativeOffsets ? 4 + metaLen : 0;
	let svgSafe = Boolean(data?.svgSafe || data?.trustedSvg || meta?.trustedSvg);
	let decodedSvg = null;
	if (!svgSafe && data && typeof data.svgOffset === "number" && typeof data.svgLength === "number" && data.svgLength > 0) {
		const svgStart = dataBase + data.svgOffset;
		if (svgStart >= dataBase && svgStart + data.svgLength <= frame.byteLength) {
			const checkedSvg = utf8Decoder.decode(frame.subarray(svgStart, svgStart + data.svgLength));
			if (isSVGMarkupSafeFast(checkedSvg)) svgSafe = true;
			decodedSvg = checkedSvg;
		}
	}
	if (data && typeof data === "object") {
		for (const [offsetKey, lenKey, field] of [
			["objectsOffset", "objectsLength", "objects"],
			["linksOffset", "linksLength", "links"],
		]) {
			if (typeof data[offsetKey] === "number" && typeof data[lenKey] === "number" && data[lenKey] >= LARGE_JSON_WORKER_PARSE_BYTES) {
				const off = dataBase + data[offsetKey], len = data[lenKey];
				if (off >= dataBase && off + len <= frame.byteLength) {
					const text = utf8Decoder.decode(frame.subarray(off, off + len));
					data[field] = text ? JSON.parse(text) : [];
					delete data[offsetKey];
					delete data[lenKey];
				}
			}
		}
	}
	const transfer = frame.byteLength && frame.buffer instanceof ArrayBuffer && frame.buffer !== wasmBuffer && frame.byteOffset === 0 && frame.byteLength === frame.buffer.byteLength ? [frame.buffer] : [];
	return { frame, meta, svgSafe, svg: decodedSvg, transfer };
}

function zeroBuffer(value) {
	if (ArrayBuffer.isView(value)) new Uint8Array(value.buffer, value.byteOffset, value.byteLength).fill(0);
	else if (value instanceof ArrayBuffer) new Uint8Array(value).fill(0);
}

function collectSecretBuffers(value, out) {
	if (!value) return;
	if (ArrayBuffer.isView(value) || value instanceof ArrayBuffer) {
		out.push(value);
		return;
	}
	if (typeof value !== "object") return;
	for (const key of ["password", "outputPassword", "key", "keyPassword"]) {
		if (value[key]) collectSecretBuffers(value[key], out);
	}
	if (value.credentials && typeof value.credentials === "object") collectSecretBuffers(value.credentials, out);
	if (value.encryption && typeof value.encryption === "object") collectSecretBuffers(value.encryption, out);
}

function collectCallSecrets(name, args) {
	const out = [];
	if (!Array.isArray(args)) return out;
	if (name === "ofdgoOpen") collectSecretBuffers(args[3], out);
	else if (name === "ofdgoOpenSource") collectSecretBuffers(args[2], out);
	else if (name === "ofdgoLoadImport" || name === "ofdgoSaveSigned" || name === "ofdgoConvertFile") collectSecretBuffers(args[1], out);
	else if (name === "ofdgoImportPagesFromInput" || name === "ofdgoImportDocumentsFromInput") collectSecretBuffers(args[3], out);
	else if (name === "ofdgoConvertBatch") {
		collectSecretBuffers(args[1], out);
		if (Array.isArray(args[0])) {
			for (let i = 0; i < args[0].length; i++) {
				const item = args[0][i];
				if (item && typeof item === "object") {
					collectSecretBuffers(item, out);
					if (item.options && typeof item.options === "object") collectSecretBuffers(item.options, out);
				}
			}
		}
	}
	else if (name === "ofdgoSetEncryption") collectSecretBuffers(args[0], out);
	else if (name === "ofdgoExportDocument" || name === "ofdgoExportPage" || name === "ofdgoExportVersion" || name === "ofdgoSaveDocument" || name === "ofdgoSaveSnapshot") {
		for (const arg of args) {
			if (isPlainOptionsObject(arg)) collectSecretBuffers(arg, out);
		}
	} else if (name === "ofdgoToolMerge" || name === "ofdgoToolStitch") {
		if (Array.isArray(args[0])) {
			for (let i = 0; i < args[0].length; i++) collectSecretBuffers(args[0][i], out);
		}
		collectSecretBuffers(args[1], out);
	} else if (name === "ofdgoToolProbe" || name === "ofdgoToolSplit" || name === "ofdgoToolExtract") {
		collectSecretBuffers(args[1], out);
	} else if (name === "ofdgoToolThumb") {
		collectSecretBuffers(args[2], out);
	}
	return out;
}

function isPlainOptionsObject(value) {
	return Boolean(value && typeof value === "object" && !Array.isArray(value) && !ArrayBuffer.isView(value) && !(value instanceof Blob));
}

function collectTransferables(data) {
	if (!data || typeof data !== "object") return [];
	const transfer = [];
	const seen = new Set();
	const wasmBuffer = engineMemory?.buffer || null;
	const addView = (owner, key) => {
		let view = owner?.[key];
		if (!view || !ArrayBuffer.isView(view) || !view.byteLength) return;
		const buf = view.buffer;
		if (!(buf instanceof ArrayBuffer) || buf === wasmBuffer || seen.has(buf) || view.byteOffset !== 0 || view.byteLength !== buf.byteLength) {
			const detached = new Uint8Array(view.byteLength);
			detached.set(new Uint8Array(buf, view.byteOffset, view.byteLength));
			owner[key] = detached;
			view = detached;
		}
		seen.add(view.buffer);
		transfer.push(view.buffer);
	};
	addView(data, "bytes");
	addView(data, "bitmapBytes");
	addView(data, "__svgBytes");
	addView(data, "thumb");
	addView(data, "data");
	addView(data, "fontData");
	if (typeof ImageBitmap === "function" && data.bitmap instanceof ImageBitmap && !seen.has(data.bitmap)) {
		seen.add(data.bitmap);
		transfer.push(data.bitmap);
	}
	const packed = data.__json;
	if (packed && typeof packed === "object") {
		for (const key in packed) {
			if (Object.prototype.hasOwnProperty.call(packed, key)) addView(packed, key);
		}
	}
	const images = data.images;
	if (Array.isArray(images)) {
		for (let i = 0; i < images.length; i++) {
			if (images[i]) {
				addView(images[i], "bytes");
				addView(images[i], "thumb");
			}
		}
	}
	const files = data.files;
	if (Array.isArray(files)) {
		for (let i = 0; i < files.length; i++) {
			if (files[i]) {
				addView(files[i], "bytes");
				addView(files[i], "thumb");
			}
		}
	}
	const parts = data.parts;
	if (Array.isArray(parts)) {
		for (let i = 0; i < parts.length; i++) {
			if (parts[i]) addView(parts[i], "bytes");
		}
	}
	const fonts = data.fonts;
	if (Array.isArray(fonts)) {
		for (let i = 0; i < fonts.length; i++) {
			if (fonts[i]) addView(fonts[i], "data");
		}
	}
	return transfer;
}

function createYielder(signal, cancelFlag = null) {
	const channel = new MessageChannel();
	const queue = [];
	let closed = false;
	const runItem = (item, forceAborted) => {
		if (!item || item.settled) return;
		item.settled = true;
		const aborted = forceAborted || readCancelFlag(cancelFlag) || !!signal?.aborted;
		try {
			if (!forceAborted) item.before?.();
			item.done(item.err?.message || "", aborted);
		} catch (callbackErr) {
			try { item.done(callbackErr?.message || item.err?.message || "操作失败", aborted); } catch {}
		}
	};
	const flush = forceAborted => {
		while (queue.length) runItem(queue.shift(), forceAborted);
	};
	const onAbort = () => {
		writeCancelFlag(cancelFlag);
		flush(true);
	};
	signal?.addEventListener("abort", onAbort, { once: true });
	channel.port1.onmessage = () => {
		if (queue.length) runItem(queue.shift(), false);
	};
	return {
		yield(done, err, before) {
			if (typeof done !== "function") return;
			const aborted = closed || readCancelFlag(cancelFlag) || !!signal?.aborted;
			if (aborted) {
				try { done(err?.message || "", true); } catch {}
				return;
			}
			const item = { done, err, before, settled: false };
			queue.push(item);
			try {
				channel.port2.postMessage(null);
			} catch (postErr) {
				const idx = queue.indexOf(item);
				if (idx >= 0) queue.splice(idx, 1);
				item.err = postErr || err;
				runItem(item, readCancelFlag(cancelFlag) || !!signal?.aborted);
			}
		},
		close() {
			if (closed) return;
			closed = true;
			signal?.removeEventListener("abort", onAbort);
			flush(true);
			channel.port1.onmessage = null;
			channel.port1.close();
			channel.port2.close();
		}
	};
}

function createCheckpoint(id, cancelFlag, ensureYielder) {
	if (isAtomicFlag(cancelFlag)) {
		return { id, flag: cancelFlag };
	}
	return {
		id,
		flag: cancelFlag,
		yield: done => ensureYielder().yield(done),
	};
}

function cancelEngineOperation(engine, id) {
	const entry = engine.operations.get(id);
	if (entry) {
		writeCancelFlag(entry.flag);
		entry.controller.abort();
	}
	if (typeof globalThis.ofdgoEngineCancel === "function") {
		try { globalThis.ofdgoEngineCancel(engine.id, id); } catch {}
	}
}

function requestFont(engine, id, signal, name, done) {
	const fontRequests = engine.fontRequests;
	let settled = false;
	const finish = (bytes, error, aborted) => {
		if (settled) return;
		settled = true;
		signal?.removeEventListener("abort", cancel);
		fontRequests.delete(request);
		try { done(bytes, error, aborted); } catch {}
	};
	const cancel = () => finish(null, "", true);
	const request = ++fontSequence;
	if (signal?.aborted) { finish(null, "", true); return; }
	try {
		signal?.addEventListener("abort", cancel, { once: true });
		fontRequests.set(request, result => {
			try {
				let bytes = result?.bytes ?? null;
				if (bytes instanceof Blob) bytes = new Uint8Array(new FileReaderSync().readAsArrayBuffer(bytes));
				finish(bytes, result?.error || "", !!(result?.aborted || signal?.aborted));
			} catch (err) {
				finish(null, err?.message || "字体加载失败", !!signal?.aborted);
			}
		});
		self.postMessage({ engineID: engine.id, id, type: "font", request, name });
	} catch (err) {
		finish(null, err?.message || "字体请求失败", !!signal?.aborted);
	}
}

function dispatchToolStreamFile(engine, id, signal, cancelFlag, fileObj, done) {
	const fileRequests = engine.fileRequests;
	let settled = false;
	const finish = (error, aborted) => {
		if (settled) return;
		settled = true;
		signal?.removeEventListener("abort", cancel);
		fileRequests.delete(request);
		if (typeof done === "function") {
			try { done(error || "", !!aborted); } catch {}
		}
	};
	const cancel = () => finish("", true);
	const request = ++toolFileSequence;
	if (signal?.aborted || readCancelFlag(cancelFlag)) {
		finish("", true);
		return;
	}
	try {
		const rawBytes = fileObj?.bytes;
		const wasmBuffer = engineMemory?.buffer || null;
		let bytes = new Uint8Array(0);
		if (ArrayBuffer.isView(rawBytes) && rawBytes.byteLength > 0) {
			if (rawBytes.buffer instanceof ArrayBuffer && rawBytes.buffer !== wasmBuffer && rawBytes.byteOffset === 0 && rawBytes.byteLength === rawBytes.buffer.byteLength) {
				bytes = rawBytes instanceof Uint8Array ? rawBytes : new Uint8Array(rawBytes.buffer);
			} else {
				bytes = new Uint8Array(rawBytes.byteLength);
				bytes.set(new Uint8Array(rawBytes.buffer, rawBytes.byteOffset, rawBytes.byteLength));
			}
		} else if (rawBytes instanceof ArrayBuffer && rawBytes.byteLength > 0) {
			bytes = rawBytes === wasmBuffer ? new Uint8Array(rawBytes.slice(0)) : new Uint8Array(rawBytes);
		}
		signal?.addEventListener("abort", cancel, { once: true });
		fileRequests.set(request, result => {
			finish(result?.error || "", !!(result?.aborted || signal?.aborted || readCancelFlag(cancelFlag)));
		});
		const transfer = bytes.byteLength > 0 ? [bytes.buffer] : [];
		self.postMessage({
			engineID: engine.id,
			id,
			type: "tool-file",
			request,
			file: {
				name: String(fileObj?.name || "output"),
				extension: String(fileObj?.extension || ""),
				mime: String(fileObj?.mime || "application/octet-stream"),
				size: bytes.byteLength,
				bytes,
			},
		}, transfer);
	} catch (err) {
		finish(err?.message || "写入文件失败", !!signal?.aborted);
	}
}

function trimUnchangedEditObjects(name, data) {
	if (!data || typeof data !== "object") return;
	if (name === "ofdgoPageObjects" || name === "ofdgoListPageObjects" || name === "ofdgoRenderPage") return;
	const changes = data.changes;
	if (!changes || changes.all || !Array.isArray(changes.pages) || !Array.isArray(data.pages)) return;
	const changed = new Set(changes.pages);
	for (let i = 0; i < data.pages.length; i++) {
		const page = data.pages[i];
		if (page && typeof page === "object" && !changed.has(i) && Array.isArray(page.objects)) {
			delete page.objects;
		}
	}
}

async function availableOutput(directory, base, format) {
	for (let suffix = 0; ; suffix++) {
		const stem = suffix ? `${base} (${suffix + 1})` : base;
		const name = format.paged ? stem : `${stem}.${format.extension}`;
		try {
			await directory.getFileHandle(name);
		} catch (err) {
			if (err.name === "NotFoundError") return { stem, name };
			if (err.name !== "TypeMismatchError") throw err;
		}
	}
}

async function handleBatchMessage(engine, { id, name, args }) {
	const operations = engine.operations;
	const postMessage = (data, transfer) => self.postMessage({ ...data, engineID: engine.id }, transfer);
	const operationEntry = operations.get(id);
	const signal = operationEntry.controller.signal;
	const cancelFlag = operationEntry.flag;
	const isAborted = () => Boolean(signal.aborted || readCancelFlag(cancelFlag));
	const throwIfAborted = () => {
		if (isAborted()) throw new DOMException("转换已取消", "AbortError");
	};
	const yielder = createYielder(signal, cancelFlag);
	const checkpoint = createCheckpoint(id, cancelFlag, () => yielder);
	const finish = (done, err) => yielder.yield(done, err);
	const reader = new FileReaderSync();
	const read = file => (offset, size) => new Uint8Array(reader.readAsArrayBuffer(file.slice(offset, offset + size)));
	let output = null;
	let chunks = [];
	let files = [];
	let directory = null;
	let created = null;
	let root = null;
	let current = null;
	let size = 0;
	const secrets = collectCallSecrets(name, args);
	const write = (bytes, done) => {
		try {
			if (isAborted()) return finish(done);
			size += bytes.byteLength;
			if (output) Promise.resolve().then(() => output.write(bytes)).then(() => finish(done), err => finish(done, err));
			else { chunks.push(new Blob([bytes])); finish(done); }
		} catch (err) {
			finish(done, err);
		}
	};
	try {
		throwIfAborted();
		let payload;
		if (name === "ofdgoConvertFile") {
			const [file, options, fonts, destination] = args;
			engine.outputFormats ||= decodeWASMPayload(await globalThis.ofdgoEngineCall(engine.id, "ofdgoOutputFormats", null)).data;
			const format = engine.outputFormats.find(item => item.value === options.format);
			if (!format) throw new Error("不支持此格式");
			root = destination;
			const base = options.base.replace(/[<>:"/\\|?*\x00-\x1f]/g, "_").replace(/[. ]+$/g, "") || "document";
			const target = root ? await navigator.locks.request("ofdgo-convert-output", { signal }, async () => {
				throwIfAborted();
				const target = await availableOutput(root, base, format);
				if (format.paged) directory = await root.getDirectoryHandle(target.name, { create: true });
				else { await root.getFileHandle(target.name, { create: true }); directory = root; }
				created = target.name;
				postMessage({ id, type: "output", name: created });
				return target;
			}) : { stem: base, name: format.paged ? base : `${base}.${format.extension}` };
			const boundary = async (action, pageName) => {
				throwIfAborted();
				if (action === "open") {
					const fileName = format.paged ? pageName : target.name;
					current = { name: format.paged ? `${target.stem}/${pageName}` : fileName, mime: format.mime };
					chunks = [];
					if (directory) {
						const handle = await directory.getFileHandle(fileName, { create: true });
						if (!format.paged) {
							created = fileName;
							postMessage({ id, type: "output", name: created });
						}
						current.handle = handle;
						output = await handle.createWritable();
					}
				} else {
					if (output) { await output.close(); output = null; }
					if (options.archive) current.file = current.handle ? await current.handle.getFile() : new File(chunks, pageName, { type: format.mime });
					delete current.handle;
					files.push(current);
					chunks = [];
				}
			};
			const resolvedFonts = materializeFontBlobs(fonts, reader);
			payload = await globalThis.ofdgoEngineCall(engine.id, "ofdgoConvertFile", checkpoint, read(file), file.size, options, write,
				(phase, completed, total, done) => {
					try { postMessage({ id, type: "conversion", phase, completed, total, ...memoryMetrics() }); } catch {}
					finish(done);
				},
				(action, pageName, done) => Promise.resolve().then(() => boundary(action, pageName)).then(() => finish(done), err => finish(done, err)),
				checkpoint, resolvedFonts, (name, done) => requestFont(engine, id, signal, name, done));
		} else {
			const [entries, handle, compression] = args;
			if (handle) output = await handle.createWritable();
			payload = await globalThis.ofdgoEngineCall(engine.id, "ofdgoPackFiles", checkpoint, entries.map(entry => ({ name: entry.name, size: entry.file.size })),
				index => read(entries[index].file), write,
				(completed, total, done) => {
					try { postMessage({ id, type: "conversion", phase: "pack", completed, total, ...memoryMetrics() }); } catch {}
					finish(done);
				},
				checkpoint, compression);
		}
		throwIfAborted();
		const result = decodeWASMPayload(payload);
		if (!result.ok) throw Object.assign(new Error(result.error), { code: result.code });
		if (name === "ofdgoPackFiles") {
			if (output) { await output.close(); output = null; }
			else result.data.blob = new Blob(chunks, { type: "application/zip" });
		} else {
			if (result.data.unchanged && !result.data.bytes) {
				if (output) { await output.abort(); output = null; }
				if (root && created) { await root.removeEntry(created, { recursive: true }); created = null; }
				files = [];
			}
			result.data.files = files;
		}
		result.data.size = size;
		operations.delete(id);
		postMessage({ id, ...result, ...memoryMetrics(true) });
	} catch (err) {
		await output?.abort().catch(() => {});
		const aborted = isAborted();
		let message = aborted ? "转换已取消" : err.message;
		if (root && created) {
			try { await root.removeEntry(created, { recursive: true }); }
			catch (cleanupError) { message += `；清理失败：${cleanupError.message}`; }
		}
		postMessage({ id, ok: false, error: message, code: err.code, canceled: aborted, ...memoryMetrics(true) });
	} finally {
		for (const buf of secrets) zeroBuffer(buf);
		yielder.close();
		operations.delete(id);
	}
}
async function handleMessage(engine, { id, name, args }) {
	const operations = engine.operations;
	const postMessage = (data, transfer) => self.postMessage({ ...data, engineID: engine.id }, transfer);
	let output;
	let saveFile;
	let saveStamp;
	let yielder;
	let renderResultData = null;
	const secrets = collectCallSecrets(name, args);
	const operationEntry = operations.get(id);
	const signal = operationEntry?.controller.signal;
	const cancelFlag = operationEntry?.flag || new Uint8Array(1);
	const isAborted = () => Boolean(signal?.aborted || readCancelFlag(cancelFlag));
	const throwIfAborted = () => {
		if (isAborted()) throw new DOMException("操作已取消", "AbortError");
	};
	const ensureYielder = () => (yielder ||= createYielder(signal, cancelFlag));
	const checkpoint = createCheckpoint(id, cancelFlag, ensureYielder);
	if (isAborted()) {
		for (const buf of secrets) zeroBuffer(buf);
		operations.delete(id);
		postMessage({ id, ok: false, error: "操作已取消", canceled: true, ...memoryMetrics() });
		return;
	}
	const cancellable = ["ofdgoPreparePrint", "ofdgoLayoutPrint", "ofdgoPrintSide", "ofdgoPrintHTML", "ofdgoPrintPDF", "ofdgoPagesText", "ofdgoResources", "ofdgoPrepareSave", "ofdgoSaveSnapshot", "ofdgoImportDocuments", "ofdgoImportDocumentsFromInput", "ofdgoImportImages", "ofdgoExportImages", "ofdgoOpenSource", "ofdgoExportPage", "ofdgoExportDocument", "ofdgoExportAttachment", "ofdgoExportResource", "ofdgoExportMedia", "ofdgoExportVersion", "ofdgoSaveDocument", "ofdgoSaveSigned", "ofdgoImportPages", "ofdgoImportPagesFromInput", "ofdgoProcessFonts"].includes(name);
	const importing = name === "ofdgoImportPages" || name === "ofdgoImportPagesFromInput" || name === "ofdgoImportImages" || name === "ofdgoImportDocuments" || name === "ofdgoImportDocumentsFromInput";
	const converting = name === "ofdgoOpenSource";
	const processingFonts = name === "ofdgoProcessFonts";
	const saving = name === "ofdgoSaveDocument" || name === "ofdgoSaveSnapshot" || name === "ofdgoSaveSigned";
	const resources = ["ofdgoPreparePrint", "ofdgoLayoutPrint", "ofdgoPrintSide", "ofdgoPagesText", "ofdgoResources", "ofdgoPrepareSave"].includes(name);
	const searching = name === "ofdgoSearchPage" || name === "ofdgoSearchPages";
	try {
		throwIfAborted();
		if (["ofdgoOpen", "ofdgoOpenSource", "ofdgoLoadImport", "ofdgoImportPagesFromInput", "ofdgoImportDocumentsFromInput"].includes(name) && args[0] instanceof Blob) {
			const source = { file: args[0] }, reader = new FileReaderSync();
			if (name === "ofdgoOpen" || name === "ofdgoOpenSource") engine.source = source;
			args[0] = { size: source.file.size, read: (offset, size) => new Uint8Array(reader.readAsArrayBuffer(source.file.slice(offset, offset + size))) };
		}
		if (name === "ofdgoOpen" || name === "ofdgoOpenSource") {
			args[1] = materializeFontBlobs(args[1]);
		} else if (name === "ofdgoConfigure" || name === "ofdgoSetBatchFonts") {
			args[0] = materializeFontBlobs(args[0]);
		}
		if (name === "ofdgoDetectFormat") {
			const file = args[0], reader = new FileReaderSync();
			args = [(offset, size) => new Uint8Array(reader.readAsArrayBuffer(file.slice(offset, offset + size))), file.size, done => ensureYielder().yield(done)];
		}
		if (name === "ofdgoChangeAttachment" && (args[0] === "add" || args[0] === "replace")) {
			const files = args[3], reader = new FileReaderSync();
			args[3] = index => {
				try { return { bytes: new Uint8Array(reader.readAsArrayBuffer(files[index])) }; }
				catch (err) { return { error: err.message }; }
			};
		}
		if (name === "ofdgoChangeResource" && (args[0] === "add" || args[0] === "replace")) {
			args[4] = new Uint8Array(new FileReaderSync().readAsArrayBuffer(args[4]));
		}
		if (name === "ofdgoImagePreview" && args[0] instanceof Blob) args[0] = new Uint8Array(new FileReaderSync().readAsArrayBuffer(args[0]));
		if (name === "ofdgoToolProbe" || name === "ofdgoToolThumb" || name === "ofdgoToolSplit" || name === "ofdgoToolExtract") {
			if (args[0] instanceof Blob) {
				const file = args[0], reader = new FileReaderSync();
				args[0] = { size: file.size, read: (offset, size) => new Uint8Array(reader.readAsArrayBuffer(file.slice(offset, offset + size))) };
			}
		}
		if (name === "ofdgoToolMerge" || name === "ofdgoToolStitch") {
			if (Array.isArray(args[0])) {
				const reader = new FileReaderSync();
				args[0] = args[0].map(entry => {
					if (entry && entry.input instanceof Blob) {
						const file = entry.input;
						return { ...entry, input: { size: file.size, read: (offset, size) => new Uint8Array(reader.readAsArrayBuffer(file.slice(offset, offset + size))) } };
					}
					return entry;
				});
			}
		}
		if ((name === "ofdgoToolSplit" || name === "ofdgoToolStitch" || name === "ofdgoToolExtract") && isPlainOptionsObject(args[1]) && args[1].streamToCallback === true) {
			const onFile = fileObj => new Promise((resolve, reject) => {
				dispatchToolStreamFile(engine, id, signal, cancelFlag, fileObj, (errMsg, aborted) => {
					if (aborted) reject(new DOMException("已取消", "AbortError"));
					else if (errMsg) reject(new Error(errMsg));
					else resolve();
				});
			});
			args[1] = { ...args[1], onFile };
		}
		if (name === "ofdgoImportImages") {
			const files = args[0], reader = new FileReaderSync();
			args[0] = files.map(file => file.name);
			args.push(index => {
				try { return { bytes: new Uint8Array(reader.readAsArrayBuffer(files[index])) }; }
				catch (err) { return { error: err.message }; }
			});
		}
		const chunks = [];
		let size = 0;
		if (cancellable) {
			const finish = (done, err, commit = false) => ensureYielder().yield(done, err, () => {
				if (commit && !isAborted() && !err) operations.delete(id);
			});
			if (resources) {
				args.push(done => finish(done));
			} else if (importing || converting) {
				args.push((phase, completed, total, done) => {
					try { postMessage({ id, type: importing ? "import" : "conversion", phase, completed, total }); } catch {}
					finish(done, null, importing && phase === "commit");
				});
				if (converting) args.push((name, done) => requestFont(engine, id, signal, name, done));
			} else if (processingFonts) {
				args.push((phase, completed, total, done) => {
					try { postMessage({ id, type: "fonts", phase, completed, total }); } catch {}
					finish(done);
				});
			} else {
				const destination = args.pop();
				const file = destination?.fileHandle || destination;
				saveFile = file;
				saveStamp = destination?.saveStamp;
				const compression = ((saving && name !== "ofdgoSaveSigned" && args.length > 1) || (name === "ofdgoExportVersion" && args.length > 1)) && isPlainOptionsObject(args.at(-1)) ? args.pop() : null;
				const indices = saving ? args.shift() : null;
				if (file) output = await file.createWritable();
				throwIfAborted();
				args.push((bytes, done) => {
					try {
						if (isAborted()) {
							finish(done);
							return;
						}
						size += bytes.length;
						if (output) {
							Promise.resolve().then(() => output.write(bytes)).then(() => finish(done), (err) => finish(done, err));
						} else {
							chunks.push(new Blob([bytes]));
							finish(done);
						}
					} catch (err) {
						finish(done, err);
					}
				});
				if (name === "ofdgoExportDocument") {
					args.push((completed, total, done) => {
						try { postMessage({ id, type: "export", stage: "pages", completed, total }); } catch {}
						finish(done);
					});
				} else if (name === "ofdgoExportVersion") {
					args.push((phase, completed, total, done) => {
						try { postMessage({ id, type: "export", stage: "prepare", phase, completed, total }); } catch {}
						finish(done);
					}, compression || {mode: 0}, done => finish(done));
				} else if (name === "ofdgoPrintPDF" || name === "ofdgoPrintHTML") {
					args.push(done => finish(done));
				} else if (saving) {
					args.push((phase, completed, total, done) => {
						try { postMessage({ id, type: "export", stage: "prepare", phase, completed, total }); } catch {}
						finish(done);
					});
					if (compression || name === "ofdgoSaveSnapshot") args.push(indices, compression || {mode: 0}, done => finish(done));
					else if (indices != null) args.push(indices);
				}
				if (name === "ofdgoExportPage" || name === "ofdgoExportDocument") args.push(done => finish(done));
			}
		}
		if ((engine.convertingSource || engine.hasSource && name === "ofdgoSaveDocument") && name !== "ofdgoOpenSource" && name !== "ofdgoSaveSnapshot") {
			engine.activeSourceOp = { id, signal, ensureYielder };
			if (!engine.sourceContextBound) {
				const context = await globalThis.ofdgoEngineCall(engine.id, "ofdgoSourceContext", null, (phase, completed, total, done) => {
					const op = engine.activeSourceOp;
					try { self.postMessage({ engineID: engine.id, id: op?.id, type: "conversion", phase, completed, total }); } catch {}
					if (op) op.ensureYielder().yield(done);
					else try { done("", false); } catch {}
				}, (fontName, done) => {
					const op = engine.activeSourceOp;
					requestFont(engine, op?.id, op?.signal, fontName, done);
				});
				const active = decodeWASMPayload(context).data === true;
				engine.convertingSource = active;
				engine.sourceContextBound = active;
			}
		}
		const started = name === "ofdgoOpen" || name === "ofdgoRenderPage" ? performance.now() : null;
		const payload = await globalThis.ofdgoEngineCall(engine.id, name, checkpoint, ...args);
		throwIfAborted();
		if (name === "ofdgoRenderPage") {
			const rawFrame = extractRenderFrame(payload);
			if (rawFrame) {
				const packed = prepareRenderFramePayload(rawFrame);
				if (packed?.error) {
					postMessage({ id, ...packed.error, ...memoryMetrics() });
					return;
				}
				if (packed) {
					const message = { id, ok: true, __frame: packed.frame, __frameMeta: packed.meta, ...memoryMetrics() };
					if (packed.svgSafe) message.__frameSvgSafe = true;
					if (packed.svg !== null) message.__frameSvg = packed.svg;
					if (started !== null) message.elapsed = performance.now() - started;
					postMessage(message, packed.transfer);
					return;
				}
			}
		}
		const result = decodeWASMPayload(payload);
		if (result.ok && name === "ofdgoOpenSource") { engine.convertingSource = engine.hasSource = true; engine.sourceContextBound = false; }
		if (result.ok && (name === "ofdgoOpen" || name === "ofdgoCreateDocument" || name === "ofdgoImportImages" && Number(args[2]) < 0)) { engine.convertingSource = engine.hasSource = false; engine.sourceContextBound = false; }
		if (result.ok && (name === "ofdgoCreateDocument" || name === "ofdgoImportImages" && Number(args[2]) < 0)) engine.source = null;
		if (result.ok && name === "ofdgoLoadSource" && result.data.done) { engine.convertingSource = false; engine.sourceContextBound = false; }
		if (result.ok && name === "ofdgoRenderPage") {
			renderResultData = result.data;
			await prepareRenderPageResult(engine, result.data, isAborted);
			if (isAborted()) {
				revokeRenderResultResources(result.data);
				renderResultData = null;
				throwIfAborted();
			}
		}
		if (started !== null && result.ok) result.elapsed = performance.now() - started;
		if (cancellable && !importing && !converting && !processingFonts && !resources && result.ok) {
			result.data.size = size;
			if (name !== "ofdgoExportMedia" && name !== "ofdgoPrintPDF" && name !== "ofdgoPrintHTML") postMessage({ id, type: "export", stage: "save" });
			if (output) {
				if (saveStamp) {
					const current = await saveFile.getFile();
					if (current.size !== saveStamp.size || current.lastModified !== saveStamp.modified) throw new Error("文件已被修改，请另存");
				}
				throwIfAborted();
				operations.delete(id);
				await output.close();
			} else {
				result.data.blob = new Blob(chunks, { type: result.data.mime });
			}
		} else if (output) {
			await output.abort();
		}
		output = null;
		if (result.ok) trimUnchangedEditObjects(name, result.data);
		const transfer = collectTransferables(result.data);
		const flushMetrics = MEMORY_FLUSH_OPERATIONS.has(name) || !result.ok;
		postMessage({ id, ...result, ...memoryMetrics(flushMetrics) }, transfer);
		renderResultData = null;
	} catch (err) {
		if (renderResultData) {
			revokeRenderResultResources(renderResultData);
			renderResultData = null;
		}
		await output?.abort().catch(() => {});
		const result = { id, ok: false, error: err.message, errorName: err.name, ...memoryMetrics(true) };
		if (isAborted()) {
			result.error = resources || searching ? "查询已取消" : importing ? "导入已取消" : converting ? "转换已取消" : processingFonts ? "处理已取消" : cancellable ? "导出已取消" : "操作已取消";
			result.canceled = true;
		}
		postMessage(result);
	} finally {
		if (engine.activeSourceOp?.id === id) engine.activeSourceOp = null;
		for (const buf of secrets) zeroBuffer(buf);
		yielder?.close();
		operations.delete(id);
	}
}

function exitWASM(err) {
	runtime.reject(err || new Error("引擎运行中断"));
	self.postMessage({ type: "exit", error: err?.message || "引擎运行中断" });
	self.close();
}

async function loadWASM(payload) {
	const go = new Go();
	let instance;
	if (payload instanceof WebAssembly.Module) {
		instance = await WebAssembly.instantiate(payload, go.importObject);
	} else {
		const url = typeof payload === "string" && payload ? payload : "./ofdgo.wasm";
		const res = await fetch(url);
		if (!res.ok) throw new Error(`加载引擎失败 (${res.status})`);
		const ct = (res.headers.get("Content-Type") || "").toLowerCase();
		if (typeof WebAssembly.instantiateStreaming === "function" && (!ct || ct.includes("application/wasm"))) {
			try {
				({ instance } = await WebAssembly.instantiateStreaming(res, go.importObject));
			} catch {
				const retry = await fetch(url);
				if (!retry.ok) throw new Error(`加载引擎失败 (${retry.status})`);
				({ instance } = await WebAssembly.instantiate(await retry.arrayBuffer(), go.importObject));
			}
		} else {
			({ instance } = await WebAssembly.instantiate(await res.arrayBuffer(), go.importObject));
		}
	}
	engineMemory = instance.exports.mem;
	self.postMessage({ type: "progress", phase: "start", text: "正在启动引擎", percent: 58 });
	go.run(instance).then(exitWASM, exitWASM);
	if (!go.exited) {
		runtime.resolve();
	}
}

runtimeReady.catch(() => {});
self.onmessage = ({ data }) => {
	if (data.type === "module") {
		if (wasmModuleStarted) return;
		wasmModuleStarted = true;
		if (data.error) exitWASM(new Error(data.error));
		else loadWASM(data.module || data.url || "./ofdgo.wasm").catch(exitWASM);
		return;
	}
	if (data.type === "cancel-buffer") {
		if (typeof SharedArrayBuffer === "function" && data.buffer instanceof SharedArrayBuffer) {
			sharedCancelBuffer = data.buffer;
		}
		return;
	}
	const engineID = data.engineID;
	if (typeof engineID !== "string" || !engineID) {
		self.postMessage({ engineID, id: data.id, ok: false, error: "缺少引擎标识" });
		return;
	}
	if (data.type === "open") {
		if (engines.has(engineID)) {
			self.postMessage({ engineID, type: "exit", error: "引擎实例已存在" });
			return;
		}
		const engine = { id: engineID, transient: !!data.transient, operations: new Map(), fontRequests: new Map(), fileRequests: new Map(), active: new Set(), closed: false, outputFormats: null, sourceContextBound: false, activeSourceOp: null };
		engines.set(engineID, engine);
		engine.init = engine.pending = runtimeReady.then(async () => {
			if (engine.closed) return;
			const opened = decodeWASMPayload(globalThis.ofdgoEngineOpen(engineID));
			if (!opened.ok) throw new Error(opened.error);
			const backends = decodeWASMPayload(await globalThis.ofdgoEngineCall(engineID, "ofdgoRenderBackends", null));
			if (!backends.ok) throw new Error(backends.error);
			if (!engine.closed) self.postMessage({ engineID, type: "ready", backends: backends.data, ...memoryMetrics(true) });
		}).catch(error => {
			engine.closed = true;
			self.postMessage({ engineID, type: "exit", error: error.message });
		});
		return;
	}
	const engine = engines.get(engineID);
	if (!engine && data.type === "close") {
		self.postMessage({ engineID, type: "closed" });
		return;
	}
	if (!engine || engine.closed && data.type !== "close") {
		self.postMessage({ engineID, id: data.id, ok: false, error: "引擎未找到或已关闭" });
		return;
	}
	if (data.type === "close") {
		engine.closed = true;
		for (const opId of [...engine.operations.keys()]) cancelEngineOperation(engine, opId);
		for (const resolve of [...engine.fontRequests.values()]) resolve({ bytes: null, error: "", aborted: true });
		engine.fontRequests.clear();
		for (const resolve of [...engine.fileRequests.values()]) resolve({ error: "", aborted: true });
		engine.fileRequests.clear();
		engine.pending.catch(() => {}).then(async () => {
			await Promise.allSettled([...engine.active]);
			await runtimeReady;
			globalThis.ofdgoEngineClose(engineID);
		}).catch(() => {}).finally(() => {
			engines.delete(engineID);
			self.postMessage({ engineID, type: "closed" });
		});
		return;
	}
	if (data.type === "font") {
		engine.fontRequests.get(data.request)?.(data);
		engine.fontRequests.delete(data.request);
		return;
	}
	if (data.type === "tool-file-ack") {
		engine.fileRequests.get(data.request)?.(data);
		engine.fileRequests.delete(data.request);
		return;
	}
	if (data.type === "source") {
		if (engine.source && data.file instanceof Blob && data.file.size === engine.source.file.size) engine.source.file = data.file;
		return;
	}
	if (data.type === "cancel") {
		cancelEngineOperation(engine, data.id);
		return;
	}
	engine.operations.set(data.id, { controller: new AbortController(), flag: createCancelFlag(data) });
	if (data.name === "ofdgoSaveSnapshot") {
		engine.init.then(() => {
			if (engine.closed) {
				engine.operations.delete(data.id);
				self.postMessage({ engineID, id: data.id, ok: false, error: "引擎未找到或已关闭", ...memoryMetrics() });
				return;
			}
			const operation = handleMessage(engine, data).catch(error => {
				engine.operations.delete(data.id);
				self.postMessage({ engineID, id: data.id, ok: false, error: error.message, ...memoryMetrics() });
			});
			engine.active.add(operation);
			operation.finally(() => engine.active.delete(operation));
		}, error => {
			engine.operations.delete(data.id);
			self.postMessage({ engineID, id: data.id, ok: false, error: error?.message || "引擎未就绪", ...memoryMetrics() });
		});
		return;
	}
	engine.pending = engine.pending.then(() => {
		const operation = (data.name === "ofdgoConvertFile" || data.name === "ofdgoPackFiles" ? handleBatchMessage(engine, data) : handleMessage(engine, data)).catch(error => {
			engine.operations.delete(data.id);
			self.postMessage({ engineID, id: data.id, ok: false, error: error.message, ...memoryMetrics() });
		});
		engine.active.add(operation);
		operation.finally(() => engine.active.delete(operation));
		return operation;
	});
};
self.postMessage({ type: "module" });
