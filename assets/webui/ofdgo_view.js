import { nativeHost, engineLimits } from "./ofdgo_host.js";

export const MM_TO_PX = 96 / 25.4;
export const SCROLL_SEGMENT_SIZE = 1000000;
export const DEFAULT_VIEW_POLICY = {
	compactWidth: 640,
	tallPageRatio: 2,
	compact: { continuous: true, fitMode: "width" },
	wide: { continuous: false },
};

const PAGE_CACHE_LIMIT = 16;
const THUMB_CACHE_LIMIT = 96;
const THUMB_CACHE_BYTES = 16 * 1024 * 1024;
const DETACHED_DOM_LIMIT = 8;
const DETACHED_DOM_TWO_PAGE_LIMIT = 16;
const DETACHED_DOM_MAX_BYTES = 24 * 1024 * 1024;
const DETACHED_DOM_MAX_NODES = 80000;
const DETACHED_THUMB_LIMIT = 48;
const DETACHED_THUMB_MAX_BYTES = 24 * 1024 * 1024;
const DETACHED_THUMB_MAX_NODES = 120000;
const FONT_RETAIN_BUFFER_LIMIT = 128;
const MAX_IMAGE_DECODE_CONCURRENCY = 2;
const IMAGE_DECODE_LRU_LIMIT = 12;
const PRESENT_FRAME_BUDGET_MS = 8;
const PRESENT_MAX_NODES_PER_FRAME = 3000;
const CHUNKED_SVG_NODE_THRESHOLD = 4000;
const CHUNKED_SVG_BATCH_NODES = 1500;
const CHUNKED_SVG_FRAME_BUDGET_MS = 4;
const SVG_DEF_TAGS = new Set(["defs", "clippath", "mask", "lineargradient", "radialgradient", "pattern", "filter", "symbol"]);
const RECENT_OFFSCREEN_PROTECT_MS = 3000;
const TRIM_BATCH_BUDGET_MS = 4;
const HOVER_HYDRATE_THROTTLE = 100;
const TEXT_LAYER_ACTIVE_LIMIT = 4;
const TEXT_LAYER_OFFSCREEN_RANGE_SINGLE = 2;
const TEXT_LAYER_OFFSCREEN_RANGE_DOUBLE = 4;
const SEARCH_HIGHLIGHT_ACTIVE_LIMIT = 8;
const SEARCH_HIGHLIGHT_FRAME_BUDGET = 4;
const LAYOUT_BLOCK_SIZE = 128;
const CANVAS_POOL_MAX_COUNT = 6;
const CANVAS_POOL_MAX_PIXELS = 24 * 1024 * 1024;
const HAIRLINE_SYNC_PAGE_BUDGET = 2;
const HAIRLINE_FRAME_BUDGET_MS = 4;
const MAX_OVERSCAN_ROWS_SINGLE = 2;
const MAX_OVERSCAN_ROWS_DOUBLE = 1;
const TEXT_WIDTH_CACHE_LIMIT = 4096;
const RASTER_UPGRADE_DELAY = 160;
const SLOW_PAGE_DELAY = 300;
const SCROLL_SETTLE_DELAY = 55;
const THUMB_SETTLE_DELAY = 50;
const THUMB_AFTER_VIEWER_SETTLE_DELAY = 30;
const REVEAL_THUMB_DEBOUNCE = 100;
const RELATIVE_SCROLL_SETTLE_DELAY = 150;
const SCALE_COMMIT_DELAY = 200;
const TEXT_HYDRATE_FRAME_BUDGET = 4;
const THUMB_PRESENT_FRAME_BUDGET = 4.5;
const PAGE_LAYOUT_GAP = 16;
const HAIRLINE_SKIP_TAGS = new Set([
	"defs", "clippath", "mask", "pattern", "symbol", "marker",
	"lineargradient", "radialgradient", "filter", "text", "tspan",
	"textpath", "image", "use", "title", "desc", "metadata", "style", "svg",
]);
const HAIRLINE_CURVE_RE = /[CcSsQqTtAa]/;
const HAIRLINE_STYLE_CONFLICT_RE = /(?:^|;)\s*(?:stroke(?:-[a-z]+)?|fill(?:-[a-z]+)?|opacity|vector-effect|transform|marker(?:-[a-z]+)?|clip-path)\s*:/i;
const HAIRLINE_CLIP_URL_RE = /^\s*url\(\s*['"]?#([^'"\s)]+)['"]?\s*\)\s*$/i;
const HAIRLINE_SW_NUM_RE = /^[+-]?(?:\d+\.?\d*|\.\d+)(?:[eE][+-]?\d+)?$/;
const SVG_TRANSFORM_FN_RE = /([a-zA-Z]+)\s*\(([^)]*)\)/g;
const SVG_PATH_NUM_RE = /[+-]?(?:\d+\.?\d*|\.\d+)(?:[eE][+-]?\d+)?/y;
const svgHairlineOriginals = new WeakMap();
const svgPatchIndex = new WeakMap();
const svgDefFingerprint = new WeakMap();
const SVG_FONT_FAMILY_ATTR_RE = /\bfont-family\s*=\s*(?:"([^"]*)"|'([^']*)')/gi;
const SVG_OFD_FONT_TOKEN_RE = /ofdgo-font-[a-zA-Z0-9_.-]+/g;
const SVG_VIEWBOX_SEP_RE = /[\s,]+/;
const SVG_BLOCKED_TAGS = new Set([
	"script", "style", "foreignobject", "iframe", "object", "embed", "applet",
	"frame", "frameset", "meta", "link", "base", "animate", "set",
	"animatemotion", "animatetransform", "handler", "listener",
]);
const SVG_URL_ATTRS = new Set(["href", "xlink:href", "src", "action", "formaction", "poster", "data", "codebase"]);
const SVG_SAFE_GEOM_TAGS = new Set(["path", "rect", "circle", "ellipse", "line", "polyline", "polygon"]);
const SVG_SAFE_GEOM_ATTRS = new Set([
	"d", "fill", "stroke", "stroke-width", "stroke-linecap", "stroke-linejoin",
	"stroke-miterlimit", "stroke-dasharray", "stroke-dashoffset", "fill-rule",
	"fill-opacity", "stroke-opacity", "opacity", "transform", "clip-path",
	"clip-rule", "mask", "id", "class", "x", "y", "width", "height",
	"rx", "ry", "cx", "cy", "r", "x1", "y1", "x2", "y2", "points",
	"vector-effect", "paint-order", "shape-rendering", "data-ofd-object", "data-ofd-child",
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
const SVG_FONT_FACE_RE = /@font-face/i;
const svgFontBytes = new WeakMap();
const activeFontFaceByName = new Map();
const fontLoadControllers = new WeakMap();
const docSparseSizes = new WeakMap();
const docFitBuckets = new WeakMap();
const stateDetachedThumbs = new WeakMap();
const stateRuntime = new WeakMap();
const textWidthCache = new Map();
const SCAN_BG_DECODE_TIMEOUT_MS = 60;
let textMeasure = null;
let asciiCharMetrics = null;
let cjkCharMetrics = null;
let cjkMonospaceChecked = false;

class SizedMap extends Map {
	constructor(measure, secondaryMeasure = null) {
		super();
		this.measure = measure;
		this.secondaryMeasure = secondaryMeasure;
		this.totalBytes = 0;
		this.secondaryBytes = 0;
	}

	set(key, value) {
		if (super.has(key)) {
			const prev = super.get(key);
			this.totalBytes = Math.max(0, this.totalBytes - (this.measure(prev) || 0));
			if (this.secondaryMeasure) this.secondaryBytes = Math.max(0, this.secondaryBytes - (this.secondaryMeasure(prev) || 0));
		}
		this.totalBytes += this.measure(value) || 0;
		if (this.secondaryMeasure) this.secondaryBytes += this.secondaryMeasure(value) || 0;
		return super.set(key, value);
	}

	delete(key) {
		if (!super.has(key)) return false;
		const prev = super.get(key);
		this.totalBytes = Math.max(0, this.totalBytes - (this.measure(prev) || 0));
		if (this.secondaryMeasure) this.secondaryBytes = Math.max(0, this.secondaryBytes - (this.secondaryMeasure(prev) || 0));
		return super.delete(key);
	}

	clear() {
		this.totalBytes = 0;
		this.secondaryBytes = 0;
		super.clear();
	}

	adjustBytes(delta) {
		if (!delta) return;
		this.totalBytes = Math.max(0, this.totalBytes + delta);
	}

	adjustSecondaryBytes(delta) {
		if (!delta) return;
		this.secondaryBytes = Math.max(0, this.secondaryBytes + delta);
	}
}

const THUMB_SHADOW_CSS = ":host{contain:strict;overflow:hidden}svg{display:block;width:100%;height:100%;max-width:100%;max-height:100%;pointer-events:none;user-select:none}image{image-orientation:none}";
let thumbShadowSheet = null;
let svgParseTemplate = null;

function getThumbShadowSheet() {
	if (thumbShadowSheet !== null) return thumbShadowSheet;
	if (typeof CSSStyleSheet === "function" && typeof CSSStyleSheet.prototype.replaceSync === "function") {
		try {
			const sheet = new CSSStyleSheet();
			sheet.replaceSync(THUMB_SHADOW_CSS);
			thumbShadowSheet = sheet;
			return sheet;
		} catch {}
	}
	thumbShadowSheet = false;
	return false;
}

function getSVGParseTemplate() {
	return svgParseTemplate ||= document.createElement("template");
}

function mountDocumentFont(name, face) {
	if (!name || !face) return;
	const existing = activeFontFaceByName.get(name);
	if (existing !== face || !document.fonts.has(face)) {
		document.fonts.add(face);
		activeFontFaceByName.set(name, face);
	}
	if (existing && existing !== face) document.fonts.delete(existing);
}

function unmountDocumentFont(name, face) {
	if (!face) return;
	document.fonts.delete(face);
	if (name && activeFontFaceByName.get(name) === face) activeFontFaceByName.delete(name);
}

function svgImageBytes(image) {
	return (image?.size || 0) + (image?.dataUrl ? image.dataUrl.length * 2 : 0);
}

function svgImageDecodedBytes(image) {
	return image?.decodedBytes || 0;
}

export function createCacheMaps() {
	return {
		pageCache: new SizedMap(page => page?.cacheBytes || 0),
		thumbCache: new SizedMap(page => page?.cacheBytes || 0),
		svgImages: new SizedMap(image => svgImageBytes(image), image => svgImageDecodedBytes(image)),
		svgFonts: new SizedMap(face => svgFontBytes.get(face) || 0),
	};
}

function mapTotalBytes(map) {
	return map?.totalBytes || 0;
}

function pageCacheBudget(rasterMode) {
	if (Number.isFinite(nativeHost?.cacheBytes) && nativeHost.cacheBytes > 0) {
		return Math.floor(nativeHost.cacheBytes);
	}
	const mem = engineLimits().memoryBytes || 0;
	if (!rasterMode) return Math.max(48 << 20, Math.min(128 << 20, Math.floor(mem / 8)));
	return Math.max(128 << 20, Math.min(256 << 20, Math.floor(mem / 4)));
}

function pageCacheLimit(rasterMode, budget, layout = 1) {
	if (rasterMode) return Math.min(PAGE_CACHE_LIMIT, Math.max(4, Math.floor(budget / (8 << 20))));
	if (nativeHost) return Math.max(32, Math.min(layout > 1 ? 48 : 36, Math.round(budget / (4 << 20))));
	return Math.max(32, Math.min(48, Math.round(budget / (2.5 << 20))));
}

function estimateSVGNodes(svgText) {
	return svgText ? Math.max(1, Math.round(svgText.length / 80)) : 1;
}

function getDetachedThumbs(state) {
	let map = stateDetachedThumbs.get(state);
	if (!map) {
		map = new Map();
		stateDetachedThumbs.set(state, map);
	}
	return map;
}

function getRuntimeState(state) {
	let rt = stateRuntime.get(state);
	if (!rt) {
		rt = {
			syncingScroll: false,
			resourceGen: 0,
			fontRetainOrder: new Set(),
			fontUnrefGen: new Map(),
			textHydrateQueue: new Map(),
			textHydrateFrame: 0,
			hydratedTextPages: new Set(),
			textInFlight: new Map(),
			searchHighlightQueue: new Set(),
			searchHighlightFrame: 0,
			hydratedSearchPages: new Set(),
			dirtySizePages: new Set(),
			thumbPresentQueue: new Map(),
			thumbPresentFrame: 0,
			thumbSettleTimer: 0,
			interactionYieldFrames: 0,
			interactionYieldFrame: 0,
			sizeRelayoutFrame: 0,
			sizeRelayoutPending: false,
			scrollbarDrag: false,
			trimTimer: 0,
			trimIdle: 0,
			trimUrgent: false,
			zoomSession: null,
			pendingScale: null,
			lastHoverX: -1,
			lastHoverY: -1,
			lastHoverTime: 0,
			lastHoverShell: null,
			lastScrollVelocity: 0,
			scrollDirection: 1,
			inViewportPages: new Set(),
			lastLeftViewportAt: new Map(),
			lowPriorityRenderWorkers: 0,
			imageDecodeQueue: [],
			imageDecodePending: new Set(),
			imageDecodeActive: 0,
			imageDecodeLRU: new Map(),
			pendingFontAdds: [],
			fontAddScheduled: false,
			imageEntrySeq: 0,
			svgMountTasks: new Map(),
			cachedThumbHostWidth: 0,
			viewerRect: null,
			viewerRectValid: false,
			programmaticThumbScroll: false,
			programmaticThumbScrollFrame: 0,
			computedFitGap: null,
			resourcesDirty: false,
		};
		stateRuntime.set(state, rt);
	}
	return rt;
}

function revokeThumbNode(node) {
	if (node?._blobUrl) {
		URL.revokeObjectURL(node._blobUrl);
		node._blobUrl = "";
	}
}

function deleteDetachedThumb(detached, index) {
	const entry = detached?.get(index);
	if (!entry) return;
	detached.delete(index);
	revokeThumbNode(entry.svg);
}

function clearDetachedThumbs(state) {
	const detached = stateDetachedThumbs.get(state);
	if (!detached) return;
	for (const entry of detached.values()) revokeThumbNode(entry.svg);
	detached.clear();
}

const canvasPool = [];
let canvasPoolPixels = 0;

function acquirePooledCanvas(targetW = 0, targetH = 0) {
	if (canvasPool.length) {
		let bestIdx = -1;
		let bestDiff = Infinity;
		const wantPixels = targetW > 0 && targetH > 0 ? targetW * targetH : 0;
		for (let i = canvasPool.length - 1; i >= 0; i--) {
			const c = canvasPool[i];
			if (targetW > 0 && targetH > 0 && c.width === targetW && c.height === targetH) {
				bestIdx = i;
				break;
			}
			const diff = wantPixels ? Math.abs(c.width * c.height - wantPixels) : (canvasPool.length - 1 - i);
			if (diff < bestDiff) {
				bestDiff = diff;
				bestIdx = i;
			}
		}
		if (bestIdx >= 0) {
			const picked = canvasPool.splice(bestIdx, 1)[0];
			canvasPoolPixels = Math.max(0, canvasPoolPixels - picked.width * picked.height);
			picked.className = "ofd-canvas";
			picked.style.cssText = "";
			return picked;
		}
	}
	const canvas = document.createElement("canvas");
	canvas.className = "ofd-canvas";
	return canvas;
}

function recyclePooledCanvas(canvas) {
	if (!canvas || canvas.tagName !== "CANVAS") return;
	if (canvas.isConnected) canvas.remove();
	const w = canvas.width || 0;
	const h = canvas.height || 0;
	const pixels = w * h;
	if (typeof document !== "undefined" && document.visibilityState === "hidden" || !(pixels > 0) || pixels > CANVAS_POOL_MAX_PIXELS >> 1) {
		canvas.width = 0;
		canvas.height = 0;
		return;
	}
	for (let i = 0; i < canvasPool.length; i++) {
		if (canvasPool[i] === canvas) return;
	}
	while (canvasPool.length >= CANVAS_POOL_MAX_COUNT || (canvasPool.length > 0 && canvasPoolPixels + pixels > CANVAS_POOL_MAX_PIXELS)) {
		const evicted = canvasPool.shift();
		canvasPoolPixels = Math.max(0, canvasPoolPixels - evicted.width * evicted.height);
		evicted.width = 0;
		evicted.height = 0;
	}
	canvas.style.cssText = "";
	canvasPool.push(canvas);
	canvasPoolPixels += pixels;
}

function drainCanvasPool() {
	while (canvasPool.length) {
		const canvas = canvasPool.pop();
		canvas.width = 0;
		canvas.height = 0;
	}
	canvasPoolPixels = 0;
}

if (typeof document !== "undefined") {
	document.addEventListener("visibilitychange", () => {
		if (document.visibilityState === "hidden") drainCanvasPool();
	});
}

function closePageBitmap(page) {
	if (page?.bitmap && typeof page.bitmap.close === "function") {
		try { page.bitmap.close(); } catch {}
		page.bitmap = null;
	}
}

function releaseFragmentCanvas(fragment) {
	if (!fragment) return;
	const canvases = fragment.querySelectorAll?.(".ofd-canvas");
	if (canvases?.length) {
		for (const canvas of canvases) recyclePooledCanvas(canvas);
	}
}

function releaseDetachedPage(map, pageIdx) {
	if (!map?.size) return;
	const entry = map.get(pageIdx);
	if (!entry) return;
	releaseFragmentCanvas(entry.fragment);
	map.delete(pageIdx);
}

function clearDetachedPages(map) {
	if (!map?.size) return;
	for (const entry of map.values()) releaseFragmentCanvas(entry?.fragment);
	map.clear();
}

function isDetachedPageValid(state, entry, page, openSeq) {
	if (!entry || entry.openSeq !== openSeq || entry.page !== page) return false;
	if (Boolean(entry.editing) !== Boolean(state?.editing)) return false;
	if (state?.editing) {
		const curRev = state.editorInfo?.revision ?? null;
		if (entry.docRev !== curRev) return false;
		if (state.editorInfo && !(page?.hasEditorObjects && (state.renderMode !== "svg" || page.hasObjectIDs))) return false;
	}
	return true;
}

function surfaceArtwork(surface) {
	return surface?.querySelector(":scope > .ofd-svg, :scope > .ofd-canvas") || null;
}

function hasPageVisual(page) {
	return Boolean(page && (page.svg || page.bitmapMode && (page.bitmap || page.bitmapBytes?.byteLength > 0)));
}

function decodePageBitmap(page) {
	if (!page) return Promise.resolve(null);
	if (page.bitmap && page.bitmap.width > 0 && page.bitmap.height > 0) {
		const bmp = page.bitmap;
		page.bitmap = null;
		return Promise.resolve({ bitmap: bmp });
	}
	const bytes = page.bitmapBytes;
	if (!bytes?.byteLength) return Promise.resolve(null);
	const mime = page.bitmapMime || "image/png";
	const blob = new Blob([bytes], { type: mime });
	if (typeof createImageBitmap === "function") {
		return createImageBitmap(blob).then(bitmap => ({ bitmap }));
	}
	const url = URL.createObjectURL(blob);
	return new Promise((resolve, reject) => {
		const img = new Image();
		img.decoding = "async";
		img.onload = () => resolve({ image: img, url });
		img.onerror = () => {
			URL.revokeObjectURL(url);
			reject(new Error("位图解码失败"));
		};
		img.src = url;
	});
}

function disposeDecodedBitmap(decoded) {
	if (!decoded) return;
	if (decoded.bitmap && typeof decoded.bitmap.close === "function") {
		try { decoded.bitmap.close(); } catch {}
		decoded.bitmap = null;
	}
	if (decoded.url) {
		try { URL.revokeObjectURL(decoded.url); } catch {}
		decoded.url = "";
	}
}

export function cancelPendingRasterFrame(surface) {
	if (!surface) return;
	if (surface._rasterFrame) {
		cancelAnimationFrame(surface._rasterFrame);
		surface._rasterFrame = 0;
	}
	const dispose = surface._rasterPendingDispose;
	if (dispose) {
		surface._rasterPendingDispose = null;
		try { dispose(); } catch {}
	}
}

function paintCanvasBitmap(canvas, decoded, page) {
	if (!canvas || !decoded) return;
	const src = decoded.bitmap || decoded.image;
	if (!src) {
		disposeDecodedBitmap(decoded);
		return;
	}
	const w = Math.max(1, src.width || src.naturalWidth || page?.bitmapWidth || 1);
	const h = Math.max(1, src.height || src.naturalHeight || page?.bitmapHeight || 1);
	if (canvas.width !== w || canvas.height !== h) {
		canvas.width = w;
		canvas.height = h;
	}
	const ctx = canvas.getContext("2d", { alpha: false });
	if (ctx) {
		if (!page?.bitmapOpaque) {
			ctx.fillStyle = "#ffffff";
			ctx.fillRect(0, 0, w, h);
		}
		ctx.drawImage(src, 0, 0, w, h);
	}
	disposeDecodedBitmap(decoded);
}

function parseImageCoverageArea(imgNode) {
	const rawW = Number.parseFloat(imgNode.getAttribute("width") || "");
	const rawH = Number.parseFloat(imgNode.getAttribute("height") || "");
	let w = Number.isFinite(rawW) && rawW > 0 ? rawW : 0;
	let h = Number.isFinite(rawH) && rawH > 0 ? rawH : 0;
	const transform = imgNode.getAttribute("transform") || "";
	if (transform) {
		const m = /matrix\(\s*([+-]?\d*\.?\d+(?:e[+-]?\d+)?)[,\s]+([+-]?\d*\.?\d+(?:e[+-]?\d+)?)[,\s]+([+-]?\d*\.?\d+(?:e[+-]?\d+)?)[,\s]+([+-]?\d*\.?\d+(?:e[+-]?\d+)?)/i.exec(transform);
		if (m) {
			const a = Number(m[1]), b = Number(m[2]), c = Number(m[3]), d = Number(m[4]);
			const det = Math.abs(a * d - b * c);
			if (Number.isFinite(det) && det > 0) {
				if (w > 0 && h > 0) return w * h * det;
				return det;
			}
		}
		const s = /scale\(\s*([+-]?\d*\.?\d+(?:e[+-]?\d+)?)(?:[,\s]+([+-]?\d*\.?\d+(?:e[+-]?\d+)?))?\s*\)/i.exec(transform);
		if (s) {
			const sx = Math.abs(Number(s[1])), sy = Math.abs(s[2] !== undefined ? Number(s[2]) : sx);
			if (Number.isFinite(sx) && Number.isFinite(sy) && sx > 0 && sy > 0 && w > 0 && h > 0) return w * h * sx * sy;
		}
	}
	return w > 0 && h > 0 ? w * h : 0;
}

function findScanBackgroundImageTargets(svg, page, images) {
	if (!svg || !page || page.raster || page.bitmapMode || !page.imageNames?.length) return null;
	const imgNodes = svg.querySelectorAll("image");
	if (!imgNodes.length || imgNodes.length > 6) return null;
	let pageArea = 0;
	const vb = (svg.getAttribute("viewBox") || "").trim().split(/[\s,]+/);
	if (vb.length === 4) {
		const vw = Number(vb[2]), vh = Number(vb[3]);
		if (vw > 0 && vh > 0) pageArea = vw * vh;
	}
	if (!(pageArea > 0)) {
		const w = Number.parseFloat(svg.getAttribute("width") || "") || (page.width || 0) * MM_TO_PX;
		const h = Number.parseFloat(svg.getAttribute("height") || "") || (page.height || 0) * MM_TO_PX;
		if (w > 0 && h > 0) pageArea = w * h;
	}
	if (!(pageArea > 0)) return null;
	const urlToName = new Map();
	for (let i = 0; i < page.imageNames.length; i++) {
		const name = page.imageNames[i];
		const entry = images?.get(name);
		if (entry?.url) urlToName.set(entry.url, name);
	}
	const targets = [];
	const seen = new Set();
	for (let i = 0; i < imgNodes.length; i++) {
		const node = imgNodes[i];
		const area = parseImageCoverageArea(node);
		if (area < pageArea * 0.48) continue;
		const href = node.getAttribute("href") || node.getAttributeNS("http://www.w3.org/1999/xlink", "href") || "";
		if (!href || href.startsWith("data:") || seen.has(href)) continue;
		const name = urlToName.get(href) || "";
		const entry = name ? images?.get(name) : null;
		if (entry?.decoded) continue;
		seen.add(href);
		targets.push({ url: href, name, entry });
	}
	return targets.length ? targets : null;
}

function releaseDeferredPagePayloads(page) {
	if (!page) return;
	page._preParsed = null;
	closePageBitmap(page);
	if (!nativeHost) return;
	if (page.textUrl || page.annotationsUrl || page.objectsUrl) {
		nativeHost.release(page, { temporaryOnly: true }).catch(() => {});
	}
}

function touchRetainedFont(rt, name) {
	if (!rt || !name) return;
	rt.fontUnrefGen.delete(name);
	rt.fontRetainOrder.delete(name);
	rt.fontRetainOrder.add(name);
	while (rt.fontRetainOrder.size > FONT_RETAIN_BUFFER_LIMIT) {
		rt.fontRetainOrder.delete(rt.fontRetainOrder.values().next().value);
	}
}

function shellSurface(shell) {
	return shell?._surface || shell?.querySelector(":scope > .page-surface") || null;
}

function shellPlaceholder(shell) {
	return shell?._placeholder || shell?.querySelector(":scope > .page-placeholder") || null;
}

function thumbPaper(button) {
	return button?._thumb || button?.querySelector(":scope > .thumb-paper") || null;
}

function thumbSVGNode(container) {
	return container?._svgNode || null;
}

function hasSurfaceMedia(players, surface) {
	if (!surface) return false;
	if (surface.dataset.hasMedia === "1") return true;
	if (!players?.size) return false;
	for (const entry of players.values()) {
		if (entry.surface === surface && !entry.floating) return true;
	}
	return false;
}

function computeOverscan(viewport) {
	const height = viewport?.clientHeight || window.innerHeight || 800;
	return Math.max(480, Math.min(1600, Math.round(height * 1.25)));
}

function allSVGIdsHavePrefix(markup, expectedPrefix) {
	for (const quote of ['"', "'"]) {
		const needle = `id=${quote}`;
		let pos = markup.indexOf(needle);
		while (pos !== -1) {
			if (pos > 0 && markup.charCodeAt(pos - 1) <= 32 && !markup.startsWith(expectedPrefix, pos + 4)) {
				return false;
			}
			pos = markup.indexOf(needle, pos + 4);
		}
	}
	return true;
}

function hasSVGIdOrLocalRef(markup) {
	return typeof markup === "string" && (
		markup.includes('id="') || markup.includes("id='")
		|| markup.includes("url(#") || markup.includes('url("#') || markup.includes("url('#")
		|| markup.includes('href="#') || markup.includes("href='#")
	);
}

function allSVGRefsHavePrefix(markup, expectedPrefix) {
	if (!allSVGIdsHavePrefix(markup, expectedPrefix)) return false;
	const refPattern = /(?:url\(\s*['"]?#|(?:\bxlink:)?\bhref\s*=\s*['"]#)([^)'"]+)/gi;
	let match;
	while ((match = refPattern.exec(markup)) !== null) {
		if (!match[1].startsWith(expectedPrefix)) return false;
	}
	return true;
}

function rewriteSVGPrefix(markup, fromPrefix, toPrefix) {
	if (!markup.includes(fromPrefix)) return markup;
	const attrPattern = new RegExp(`(\\sid=["']|\\s(?:xlink:)?href=["']#|url\\(["']?#)${fromPrefix}`, "g");
	if (!markup.includes("<text") && !markup.includes("<tspan")) {
		return markup.replace(attrPattern, `$1${toPrefix}`);
	}
	let out = "";
	let cursor = 0;
	let open = markup.indexOf("<");
	while (open !== -1) {
		let close = open + 1;
		let quote = 0;
		while (close < markup.length) {
			const code = markup.charCodeAt(close);
			if (quote) {
				if (code === quote) quote = 0;
			} else if (code === 34 || code === 39) {
				quote = code;
			} else if (code === 62) {
				break;
			}
			close++;
		}
		if (close >= markup.length) break;
		const tag = markup.slice(open, close + 1);
		if (tag.includes(fromPrefix)) {
			out += markup.slice(cursor, open) + tag.replace(attrPattern, `$1${toPrefix}`);
			cursor = close + 1;
		}
		open = markup.indexOf("<", close + 1);
	}
	return cursor === 0 ? markup : out + markup.slice(cursor);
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

function pageImageSignature(page, images) {
	const names = page?.imageNames;
	if (!names?.length) return "";
	let sig = "";
	for (let i = 0; i < names.length; i++) {
		const entry = images?.get(names[i]);
		if (i) sig += ",";
		sig += entry ? `${entry.ver || 0}:${entry.url || ""}` : "0";
	}
	return sig;
}

function canRenderThumbAsBlob(svgText, page) {
	if (!svgText || page?.fonts?.length) return false;
	if (svgText.includes("ofdgo-font-") || SVG_FONT_FACE_RE.test(svgText)) return false;
	if (svgText.includes("blob:")) return false;
	if (svgText.includes("ofdgo-image-") || svgText.includes("/__native/") || page?.imageNames?.length) return false;
	if (page?.trustedSvg === true || page?.svgSafe === true || page?._safeChecked === true) return true;
	const safe = isSVGMarkupSafeFast(svgText);
	if (page) page._safeChecked = safe;
	return safe;
}

function createIsolatedThumbNode(svg) {
	const host = document.createElement("div");
	host.className = "thumb-svg thumb-shadow-host";
	host.style.cssText = "contain:strict;overflow:hidden;content-visibility:auto;";
	if (typeof host.attachShadow === "function") {
		const shadow = host.attachShadow({ mode: "open" });
		const sheet = getThumbShadowSheet();
		if (sheet && Array.isArray(shadow.adoptedStyleSheets)) {
			shadow.adoptedStyleSheets = [sheet];
			shadow.append(svg);
			return host;
		}
		const style = document.createElement("style");
		style.textContent = THUMB_SHADOW_CSS;
		shadow.append(style, svg);
		return host;
	}
	svg.style.cssText = "display:block;width:100%;height:100%;max-width:100%;max-height:100%;pointer-events:none;user-select:none;";
	host.append(svg);
	return host;
}

function addFontKeyNormalized(set, raw) {
	const text = String(raw || "").trim();
	if (!text) return;
	set.add(text);
	const lower = text.toLowerCase();
	if (lower !== text) set.add(lower);
}

function extractPageFontKeys(page) {
	if (!page || typeof page !== "object") return null;
	if (page.hasFontMeta && page.fontKeys instanceof Set) return page.fontKeys;
	if (!Array.isArray(page.usedFonts)) {
		page.fontKeys = null;
		page.hasFontMeta = false;
		return null;
	}
	const keys = new Set();
	for (let i = 0; i < page.usedFonts.length; i++) addFontKeyNormalized(keys, page.usedFonts[i]);
	const fonts = page.fonts;
	if (Array.isArray(fonts)) {
		for (let i = 0; i < fonts.length; i++) {
			const f = fonts[i];
			if (!f) continue;
			if (typeof f === "string") addFontKeyNormalized(keys, f);
			else {
				addFontKeyNormalized(keys, f.name);
				addFontKeyNormalized(keys, f.id);
				addFontKeyNormalized(keys, f.family);
				addFontKeyNormalized(keys, f.alias);
			}
		}
	}
	for (const list of [page.fontIds, page.fontNames]) {
		if (!Array.isArray(list)) continue;
		for (let i = 0; i < list.length; i++) addFontKeyNormalized(keys, list[i]);
	}
	const svg = typeof page.svg === "string" ? page.svg : "";
	if (svg) {
		if (svg.includes("ofdgo-font-")) {
			SVG_OFD_FONT_TOKEN_RE.lastIndex = 0;
			let m;
			while ((m = SVG_OFD_FONT_TOKEN_RE.exec(svg)) !== null) addFontKeyNormalized(keys, m[0]);
		}
		if (svg.includes("font-family")) {
			SVG_FONT_FAMILY_ATTR_RE.lastIndex = 0;
			let m;
			while ((m = SVG_FONT_FAMILY_ATTR_RE.exec(svg)) !== null) {
				const raw = m[1] ?? m[2] ?? "";
				if (!raw) continue;
				const parts = raw.split(",");
				for (let i = 0; i < parts.length; i++) {
					const cleaned = parts[i].trim().replace(/^['"]|['"]$/g, "").trim();
					if (cleaned && cleaned !== "sans-serif" && cleaned !== "serif" && cleaned !== "monospace") {
						addFontKeyNormalized(keys, cleaned);
					}
				}
			}
		}
	}
	page.fontKeys = keys;
	page.hasFontMeta = true;
	return keys;
}

function pageAffectedByFontKeys(page, changedSet) {
	if (!changedSet?.size) return true;
	if (!page) return true;
	if (page.raster || page.bitmapMode) return true;
	const keys = extractPageFontKeys(page);
	if (!keys || !page.hasFontMeta) return true;
	if (!keys.size) return false;
	for (const key of keys) {
		if (changedSet.has(key)) return true;
	}
	return false;
}

function reuseFloat64(existing, length, exclude = null) {
	if (existing instanceof Float64Array && existing.length === length && existing !== exclude) return existing;
	return new Float64Array(length);
}

function extractSVGDirectChildren(markup, start, end) {
	const defs = [];
	const body = [];
	let i = start;
	let depth = 0;
	let chunkStart = -1;
	let chunkOpenEnd = -1;
	let chunkTag = "";
	while (i < end) {
		const lt = markup.indexOf("<", i);
		if (lt < 0 || lt >= end) break;
		const next = markup.charCodeAt(lt + 1);
		if (next === 33) {
			if (markup.startsWith("<!--", lt)) {
				const commentEnd = markup.indexOf("-->", lt + 4);
				if (commentEnd < 0 || commentEnd >= end) return null;
				i = commentEnd + 3;
				continue;
			}
			if (markup.startsWith("<![CDATA[", lt)) {
				const cdataEnd = markup.indexOf("]]>", lt + 9);
				if (cdataEnd < 0 || cdataEnd >= end) return null;
				i = cdataEnd + 3;
				continue;
			}
			return null;
		}
		if (next === 63) {
			const piEnd = markup.indexOf("?>", lt + 2);
			if (piEnd < 0 || piEnd >= end) return null;
			i = piEnd + 2;
			continue;
		}
		let gt = lt + 1;
		let quote = 0;
		while (gt < end) {
			const c = markup.charCodeAt(gt);
			if (quote) {
				if (c === quote) quote = 0;
			} else if (c === 34 || c === 39) {
				quote = c;
			} else if (c === 62) {
				break;
			}
			gt++;
		}
		if (gt >= end) return null;
		if (next === 47) {
			depth--;
			if (depth < 0) return null;
			if (depth === 0 && chunkStart >= 0) {
				const rawChunk = markup.slice(chunkStart, gt + 1);
				if (SVG_DEF_TAGS.has(chunkTag)) defs.push(rawChunk);
				else body.push({ tag: chunkTag, raw: rawChunk, start: chunkStart, openEnd: chunkOpenEnd, closeStart: lt, selfClosing: false });
				chunkStart = -1;
				chunkOpenEnd = -1;
				chunkTag = "";
			}
		} else {
			let selfClosing = false;
			let back = gt - 1;
			while (back > lt && markup.charCodeAt(back) <= 32) back--;
			if (markup.charCodeAt(back) === 47) selfClosing = true;
			if (depth === 0) {
				let nameEnd = lt + 1;
				while (nameEnd < gt) {
					const c = markup.charCodeAt(nameEnd);
					if (c <= 32 || c === 47) break;
					nameEnd++;
				}
				const tag = markup.slice(lt + 1, nameEnd).toLowerCase();
				if (selfClosing) {
					const rawChunk = markup.slice(lt, gt + 1);
					if (SVG_DEF_TAGS.has(tag)) defs.push(rawChunk);
					else body.push({ tag, raw: rawChunk, start: lt, openEnd: gt, closeStart: lt, selfClosing: true });
				} else {
					chunkStart = lt;
					chunkOpenEnd = gt;
					chunkTag = tag;
					depth = 1;
				}
			} else if (!selfClosing) {
				depth++;
			}
		}
		i = gt + 1;
	}
	if (depth !== 0) return null;
	return { defs, body };
}

function splitComplexSVGMarkup(markup) {
	if (!markup || typeof markup !== "string") return null;
	const openStart = markup.search(/<svg(?=[\s>])/i);
	if (openStart < 0) return null;
	const len = markup.length;
	let openEnd = openStart + 4;
	let quote = 0;
	while (openEnd < len) {
		const code = markup.charCodeAt(openEnd);
		if (quote) {
			if (code === quote) quote = 0;
		} else if (code === 34 || code === 39) {
			quote = code;
		} else if (code === 62) {
			break;
		}
		openEnd++;
	}
	if (openEnd >= len || markup.charCodeAt(openEnd - 1) === 47) return null;
	let closeStart = -1;
	for (let pos = markup.lastIndexOf("</"); pos > openEnd; pos = markup.lastIndexOf("</", pos - 1)) {
		if (pos + 5 >= len) continue;
		const c2 = markup.charCodeAt(pos + 2) | 32;
		const c3 = markup.charCodeAt(pos + 3) | 32;
		const c4 = markup.charCodeAt(pos + 4) | 32;
		if (c2 !== 115 || c3 !== 118 || c4 !== 103) continue;
		let end = pos + 5;
		while (end < len && markup.charCodeAt(end) <= 32) end++;
		if (end < len && markup.charCodeAt(end) === 62) {
			closeStart = pos;
			break;
		}
	}
	if (closeStart <= openEnd) return null;
	const openTag = markup.slice(openStart, openEnd + 1);
	const top = extractSVGDirectChildren(markup, openEnd + 1, closeStart);
	if (!top) return null;
	const defs = top.defs;
	let currentBody = top.body;
	const wrapperOpenTags = [];
	for (let unwrap = 0; unwrap < 3 && currentBody.length === 1; unwrap++) {
		const only = currentBody[0];
		if (only.tag !== "g" || only.selfClosing || only.closeStart <= only.openEnd) break;
		const inner = extractSVGDirectChildren(markup, only.openEnd + 1, only.closeStart);
		if (!inner || !inner.body.length) break;
		wrapperOpenTags.push(markup.slice(only.start, only.openEnd + 1));
		if (inner.defs.length) {
			for (let d = 0; d < inner.defs.length; d++) defs.push(inner.defs[d]);
		}
		currentBody = inner.body;
	}
	if (currentBody.length < 2) return null;
	const rawBody = currentBody.map(item => item.raw);
	let firstNodes = 0;
	let splitIdx = 0;
	for (let idx = 0; idx < rawBody.length; idx++) {
		const est = estimateSVGNodes(rawBody[idx]);
		if (splitIdx === 0 || firstNodes + est <= CHUNKED_SVG_BATCH_NODES) {
			firstNodes += est;
			splitIdx = idx + 1;
		} else {
			break;
		}
	}
	if (splitIdx >= rawBody.length) return null;
	const wrapperClose = wrapperOpenTags.length ? "</g>".repeat(wrapperOpenTags.length) : "";
	const firstMarkup = `${openTag}${defs.join("")}${wrapperOpenTags.join("")}${rawBody.slice(0, splitIdx).join("")}${wrapperClose}</svg>`;
	return { firstMarkup, restChunks: rawBody.slice(splitIdx), wrapperDepth: wrapperOpenTags.length };
}

function getDocOverrideMap(doc) {
	if (!doc || typeof doc !== "object") return null;
	if (doc._pageOverrideMap instanceof Map) return doc._pageOverrideMap;
	const map = new Map();
	const raw = doc.pageOverrides;
	if (Array.isArray(raw)) {
		for (let i = 0; i < raw.length; i++) {
			const item = raw[i];
			if (typeof item?.index === "number") map.set(item.index, item);
		}
	} else if (raw && typeof raw === "object") {
		for (const [key, item] of Object.entries(raw)) {
			const idx = Number(key);
			if (Number.isInteger(idx) && item && typeof item === "object") map.set(idx, item);
		}
	}
	doc._pageOverrideMap = map;
	return map;
}

function ensureStandaloneSVGMarkup(svgText) {
	const start = svgText.search(/<svg(?=[\s>])/i);
	if (start < 0) return svgText;
	const end = svgText.indexOf(">", start);
	if (end < 0) return svgText;
	const head = svgText.slice(start, end);
	let inject = "";
	if (!/\bxmlns\s*=/i.test(head)) inject += ' xmlns="http://www.w3.org/2000/svg"';
	if (svgText.includes("xlink:href") && !/\bxmlns:xlink\s*=/i.test(head)) inject += ' xmlns:xlink="http://www.w3.org/1999/xlink"';
	const selfClosing = svgText.charCodeAt(end - 1) === 47;
	const styleInject = !selfClosing && !svgText.includes("image-orientation:none") ? "<style>image{image-orientation:none}</style>" : "";
	if (!inject && !styleInject) return svgText;
	const insertAt = selfClosing ? end - 1 : end;
	return svgText.slice(0, insertAt) + inject + (selfClosing ? "/>" : ">" + styleInject) + svgText.slice(end + 1);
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
	const lower = cleaned.toLowerCase();
	if (lower.startsWith("blob:")) return cleaned.length > 5;
	return /^data:image\/(?:png|jpeg|jpg|gif|webp|bmp);/i.test(cleaned);
}

function sanitizeSVGAttr(node, attr) {
	const name = attr.name.toLowerCase();
	const local = (attr.localName || "").toLowerCase();
	if (name.startsWith("on") || local.startsWith("on")) {
		node.removeAttributeNode(attr);
		return;
	}
	if (SVG_URL_ATTRS.has(name) || local === "href") {
		if (!safeSVGURL(attr.value)) node.removeAttributeNode(attr);
		return;
	}
	if (name === "style" && SVG_DANGEROUS_STYLE.test(attr.value)) {
		node.removeAttributeNode(attr);
		return;
	}
	if (SVG_URL_TEST_RE.test(attr.value) && SVG_DANGEROUS_STYLE.test(attr.value)) {
		node.removeAttributeNode(attr);
	}
}

function sanitizeSVGAttributes(node) {
	const attrs = node.attributes;
	for (let i = attrs.length - 1; i >= 0; i--) {
		sanitizeSVGAttr(node, attrs[i]);
	}
}

function sanitizeSVGGeomAttributes(node) {
	const attrs = node.attributes;
	for (let i = attrs.length - 1; i >= 0; i--) {
		const attr = attrs[i];
		if (SVG_SAFE_GEOM_ATTRS.has(attr.name) && !attr.value.includes("(")) continue;
		sanitizeSVGAttr(node, attr);
	}
}

function getSparseSizes(doc) {
	if (!doc?.defaultPageSize) return null;
	let table = docSparseSizes.get(doc);
	if (table) return table;
	const count = doc.pageCount || 0;
	const baseWidth = doc.defaultPageSize.width || 210;
	const baseHeight = doc.defaultPageSize.height || 297;
	const overrides = new Map();
	const rawOverrides = doc.pageOverrides;
	if (Array.isArray(rawOverrides)) {
		for (const item of rawOverrides) {
			if (typeof item?.index === "number" && item.index >= 0 && item.index < count) {
				const width = item.width ?? baseWidth, height = item.height ?? baseHeight;
				if (width !== baseWidth || height !== baseHeight) overrides.set(item.index, { width, height });
			}
		}
	} else if (rawOverrides && typeof rawOverrides === "object") {
		for (const [key, item] of Object.entries(rawOverrides)) {
			const idx = Number(key);
			if (Number.isInteger(idx) && idx >= 0 && idx < count && item && typeof item === "object") {
				const width = item.width ?? baseWidth, height = item.height ?? baseHeight;
				if (width !== baseWidth || height !== baseHeight) overrides.set(idx, { width, height });
			}
		}
	}
	table = { base: { width: baseWidth, height: baseHeight }, overrides };
	docSparseSizes.set(doc, table);
	return table;
}

function pageSizeAt(doc, index) {
	const count = doc?.pageCount || 0;
	if (index < 0 || index >= count) return null;
	const sparse = getSparseSizes(doc);
	if (sparse) return sparse.overrides.get(index) || sparse.base;
	return doc.pages?.[index] || null;
}

function findRunByRow(runs, rowIdx) {
	let low = 0, high = runs.length - 1;
	while (low <= high) {
		const mid = (low + high) >>> 1;
		const run = runs[mid];
		if (rowIdx < run.startRow) high = mid - 1;
		else if (rowIdx > run.endRow) low = mid + 1;
		else return run;
	}
	return runs[runs.length - 1] || null;
}

function findRunByTop(runs, top) {
	let low = 0, high = runs.length - 1;
	while (low < high) {
		const mid = (low + high + 1) >>> 1;
		if (runs[mid].top <= top) low = mid;
		else high = mid - 1;
	}
	return runs[low] || null;
}

class BlockPrefixLayout {
	constructor(rowCount, rowHeights, rowWidths, gap, blockSize = LAYOUT_BLOCK_SIZE) {
		this.blockSize = blockSize;
		this.rowCount = rowCount;
		this.gap = gap;
		this.rowHeights = rowHeights;
		this.rowWidths = rowWidths;
		this.blockCount = Math.ceil(rowCount / blockSize);
		this.blockSums = new Float64Array(this.blockCount + 1);
		this.blockMaxWidth = new Float64Array(this.blockCount);
		let total = 0;
		let maxW = 1;
		for (let b = 0; b < this.blockCount; b++) {
			this.blockSums[b] = total;
			const start = b * blockSize;
			const end = Math.min(rowCount, start + blockSize);
			let sum = 0;
			let bMaxW = 1;
			for (let r = start; r < end; r++) {
				sum += rowHeights[r] + gap;
				if (rowWidths && rowWidths[r] > bMaxW) bMaxW = rowWidths[r];
			}
			total += sum;
			this.blockMaxWidth[b] = bMaxW;
			if (bMaxW > maxW) maxW = bMaxW;
		}
		this.blockSums[this.blockCount] = total;
		this.total = Math.max(0, total - gap);
		this.maxWidth = maxW;
	}

	rowTop(rowIdx) {
		if (rowIdx <= 0) return 0;
		if (rowIdx >= this.rowCount) return this.blockSums[this.blockCount];
		const b = Math.floor(rowIdx / this.blockSize);
		const start = b * this.blockSize;
		let top = this.blockSums[b];
		const gap = this.gap;
		const heights = this.rowHeights;
		for (let r = start; r < rowIdx; r++) top += heights[r] + gap;
		return top;
	}

	findRowByTop(top) {
		if (this.rowCount < 2 || top <= 0) return 0;
		if (top >= this.blockSums[this.blockCount]) return this.rowCount - 1;
		let low = 0, high = this.blockCount - 1;
		const sums = this.blockSums;
		while (low < high) {
			const mid = (low + high + 1) >>> 1;
			if (sums[mid] <= top) low = mid;
			else high = mid - 1;
		}
		const start = low * this.blockSize;
		const end = Math.min(this.rowCount, start + this.blockSize);
		let acc = sums[low];
		const gap = this.gap;
		const heights = this.rowHeights;
		for (let r = start; r < end; r++) {
			const next = acc + heights[r] + gap;
			if (top < next || r === end - 1) return r;
			acc = next;
		}
		return end - 1;
	}

	updateRow(rowIdx, newHeight, newWidth) {
		if (rowIdx < 0 || rowIdx >= this.rowCount) return { heightChanged: false, maxWidthChanged: false };
		const oldHeight = this.rowHeights[rowIdx];
		const deltaH = newHeight - oldHeight;
		const heightChanged = Math.abs(deltaH) > 1e-6;
		if (heightChanged) {
			this.rowHeights[rowIdx] = newHeight;
			const b = Math.floor(rowIdx / this.blockSize);
			for (let k = b + 1; k <= this.blockCount; k++) this.blockSums[k] += deltaH;
			this.total = Math.max(0, this.blockSums[this.blockCount] - this.gap);
		}
		let maxWidthChanged = false;
		if (this.rowWidths && newWidth !== undefined) {
			const oldW = this.rowWidths[rowIdx];
			if (Math.abs(newWidth - oldW) > 1e-6) {
				this.rowWidths[rowIdx] = newWidth;
				const b = Math.floor(rowIdx / this.blockSize);
				const prevBlockMax = this.blockMaxWidth[b];
				if (newWidth >= prevBlockMax) {
					this.blockMaxWidth[b] = newWidth;
				} else if (Math.abs(oldW - prevBlockMax) <= 1e-6) {
					const start = b * this.blockSize;
					const end = Math.min(this.rowCount, start + this.blockSize);
					let bMax = 1;
					for (let r = start; r < end; r++) {
						if (this.rowWidths[r] > bMax) bMax = this.rowWidths[r];
					}
					this.blockMaxWidth[b] = bMax;
				}
				const prevMax = this.maxWidth;
				if (this.blockMaxWidth[b] >= prevMax) {
					this.maxWidth = this.blockMaxWidth[b];
				} else if (Math.abs(prevBlockMax - prevMax) <= 1e-6) {
					let nextMax = 1;
					for (let k = 0; k < this.blockCount; k++) {
						if (this.blockMaxWidth[k] > nextMax) nextMax = this.blockMaxWidth[k];
					}
					this.maxWidth = nextMax;
				}
				maxWidthChanged = Math.abs(this.maxWidth - prevMax) > 1e-6;
			}
		}
		return { heightChanged, maxWidthChanged };
	}
}

function rowMetrics(view, rowIdx) {
	if (!view || rowIdx < 0 || rowIdx >= view.rowCount) return null;
	const stride = view.columns > 1 ? view.columns : 1;
	const start = rowIdx * stride;
	const end = Math.min(view.pageCount - 1, start + stride - 1);
	const u = view.uniform;
	if (u) {
		const width = stride > 1 && end === start ? u.singleWidth : u.rowWidth;
		return { row: rowIdx, start, end, top: rowIdx * u.step, height: u.rowHeight, width };
	}
	if (view.runs) {
		const run = findRunByRow(view.runs, rowIdx);
		if (!run) return null;
		const top = run.top + (rowIdx - run.startRow) * run.step;
		const width = stride > 1 && end === start && run.uniform ? run.singleWidth : run.rowWidth;
		return { row: rowIdx, start, end, top, height: run.rowHeight, width };
	}
	if (view.blockLayout) {
		return { row: rowIdx, start, end, top: view.blockLayout.rowTop(rowIdx), height: view.rowHeights[rowIdx], width: view.rowWidths ? view.rowWidths[rowIdx] : view.width };
	}
	return { row: rowIdx, start, end, top: view.rowOffsets[rowIdx], height: view.rowHeights[rowIdx], width: view.rowWidths ? view.rowWidths[rowIdx] : view.width };
}

function itemOffset(view, index) {
	const u = view.uniform;
	if (u) {
		if (index >= view.pageCount) return view.rowCount * u.step;
		const stride = view.columns > 1 ? view.columns : 1;
		return Math.floor(index / stride) * u.step;
	}
	if (view.runs) {
		if (index >= view.pageCount) return view.total + view.gap;
		const stride = view.columns > 1 ? view.columns : 1;
		const rowIdx = Math.floor(index / stride);
		const run = findRunByRow(view.runs, rowIdx);
		return run ? run.top + (rowIdx - run.startRow) * run.step : 0;
	}
	if (view.blockLayout) {
		if (index >= view.pageCount) return view.blockLayout.blockSums[view.blockLayout.blockCount];
		const stride = view.columns > 1 ? view.columns : 1;
		return view.blockLayout.rowTop(Math.floor(index / stride));
	}
	return view.offsets[index];
}

function itemHeight(view, index) {
	if (view.uniform) return view.uniform.itemHeight;
	if (view.runs) {
		const stride = view.columns > 1 ? view.columns : 1;
		const run = findRunByRow(view.runs, Math.floor(index / stride));
		if (!run) return 0;
		if (run.uniform) return run.itemHeight;
		return stride > 1 && index % 2 === 1 ? run.h1 : run.h0;
	}
	return view.heights ? view.heights[index] : view.offsets[index + 1] - view.offsets[index] - view.gap;
}

function itemWidth(view, index) {
	if (view.uniform) return view.uniform.itemWidth;
	if (view.runs) {
		const stride = view.columns > 1 ? view.columns : 1;
		const run = findRunByRow(view.runs, Math.floor(index / stride));
		if (!run) return 0;
		if (run.uniform) return run.itemWidth;
		return stride > 1 && index % 2 === 1 ? run.w1 : run.w0;
	}
	return view.widths ? view.widths[index] : 0;
}

function itemLeft(view, index) {
	const u = view.uniform;
	if (u) {
		if (view.columns <= 1) return 0;
		if (index % 2 === 0) return index + 1 >= view.pageCount ? u.lastLeft : u.left0;
		return u.left1;
	}
	if (view.runs) {
		if (view.columns <= 1) return 0;
		const run = findRunByRow(view.runs, index >> 1);
		if (!run) return 0;
		if (run.uniform) {
			if (index % 2 === 0) return index + 1 >= view.pageCount ? run.lastLeft : run.left0;
			return run.left1;
		}
		return index % 2 === 0 ? run.left0 : run.left1;
	}
	if (view.blockLayout && view.columns > 1 && view.rowWidths && view.widths) {
		const rowIdx = index >> 1;
		const start = rowIdx * 2;
		const rowLeft = (view.hostWidth - view.rowWidths[rowIdx]) / 2;
		if (index === start) return rowLeft;
		const spacing = view.rowWidths[rowIdx] - view.widths[start] - view.widths[index];
		return rowLeft + view.widths[start] + Math.max(0, spacing);
	}
	return view.lefts ? view.lefts[index] : 0;
}

function itemScale(view, index) {
	if (view.uniform) return view.uniform.scale;
	if (view.runs) {
		const stride = view.columns > 1 ? view.columns : 1;
		const run = findRunByRow(view.runs, Math.floor(index / stride));
		if (!run) return 1;
		if (run.uniform) return run.scale;
		return stride > 1 && index % 2 === 1 ? run.scale1 : run.scale0;
	}
	return view.scales ? view.scales[index] : 1;
}

function makeRowsView(view) {
	return new Proxy([], {
		get(target, prop) {
			if (prop === "length") return view.rowCount;
			if (typeof prop === "string") {
				const idx = Number(prop);
				if (Number.isInteger(idx) && idx >= 0 && idx < view.rowCount && String(idx) === prop) {
					return rowMetrics(view, idx);
				}
			}
			return Reflect.get(target, prop);
		},
	});
}

function makeUniformOffsets(view) {
	return new Proxy([], {
		get(target, prop) {
			if (prop === "length") return view.pageCount + 1;
			if (typeof prop === "string") {
				const idx = Number(prop);
				if (Number.isInteger(idx) && idx >= 0 && idx <= view.pageCount && String(idx) === prop) {
					return itemOffset(view, idx);
				}
			}
			return Reflect.get(target, prop);
		},
	});
}

function clearFlowPageError(shell, index) {
	if (!shell.classList.contains("error")) return;
	shell.classList.remove("error");
	const placeholder = shellPlaceholder(shell);
	if (placeholder) placeholder.textContent = `第${index + 1}页`;
}

function fastHash(value) {
	if (!value) return "0";
	let h1 = 0x811c9dc5, h2 = 0x9e3779b1;
	for (let i = 0; i < value.length; i++) {
		const c = value.charCodeAt(i);
		h1 = Math.imul(h1 ^ c, 0x01000193);
		h2 = Math.imul(h2 ^ c, 0x85ebca6b);
	}
	return `${value.length}:${(h1 >>> 0).toString(16)}:${(h2 >>> 0).toString(16)}`;
}

function sameElementAttributes(a, b) {
	if (a.attributes.length !== b.attributes.length) return false;
	for (const attr of a.attributes) {
		const other = attr.namespaceURI ? b.getAttributeNS(attr.namespaceURI, attr.localName) : b.getAttribute(attr.name);
		if (other !== attr.value) return false;
	}
	return true;
}

function syncElementAttributes(target, source) {
	for (const attr of [...target.attributes]) {
		if (attr.namespaceURI) {
			if (!source.hasAttributeNS(attr.namespaceURI, attr.localName)) target.removeAttributeNS(attr.namespaceURI, attr.localName);
		} else if (!source.hasAttribute(attr.name)) {
			target.removeAttribute(attr.name);
		}
	}
	for (const attr of source.attributes) {
		if (attr.namespaceURI) {
			if (target.getAttributeNS(attr.namespaceURI, attr.localName) !== attr.value) target.setAttributeNS(attr.namespaceURI, attr.name, attr.value);
		} else if (target.getAttribute(attr.name) !== attr.value) {
			target.setAttribute(attr.name, attr.value);
		}
	}
}

function getDefFingerprint(node) {
	if (!node) return "";
	let fp = svgDefFingerprint.get(node);
	if (fp !== undefined) return fp;
	fp = node.outerHTML || "";
	svgDefFingerprint.set(node, fp);
	return fp;
}

function indexPushById(map, id, node) {
	const existing = map.get(id);
	if (!existing) map.set(id, node);
	else if (Array.isArray(existing)) existing.push(node);
	else map.set(id, [existing, node]);
}

function indexGetByIdList(map, id) {
	const existing = map.get(id);
	if (!existing) return null;
	return Array.isArray(existing) ? existing : [existing];
}

function indexReplaceNode(map, id, oldNode, newNode) {
	const existing = map.get(id);
	if (!existing) {
		if (newNode) map.set(id, newNode);
		return;
	}
	if (existing === oldNode) {
		if (newNode) map.set(id, newNode);
		else map.delete(id);
		return;
	}
	if (Array.isArray(existing)) {
		const pos = existing.indexOf(oldNode);
		if (pos >= 0) {
			if (newNode) existing[pos] = newNode;
			else existing.splice(pos, 1);
		} else if (newNode) {
			existing.push(newNode);
		}
		if (!existing.length) map.delete(id);
		else if (existing.length === 1) map.set(id, existing[0]);
	}
}

function buildSVGPatchIndex(svg) {
	const byId = new Map();
	const defsById = new Map();
	let defs = null;
	let defsCount = 0;
	let bgRect = null;
	let count = 0;
	for (let child = svg.firstElementChild; child; child = child.nextElementSibling) {
		const tag = child.localName;
		if (tag === "defs") {
			defsCount++;
			if (!defs) defs = child;
		} else if (tag === "rect" && !bgRect) {
			bgRect = child;
		}
	}
	if (defs) {
		for (let d = defs.firstElementChild; d; d = d.nextElementSibling) {
			const did = d.getAttribute("id");
			if (did && !defsById.has(did)) defsById.set(did, d);
		}
	}
	const stack = [svg];
	while (stack.length) {
		const cur = stack.pop();
		for (let child = cur.firstElementChild; child; child = child.nextElementSibling) {
			const objId = child.getAttribute("data-ofd-object");
			const childId = objId ? "" : child.getAttribute("data-ofd-child");
			const id = objId || childId;
			if (id) {
				count++;
				indexPushById(byId, id, child);
			}
			if (child.firstElementChild && child.localName !== "defs") stack.push(child);
		}
	}
	const index = { byId, count, defs, defsCount, defsById, bgRect };
	svgPatchIndex.set(svg, index);
	return index;
}

function getSVGPatchIndex(svg) {
	if (!svg) return null;
	return svgPatchIndex.get(svg) || buildSVGPatchIndex(svg);
}

function invalidateSVGPatchIndex(svg) {
	if (svg) svgPatchIndex.delete(svg);
}

function patchSVGDefs(oldDefs, newDefs) {
	const defsById = arguments[2] || null;
	const oldById = new Map();
	const oldAnon = [];
	for (const child of [...oldDefs.children]) {
		const id = child.getAttribute("id");
		if (id && !oldById.has(id)) oldById.set(id, child);
		else oldAnon.push(child);
	}
	const kept = new Set();
	for (const next of [...newDefs.children]) {
		const id = next.getAttribute("id");
		const existing = id && !kept.has(id) ? oldById.get(id) : null;
		if (existing) {
			kept.add(id);
			if (getDefFingerprint(existing) !== getDefFingerprint(next) && !svgNodesFastEqual(existing, next)) {
				existing.replaceWith(next);
				if (defsById) defsById.set(id, next);
			}
		} else if (!id) {
			const nextFp = getDefFingerprint(next);
			const anonIdx = oldAnon.findIndex(node => getDefFingerprint(node) === nextFp);
			if (anonIdx >= 0) oldAnon.splice(anonIdx, 1);
			else oldDefs.append(next);
		} else {
			oldDefs.append(next);
			if (defsById) defsById.set(id, next);
		}
	}
	for (const [id, node] of oldById) {
		if (!kept.has(id)) {
			node.remove();
			if (defsById?.get(id) === node) defsById.delete(id);
		}
	}
	for (const node of oldAnon) node.remove();
}

function cleanSVGPreviewState(root) {
	for (const node of root.querySelectorAll("[data-ofd-object][transform], [data-ofd-child][transform], .edit-text-source")) {
		if (node.hasAttribute("transform") && (node.hasAttribute("data-ofd-object") || node.hasAttribute("data-ofd-child"))) {
			node.removeAttribute("transform");
		}
		if (node.classList.contains("edit-text-source")) {
			node.classList.remove("edit-text-source");
			if (!node.classList.length) node.removeAttribute("class");
		}
	}
}

function svgNodeKey(node) {
	if (node?.nodeType !== 1) return "";
	const obj = node.getAttribute("data-ofd-object");
	if (obj) return `o:${obj}`;
	const child = node.getAttribute("data-ofd-child");
	return child ? `c:${child}` : "";
}

function hasOfdChildFast(el) {
	for (let child = el.firstElementChild; child; child = child.nextElementSibling) {
		if (child.hasAttribute("data-ofd-child")) return true;
	}
	for (let child = el.firstElementChild; child; child = child.nextElementSibling) {
		if (child.firstElementChild && child.localName === "g" && hasOfdChildFast(child)) return true;
	}
	return false;
}

function svgNodesFastEqual(a, b) {
	if (a === b) return true;
	if (a.nodeType !== b.nodeType) return false;
	if (a.nodeType === 1) {
		if (a.tagName !== b.tagName || a.attributes.length !== b.attributes.length || a.childNodes.length !== b.childNodes.length) {
			return false;
		}
		if (!sameElementAttributes(a, b)) return false;
		const len = a.childNodes.length;
		if (len === 0) return true;
		if (len === 1 && a.firstChild.nodeType === 3 && b.firstChild.nodeType === 3) {
			return a.firstChild.data === b.firstChild.data;
		}
	}
	return a.isEqualNode(b);
}

function patchSVGContainer(oldParent, newParent, preservedDefs = null) {
	const oldByKey = new Map();
	const oldDefsList = [];
	const pushOldKey = (key, node) => {
		const existing = oldByKey.get(key);
		if (!existing) oldByKey.set(key, node);
		else if (Array.isArray(existing)) existing.push(node);
		else oldByKey.set(key, [existing, node]);
	};
	const popOldKey = key => {
		const existing = oldByKey.get(key);
		if (!existing) return null;
		if (Array.isArray(existing)) {
			const node = existing.shift();
			if (!existing.length) oldByKey.delete(key);
			return node;
		}
		oldByKey.delete(key);
		return existing;
	};
	const removeOldKeyNode = (key, node) => {
		const existing = oldByKey.get(key);
		if (!existing) return;
		if (existing === node) {
			oldByKey.delete(key);
		} else if (Array.isArray(existing)) {
			const idx = existing.indexOf(node);
			if (idx >= 0) existing.splice(idx, 1);
			if (!existing.length) oldByKey.delete(key);
		}
	};
	for (const child of oldParent.childNodes) {
		if (child === preservedDefs) continue;
		const key = svgNodeKey(child);
		if (key) pushOldKey(key, child);
		else if (child.nodeType === 1 && child.localName === "defs") oldDefsList.push(child);
	}
	const nextChildren = [...newParent.childNodes];
	const nextKeyCounts = new Map();
	let nextDefsCount = 0;
	for (const node of nextChildren) {
		const key = svgNodeKey(node);
		if (key) nextKeyCounts.set(key, (nextKeyCounts.get(key) || 0) + 1);
		else if (node.nodeType === 1 && node.localName === "defs") nextDefsCount++;
	}
	let cursor = oldParent.firstChild;
	const skipPreservedDefs = () => {
		while (cursor && cursor === preservedDefs) cursor = cursor.nextSibling;
	};
	for (const next of nextChildren) {
		skipPreservedDefs();
		if (next.nodeType === 1 && next.localName === "defs" && !svgNodeKey(next)) {
			nextDefsCount--;
			const existingDefs = oldDefsList.shift();
			if (existingDefs) {
				if (existingDefs === cursor) cursor = cursor.nextSibling;
				else oldParent.insertBefore(existingDefs, cursor);
				patchSVGDefs(existingDefs, next);
			} else {
				oldParent.insertBefore(next, cursor);
			}
			continue;
		}
		while (cursor) {
			if (cursor === preservedDefs) {
				cursor = cursor.nextSibling;
				continue;
			}
			const cursorKey = svgNodeKey(cursor);
			if (cursorKey && (nextKeyCounts.get(cursorKey) || 0) === 0) {
				const removed = cursor;
				cursor = cursor.nextSibling;
				removeOldKeyNode(cursorKey, removed);
				removed.remove();
				continue;
			}
			if (!cursorKey && cursor.nodeType === 1 && cursor.localName === "defs" && nextDefsCount <= 0) {
				const removed = cursor;
				cursor = cursor.nextSibling;
				const di = oldDefsList.indexOf(removed);
				if (di >= 0) oldDefsList.splice(di, 1);
				removed.remove();
				continue;
			}
			break;
		}
		const key = svgNodeKey(next);
		if (key) {
			const rem = (nextKeyCounts.get(key) || 0) - 1;
			if (rem > 0) nextKeyCounts.set(key, rem);
			else nextKeyCounts.delete(key);
			const match = popOldKey(key);
			if (match) {
				const canRecurseGroup = match.tagName === next.tagName && match.localName === "g"
					&& (hasOfdChildFast(match) && hasOfdChildFast(next) || Boolean(match.querySelector("image") && next.querySelector("image")));
				if (canRecurseGroup) {
					if (match !== cursor) oldParent.insertBefore(match, cursor);
					else cursor = cursor.nextSibling;
					syncElementAttributes(match, next);
					patchSVGContainer(match, next);
				} else if (svgNodesFastEqual(match, next)) {
					if (match !== cursor) oldParent.insertBefore(match, cursor);
					else cursor = cursor.nextSibling;
				} else if (match === cursor) {
					cursor = cursor.nextSibling;
					match.replaceWith(next);
				} else {
					match.remove();
					oldParent.insertBefore(next, cursor);
				}
			} else {
				oldParent.insertBefore(next, cursor);
			}
			continue;
		}
		while (cursor) {
			if (cursor === preservedDefs) {
				cursor = cursor.nextSibling;
				continue;
			}
			const cursorKey = svgNodeKey(cursor);
			if (cursorKey && oldByKey.has(cursorKey)) {
				const skipped = cursor;
				cursor = cursor.nextSibling;
				if ((nextKeyCounts.get(cursorKey) || 0) === 0) {
					removeOldKeyNode(cursorKey, skipped);
					skipped.remove();
				}
				continue;
			}
			if (!cursorKey && cursor.nodeType === 1 && cursor.localName === "defs") {
				cursor = cursor.nextSibling;
				continue;
			}
			break;
		}
		if (cursor && cursor.nodeType === next.nodeType && !svgNodeKey(cursor)) {
			if (cursor.nodeType === 1 && cursor.tagName === next.tagName) {
				if (svgNodesFastEqual(cursor, next)) {
					cursor = cursor.nextSibling;
					continue;
				}
				if (cursor.localName === "g" && sameElementAttributes(cursor, next)) {
					patchSVGContainer(cursor, next);
					cursor = cursor.nextSibling;
					continue;
				}
				const after = cursor.nextSibling;
				cursor.replaceWith(next);
				cursor = after;
				continue;
			}
			if (cursor.nodeType !== 1 && cursor.isEqualNode(next)) {
				cursor = cursor.nextSibling;
				continue;
			}
			if (cursor.nodeType === 1) {
				const peek = cursor.nextSibling;
				if (peek && peek !== preservedDefs && !svgNodeKey(peek) && peek.nodeType === 1 && peek.tagName === next.tagName) {
					cursor.remove();
					cursor = peek;
					if (svgNodesFastEqual(cursor, next)) {
						cursor = cursor.nextSibling;
						continue;
					}
					if (cursor.localName === "g" && sameElementAttributes(cursor, next)) {
						patchSVGContainer(cursor, next);
						cursor = cursor.nextSibling;
						continue;
					}
					const after = cursor.nextSibling;
					cursor.replaceWith(next);
					cursor = after;
					continue;
				}
				oldParent.insertBefore(next, cursor);
				continue;
			}
			const after = cursor.nextSibling;
			cursor.replaceWith(next);
			cursor = after;
		} else {
			oldParent.insertBefore(next, cursor);
		}
	}
	while (cursor) {
		const remove = cursor;
		cursor = cursor.nextSibling;
		if (remove !== preservedDefs) remove.remove();
	}
	for (const stale of oldByKey.values()) {
		if (Array.isArray(stale)) {
			for (const node of stale) node.remove();
		} else {
			stale.remove();
		}
	}
	for (const staleDef of oldDefsList) staleDef.remove();
}

function applyPreserveHidden(root, preserveHidden) {
	if (!root || !preserveHidden?.size) return;
	for (const node of root.querySelectorAll("[data-ofd-object], [data-ofd-child]")) {
		if (preserveHidden.has(svgNodeKey(node))) node.classList.add("edit-text-source");
	}
}

function patchSVGDirtyObjects(oldSvg, newSvg, dirtyIds, preserveHidden = null) {
	if (!oldSvg || !newSvg || !Array.isArray(dirtyIds) || !dirtyIds.length) return false;
	if (oldSvg.getAttribute("viewBox") !== newSvg.getAttribute("viewBox")
		|| oldSvg.getAttribute("width") !== newSvg.getAttribute("width")
		|| oldSvg.getAttribute("height") !== newSvg.getAttribute("height")) {
		return false;
	}
	const uniqueIds = [];
	const seen = new Set();
	for (let i = 0; i < dirtyIds.length; i++) {
		const id = String(dirtyIds[i] || "").trim();
		if (!id || seen.has(id)) continue;
		seen.add(id);
		uniqueIds.push(id);
	}
	if (!uniqueIds.length) return false;
	const oldIndex = getSVGPatchIndex(oldSvg);
	const newIndex = buildSVGPatchIndex(newSvg);
	const oldBg = oldIndex.bgRect;
	const newBg = newIndex.bgRect;
	if (Boolean(oldBg) !== Boolean(newBg) || (oldBg && newBg && !sameElementAttributes(oldBg, newBg))) {
		return false;
	}
	if (oldIndex.count !== newIndex.count) return false;
	const pairs = [];
	for (let i = 0; i < uniqueIds.length; i++) {
		const id = uniqueIds[i];
		const oldMatches = indexGetByIdList(oldIndex.byId, id);
		const newMatches = indexGetByIdList(newIndex.byId, id);
		if (!oldMatches?.length || !newMatches?.length || oldMatches.length !== newMatches.length) return false;
		for (let j = 0; j < oldMatches.length; j++) {
			const oldNode = oldMatches[j];
			const newNode = newMatches[j];
			if (!oldNode.parentNode) return false;
			const oldParentKey = svgNodeKey(oldNode.parentNode);
			const newParentKey = svgNodeKey(newNode.parentNode);
			if (oldParentKey !== newParentKey) return false;
			pairs.push([id, oldNode, newNode]);
		}
	}
	if (oldIndex.defsCount > 1 || newIndex.defsCount > 1) return false;
	const oldDefs = oldIndex.defs;
	const newDefs = newIndex.defs;
	let addedDefs = null;
	if (oldDefs && !newDefs) {
		if (oldDefs.children.length > 0) return false;
	} else if (oldDefs && newDefs) {
		const oldChildren = oldDefs.children;
		const newChildren = newDefs.children;
		if (newChildren.length < oldChildren.length) return false;
		const oldById = oldIndex.defsById;
		if (oldById.size !== oldChildren.length) return false;
		const newById = newIndex.defsById;
		if (newById.size !== newChildren.length) return false;
		addedDefs = [];
		let seenAdded = false;
		for (let i = 0; i < newChildren.length; i++) {
			const child = newChildren[i];
			const id = child.getAttribute("id");
			if (!id) return false;
			if (oldById.has(id)) {
				if (seenAdded) return false;
			} else {
				seenAdded = true;
				addedDefs.push(child);
			}
		}
		for (const [id, oldNode] of oldById) {
			const newNode = newById.get(id);
			if (!newNode || getDefFingerprint(oldNode) !== getDefFingerprint(newNode)) return false;
		}
	}
	if (oldDefs && newDefs) {
		for (let i = 0; i < addedDefs.length; i++) {
			const defNode = addedDefs[i];
			const did = defNode.getAttribute("id");
			oldDefs.append(defNode);
			if (did) oldIndex.defsById.set(did, defNode);
		}
	} else if (!oldDefs && newDefs) {
		oldSvg.prepend(newDefs);
		oldIndex.defs = newDefs;
		oldIndex.defsCount = 1;
		oldIndex.defsById = newIndex.defsById;
	} else if (oldDefs && !newDefs) {
		oldDefs.remove();
		oldIndex.defs = null;
		oldIndex.defsCount = 0;
		oldIndex.defsById.clear();
	}
	cleanSVGPreviewState(oldSvg);
	const snapped = oldSvg._snappedPaths;
	const artworkMap = oldSvg._artworkMap || null;
	for (let i = 0; i < pairs.length; i++) {
		const [id, oldNode, newNode] = pairs[i];
		if (!oldNode.isConnected) continue;
		if (snapped?.size) {
			snapped.delete(oldNode);
			if (oldNode.firstElementChild) {
				for (const path of oldNode.querySelectorAll("path")) snapped.delete(path);
			}
		}
		if (preserveHidden?.size) {
			if (preserveHidden.has(svgNodeKey(newNode))) newNode.classList.add("edit-text-source");
			applyPreserveHidden(newNode, preserveHidden);
		}
		const hadNested = Boolean(oldNode.firstElementChild?.querySelector?.("[data-ofd-object], [data-ofd-child]")
			|| newNode.firstElementChild?.querySelector?.("[data-ofd-object], [data-ofd-child]"));
		oldNode.replaceWith(newNode);
		if (hadNested) {
			invalidateSVGPatchIndex(oldSvg);
			oldSvg._artworkMap = null;
		} else {
			indexReplaceNode(oldIndex.byId, id, oldNode, newNode);
			if (artworkMap) {
				const artEntry = artworkMap.get(id);
				if (artEntry && artEntry.node === oldNode) artEntry.node = newNode;
			}
		}
	}
	if (preserveHidden?.size) applyPreserveHidden(oldSvg, preserveHidden);
	oldSvg._hairlineCandidates = null;
	oldSvg._clipRectMap = null;
	oldSvg._hairlineSnapKey = "";
	oldSvg._hairlineQuickKey = "";
	return true;
}

function mod1000(value) {
	const scaled = Math.round(value * 1000);
	return ((scaled % 1000) + 1000) % 1000;
}

function fmtSnapNum(value) {
	const rounded = Math.round(value * 10000) / 10000;
	return rounded === 0 ? "0" : String(rounded);
}

function fmtSnapSW(value) {
	if (!(value > 0) || !Number.isFinite(value)) return "0";
	if (value >= 1e-2) return fmtSnapNum(value);
	return String(Number(value.toPrecision(6)));
}

function snapStrokeCenter(pos, widthPx) {
	return (widthPx & 1) ? Math.round(pos - 0.5) + 0.5 : Math.round(pos);
}

function mulSVGMatrix(m1, m2) {
	return {
		a: m1.a * m2.a + m1.c * m2.b,
		b: m1.b * m2.a + m1.d * m2.b,
		c: m1.a * m2.c + m1.c * m2.d,
		d: m1.b * m2.c + m1.d * m2.d,
		e: m1.a * m2.e + m1.c * m2.f + m1.e,
		f: m1.b * m2.e + m1.d * m2.f + m1.f,
	};
}

function parseTransformArgs(str) {
	const vals = [];
	const len = str.length;
	let i = 0;
	while (i < len) {
		while (i < len) {
			const c = str.charCodeAt(i);
			if (c <= 32 || c === 44) i++;
			else break;
		}
		if (i >= len) break;
		SVG_PATH_NUM_RE.lastIndex = i;
		const match = SVG_PATH_NUM_RE.exec(str);
		if (!match) return null;
		const v = Number(match[0]);
		if (!Number.isFinite(v)) return null;
		vals.push(v);
		i = SVG_PATH_NUM_RE.lastIndex;
	}
	return vals;
}

function parseSVGTransformMatrix(raw) {
	if (!raw) return null;
	const text = raw.trim();
	if (!text) return null;
	SVG_TRANSFORM_FN_RE.lastIndex = 0;
	let lastEnd = 0;
	let cur = null;
	let match;
	while ((match = SVG_TRANSFORM_FN_RE.exec(text)) !== null) {
		for (let k = lastEnd; k < match.index; k++) {
			const c = text.charCodeAt(k);
			if (c > 32 && c !== 44) return null;
		}
		lastEnd = SVG_TRANSFORM_FN_RE.lastIndex;
		const fn = match[1].toLowerCase();
		const args = parseTransformArgs(match[2]);
		if (!args || !args.length) return null;
		let step = null;
		if (fn === "matrix" && args.length === 6) {
			step = { a: args[0], b: args[1], c: args[2], d: args[3], e: args[4], f: args[5] };
		} else if (fn === "translate" && (args.length === 1 || args.length === 2)) {
			step = { a: 1, b: 0, c: 0, d: 1, e: args[0], f: args.length === 2 ? args[1] : 0 };
		} else if (fn === "scale" && (args.length === 1 || args.length === 2)) {
			step = { a: args[0], b: 0, c: 0, d: args.length === 2 ? args[1] : args[0], e: 0, f: 0 };
		} else if (fn === "rotate" && (args.length === 1 || args.length === 3)) {
			const deg = ((args[0] % 360) + 360) % 360;
			let cos, sin;
			if (deg === 0) { cos = 1; sin = 0; }
			else if (deg === 90) { cos = 0; sin = 1; }
			else if (deg === 180) { cos = -1; sin = 0; }
			else if (deg === 270) { cos = 0; sin = -1; }
			else {
				const rad = args[0] * Math.PI / 180;
				cos = Math.cos(rad);
				sin = Math.sin(rad);
			}
			if (args.length === 3) {
				const cx = args[1], cy = args[2];
				step = { a: cos, b: sin, c: -sin, d: cos, e: cx - cos * cx + sin * cy, f: cy - sin * cx - cos * cy };
			} else {
				step = { a: cos, b: sin, c: -sin, d: cos, e: 0, f: 0 };
			}
		} else if (fn === "skewx" && args.length === 1) {
			step = { a: 1, b: 0, c: Math.tan(args[0] * Math.PI / 180), d: 1, e: 0, f: 0 };
		} else if (fn === "skewy" && args.length === 1) {
			step = { a: 1, b: Math.tan(args[0] * Math.PI / 180), c: 0, d: 1, e: 0, f: 0 };
		} else {
			return null;
		}
		cur = cur ? mulSVGMatrix(cur, step) : step;
	}
	for (let k = lastEnd; k < text.length; k++) {
		const c = text.charCodeAt(k);
		if (c > 32 && c !== 44) return null;
	}
	return cur;
}

function makePhysMapper(ctm, dpr) {
	if (!ctm) return null;
	const mxx = ctm.a * dpr, mxy = ctm.c * dpr, mtx = ctm.e * dpr;
	const myx = ctm.b * dpr, myy = ctm.d * dpr, mty = ctm.f * dpr;
	if (!Number.isFinite(mxx) || !Number.isFinite(mxy) || !Number.isFinite(mtx)
		|| !Number.isFinite(myx) || !Number.isFinite(myy) || !Number.isFinite(mty)) return null;
	const eps = 1e-4;
	if (Math.abs(mxy) <= eps && Math.abs(myx) <= eps) {
		const sx = Math.abs(mxx), sy = Math.abs(myy);
		if (!(sx > 1e-4 && sy > 1e-4) || Math.abs(sx - sy) > Math.max(sx, sy) * 1e-2) return null;
		return {
			swapped: false,
			scale: (sx + sy) * 0.5,
			toPhysX: x => mxx * x + mtx,
			toPhysY: (x, y) => myy * y + mty,
			fromPhysX: px => (px - mtx) / mxx,
			fromPhysY: (px, py) => (py - mty) / myy,
			key: `${mxx.toFixed(4)}|${myy.toFixed(4)}|${mod1000(mtx)}|${mod1000(mty)}`,
		};
	}
	if (Math.abs(mxx) <= eps && Math.abs(myy) <= eps) {
		const sx = Math.abs(myx), sy = Math.abs(mxy);
		if (!(sx > 1e-4 && sy > 1e-4) || Math.abs(sx - sy) > Math.max(sx, sy) * 1e-2) return null;
		return {
			swapped: true,
			scale: (sx + sy) * 0.5,
			toPhysX: (x, y) => mxy * y + mtx,
			toPhysY: x => myx * x + mty,
			fromPhysX: (px, py) => (py - mty) / myx,
			fromPhysY: px => (px - mtx) / mxy,
			key: `R|${mxy.toFixed(4)}|${myx.toFixed(4)}|${mod1000(mtx)}|${mod1000(mty)}`,
		};
	}
	return null;
}

function orthoEdgeHoriz(a, b) {
	const dx = b[0] - a[0], dy = b[1] - a[1];
	const ax = Math.abs(dx), ay = Math.abs(dy);
	if (ax <= 1e-6 && ay <= 1e-6) return null;
	if (ax > 1e-4 && ay > 1e-4) return null;
	return ay <= ax;
}

function parseOrthoSubpaths(d) {
	if (!d || HAIRLINE_CURVE_RE.test(d)) return null;
	const len = d.length;
	let i = 0;
	const skipSep = () => {
		while (i < len) {
			const c = d.charCodeAt(i);
			if (c <= 32 || c === 44) i++;
			else break;
		}
	};
	const readNum = () => {
		skipSep();
		if (i >= len) return NaN;
		SVG_PATH_NUM_RE.lastIndex = i;
		const match = SVG_PATH_NUM_RE.exec(d);
		if (!match) return NaN;
		i = SVG_PATH_NUM_RE.lastIndex;
		return Number(match[0]);
	};
	const isCmdChar = c => (c >= 65 && c <= 90) || (c >= 97 && c <= 122);
	const subpaths = [];
	let curPts = null;
	let cx = 0, cy = 0, sx = 0, sy = 0;
	let cmd = "";
	const pushPoint = (nx, ny) => {
		const prev = curPts[curPts.length - 1];
		const dx = nx - prev[0], dy = ny - prev[1];
		if (Math.abs(dx) <= 1e-6 && Math.abs(dy) <= 1e-6) return true;
		if (Math.abs(dx) > 1e-4 && Math.abs(dy) > 1e-4) return false;
		if (curPts.length >= 2) {
			const before = curPts[curPts.length - 2];
			const prevHoriz = orthoEdgeHoriz(before, prev);
			const curHoriz = Math.abs(dy) <= Math.abs(dx);
			if (prevHoriz === null) return false;
			if (prevHoriz === curHoriz) {
				const dot = curHoriz ? (prev[0] - before[0]) * dx : (prev[1] - before[1]) * dy;
				if (dot < 0) return false;
				prev[0] = nx;
				prev[1] = ny;
				return true;
			}
		}
		curPts.push([nx, ny]);
		return true;
	};
	const finishSubpath = closed => {
		if (!curPts) return true;
		if (closed) {
			if (curPts.length < 2) return false;
			const last = curPts[curPts.length - 1];
			const first = curPts[0];
			if (Math.abs(last[0] - first[0]) <= 1e-6 && Math.abs(last[1] - first[1]) <= 1e-6) {
				curPts.pop();
			} else if (orthoEdgeHoriz(last, first) === null) {
				return false;
			}
			while (curPts.length >= 3) {
				const n = curPts.length;
				const pPrev = curPts[n - 2], pLast = curPts[n - 1], pFirst = curPts[0];
				const hPrev = orthoEdgeHoriz(pPrev, pLast);
				const hClose = orthoEdgeHoriz(pLast, pFirst);
				if (hPrev === null || hClose === null) return false;
				if (hPrev === hClose) {
					const dot = hClose
						? (pLast[0] - pPrev[0]) * (pFirst[0] - pLast[0])
						: (pLast[1] - pPrev[1]) * (pFirst[1] - pLast[1]);
					if (dot < 0) return false;
					curPts.pop();
					continue;
				}
				const pSecond = curPts[1];
				const hFirst = orthoEdgeHoriz(pFirst, pSecond);
				if (hFirst === null) return false;
				if (hClose === hFirst) {
					const dot = hClose
						? (pFirst[0] - pLast[0]) * (pSecond[0] - pFirst[0])
						: (pFirst[1] - pLast[1]) * (pSecond[1] - pFirst[1]);
					if (dot < 0) return false;
					curPts.shift();
					continue;
				}
				break;
			}
			if (curPts.length < 4 || (curPts.length & 1) !== 0) return false;
			const n = curPts.length;
			const edgesHoriz = new Array(n);
			for (let e = 0; e < n; e++) {
				const h = orthoEdgeHoriz(curPts[e], curPts[(e + 1) % n]);
				if (h === null) return false;
				edgesHoriz[e] = h;
			}
			for (let e = 0; e < n; e++) {
				if (edgesHoriz[e] === edgesHoriz[(e + 1) % n]) return false;
			}
			subpaths.push({ points: curPts, closed: true, edgesHoriz });
		} else {
			if (curPts.length < 2) return false;
			const edgeCount = curPts.length - 1;
			const edgesHoriz = new Array(edgeCount);
			for (let e = 0; e < edgeCount; e++) {
				const h = orthoEdgeHoriz(curPts[e], curPts[e + 1]);
				if (h === null) return false;
				edgesHoriz[e] = h;
			}
			for (let e = 0; e + 1 < edgeCount; e++) {
				if (edgesHoriz[e] === edgesHoriz[e + 1]) return false;
			}
			subpaths.push({ points: curPts, closed: false, edgesHoriz });
		}
		curPts = null;
		return true;
	};
	while (true) {
		skipSep();
		if (i >= len) break;
		const code = d.charCodeAt(i);
		if (isCmdChar(code)) {
			cmd = d[i++];
		} else if (!cmd) {
			return null;
		}
		if (cmd === "M" || cmd === "m") {
			if (!finishSubpath(false)) return null;
			const x = readNum(), y = readNum();
			if (!Number.isFinite(x) || !Number.isFinite(y)) return null;
			cx = cmd === "m" ? cx + x : x;
			cy = cmd === "m" ? cy + y : y;
			sx = cx;
			sy = cy;
			curPts = [[cx, cy]];
			cmd = cmd === "m" ? "l" : "L";
		} else if (cmd === "L" || cmd === "l") {
			if (!curPts) return null;
			const x = readNum(), y = readNum();
			if (!Number.isFinite(x) || !Number.isFinite(y)) return null;
			cx = cmd === "l" ? cx + x : x;
			cy = cmd === "l" ? cy + y : y;
			if (!pushPoint(cx, cy)) return null;
		} else if (cmd === "H" || cmd === "h") {
			if (!curPts) return null;
			const x = readNum();
			if (!Number.isFinite(x)) return null;
			cx = cmd === "h" ? cx + x : x;
			if (!pushPoint(cx, cy)) return null;
		} else if (cmd === "V" || cmd === "v") {
			if (!curPts) return null;
			const y = readNum();
			if (!Number.isFinite(y)) return null;
			cy = cmd === "v" ? cy + y : y;
			if (!pushPoint(cx, cy)) return null;
		} else if (cmd === "Z" || cmd === "z") {
			if (!finishSubpath(true)) return null;
			cx = sx;
			cy = sy;
			cmd = "";
		} else {
			return null;
		}
	}
	if (!finishSubpath(false)) return null;
	return subpaths.length ? subpaths : null;
}

function isNonePaint(value) {
	if (!value) return true;
	const lower = value.trim().toLowerCase();
	return !lower || lower === "none" || lower === "transparent";
}

function isSolidPaint(value) {
	if (isNonePaint(value)) return false;
	return !value.trim().toLowerCase().startsWith("url(");
}

function parseOpacityAttr(value, fallback) {
	if (value === null || value === "") return fallback;
	const n = Number(value);
	return Number.isFinite(n) ? n : fallback;
}

function hasNonScalingStroke(value) {
	if (!value) return false;
	const parts = value.trim().toLowerCase().split(/\s+/);
	for (let i = 0; i < parts.length; i++) {
		if (parts[i] === "non-scaling-stroke") return true;
	}
	return false;
}

function hasActiveMarker(node) {
	for (const attr of ["marker-start", "marker-mid", "marker-end"]) {
		const val = node.getAttribute(attr);
		if (val && val.trim().toLowerCase() !== "none") return true;
	}
	return false;
}

function getPathOriginalRecord(el) {
	let rec = svgHairlineOriginals.get(el);
	if (rec) return rec;
	const d = el.getAttribute("d") || "";
	rec = {
		d,
		hasStrokeWidth: el.hasAttribute("stroke-width"),
		strokeWidthAttr: el.getAttribute("stroke-width"),
		subpaths: parseOrthoSubpaths(d),
	};
	svgHairlineOriginals.set(el, rec);
	return rec;
}

function restorePathOriginal(el) {
	const rec = svgHairlineOriginals.get(el);
	if (!rec) return;
	if (el.getAttribute("d") !== rec.d) el.setAttribute("d", rec.d);
	if (rec.hasStrokeWidth) {
		if (el.getAttribute("stroke-width") !== rec.strokeWidthAttr) el.setAttribute("stroke-width", rec.strokeWidthAttr);
	} else if (el.hasAttribute("stroke-width")) {
		el.removeAttribute("stroke-width");
	}
}

export function restoreSVGHairlineSnap(svg) {
	if (!svg) return;
	const snapped = svg._snappedPaths;
	if (snapped?.size) {
		for (const el of snapped) {
			if (el) restorePathOriginal(el);
		}
		snapped.clear();
	}
	svg._hairlineSnapKey = "";
	svg._hairlineQuickKey = "";
}

function findCrossSnap(rawVal, isMinEnd, orthPos, selfHalfW, selfRawHalf, cap, refs, maxRefHalf) {
	if (!refs.length) return Math.round(rawVal);
	const maxGap = selfRawHalf + maxRefHalf + 0.5;
	let lo = 0, hi = refs.length;
	const lowerBound = rawVal - maxGap;
	while (lo < hi) {
		const mid = (lo + hi) >> 1;
		if (refs[mid].rawPos < lowerBound) lo = mid + 1;
		else hi = mid;
	}
	let best = null, bestDist = Infinity;
	const upperBound = rawVal + maxGap;
	for (let k = lo; k < refs.length; k++) {
		const ref = refs[k];
		if (ref.rawPos > upperBound) break;
		const dist = Math.abs(rawVal - ref.rawPos);
		const tol = selfRawHalf + ref.rawHalf + 0.5;
		if (dist > tol || dist >= bestDist) continue;
		if (orthPos < ref.min - tol || orthPos > ref.max + tol) continue;
		best = ref;
		bestDist = dist;
	}
	if (!best) return Math.round(rawVal);
	const ext = cap === "square" ? 0 : Math.min(selfHalfW, best.halfW);
	const target = isMinEnd ? best.pos - ext : best.pos + ext;
	const maxShift = Math.max(1.0, selfHalfW + 0.5);
	if (Math.abs(target - rawVal) <= maxShift) return target;
	if (isMinEnd && rawVal > best.rawPos) {
		const inner = best.pos + best.halfW;
		if (Math.abs(inner - rawVal) <= maxShift) return Math.min(Math.round(rawVal), Math.floor(inner));
	} else if (!isMinEnd && rawVal < best.rawPos) {
		const inner = best.pos - best.halfW;
		if (Math.abs(inner - rawVal) <= maxShift) return Math.max(Math.round(rawVal), Math.ceil(inner));
	}
	return Math.round(rawVal);
}

function appendOrthoSubpathD(parts, physPts, closed, mapper) {
	if (physPts.length < 2) return false;
	const baseLen = parts.length;
	const firstX = fmtSnapNum(mapper.fromPhysX(physPts[0][0], physPts[0][1]));
	const firstY = fmtSnapNum(mapper.fromPhysY(physPts[0][0], physPts[0][1]));
	let prevX = firstX;
	let prevY = firstY;
	let segCount = 0;
	parts.push(`M${prevX} ${prevY}`);
	for (let i = 1; i < physPts.length; i++) {
		const lx = fmtSnapNum(mapper.fromPhysX(physPts[i][0], physPts[i][1]));
		const ly = fmtSnapNum(mapper.fromPhysY(physPts[i][0], physPts[i][1]));
		if (lx === prevX && ly === prevY) continue;
		if (lx === prevX) parts.push(`V${ly}`);
		else if (ly === prevY) parts.push(`H${lx}`);
		else parts.push(`L${lx} ${ly}`);
		prevX = lx;
		prevY = ly;
		segCount++;
	}
	if (closed) {
		if (segCount < 3 || (prevX === firstX && prevY === firstY)) {
			parts.length = baseLen;
			return false;
		}
		parts.push("Z");
		return true;
	}
	if (segCount < 1) {
		parts.length = baseLen;
		return false;
	}
	return true;
}

function getSVGClipRectMap(svg) {
	if (svg._clipRectMap) return svg._clipRectMap;
	const map = new Map();
	const clipPaths = svg.getElementsByTagNameNS("http://www.w3.org/2000/svg", "clipPath");
	for (let i = 0; i < clipPaths.length; i++) {
		const cp = clipPaths[i];
		const id = cp.getAttribute("id");
		if (!id) continue;
		const units = (cp.getAttribute("clipPathUnits") || "").trim();
		if ((units && units !== "userSpaceOnUse") || cp.hasAttribute("clip-path") || cp.hasAttribute("transform")) {
			map.set(id, null);
			continue;
		}
		const child = cp.firstElementChild;
		if (!child || child.nextElementSibling || child.hasAttribute("transform") || child.hasAttribute("clip-path")) {
			map.set(id, null);
			continue;
		}
		const tag = (child.localName || child.tagName || "").toLowerCase();
		let rect = null;
		if (tag === "rect") {
			const rx = Number(child.getAttribute("rx") || 0);
			const ry = Number(child.getAttribute("ry") || 0);
			if (!(rx > 0) && !(ry > 0)) {
				const x = Number(child.getAttribute("x") || 0);
				const y = Number(child.getAttribute("y") || 0);
				const w = Number(child.getAttribute("width"));
				const h = Number(child.getAttribute("height"));
				if (Number.isFinite(x) && Number.isFinite(y) && w > 0 && h > 0 && Number.isFinite(w) && Number.isFinite(h)) {
					rect = { minX: x, minY: y, maxX: x + w, maxY: y + h };
				}
			}
		} else if (tag === "path") {
			const subpaths = parseOrthoSubpaths(child.getAttribute("d") || "");
			if (subpaths && subpaths.length === 1 && subpaths[0].closed && subpaths[0].points.length === 4) {
				const pts = subpaths[0].points;
				let minX = pts[0][0], maxX = pts[0][0], minY = pts[0][1], maxY = pts[0][1];
				for (let k = 1; k < 4; k++) {
					if (pts[k][0] < minX) minX = pts[k][0];
					if (pts[k][0] > maxX) maxX = pts[k][0];
					if (pts[k][1] < minY) minY = pts[k][1];
					if (pts[k][1] > maxY) maxY = pts[k][1];
				}
				if (maxX > minX && maxY > minY) {
					rect = { minX, minY, maxX, maxY };
				}
			}
		}
		map.set(id, rect);
	}
	svg._clipRectMap = map;
	return map;
}

function parseHairlineClipAttr(node, clipMap) {
	const raw = node.getAttribute("clip-path");
	if (!raw) return undefined;
	const trimmed = raw.trim();
	if (!trimmed || trimmed.toLowerCase() === "none") return undefined;
	const match = HAIRLINE_CLIP_URL_RE.exec(trimmed);
	if (!match) return null;
	return clipMap.get(match[1]) || null;
}

function collectHairlineCandidates(root, baseState, ctmNode, localMatrix, clips, clipMap, out) {
	for (let node = root.firstElementChild; node; node = node.nextElementSibling) {
		const tag = (node.localName || node.tagName || "").toLowerCase();
		if (HAIRLINE_SKIP_TAGS.has(tag)) continue;
		let nodeCtm = ctmNode;
		let nodeMat = localMatrix;
		const trAttr = node.getAttribute("transform");
		if (trAttr && trAttr.trim()) {
			const parsed = parseSVGTransformMatrix(trAttr);
			if (parsed) {
				nodeMat = nodeMat ? mulSVGMatrix(nodeMat, parsed) : parsed;
			} else {
				nodeCtm = node;
				nodeMat = null;
			}
		}
		const clipRect = parseHairlineClipAttr(node, clipMap);
		if (clipRect === null) continue;
		const nodeClips = clipRect ? (clips ? clips.concat({ rect: clipRect, ctmNode: nodeCtm, localMatrix: nodeMat }) : [{ rect: clipRect, ctmNode: nodeCtm, localMatrix: nodeMat }]) : clips;
		const strokeAttr = node.getAttribute("stroke");
		if (tag === "path") {
			const effectiveStroke = strokeAttr !== null ? strokeAttr : baseState.stroke;
			if (!isSolidPaint(effectiveStroke)) continue;
			const cachedPath = svgHairlineOriginals.get(node);
			const styleAttr = node.getAttribute("style");
			if (baseState.styleConflict || (styleAttr !== null && HAIRLINE_STYLE_CONFLICT_RE.test(styleAttr))) continue;
			const opacity = baseState.opacity * parseOpacityAttr(node.getAttribute("opacity"), 1);
			const strokeOpacity = parseOpacityAttr(node.getAttribute("stroke-opacity"), baseState.strokeOpacity);
			if (opacity < 0.999 || strokeOpacity < 0.999) continue;
			const vecAttr = node.getAttribute("vector-effect");
			if (hasNonScalingStroke(vecAttr !== null ? vecAttr : baseState.vec)) continue;
			if (baseState.hasMarker || hasActiveMarker(node)) continue;
			const dashAttr = node.getAttribute("stroke-dasharray");
			const dash = dashAttr !== null ? dashAttr : baseState.dash;
			if (dash && dash.trim().toLowerCase() !== "none") continue;
			const capAttr = node.getAttribute("stroke-linecap");
			const capLower = ((capAttr !== null ? capAttr : baseState.cap) || "").trim().toLowerCase();
			if (capLower !== "" && capLower !== "butt" && capLower !== "square") continue;
			const swAttr = cachedPath ? (cachedPath.hasStrokeWidth ? cachedPath.strokeWidthAttr : null) : node.getAttribute("stroke-width");
			const swRaw = (swAttr !== null ? swAttr : baseState.strokeWidth);
			let swVal = 1;
			if (swRaw !== null && swRaw !== "") {
				const trimmed = swRaw.trim();
				if (!HAIRLINE_SW_NUM_RE.test(trimmed)) continue;
				swVal = Number(trimmed);
			}
			if (!(swVal > 0) || !Number.isFinite(swVal)) continue;
			const fillAttr = node.getAttribute("fill");
			const fill = fillAttr !== null ? fillAttr : baseState.fill;
			const fillOpacity = parseOpacityAttr(node.getAttribute("fill-opacity"), baseState.fillOpacity);
			const hasFill = !isNonePaint(fill) && fillOpacity > 0;
			const rec = getPathOriginalRecord(node);
			if (!rec.subpaths || (hasFill && !rec.subpaths.every(sp => sp.closed && sp.points.length === 4))) continue;
			out.push({ el: node, rec, origSW: swVal, cap: capLower, ctmNode: nodeCtm, localMatrix: nodeMat, clips: nodeClips });
			continue;
		}
		if (!node.firstElementChild) continue;
		const opacity = baseState.opacity * parseOpacityAttr(node.getAttribute("opacity"), 1);
		if (opacity <= 0) continue;
		const fillAttr = node.getAttribute("fill");
		const swAttr = node.getAttribute("stroke-width");
		const dashAttr = node.getAttribute("stroke-dasharray");
		const capAttr = node.getAttribute("stroke-linecap");
		const vecAttr = node.getAttribute("vector-effect");
		const styleAttr = node.getAttribute("style");
		const state = {
			fill: fillAttr !== null ? fillAttr : baseState.fill,
			stroke: strokeAttr !== null ? strokeAttr : baseState.stroke,
			strokeWidth: swAttr !== null ? swAttr : baseState.strokeWidth,
			dash: dashAttr !== null ? dashAttr : baseState.dash,
			cap: capAttr !== null ? capAttr : baseState.cap,
			vec: vecAttr !== null ? vecAttr : baseState.vec,
			opacity,
			strokeOpacity: parseOpacityAttr(node.getAttribute("stroke-opacity"), baseState.strokeOpacity),
			fillOpacity: parseOpacityAttr(node.getAttribute("fill-opacity"), baseState.fillOpacity),
			styleConflict: baseState.styleConflict || (styleAttr !== null && HAIRLINE_STYLE_CONFLICT_RE.test(styleAttr)),
			hasMarker: baseState.hasMarker || hasActiveMarker(node),
		};
		collectHairlineCandidates(node, state, nodeCtm, nodeMat, nodeClips, clipMap, out);
	}
}

function getSVGHairlineCandidates(svg) {
	if (Array.isArray(svg._hairlineCandidates)) return svg._hairlineCandidates;
	const candidates = [];
	const clipMap = getSVGClipRectMap(svg);
	const rootClip = parseHairlineClipAttr(svg, clipMap);
	if (rootClip === null) {
		svg._hairlineCandidates = candidates;
		return candidates;
	}
	const initClips = rootClip ? [{ rect: rootClip, ctmNode: null, localMatrix: null }] : null;
	const rootStyle = svg.getAttribute("style");
	collectHairlineCandidates(svg, {
		fill: svg.getAttribute("fill") ?? "#000",
		stroke: svg.getAttribute("stroke") ?? "none",
		strokeWidth: svg.getAttribute("stroke-width"),
		dash: svg.getAttribute("stroke-dasharray") ?? "",
		cap: svg.getAttribute("stroke-linecap") ?? "",
		vec: svg.getAttribute("vector-effect") ?? "",
		opacity: parseOpacityAttr(svg.getAttribute("opacity"), 1),
		strokeOpacity: parseOpacityAttr(svg.getAttribute("stroke-opacity"), 1),
		fillOpacity: parseOpacityAttr(svg.getAttribute("fill-opacity"), 1),
		styleConflict: rootStyle !== null && HAIRLINE_STYLE_CONFLICT_RE.test(rootStyle),
		hasMarker: hasActiveMarker(svg),
	}, null, null, initClips, clipMap, candidates);
	svg._hairlineCandidates = candidates;
	return candidates;
}

function parseSVGViewBox(svg) {
	const raw = svg.getAttribute("viewBox");
	if (raw) {
		const parts = raw.trim().split(SVG_VIEWBOX_SEP_RE);
		if (parts.length === 4) {
			const minX = Number(parts[0]), minY = Number(parts[1]), vbW = Number(parts[2]), vbH = Number(parts[3]);
			if (Number.isFinite(minX) && Number.isFinite(minY) && vbW > 0 && vbH > 0 && Number.isFinite(vbW) && Number.isFinite(vbH)) {
				return { minX, minY, vbW, vbH };
			}
		}
	}
	const parseLen = attr => {
		const s = (svg.getAttribute(attr) || "").trim();
		if (!s) return 0;
		const m = /^([+-]?(?:\d+\.?\d*|\.\d+))(mm|px|pt|in|cm)?$/i.exec(s);
		if (!m) return 0;
		const val = Number(m[1]);
		if (!(val > 0) || !Number.isFinite(val)) return 0;
		const unit = (m[2] || "").toLowerCase();
		if (unit === "mm") return val * MM_TO_PX;
		if (unit === "cm") return val * 10 * MM_TO_PX;
		if (unit === "in") return val * 96;
		if (unit === "pt") return val * 96 / 72;
		return val;
	};
	const w = parseLen("width"), h = parseLen("height");
	return w > 0 && h > 0 ? { minX: 0, minY: 0, vbW: w, vbH: h } : null;
}

function deriveSVGRootCTM(svg, hint = null) {
	const surface = hint ? null : svg.parentElement?.classList?.contains("page-surface") ? svg.parentElement : null;
	const widthPx = hint?.widthPx ?? surface?._pageWidthPx ?? 0;
	const heightPx = hint?.heightPx ?? surface?._pageHeightPx ?? 0;
	const scale = hint?.scale ?? surface?._scale ?? 0;
	const rawRot = hint?.rotation ?? surface?._rotation;
	if (!(widthPx > 0 && heightPx > 0 && scale > 0 && typeof rawRot === "number")) return null;
	const rot = ((rawRot % 360) + 360) % 360;
	if (rot !== 0 && rot !== 90 && rot !== 180 && rot !== 270) return null;
	const vb = parseSVGViewBox(svg);
	if (!vb) return null;
	const par = (svg.getAttribute("preserveAspectRatio") || "").trim().toLowerCase();
	let sx, sy, ox, oy;
	if (par === "none") {
		sx = widthPx / vb.vbW;
		sy = heightPx / vb.vbH;
		ox = -vb.minX * sx;
		oy = -vb.minY * sy;
	} else {
		const k = Math.min(widthPx / vb.vbW, heightPx / vb.vbH);
		sx = k;
		sy = k;
		ox = (widthPx - vb.vbW * k) * 0.5 - vb.minX * k;
		oy = (heightPx - vb.vbH * k) * 0.5 - vb.minY * k;
	}
	const viewW = hint?.viewWidthPx ?? surface?._viewWidthPx ?? (rot % 180 ? heightPx : widthPx);
	const viewH = hint?.viewHeightPx ?? surface?._viewHeightPx ?? (rot % 180 ? widthPx : heightPx);
	const tx = rot === 90 || rot === 180 ? viewW : 0;
	const ty = rot >= 180 ? viewH : 0;
	if (rot === 0) return { a: scale * sx, b: 0, c: 0, d: scale * sy, e: scale * ox, f: scale * oy };
	if (rot === 90) return { a: 0, b: scale * sx, c: -scale * sy, d: 0, e: scale * (tx - oy), f: scale * ox };
	if (rot === 180) return { a: -scale * sx, b: 0, c: 0, d: -scale * sy, e: scale * (tx - ox), f: scale * (ty - oy) };
	return { a: 0, b: -scale * sx, c: scale * sy, d: 0, e: scale * oy, f: scale * (ty - ox) };
}

function computeSVGHairlineWrites(svg, dpr, hint = null) {
	if (!svg || !(dpr > 0 && Number.isFinite(dpr))) return null;
	const quickKey = hint && hint.scale > 0 && hint.widthPx > 0 && hint.heightPx > 0 && typeof hint.rotation === "number"
		? `${dpr.toFixed(4)}|${hint.scale.toFixed(5)}|${hint.rotation}|${hint.widthPx.toFixed(2)}|${hint.heightPx.toFixed(2)}`
		: "";
	if (quickKey && svg._hairlineQuickKey === quickKey) return null;
	let rootCTM = deriveSVGRootCTM(svg, hint);
	if (!rootCTM) {
		if (!svg.isConnected) return null;
		try {
			rootCTM = svg.getScreenCTM?.();
		} catch {
			return null;
		}
	}
	const rootMapper = makePhysMapper(rootCTM, dpr);
	if (!rootMapper) return null;
	const snapKey = `${dpr.toFixed(4)}|${rootMapper.key}`;
	if (svg._hairlineSnapKey === snapKey) {
		if (quickKey) svg._hairlineQuickKey = quickKey;
		return null;
	}
	const prevSnapped = svg._snappedPaths;
	const candidates = getSVGHairlineCandidates(svg);
	if (!candidates.length && !prevSnapped?.size) {
		svg._hairlineSnapKey = snapKey;
		if (quickKey) svg._hairlineQuickKey = quickKey;
		return null;
	}
	const hRefs = [];
	const vRefs = [];
	let maxHHalf = 0;
	let maxVHalf = 0;
	const work = [];
	let nodeCTMCache = null;
	let rootInv = null;
	let skippedDisconnectedCTM = false;
	const resolveMapper = (ctmNode, localMatrix, holder) => {
		if (!ctmNode && !localMatrix) return rootMapper;
		let baseCTM = rootCTM;
		if (ctmNode) {
			if (holder._ctmRelMatrix) {
				baseCTM = mulSVGMatrix(rootCTM, holder._ctmRelMatrix);
			} else {
				if (!svg.isConnected) {
					skippedDisconnectedCTM = true;
					return null;
				}
				if (!nodeCTMCache) nodeCTMCache = new Map();
				if (nodeCTMCache.has(ctmNode)) {
					baseCTM = nodeCTMCache.get(ctmNode);
				} else {
					try { baseCTM = ctmNode.getScreenCTM?.() || null; }
					catch { baseCTM = null; }
					nodeCTMCache.set(ctmNode, baseCTM);
				}
				if (!baseCTM) return null;
				if (rootInv === null) {
					const det = rootCTM.a * rootCTM.d - rootCTM.b * rootCTM.c;
					rootInv = Number.isFinite(det) && Math.abs(det) > 1e-12
						? { a: rootCTM.d / det, b: -rootCTM.b / det, c: -rootCTM.c / det, d: rootCTM.a / det, e: (rootCTM.c * rootCTM.f - rootCTM.d * rootCTM.e) / det, f: (rootCTM.b * rootCTM.e - rootCTM.a * rootCTM.f) / det }
						: false;
				}
				if (rootInv) holder._ctmRelMatrix = mulSVGMatrix(rootInv, baseCTM);
			}
		}
		const combined = localMatrix ? mulSVGMatrix(baseCTM, localMatrix) : baseCTM;
		return makePhysMapper(combined, dpr);
	};
	const clipEps = 0.05;
	for (let i = 0; i < candidates.length; i++) {
		const item = candidates[i];
		const mapper = resolveMapper(item.ctmNode, item.localMatrix, item);
		if (!mapper) continue;
		let clipBox = null;
		if (item.clips?.length) {
			let cMinX = -Infinity, cMinY = -Infinity, cMaxX = Infinity, cMaxY = Infinity;
			let clipOK = true;
			for (let c = 0; c < item.clips.length; c++) {
				const cl = item.clips[c];
				const cMapper = (cl.ctmNode === item.ctmNode && cl.localMatrix === item.localMatrix)
					? mapper
					: resolveMapper(cl.ctmNode, cl.localMatrix, cl);
				if (!cMapper) {
					clipOK = false;
					break;
				}
				const x0 = cMapper.toPhysX(cl.rect.minX, cl.rect.minY);
				const y0 = cMapper.toPhysY(cl.rect.minX, cl.rect.minY);
				const x1 = cMapper.toPhysX(cl.rect.maxX, cl.rect.maxY);
				const y1 = cMapper.toPhysY(cl.rect.maxX, cl.rect.maxY);
				const lx0 = Math.min(x0, x1), lx1 = Math.max(x0, x1);
				const ly0 = Math.min(y0, y1), ly1 = Math.max(y0, y1);
				if (lx0 > cMinX) cMinX = lx0;
				if (ly0 > cMinY) cMinY = ly0;
				if (lx1 < cMaxX) cMaxX = lx1;
				if (ly1 < cMaxY) cMaxY = ly1;
			}
			if (!clipOK || !(cMaxX > cMinX && cMaxY > cMinY)) continue;
			clipBox = { minX: cMinX, minY: cMinY, maxX: cMaxX, maxY: cMaxY };
		}
		const rawPx = item.origSW * mapper.scale;
		if (!(rawPx > 0)) continue;
		const wPx = Math.max(1, Math.round(rawPx));
		const halfW = wPx * 0.5;
		const rawHalf = rawPx * 0.5;
		const capRawPad = item.cap === "square" ? rawHalf : 0;
		const spWork = [];
		const subpaths = item.rec.subpaths;
		const prevHLen = hRefs.length;
		const prevVLen = vRefs.length;
		let clipBlocked = false;
		for (let s = 0; s < subpaths.length; s++) {
			const sp = subpaths[s];
			const physPts = new Array(sp.points.length);
			for (let p = 0; p < sp.points.length; p++) {
				const pt = sp.points[p];
				physPts[p] = [mapper.toPhysX(pt[0], pt[1]), mapper.toPhysY(pt[0], pt[1])];
			}
			const n = physPts.length;
			const edgeCount = sp.edgesHoriz.length;
			const edges = new Array(edgeCount);
			for (let e = 0; e < edgeCount; e++) {
				const a = physPts[e];
				const b = physPts[(e + 1) % n];
				const horiz = mapper.swapped ? !sp.edgesHoriz[e] : sp.edgesHoriz[e];
				if (horiz) {
					const rawPos = (a[1] + b[1]) * 0.5;
					const pos = snapStrokeCenter(rawPos, wPx);
					const minX = Math.min(a[0], b[0]), maxX = Math.max(a[0], b[0]);
					if (clipBox && (
						rawPos - rawHalf < clipBox.minY - clipEps || rawPos + rawHalf > clipBox.maxY + clipEps
						|| pos - halfW < clipBox.minY - clipEps || pos + halfW > clipBox.maxY + clipEps
						|| minX - capRawPad < clipBox.minX - clipEps || maxX + capRawPad > clipBox.maxX + clipEps
					)) {
						clipBlocked = true;
						break;
					}
					edges[e] = { horiz: true, rawPos, pos };
					hRefs.push({ rawPos, pos, min: minX, max: maxX, halfW, rawHalf });
				} else {
					const rawPos = (a[0] + b[0]) * 0.5;
					const pos = snapStrokeCenter(rawPos, wPx);
					const minY = Math.min(a[1], b[1]), maxY = Math.max(a[1], b[1]);
					if (clipBox && (
						rawPos - rawHalf < clipBox.minX - clipEps || rawPos + rawHalf > clipBox.maxX + clipEps
						|| pos - halfW < clipBox.minX - clipEps || pos + halfW > clipBox.maxX + clipEps
						|| minY - capRawPad < clipBox.minY - clipEps || maxY + capRawPad > clipBox.maxY + clipEps
					)) {
						clipBlocked = true;
						break;
					}
					edges[e] = { horiz: false, rawPos, pos };
					vRefs.push({ rawPos, pos, min: minY, max: maxY, halfW, rawHalf });
				}
			}
			if (clipBlocked) break;
			spWork.push({ physPts, closed: sp.closed, edges });
		}
		if (clipBlocked) {
			hRefs.length = prevHLen;
			vRefs.length = prevVLen;
			continue;
		}
		if (hRefs.length > prevHLen && rawHalf > maxHHalf) maxHHalf = rawHalf;
		if (vRefs.length > prevVLen && rawHalf > maxVHalf) maxVHalf = rawHalf;
		work.push({ el: item.el, mapper, wPx, halfW, rawHalf, cap: item.cap, clipBox, spWork });
	}
	if (hRefs.length > 1) hRefs.sort((a, b) => a.rawPos - b.rawPos);
	if (vRefs.length > 1) vRefs.sort((a, b) => a.rawPos - b.rawPos);
	const writes = [];
	for (let i = 0; i < work.length; i++) {
		const job = work[i];
		const parts = [];
		let valid = true;
		for (let s = 0; s < job.spWork.length; s++) {
			const sp = job.spWork[s];
			const pts = sp.physPts;
			const edges = sp.edges;
			const m = edges.length;
			const outPts = new Array(pts.length);
			if (m === 1) {
				const e0 = edges[0];
				if (e0.horiz) {
					const x0 = findCrossSnap(pts[0][0], pts[0][0] <= pts[1][0], e0.rawPos, job.halfW, job.rawHalf, job.cap, vRefs, maxVHalf);
					const x1 = findCrossSnap(pts[1][0], pts[1][0] < pts[0][0], e0.rawPos, job.halfW, job.rawHalf, job.cap, vRefs, maxVHalf);
					outPts[0] = [x0, e0.pos];
					outPts[1] = [x1, e0.pos];
				} else {
					const y0 = findCrossSnap(pts[0][1], pts[0][1] <= pts[1][1], e0.rawPos, job.halfW, job.rawHalf, job.cap, hRefs, maxHHalf);
					const y1 = findCrossSnap(pts[1][1], pts[1][1] < pts[0][1], e0.rawPos, job.halfW, job.rawHalf, job.cap, hRefs, maxHHalf);
					outPts[0] = [e0.pos, y0];
					outPts[1] = [e0.pos, y1];
				}
			} else if (sp.closed) {
				for (let k = 0; k < pts.length; k++) {
					const prev = edges[(k - 1 + m) % m];
					const next = edges[k];
					if (prev.horiz === next.horiz) {
						valid = false;
						break;
					}
					outPts[k] = prev.horiz ? [next.pos, prev.pos] : [prev.pos, next.pos];
				}
			} else {
				const eFirst = edges[0];
				if (eFirst.horiz) {
					const x0 = findCrossSnap(pts[0][0], pts[0][0] <= pts[1][0], eFirst.rawPos, job.halfW, job.rawHalf, job.cap, vRefs, maxVHalf);
					outPts[0] = [x0, eFirst.pos];
				} else {
					const y0 = findCrossSnap(pts[0][1], pts[0][1] <= pts[1][1], eFirst.rawPos, job.halfW, job.rawHalf, job.cap, hRefs, maxHHalf);
					outPts[0] = [eFirst.pos, y0];
				}
				for (let k = 1; k < pts.length - 1; k++) {
					const prev = edges[k - 1], next = edges[k];
					if (prev.horiz === next.horiz) {
						valid = false;
						break;
					}
					outPts[k] = prev.horiz ? [next.pos, prev.pos] : [prev.pos, next.pos];
				}
				const eLast = edges[m - 1];
				const lastIdx = pts.length - 1;
				if (valid) {
					if (eLast.horiz) {
						const xn = findCrossSnap(pts[lastIdx][0], pts[lastIdx][0] < pts[lastIdx - 1][0], eLast.rawPos, job.halfW, job.rawHalf, job.cap, vRefs, maxVHalf);
						outPts[lastIdx] = [xn, eLast.pos];
					} else {
						const yn = findCrossSnap(pts[lastIdx][1], pts[lastIdx][1] < pts[lastIdx - 1][1], eLast.rawPos, job.halfW, job.rawHalf, job.cap, hRefs, maxHHalf);
						outPts[lastIdx] = [eLast.pos, yn];
					}
				}
			}
			if (valid && !sp.closed) {
				for (let e = 0; e < m; e++) {
					const a0 = pts[e], b0 = pts[e + 1];
					const a1 = outPts[e], b1 = outPts[e + 1];
					if (edges[e].horiz) {
						if ((b1[0] - a1[0]) * (b0[0] - a0[0]) <= 0) {
							valid = false;
							break;
						}
					} else if ((b1[1] - a1[1]) * (b0[1] - a0[1]) <= 0) {
						valid = false;
						break;
					}
				}
			}
			if (valid && job.clipBox) {
				const cb = job.clipBox;
				const endPad = job.cap === "square" ? job.halfW : 0;
				for (let e = 0; e < m; e++) {
					const a1 = outPts[e], b1 = outPts[(e + 1) % outPts.length];
					if (edges[e].horiz) {
						const ex0 = Math.min(a1[0], b1[0]) - endPad, ex1 = Math.max(a1[0], b1[0]) + endPad;
						const ey = edges[e].pos;
						if (ex0 < cb.minX - clipEps || ex1 > cb.maxX + clipEps || ey - job.halfW < cb.minY - clipEps || ey + job.halfW > cb.maxY + clipEps) {
							valid = false;
							break;
						}
					} else {
						const ey0 = Math.min(a1[1], b1[1]) - endPad, ey1 = Math.max(a1[1], b1[1]) + endPad;
						const ex = edges[e].pos;
						if (ey0 < cb.minY - clipEps || ey1 > cb.maxY + clipEps || ex - job.halfW < cb.minX - clipEps || ex + job.halfW > cb.maxX + clipEps) {
							valid = false;
							break;
						}
					}
				}
			}
			if (!valid || !appendOrthoSubpathD(parts, outPts, sp.closed, job.mapper)) {
				valid = false;
				break;
			}
		}
		if (!valid) continue;
		const nextD = parts.join("");
		if (nextD) {
			writes.push({ el: job.el, nextD, nextSW: fmtSnapSW(job.wPx / job.mapper.scale) });
		}
	}
	return { svg, snapKey, quickKey, prevSnapped, writes, complete: !skippedDisconnectedCTM };
}

function commitSVGHairlineWrites(plan) {
	if (!plan) return;
	const { svg, snapKey, quickKey, prevSnapped, writes, complete } = plan;
	const nextSnapped = new Set();
	for (let i = 0; i < writes.length; i++) {
		const { el, nextD, nextSW } = writes[i];
		if (el.getAttribute("d") !== nextD) el.setAttribute("d", nextD);
		if (el.getAttribute("stroke-width") !== nextSW) el.setAttribute("stroke-width", nextSW);
		nextSnapped.add(el);
	}
	if (prevSnapped?.size) {
		for (const el of prevSnapped) {
			if (!nextSnapped.has(el)) restorePathOriginal(el);
		}
	}
	svg._snappedPaths = nextSnapped;
	svg._hairlineSnapKey = complete ? snapKey : "";
	svg._hairlineQuickKey = complete && quickKey ? quickKey : "";
}

export function snapSVGHairlines(svg, dpr = window.devicePixelRatio || 1) {
	const plan = computeSVGHairlineWrites(svg, dpr, arguments[2] ?? null);
	if (plan) commitSVGHairlineWrites(plan);
}

function patchSVGInPlace(oldSvg, newSvg, preserveHidden = null, dirtyIds = null) {
	if (!oldSvg || !newSvg) return newSvg || oldSvg;
	if (dirtyIds?.length && patchSVGDirtyObjects(oldSvg, newSvg, dirtyIds, preserveHidden)) {
		return oldSvg;
	}
	restoreSVGHairlineSnap(oldSvg);
	oldSvg._hairlineCandidates = null;
	oldSvg._clipRectMap = null;
	if (oldSvg.tagName !== newSvg.tagName
		|| oldSvg.getAttribute("viewBox") !== newSvg.getAttribute("viewBox")
		|| oldSvg.getAttribute("width") !== newSvg.getAttribute("width")
		|| oldSvg.getAttribute("height") !== newSvg.getAttribute("height")) {
		if (preserveHidden?.size) applyPreserveHidden(newSvg, preserveHidden);
		invalidateSVGPatchIndex(oldSvg);
		oldSvg.replaceWith(newSvg);
		newSvg._artworkMap = null;
		return newSvg;
	}
	cleanSVGPreviewState(oldSvg);
	syncElementAttributes(oldSvg, newSvg);
	const oldDefs = oldSvg.querySelector(":scope > defs");
	const newDefs = newSvg.querySelector(":scope > defs");
	let syncedDefs = null;
	if (oldDefs && newDefs) {
		patchSVGDefs(oldDefs, newDefs);
		newDefs.remove();
		syncedDefs = oldDefs;
	} else if (!oldDefs && newDefs) {
		oldSvg.prepend(newDefs);
		syncedDefs = newDefs;
	} else if (oldDefs && !newDefs) {
		oldDefs.remove();
	}
	patchSVGContainer(oldSvg, newSvg, syncedDefs);
	if (preserveHidden?.size) applyPreserveHidden(oldSvg, preserveHidden);
	oldSvg._syncImages = Boolean(newSvg._syncImages);
	oldSvg._artworkMap = null;
	invalidateSVGPatchIndex(oldSvg);
	return oldSvg;
}

export function resolveDefaultView({ viewportWidth = window.innerWidth, pageCount = 0, pageLayout = 1, page = null, rotation = 0 } = {}) {
	if (viewportWidth <= DEFAULT_VIEW_POLICY.compactWidth) {
		return { continuous: DEFAULT_VIEW_POLICY.compact.continuous, fitMode: DEFAULT_VIEW_POLICY.compact.fitMode };
	}
	const width = page ? (rotation % 180 ? page.height : page.width) : 0;
	const height = page ? (rotation % 180 ? page.width : page.height) : 0;
	const tall = width > 0 && height > width * DEFAULT_VIEW_POLICY.tallPageRatio;
	const landscapeOrSquare = width > 0 && height > 0 && width >= height;
	const fitMode = tall ? "width" : (landscapeOrSquare || pageCount <= 1 || pageLayout > 1 ? "height" : "width");
	return { continuous: DEFAULT_VIEW_POLICY.wide.continuous, fitMode };
}

export function createPageView(context) {
	let scrollbarMeasurement = null;
	let scrollbarDirty = true;
	let scrollbarFrame = 0;
	let thumbMetricsCache = null;
	const invalidateThumbMetrics = () => { thumbMetricsCache = null; };
	const getThumbStyleMetrics = (view = null, layout = context.state?.pageLayout || 1) => {
		const viewport = view?.viewport || context.el?.navigationContent;
		const host = view?.host || context.el?.pageList;
		if (!thumbMetricsCache && viewport) {
			const navStyle = getComputedStyle(viewport);
			thumbMetricsCache = {
				padTop: Number.parseFloat(navStyle.paddingTop) || 0,
				padBottom: Number.parseFloat(navStyle.paddingBottom) || 0,
				padLeft: Number.parseFloat(navStyle.paddingLeft) || 0,
				padRight: Number.parseFloat(navStyle.paddingRight) || 0,
				gapSingle: null,
				gapGrouped: null,
			};
		}
		if (!thumbMetricsCache) return { padTop: 0, padBottom: 0, padLeft: 0, padRight: 0, gap: 0 };
		const grouped = layout > 1;
		const key = grouped ? "gapGrouped" : "gapSingle";
		if (thumbMetricsCache[key] === null && host) {
			thumbMetricsCache[key] = Number.parseFloat(getComputedStyle(host).columnGap) || 0;
		}
		return {
			padTop: thumbMetricsCache.padTop,
			padBottom: thumbMetricsCache.padBottom,
			padLeft: thumbMetricsCache.padLeft,
			padRight: thumbMetricsCache.padRight,
			gap: thumbMetricsCache[key] || 0,
		};
	};
	const markScrollbarDirty = () => {
		scrollbarDirty = true;
		invalidateThumbMetrics();
	};
	window.addEventListener("resize", markScrollbarDirty, { passive: true });
	window.visualViewport?.addEventListener("resize", markScrollbarDirty, { passive: true });
	let heightFitWidthLimit = 0;
	let appliedHeightFitWidthLimit = 0;
	let widthFitTarget = 0;
	let appliedWidthFitTarget = 0;
	const thumbRefreshTimers = new Map();
	let rasterUpgradeTimer = 0;
	let rasterUpgradeForce = false;
	let lastHairlineDPR = window.devicePixelRatio || 1;
	let hairlineSnapTimer = 0;
	let hairlineSnapFrame = 0;
	let hairlineSnapIdleRaf = 0;
	const cancelHairlineIdle = () => {
		if (hairlineSnapIdleRaf) {
			cancelAnimationFrame(hairlineSnapIdleRaf);
			hairlineSnapIdleRaf = 0;
		}
	};
	const cancelHairlineSnap = () => {
		if (hairlineSnapTimer) {
			clearTimeout(hairlineSnapTimer);
			hairlineSnapTimer = 0;
		}
		if (hairlineSnapFrame) {
			cancelAnimationFrame(hairlineSnapFrame);
			hairlineSnapFrame = 0;
		}
		cancelHairlineIdle();
	};
	const handleDPRChange = () => {
		if (pageView.displayMode() === "raster") pageView.scheduleRasterClarityCheck(true);
		else pageView.scheduleHairlineSnap();
	};
	const watchHairlineDPR = () => {
		if (typeof window.matchMedia !== "function") return;
		const media = window.matchMedia(`(resolution: ${window.devicePixelRatio || 1}dppx)`);
		const onChange = () => {
			if (typeof media.addEventListener !== "function" && typeof media.removeListener === "function") media.removeListener(onChange);
			lastHairlineDPR = window.devicePixelRatio || 1;
			handleDPRChange();
			watchHairlineDPR();
		};
		if (typeof media.addEventListener === "function") media.addEventListener("change", onChange, { once: true });
		else if (typeof media.addListener === "function") media.addListener(onChange);
	};
	watchHairlineDPR();
	window.visualViewport?.addEventListener("resize", () => {
		const nextDPR = window.devicePixelRatio || 1;
		if (Math.abs(nextDPR - lastHairlineDPR) > 1e-4) {
			lastHairlineDPR = nextDPR;
			handleDPRChange();
		}
	}, { passive: true });
	const clearThumbRefreshTimers = () => {
		for (const entry of thumbRefreshTimers.values()) {
			clearTimeout(entry.timer);
			if (entry.idle && typeof cancelIdleCallback === "function") cancelIdleCallback(entry.idle);
		}
		thumbRefreshTimers.clear();
	};
	const clearRasterUpgradeTimer = () => {
		if (rasterUpgradeTimer) {
			clearTimeout(rasterUpgradeTimer);
			rasterUpgradeTimer = 0;
		}
		rasterUpgradeForce = false;
	};
	const clearRelativeScrollTimer = view => {
		if (!view) return;
		if (view.relativeScrollTimer) {
			clearTimeout(view.relativeScrollTimer);
			view.relativeScrollTimer = 0;
		}
		if (view.relativeScrollEndHandler) {
			view.viewport?.removeEventListener("scrollend", view.relativeScrollEndHandler);
			view.relativeScrollEndHandler = null;
		}
		view.relativeScrollPending = false;
	};
	const virtualScrollTop = (view, logical, inset, metrics = pageView.virtualScrollMetrics(view, inset)) => {
		const { maxTop, bottomInset, contentScrollMax, contentLogicalMax } = metrics;
		if (view.total <= SCROLL_SEGMENT_SIZE) return Math.max(0, Math.min(maxTop, logical + inset));
		if (logical <= 0) return Math.max(0, logical + inset);
		if (logical >= contentLogicalMax) return Math.min(maxTop, maxTop - bottomInset + logical - contentLogicalMax);
		return inset + (contentScrollMax > 0 && contentLogicalMax > 0 ? logical * contentScrollMax / contentLogicalMax : 0);
	};
	const applyIncrementalBlockSizeUpdate = (targetState, dirtyIndices) => {
		const view = targetState.pageWindow;
		if (!view?.blockLayout || !dirtyIndices?.length) return false;
		const doc = targetState.doc;
		if (!doc) return false;
		const count = doc.pageCount || 0;
		const layout = targetState.pageLayout || 1;
		const anchor = pageView.scaleAnchor(0);
		const spacing = layout > 1 && !targetState.continuous ? PAGE_LAYOUT_GAP : 0;
		const touchedRows = new Set();
		for (let i = 0; i < dirtyIndices.length; i++) {
			const idx = dirtyIndices[i];
			if (idx >= 0 && idx < count) touchedRows.add(layout > 1 ? (idx >> 1) : idx);
		}
		let anyChanged = false;
		let maxWidthChanged = false;
		if (layout > 1) {
			const factor = MM_TO_PX * targetState.scale;
			for (const rowIdx of touchedRows) {
				const start = rowIdx * 2;
				const end = Math.min(count - 1, start + 1);
				const p0 = pageView.pageViewSize(pageView.pageInfo(start));
				const w0 = p0.width * factor, h0 = p0.height * factor;
				view.widths[start] = Math.max(1, w0);
				view.heights[start] = Math.max(1, h0);
				let groupWidth = w0, rowHeight = h0;
				if (end > start) {
					const p1 = pageView.pageViewSize(pageView.pageInfo(end));
					const w1 = p1.width * factor, h1 = p1.height * factor;
					view.widths[end] = Math.max(1, w1);
					view.heights[end] = Math.max(1, h1);
					groupWidth = w0 + w1 + spacing;
					rowHeight = Math.max(h0, h1);
				}
				const res = view.blockLayout.updateRow(rowIdx, rowHeight, groupWidth);
				if (res.heightChanged || res.maxWidthChanged) anyChanged = true;
				if (res.maxWidthChanged) maxWidthChanged = true;
			}
		} else {
			const inlineSpace = view.pageSpace ?? pageView.pageSpace();
			const clientW = view.viewportWidth || context.el.viewerPanel.clientWidth;
			const maxWidth = targetState.fitMode === "width"
				? (widthFitTarget > 0 ? Math.min(Math.max(1, clientW - inlineSpace * 2), widthFitTarget) : Math.max(1, clientW - inlineSpace * 2))
				: targetState.fitMode === "height"
					? (heightFitWidthLimit > 0 ? Math.min(Math.max(1, clientW - inlineSpace * 2), heightFitWidthLimit) : Math.max(1, clientW - inlineSpace * 2))
					: null;
			for (const rowIdx of touchedRows) {
				const page = pageView.pageInfo(rowIdx);
				const size = pageView.pageViewSize(page);
				const scale = pageView.pageScale(page, targetState.scale, targetState.fitMode, maxWidth);
				const h = Math.max(1, size.height * MM_TO_PX) * scale;
				const w = Math.max(1, size.width * MM_TO_PX) * scale;
				view.widths[rowIdx] = w;
				view.heights[rowIdx] = h;
				const res = view.blockLayout.updateRow(rowIdx, h, w);
				if (res.heightChanged || res.maxWidthChanged) anyChanged = true;
				if (res.maxWidthChanged) maxWidthChanged = true;
			}
		}
		if (!anyChanged) return true;
		view.total = view.blockLayout.total;
		view.hostWidth = view.blockLayout.maxWidth;
		const extent = Math.min(SCROLL_SEGMENT_SIZE, view.total);
		if (maxWidthChanged) view.host.style.width = `${view.hostWidth}px`;
		if (view.hostHeight !== extent) {
			view.host.style.height = `${extent}px`;
			view.hostHeight = extent;
		}
		for (let i = 0; i < dirtyIndices.length; i++) {
			const idx = dirtyIndices[i];
			const shell = view.nodes.get(idx);
			if (shell) pageView.layoutPageShell(shell, pageView.pageInfo(idx));
		}
		pageView.syncVirtualWheel(view);
		if (anchor) pageView.applyScaleAnchor(view, anchor);
		else pageView.syncPageWindow(view);
		pageView.snapVisiblePageHairlines();
		return true;
	};
	const applyIncrementalThumbBlockUpdate = (targetState, dirtyIndices) => {
		const view = targetState.thumbnailWindow;
		if (!view?.blockLayout || !dirtyIndices?.length) return false;
		const doc = targetState.doc;
		if (!doc) return false;
		const count = doc.pageCount || 0;
		const layout = targetState.pageLayout || 1;
		const width = view.width || 180;
		const touchedRows = new Set();
		for (let i = 0; i < dirtyIndices.length; i++) {
			const idx = dirtyIndices[i];
			if (idx >= 0 && idx < count) touchedRows.add(Math.floor(idx / layout));
		}
		let anyChanged = false;
		for (const rowIdx of touchedRows) {
			const start = rowIdx * layout;
			const end = Math.min(count - 1, start + layout - 1);
			let height;
			if (layout === 1) {
				const size = pageView.pageViewSize(pageView.pageInfo(start));
				const ratio = size.width > 0 && size.height > 0 ? size.height / size.width : 1 / 0.707;
				height = Math.max(1, width - 20) * ratio + 66;
				view.heights[start] = height;
			} else {
				const innerWidth = Math.max(1, view.itemWidth - 20);
				let rowPaperHeight = 0;
				for (let index = start; index <= end; index++) {
					const size = pageView.pageViewSize(pageView.pageInfo(index));
					const valid = size && size.width > 0 && size.height > 0 && Number.isFinite(size.width) && Number.isFinite(size.height);
					const pageScale = valid ? innerWidth / size.width : 1;
					if (view.scales) view.scales[index] = pageScale;
					rowPaperHeight = Math.max(rowPaperHeight, valid ? Math.max(1, size.height) * pageScale : innerWidth / 0.707);
				}
				height = rowPaperHeight + 66;
				for (let index = start; index <= end; index++) view.heights[index] = height;
			}
			const res = view.blockLayout.updateRow(rowIdx, height);
			if (res.heightChanged) anyChanged = true;
		}
		if (!anyChanged) return true;
		view.total = Math.ceil(view.blockLayout.total);
		const extent = Math.min(SCROLL_SEGMENT_SIZE, view.total);
		if (view.hostHeight !== extent) {
			view.host.style.height = `${extent}px`;
			view.hostHeight = extent;
		}
		for (const rowIdx of touchedRows) {
			const start = rowIdx * layout;
			const end = Math.min(count - 1, start + layout - 1);
			for (let idx = start; idx <= end; idx++) {
				const button = view.nodes.get(idx);
				if (button) pageView.layoutThumbnail(button, pageView.pageInfo(idx));
			}
		}
		pageView.syncVirtualWheel(view);
		if (pageView.thumbnailsVisible()) pageView.syncPageWindow(view);
		return true;
	};
	const scheduleSizeRelayout = (targetState = context.state) => {
		if (!targetState || targetState !== context.state || !targetState.doc) return;
		const rt = getRuntimeState(targetState);
		const scrolling = targetState.viewerFastScroll || Boolean(targetState.viewerScrollTimer) || Boolean(targetState.scrollFrame);
		if (!rt.sizeRelayoutPending || rt.sizeRelayoutFrame || rt.scrollbarDrag || targetState.pageWindow?.relativeScroll || scrolling) return;
		const openSeq = targetState.openSeq;
		rt.sizeRelayoutFrame = requestAnimationFrame(() => {
			rt.sizeRelayoutFrame = 0;
			if (context.state !== targetState || targetState.openSeq !== openSeq || !targetState.doc || !rt.sizeRelayoutPending) return;
			if (rt.scrollbarDrag || targetState.pageWindow?.relativeScroll || targetState.viewerFastScroll || targetState.viewerScrollTimer || targetState.scrollFrame) return;
			rt.sizeRelayoutPending = false;
			const dirty = rt.dirtySizePages.size ? [...rt.dirtySizePages] : [];
			rt.dirtySizePages.clear();
			const incPage = dirty.length > 0 && dirty.length <= 32 && applyIncrementalBlockSizeUpdate(targetState, dirty);
			if (!incPage) {
				const anchor = pageView.scaleAnchor(0);
				pageView.layoutPages({ anchor, preservePosition: true });
			}
			if (targetState.thumbnailWindow) {
				const incThumb = dirty.length > 0 && dirty.length <= 32 && applyIncrementalThumbBlockUpdate(targetState, dirty);
				if (!incThumb) pageView.layoutThumbnails();
			}
		});
	};
	const finishRelativeScroll = view => {
		if (!view) return;
		clearRelativeScrollTimer(view);
		if (!view.relativeScroll) return;
		if (view !== context.state?.pageWindow && view !== context.state?.thumbnailWindow) {
			view.relativeScroll = false;
			return;
		}
		const logical = view.viewport && view.total > SCROLL_SEGMENT_SIZE && view.logicalTop !== null && view.rowCount > 0
			? pageView.pageWindowTop(view) : null;
		view.relativeScroll = false;
		if (view.viewport) {
			if (logical !== null) {
				const inset = pageView.windowInset(view);
				const nextTop = virtualScrollTop(view, logical, inset);
				if (Math.abs(view.viewport.scrollTop - nextTop) >= 1 || Math.abs(logical - view.logicalTop) >= 0.5) {
					pageView.syncPageWindow(view, logical);
				} else {
					view.scrollTop = view.viewport.scrollTop;
				}
			} else {
				view.scrollTop = view.viewport.scrollTop;
			}
		}
		if (view === context.state?.pageWindow && getRuntimeState(context.state).sizeRelayoutPending) {
			scheduleSizeRelayout(context.state);
		}
	};
	const armRelativeScrollTimer = view => {
		if (!view) return;
		if (view.relativeScrollTimer) clearTimeout(view.relativeScrollTimer);
		view.relativeScrollTimer = setTimeout(() => {
			view.relativeScrollTimer = 0;
			finishRelativeScroll(view);
		}, RELATIVE_SCROLL_SETTLE_DELAY);
	};
	const detachVirtualWindow = (view, options = null) => {
		if (!view) return;
		clearRelativeScrollTimer(view);
		view.relativeScroll = false;
		if (view.wheelFrame) {
			cancelAnimationFrame(view.wheelFrame);
			view.wheelFrame = 0;
		}
		view.wheelDeltaX = 0;
		view.wheelDeltaY = 0;
		if (view.virtualWheelHandler) {
			view.viewport?.removeEventListener("wheel", view.virtualWheelHandler, { passive: false });
			view.virtualWheelHandler = null;
		}
		if (!options?.keepThumbs && view.host === context.el.pageList && view.nodes?.size) {
			for (const button of view.nodes.values()) {
				const paper = thumbPaper(button);
				const node = thumbSVGNode(paper);
				if (node) revokeThumbNode(node);
				if (paper) paper._svgNode = null;
			}
		}
	};
	const captureViewportMetrics = view => {
		if (!view?.viewport) return;
		const viewport = view.viewport;
		view.viewportWidth = viewport.clientWidth;
		view.viewportHeight = viewport.clientHeight;
		view.scrollWidth = viewport.scrollWidth;
		view.scrollHeight = viewport.scrollHeight;
		if (view.host === context.el.svgHost) {
			const frameStyle = getComputedStyle(context.el.pageFrame);
			view.pageSpace = Number.parseFloat(frameStyle.paddingLeft) || 0;
			view.pageBlockSpace = Number.parseFloat(frameStyle.paddingTop) || view.pageSpace;
			view.padBottom = Number.parseFloat(frameStyle.paddingBottom) || 0;
			view.overscan = computeOverscan(viewport);
		} else if (view.host === context.el.pageList) {
			view.padBottom = getThumbStyleMetrics(view).padBottom;
		} else {
			view.padBottom = Number.parseFloat(getComputedStyle(viewport).paddingBottom) || 0;
		}
		view.metricsValid = view.viewportWidth > 0 && view.viewportHeight > 0;
	};
	const ensureViewportMetrics = view => {
		if (!view) return;
		if (!view.metricsValid || !(view.viewportHeight > 0)) captureViewportMetrics(view);
	};
	const cancelTextHydration = rt => {
		if (!rt) return;
		if (rt.textHydrateFrame) {
			cancelAnimationFrame(rt.textHydrateFrame);
			rt.textHydrateFrame = 0;
		}
	};
	const cancelInteractionYield = rt => {
		if (!rt) return;
		if (rt.interactionYieldFrame) {
			cancelAnimationFrame(rt.interactionYieldFrame);
			rt.interactionYieldFrame = 0;
		}
		rt.interactionYieldFrames = 0;
	};
	const isPageTextSelected = (shell, pageIndex = null) => {
		if (!shell) return false;
		const selection = document.getSelection();
		if (!selection || selection.isCollapsed || !selection.rangeCount) return false;
		const range = selection.getRangeAt(0);
		if (context.state?.documentSelection && context.isDocumentSelection(range)) return false;
		const endpointShell = node => (node?.nodeType === 1 ? node : node?.parentElement)?.closest?.(".page-shell");
		const startShell = endpointShell(range.startContainer);
		const endShell = endpointShell(range.endContainer);
		if (startShell === shell || endShell === shell) return true;
		const targetIndex = Number.isInteger(pageIndex) ? pageIndex : Number.parseInt(shell.dataset.pageIndex, 10);
		if (startShell && endShell && Number.isInteger(targetIndex)) {
			const startIndex = Number.parseInt(startShell.dataset.pageIndex, 10);
			const endIndex = Number.parseInt(endShell.dataset.pageIndex, 10);
			if (Number.isInteger(startIndex) && Number.isInteger(endIndex)) {
				const minIndex = Math.min(startIndex, endIndex);
				const maxIndex = Math.max(startIndex, endIndex);
				if (targetIndex >= minIndex && targetIndex <= maxIndex) return true;
			}
		}
		try {
			return range.intersectsNode(shell);
		} catch {
			return false;
		}
	};
	const trimHydratedTextLayers = (state, limit = TEXT_LAYER_ACTIVE_LIMIT) => {
		const rt = state ? stateRuntime.get(state) : null;
		if (!rt?.hydratedTextPages || rt.hydratedTextPages.size <= limit) return;
		for (const idx of [...rt.hydratedTextPages]) {
			if (rt.hydratedTextPages.size <= limit) break;
			const shell = state.pageWindow?.nodes.get(idx);
			if (!shell || !shell.classList.contains("rendered")) {
				rt.hydratedTextPages.delete(idx);
				continue;
			}
			const surface = shellSurface(shell);
			const layer = surface?.querySelector(":scope > .text-layer");
			if (!layer) {
				rt.hydratedTextPages.delete(idx);
				continue;
			}
			if (state.selectedPages.has(idx) || isPageTextSelected(shell)) continue;
			layer.remove();
			delete surface.dataset.textHash;
			shell.dataset.textPending = "1";
			rt.hydratedTextPages.delete(idx);
		}
	};
	const markTextLayerHydrated = (state, index) => {
		const rt = getRuntimeState(state);
		rt.hydratedTextPages.delete(index);
		rt.hydratedTextPages.add(index);
		trimHydratedTextLayers(state);
	};
	const cancelTrimSchedule = rt => {
		if (!rt) return;
		if (rt.trimTimer) {
			clearTimeout(rt.trimTimer);
			rt.trimTimer = 0;
		}
		if (rt.trimIdle && typeof cancelIdleCallback === "function") {
			cancelIdleCallback(rt.trimIdle);
			rt.trimIdle = 0;
		}
		rt.trimUrgent = false;
	};
	const cancelSearchHighlightSchedule = rt => {
		if (!rt) return;
		if (rt.searchHighlightFrame) {
			cancelAnimationFrame(rt.searchHighlightFrame);
			rt.searchHighlightFrame = 0;
		}
	};
	const evictOffscreenTextLayers = (state = context.state) => {
		const rt = state ? stateRuntime.get(state) : null;
		if (!rt?.hydratedTextPages?.size) return;
		const maxDist = (state.pageLayout || 1) > 1 ? TEXT_LAYER_OFFSCREEN_RANGE_DOUBLE : TEXT_LAYER_OFFSCREEN_RANGE_SINGLE;
		const curPage = state.pageIndex || 0;
		for (const idx of [...rt.hydratedTextPages]) {
			if (rt.inViewportPages.has(idx) || Math.abs(idx - curPage) <= maxDist) continue;
			const shell = state.pageWindow?.nodes.get(idx);
			if (!shell || !shell.classList.contains("rendered")) {
				rt.hydratedTextPages.delete(idx);
				continue;
			}
			if (state.selectedPages.has(idx) || isPageTextSelected(shell, idx)) continue;
			const surface = shellSurface(shell);
			const layer = surface?.querySelector(":scope > .text-layer");
			if (layer) layer.remove();
			if (surface) delete surface.dataset.textHash;
			shell.dataset.textPending = "1";
			rt.hydratedTextPages.delete(idx);
		}
	};
	const trimSearchHighlights = (state = context.state, limit = SEARCH_HIGHLIGHT_ACTIVE_LIMIT) => {
		const rt = state ? stateRuntime.get(state) : null;
		if (!rt?.hydratedSearchPages || rt.hydratedSearchPages.size <= limit) return;
		const curPage = state.pageIndex || 0;
		const candidates = [];
		for (const idx of rt.hydratedSearchPages) {
			if (idx === curPage || rt.inViewportPages.has(idx)) continue;
			candidates.push(idx);
		}
		candidates.sort((a, b) => Math.abs(b - curPage) - Math.abs(a - curPage));
		for (let i = 0; i < candidates.length && rt.hydratedSearchPages.size > limit; i++) {
			const idx = candidates[i];
			const shell = state.pageWindow?.nodes.get(idx);
			const surface = shell ? shellSurface(shell) : null;
			if (surface) {
				for (const mark of surface.querySelectorAll(":scope > .search-highlight")) mark.remove();
				surface._searchHighlight = null;
				delete surface.dataset.hasSearchMark;
				if (state.searchMatchMap?.get(idx)?.length) surface.dataset.searchMarkPending = "1";
			}
			rt.hydratedSearchPages.delete(idx);
		}
	};
	const scheduleSearchHighlights = (targetState = context.state) => {
		const tab = context.documentTab();
		const state = targetState || tab?.state;
		const rt = state ? getRuntimeState(state) : null;
		if (!rt || rt.searchHighlightFrame || !rt.searchHighlightQueue.size || state.viewerFastScroll) return;
		const openSeq = state.openSeq;
		rt.searchHighlightFrame = requestAnimationFrame(() => {
			rt.searchHighlightFrame = 0;
			if (context.state !== state || state.openSeq !== openSeq || state.viewerFastScroll) return;
			const deadline = performance.now() + SEARCH_HIGHLIGHT_FRAME_BUDGET;
			while (rt.searchHighlightQueue.size && performance.now() < deadline) {
				let bestIdx = -1, bestDist = Infinity;
				for (const idx of rt.searchHighlightQueue) {
					const dist = Math.abs(idx - (state.pageIndex || 0));
					if (dist < bestDist) { bestDist = dist; bestIdx = idx; }
				}
				if (bestIdx < 0) break;
				rt.searchHighlightQueue.delete(bestIdx);
				const shell = pageView.pageShell(bestIdx);
				const surface = shell ? shellSurface(shell) : null;
				if (!shell || !surface || !shell.classList.contains("rendered")) continue;
				if (!pageView.isPageInViewport(bestIdx) && bestIdx !== state.pageIndex) continue;
				delete surface.dataset.searchMarkPending;
				const hasMatch = Boolean(state.searchMatchMap?.get(bestIdx)?.length);
				if (hasMatch || surface.dataset.hasSearchMark === "1") {
					context.renderSearchHighlights(bestIdx);
					if (hasMatch) {
						rt.hydratedSearchPages.delete(bestIdx);
						rt.hydratedSearchPages.add(bestIdx);
					} else {
						rt.hydratedSearchPages.delete(bestIdx);
					}
				}
			}
			trimSearchHighlights(state);
			if (rt.searchHighlightQueue.size && !state.viewerFastScroll) scheduleSearchHighlights(state);
		});
	};
	const clearZoomPreview = (targetState = context.state, restoreTransforms = true) => {
		const rt = targetState ? stateRuntime.get(targetState) : null;
		if (rt) {
			rt.pendingScale = null;
		}
		const session = rt?.zoomSession;
		if (!session) return;
		if (session.frame) cancelAnimationFrame(session.frame);
		if (session.timer) clearTimeout(session.timer);
		rt.zoomSession = null;
		if (session.shells) {
			for (let i = 0; i < session.shells.length; i++) {
				const item = session.shells[i];
				if (!item.shell) continue;
				item.shell.style.transformOrigin = "";
				if (restoreTransforms) item.shell.style.transform = item.baseTransform;
			}
		}
		context.el.svgHost.style.transform = "";
		context.el.svgHost.style.transformOrigin = "";
		if (restoreTransforms) context.canvasEditor?.invalidateRects?.();
	};
	const clearImageDecodeQueue = rt => {
		if (!rt) return;
		rt.imageDecodeQueue.length = 0;
		rt.imageDecodePending.clear();
		rt.imageDecodeLRU.clear();
	};
	const touchImageDecodeLRU = (rt, name, url, image) => {
		if (!rt || !name || !image) return;
		rt.imageDecodeLRU.delete(name);
		rt.imageDecodeLRU.set(name, { url, image });
		while (rt.imageDecodeLRU.size > IMAGE_DECODE_LRU_LIMIT) {
			rt.imageDecodeLRU.delete(rt.imageDecodeLRU.keys().next().value);
		}
	};
	const updateSvgImageDecodedBytes = (state, name, entry, img) => {
		if (!state?.svgImages || state.svgImages.get(name) !== entry) return;
		const w = img?.naturalWidth || 0;
		const h = img?.naturalHeight || 0;
		const decodedBytes = w > 0 && h > 0 ? w * h * 4 : 0;
		const delta = decodedBytes - (entry.decodedBytes || 0);
		if (delta !== 0) {
			entry.decodedBytes = decodedBytes;
			state.svgImages.adjustSecondaryBytes(delta);
			if (state === context.state) pageView.scheduleTrimPageCache();
		}
	};
	const drainImageDecodeQueue = state => {
		const rt = stateRuntime.get(state);
		if (!rt || state !== context.state) return;
		while (rt.imageDecodeActive < MAX_IMAGE_DECODE_CONCURRENCY && rt.imageDecodeQueue.length) {
			const job = rt.imageDecodeQueue.shift();
			rt.imageDecodePending.delete(job.name);
			if (job.openSeq !== state.openSeq) continue;
			const entry = state.svgImages.get(job.name);
			if (!entry || entry.decoded || entry.decoding) continue;
			entry.decoding = true;
			rt.imageDecodeActive++;
			const image = new Image();
			image.decoding = "async";
			image.src = entry.url;
			image.decode().then(() => {
				if (state.svgImages.get(job.name) === entry) {
					entry.decoded = true;
					touchImageDecodeLRU(rt, job.name, entry.url, image);
					updateSvgImageDecodedBytes(state, job.name, entry, image);
				}
			}, () => {}).finally(() => {
				entry.decoding = false;
				rt.imageDecodeActive = Math.max(0, rt.imageDecodeActive - 1);
				if (state === context.state) drainImageDecodeQueue(state);
			});
		}
	};
	const enqueueImageDecode = (state, openSeq, names) => {
		if (!state || !names?.length || openSeq !== state.openSeq) return;
		const rt = getRuntimeState(state);
		for (let i = 0; i < names.length; i++) {
			const name = names[i];
			const entry = state.svgImages.get(name);
			if (!entry) continue;
			if (entry.decoded) {
				const cached = rt.imageDecodeLRU.get(name);
				if (cached && cached.url === entry.url) touchImageDecodeLRU(rt, name, cached.url, cached.image);
				continue;
			}
			if (entry.decoding || rt.imageDecodePending.has(name)) continue;
			rt.imageDecodePending.add(name);
			rt.imageDecodeQueue.push({ name, openSeq });
		}
		drainImageDecodeQueue(state);
	};
	const decodeImagesBounded = async (state, names, limit = MAX_IMAGE_DECODE_CONCURRENCY) => {
		const rt = getRuntimeState(state);
		const targets = [];
		for (let i = 0; i < names.length; i++) {
			const name = names[i];
			const entry = state.svgImages.get(name);
			if (entry && !entry.decoded) targets.push({ name, entry });
		}
		if (!targets.length) return;
		const immediate = targets.slice(0, 4);
		const deferred = targets.slice(4).map(t => t.name);
		let cursor = 0;
		const workers = Math.min(limit, immediate.length);
		await Promise.all(Array.from({ length: workers }, async () => {
			while (cursor < immediate.length) {
				const { name, entry } = immediate[cursor++];
				if (state.svgImages.get(name) !== entry || entry.decoded) continue;
				const image = new Image();
				image.decoding = "async";
				image.src = entry.url;
				try {
					await image.decode();
					if (state.svgImages.get(name) === entry) {
						entry.decoded = true;
						touchImageDecodeLRU(rt, name, entry.url, image);
						updateSvgImageDecodedBytes(state, name, entry, image);
					}
				} catch {}
			}
		}));
		if (deferred.length) enqueueImageDecode(state, state.openSeq, deferred);
	};
	const cancelChunkedSVGMount = (state, index = null) => {
		const rt = state ? stateRuntime.get(state) : null;
		if (!rt?.svgMountTasks?.size) return;
		if (index !== null) {
			const task = rt.svgMountTasks.get(index);
			if (!task) return;
			if (task.frame) cancelAnimationFrame(task.frame);
			rt.svgMountTasks.delete(index);
			return;
		}
		for (const task of rt.svgMountTasks.values()) {
			if (task.frame) cancelAnimationFrame(task.frame);
		}
		rt.svgMountTasks.clear();
	};
	const appendSVGMarkupBatch = (svg, batchMarkup) => {
		const template = getSVGParseTemplate();
		template.innerHTML = `<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink">${batchMarkup}</svg>`;
		const tempRoot = template.content.firstElementChild;
		if (!tempRoot) {
			template.content.replaceChildren();
			return;
		}
		if (batchMarkup.includes("<image")) {
			const imgNodes = tempRoot.querySelectorAll("image");
			for (let i = 0; i < imgNodes.length; i++) {
				if (!imgNodes[i].hasAttribute("decoding")) imgNodes[i].setAttribute("decoding", "async");
			}
		}
		const frag = document.createDocumentFragment();
		while (tempRoot.firstChild) frag.append(document.adoptNode(tempRoot.firstChild));
		template.content.replaceChildren();
		svg.append(frag);
	};
	const resolveChunkTarget = (svg, wrapperDepth = 0) => {
		let target = svg;
		for (let d = 0; d < wrapperDepth; d++) {
			const last = target?.lastElementChild;
			if (!last || (last.localName || last.tagName || "").toLowerCase() !== "g") return svg;
			target = last;
		}
		return target;
	};
	const flushChunkedSVGMount = (state, index = null) => {
		const rt = state ? stateRuntime.get(state) : null;
		if (!rt?.svgMountTasks?.size) return;
		const finish = (idx, task) => {
			if (task.frame) {
				cancelAnimationFrame(task.frame);
				task.frame = 0;
			}
			rt.svgMountTasks.delete(idx);
			if (task.openSeq !== state.openSeq || task.loadSeq !== state.pageLoadSeq || !task.shell?.isConnected || pageView.pageShell(idx) !== task.shell) return;
			const target = task.target || task.svg;
			if (task.isMarkup) {
				if (task.cursor < task.queue.length) {
					const rest = task.queue.slice(task.cursor).join("");
					task.cursor = task.queue.length;
					if (rest) appendSVGMarkupBatch(target, rest);
				}
			} else if (task.cursor < task.queue.length) {
				const frag = document.createDocumentFragment();
				while (task.cursor < task.queue.length) frag.append(task.queue[task.cursor++]);
				target.append(frag);
			}
			task.onComplete?.(task.svg);
		};
		if (index !== null) {
			const task = rt.svgMountTasks.get(index);
			if (task) finish(index, task);
			return;
		}
		for (const [idx, task] of [...rt.svgMountTasks]) finish(idx, task);
	};
	const scheduleChunkedSVGMount = (state, index, svg, shell, surface, page, queue, isMarkup = false, wrapperDepth = 0, onComplete = null) => {
		const rt = getRuntimeState(state);
		cancelChunkedSVGMount(state, index);
		const openSeq = state.openSeq, loadSeq = state.pageLoadSeq, editing = Boolean(state.editing);
		const target = resolveChunkTarget(svg, wrapperDepth);
		const task = { openSeq, loadSeq, editing, svg, target, shell, surface, page, queue, cursor: 0, frame: 0, isMarkup, onComplete, step: null };
		rt.svgMountTasks.set(index, task);
		const step = () => {
			task.frame = 0;
			if (rt.svgMountTasks.get(index) !== task) return;
			if (context.state !== state || openSeq !== state.openSeq || loadSeq !== state.pageLoadSeq || editing !== Boolean(state.editing) || !shell.isConnected || pageView.pageShell(index) !== shell || state.pageCache.get(index) !== page) {
				rt.svgMountTasks.delete(index);
				return;
			}
			if (rt.interactionYieldFrames > 0) return;
			const started = performance.now();
			const mountTarget = task.target || svg;
			if (task.isMarkup) {
				let batchNodes = 0;
				const parts = [];
				while (task.cursor < task.queue.length) {
					const chunk = task.queue[task.cursor++];
					parts.push(chunk);
					batchNodes += estimateSVGNodes(chunk);
					if (batchNodes >= CHUNKED_SVG_BATCH_NODES || performance.now() - started >= CHUNKED_SVG_FRAME_BUDGET_MS) break;
				}
				if (parts.length) appendSVGMarkupBatch(mountTarget, parts.join(""));
			} else {
				const frag = document.createDocumentFragment();
				let batchNodes = 0;
				while (task.cursor < task.queue.length) {
					const node = task.queue[task.cursor++];
					frag.append(node);
					batchNodes += node.childElementCount + 1;
					if (batchNodes >= CHUNKED_SVG_BATCH_NODES || performance.now() - started >= CHUNKED_SVG_FRAME_BUDGET_MS) break;
				}
				mountTarget.append(frag);
			}
			if (task.cursor < task.queue.length) {
				task.frame = requestAnimationFrame(step);
			} else {
				rt.svgMountTasks.delete(index);
				task.onComplete?.(svg);
			}
		};
		task.step = step;
		if (rt.interactionYieldFrames <= 0) task.frame = requestAnimationFrame(step);
	};
	const updateInViewportPages = (view, top = null, targetState = context.state) => {
		if (!targetState) return;
		const rt = getRuntimeState(targetState);
		const prev = rt.inViewportPages;
		const next = new Set();
		if (view && view.rowCount > 0 && view.pageCount > 0) {
			const viewTop = top ?? (view.logicalTop ?? 0);
			const viewHeight = view.viewportHeight || context.el.viewerPanel.clientHeight || 0;
			const viewBottom = viewTop + viewHeight;
			const firstRow = pageView.virtualRowIndex(view, Math.max(0, viewTop));
			const lastRow = pageView.virtualRowIndex(view, Math.min(view.total, viewBottom));
			for (let r = firstRow; r <= lastRow; r++) {
				const row = rowMetrics(view, r);
				if (!row) continue;
				for (let idx = row.start; idx <= row.end; idx++) {
					const pageTop = itemOffset(view, idx);
					const pageBottom = pageTop + itemHeight(view, idx);
					if (pageBottom > viewTop && pageTop < viewBottom) next.add(idx);
				}
			}
		}
		const now = performance.now();
		for (const idx of prev) {
			if (!next.has(idx)) {
				rt.lastLeftViewportAt.delete(idx);
				rt.lastLeftViewportAt.set(idx, now);
			}
		}
		for (const idx of next) rt.lastLeftViewportAt.delete(idx);
		while (rt.lastLeftViewportAt.size > 64) {
			rt.lastLeftViewportAt.delete(rt.lastLeftViewportAt.keys().next().value);
		}
		rt.inViewportPages = next;
		if (!targetState.viewerFastScroll) {
			let queuedSearch = false;
			for (const idx of next) {
				const shell = targetState.pageWindow?.nodes.get(idx);
				const surface = shell ? shellSurface(shell) : null;
				if (surface?.dataset.searchMarkPending === "1" && targetState.searchMatchMap?.get(idx)?.length) {
					rt.searchHighlightQueue.add(idx);
					queuedSearch = true;
				}
			}
			if (queuedSearch) scheduleSearchHighlights(targetState);
		}
		if (rt.hydratedTextPages.size) evictOffscreenTextLayers(targetState);
		if (rt.hydratedSearchPages.size > SEARCH_HIGHLIGHT_ACTIVE_LIMIT) trimSearchHighlights(targetState);
	};
	const computeLowPriorityLimit = (state, totalSlots) => {
		for (let i = 0; i < state.pageRenderQueue.length; i++) {
			const t = state.pageRenderQueue[i];
			if (!t.preview && pageView.pageRenderPriority(t, state) <= 1) return 0;
		}
		for (const t of state.pageInFlight.values()) {
			if (!t.preview && pageView.pageRenderPriority(t, state) <= 1) return 0;
		}
		return totalSlots <= 2 ? 1 : Math.max(1, totalSlots - 2);
	};
	const cancelThumbPresentation = rt => {
		if (!rt) return;
		if (rt.thumbPresentFrame) {
			cancelAnimationFrame(rt.thumbPresentFrame);
			rt.thumbPresentFrame = 0;
		}
		if (rt.thumbSettleTimer) {
			clearTimeout(rt.thumbSettleTimer);
			rt.thumbSettleTimer = 0;
		}
	};
	if (typeof ResizeObserver === "function" && context.el?.viewerPanel) {
		new ResizeObserver(() => {
			const rt = context.state ? stateRuntime.get(context.state) : null;
			if (rt) rt.viewerRectValid = false;
			const view = context.state?.pageWindow;
			if (view) pageView.invalidateViewportMetrics(view);
			pageView.scheduleHairlineSnap(120);
		}).observe(context.el.viewerPanel);
	}
	if (typeof ResizeObserver === "function" && context.el?.pageList) {
		new ResizeObserver(entries => {
			const width = entries[0]?.contentRect?.width || 0;
			const rt = context.state ? getRuntimeState(context.state) : null;
			if (rt && width > 0) rt.cachedThumbHostWidth = width;
			invalidateThumbMetrics();
		}).observe(context.el.pageList);
	}
	if (context.el?.viewerPanel) {
		const viewerPanel = context.el.viewerPanel;
		viewerPanel.addEventListener("pointerdown", event => {
			if (context.state?.doc) pageView.flushScalePreview();
			const rt = getRuntimeState(context.state);
			if (event.target === viewerPanel) {
				const rect = viewerPanel.getBoundingClientRect();
				rt.scrollbarDrag = event.clientX >= rect.left + viewerPanel.clientLeft + viewerPanel.clientWidth
					|| event.clientY >= rect.top + viewerPanel.clientTop + viewerPanel.clientHeight;
			} else {
				rt.scrollbarDrag = false;
			}
		}, true);
		const clearScrollbarDrag = () => {
			if (!context.state) return;
			const rt = getRuntimeState(context.state);
			if (!rt.scrollbarDrag) return;
			rt.scrollbarDrag = false;
			if (rt.sizeRelayoutPending) scheduleSizeRelayout(context.state);
		};
		window.addEventListener("pointerup", clearScrollbarDrag, true);
		window.addEventListener("pointercancel", clearScrollbarDrag, true);
	}
	const hasPendingEdit = () => Boolean(context.hasPendingCanvasEdit?.());
	const commitPendingEdit = (tab = context.documentTab()) => context.commitPendingEdit ? context.commitPendingEdit(tab) : Promise.resolve(true);
	let pendingEdit = null;
	const deferAfterPendingEdit = (tab, action) => {
		if (pendingEdit && pendingEdit.tab === tab) {
			pendingEdit.action = action;
			return;
		}
		const entry = { tab, action };
		pendingEdit = entry;
		const resetPendingScale = () => {
			const rt = tab?.state ? stateRuntime.get(tab.state) : null;
			if (!rt || rt.pendingScale === null) return;
			rt.pendingScale = null;
			if (context.isForegroundDocument(tab) && tab.state?.doc) {
				const displayScale = pageView.pageScale(pageView.currentPageInfo());
				context.el.zoomLabel.textContent = `${Math.round(displayScale * 100)}%`;
			}
		};
		commitPendingEdit(tab).then(ok => {
			if (pendingEdit === entry) pendingEdit = null;
			if (ok && context.isForegroundDocument(tab)) {
				entry.action();
			} else {
				resetPendingScale();
			}
		}, () => {
			if (pendingEdit === entry) pendingEdit = null;
			resetPendingScale();
		});
	};
	const pageView = {
		defaultView(page = pageView.currentPageInfo()) {
			return resolveDefaultView({
				viewportWidth: window.innerWidth,
				pageCount: context.state.doc?.pageCount || 0,
				pageLayout: context.state.pageLayout,
				page,
				rotation: context.state.rotation,
			});
		},

		widthFitTargetWidth() {
			const available = Math.max(1, context.el.viewerPanel.clientWidth - pageView.pageSpace() * 2);
			return widthFitTarget > 0 ? Math.min(available, widthFitTarget) : available;
		},

		heightFitMaxWidth() {
			const available = Math.max(1, context.el.viewerPanel.clientWidth - pageView.pageSpace() * 2);
			return heightFitWidthLimit > 0 ? Math.min(available, heightFitWidthLimit) : available;
		},

		pageScale(page, scale = context.state.scale, fitMode = context.state.fitMode, maxWidth = null) {
			if (!page || context.state.pageLayout > 1 || fitMode === "free") {
				return scale;
			}
			const size = pageView.pageViewSize(page);
			const pageWidth = Math.max(1, size.width * MM_TO_PX);
			if (fitMode === "width") {
				const target = maxWidth ?? pageView.widthFitTargetWidth();
				return Math.min(4, target / pageWidth);
			}
			const limit = maxWidth ?? pageView.heightFitMaxWidth();
			return Math.min(scale, limit / pageWidth);
		},

		async renderPage(index, options = {}) {
			const tab = context.documentTab(), state = tab.state;
			if (!state.doc || (state.editorInfo && document.body.hasAttribute("data-busy") && !options.keepBusy)) {
				return null;
			}
			let openSeq = options.openSeq || state.openSeq;
			if (openSeq !== state.openSeq) {
				return null;
			}
			let pageCount = state.doc.pageCount || 0;
			if (index < 0 || index >= pageCount) {
				return null;
			}
			pageView.flushScalePreview();
			if (options.navigation !== state.pageNavigation) state.pageNavigation = null;
			const previousIndex = state.pageIndex;
			const sameSpreadRow = state.pageLayout > 1 && pageView.pageGroupStart(index) === pageView.pageGroupStart(previousIndex);
			if (!options.keepBusy && index !== state.pageIndex && hasPendingEdit()) {
				const sessionSeq = state.sessionSeq;
				if (!await commitPendingEdit(tab) || !context.isForegroundDocument(tab) || sessionSeq !== state.sessionSeq || !state.doc) return null;
				openSeq = state.openSeq;
				pageCount = state.doc.pageCount || 0;
				if (index < 0 || index >= pageCount) {
					return null;
				}
			}
			const pageSeq = ++state.pageSeq;
			let slowTimer = 0;
			let slowShown = false;
			let failed = false;
			if (!state.exporting) {
				if (options.keepBusy) {
					context.setProgress("正在渲染页面", 76);
				} else {
					slowTimer = setTimeout(() => {
						slowTimer = 0;
						if (openSeq === state.openSeq && pageSeq === state.pageSeq && context.isForegroundDocument(tab) && !state.exporting) {
							slowShown = true;
							context.setStatus("正在渲染页面");
						}
					}, SLOW_PAGE_DELAY);
				}
			}
			try {
				pageView.setCurrentPage(index);
				const stableContinuousTwoPage = state.pageLayout > 1 && state.continuous && state.pageWindow?.rows?.length > 0;
				const stableSingleWidth = state.fitMode === "width" && state.pageLayout === 1 && state.pageWindow?.offsets.length > 1;
				if (options.fit !== false && !stableSingleWidth && !stableContinuousTwoPage) {
					pageView.applyFit(false);
				} else if (options.fit !== false && stableSingleWidth && !state.continuous) {
					if (pageView.updateFitSpace() && state.pageWindow) {
						const nextGap = Number.parseFloat(getComputedStyle(context.el.svgHost).rowGap) || 0;
						if (state.pageWindow.gap !== nextGap) pageView.layoutPages();
					}
				}
				if (options.fit !== false && stableSingleWidth) {
					const displayScale = pageView.pageScale(pageView.currentPageInfo());
					context.el.zoomLabel.textContent = `${Math.round(displayScale * 100)}%`;
				}
				const scrollOptions = { preserveInline: sameSpreadRow && state.fitMode === "free" };
				const beforeInfo = pageView.pageInfo(index);
				const beforeW = beforeInfo?.width || 0;
				const beforeH = beforeInfo?.height || 0;
				if (options.scroll !== false) {
					pageView.scrollToPage(index, scrollOptions);
				} else if (state.pageWindow && (!pageView.pageShell(index) || pageView.pageShell(index).style.visibility === "hidden")) {
					pageView.scrollToPage(index, scrollOptions);
				}
				const topAfterInitialScroll = state.pageWindow?.logicalTop ?? context.el.viewerPanel.scrollTop;
				const navBeforeRender = state.pageNavigation;
				pageView.prunePageRenderQueue();
				const pairStart = pageView.pageGroupStart(index);
				let pairTask = null;
				if (state.pageLayout > 1) {
					for (let i = pairStart; i < Math.min(pageCount, pairStart + state.pageLayout); i++) {
						if (i !== index) pairTask = pageView.renderFlowPage(i, { openSeq, priority: 1 });
					}
				}
				const page = await pageView.renderFlowPage(index, { throwError: true, openSeq, priority: 0 });
				if (pairTask && options.waitPair) await pairTask.catch(() => null);
				if (!page || openSeq !== state.openSeq || pageSeq !== state.pageSeq || index !== state.pageIndex) {
					return null;
				}
				if (options.scroll !== false && (!navBeforeRender || state.pageNavigation === navBeforeRender)) {
					const afterInfo = pageView.pageInfo(index);
					const sizeChanged = Boolean(afterInfo && (Math.abs((afterInfo.width || 0) - beforeW) > 1e-3 || Math.abs((afterInfo.height || 0) - beforeH) > 1e-3));
					const curTop = state.pageWindow?.logicalTop ?? context.el.viewerPanel.scrollTop;
					const drifted = Math.abs(curTop - topAfterInitialScroll) >= 1;
					if (sizeChanged || drifted || !pageView.isPageInViewport(index)) {
						pageView.scrollToPage(index, scrollOptions);
					}
				}
				if (!options.deferNearby) pageView.queueNearbyPages(index, openSeq);
				return page;
			} catch (err) {
				failed = true;
				if (openSeq === state.openSeq) {
					context.showError(err, false);
				}
				return null;
			} finally {
				if (slowTimer) clearTimeout(slowTimer);
				if (!options.keepBusy && !state.exporting && openSeq === state.openSeq && pageSeq === state.pageSeq) {
					if (slowShown && !failed && state.doc) context.setStatus(context.pageStatus(index, state.doc.pageCount));
					if (!options.openAction && pageView.pageHasOpenAction(index)) context.scheduleOpenActions();
				}
			}
		},

		pageHasOpenAction(index = context.state.pageIndex) {
			const doc = context.state.doc;
			if (!doc) return false;
			const page = pageView.pageInfo(index);
			if (page && typeof page.hasOpenAction === "boolean") return page.hasOpenAction;
			if (typeof doc.hasOpenAction === "boolean") return doc.hasOpenAction;
			return true;
		},

		pageInfo(index) {
			const doc = context.state.doc;
			if (!doc || index < 0 || index >= (doc.pageCount || 0)) return null;
			return doc.pages?.[index] || null;
		},

		virtualRowIndex(view, top) {
			if (!view || view.rowCount < 2) return 0;
			if (view.uniform) {
				const step = view.uniform.step;
				return step > 0 ? Math.max(0, Math.min(view.rowCount - 1, Math.floor(top / step))) : 0;
			}
			if (view.runs) {
				if (!view.runs.length) return 0;
				const clamped = Math.max(0, top);
				const run = findRunByTop(view.runs, clamped);
				if (!run) return 0;
				if (run.uniform && run.step > 0) {
					return Math.max(run.startRow, Math.min(run.endRow, run.startRow + Math.floor((clamped - run.top) / run.step)));
				}
				return run.startRow;
			}
			if (view.blockLayout) {
				return view.blockLayout.findRowByTop(top);
			}
			const rowOffsets = view.rowOffsets;
			if (!rowOffsets || rowOffsets.length < 2) return 0;
			let low = 0, high = rowOffsets.length - 1;
			while (low + 1 < high) {
				const mid = (low + high) >>> 1;
				if (rowOffsets[mid] <= top) low = mid;
				else high = mid;
			}
			return Math.min(low, view.rowCount - 1);
		},

		pageRowIndex(view, index) {
			if (!view || view.rowCount < 1) return 0;
			const stride = view.columns > 1 ? view.columns : 1;
			return Math.max(0, Math.min(view.rowCount - 1, Math.floor(index / stride)));
		},

		createPageWindow(host, viewport, overscan, create, release, observe) {
			host.classList.add("virtual-pages");
			const view = {
				host, viewport, overscan, create, release, observe,
				nodes: new Map(), nodeStyles: new Map(),
				pageCount: 0, rowCount: 0, uniform: null, runs: null, blockLayout: null,
				offsets: new Float64Array(1), rows: null, rowOffsets: new Float64Array(1),
				rowHeights: new Float64Array(0), rowWidths: new Float64Array(0),
				heights: null, widths: null, lefts: null, scales: null,
				origin: 0, total: 0, gap: 0, inset: null, padBottom: null,
				hostWidth: 0, hostHeight: null, columns: 0, logicalTop: null, scrollTop: 0, relativeScroll: false,
				relativeScrollPending: false, relativeScrollTimer: 0, relativeScrollEndHandler: null,
				viewportWidth: 0, viewportHeight: 0, scrollWidth: 0, scrollHeight: 0,
				pageSpace: null, pageBlockSpace: null, metricsValid: false,
				virtualWheelHandler: null, wheelFrame: 0, wheelDeltaX: 0, wheelDeltaY: 0,
			};
			view.rows = makeRowsView(view);
			return view;
		},

		invalidateWindowMetrics(view) {
			if (!view) return;
			view.inset = null;
			view.padBottom = null;
			view.pageSpace = null;
			view.pageBlockSpace = null;
			view.metricsValid = false;
			if (view.total <= SCROLL_SEGMENT_SIZE || view.logicalTop !== null && view.logicalTop <= 0) {
				view.logicalTop = null;
			}
			if (view === context.state.pageWindow) context.canvasEditor?.invalidateRects?.();
		},

		invalidateViewportMetrics(view = context.state.pageWindow) {
			if (!view) return;
			pageView.invalidateWindowMetrics(view);
			captureViewportMetrics(view);
		},

		syncVirtualWheel(view) {
			if (!view?.viewport) return;
			const needed = view.total > SCROLL_SEGMENT_SIZE;
			if (needed) {
				if (view.virtualWheelHandler) return;
				const viewport = view.viewport;
				const handler = event => {
					if (view !== context.state.pageWindow && view !== context.state.thumbnailWindow) return;
					if (view.total <= SCROLL_SEGMENT_SIZE || event.ctrlKey || event.shiftKey || !event.deltaY) return;
					event.preventDefault();
					pageView.resetRelativeScroll(view);
					const unit = event.deltaMode === 1 ? 16 : event.deltaMode === 2 ? (view.viewportHeight || viewport.clientHeight) : 1;
					view.wheelDeltaY += event.deltaY * unit;
					view.wheelDeltaX += event.deltaX * unit;
					if (!view.wheelFrame) {
						view.wheelFrame = requestAnimationFrame(() => {
							view.wheelFrame = 0;
							if (view !== context.state.pageWindow && view !== context.state.thumbnailWindow) return;
							const dy = view.wheelDeltaY, dx = view.wheelDeltaX;
							view.wheelDeltaY = 0;
							view.wheelDeltaX = 0;
							if (dx) viewport.scrollLeft += dx;
							if (dy) pageView.scrollPageWindowBy(view, dy);
						});
					}
				};
				view.virtualWheelHandler = handler;
				viewport.addEventListener("wheel", handler, { passive: false });
				return;
			}
			if (view.wheelFrame) {
				cancelAnimationFrame(view.wheelFrame);
				view.wheelFrame = 0;
			}
			view.wheelDeltaX = 0;
			view.wheelDeltaY = 0;
			if (view.virtualWheelHandler) {
				view.viewport.removeEventListener("wheel", view.virtualWheelHandler, { passive: false });
				view.virtualWheelHandler = null;
			}
		},

		windowInset(view) {
			if (!view) return 0;
			if (view.inset !== null) return view.inset;
			if (view.host === context.el.svgHost && (view.rowCount < 1 || view.total <= 0 || !view.host.style.height)) {
				return pageView.pageBlockSpace();
			}
			const inset = view.host.getBoundingClientRect().top - view.viewport.getBoundingClientRect().top
				+ view.viewport.scrollTop - view.viewport.clientTop;
			view.inset = Number.isFinite(inset) ? inset : 0;
			return view.inset;
		},

		windowPadBottom(view) {
			if (!view) return 0;
			if (view.padBottom !== null) return view.padBottom;
			if (view.host === context.el.pageList) {
				view.padBottom = getThumbStyleMetrics(view).padBottom;
				return view.padBottom;
			}
			const target = view.host === context.el.svgHost ? context.el.pageFrame : view.viewport;
			view.padBottom = Number.parseFloat(getComputedStyle(target).paddingBottom) || 0;
			return view.padBottom;
		},

		virtualScrollMetrics(view, inset) {
			ensureViewportMetrics(view);
			const extent = Math.min(SCROLL_SEGMENT_SIZE, view.total);
			const height = view.viewportHeight || view.viewport.clientHeight;
			const padBottom = pageView.windowPadBottom(view);
			const scrollHeight = Math.max(view.scrollHeight || 0, extent + inset + padBottom);
			const maxTop = Math.max(0, scrollHeight - height);
			const bottomInset = Math.max(0, scrollHeight - extent - inset);
			const contentScrollMax = Math.max(0, maxTop - inset - bottomInset);
			const contentLogicalMax = Math.max(0, view.total - height);
			return { height, maxTop, bottomInset, contentScrollMax, contentLogicalMax };
		},

		pageWindowTop(view, scrollTop = view.viewport.scrollTop) {
			const inset = pageView.windowInset(view);
			if (view.total <= SCROLL_SEGMENT_SIZE) return scrollTop - inset;
			const delta = scrollTop - view.scrollTop;
			if (!delta && view.logicalTop !== null) return view.logicalTop;
			if (view.relativeScroll && view.logicalTop !== null) return view.logicalTop + delta;
			const { maxTop, bottomInset, contentScrollMax, contentLogicalMax } = pageView.virtualScrollMetrics(view, inset);
			if (scrollTop <= inset) return scrollTop - inset;
			if (scrollTop >= maxTop - bottomInset) return contentLogicalMax + scrollTop - (maxTop - bottomInset);
			return contentScrollMax > 0 ? (scrollTop - inset) / contentScrollMax * contentLogicalMax : 0;
		},

		scrollPageWindowBy(view, delta) {
			if (!view) return;
			pageView.syncPageWindow(view, pageView.pageWindowTop(view) + delta);
			if (view === context.state.pageWindow && view.total > SCROLL_SEGMENT_SIZE) {
				pageView.schedulePageSync();
			} else if (view === context.state.thumbnailWindow && view.total > SCROLL_SEGMENT_SIZE) {
				pageView.syncThumbnailWindow(true);
			}
		},

		scrollViewerBy(delta) {
			if (context.state.pageWindow) pageView.scrollPageWindowBy(context.state.pageWindow, delta);
			else context.el.viewerPanel.scrollTop += delta;
		},

		syncPageWindow(view, target = null, options = null) {
			if (!view || view.rowCount < 1) return;
			const { host, viewport, nodes, nodeStyles } = view;
			if (target !== null) pageView.resetRelativeScroll(view);
			const extent = Math.min(SCROLL_SEGMENT_SIZE, view.total);
			const heightText = `${extent}px`;
			const metricsReady = Boolean(options?.metricsReady);
			const heightChanged = view.hostHeight !== extent;
			if (!metricsReady && (!view.metricsValid || !(view.viewportHeight > 0))) {
				captureViewportMetrics(view);
			}
			const rawScrollTop = options?.scrollTop ?? (metricsReady ? (view.scrollTop || 0) : viewport.scrollTop);
			const inset = pageView.windowInset(view);
			if (heightChanged && !metricsReady) {
				const padBottom = pageView.windowPadBottom(view);
				view.scrollHeight = Math.max(view.viewportHeight || 0, extent + inset + padBottom);
			}
			const metrics = pageView.virtualScrollMetrics(view, inset);
			const { height, maxTop, bottomInset, contentLogicalMax } = metrics;
			const logicalMax = view.total > SCROLL_SEGMENT_SIZE ? contentLogicalMax + bottomInset : maxTop - inset;
			const logical = Math.max(-inset, Math.min(logicalMax, target ?? pageView.pageWindowTop(view, rawScrollTop)));
			const nextTop = virtualScrollTop(view, logical, inset, metrics);
			const rawOrigin = logical - rawScrollTop + inset;
			const atVirtualEdge = view.total > SCROLL_SEGMENT_SIZE && (
				rawScrollTop <= 0 && logical > 0
				|| rawScrollTop >= maxTop && logical < contentLogicalMax
				|| rawOrigin < -1
				|| rawOrigin > view.total - extent + 1
			);
			const shouldWriteScroll = target !== null || (view.relativeScroll && atVirtualEdge && Math.abs(rawScrollTop - nextTop) >= 1);
			const selection = host === context.el.svgHost && context.state.documentSelection ? document.getSelection() : null;
			const selected = selection?.rangeCount && context.isDocumentSelection(selection.getRangeAt(0));
			if (heightChanged) {
				host.style.height = heightText;
				view.hostHeight = extent;
			}
			if (shouldWriteScroll) {
				viewport.scrollTop = nextTop;
			}
			const currentScrollTop = shouldWriteScroll ? Math.max(0, Math.min(maxTop, nextTop)) : rawScrollTop;
			const activeLogical = view.total <= SCROLL_SEGMENT_SIZE && height > 0 ? currentScrollTop - inset : logical;
			view.scrollTop = currentScrollTop;
			view.logicalTop = activeLogical;
			view.origin = view.total > SCROLL_SEGMENT_SIZE ? Math.max(0, Math.min(view.total - extent, activeLogical - currentScrollTop + inset)) : 0;
			const isPageList = host === context.el.pageList;
			let firstRow = pageView.virtualRowIndex(view, Math.max(view.origin, activeLogical - view.overscan));
			let lastRow = pageView.virtualRowIndex(view, Math.min(view.origin + extent, activeLogical + height + view.overscan));
			if (!isPageList) {
				const visFirstRow = pageView.virtualRowIndex(view, Math.max(view.origin, activeLogical));
				const visLastRow = pageView.virtualRowIndex(view, Math.min(view.origin + extent, activeLogical + height));
				const maxOverscanRows = view.columns > 1 ? MAX_OVERSCAN_ROWS_DOUBLE : MAX_OVERSCAN_ROWS_SINGLE;
				firstRow = Math.max(firstRow, Math.max(0, visFirstRow - maxOverscanRows));
				lastRow = Math.min(lastRow, Math.min(view.rowCount - 1, visLastRow + maxOverscanRows));
			}
			const first = rowMetrics(view, firstRow).start;
			const last = rowMetrics(view, lastRow).end;
			let changed = false;
			for (const [index, node] of nodes) {
				if ((index < first || index > last) && view.release(node, index)) {
					node.remove();
					nodes.delete(index);
					nodeStyles.delete(index);
					changed = true;
				}
			}
			const created = [];
			for (let index = first; index <= last; index++) {
				if (nodes.has(index)) continue;
				const node = view.create(pageView.pageInfo(index));
				nodes.set(index, node);
				let nextNode = nodes.get(index + 1);
				if (!nextNode || nextNode.parentNode !== host) {
					nextNode = null;
					const prevNode = nodes.get(index - 1);
					if (prevNode && prevNode.parentNode === host) {
						nextNode = prevNode.nextSibling;
					} else {
						let nextIndex = Infinity;
						for (const [existingIndex, existingNode] of nodes) {
							if (existingIndex > index && existingIndex < nextIndex && existingNode.parentNode === host) {
								nextIndex = existingIndex;
								nextNode = existingNode;
							}
						}
					}
				}
				if (nextNode) host.insertBefore(node, nextNode);
				else host.append(node);
				changed = true;
				created.push([node, index]);
			}
			if (!isPageList) updateInViewportPages(view, activeLogical);
			let rectDirty = changed;
			const grouped = view.columns > 1;
			for (const [index, node] of nodes) {
				const top = itemOffset(view, index) - view.origin;
				const h = itemHeight(view, index);
				const clampedY = Math.max(-h, Math.min(extent, top));
				const visibility = top + h < 0 || top >= extent ? "hidden" : "";
				let styleCache = nodeStyles.get(index);
				if (!styleCache) {
					styleCache = { left: "", right: "", transform: "", visibility: null };
					nodeStyles.set(index, styleCache);
				}
				if (isPageList) {
					if (grouped) {
						const leftVal = index % 2 ? `calc(50% + ${view.gap / 2}px)` : "0px";
						if (styleCache.left !== leftVal) { node.style.left = leftVal; styleCache.left = leftVal; }
						if (styleCache.right !== "auto") { node.style.right = "auto"; styleCache.right = "auto"; }
					} else {
						if (styleCache.left !== "") { node.style.removeProperty("left"); styleCache.left = ""; }
						if (styleCache.right !== "") { node.style.removeProperty("right"); styleCache.right = ""; }
					}
					const transformVal = `translate3d(0px, ${clampedY}px, 0)`;
					if (styleCache.transform !== transformVal) { node.style.transform = transformVal; styleCache.transform = transformVal; }
				} else {
					const x = grouped ? itemLeft(view, index) : Math.max(0, (view.hostWidth - itemWidth(view, index)) / 2);
					const transformVal = `translate3d(${x}px, ${clampedY}px, 0)`;
					if (styleCache.transform !== transformVal) { node.style.transform = transformVal; styleCache.transform = transformVal; rectDirty = true; }
				}
				if (styleCache.visibility !== visibility) { node.style.visibility = visibility; styleCache.visibility = visibility; }
			}
			if (!isPageList && rectDirty) context.canvasEditor?.invalidateRects?.();
			const skipObserve = options?.skipObserve || null;
			for (const [node, index] of created) {
				if (!skipObserve?.has(index)) view.observe(node, index);
			}
			if (selected && changed) selection.getRangeAt(0).selectNodeContents(host);
			view.anchor = pageView.pageWindowAnchor(view);
		},

		pageWindowAnchor(view) {
			if (!view || view.rowCount < 1) return { index: context.state.pageIndex, row: 0, offset: 0 };
			const top = view.logicalTop ?? pageView.pageWindowTop(view);
			const rowIndex = pageView.virtualRowIndex(view, Math.max(0, top));
			const row = rowMetrics(view, rowIndex);
			const current = context.state.pageIndex;
			const index = current >= row.start && current <= row.end ? current : row.start;
			return { index, row: rowIndex, offset: top - row.top };
		},

		resetRelativeScroll(view = context.state.pageWindow) {
			if (!view) return;
			const wasRelative = view.relativeScroll;
			clearRelativeScrollTimer(view);
			view.relativeScroll = false;
			if (wasRelative && view === context.state?.pageWindow && getRuntimeState(context.state).sizeRelayoutPending) {
				scheduleSizeRelayout(context.state);
			}
		},

		releaseRelativeScrollPointer(view = context.state.pageWindow, event = null) {
			if (!view || !view.relativeScroll) return;
			if (view.total <= SCROLL_SEGMENT_SIZE || (event?.pointerType && event.pointerType !== "touch")) {
				finishRelativeScroll(view);
				return;
			}
			view.relativeScrollPending = true;
			if (!view.relativeScrollEndHandler && view.viewport) {
				const onEnd = () => finishRelativeScroll(view);
				view.relativeScrollEndHandler = onEnd;
				view.viewport.addEventListener("scrollend", onEnd, { once: true });
			}
			armRelativeScrollTimer(view);
		},

		resetScrollTracker(view) {
			if (!view) return;
			const state = context.state;
			const top = view.logicalTop ?? pageView.pageWindowTop(view);
			if (view === state.pageWindow) {
				state.viewerLastScrollTop = top;
				state.viewerLastScrollTime = 0;
			} else if (view === state.thumbnailWindow) {
				state.thumbLastScrollTop = top;
				state.thumbLastScrollTime = 0;
			}
		},

		thumbnailsVisible() {
			return Boolean(context.state.showPages && !context.el.pageList.hidden);
		},

		releaseFlowShell(shell, index) {
			if (shell.contains(document.activeElement) || context.canvasEditor.drag?.item?.index === index || context.canvasEditor.drag?.page?.index === index || context.canvasEditor.input?.item?.index === index) return false;
			pageView.unmountPage(index);
			if (context.state.selectedPages.has(index)) return false;
			context.state.pageObserver?.unobserve(shell);
			context.state.visiblePages.delete(index);
			return true;
		},

		createFlowShell(page) {
			const shell = document.createElement("div");
			shell.className = "page-shell";
			shell.dataset.pageIndex = String(page.index);
			shell.dataset.spreadCol = String(page.index % 2);
			const pageCount = context.state.doc?.pageCount || 0;
			if (context.state.pageLayout > 1 && page.index % 2 === 0 && page.index + 1 < pageCount) shell.dataset.spreadPair = "1";
			else delete shell.dataset.spreadPair;
			const surface = document.createElement("div");
			surface.className = "page-surface";
			const placeholder = document.createElement("div");
			placeholder.className = "page-placeholder";
			placeholder.textContent = `第${page.index + 1}页`;
			shell._surface = surface;
			shell._placeholder = placeholder;
			shell.append(surface, placeholder);
			pageView.layoutPageShell(shell, page);
			return shell;
		},

		resetViewState() {
			clearZoomPreview(context.state);
			heightFitWidthLimit = 0;
			appliedHeightFitWidthLimit = 0;
			widthFitTarget = 0;
			appliedWidthFitTarget = 0;
			context.el.viewerPanel.classList.remove("single-page-fits-height");
			context.el.pageFrame.style.removeProperty("--fit-space");
			context.el.pageFrame.style.removeProperty("--fit-gap");
			context.el.svgHost.style.width = "";
			context.el.svgHost.style.height = "";
			if (context.state.pageWindow) context.state.pageWindow.hostHeight = null;
			context.el.svgHost.style.transform = "";
			context.el.svgHost.style.transformOrigin = "";
		},

		renderPageFlow(options = null) {
			clearZoomPreview(context.state);
			if (context.state.pageWindow) {
				for (const shell of context.state.pageWindow.nodes.values()) {
					const surface = shellSurface(shell);
					if (surface) {
						context.clearSurfaceOverlays(surface, false);
						releaseFragmentCanvas(surface);
						surface._page = null;
					}
				}
			}
			for (const shell of context.el.svgHost.children) {
				const surface = shellSurface(shell);
				if (surface) {
					context.clearSurfaceOverlays(surface, false);
					releaseFragmentCanvas(surface);
					surface._page = null;
				}
			}
			detachVirtualWindow(context.state.pageWindow);
			context.el.svgHost.replaceChildren();
			context.el.svgHost.style.width = "";
			context.el.svgHost.style.height = "";
			context.state.pageWindow = null;
			context.state.visiblePages.clear();
			context.el.viewerPanel.classList.remove("single-page-fits-height");
			if (!context.state.doc) {
				return;
			}
			if (context.state.pageObserver) {
				context.state.pageObserver.disconnect();
				context.state.pageObserver = null;
			}
			context.el.emptyState.hidden = true;
			context.el.pageFrame.hidden = false;
			const state = context.state;
			const page = pageView.currentPageInfo();
			if (page && (state.fitMode === "width" || state.fitMode === "height")) {
				const nextScale = pageView.fitPageScale(page, state.fitMode);
				if (state.fitMode !== "height" || state.pageLayout > 1) heightFitWidthLimit = 0;
				if (state.fitMode !== "width" || state.pageLayout > 1) widthFitTarget = 0;
				appliedHeightFitWidthLimit = heightFitWidthLimit;
				appliedWidthFitTarget = widthFitTarget;
				state.scale = Math.min(4, nextScale);
				pageView.updateFitSpace();
				const displayScale = pageView.pageScale(page);
				context.el.zoomLabel.textContent = `${Math.round(displayScale * 100)}%`;
			} else {
				pageView.updateFitSpace();
			}
			context.state.pageWindow = pageView.createPageWindow(
				context.el.svgHost,
				context.el.viewerPanel,
				computeOverscan(context.el.viewerPanel),
				pageView.createFlowShell,
				pageView.releaseFlowShell,
				pageView.observeFlowPage
			);
			pageView.layoutPages(options?.skipSync ? { skipSync: true } : options?.scrollToCurrent ? { scrollToCurrent: true } : null);
		},

		detachWindows(targetState = context.state, options = null) {
			if (!targetState) return;
			detachVirtualWindow(targetState.pageWindow, options);
			detachVirtualWindow(targetState.thumbnailWindow, options);
		},

		flushSizeRelayout(targetState = context.state) {
			scheduleSizeRelayout(targetState);
		},

		flushChunkedSVGMount(targetState = context.state, index = null) {
			flushChunkedSVGMount(targetState, index);
		},

		releaseDetachedPage(pageIdx, targetState = context.state) {
			releaseDetachedPage(targetState?.detachedPages, pageIdx);
		},

		clearDetachedPages(targetState = context.state) {
			clearDetachedPages(targetState?.detachedPages);
		},

		resetPageFlow(keepCache = false, options = null) {
			pageView.detachWindows();
			getRuntimeState(context.state).sizeRelayoutPending = false;
			context.state.pageNavigation = null;
			context.state.selectedPages.clear();
			context.state.documentSelection = null;
			context.state.visiblePages.clear();
			context.state.thumbnailWindow = null;
			context.state.pageListCurrent = null;
			context.state.pageListPair = -1;
			context.el.pageList.removeAttribute("data-page-selection");
			context.el.pageList.replaceChildren();
			context.el.pageList.style.height = "";
			context.el.pageList.classList.remove("virtual-pages", "grouped-pages");
			pageView.resetViewState();
			pageView.resetPageLoading();
			if (!keepCache) {
				pageView.clearPageCaches(context.state);
			} else if (!options?.keepDetached) {
				clearDetachedPages(context.state.detachedPages);
				clearDetachedThumbs(context.state);
			}
		},

		clearPageCaches(targetState = context.state, options = null) {
			if (!targetState) return;
			const rt = getRuntimeState(targetState);
			cancelTrimSchedule(rt);
			cancelChunkedSVGMount(targetState);
			cancelInteractionYield(rt);
			rt.lastHoverShell = null;
			clearZoomPreview(targetState);
			clearImageDecodeQueue(rt);
			rt.inViewportPages.clear();
			rt.lastLeftViewportAt.clear();
			cancelTextHydration(rt);
			rt.textHydrateQueue.clear();
			rt.hydratedTextPages.clear();
			for (const entry of rt.textInFlight.values()) entry.controller?.abort();
			rt.textInFlight.clear();
			cancelThumbPresentation(rt);
			rt.thumbPresentQueue.clear();
			if (targetState.svgFontLoads) {
				for (const loading of targetState.svgFontLoads.values()) {
					fontLoadControllers.get(loading)?.abort();
				}
				targetState.svgFontLoads.clear();
			}
			rt.fontRetainOrder.clear();
			rt.fontUnrefGen.clear();
			if (targetState.pageCache) {
				for (const page of targetState.pageCache.values()) releaseDeferredPagePayloads(page);
				targetState.pageCache.clear();
			}
			if (targetState.thumbCache) {
				for (const page of targetState.thumbCache.values()) releaseDeferredPagePayloads(page);
				targetState.thumbCache.clear();
			}
			clearDetachedPages(targetState.detachedPages);
			clearDetachedThumbs(targetState);
			stateDetachedThumbs.delete(targetState);
			if (options?.releaseResources !== false) pageView.releasePageResources(targetState, true);
		},

		isPageAffectedByFonts(index, changedFontKeys) {
			const state = context.state;
			if (!state || !changedFontKeys?.size) return true;
			const page = state.pageCache.get(index) || state.thumbCache.get(index);
			return pageAffectedByFontKeys(page, changedFontKeys);
		},

		invalidatePagesForFontChange(keepIndices, changedFontKeys = null) {
			const state = context.state;
			if (!state) return;
			const keep = keepIndices instanceof Set ? keepIndices : new Set(keepIndices || []);
			const changedSet = changedFontKeys instanceof Set
				? changedFontKeys
				: Array.isArray(changedFontKeys) && changedFontKeys.length ? new Set(changedFontKeys) : null;
			const hasFilter = Boolean(changedSet?.size);
			const affectedThumbIndices = new Set();
			for (const [idx, page] of [...state.pageCache]) {
				if (keep.has(idx)) continue;
				if (hasFilter && !pageAffectedByFontKeys(page, changedSet)) continue;
				releaseDeferredPagePayloads(page);
				state.pageCache.delete(idx);
				affectedThumbIndices.add(idx);
			}
			if (state.pageWindow) {
				for (const [idx, shell] of state.pageWindow.nodes) {
					if (keep.has(idx) || !shell.classList.contains("rendered")) continue;
					const mountedPage = shellSurface(shell)?._page;
					if (hasFilter && mountedPage && !pageAffectedByFontKeys(mountedPage, changedSet)) continue;
					pageView.unmountPage(idx);
					affectedThumbIndices.add(idx);
				}
			}
			for (const [idx, entry] of [...state.detachedPages]) {
				if (keep.has(idx)) continue;
				if (hasFilter && entry?.page && !pageAffectedByFontKeys(entry.page, changedSet)) continue;
				releaseDetachedPage(state.detachedPages, idx);
				affectedThumbIndices.add(idx);
			}
			if (hasFilter) {
				for (const [idx, page] of [...state.thumbCache]) {
					if (!pageAffectedByFontKeys(page, changedSet)) continue;
					releaseDeferredPagePayloads(page);
					state.thumbCache.delete(idx);
					affectedThumbIndices.add(idx);
				}
				const detachedThumbs = stateDetachedThumbs.get(state);
				if (detachedThumbs?.size) {
					for (const [idx, entry] of [...detachedThumbs]) {
						if (!affectedThumbIndices.has(idx) && entry?.page && !pageAffectedByFontKeys(entry.page, changedSet)) continue;
						deleteDetachedThumb(detachedThumbs, idx);
						affectedThumbIndices.add(idx);
					}
				}
				if (state.thumbnailWindow) {
					for (const [idx, button] of state.thumbnailWindow.nodes) {
						const paper = thumbPaper(button);
						if (!paper) continue;
						if (!affectedThumbIndices.has(idx) && !keep.has(idx) && paper._page && !pageAffectedByFontKeys(paper._page, changedSet)) continue;
						delete paper.dataset.renderKey;
						delete paper.dataset.pendingRenderKey;
					}
				}
			} else {
				for (const page of state.thumbCache.values()) releaseDeferredPagePayloads(page);
				state.thumbCache.clear();
				clearDetachedThumbs(state);
				if (state.thumbnailWindow) {
					for (const button of state.thumbnailWindow.nodes.values()) {
						const paper = thumbPaper(button);
						if (paper) {
							delete paper.dataset.renderKey;
							delete paper.dataset.pendingRenderKey;
						}
					}
				}
			}
		},

		cancelPageTask(task) {
			if (!task) return;
			task.canceled = true;
			task.controller?.abort();
			if (task.requestID) {
				context.cancelOperation(task.requestID);
				task.requestID = 0;
			}
			const state = context.state;
			if (state.pageInFlight.get(task.key) === task) state.pageInFlight.delete(task.key);
			task.resolve(null);
		},

		cancelStalePageRenders() {
			const state = context.state, editing = !!state.editing;
			let canceled = false;
			const stale = task => !task.preview && task.editing !== editing;
			state.pageRenderQueue = state.pageRenderQueue.filter(task => {
				if (!stale(task)) return true;
				canceled = true;
				pageView.cancelPageTask(task);
				return false;
			});
			for (const task of [...state.pageInFlight.values()]) {
				if (!stale(task)) continue;
				canceled = true;
				pageView.cancelPageTask(task);
			}
			return canceled;
		},

		cancelPageTasks(index) {
			const state = context.state;
			const rt = getRuntimeState(state);
			cancelChunkedSVGMount(state, index);
			const pending = thumbRefreshTimers.get(index);
			if (pending) {
				clearTimeout(pending.timer);
				if (pending.idle && typeof cancelIdleCallback === "function") cancelIdleCallback(pending.idle);
				thumbRefreshTimers.delete(index);
			}
			const present = state.pagePresentQueue.get(index);
			if (present) {
				state.pagePresentQueue.delete(index);
				present.resolve(null);
			}
			const thumbPresent = rt.thumbPresentQueue.get(index);
			if (thumbPresent) {
				rt.thumbPresentQueue.delete(index);
				thumbPresent.resolve?.(null);
			}
			rt.textHydrateQueue.delete(index);
			const textFlight = rt.textInFlight.get(index);
			if (textFlight) {
				textFlight.controller?.abort();
				rt.textInFlight.delete(index);
			}
			state.pageRenderQueue = state.pageRenderQueue.filter(task => {
				if (task.index !== index) return true;
				pageView.cancelPageTask(task);
				return false;
			});
			for (const task of [...state.pageInFlight.values()]) {
				if (task.index === index) pageView.cancelPageTask(task);
			}
			releaseDetachedPage(state.detachedPages, index);
			deleteDetachedThumb(getDetachedThumbs(state), index);
			releaseDeferredPagePayloads(state.thumbCache.get(index));
			state.thumbCache.delete(index);
			const thumb = thumbPaper(state.thumbnailWindow?.nodes.get(index))
				|| context.el.pageList.querySelector(`[data-page-index="${index}"] .thumb-paper`);
			if (thumb) {
				delete thumb.dataset.renderKey;
				delete thumb.dataset.pendingRenderKey;
			}
		},

		cancelBackgroundPageTasks() {
			const state = context.state;
			if (!state) return;
			const rt = getRuntimeState(state);
			cancelTextHydration(rt);
			rt.textHydrateQueue.clear();
			for (const entry of rt.textInFlight.values()) entry.controller?.abort();
			rt.textInFlight.clear();
			cancelThumbPresentation(rt);
			for (const entry of rt.thumbPresentQueue.values()) entry.resolve?.(null);
			rt.thumbPresentQueue.clear();
			clearThumbRefreshTimers();
			state.pageRenderQueue = state.pageRenderQueue.filter(task => {
				if (!task.preview && (task.index === state.pageIndex || rt.inViewportPages.has(task.index))) return true;
				pageView.cancelPageTask(task);
				return false;
			});
			for (const task of [...state.pageInFlight.values()]) {
				if (!task.preview && (task.index === state.pageIndex || rt.inViewportPages.has(task.index))) continue;
				pageView.cancelPageTask(task);
			}
		},

		resetPageLoading() {
			const state = context.state;
			const rt = getRuntimeState(state);
			state.pageLoadSeq++;
			cancelTrimSchedule(rt);
			cancelChunkedSVGMount(state);
			cancelInteractionYield(rt);
			rt.lastHoverShell = null;
			clearZoomPreview(state);
			clearImageDecodeQueue(rt);
			clearThumbRefreshTimers();
			clearRasterUpgradeTimer();
			cancelHairlineSnap();
			cancelTextHydration(rt);
			rt.textHydrateQueue.clear();
			cancelSearchHighlightSchedule(rt);
			rt.searchHighlightQueue.clear();
			rt.hydratedSearchPages.clear();
			rt.dirtySizePages.clear();
			for (const entry of rt.textInFlight.values()) entry.controller?.abort();
			rt.textInFlight.clear();
			cancelThumbPresentation(rt);
			if (rt.programmaticThumbScrollFrame) {
				cancelAnimationFrame(rt.programmaticThumbScrollFrame);
				rt.programmaticThumbScrollFrame = 0;
			}
			rt.programmaticThumbScroll = false;
			if (rt.sizeRelayoutFrame) {
				cancelAnimationFrame(rt.sizeRelayoutFrame);
				rt.sizeRelayoutFrame = 0;
			}
			for (const entry of rt.thumbPresentQueue.values()) entry.resolve?.(null);
			rt.thumbPresentQueue.clear();
			if (state.svgFontLoads) {
				for (const loading of state.svgFontLoads.values()) {
					fontLoadControllers.get(loading)?.abort();
				}
				state.svgFontLoads.clear();
			}
			context.releaseMediaPlayers();
			if (state.pagePresentFrame) cancelAnimationFrame(state.pagePresentFrame);
			state.pagePresentFrame = 0;
			if (state.viewerScrollTimer) { clearTimeout(state.viewerScrollTimer); state.viewerScrollTimer = 0; }
			if (state.thumbScrollTimer) { clearTimeout(state.thumbScrollTimer); state.thumbScrollTimer = 0; }
			if (state.revealThumbTimer) { clearTimeout(state.revealThumbTimer); state.revealThumbTimer = 0; }
			state.viewerFastScroll = false;
			state.thumbFastScroll = false;
			rt.lastScrollVelocity = 0;
			for (const task of state.pagePresentQueue.values()) task.resolve(null);
			state.pagePresentQueue.clear();
			for (const [id, request] of context.wasmRequests) {
				if (request.tab === context.documentTab() && (request.name === "ofdgoRenderPage" || request.name === "ofdgoPageText")) {
					context.cancelOperation(id);
				}
			}
			for (const task of state.pageInFlight.values()) {
				task.canceled = true;
				task.controller?.abort();
				task.resolve(null);
			}
			state.pageRenderQueue = [];
			state.pageRenderScheduleSeq = (state.pageRenderScheduleSeq || 0) + 1;
			state.pageRenderRunning = state.pageRenderWorkers > 0;
			state.pagePrefetchIndex = null;
			state.pagePrefetchDirection = 1;
			state.pageInFlight.clear();
			pageView.resetThumbnails();
			if (state.pageObserver) {
				state.pageObserver.disconnect();
				state.pageObserver = null;
			}
		},

		observeFlowPage(shell) {
			if (!shell) return;
			const observer = pageView.flowPageObserver();
			if (observer) {
				observer.observe(shell);
			} else {
				const index = Number(shell.dataset.pageIndex);
				context.state.visiblePages.add(index);
				pageView.renderFlowPage(index, { priority: 4 });
			}
		},

		flowPageObserver() {
			if (!("IntersectionObserver" in window)) {
				return null;
			}
			if (!context.state.pageObserver) {
				const openSeq = context.state.openSeq;
				const margin = context.state.pageWindow?.overscan || computeOverscan(context.el.viewerPanel);
				context.state.pageObserver = new IntersectionObserver((entries) => {
					if (openSeq !== context.state.openSeq) {
						return;
					}
					for (const entry of entries) {
						const index = Number.parseInt(entry.target.dataset.pageIndex, 10);
						if (context.state.pageWindow && context.state.pageWindow.nodes.get(index) !== entry.target) continue;
						if (!entry.isIntersecting) {
							context.state.visiblePages.delete(index);
							pageView.unmountPage(index);
							continue;
						}
						context.state.visiblePages.add(index);
						context.state.selectedPages.delete(index);
						if (!context.state.viewerFastScroll) {
							pageView.renderFlowPage(index, { openSeq, priority: 2 });
						} else if (context.state.pageCache.has(index)) {
							const cached = context.state.pageCache.get(index);
							if (cached && !cached.previewOnly) {
								pageView.queuePagePresentation(index, cached, openSeq, true);
							}
						}
					}
					pageView.prunePageRenderQueue();
					pageView.scheduleTrimPageCache();
				}, {
					root: context.el.viewerPanel,
					rootMargin: `${margin}px 0px`,
				});
			}
			return context.state.pageObserver;
		},

		unmountPage(index) {
			const shell = pageView.pageShell(index);
			if (!shell) return;
			const state = context.state;
			const selectedPage = isPageTextSelected(shell, index);
			const editor = context.canvasEditor;
			const hasPendingInk = editor.hasPageInk(index);
			const isActiveEditPage = Boolean(
				editor.selected?.index === index
				|| editor.drag?.item?.index === index
				|| editor.drag?.page?.index === index
				|| editor.input?.item.index === index
				|| editor.crop?.item.index === index
				|| hasPendingInk
				|| Boolean(shell.querySelector(".edit-hf-slot:focus"))
			);
			if (isActiveEditPage || selectedPage) {
				state.selectedPages.add(index);
				return;
			}
			const rt = getRuntimeState(state);
			const hadPendingChunk = rt.svgMountTasks.has(index);
			cancelChunkedSVGMount(state, index);
			rt.textHydrateQueue.delete(index);
			rt.hydratedTextPages.delete(index);
			rt.searchHighlightQueue.delete(index);
			rt.hydratedSearchPages.delete(index);
			const textFlight = rt.textInFlight.get(index);
			if (textFlight) {
				textFlight.controller.abort();
				rt.textInFlight.delete(index);
			}
			const surface = shellSurface(shell);
			cancelPendingRasterFrame(surface);
			surface._rasterSeq = (surface._rasterSeq || 0) + 1;
			editor.detachPage(index, surface);
			context.clearSurfaceOverlays(surface, true);
			const hasMedia = hasSurfaceMedia(state.mediaPlayers, surface);
			if (hasMedia) context.releaseMediaPlayers(surface);
			const cachedPage = state.pageCache.get(index);
			if (cachedPage) {
				cachedPage._preParsed = null;
				if (cachedPage._dirtyPatched) {
					releaseDeferredPagePayloads(cachedPage);
					state.pageCache.delete(index);
				}
			}
			if (!state.editing && !hadPendingChunk && !hasMedia && shell.classList.contains("rendered") && cachedPage && !cachedPage.previewOnly && !cachedPage._dirtyPatched) {
				const artwork = surfaceArtwork(surface);
				if (artwork) {
					const isCanvas = artwork.tagName === "CANVAS";
					const nodeCount = isCanvas ? 1 : (cachedPage.domNodes || (cachedPage.domNodes = estimateSVGNodes(cachedPage.svg)));
					if (isCanvas || nodeCount > DETACHED_DOM_MAX_NODES) {
						if (isCanvas) recyclePooledCanvas(artwork);
						surface.replaceChildren();
					} else {
						const fragment = document.createDocumentFragment();
						while (surface.firstChild) {
							const child = surface.firstChild;
							if (child.classList?.contains("search-highlight") || child.classList?.contains("region-highlight") || child.classList?.contains("text-layer")) child.remove();
							else fragment.append(child);
						}
						const detached = state.detachedPages;
						releaseDetachedPage(detached, index);
						detached.set(index, { openSeq: state.openSeq, page: cachedPage, fragment, nodeCount, textPending: true, editing: false, docRev: null });
						const maxDetached = state.pageLayout > 1 ? DETACHED_DOM_TWO_PAGE_LIMIT : DETACHED_DOM_LIMIT;
						const minDetached = state.pageLayout > 1 ? 4 : 2;
						let detachedBytes = 0;
						let detachedNodes = 0;
						for (const entry of detached.values()) {
							detachedBytes += entry.page?.cacheBytes || 0;
							detachedNodes += entry.nodeCount || 0;
						}
						while (detached.size > maxDetached
							|| (detached.size > 1 && detachedNodes > DETACHED_DOM_MAX_NODES)
							|| (detached.size > minDetached && detachedBytes > DETACHED_DOM_MAX_BYTES)) {
							const oldestKey = detached.keys().next().value;
							const oldest = detached.get(oldestKey);
							detachedBytes -= oldest?.page?.cacheBytes || 0;
							detachedNodes -= oldest?.nodeCount || 0;
							releaseDetachedPage(detached, oldestKey);
						}
					}
				} else {
					surface.replaceChildren();
				}
			} else {
				const existingCanvas = surface.querySelector(":scope > .ofd-canvas");
				if (existingCanvas) recyclePooledCanvas(existingCanvas);
				surface.replaceChildren();
			}
			surface._page = null;
			delete surface.dataset.hasSearchMark;
			delete surface.dataset.searchMarkPending;
			delete surface.dataset.hasMedia;
			delete surface.dataset.annotationsHash;
			delete shell.dataset.textPending;
			shell.classList.remove("rendered");
			state.selectedPages.delete(index);
		},

		async renderFlowPage(index, options = {}) {
			const openSeq = options.openSeq || context.state.openSeq;
			const loadSeq = context.state.pageLoadSeq;
			const current = () => openSeq === context.state.openSeq && loadSeq === context.state.pageLoadSeq;
			if (!current()) {
				return null;
			}
			try {
				if (context.state.editing && pageView.displayMode() === "svg") {
					const cached = context.state.pageCache.get(index);
					const preShell = pageView.pageShell(index);
					if (cached && !cached.previewOnly && !cached.hasObjectIDs && preShell && !preShell.classList.contains("rendered")) {
						void pageView.queuePagePresentation(index, cached, openSeq, true);
					}
				}
				const page = await pageView.loadPageData(index, { openSeq, priority: options.priority ?? 2, view: true,
					refresh: context.state.editing && context.state.pageCache.get(index)?.previewOnly });
				if (!current()) {
					return null;
				}
				if (page) {
					const shell = pageView.pageShell(index);
					const surface = shell ? shellSurface(shell) : null;
					if (shell?.classList.contains("rendered") && context.state.editing && pageView.displayMode() === "svg" && page.hasObjectIDs && !surface?._page?.hasObjectIDs) {
						pageView.mountPageSVG(index, page, openSeq, null, { upgrade: true });
					} else {
						await pageView.queuePagePresentation(index, page, openSeq, true);
					}
					if (current() && pageView.displayMode() === "raster" && page.raster
						&& (page.renderDPI || 0) < pageView.targetRasterDPI(index, false) * 0.75) {
						pageView.scheduleRasterClarityCheck();
					}
				}
				if (!current()) return null;
				pageView.scheduleTrimPageCache();
				return page;
			} catch (err) {
				if (err?.name === "AbortError") return null;
				if (current()) {
					pageView.markFlowPageError(index, err);
				}
				if (options.throwError && current()) {
					throw err;
				}
				return null;
			}
		},

		targetRasterDPI(index, preview = false, state = context.state) {
			const dpr = Math.min(window.devicePixelRatio || 1, 2);
			const size = pageSizeAt(state.doc, index);
			if (preview) {
				const viewSize = size ? pageView.pageViewSize(size) : { width: 210, height: 297 };
				const thumbWidth = state.thumbnailWindow?.itemWidth || pageView.thumbnailHostWidth() || 180;
				const paperWidth = Math.max(96, thumbWidth - 20);
				return Math.max(36, Math.min(96, Math.round(paperWidth * dpr * 25.4 / Math.max(10, viewSize.width || 210))));
			}
			const userDPI = state.renderDPI || 300;
			const effectiveScale = size ? pageView.pageScale(size) : state.scale;
			const desired = Math.round(96 * effectiveScale * dpr);
			const cap = effectiveScale > 1.25 ? Math.max(userDPI, 300) : userDPI;
			const floor = Math.min(96, userDPI);
			return Math.max(floor, Math.min(cap, desired));
		},

		scheduleRasterClarityCheck(force = false) {
			const tab = context.documentTab(), state = tab.state;
			if (!state.doc || pageView.displayMode() !== "raster") return;
			const nextForce = rasterUpgradeForce || Boolean(force);
			clearRasterUpgradeTimer();
			rasterUpgradeForce = nextForce;
			const openSeq = state.openSeq, loadSeq = state.pageLoadSeq;
			rasterUpgradeTimer = setTimeout(() => {
				const forced = rasterUpgradeForce;
				rasterUpgradeTimer = 0;
				rasterUpgradeForce = false;
				pageView.checkRasterClarity(openSeq, loadSeq, tab, forced);
			}, RASTER_UPGRADE_DELAY);
		},

		checkRasterClarity(openSeq = context.state.openSeq, loadSeq = context.state.pageLoadSeq, tab = context.documentTab(), force = false) {
			const state = tab.state;
			if (!context.isForegroundDocument(tab) || !state.doc || openSeq !== state.openSeq || loadSeq !== state.pageLoadSeq || state.viewerFastScroll || pageView.displayMode() !== "raster") return;
			const candidates = new Set([state.pageIndex, ...state.visiblePages]);
			for (const index of candidates) {
				const shell = pageView.pageShell(index);
				if (!shell || !shell.classList.contains("rendered")) continue;
				const cached = state.pageCache.get(index);
				if (!cached || cached.previewOnly || !cached.raster) continue;
				const targetDPI = pageView.targetRasterDPI(index, false, state);
				const needUpgrade = force ? Math.abs((cached.renderDPI || 0) - targetDPI) >= 4 : (cached.renderDPI || 0) < targetDPI * 0.75;
				if (needUpgrade) {
					pageView.upgradeRasterPage(index, openSeq, loadSeq, tab, force);
				}
			}
		},

		async upgradeRasterPage(index, openSeq = context.state.openSeq, loadSeq = context.state.pageLoadSeq, tab = context.documentTab(), force = false) {
			const state = tab.state;
			const current = () => context.isForegroundDocument(tab) && openSeq === state.openSeq && loadSeq === state.pageLoadSeq && pageView.displayMode() === "raster";
			if (!current()) return;
			try {
				const page = await pageView.loadPageData(index, {
					openSeq,
					priority: index === state.pageIndex ? 1 : 3,
					view: true,
					refresh: true,
					upgrade: true,
					forceUpgrade: Boolean(force),
				});
				if (!current() || !page || state.pageCache.get(index) !== page) return;
				releaseDetachedPage(state.detachedPages, index);
				const shell = pageView.pageShell(index);
				if (shell?.classList.contains("rendered")) {
					pageView.mountPageSVG(index, page, openSeq, null, { upgrade: true });
				} else if (shell) {
					await pageView.queuePagePresentation(index, page, openSeq, true);
				}
				const thumb = thumbPaper(state.thumbnailWindow?.nodes.get(index))
					|| context.el.pageList.querySelector(`[data-page-index="${index}"] .thumb-paper`);
				if (current() && thumb && !state.thumbCache.has(index)) {
					delete thumb.dataset.renderKey;
					delete thumb.dataset.pendingRenderKey;
					delete thumb.dataset.previewKey;
					if (pageView.thumbnailsVisible()) pageView.queueThumbPresentation(index, openSeq);
				}
				if (current()) pageView.trimPageCache();
			} catch (err) {
				if (err?.name === "AbortError") return;
			}
		},

		loadPageData(index, options = {}) {
			const openSeq = options.openSeq || context.state.openSeq;
			const state = context.state;
			if (openSeq !== state.openSeq) {
				return Promise.resolve(null);
			}
			const key = `${openSeq}:${index}`;
			const priority = options.priority ?? 3;
			const preview = !!options.preview;
			if (!options.refresh) {
				const revision = state.editing ? (state.editorInfo?.revision ?? null) : null;
				if (preview && state.thumbCache.has(index)) {
					const thumb = state.thumbCache.get(index);
					if (!thumb.previewOnly && (!state.editing || thumb.revision === revision)) {
						state.thumbCache.delete(index);
						state.thumbCache.set(index, thumb);
						return Promise.resolve(thumb);
					}
					if (!thumb.previewOnly) state.thumbCache.delete(index);
				}
				const cached = state.pageCache.get(index);
				const svgEditNeedsIds = state.editing && state.editorInfo && pageView.displayMode() === "svg";
				if (cached && !cached.previewOnly && (preview ? (!state.editing || cached.revision === revision) : (!state.editing || !state.editorInfo || cached.hasEditorObjects && (!svgEditNeedsIds || cached.hasObjectIDs) && (cached.revision == null || cached.revision === revision)) && (!options.withText || !cached.textDeferred))) {
					state.pageCache.delete(index);
					state.pageCache.set(index, cached);
					return Promise.resolve(cached);
				}
			}
			const current = state.pageInFlight.get(key);
			if (current) {
				const targetDPI = pageView.targetRasterDPI(index, false, state);
				const rasterUpgrade = !preview && options.upgrade && pageView.displayMode() === "raster"
					&& (options.forceUpgrade ? Math.abs((current.renderDPI || 0) - targetDPI) >= 4 : (current.renderDPI || 0) < targetDPI * 0.75);
				const textUpgrade = !preview && !!options.withText && !current.withText && !(state.editing && state.editorInfo);
				if (current.preview && !preview || !preview && current.editing !== !!state.editing || rasterUpgrade || textUpgrade) {
					if (!current.dispatched) {
						current.preview = false;
						current.editing = !!state.editing;
						current.priority = Math.min(current.priority, priority);
						current.view = current.view || !!options.view;
						current.refresh = current.refresh || !!options.refresh;
						current.upgrade = current.upgrade || !!options.upgrade;
						current.withText = current.withText || !!options.withText;
						if (options.selection) current.selection = options.selection;
						pageView.schedulePageRender();
						return current.promise;
					}
					const previousResolve = current.resolve;
					const previousReject = current.reject;
					current.resolve = () => {};
					current.reject = () => {};
					current.canceled = true;
					current.controller?.abort();
					if (current.requestID) {
						context.cancelOperation(current.requestID);
						current.requestID = 0;
					}
					state.pageInFlight.delete(key);
					const upgraded = pageView.loadPageData(index, {
						...options,
						priority: Math.min(current.priority, priority),
						view: current.view || !!options.view,
						refresh: current.refresh || !!options.refresh,
						upgrade: current.upgrade || !!options.upgrade,
						withText: current.withText || !!options.withText,
						selection: options.selection || current.selection,
					});
					upgraded.then(previousResolve, previousReject);
					return upgraded;
				}
				current.priority = Math.min(current.priority, priority);
				current.view = current.view || !!options.view;
				current.withText = current.withText || !!options.withText;
				if (options.selection) current.selection = options.selection;
				return current.promise;
			}
			let resolve;
			let reject;
			const promise = new Promise((done, fail) => {
				resolve = done;
				reject = fail;
			});
			const task = {
				key, index, openSeq, priority, view: !!options.view, preview, refresh: !!options.refresh, upgrade: !!options.upgrade,
				withText: !!options.withText,
				selection: options.selection || null,
				editing: !!state.editing, renderDPI: 0, startGen: 0, dispatched: false, canceled: false, requestID: 0, controller: null, resolve, reject, promise,
			};
			state.pageInFlight.set(key, task);
			state.pageRenderQueue.push(task);
			pageView.schedulePageRender();
			return promise;
		},

		schedulePageRender() {
			const state = context.state;
			const totalSlots = nativeHost?.parallelism || context.wasmWorker?.parallelism || 1;
			if (state.pageRenderRunning) {
				if (state.pageRenderWorkers) {
					const rt = getRuntimeState(state);
					const lowLimit = computeLowPriorityLimit(state, totalSlots);
					while (state.pageRenderQueue.length && state.pageRenderWorkers < totalSlots) {
						let hasRunnable = false;
						for (let i = 0; i < state.pageRenderQueue.length; i++) {
							const t = state.pageRenderQueue[i];
							if (t.preview && state.viewerFastScroll) continue;
							const isLow = t.preview || pageView.pageRenderPriority(t, state) >= 4;
							if (!isLow || rt.lowPriorityRenderWorkers < lowLimit) {
								hasRunnable = true;
								break;
							}
						}
						if (!hasRunnable) break;
						pageView.processPageRenderTasks();
					}
				}
				return;
			}
			const tab = context.documentTab(), openSeq = tab.state.openSeq, loadSeq = tab.state.pageLoadSeq;
			const scheduleSeq = (tab.state.pageRenderScheduleSeq || 0) + 1;
			tab.state.pageRenderScheduleSeq = scheduleSeq;
			tab.state.pageRenderRunning = true;
			queueMicrotask(() => {
				if (scheduleSeq !== tab.state.pageRenderScheduleSeq || openSeq !== tab.state.openSeq || loadSeq !== tab.state.pageLoadSeq) return;
				if (context.activeTab === tab) pageView.processPageRenderQueue(tab, openSeq, loadSeq, scheduleSeq);
				else tab.state.pageRenderRunning = tab.state.pageRenderWorkers > 0;
			});
		},

		async processPageRenderQueue(tab = context.documentTab(), openSeq = tab.state.openSeq, loadSeq = tab.state.pageLoadSeq, scheduleSeq = tab.state.pageRenderScheduleSeq) {
			if (scheduleSeq !== tab.state.pageRenderScheduleSeq || openSeq !== tab.state.openSeq || loadSeq !== tab.state.pageLoadSeq) return;
			if (context.activeTab !== tab) {
				tab.state.pageRenderRunning = tab.state.pageRenderWorkers > 0;
				return;
			}
			const totalSlots = nativeHost?.parallelism || context.wasmWorker?.parallelism || 1;
			const available = totalSlots - tab.state.pageRenderWorkers;
			if (available <= 0) {
				tab.state.pageRenderRunning = tab.state.pageRenderWorkers > 0;
				return;
			}
			const state = tab.state;
			const rt = getRuntimeState(state);
			const lowLimit = computeLowPriorityLimit(state, totalSlots);
			let highCount = 0;
			let lowCount = 0;
			for (let i = 0; i < state.pageRenderQueue.length; i++) {
				const t = state.pageRenderQueue[i];
				if (t.preview && state.viewerFastScroll) continue;
				if (t.preview || pageView.pageRenderPriority(t, state) >= 4) lowCount++;
				else highCount++;
			}
			const allowedLow = Math.max(0, lowLimit - rt.lowPriorityRenderWorkers);
			const spawnCount = Math.min(available, highCount + Math.min(lowCount, allowedLow));
			if (spawnCount <= 0) {
				tab.state.pageRenderRunning = tab.state.pageRenderWorkers > 0;
				return;
			}
			await Promise.all(Array.from({ length: spawnCount }, () => pageView.processPageRenderTasks()));
		},

		async processPageRenderTasks() {
			const tab = context.documentTab(), state = tab.state, rt = getRuntimeState(state);
			state.pageRenderWorkers++;
			try {
				while (context.activeTab === tab && state.pageRenderQueue.length) {
					const totalSlots = nativeHost?.parallelism || context.wasmWorker?.parallelism || 1;
					const lowLimit = computeLowPriorityLimit(state, totalSlots);
					let next = -1;
					for (let index = 0; index < state.pageRenderQueue.length; index++) {
						const candidate = state.pageRenderQueue[index];
						if (candidate.preview && state.viewerFastScroll) continue;
						const isLow = candidate.preview || pageView.pageRenderPriority(candidate, state) >= 4;
						if (isLow && rt.lowPriorityRenderWorkers >= lowLimit) continue;
						if (next < 0 || pageView.comparePageRenderTask(candidate, state.pageRenderQueue[next]) < 0) next = index;
					}
					if (next < 0) break;
					const [task] = state.pageRenderQueue.splice(next, 1);
					const taskIsLow = task.preview || pageView.pageRenderPriority(task, state) >= 4;
					if (taskIsLow) rt.lowPriorityRenderWorkers++;
					let page = null;
					let imagesAdopted = false;
					let payloadsAdopted = false;
					const releaseSvgUrl = url => {
						if (!url) return;
						if (url.startsWith("blob:")) URL.revokeObjectURL(url);
						else nativeHost?.notify("release", { svgUrl: url });
					};
					const releaseImageUrls = list => {
						if (!Array.isArray(list)) return;
						for (const image of list) {
							if (typeof image?.url === "string" && image.url.startsWith("blob:")) {
								URL.revokeObjectURL(image.url);
								image.url = "";
							}
						}
					};
					const cleanupAbandonedPage = () => {
						if (!page) return;
						page._preParsed = null;
						closePageBitmap(page);
						if (Array.isArray(page.fonts)) {
							for (const font of page.fonts) delete font.data;
						}
						if (page.svgUrl) {
							const staleSvgUrl = page.svgUrl;
							delete page.svgUrl;
							releaseSvgUrl(staleSvgUrl);
						}
						if (!imagesAdopted) {
							imagesAdopted = true;
							releaseImageUrls(page.images);
						} else {
							rt.resourcesDirty = true;
						}
						if (!payloadsAdopted) {
							payloadsAdopted = true;
							releaseDeferredPagePayloads(page);
						}
					};
					try {
						const staleEditing = () => !task.preview && task.editing !== !!state.editing;
						const staleTask = () => task.canceled || context.activeTab !== tab || state.pageInFlight.get(task.key) !== task || task.openSeq !== state.openSeq || staleEditing();
						if (task.canceled || task.openSeq !== state.openSeq || staleEditing()) {
							task.resolve(null);
							continue;
						}
						if (!task.refresh) {
							const revision = state.editing ? (state.editorInfo?.revision ?? null) : null;
							if (task.preview && state.thumbCache.has(task.index)) {
								const thumb = state.thumbCache.get(task.index);
								if (!thumb.previewOnly && (!state.editing || thumb.revision === revision)) {
									task.resolve(thumb);
									continue;
								}
								if (!thumb.previewOnly) state.thumbCache.delete(task.index);
							}
							const cached = state.pageCache.get(task.index);
							const svgEditNeedsIds = state.editing && state.editorInfo && pageView.displayMode() === "svg";
							if (cached && !cached.previewOnly && (task.preview ? (!state.editing || cached.revision === revision) : (!state.editing || !state.editorInfo || cached.hasEditorObjects && (!svgEditNeedsIds || cached.hasObjectIDs) && (cached.revision == null || cached.revision === revision)) && (!task.withText || !cached.textDeferred))) {
								task.resolve(cached);
								continue;
							}
							if (!task.preview && state.editing && state.editorInfo && pageView.displayMode() === "svg"
								&& cached && !cached.previewOnly && !cached.hasEditorObjects
								&& cached.hasObjectIDs && (cached.revision == null || cached.revision === revision)
								&& typeof context.loadPageObjects === "function") {
								task.dispatched = true;
								task.controller = new AbortController();
								const loadedObjects = await context.loadPageObjects(tab, cached, task.index, { signal: task.controller.signal, priority: pageView.pageRenderPriority(task, state) });
								if (staleTask()) {
									task.resolve(null);
									continue;
								}
								if (loadedObjects) {
									if (typeof context.prehydratePageObjects === "function") {
										await context.prehydratePageObjects(tab, cached, task.index, task.selection, { signal: task.controller.signal, priority: pageView.pageRenderPriority(task, state) });
										if (staleTask()) {
											task.resolve(null);
											continue;
										}
									}
									await context.loadEditorMembers(tab, cached, task.index, task.selection);
									if (staleTask()) {
										task.resolve(null);
										continue;
									}
									cached.revision = revision;
									cached.hasEditorObjects = true;
									task.resolve(cached);
									continue;
								}
							}
						}
						task.dispatched = true;
						task.revision = state.editing ? (state.editorInfo?.revision ?? null) : null;
						task.controller = new AbortController();
						task.startGen = ++rt.resourceGen;
						const priority = pageView.pageRenderPriority(task, state);
						const raster = pageView.displayMode() === "raster";
						const renderDPI = raster ? pageView.targetRasterDPI(task.index, task.preview, state) : state.renderDPI;
						task.renderDPI = renderDPI;
						const knownFonts = [];
						const knownImages = [];
						if (!nativeHost) {
							for (const name of state.svgFonts.keys()) {
								if (!rt.fontUnrefGen.has(name)) knownFonts.push(name);
							}
							for (const [name, image] of state.svgImages) {
								if (!image.unreferencedGen) knownImages.push(name);
							}
						}
						const skipText = !(state.editing && state.editorInfo) && !task.withText;
						const args = [
							task.index, state.renderBackend, renderDPI, raster,
							knownFonts, knownImages, task.preview, priority,
							raster && task.preview ? "jpeg" : "", raster && task.preview ? 82 : 0, skipText,
						];
						if (raster) {
							args.push({ rawBitmap: true });
						}
						page = await context.callRenderPage(args, task);
						if (staleTask()) {
							cleanupAbandonedPage();
							task.resolve(null);
							continue;
						}
						if (Array.isArray(page.images) && page.images.some(image => !image.url && !image.bytes && !state.svgImages.has(image.name))) {
							cleanupAbandonedPage();
							page = null;
							imagesAdopted = false;
							payloadsAdopted = false;
							args[4] = [];
							args[5] = [];
							page = await context.callRenderPage(args, task);
							if (staleTask()) {
								cleanupAbandonedPage();
								task.resolve(null);
								continue;
							}
						}
						if (page.svgUrl) {
							const svgUrl = page.svgUrl;
							delete page.svgUrl;
							let consumed = false;
							try {
								const response = await fetch(svgUrl, { signal: task.controller.signal, priority: !task.preview && priority <= 2 ? "high" : "auto" });
								if (staleTask()) {
									response.body?.cancel?.().catch(() => {});
									cleanupAbandonedPage();
									task.resolve(null);
									continue;
								}
								if (!response.ok) throw new Error("读取页面矢量失败");
								page.svg = await response.text();
								consumed = true;
							} finally {
								if (!consumed || svgUrl.startsWith("blob:")) releaseSvgUrl(svgUrl);
							}
						} else if (typeof page.svg !== "string") {
							page.svg = "";
						}
						if (staleTask()) {
							cleanupAbandonedPage();
							task.resolve(null);
							continue;
						}
						if (state.editing && !task.preview) {
							if (state.editorInfo && !Array.isArray(page.objects) && typeof context.loadPageObjects === "function") {
								await context.loadPageObjects(tab, page, task.index, { signal: task.controller.signal, priority });
								if (staleTask()) {
									cleanupAbandonedPage();
									task.resolve(null);
									continue;
								}
							}
							if (typeof context.prehydratePageObjects === "function") {
								await context.prehydratePageObjects(tab, page, task.index, task.selection, { signal: task.controller.signal, priority });
								if (staleTask()) {
									cleanupAbandonedPage();
									task.resolve(null);
									continue;
								}
							}
							await context.loadEditorMembers(tab, page, task.index, task.selection);
						}
						if (staleTask()) {
							cleanupAbandonedPage();
							task.resolve(null);
							continue;
						}
						const images = page.images || [];
						for (const image of images) {
							const existing = state.svgImages.get(image.name);
							if (image.url) {
								const isNative = !image.url.startsWith("blob:");
								if (existing && existing.native === isNative && existing.url === image.url && existing.size === (image.size || 0)) {
									existing.unreferencedGen = 0;
									if (!task.preview) existing.thumbOnly = false;
									continue;
								}
								if (existing && !existing.native && !isNative && existing.url && existing.url !== image.url) {
									URL.revokeObjectURL(image.url);
									existing.unreferencedGen = 0;
									if (!task.preview) existing.thumbOnly = false;
									continue;
								}
								if (existing && !existing.native && existing.url !== image.url) URL.revokeObjectURL(existing.url);
								state.svgImages.set(image.name, {
									url: image.url, size: image.size || 0, decodedBytes: 0, native: isNative, decoded: false, decoding: false,
									ver: ++rt.imageEntrySeq,
									thumbOnly: Boolean(task.preview && (!existing || existing.thumbOnly)),
									unreferencedGen: 0,
								});
							} else if (image.bytes) {
								if (existing) {
									existing.unreferencedGen = 0;
									if (!task.preview) existing.thumbOnly = false;
									continue;
								}
								const blob = new Blob([image.bytes], { type: image.mime });
								state.svgImages.set(image.name, {
									url: URL.createObjectURL(blob), size: blob.size, decodedBytes: 0, native: false, decoded: false, decoding: false,
									ver: ++rt.imageEntrySeq,
									thumbOnly: Boolean(task.preview),
									unreferencedGen: 0,
								});
							} else if (existing) {
								existing.unreferencedGen = 0;
								if (!task.preview) existing.thumbOnly = false;
							}
						}
						page.imageNames = images.map((image) => image.name);
						delete page.images;
						imagesAdopted = true;
						const fontTask = pageView.loadSVGFonts(page.fonts || [], task.openSeq, tab, state, task.controller.signal);
						try {
							await fontTask;
						} finally {
							for (const font of page.fonts || []) {
								delete font.data;
								if (state.svgFonts.has(font.name)) touchRetainedFont(rt, font.name);
							}
						}
						if (staleTask()) {
							page._preParsed = null;
							cleanupAbandonedPage();
							task.resolve(null);
							continue;
						}
						if (!task.preview && page.imageNames.length > 0) {
							if (task.upgrade || task.refresh) {
								await decodeImagesBounded(state, page.imageNames, MAX_IMAGE_DECODE_CONCURRENCY);
							} else if (priority <= 2 || task.index === state.pageIndex || rt.inViewportPages.has(task.index) || state.visiblePages.has(task.index)) {
								enqueueImageDecode(state, task.openSeq, page.imageNames);
							}
						}
						if (staleTask()) {
							cleanupAbandonedPage();
							task.resolve(null);
							continue;
						}
						page.serverTextDeferred = Boolean(page.textDeferred && !task.preview);
						page.textDeferred = Boolean((page.serverTextDeferred || page.textUrl) && !task.preview);
						page.annotationsDeferred = Boolean(page.annotationsUrl && !task.preview);
						let rawTextLen = 0, rawAnnLen = 0;
						if (page.textDeferred) {
							page.text = { runs: [] };
							page.textHash = "";
							page.textBytes = 0;
						} else {
							const rawText = typeof page.text === "string" ? page.text : "";
							if (typeof page.text === "string") page.text = page.text ? JSON.parse(page.text) : { runs: [] };
							else if (!page.text) page.text = { runs: [] };
							rawTextLen = rawText.length;
							if (state.editing) {
								const textStr = rawText || JSON.stringify(page.text);
								rawTextLen = textStr.length;
								page.textHash = fastHash(textStr);
							} else {
								page.textHash = "";
							}
							page.textBytes = rawTextLen * 2 + (rawTextLen ? 0 : (page.text.runs?.length || 0) * 128);
						}
						if (page.annotationsDeferred) {
							page.annotations = [];
							page.annotationsHash = "";
						} else {
							const rawAnn = typeof page.annotations === "string" ? page.annotations : "";
							if (typeof page.annotations === "string") page.annotations = page.annotations ? JSON.parse(page.annotations) : [];
							else if (!Array.isArray(page.annotations)) page.annotations = [];
							rawAnnLen = rawAnn.length;
							if (state.editing) {
								const annStr = rawAnn || JSON.stringify(page.annotations);
								rawAnnLen = annStr.length;
								page.annotationsHash = fastHash(annStr);
							} else {
								page.annotationsHash = "";
							}
						}
						page.linksHash = state.editing ? fastHash(JSON.stringify(page.links || [])) : "";
						page.raster = raster;
						page.renderDPI = renderDPI;
						let decodedBytes = 0;
						if (raster) {
							if (page.bitmapMode && page.bitmapWidth > 0 && page.bitmapHeight > 0) {
								decodedBytes = page.bitmapWidth * page.bitmapHeight * 4;
							} else {
								const size = page.width > 0 && page.height > 0 ? page : pageSizeAt(state.doc, task.index) || { width: 210, height: 297 };
								decodedBytes = Math.ceil(size.width / 25.4 * renderDPI) * Math.ceil(size.height / 25.4 * renderDPI) * 4;
							}
						}
						page.decodedBytes = decodedBytes;
						page.cacheBytes = page.svg.length * 2 + (page.bitmapBytes?.byteLength || page.bitmapLength || 0) + (page.textBytes || 0)
							+ rawAnnLen * 2 + (rawAnnLen ? 0 : page.annotations.length * 128)
							+ decodedBytes;
						if (!raster) extractPageFontKeys(page);
						if (page.id !== undefined) context.syncPageID?.(task.index, page.id, state);
						if (page.width > 0 && page.height > 0 && Number.isFinite(page.width) && Number.isFinite(page.height)) {
							pageView.syncRenderedPageSize(task.index, page.width, page.height, state);
						}
						if (typeof page.hasOpenAction === "boolean") {
							context.setPageOpenAction?.(task.index, page.hasOpenAction, !task.preview);
						}
						page.revision = task.revision;
						page.hasObjectIDs = Boolean(task.editing && !task.preview && !page.raster);
						if (task.preview) {
							deleteDetachedThumb(getDetachedThumbs(state), task.index);
							page.thumbRender = true;
							page.previewOnly = false;
							const prevThumb = state.thumbCache.get(task.index);
							if (prevThumb && prevThumb !== page) {
								releaseDeferredPagePayloads(prevThumb);
								rt.resourcesDirty = true;
							}
							state.thumbCache.delete(task.index);
							state.thumbCache.set(task.index, page);
							payloadsAdopted = true;
						} else {
							const previous = state.pageCache.get(task.index);
							if (previous && previous !== page) {
								releaseDeferredPagePayloads(previous);
								rt.resourcesDirty = true;
							}
							page.thumbRender = false;
							page.previewOnly = false;
							page.hasEditorObjects = Boolean(state.editing && state.editorInfo && Array.isArray(page.objects));
							const prevThumb = state.thumbCache.get(task.index);
							const replacedPreviewThumb = Boolean(prevThumb?.previewOnly);
							if (prevThumb && ((task.refresh && state.editing) || replacedPreviewThumb)) {
								releaseDeferredPagePayloads(prevThumb);
								rt.resourcesDirty = true;
								state.thumbCache.delete(task.index);
								deleteDetachedThumb(getDetachedThumbs(state), task.index);
							}
							releaseDetachedPage(state.detachedPages, task.index);
							state.pageCache.delete(task.index);
							state.pageCache.set(task.index, page);
							payloadsAdopted = true;
							if (!state.thumbCache.has(task.index) && (replacedPreviewThumb || previous && (previous.raster || previous.bitmapMode || previous.imageNames?.length || previous.fonts?.length) && (previous.svg !== page.svg || previous.bitmapBytes !== page.bitmapBytes))) {
								deleteDetachedThumb(getDetachedThumbs(state), task.index);
								const thumb = thumbPaper(state.thumbnailWindow?.nodes.get(task.index))
									|| context.el.pageList.querySelector(`[data-page-index="${task.index}"] .thumb-paper`);
								if (thumb) {
									delete thumb.dataset.renderKey;
									delete thumb.dataset.pendingRenderKey;
									delete thumb.dataset.previewKey;
									if (!pageView.thumbnailsVisible() || state.thumbnailObserver && !state.visibleThumbnails.has(task.index) && task.index !== state.pageIndex) {
										if (thumbSVGNode(thumb)) pageView.setThumbnailContent(thumb, "", task.index, task.openSeq);
									} else {
										pageView.queueThumbPresentation(task.index, task.openSeq);
									}
								}
							}
						}
						task.resolve(page);
					} catch (err) {
						cleanupAbandonedPage();
						if (task.canceled || err?.name === "AbortError") task.resolve(null);
						else task.reject(err);
					} finally {
						if (taskIsLow) rt.lowPriorityRenderWorkers = Math.max(0, rt.lowPriorityRenderWorkers - 1);
						task.requestID = 0;
						if (state.pageInFlight.get(task.key) === task) state.pageInFlight.delete(task.key);
					}
				}
			} finally {
				if (--state.pageRenderWorkers === 0) {
					state.pageRenderRunning = false;
					if (rt.resourcesDirty) pageView.releasePageResources(state);
					if (context.activeTab === tab && state.pageRenderQueue.length) pageView.schedulePageRender();
				} else if (context.activeTab === tab && state.pageRenderQueue.length) {
					pageView.schedulePageRender();
				}
			}
		},

		scheduleTrimPageCache() {
			const state = context.state;
			if (!state?.doc) return;
			const rt = getRuntimeState(state);
			const rasterMode = pageView.displayMode() === "raster";
			const budget = pageCacheBudget(rasterMode);
			const pageLimit = pageCacheLimit(rasterMode, budget, state.pageLayout || 1);
			const urgentPageLimit = Math.ceil(pageLimit * 1.25);
			const compressedBytes = mapTotalBytes(state.pageCache) + mapTotalBytes(state.thumbCache)
				+ mapTotalBytes(state.svgImages) + mapTotalBytes(state.svgFonts);
			const decodedBytes = state.svgImages?.secondaryBytes || 0;
			const decodedBudget = Math.max(256 << 20, budget * 2);
			const urgent = compressedBytes > budget * 1.35 || decodedBytes > decodedBudget * 1.35
				|| state.pageCache.size > urgentPageLimit || state.thumbCache.size > THUMB_CACHE_LIMIT * 2;
			if (rt.trimTimer || rt.trimIdle) {
				if (!urgent || rt.trimUrgent) return;
				cancelTrimSchedule(rt);
			}
			rt.trimUrgent = urgent;
			const openSeq = state.openSeq;
			const run = () => {
				rt.trimTimer = 0;
				rt.trimIdle = 0;
				rt.trimUrgent = false;
				if (context.state !== state || state.openSeq !== openSeq || !state.doc) return;
				const scrolling = state.viewerFastScroll || state.thumbFastScroll || Boolean(state.viewerScrollTimer) || Boolean(state.thumbScrollTimer);
				if (scrolling && !urgent) {
					pageView.scheduleTrimPageCache();
					return;
				}
				pageView.trimPageCache({ batch: scrolling || !urgent });
			};
			const scrolling = state.viewerFastScroll || state.thumbFastScroll || Boolean(state.viewerScrollTimer) || Boolean(state.thumbScrollTimer);
			const delay = urgent ? (scrolling ? 32 : 0) : (scrolling ? 160 : 40);
			rt.trimTimer = setTimeout(() => {
				rt.trimTimer = 0;
				if (context.state !== state || state.openSeq !== openSeq || !state.doc) {
					rt.trimUrgent = false;
					return;
				}
				if (urgent && !scrolling) {
					run();
				} else if (typeof requestIdleCallback === "function") {
					rt.trimIdle = requestIdleCallback(run, { timeout: urgent ? 60 : 250 });
				} else {
					run();
				}
			}, delay);
		},

		trimPageCache(options = null) {
			const state = context.state;
			const rt = getRuntimeState(state);
			cancelTrimSchedule(rt);
			const now = performance.now();
			const started = now;
			const batchMode = Boolean(options?.batch);
			const forceTrim = Boolean(options?.force);
			const rasterMode = pageView.displayMode() === "raster";
			const budget = pageCacheBudget(rasterMode);
			const decodedBudget = Math.max(256 << 20, budget * 2);
			const compressedTotal = mapTotalBytes(state.pageCache) + mapTotalBytes(state.thumbCache)
				+ mapTotalBytes(state.svgImages) + mapTotalBytes(state.svgFonts);
			const decodedTotal = state.svgImages?.secondaryBytes || 0;
			const showThumbs = pageView.thumbnailsVisible();
			const thumbBudget = Math.max(THUMB_CACHE_BYTES, Math.min(48 << 20, Math.floor(budget / 4)));
			const thumbLimit = showThumbs ? THUMB_CACHE_LIMIT : 0;
			const layout = state.pageLayout || 1;
			const pageLimit = pageCacheLimit(rasterMode, budget, layout);
			const distantThreshold = Math.max(4, layout * 3);
			const detachedThumbs = getDetachedThumbs(state);
			if (!forceTrim
				&& state.pageCache.size <= pageLimit
				&& state.thumbCache.size <= thumbLimit
				&& (showThumbs || !detachedThumbs.size)
				&& compressedTotal <= budget
				&& decodedTotal <= decodedBudget
				&& (state.editing || state.pageCache.size <= distantThreshold * 2 + 2)
				&& context.tabs.length <= 1) {
				return;
			}
			const severePressure = compressedTotal > budget * 1.8;
			const protectedPages = new Set([state.pageIndex, ...rt.inViewportPages, ...state.visiblePages, ...state.selectedPages]);
			for (const [index, task] of state.pagePresentQueue) {
				if (task.shell) protectedPages.add(index);
			}
			for (const index of state.pageWindow?.nodes.keys() || []) protectedPages.add(index);
			for (const task of state.pageInFlight.values()) {
				if (!task.preview) protectedPages.add(task.index);
			}
			if (!severePressure && rt.lastLeftViewportAt.size) {
				const view = state.pageWindow;
				const currentRow = view ? pageView.pageRowIndex(view, state.pageIndex) : Math.floor(state.pageIndex / layout);
				for (const [idx, leftAt] of [...rt.lastLeftViewportAt]) {
					if (now - leftAt >= RECENT_OFFSCREEN_PROTECT_MS) {
						rt.lastLeftViewportAt.delete(idx);
						continue;
					}
					const row = view ? pageView.pageRowIndex(view, idx) : Math.floor(idx / layout);
					if (Math.abs(row - currentRow) <= 3) protectedPages.add(idx);
				}
			}
			const protectedThumbs = new Set();
			if (showThumbs) {
				protectedThumbs.add(state.pageIndex);
				for (const index of state.visibleThumbnails) protectedThumbs.add(index);
				for (const index of rt.thumbPresentQueue.keys()) protectedThumbs.add(index);
				for (const index of state.thumbnailWindow?.nodes.keys() || []) protectedThumbs.add(index);
			}
			for (const task of state.pageInFlight.values()) {
				if (task.preview) protectedThumbs.add(task.index);
			}
			const references = new Map(), pageImageRefs = new Map(), fontReferences = new Map();
			let pageBytes = 0, thumbBytes = 0, pageSharedImageBytes = 0, pageSharedDecodedBytes = 0, thumbExclusiveImageBytes = 0, fontBytes = 0;
			const countRefs = (page, isPage) => {
				for (const name of page.imageNames || []) {
					references.set(name, (references.get(name) || 0) + 1);
					if (isPage) pageImageRefs.set(name, (pageImageRefs.get(name) || 0) + 1);
				}
				for (const font of page.fonts || []) fontReferences.set(font.name, (fontReferences.get(font.name) || 0) + 1);
			};
			for (const page of state.pageCache.values()) {
				pageBytes += page.cacheBytes || 0;
				countRefs(page, true);
			}
			for (const page of state.thumbCache.values()) {
				thumbBytes += page.cacheBytes || 0;
				countRefs(page, false);
			}
			for (const [name, image] of state.svgImages) {
				const size = svgImageBytes(image);
				const decoded = svgImageDecodedBytes(image);
				if (pageImageRefs.has(name)) {
					pageSharedImageBytes += size;
					pageSharedDecodedBytes += decoded;
					image.thumbOnly = false;
				} else if (references.has(name)) {
					thumbExclusiveImageBytes += size;
					image.thumbOnly = true;
				}
			}
			for (const [name, face] of state.svgFonts) {
				if (fontReferences.has(name)) fontBytes += svgFontBytes.get(face) || 0;
			}
			const markEvictedRefs = (page, fromThumb = false) => {
				for (const name of page.imageNames || []) {
					const totalCount = (references.get(name) || 0) - 1;
					references.set(name, totalCount);
					if (!fromThumb) {
						const pCount = (pageImageRefs.get(name) || 0) - 1;
						if (pCount <= 0) {
							pageImageRefs.delete(name);
							const image = state.svgImages.get(name);
							if (image) {
								const weight = svgImageBytes(image);
								pageSharedImageBytes = Math.max(0, pageSharedImageBytes - weight);
								pageSharedDecodedBytes = Math.max(0, pageSharedDecodedBytes - svgImageDecodedBytes(image));
								if (totalCount > 0) {
									image.thumbOnly = true;
									thumbExclusiveImageBytes += weight;
								}
							}
						} else {
							pageImageRefs.set(name, pCount);
						}
					} else if (totalCount <= 0 && !pageImageRefs.has(name)) {
						const image = state.svgImages.get(name);
						if (image) thumbExclusiveImageBytes = Math.max(0, thumbExclusiveImageBytes - svgImageBytes(image));
					}
				}
				for (const font of page.fonts || []) {
					const count = (fontReferences.get(font.name) || 0) - 1;
					fontReferences.set(font.name, count);
					if (count <= 0) {
						const face = state.svgFonts.get(font.name);
						if (face) fontBytes = Math.max(0, fontBytes - (svgFontBytes.get(face) || 0));
					}
				}
			};
			const clearedDetachedThumbs = !showThumbs && detachedThumbs.size > 0;
			if (!showThumbs) clearDetachedThumbs(state);
			let deferredMore = false;
			let evictedAny = false;
			for (const [index, page] of state.thumbCache) {
				if (state.thumbCache.size <= thumbLimit && thumbBytes + thumbExclusiveImageBytes <= thumbBudget) break;
				if (protectedThumbs.has(index)) continue;
				if (batchMode && performance.now() - started >= TRIM_BATCH_BUDGET_MS) {
					deferredMore = true;
					break;
				}
				state.thumbCache.delete(index);
				releaseDeferredPagePayloads(page);
				deleteDetachedThumb(detachedThumbs, index);
				if (!state.pageCache.has(index)) {
					const thumb = thumbPaper(state.thumbnailWindow?.nodes.get(index));
					if (thumb?.dataset.renderKey) pageView.setThumbnailContent(thumb, "", index, state.openSeq);
				}
				thumbBytes -= page.cacheBytes || 0;
				markEvictedRefs(page, true);
				evictedAny = true;
			}
			const minKeepPages = Math.max(layout * 2, rasterMode ? 4 : 2);
			if (!state.editing && !deferredMore) {
				for (const [index, page] of state.pageCache) {
					if (protectedPages.has(index) || Math.abs(index - state.pageIndex) <= distantThreshold) continue;
					if (page.textDeferred || !page.text?.runs?.length) continue;
					const textBytes = page.textBytes || page.text.runs.length * 128;
					page.text = { runs: [] };
					page.textHash = "";
					page.textBytes = 0;
					page.textDeferred = true;
					page.serverTextDeferred = true;
					if (textBytes > 0) {
						const drop = Math.min(page.cacheBytes || 0, textBytes);
						page.cacheBytes = Math.max(0, (page.cacheBytes || 0) - drop);
						state.pageCache.adjustBytes(-drop);
						pageBytes = Math.max(0, pageBytes - drop);
					}
					const detachedEntry = state.detachedPages.get(index);
					if (detachedEntry?.page === page) {
						detachedEntry.fragment?.querySelector?.(".text-layer")?.remove();
						detachedEntry.textPending = true;
					}
				}
			}
			if (!deferredMore) {
				for (const [index, page] of state.pageCache) {
					const withinCompressed = pageBytes + pageSharedImageBytes + fontBytes <= budget;
					const withinDecoded = pageSharedDecodedBytes <= decodedBudget;
					if (state.pageCache.size <= pageLimit && (state.pageCache.size <= minKeepPages || (withinCompressed && withinDecoded))) break;
					if (protectedPages.has(index)) continue;
					if (batchMode && performance.now() - started >= TRIM_BATCH_BUDGET_MS) {
						deferredMore = true;
						break;
					}
					state.pageCache.delete(index);
					releaseDeferredPagePayloads(page);
					releaseDetachedPage(state.detachedPages, index);
					if (!state.thumbCache.has(index)) {
						deleteDetachedThumb(detachedThumbs, index);
						if (!showThumbs || page.imageNames?.length || page.fonts?.length) {
							const thumb = thumbPaper(state.thumbnailWindow?.nodes.get(index));
							if (thumb?.dataset.renderKey) {
								pageView.setThumbnailContent(thumb, "", index, state.openSeq);
								if (showThumbs && !state.viewerFastScroll && state.visibleThumbnails.has(index)) pageView.renderThumbnail(index, state.openSeq);
							}
						}
					}
					pageBytes -= page.cacheBytes || 0;
					markEvictedRefs(page, false);
					evictedAny = true;
				}
			}
			if (evictedAny || forceTrim || clearedDetachedThumbs) {
				const activeImages = new Set();
				for (const [name, count] of references) {
					if (count > 0) activeImages.add(name);
				}
				const activeFonts = new Set();
				for (const [name, count] of fontReferences) {
					if (count > 0) activeFonts.add(name);
				}
				pageView.releasePageResources(state, false, { images: activeImages, fonts: activeFonts });
			}
			if (context.tabs.length > 1) pageView.trimWorkspaceCaches();
			if (deferredMore) pageView.scheduleTrimPageCache();
		},

		flushPendingFontAdds(tab = context.activeTab, state = tab?.state || context.state) {
			const rt = state ? stateRuntime.get(state) : null;
			if (!rt || !rt.pendingFontAdds.length) return;
			const batch = rt.pendingFontAdds.splice(0);
			if (tab !== context.activeTab || state !== context.state) return;
			for (let i = 0; i < batch.length; i++) {
				const item = batch[i];
				if (!item || item.openSeq !== state.openSeq || item.loadSeq !== state.pageLoadSeq) continue;
				const entry = item.entry;
				if (!entry || state.svgFonts.has(entry.name)) continue;
				mountDocumentFont(entry.name, entry.face);
				svgFontBytes.set(entry.face, entry.byteSize);
				state.svgFonts.set(entry.name, entry.face);
				touchRetainedFont(rt, entry.name);
			}
		},

		syncTabDocumentFonts(svgFonts) {
			if (!svgFonts?.size) return;
			for (const [name, face] of svgFonts) mountDocumentFont(name, face);
		},

		unmountTabDocumentFonts(svgFonts) {
			if (!svgFonts?.size) return;
			for (const [name, face] of svgFonts) unmountDocumentFont(name, face);
		},

		enqueuePendingFontAdd(entry, openSeq, loadSeq, tab = context.activeTab, state = tab?.state || context.state) {
			if (!entry || tab !== context.activeTab || state !== context.state || openSeq !== state.openSeq || loadSeq !== state.pageLoadSeq) return;
			if (state.svgFonts.has(entry.name)) return;
			const rt = getRuntimeState(state);
			rt.pendingFontAdds.push({ openSeq, loadSeq, entry });
			if (!rt.fontAddScheduled) {
				rt.fontAddScheduled = true;
				queueMicrotask(() => {
					rt.fontAddScheduled = false;
					pageView.flushPendingFontAdds(tab, state);
				});
			}
		},

		async loadSVGFonts(fonts, openSeq, tab = context.activeTab, state = tab?.state || context.state, signal = null) {
			const loadSeq = state.pageLoadSeq;
			const rt = getRuntimeState(state);
			const activeSession = () => tab === context.activeTab && state === context.state && openSeq === state.openSeq && loadSeq === state.pageLoadSeq;
			const current = () => !signal?.aborted && activeSession();
			if (!current() || !fonts.length) return;
			const pendingRegister = [];
			const ownedLoads = [];
			const releaseOwnedLoads = () => {
				for (let i = 0; i < ownedLoads.length; i++) {
					const { key, loading } = ownedLoads[i];
					if (state.svgFontLoads.get(key) === loading) state.svgFontLoads.delete(key);
				}
				ownedLoads.length = 0;
			};
			const flushBatch = () => {
				if (pendingRegister.length && activeSession()) {
					for (let i = 0; i < pendingRegister.length; i++) {
						rt.pendingFontAdds.push({ openSeq, loadSeq, entry: pendingRegister[i] });
					}
				}
				pendingRegister.length = 0;
				pageView.flushPendingFontAdds(tab, state);
			};
			let firstError = null;
			const runOne = async font => {
				if (!current()) return;
				if (state.svgFonts.has(font.name)) {
					touchRetainedFont(rt, font.name);
					return;
				}
				const key = `${openSeq}:${loadSeq}:${font.name}`;
				let loading = state.svgFontLoads.get(key);
				let owned = false;
				if (!loading) {
					const controller = new AbortController();
					loading = pageView.loadSVGFont(font, openSeq, loadSeq, tab, state, controller.signal, true).finally(() => {
						fontLoadControllers.delete(loading);
					});
					fontLoadControllers.set(loading, controller);
					state.svgFontLoads.set(key, loading);
					owned = true;
				}
				let ready = null;
				let settled = false;
				try {
					if (signal) {
						ready = await new Promise((resolve, reject) => {
							if (signal.aborted) { resolve(null); return; }
							const onAbort = () => resolve(null);
							signal.addEventListener("abort", onAbort, { once: true });
							loading.then(
								val => { settled = true; signal.removeEventListener("abort", onAbort); resolve(val); },
								err => { settled = true; signal.removeEventListener("abort", onAbort); reject(err); }
							);
						});
					} else {
						ready = await loading;
						settled = true;
					}
					if (ready) pendingRegister.push(ready);
				} finally {
					if (owned) {
						if (settled) {
							if (ready) ownedLoads.push({ key, loading });
							else if (state.svgFontLoads.get(key) === loading) state.svgFontLoads.delete(key);
						} else {
							loading.then(val => { pageView.enqueuePendingFontAdd(val, openSeq, loadSeq, tab, state); }, () => {}).finally(() => {
								if (state.svgFontLoads.get(key) === loading) state.svgFontLoads.delete(key);
							});
						}
					}
				}
			};
			try {
				await Promise.all(fonts.map(font => runOne(font).catch(err => {
					if (err?.name !== "AbortError" && !firstError) firstError = err;
				})));
			} finally {
				flushBatch();
				releaseOwnedLoads();
			}
			if (firstError && current()) throw firstError;
		},

		async loadSVGFont(font, openSeq, loadSeq = context.state.pageLoadSeq, tab = context.activeTab, state = tab?.state || context.state, signal = null, deferAdd = false) {
			const current = () => !signal?.aborted && tab === context.activeTab && state === context.state && openSeq === state.openSeq && loadSeq === state.pageLoadSeq;
			if (!current()) return null;
			const descriptors = { weight: String(font.weight), style: font.style };
			const loadFaceFromSource = async (sourceUrl, sourceBytes, fallbackSize) => {
				if (sourceUrl) {
					if (sourceUrl.startsWith("/__native/resource/")) {
						try {
							const face = new FontFace(font.name, `url("${sourceUrl}")`, descriptors);
							await face.load();
							if (!current()) return null;
							return { face, byteSize: fallbackSize };
						} catch (err) {
							if (err?.name === "AbortError" || !current()) return null;
						}
					}
					try {
						const response = await fetch(sourceUrl, { signal, priority: "high" });
						if (response.ok) {
							const buf = await response.arrayBuffer();
							if (!current()) return null;
							const face = new FontFace(font.name, buf, descriptors);
							await face.load();
							if (!current()) return null;
							return { face, byteSize: buf.byteLength || fallbackSize };
						}
					} catch (err) {
						if (err?.name === "AbortError" || !current()) return null;
					}
					const face = new FontFace(font.name, `url("${sourceUrl}")`, descriptors);
					await face.load();
					if (!current()) return null;
					return { face, byteSize: fallbackSize };
				}
				const face = new FontFace(font.name, sourceBytes, descriptors);
				await face.load();
				if (!current()) return null;
				return { face, byteSize: sourceBytes?.byteLength || fallbackSize };
			};
			let loaded;
			if (font.url) {
				loaded = await loadFaceFromSource(font.url, null, font.size || 0);
			} else {
				const data = font.data ? { bytes: font.data } : await context.callWASM("ofdgoSVGFontData", font.name);
				if (!current()) return null;
				loaded = data?.url
					? await loadFaceFromSource(data.url, null, data.size || 0)
					: await loadFaceFromSource("", data?.bytes, data?.bytes?.byteLength || 0);
			}
			if (!loaded || !current()) return null;
			const entry = { name: font.name, face: loaded.face, byteSize: loaded.byteSize };
			if (deferAdd) return entry;
			pageView.enqueuePendingFontAdd(entry, openSeq, loadSeq, tab, state);
			return entry;
		},

		comparePageRenderTask(a, b) {
			return pageView.pageRenderPriority(a) - pageView.pageRenderPriority(b) || Math.abs(a.index - context.state.pageIndex) - Math.abs(b.index - context.state.pageIndex);
		},

		pageRenderPriority(task, state = context.state) {
			if (!task.view || task.refresh) return task.priority;
			if (task.index === state.pageIndex) return 0;
			const layout = state.pageLayout || 1;
			if (Math.floor(task.index / layout) === Math.floor(state.pageIndex / layout)) return 1;
			const rt = stateRuntime.get(state);
			if (!task.preview) {
				if (rt?.inViewportPages?.has(task.index)) return 1;
				const dir = rt?.scrollDirection || state.pagePrefetchDirection || 1;
				let vpMin = Infinity, vpMax = -1;
				if (rt?.inViewportPages?.size) {
					for (const idx of rt.inViewportPages) {
						if (idx < vpMin) vpMin = idx;
						if (idx > vpMax) vpMax = idx;
					}
				} else {
					vpMin = pageView.pageGroupStart(state.pageIndex);
					vpMax = vpMin + layout - 1;
				}
				if (dir > 0 ? (task.index > vpMax && task.index <= vpMax + layout) : (task.index < vpMin && task.index >= vpMin - layout)) return 3;
				if (state.visiblePages.has(task.index) || state.pageWindow?.nodes.has(task.index)) return 4;
				return 4;
			}
			if (state.visibleThumbnails.has(task.index) || state.thumbnailWindow?.nodes.has(task.index)) return 5;
			return 6;
		},

		getThumbnailPage(index, state = context.state, allowPreview = false) {
			const revision = state.editing ? (state.editorInfo?.revision ?? null) : null;
			const thumb = state.thumbCache.get(index);
			const cached = state.pageCache.get(index);
			const page = cached && !cached._dirtyPatched ? cached : null;
			if (thumb) {
				if (!thumb.previewOnly) {
					if (!state.editing || thumb.revision === revision) return thumb;
					state.thumbCache.delete(index);
				} else if (allowPreview) {
					if (page && !page.previewOnly && (!state.editing || page.revision === revision)) return page;
					return thumb;
				}
			}
			if (page && !page.previewOnly && (!state.editing || page.revision === revision)) return page;
			return null;
		},

		getThumbnailSVG(index, state = context.state) {
			const page = pageView.getThumbnailPage(index, state);
			if (!page) return "";
			if (page.bitmapMode) return page.bitmapBytes?.byteLength > 0 ? "__bitmap__" : "";
			return page.svg || "";
		},

		thumbRenderKey(index, openSeq = context.state.openSeq) {
			return `${openSeq}:${context.state.editorInfo?.revision ?? 0}:${index}`;
		},

		queueThumbPresentation(index, openSeq = context.state.openSeq) {
			const state = context.state;
			if (openSeq !== state.openSeq || !pageView.thumbnailsVisible()) return Promise.resolve(null);
			const thumb = thumbPaper(state.thumbnailWindow?.nodes.get(index));
			const thumbKey = pageView.thumbRenderKey(index, openSeq);
			if (!thumb || thumb.dataset.renderKey === thumbKey) return Promise.resolve(null);
			if (state.thumbnailObserver && !state.visibleThumbnails.has(index) && index !== state.pageIndex) return Promise.resolve(null);
			const rt = getRuntimeState(state);
			const current = rt.thumbPresentQueue.get(index);
			if (current && current.openSeq === openSeq) {
				current.thumb = thumb;
				pageView.scheduleThumbPresentation();
				return current.promise;
			}
			current?.resolve(null);
			let resolve;
			const promise = new Promise(done => { resolve = done; });
			rt.thumbPresentQueue.set(index, { index, openSeq, thumb, resolve, promise });
			pageView.scheduleThumbPresentation();
			return promise;
		},

		scheduleThumbPresentation() {
			const tab = context.documentTab(), state = tab.state, rt = getRuntimeState(state);
			const openSeq = state.openSeq, loadSeq = state.pageLoadSeq;
			if (rt.thumbPresentFrame || !rt.thumbPresentQueue.size || state.viewerFastScroll || state.pagePresentQueue.size || rt.interactionYieldFrames > 0) return;
			rt.thumbPresentFrame = requestAnimationFrame(() => {
				rt.thumbPresentFrame = 0;
				if (context.activeTab !== tab || openSeq !== state.openSeq || loadSeq !== state.pageLoadSeq) return;
				if (state.viewerFastScroll || state.pagePresentQueue.size || !pageView.thumbnailsVisible() || rt.interactionYieldFrames > 0) return;
				const started = performance.now();
				let refreshedThumb = false;
				while (rt.thumbPresentQueue.size && performance.now() - started < THUMB_PRESENT_FRAME_BUDGET) {
					if (state.viewerFastScroll || state.pagePresentQueue.size) break;
					let bestTask = null, bestDist = Infinity;
					for (const task of rt.thumbPresentQueue.values()) {
						const dist = Math.abs(task.index - state.pageIndex);
						if (dist < bestDist) { bestDist = dist; bestTask = task; }
					}
					if (!bestTask) break;
					rt.thumbPresentQueue.delete(bestTask.index);
					const thumb = thumbPaper(state.thumbnailWindow?.nodes.get(bestTask.index));
					if (thumb && thumb === bestTask.thumb && (!state.thumbnailObserver || state.visibleThumbnails.has(bestTask.index) || bestTask.index === state.pageIndex)) {
						const prevPage = thumb._page;
						const nextPage = pageView.getThumbnailPage(bestTask.index, state);
						if (hasPageVisual(nextPage)) {
							const thumbText = nextPage.bitmapMode ? (nextPage.bitmapBytes?.byteLength > 0 ? "__bitmap__" : "") : (nextPage.svg || "");
							if (thumbText) {
								pageView.setThumbnailContent(thumb, thumbText, bestTask.index, bestTask.openSeq, nextPage);
								if (prevPage && prevPage !== thumb._page) refreshedThumb = true;
							}
						}
					}
					bestTask.resolve(null);
				}
				if (refreshedThumb) pageView.releasePageResources(state);
				if (rt.thumbPresentQueue.size && !state.viewerFastScroll && !state.pagePresentQueue.size) {
					pageView.scheduleThumbPresentation();
				}
			});
		},

		queuePagePresentation(index, page, openSeq, flow = false) {
			const state = context.state;
			const inPage = state.pageCache.get(index) === page;
			const inThumb = state.thumbCache.get(index) === page;
			if (openSeq !== state.openSeq || (!inPage && !inThumb)) return Promise.resolve(null);
			const showThumbs = pageView.thumbnailsVisible();
			let thumbQueued = null;
			if (showThumbs && !state.viewerFastScroll) {
				const thumb = thumbPaper(state.thumbnailWindow?.nodes.get(index));
				const thumbKey = pageView.thumbRenderKey(index, openSeq);
				if (thumb && thumb.dataset.renderKey !== thumbKey && (!state.thumbnailObserver || state.visibleThumbnails.has(index) || index === state.pageIndex)) {
					thumbQueued = pageView.queueThumbPresentation(index, openSeq);
				}
			}
			let shell = flow && inPage ? pageView.pageShell(index) : null;
			if (shell?.classList.contains("rendered") || state.pageObserver && !state.visiblePages.has(index) && index !== state.pageIndex) shell = null;
			if (!shell) return thumbQueued || Promise.resolve(null);
			const queue = state.pagePresentQueue, current = queue.get(index);
			if (current?.page === page) {
				current.shell = shell;
				current.preview = false;
				return current.promise;
			}
			current?.resolve(null);
			let resolve, reject;
			const promise = new Promise((done, fail) => { resolve = done; reject = fail; });
			queue.set(index, { index, page, openSeq, shell, view: true, preview: false, resolve, reject, promise });
			pageView.schedulePagePresentation();
			return promise;
		},

		schedulePagePresentation() {
			const tab = context.documentTab(), state = tab.state, rt = getRuntimeState(state), openSeq = state.openSeq, loadSeq = state.pageLoadSeq;
			if (state.pagePresentFrame || !state.pagePresentQueue.size || rt.interactionYieldFrames > 0) return;
			state.pagePresentFrame = requestAnimationFrame(() => {
				state.pagePresentFrame = 0;
				if (context.activeTab !== tab || openSeq !== state.openSeq || loadSeq !== state.pageLoadSeq || rt.interactionYieldFrames > 0) return;
				const started = performance.now();
				const twoPage = state.pageLayout > 1;
				let newParsedMounted = 0;
				let frameNodes = 0;
				let mountedAny = 0;
				let pairedRow = -1;
				do {
					const sorted = [...state.pagePresentQueue.values()].sort(pageView.comparePageRenderTask);
					let picked = null;
					const evaluate = candidate => {
						const detachedEntry = state.detachedPages.get(candidate.index);
						const detachedHit = isDetachedPageValid(state, detachedEntry, candidate.page, candidate.openSeq);
						const estNodes = detachedHit
							? (detachedEntry.nodeCount || candidate.page.domNodes || (candidate.page.domNodes = estimateSVGNodes(candidate.page.svg)))
							: (candidate.page.domNodes || (candidate.page.domNodes = estimateSVGNodes(candidate.page.svg)));
						const isPairedMate = twoPage && pairedRow >= 0 && Math.floor(candidate.index / 2) === pairedRow;
						if (!detachedHit && newParsedMounted >= (isPairedMate ? 2 : 1)) return null;
						if (mountedAny > 0 && frameNodes + estNodes > PRESENT_MAX_NODES_PER_FRAME) return null;
						return { task: candidate, detachedHit, estNodes };
					};
					if (twoPage && pairedRow >= 0) {
						for (let i = 0; i < sorted.length; i++) {
							if (Math.floor(sorted[i].index / 2) !== pairedRow) continue;
							const hit = evaluate(sorted[i]);
							if (hit) { picked = hit; break; }
						}
					}
					if (!picked) {
						for (let i = 0; i < sorted.length; i++) {
							const hit = evaluate(sorted[i]);
							if (hit) { picked = hit; break; }
						}
					}
					if (!picked) break;
					const { task, detachedHit, estNodes } = picked;
					state.pagePresentQueue.delete(task.index);
					try {
						const inPage = state.pageCache.get(task.index) === task.page;
						if (inPage && task.shell && pageView.pageShell(task.index) === task.shell && !task.shell.classList.contains("rendered")
							&& (!state.pageObserver || state.visiblePages.has(task.index) || rt.inViewportPages.has(task.index) || task.index === state.pageIndex)) {
							pageView.mountPageSVG(task.index, task.page, task.openSeq, false);
							mountedAny++;
							frameNodes += estNodes;
							if (!detachedHit) newParsedMounted++;
							if (twoPage && pairedRow < 0) pairedRow = Math.floor(task.index / 2);
						}
						task.resolve(null);
					} catch (err) { task.reject(err); }
				} while (state.pagePresentQueue.size && performance.now() - started < PRESENT_FRAME_BUDGET_MS && frameNodes < PRESENT_MAX_NODES_PER_FRAME);
				if (!state.pagePresentQueue.size && !state.editing && !state.viewerFastScroll && !state.viewerScrollTimer && performance.now() - started < PRESENT_FRAME_BUDGET_MS - 1.5) {
					const baseIdx = state.pageIndex;
					const candidates = state.pageLayout > 1
						? [baseIdx + 2, baseIdx + 3, baseIdx - 2, baseIdx - 1]
						: [baseIdx + 1, baseIdx + 2, baseIdx - 1];
					for (let i = 0; i < candidates.length && performance.now() - started < PRESENT_FRAME_BUDGET_MS - 1; i++) {
						const idx = candidates[i];
						if (idx < 0 || idx >= (state.doc?.pageCount || 0)) continue;
						const cached = state.pageCache.get(idx);
						if (!cached || cached.previewOnly || !cached.svg || cached._preParsed) continue;
						const shell = pageView.pageShell(idx);
						if (shell?.classList.contains("rendered")) continue;
						const est = cached.domNodes || (cached.domNodes = estimateSVGNodes(cached.svg));
						if (est > CHUNKED_SVG_NODE_THRESHOLD || frameNodes + est > PRESENT_MAX_NODES_PER_FRAME) continue;
						try {
							cached._preParsed = { openSeq, svg: pageView.parseSVG(cached.svg, `p${openSeq}-${idx}`, state.svgImages, cached) };
							frameNodes += est;
						} catch {
							cached._preParsed = null;
						}
					}
				}
				if (state.pagePresentQueue.size) pageView.schedulePagePresentation();
				else pageView.scheduleThumbPresentation();
			});
		},

		inViewportPages(state = context.state) {
			const rt = state ? stateRuntime.get(state) : null;
			return rt?.inViewportPages ? [...rt.inViewportPages] : [];
		},

		isPageInViewport(index, view = context.state.pageWindow) {
			if (!view || view.rowCount < 1) return index === context.state.pageIndex;
			const viewTop = view.logicalTop ?? 0;
			const viewHeight = view.viewportHeight || context.el.viewerPanel.clientHeight;
			const top = itemOffset(view, index);
			const bottom = top + itemHeight(view, index);
			return bottom > viewTop && top < viewTop + viewHeight;
		},

		syncPageSearchHighlights(index, surface) {
			const state = context.state;
			const rt = getRuntimeState(state);
			const hasMatch = Boolean(state.searchMatchMap?.get(index)?.length);
			if (!hasMatch) {
				delete surface.dataset.searchMarkPending;
				rt.searchHighlightQueue.delete(index);
				rt.hydratedSearchPages.delete(index);
				if (surface.dataset.hasSearchMark === "1") {
					context.renderSearchHighlights(index);
				}
				return;
			}
			const inView = index === state.pageIndex || rt.inViewportPages.has(index) || pageView.isPageInViewport(index);
			if (!inView || state.viewerFastScroll) {
				surface.dataset.searchMarkPending = "1";
				return;
			}
			delete surface.dataset.searchMarkPending;
			rt.searchHighlightQueue.delete(index);
			context.renderSearchHighlights(index);
			rt.hydratedSearchPages.delete(index);
			rt.hydratedSearchPages.add(index);
			if (rt.hydratedSearchPages.size > SEARCH_HIGHLIGHT_ACTIVE_LIMIT) trimSearchHighlights(state);
			const activeMatch = state.searchMatches?.[state.searchIndex];
			if (!state.editing && activeMatch?.page === index) {
				const shell = pageView.pageShell(index);
				if (shell?.dataset.textPending === "1") pageView.enqueueTextHydrate(index, { priority: 4 });
			}
		},

		mountPageSVG(index, page, openSeq = context.state.openSeq, textLayer = null, options = {}) {
			if (openSeq !== context.state.openSeq) {
				return;
			}
			const shell = pageView.pageShell(index);
			if (!shell) {
				return;
			}
			const state = context.state;
			cancelChunkedSVGMount(state, index);
			const surface = shellSurface(shell);
			cancelPendingRasterFrame(surface);
			surface._rasterSeq = (surface._rasterSeq || 0) + 1;
			const detached = state.detachedPages.get(index);
			if (!options.upgrade && isDetachedPageValid(state, detached, page, openSeq)) {
				state.detachedPages.delete(index);
				context.clearSurfaceOverlays(surface, false);
				releaseFragmentCanvas(surface);
				surface.replaceChildren(detached.fragment);
				surface._page = page;
				if (state.editing) {
					shell.dataset.textPending = "1";
					delete surface.dataset.textHash;
					getRuntimeState(state).hydratedTextPages.delete(index);
					if (state.editorInfo && pageView.displayMode() === "svg") {
						context.mountEditorObjects(index, page, surface);
					}
				} else {
					const hasLayer = Boolean(surface.querySelector(":scope > .text-layer"));
					if (detached.textPending || page.textDeferred || !hasLayer) {
						if (textLayer instanceof Node) {
							delete shell.dataset.textPending;
							const art = surfaceArtwork(surface);
							if (art?.nextSibling) surface.insertBefore(textLayer, art.nextSibling);
							else surface.append(textLayer);
							if (page.textHash) surface.dataset.textHash = page.textHash;
							markTextLayerHydrated(state, index);
						} else {
							shell.dataset.textPending = "1";
						}
					} else {
						delete shell.dataset.textPending;
						markTextLayerHydrated(state, index);
					}
				}
				if (!page.annotationsDeferred && page.annotations?.length) {
					context.mountAnnotationNotes(index, surface, page.annotations);
					if (page.annotationsHash) surface.dataset.annotationsHash = page.annotationsHash;
				}
				clearFlowPageError(shell, index);
				shell.classList.add("rendered");
				pageView.syncPageSearchHighlights(index, surface);
				const info = pageView.pageInfo(index);
				if (info && shell._layoutKey !== pageView.shellLayoutKey(info)) pageView.layoutPageShell(shell, info);
				else pageView.syncSurfaceOverlayScale(surface);
				pageView.snapPageHairlines(surface);
				return;
			}
			if (detached) releaseDetachedPage(state.detachedPages, index);
			if (page?.bitmapMode && (page.bitmap || page.bitmapBytes?.byteLength > 0)) {
				const finishBitmapMount = (canvas, decoded, isUpdate) => {
					paintCanvasBitmap(canvas, decoded, page);
					if (!isUpdate) {
						context.clearSurfaceOverlays(surface, false);
						for (const oldCanvas of surface.querySelectorAll(".ofd-canvas")) {
							if (oldCanvas !== canvas) recyclePooledCanvas(oldCanvas);
						}
						surface.replaceChildren(canvas);
					} else {
						const cur = surfaceArtwork(surface);
						if (cur && cur !== canvas) {
							cur.replaceWith(canvas);
							if (cur.tagName === "CANVAS") recyclePooledCanvas(cur);
						} else if (!canvas.isConnected || canvas.parentNode !== surface) {
							surface.prepend(canvas);
						}
					}
					surface._page = page;
					clearFlowPageError(shell, index);
					if (!isUpdate) {
						if (textLayer instanceof Node && !state.editing && !page.textDeferred) {
							delete shell.dataset.textPending;
							surface.append(textLayer);
							if (page.textHash) surface.dataset.textHash = page.textHash;
							else delete surface.dataset.textHash;
							markTextLayerHydrated(state, index);
						} else {
							shell.dataset.textPending = "1";
							delete surface.dataset.textHash;
							getRuntimeState(state).hydratedTextPages.delete(index);
						}
						if (!page.annotationsDeferred && page.annotations?.length) {
							context.mountAnnotationNotes(index, surface, page.annotations);
							if (page.annotationsHash) surface.dataset.annotationsHash = page.annotationsHash;
							else delete surface.dataset.annotationsHash;
						} else {
							delete surface.dataset.annotationsHash;
						}
						if (page.links?.length) context.mountPageLinks(page, surface);
						if (page.linksHash) surface.dataset.linksHash = page.linksHash;
						else delete surface.dataset.linksHash;
						shell.classList.add("rendered");
						pageView.syncPageSearchHighlights(index, surface);
						const info = pageView.pageInfo(index);
						if (info && shell._layoutKey !== pageView.shellLayoutKey(info)) pageView.layoutPageShell(shell, info);
						else pageView.syncSurfaceOverlayScale(surface);
					} else if (options.patch || !options.upgrade) {
						const existingText = surface.querySelector(":scope > .text-layer");
						const hadTextLayer = Boolean(existingText);
						if (existingText && (!page.textHash || surface.dataset.textHash !== page.textHash)) {
							existingText.remove();
							delete surface.dataset.textHash;
							shell.dataset.textPending = "1";
							getRuntimeState(state).hydratedTextPages.delete(index);
						} else if (!existingText) {
							shell.dataset.textPending = "1";
							delete surface.dataset.textHash;
							getRuntimeState(state).hydratedTextPages.delete(index);
						}
						if (hadTextLayer && !state.editing && shell.dataset.textPending === "1" && pageView.isPageInViewport(index)) {
							pageView.enqueueTextHydrate(index);
						}
						if (!page.annotationsDeferred && (!page.annotationsHash || surface.dataset.annotationsHash !== page.annotationsHash)) {
							context.mountAnnotationNotes(index, surface, page.annotations);
							if (page.annotationsHash) surface.dataset.annotationsHash = page.annotationsHash;
						}
						if (!page.linksHash || surface.dataset.linksHash !== page.linksHash) {
							for (const link of surface.querySelectorAll(":scope > .page-link")) link.remove();
							if (page.links?.length) context.mountPageLinks(page, surface);
							if (page.linksHash) surface.dataset.linksHash = page.linksHash;
						}
						pageView.syncPageSearchHighlights(index, surface);
						const info = pageView.pageInfo(index);
						if (info && shell._layoutKey !== pageView.shellLayoutKey(info)) pageView.layoutPageShell(shell, info);
						else pageView.syncSurfaceOverlayScale(surface);
					}
				};
				const hasRenderedArt = shell.classList.contains("rendered") && Boolean(surfaceArtwork(surface));
				if (page.bitmap && page.bitmap.width > 0 && page.bitmap.height > 0) {
					const bmp = page.bitmap;
					page.bitmap = null;
					const decoded = { bitmap: bmp };
					const targetCanvas = acquirePooledCanvas(bmp.width, bmp.height);
					if (hasRenderedArt) {
						cancelPendingRasterFrame(surface);
						const seq = surface._rasterSeq;
						const dispose = () => {
							disposeDecodedBitmap(decoded);
							recyclePooledCanvas(targetCanvas);
						};
						surface._rasterPendingDispose = dispose;
						surface._rasterFrame = requestAnimationFrame(() => {
							surface._rasterFrame = 0;
							if (surface._rasterPendingDispose === dispose) surface._rasterPendingDispose = null;
							if (surface._rasterSeq !== seq || openSeq !== context.state.openSeq || !shell.isConnected) {
								dispose();
								return;
							}
							finishBitmapMount(targetCanvas, decoded, shell.classList.contains("rendered") && Boolean(surfaceArtwork(surface)));
						});
					} else {
						finishBitmapMount(targetCanvas, decoded, false);
					}
					return;
				}
				const seq = surface._rasterSeq;
				decodePageBitmap(page).then(decoded => {
					if (!decoded) return;
					if (surface._rasterSeq !== seq || openSeq !== context.state.openSeq || !shell.isConnected) {
						disposeDecodedBitmap(decoded);
						return;
					}
					const src = decoded.bitmap || decoded.image;
					const w = Math.max(1, src?.width || src?.naturalWidth || page.bitmapWidth || 1);
					const h = Math.max(1, src?.height || src?.naturalHeight || page.bitmapHeight || 1);
					const offscreenCanvas = acquirePooledCanvas(w, h);
					paintCanvasBitmap(offscreenCanvas, decoded, page);
					cancelPendingRasterFrame(surface);
					const dispose = () => recyclePooledCanvas(offscreenCanvas);
					surface._rasterPendingDispose = dispose;
					surface._rasterFrame = requestAnimationFrame(() => {
						surface._rasterFrame = 0;
						if (surface._rasterPendingDispose === dispose) surface._rasterPendingDispose = null;
						if (surface._rasterSeq !== seq || openSeq !== context.state.openSeq || !shell.isConnected) {
							dispose();
							return;
						}
						const reuse = shell.classList.contains("rendered") && Boolean(surfaceArtwork(surface));
						finishBitmapMount(offscreenCanvas, null, reuse);
					});
				}).catch(() => {});
				return;
			}
			const existingSvg = (options.patch || options.upgrade) && pageView.displayMode() === "svg" && (options.upgrade && !options.patch || !surface.classList.contains("cropping"))
				? surface.querySelector(":scope > .ofd-svg") : null;
			const syncImages = options.syncImages !== undefined ? Boolean(options.syncImages) : Boolean(existingSvg?._syncImages);
			const estNodes = page.domNodes || (page.domNodes = estimateSVGNodes(page.svg));
			let svg = null;
			let deferredMarkup = null;
			let deferredWrapperDepth = 0;
			if (page._preParsed) {
				if (!state.editing && !options.upgrade && !options.patch && !syncImages && page._preParsed.openSeq === openSeq && page._preParsed.svg) {
					svg = page._preParsed.svg;
				}
				page._preParsed = null;
			}
			if (!svg && !state.editing && !options.upgrade && !options.patch && !syncImages && estNodes > CHUNKED_SVG_NODE_THRESHOLD && page?.trustedSvg === true && !page?.previewOnly) {
				const preparedMarkup = pageView.prepareSVGMarkup(page.svg, state.svgImages, page);
				if (page.svgPrefixSafe === true || allSVGIdsHavePrefix(preparedMarkup, `p${index}-`)) {
					const split = splitComplexSVGMarkup(preparedMarkup);
					if (split) {
						svg = pageView.parseSVG(split.firstMarkup, `p${openSeq}-${index}`, state.svgImages, page, { prepared: true });
						deferredMarkup = split.restChunks;
						deferredWrapperDepth = split.wrapperDepth || 0;
					}
				}
			}
			if (!svg) {
				svg = pageView.parseSVG(page.svg, `p${openSeq}-${index}`, state.svgImages, page, syncImages ? { syncImages: true } : null);
			}
			if (syncImages) svg._syncImages = true;
			svg.classList.add("ofd-svg");
			if ((options.patch || options.upgrade || page.raster) && shell.classList.contains("rendered") && pageView.displayMode() === "raster") {
				const existingRaster = surfaceArtwork(surface);
				if (existingRaster) {
					const applyRaster = () => {
						surface._rasterFrame = 0;
						if (openSeq !== context.state.openSeq || !shell.isConnected) return;
						const cur = surfaceArtwork(surface);
						if (cur) {
							cur.replaceWith(svg);
							if (cur.tagName === "CANVAS") recyclePooledCanvas(cur);
						} else {
							surface.prepend(svg);
						}
						surface._page = page;
						clearFlowPageError(shell, index);
						if (options.patch || !options.upgrade) {
							const existingText = surface.querySelector(":scope > .text-layer");
							const hadTextLayer = Boolean(existingText);
							if (existingText && (!page.textHash || surface.dataset.textHash !== page.textHash)) {
								existingText.remove();
								delete surface.dataset.textHash;
								shell.dataset.textPending = "1";
								getRuntimeState(state).hydratedTextPages.delete(index);
							} else if (!existingText) {
								shell.dataset.textPending = "1";
								delete surface.dataset.textHash;
								getRuntimeState(state).hydratedTextPages.delete(index);
							}
							if (hadTextLayer && !state.editing && shell.dataset.textPending === "1" && pageView.isPageInViewport(index)) {
								pageView.enqueueTextHydrate(index);
							}
							if (!page.annotationsDeferred && (!page.annotationsHash || surface.dataset.annotationsHash !== page.annotationsHash)) {
								context.mountAnnotationNotes(index, surface, page.annotations);
								if (page.annotationsHash) surface.dataset.annotationsHash = page.annotationsHash;
							}
							if (!page.linksHash || surface.dataset.linksHash !== page.linksHash) {
								for (const link of surface.querySelectorAll(":scope > .page-link")) link.remove();
								if (page.links?.length) context.mountPageLinks(page, surface);
								if (page.linksHash) surface.dataset.linksHash = page.linksHash;
							}
							pageView.syncPageSearchHighlights(index, surface);
							const info = pageView.pageInfo(index);
							if (info && shell._layoutKey !== pageView.shellLayoutKey(info)) pageView.layoutPageShell(shell, info);
						}
					};
					const imgNode = svg.querySelector("image");
					const href = imgNode?.getAttribute("href") || imgNode?.getAttributeNS("http://www.w3.org/1999/xlink", "href") || "";
					if (href) {
						const seq = (surface._rasterSeq = (surface._rasterSeq || 0) + 1);
						const pre = new Image();
						pre.src = href;
						pre.decode().catch(() => {}).then(() => {
							if (surface._rasterSeq !== seq || openSeq !== context.state.openSeq || !shell.isConnected) return;
							cancelPendingRasterFrame(surface);
							surface._rasterFrame = requestAnimationFrame(() => {
								surface._rasterFrame = 0;
								if (surface._rasterSeq === seq) applyRaster();
							});
						});
					} else {
						applyRaster();
					}
					return;
				}
			}
			if (existingSvg && shell.classList.contains("rendered")) {
				if (options.upgrade && !options.patch && surface.classList.contains("cropping")) {
					if (context.canvasEditor?.crop?.item?.index === index) {
						context.canvasEditor.crop.original = svg;
					} else {
						existingSvg.replaceWith(svg);
						context.canvasEditor?.rebindArtwork?.(index, surface);
						pageView.snapPageHairlines(surface);
					}
					surface._page = page;
					clearFlowPageError(shell, index);
					return;
				}
				const editing = state.editing ? context.canvasEditor.input : null;
				let hiddenTextKeys = null;
				if (editing && !editing.saving && editing.item.index === index) {
					hiddenTextKeys = new Set();
					const addHidden = target => {
						if (!target) return;
						const key = target.artwork ? svgNodeKey(target.artwork) : (target.id ? (target.parent ? `c:${target.id}` : `o:${target.id}`) : "");
						if (key) hiddenTextKeys.add(key);
					};
					addHidden(editing.item);
					for (const member of editing.hiddenMembers || []) addHidden(member);
				}
				const mountedSvg = patchSVGInPlace(existingSvg, svg, hiddenTextKeys, options.dirtyObjectIds || null);
				if (editing && !editing.saving && editing.item.index === index) {
					const rebindInput = target => {
						if (!target?.id) return;
						const selector = target.parent ? `[data-ofd-child="${CSS.escape(target.id)}"]` : `[data-ofd-object="${CSS.escape(target.id)}"]`;
						const matched = mountedSvg.querySelector(selector);
						if (matched) target.artwork = matched;
					};
					rebindInput(editing.item);
					for (const member of editing.hiddenMembers || []) rebindInput(member);
				}
				surface._page = page;
				clearFlowPageError(shell, index);
				const existingText = surface.querySelector(":scope > .text-layer");
				const hadTextLayer = Boolean(existingText);
				if (existingText && (!page.textHash || surface.dataset.textHash !== page.textHash)) {
					existingText.remove();
					delete surface.dataset.textHash;
					shell.dataset.textPending = "1";
					getRuntimeState(state).hydratedTextPages.delete(index);
				} else if (!existingText) {
					shell.dataset.textPending = "1";
					delete surface.dataset.textHash;
					getRuntimeState(state).hydratedTextPages.delete(index);
				}
				if (hadTextLayer && !state.editing && shell.dataset.textPending === "1" && pageView.isPageInViewport(index)) {
					pageView.enqueueTextHydrate(index);
				}
				if (state.editing && state.editorInfo && pageView.displayMode() === "svg") {
					if (!options.patch && context.canvasEditor.drag?.item?.index === index) {
						context.canvasEditor.rebindArtwork(index, surface);
					} else {
						context.mountEditorObjects(index, page, surface);
					}
				}
				if (!page.annotationsDeferred && (!page.annotationsHash || surface.dataset.annotationsHash !== page.annotationsHash)) {
					context.mountAnnotationNotes(index, surface, page.annotations);
					if (page.annotationsHash) surface.dataset.annotationsHash = page.annotationsHash;
				}
				if (!page.linksHash || surface.dataset.linksHash !== page.linksHash) {
					for (const link of surface.querySelectorAll(":scope > .page-link")) link.remove();
					if (page.links?.length) context.mountPageLinks(page, surface);
					if (page.linksHash) surface.dataset.linksHash = page.linksHash;
				}
				pageView.syncPageSearchHighlights(index, surface);
				const info = pageView.pageInfo(index);
				if (info && shell._layoutKey !== pageView.shellLayoutKey(info)) pageView.layoutPageShell(shell, info);
				pageView.snapPageHairlines(surface);
				return;
			}
			const commitVectorSVG = readySvg => {
				if (openSeq !== context.state.openSeq || !shell.isConnected || pageView.pageShell(index) !== shell) return;
				const info = pageView.pageInfo(index);
				if (info && shell._layoutKey !== pageView.shellLayoutKey(info)) {
					pageView.layoutPageShell(shell, info);
				} else {
					pageView.syncSurfaceOverlayScale(surface);
				}
				const rt = getRuntimeState(state);
				if (!rt?.zoomSession && pageView.displayMode() === "svg") {
					snapSVGHairlines(readySvg, window.devicePixelRatio || 1, {
						widthPx: surface._pageWidthPx,
						heightPx: surface._pageHeightPx,
						viewWidthPx: surface._viewWidthPx,
						viewHeightPx: surface._viewHeightPx,
						scale: surface._scale,
						rotation: surface._rotation,
					});
				}
				const curArt = shell.classList.contains("rendered") ? surfaceArtwork(surface) : null;
				const isAtomicSwap = Boolean(curArt && curArt !== readySvg);
				const performSwap = () => {
					if (openSeq !== context.state.openSeq || !shell.isConnected || pageView.pageShell(index) !== shell) return;
					if (isAtomicSwap) {
						const liveArt = surfaceArtwork(surface);
						if (liveArt && liveArt !== readySvg) {
							liveArt.replaceWith(readySvg);
							if (liveArt.tagName === "CANVAS") recyclePooledCanvas(liveArt);
						} else if (!readySvg.isConnected || readySvg.parentNode !== surface) {
							surface.prepend(readySvg);
						}
						surface._page = page;
						if (!rt?.zoomSession && pageView.displayMode() === "svg" && !readySvg._hairlineSnapKey) {
							pageView.snapPageHairlines(surface);
						}
						const existingText = surface.querySelector(":scope > .text-layer");
						const hadTextLayer = Boolean(existingText);
						if (state.editing) {
							if (existingText) existingText.remove();
							delete surface.dataset.textHash;
							shell.dataset.textPending = "1";
							rt.hydratedTextPages.delete(index);
						} else if (existingText && (!page.textHash || surface.dataset.textHash !== page.textHash)) {
							existingText.remove();
							delete surface.dataset.textHash;
							shell.dataset.textPending = "1";
							rt.hydratedTextPages.delete(index);
						} else if (!existingText) {
							if (textLayer instanceof Node && !page.textDeferred) {
								delete shell.dataset.textPending;
								if (readySvg.nextSibling) surface.insertBefore(textLayer, readySvg.nextSibling);
								else surface.append(textLayer);
								if (page.textHash) surface.dataset.textHash = page.textHash;
								else delete surface.dataset.textHash;
								markTextLayerHydrated(state, index);
							} else {
								shell.dataset.textPending = "1";
								delete surface.dataset.textHash;
								rt.hydratedTextPages.delete(index);
							}
						}
						if (hadTextLayer && !state.editing && shell.dataset.textPending === "1" && pageView.isPageInViewport(index)) {
							pageView.enqueueTextHydrate(index);
						}
						if (state.editing && state.editorInfo && pageView.displayMode() === "svg") {
							context.mountEditorObjects(index, page, surface);
						}
						if (!page.annotationsDeferred && (!page.annotationsHash || surface.dataset.annotationsHash !== page.annotationsHash)) {
							context.mountAnnotationNotes(index, surface, page.annotations);
							if (page.annotationsHash) surface.dataset.annotationsHash = page.annotationsHash;
							else delete surface.dataset.annotationsHash;
						}
						if (!page.linksHash || surface.dataset.linksHash !== page.linksHash) {
							for (const link of surface.querySelectorAll(":scope > .page-link")) link.remove();
							if (page.links?.length) context.mountPageLinks(page, surface);
							if (page.linksHash) surface.dataset.linksHash = page.linksHash;
							else delete surface.dataset.linksHash;
						}
						clearFlowPageError(shell, index);
						pageView.syncPageSearchHighlights(index, surface);
						if (page.imageNames?.length) enqueueImageDecode(state, openSeq, page.imageNames);
						return;
					}
					const preservedInk = state.editing && context.canvasEditor.hasPageInk(index)
						? surface.querySelector(":scope > .edit-ink-preview") : null;
					context.clearSurfaceOverlays(surface, false);
					releaseFragmentCanvas(surface);
					surface.replaceChildren(readySvg);
					surface._page = page;
					if (!rt?.zoomSession && pageView.displayMode() === "svg" && !readySvg._hairlineSnapKey) {
						pageView.snapPageHairlines(surface);
					}
					if (preservedInk) surface.append(preservedInk);
					if (textLayer instanceof Node && !state.editing && !page.textDeferred) {
						delete shell.dataset.textPending;
						surface.append(textLayer);
						if (page.textHash) surface.dataset.textHash = page.textHash;
						else delete surface.dataset.textHash;
						markTextLayerHydrated(state, index);
					} else {
						shell.dataset.textPending = "1";
						delete surface.dataset.textHash;
						getRuntimeState(state).hydratedTextPages.delete(index);
					}
					if (state.editing && state.editorInfo && pageView.displayMode() === "svg") {
						context.mountEditorObjects(index, page, surface);
					}
					if (!page.annotationsDeferred && page.annotations?.length) {
						context.mountAnnotationNotes(index, surface, page.annotations);
						if (page.annotationsHash) surface.dataset.annotationsHash = page.annotationsHash;
						else delete surface.dataset.annotationsHash;
					} else {
						delete surface.dataset.annotationsHash;
					}
					if (page.links?.length) {
						context.mountPageLinks(page, surface);
					}
					if (page.linksHash) surface.dataset.linksHash = page.linksHash;
					else delete surface.dataset.linksHash;
					clearFlowPageError(shell, index);
					pageView.syncPageSearchHighlights(index, surface);
					const scanTargets = !syncImages && !shell.classList.contains("rendered")
						? findScanBackgroundImageTargets(readySvg, page, state.svgImages)
						: null;
					if (scanTargets) {
						const seq = (surface._rasterSeq = (surface._rasterSeq || 0) + 1);
						const decodeAll = Promise.allSettled(scanTargets.map(item => {
							const img = new Image();
							img.decoding = "async";
							img.src = item.url;
							return img.decode().then(() => {
								if (item.name && item.entry && state.svgImages.get(item.name) === item.entry) {
									item.entry.decoded = true;
									touchImageDecodeLRU(rt, item.name, item.entry.url, img);
									updateSvgImageDecodedBytes(state, item.name, item.entry, img);
								}
							}, () => {});
						}));
						Promise.race([decodeAll, new Promise(resolve => setTimeout(resolve, SCAN_BG_DECODE_TIMEOUT_MS))]).then(() => {
							if (surface._rasterSeq !== seq || openSeq !== context.state.openSeq || !shell.isConnected || surface._page !== page) return;
							shell.classList.add("rendered");
						});
					} else {
						shell.classList.add("rendered");
					}
					if (page.imageNames?.length) enqueueImageDecode(state, openSeq, page.imageNames);
				};
				if (isAtomicSwap && !syncImages) {
					const swapTargets = findScanBackgroundImageTargets(readySvg, page, state.svgImages);
					if (swapTargets) {
						const seq = (surface._rasterSeq = (surface._rasterSeq || 0) + 1);
						const decodeAll = Promise.allSettled(swapTargets.map(item => {
							const img = new Image();
							img.decoding = "async";
							img.src = item.url;
							return img.decode().then(() => {
								if (item.name && item.entry && state.svgImages.get(item.name) === item.entry) {
									item.entry.decoded = true;
									touchImageDecodeLRU(rt, item.name, item.entry.url, img);
									updateSvgImageDecodedBytes(state, item.name, item.entry, img);
								}
							}, () => {});
						}));
						Promise.race([decodeAll, new Promise(resolve => setTimeout(resolve, SCAN_BG_DECODE_TIMEOUT_MS))]).then(() => {
							if (surface._rasterSeq !== seq || openSeq !== context.state.openSeq || !shell.isConnected) return;
							cancelPendingRasterFrame(surface);
							surface._rasterFrame = requestAnimationFrame(() => {
								surface._rasterFrame = 0;
								if (surface._rasterSeq === seq) performSwap();
							});
						});
						return;
					}
				}
				performSwap();
			};
			if (deferredMarkup) {
				scheduleChunkedSVGMount(state, index, svg, shell, surface, page, deferredMarkup, true, deferredWrapperDepth, commitVectorSVG);
				return;
			}
			if (!state.editing && !options.upgrade && !options.patch && !syncImages && estNodes > CHUNKED_SVG_NODE_THRESHOLD && svg.childElementCount >= 3) {
				const topChildren = [...svg.children];
				let topContent = 0;
				for (let i = 0; i < topChildren.length; i++) {
					const tag = (topChildren[i].localName || topChildren[i].tagName || "").toLowerCase();
					if (!SVG_DEF_TAGS.has(tag)) topContent++;
				}
				if (topContent >= 2) {
					const pending = [];
					let keptNodes = 0;
					let keptAnyContent = false;
					for (let i = 0; i < topChildren.length; i++) {
						const child = topChildren[i];
						const tag = (child.localName || child.tagName || "").toLowerCase();
						if (SVG_DEF_TAGS.has(tag)) continue;
						const childWeight = child.childElementCount + 1;
						if (!keptAnyContent || keptNodes + childWeight <= CHUNKED_SVG_BATCH_NODES) {
							keptNodes += childWeight;
							keptAnyContent = true;
						} else {
							child.remove();
							pending.push(child);
						}
					}
					if (pending.length) {
						scheduleChunkedSVGMount(state, index, svg, shell, surface, page, pending, false, 0, commitVectorSVG);
						return;
					}
				}
			}
			commitVectorSVG(svg);
		},

		applyDirtyPatch(index, dirtyPatch, openSeq = context.state.openSeq, options = null) {
			const state = context.state;
			if (!state || openSeq !== state.openSeq || pageView.displayMode() !== "svg") return false;
			if (!dirtyPatch || typeof dirtyPatch !== "object" || !Array.isArray(dirtyPatch.objects) || !dirtyPatch.objects.length) return false;
			if (typeof dirtyPatch.page === "number" && dirtyPatch.page !== index) return false;
			const shell = pageView.pageShell(index);
			if (!shell || !shell.classList.contains("rendered")) return false;
			const surface = shellSurface(shell);
			if (!surface || surface.classList.contains("cropping")) return false;
			const svg = surface.querySelector(":scope > .ofd-svg");
			if (!svg) return false;
			const cachedPage = surface._page || state.pageCache.get(index) || null;
			const trusted = Boolean(dirtyPatch.trustedSvg || cachedPage?.trustedSvg);
			const prefix = `p${openSeq}-${index}`;
			const ownPrefix = `p${index}-`;
			const oldIndex = getSVGPatchIndex(svg);
			if (oldIndex.defsCount > 1) return false;
			if (oldIndex.defs && oldIndex.defs.childElementCount > 64) return false;
			const parseFragment = (fragmentMarkup, wrapTag = "") => {
				const prepared = fragmentMarkup.includes("ofdgo-image-")
					? pageView.prepareSVGMarkup(fragmentMarkup, state.svgImages, null)
					: fragmentMarkup;
				const template = getSVGParseTemplate();
				template.innerHTML = wrapTag
					? `<svg xmlns="http://www.w3.org/2000/svg"><${wrapTag}>${prepared}</${wrapTag}></svg>`
					: `<svg xmlns="http://www.w3.org/2000/svg">${prepared}</svg>`;
				const root = pageView.sanitizeSVG(template.content.firstElementChild, trusted || isSVGMarkupSafeFast(prepared));
				const adopted = document.adoptNode(root);
				template.content.replaceChildren();
				return adopted;
			};
			let needsPrefix = false;
			const ops = [];
			for (let i = 0; i < dirtyPatch.objects.length; i++) {
				const item = dirtyPatch.objects[i];
				const id = String(item?.id || "").trim();
				if (!id) return false;
				const existing = indexGetByIdList(oldIndex.byId, id);
				if (item.remove) {
					if (!existing?.length) continue;
					ops.push({ kind: "remove", id, existing: existing.slice() });
					continue;
				}
				if (!existing?.length) return false;
				if (typeof item.svg !== "string" || !item.svg.trim()) return false;
				const fragSvg = parseFragment(item.svg);
				const nextNodes = [...fragSvg.children];
				if (!nextNodes.length || existing.length !== nextNodes.length) return false;
				if (!needsPrefix && hasSVGIdOrLocalRef(item.svg) && !allSVGRefsHavePrefix(item.svg, ownPrefix)) {
					needsPrefix = true;
				}
				ops.push({ kind: "replace", id, existing: existing.slice(), nextNodes });
			}
			let patchDefsNode = null;
			const defsRaw = typeof dirtyPatch.defs === "string" ? dirtyPatch.defs : "";
			if (defsRaw.trim()) {
				const wrapped = defsRaw.trimStart().startsWith("<defs") ? parseFragment(defsRaw) : parseFragment(defsRaw, "defs");
				patchDefsNode = wrapped.querySelector(":scope > defs");
				if (patchDefsNode && !needsPrefix && hasSVGIdOrLocalRef(defsRaw) && !allSVGRefsHavePrefix(defsRaw, ownPrefix)) {
					needsPrefix = true;
				}
			}
			if (needsPrefix) {
				const patchBundle = document.createElementNS("http://www.w3.org/2000/svg", "svg");
				if (patchDefsNode) patchBundle.append(patchDefsNode);
				for (let i = 0; i < ops.length; i++) {
					if (ops[i].kind !== "replace") continue;
					for (let j = 0; j < ops[i].nextNodes.length; j++) patchBundle.append(ops[i].nextNodes[j]);
				}
				pageView.prefixSVGIds(patchBundle, prefix, oldIndex.defsById);
			}
			if (patchDefsNode) {
				let nextDefsCount = oldIndex.defs ? oldIndex.defs.childElementCount : 0;
				const seenNew = new Set();
				for (let d = patchDefsNode.firstElementChild; d; d = d.nextElementSibling) {
					const did = d.getAttribute("id");
					if (!did) {
						nextDefsCount++;
					} else if (!oldIndex.defsById.has(did) && !seenNew.has(did)) {
						seenNew.add(did);
						nextDefsCount++;
					}
				}
				if (nextDefsCount > 64) return false;
			}
			const hiddenStates = new Map();
			for (let i = 0; i < ops.length; i++) {
				const op = ops[i];
				if (op.kind !== "replace") continue;
				for (let j = 0; j < op.existing.length; j++) {
					const oldNode = op.existing[j];
					const selfEdit = oldNode.classList.contains("edit-text-source");
					const selfHF = oldNode.classList.contains("hf-editing-hidden");
					let childEdit = null;
					let childHF = null;
					if (oldNode.firstElementChild) {
						for (const sub of oldNode.querySelectorAll(".edit-text-source, .hf-editing-hidden")) {
							const key = svgNodeKey(sub);
							if (!key) continue;
							if (sub.classList.contains("edit-text-source")) (childEdit ||= new Set()).add(key);
							if (sub.classList.contains("hf-editing-hidden")) (childHF ||= new Set()).add(key);
						}
					}
					if (selfEdit || selfHF || childEdit || childHF) {
						hiddenStates.set(oldNode, { selfEdit, selfHF, childEdit, childHF });
					}
				}
			}
			const editing = state.editing ? context.canvasEditor.input : null;
			let preserveEditKeys = null;
			if (editing && !editing.saving && editing.item.index === index) {
				preserveEditKeys = new Set();
				const addHidden = target => {
					if (!target) return;
					const key = target.artwork ? svgNodeKey(target.artwork) : (target.id ? (target.parent ? `c:${target.id}` : `o:${target.id}`) : "");
					if (key) preserveEditKeys.add(key);
				};
				addHidden(editing.item);
				for (const member of editing.hiddenMembers || []) addHidden(member);
			}
			if (patchDefsNode) {
				if (oldIndex.defs) {
					for (const child of [...patchDefsNode.children]) {
						const did = child.getAttribute("id");
						const existingDef = did ? oldIndex.defsById.get(did) : null;
						if (existingDef) {
							if (getDefFingerprint(existingDef) !== getDefFingerprint(child)) {
								existingDef.replaceWith(child);
								oldIndex.defsById.set(did, child);
							}
						} else {
							oldIndex.defs.append(child);
							if (did) oldIndex.defsById.set(did, child);
						}
					}
				} else {
					svg.prepend(patchDefsNode);
					oldIndex.defs = patchDefsNode;
					oldIndex.defsCount = 1;
					for (let d = patchDefsNode.firstElementChild; d; d = d.nextElementSibling) {
						const did = d.getAttribute("id");
						if (did) oldIndex.defsById.set(did, d);
					}
				}
			}
			cleanSVGPreviewState(svg);
			const snapped = svg._snappedPaths;
			const artworkMap = svg._artworkMap || null;
			let needReindex = false;
			for (let i = 0; i < ops.length; i++) {
				const op = ops[i];
				if (op.kind === "remove") {
					for (let j = 0; j < op.existing.length; j++) {
						const oldNode = op.existing[j];
						if (snapped?.size) {
							snapped.delete(oldNode);
							if (oldNode.firstElementChild) {
								for (const path of oldNode.querySelectorAll("path")) snapped.delete(path);
							}
						}
						if (oldNode.firstElementChild?.querySelector?.("[data-ofd-object], [data-ofd-child]")) needReindex = true;
						oldNode.remove();
						indexReplaceNode(oldIndex.byId, op.id, oldNode, null);
						oldIndex.count = Math.max(0, oldIndex.count - 1);
						if (artworkMap?.get(op.id)?.node === oldNode) artworkMap.delete(op.id);
					}
				} else {
					for (let j = 0; j < op.existing.length; j++) {
						const oldNode = op.existing[j];
						const newNode = op.nextNodes[j];
						if (!oldNode.isConnected) continue;
						if (snapped?.size) {
							snapped.delete(oldNode);
							if (oldNode.firstElementChild) {
								for (const path of oldNode.querySelectorAll("path")) snapped.delete(path);
							}
						}
						const hiddenState = hiddenStates.get(oldNode);
						if (hiddenState) {
							if (hiddenState.selfEdit) newNode.classList.add("edit-text-source");
							if (hiddenState.selfHF) newNode.classList.add("hf-editing-hidden");
							if ((hiddenState.childEdit || hiddenState.childHF) && newNode.firstElementChild) {
								for (const sub of newNode.querySelectorAll("[data-ofd-object], [data-ofd-child]")) {
									const key = svgNodeKey(sub);
									if (!key) continue;
									if (hiddenState.childEdit?.has(key)) sub.classList.add("edit-text-source");
									if (hiddenState.childHF?.has(key)) sub.classList.add("hf-editing-hidden");
								}
							}
						}
						if (oldNode.firstElementChild?.querySelector?.("[data-ofd-object], [data-ofd-child]")
							|| newNode.firstElementChild?.querySelector?.("[data-ofd-object], [data-ofd-child]")) {
							needReindex = true;
						}
						oldNode.replaceWith(newNode);
						indexReplaceNode(oldIndex.byId, op.id, oldNode, newNode);
						if (artworkMap) {
							const artEntry = artworkMap.get(op.id);
							if (artEntry && artEntry.node === oldNode) artEntry.node = newNode;
						}
					}
				}
			}
			if (preserveEditKeys?.size) applyPreserveHidden(svg, preserveEditKeys);
			if (needReindex) {
				invalidateSVGPatchIndex(svg);
				svg._artworkMap = null;
			}
			svg._hairlineCandidates = null;
			svg._clipRectMap = null;
			svg._hairlineSnapKey = "";
			svg._hairlineQuickKey = "";
			if (cachedPage) {
				if (typeof options?.revision === "number") cachedPage.revision = options.revision;
				cachedPage._dirtyPatched = true;
			}
			if (state.editing && state.editorInfo && cachedPage) {
				context.canvasEditor?.rebindArtwork?.(index, surface);
			}
			pageView.syncPageSearchHighlights(index, surface);
			pageView.snapPageHairlines(surface);
			return true;
		},

		mountDetachedPage(index, page, openSeq = context.state.openSeq) {
			const state = context.state;
			if (openSeq !== state.openSeq || !page || page.previewOnly) return false;
			const detached = state.detachedPages.get(index);
			if (!isDetachedPageValid(state, detached, page, openSeq)) {
				if (detached) releaseDetachedPage(state.detachedPages, index);
				return false;
			}
			const shell = pageView.pageShell(index);
			if (!shell || shell.classList.contains("rendered")) return false;
			pageView.mountPageSVG(index, page, openSeq, false);
			return shell.classList.contains("rendered");
		},

		async predecodePageBitmaps(indices, openSeq = context.state.openSeq) {
			const state = context.state;
			if (!state || openSeq !== state.openSeq) return;
			const tasks = [];
			for (const index of new Set(indices || [])) {
				if (index < 0) continue;
				const page = state.pageCache.get(index);
				if (!page || page.previewOnly || !page.bitmapMode || page.bitmap || !page.bitmapBytes?.byteLength) continue;
				const detached = state.detachedPages.get(index);
				if (isDetachedPageValid(state, detached, page, openSeq)) continue;
				tasks.push(decodePageBitmap(page).then(decoded => {
					if (!decoded) return;
					if (openSeq !== context.state.openSeq || context.state.pageCache.get(index) !== page || page.bitmap) {
						disposeDecodedBitmap(decoded);
						return;
					}
					if (decoded.bitmap) {
						page.bitmap = decoded.bitmap;
					} else {
						disposeDecodedBitmap(decoded);
					}
				}).catch(() => {}));
			}
			if (tasks.length) await Promise.all(tasks);
		},

		hasValidCachedPage(index, state = context.state) {
			const cached = state?.pageCache?.get(index);
			if (!cached || cached.previewOnly || cached._dirtyPatched) return false;
			if (!state.editing || !state.editorInfo) return true;
			const revision = state.editorInfo?.revision ?? null;
			const svgEditNeedsIds = pageView.displayMode() === "svg";
			return Boolean(cached.hasEditorObjects && (!svgEditNeedsIds || cached.hasObjectIDs) && (cached.revision == null || cached.revision === revision));
		},

		mountCachedPages(openSeq, primaryIndex, pairIdx = -1, options = null) {
			const state = context.state;
			if (openSeq !== state.openSeq) return;
			for (const [index, cachedPage] of state.pageCache) {
				if (cachedPage.previewOnly) continue;
				if (index === primaryIndex || index === pairIdx || pageView.pageShell(index)) {
					pageView.mountPageSVG(index, cachedPage, openSeq, false, options || undefined);
				}
			}
		},

		async patchChangedPages(changedSet, targetPageIndex, openSeq, skipScroll = false, dirtyByPage = null, beforeMount = null) {
			const state = context.state;
			const pairIdx = state.pageLayout > 1 ? pageView.pairPageIndex(targetPageIndex) : -1;
			const viewerRect = context.el.viewerPanel.getBoundingClientRect();
			const visible = [];
			const offscreen = [];
			for (const idx of changedSet) {
				const shell = pageView.pageShell(idx);
				const shellBounds = shell?.classList.contains("rendered") ? shell.getBoundingClientRect() : null;
				const intersectsViewport = Boolean(shellBounds && shellBounds.bottom > viewerRect.top - 80 && shellBounds.top < viewerRect.bottom + 80);
				const inView = Boolean(shell && (idx === targetPageIndex || idx === pairIdx || state.visiblePages.has(idx) || pageView.isPageInViewport(idx) || intersectsViewport));
				if (inView) visible.push(idx);
				else offscreen.push({ idx, shell });
			}
			for (const idx of changedSet) {
				pageView.cancelPageTasks(idx);
				state.thumbCache.delete(idx);
			}
			for (let i = 0; i < offscreen.length; i++) {
				const { idx, shell } = offscreen[i];
				releaseDeferredPagePayloads(state.pageCache.get(idx));
				state.pageCache.delete(idx);
				releaseDetachedPage(state.detachedPages, idx);
				context.canvasEditor.detachPage(idx);
				if (shell) {
					const surface = shellSurface(shell);
					if (surface) {
						context.releaseMediaPlayers(surface);
						context.clearSurfaceOverlays(surface, false);
						releaseFragmentCanvas(surface);
						surface.replaceChildren();
						surface._page = null;
						delete surface.dataset.textHash;
						delete surface.dataset.annotationsHash;
						delete surface.dataset.linksHash;
					}
					delete shell.dataset.textPending;
					shell.classList.remove("rendered");
				}
			}
			try {
				if (visible.length) {
					const loaded = await Promise.all(visible.map(idx => pageView.loadPageData(idx, { openSeq, priority: 0, refresh: true }).then(page => [idx, page])));
					if (openSeq !== state.openSeq) return;
					if (loaded.length > 1) {
						await new Promise(resolve => requestAnimationFrame(() => {
							if (openSeq === state.openSeq) {
								beforeMount?.();
								for (const [idx, page] of loaded) {
									if (page) pageView.mountPageSVG(idx, page, openSeq, null, { patch: true, dirtyObjectIds: dirtyByPage?.get(idx) || null });
								}
							}
							resolve();
						}));
						if (openSeq !== state.openSeq) return;
					} else {
						beforeMount?.();
						for (const [idx, page] of loaded) {
							if (page) pageView.mountPageSVG(idx, page, openSeq, null, { patch: true, dirtyObjectIds: dirtyByPage?.get(idx) || null });
						}
					}
				} else {
					beforeMount?.();
				}
				if (!skipScroll && targetPageIndex >= 0 && !visible.includes(targetPageIndex)) {
					const pageCount = state.doc?.pageCount || 0;
					const targets = [targetPageIndex];
					if (pairIdx >= 0 && pairIdx !== targetPageIndex && pairIdx < pageCount) targets.push(pairIdx);
					const missing = targets.filter(idx => !pageView.hasValidCachedPage(idx, state));
					if (missing.length) {
						await Promise.all(missing.map(idx => pageView.loadPageData(idx, { openSeq, priority: idx === targetPageIndex ? 0 : 1 }).catch(() => null)));
						if (openSeq !== state.openSeq) return;
					}
					await pageView.predecodePageBitmaps(targets, openSeq);
					if (openSeq !== state.openSeq) return;
					if (pageView.hasValidCachedPage(targetPageIndex, state) && state.pageWindow) {
						pageView.setCurrentPage(targetPageIndex);
						pageView.scrollToPage(targetPageIndex);
						for (const idx of targets) {
							const cached = state.pageCache.get(idx);
							const shell = pageView.pageShell(idx);
							if (cached && !cached.previewOnly && shell && !shell.classList.contains("rendered")) {
								pageView.mountPageSVG(idx, cached, openSeq, false);
							}
						}
						pageView.queueNearbyPages(targetPageIndex, openSeq);
					} else {
						await pageView.renderPage(targetPageIndex, { openSeq, keepBusy: true, waitPair: true, fit: false });
					}
				}
			} finally {
				if (openSeq === state.openSeq && state.pageWindow) {
					for (const idx of changedSet) {
						const shell = state.pageWindow.nodes.get(idx);
						if (shell) pageView.observeFlowPage(shell);
					}
				}
			}
		},

		applyDeferredPageText(index, data, openSeq, loadSeq, tab) {
			const state = tab.state;
			if (!data || context.activeTab !== tab || openSeq !== state.openSeq || loadSeq !== state.pageLoadSeq) return null;
			const page = state.pageCache.get(index);
			if (!page) return null;
			const rawText = typeof data.text === "string" ? data.text : "";
			const rawAnn = typeof data.annotations === "string" ? data.annotations : "";
			const parsedText = typeof data.text === "string"
				? (data.text ? JSON.parse(data.text) : { runs: [] })
				: (data.text || { runs: [] });
			const parsedAnn = typeof data.annotations === "string"
				? (data.annotations ? JSON.parse(data.annotations) : [])
				: (Array.isArray(data.annotations) ? data.annotations : []);
			const hadAnnotationsDeferred = Boolean(page.annotationsDeferred);
			const hadAnnotations = Array.isArray(page.annotations) && page.annotations.length > 0;
			page.text = parsedText;
			page.annotations = parsedAnn;
			page.textHash = state.editing ? (rawText ? fastHash(rawText) : fastHash(JSON.stringify(parsedText))) : "";
			page.annotationsHash = state.editing ? (rawAnn ? fastHash(rawAnn) : fastHash(JSON.stringify(parsedAnn))) : "";
			page.serverTextDeferred = false;
			page.textDeferred = false;
			page.annotationsDeferred = false;
			const addedTextBytes = rawText.length * 2 + (rawText.length ? 0 : (parsedText.runs?.length || 0) * 128);
			const addedAnnBytes = (hadAnnotations ? 0 : rawAnn.length) * 2 + (hadAnnotations || rawAnn.length ? 0 : parsedAnn.length * 128);
			page.textBytes = addedTextBytes;
			const addedBytes = addedTextBytes + addedAnnBytes;
			if (addedBytes > 0) {
				page.cacheBytes = (page.cacheBytes || 0) + addedBytes;
				state.pageCache.adjustBytes(addedBytes);
			}
			const shell = pageView.pageShell(index);
			if (shell?.classList.contains("rendered") && !state.editing) {
				const surface = shellSurface(shell);
				if (surface && parsedAnn.length && (hadAnnotationsDeferred || !hadAnnotations || (page.annotationsHash && surface.dataset.annotationsHash !== page.annotationsHash))) {
					context.mountAnnotationNotes(index, surface, parsedAnn);
					if (page.annotationsHash) surface.dataset.annotationsHash = page.annotationsHash;
				}
			}
			return page;
		},

		fetchDeferredPageText(index, options = {}) {
			const tab = context.documentTab(), state = tab.state, rt = getRuntimeState(state);
			const openSeq = state.openSeq, loadSeq = state.pageLoadSeq;
			const page = state.pageCache.get(index);
			if (!page) return Promise.resolve(null);
			if (!page.textDeferred && !page.annotationsDeferred) return Promise.resolve(page);
			const priority = typeof options.priority === "number" ? options.priority : (options.immediate ? 1 : 6);
			const existing = rt.textInFlight.get(index);
			let previousResolve = null;
			if (existing && existing.openSeq === openSeq && existing.loadSeq === loadSeq) {
				if (existing.priority <= priority) return existing.promise;
				previousResolve = existing.resolve;
				existing.superseded = true;
				existing.controller.abort();
				rt.textInFlight.delete(index);
			} else if (existing) {
				existing.controller.abort();
				rt.textInFlight.delete(index);
			}
			const controller = new AbortController();
			let resolve;
			const promise = new Promise(done => { resolve = done; });
			const entry = { openSeq, loadSeq, priority, controller, resolve, promise, superseded: false };
			rt.textInFlight.set(index, entry);
			const load = () => {
				if (!page.serverTextDeferred && nativeHost && (page.textUrl || page.annotationsUrl)) {
					return nativeHost.loadDeferredPayloads(page, ["textUrl", "annotationsUrl"], controller.signal)
						.then(() => ({ text: page.text, annotations: page.annotations }));
				}
				if (page.annotationsUrl) {
					const staleUrl = page.annotationsUrl;
					delete page.annotationsUrl;
					if (staleUrl.startsWith("blob:")) URL.revokeObjectURL(staleUrl);
					else nativeHost?.notify("release", { payloadUrl: staleUrl });
				}
				return context.callPageText(index, { signal: controller.signal, priority });
			};
			Promise.resolve()
				.then(load)
				.then(data => {
					if (rt.textInFlight.get(index) === entry) rt.textInFlight.delete(index);
					if (entry.superseded) return;
					resolve(pageView.applyDeferredPageText(index, data, openSeq, loadSeq, tab));
				})
				.catch(() => {
					if (rt.textInFlight.get(index) === entry) rt.textInFlight.delete(index);
					if (entry.superseded) return;
					resolve(null);
				});
			if (previousResolve) promise.then(previousResolve);
			return promise;
		},

		enqueueTextHydrate(index, options = {}) {
			const state = context.state;
			if (!state.doc || state.editing) return;
			if (!options.immediate && state.viewerFastScroll) return;
			const shell = pageView.pageShell(index);
			if (!shell || !shell.classList.contains("rendered") || shell.dataset.textPending !== "1") return;
			const page = state.pageCache.get(index);
			if (!page) return;
			const rt = getRuntimeState(state);
			if (page.textDeferred) {
				const openSeq = state.openSeq, loadSeq = state.pageLoadSeq;
				pageView.fetchDeferredPageText(index, options).then(ready => {
					if (!ready || openSeq !== context.state.openSeq || loadSeq !== context.state.pageLoadSeq) return;
					if (!context.state.viewerFastScroll && !context.state.editing && pageView.isPageInViewport(index)) {
						pageView.enqueueTextHydrate(index, options.immediate ? { immediate: true } : undefined);
					}
				});
				return;
			}
			const existing = rt.textHydrateQueue.get(index);
			if (existing && existing.page === page && existing.openSeq === state.openSeq) {
				if (options.immediate) existing.immediate = true;
				pageView.scheduleTextHydrate();
				return;
			}
			rt.textHydrateQueue.set(index, { index, openSeq: state.openSeq, page, generator: null, immediate: Boolean(options.immediate) });
			pageView.scheduleTextHydrate();
		},

		scheduleTextHydrate() {
			const tab = context.documentTab(), state = tab.state, rt = getRuntimeState(state);
			const openSeq = state.openSeq, loadSeq = state.pageLoadSeq;
			if (rt.textHydrateFrame || !rt.textHydrateQueue.size || state.viewerFastScroll || state.editing || rt.interactionYieldFrames > 0) return;
			rt.textHydrateFrame = requestAnimationFrame(() => {
				rt.textHydrateFrame = 0;
				if (context.activeTab !== tab || openSeq !== state.openSeq || loadSeq !== state.pageLoadSeq) return;
				if (state.viewerFastScroll || state.editing || rt.interactionYieldFrames > 0) return;
				const deadline = performance.now() + TEXT_HYDRATE_FRAME_BUDGET;
				while (rt.textHydrateQueue.size && performance.now() < deadline) {
					if (state.viewerFastScroll || state.editing || rt.interactionYieldFrames > 0) return;
					let picked = null, bestScore = Infinity;
					for (const [idx, entry] of rt.textHydrateQueue) {
						const shell = pageView.pageShell(idx);
						if (!shell || !shell.classList.contains("rendered") || shell.dataset.textPending !== "1" || state.pageCache.get(idx) !== entry.page) {
							rt.textHydrateQueue.delete(idx);
							continue;
						}
						if (!entry.immediate && !pageView.isPageInViewport(idx)) {
							rt.textHydrateQueue.delete(idx);
							continue;
						}
						const score = (entry.immediate ? -1000 : 0) + Math.abs(idx - state.pageIndex);
						if (score < bestScore) { bestScore = score; picked = entry; }
					}
					if (!picked) break;
					const shell = pageView.pageShell(picked.index);
					const surface = shellSurface(shell);
					if (!surface || surface.querySelector(":scope > .text-layer")) {
						delete shell.dataset.textPending;
						rt.textHydrateQueue.delete(picked.index);
						continue;
					}
					picked.generator ||= pageView.createTextLayerParts(picked.page.text);
					let next;
					do {
						next = picked.generator.next();
					} while (!next.done && performance.now() < deadline && !state.viewerFastScroll);
					if (!next.done) break;
					const art = surfaceArtwork(surface);
					if (art?.nextSibling) surface.insertBefore(next.value, art.nextSibling);
					else surface.append(next.value);
					if (picked.page.textHash) surface.dataset.textHash = picked.page.textHash;
					delete shell.dataset.textPending;
					rt.textHydrateQueue.delete(picked.index);
					markTextLayerHydrated(state, picked.index);
					pageView.syncPageSearchHighlights(picked.index, surface);
				}
				if (rt.textHydrateQueue.size && !state.viewerFastScroll && !state.editing && rt.interactionYieldFrames <= 0) {
					pageView.scheduleTextHydrate();
				}
			});
		},

		async hydratePageText(index, options = {}) {
			const state = context.state;
			if (!state.doc || state.editing) return false;
			const openSeq = state.openSeq, loadSeq = state.pageLoadSeq;
			const page = state.pageCache.get(index);
			if (!page) return false;
			if (page.textDeferred) {
				const ready = await pageView.fetchDeferredPageText(index, { immediate: true, ...options });
				if (!ready || openSeq !== state.openSeq || loadSeq !== state.pageLoadSeq || state.editing) return false;
			}
			const shell = pageView.pageShell(index);
			if (!shell || !shell.classList.contains("rendered")) return false;
			if (shell.dataset.textPending !== "1") return true;
			if (options.sync !== false) return pageView.hydratePageTextLayer(index, shell);
			pageView.enqueueTextHydrate(index, { immediate: true });
			return true;
		},

		hydratePageTextLayer(index, shell = pageView.pageShell(index)) {
			const state = context.state;
			if (!state.doc || state.editing || !shell || shell.dataset.textPending !== "1") return false;
			const page = state.pageCache.get(index);
			if (!page) return false;
			if (page.textDeferred) {
				pageView.hydratePageText(index, { immediate: true, sync: true });
				return false;
			}
			const surface = shellSurface(shell);
			if (!surface || surface.querySelector(":scope > .text-layer")) {
				delete shell.dataset.textPending;
				return true;
			}
			const rt = getRuntimeState(state);
			const queued = rt.textHydrateQueue.get(index);
			let layer;
			if (queued?.generator && queued.page === page) {
				rt.textHydrateQueue.delete(index);
				let next;
				do { next = queued.generator.next(); } while (!next.done);
				layer = next.value;
			} else {
				rt.textHydrateQueue.delete(index);
				layer = pageView.createTextLayer(page.text);
			}
			const art = surfaceArtwork(surface);
			if (art?.nextSibling) surface.insertBefore(layer, art.nextSibling);
			else surface.append(layer);
			if (page.textHash) surface.dataset.textHash = page.textHash;
			delete shell.dataset.textPending;
			markTextLayerHydrated(state, index);
			pageView.syncPageSearchHighlights(index, surface);
			return true;
		},

		hydrateTargetTextLayer(event) {
			const state = context.state;
			if (!state.doc || state.editing || state.panMode || state.pan || state.viewerFastScroll) return;
			const rt = getRuntimeState(state);
			if (rt.scrollbarDrag) return;
			if (event.type === "pointermove" && !(event.buttons & 1)) {
				const shell = event.target?.closest?.(".page-shell") || null;
				const now = performance.now();
				const changedShell = shell !== rt.lastHoverShell;
				if (!changedShell && now - rt.lastHoverTime < HOVER_HYDRATE_THROTTLE) return;
				if (!changedShell && event.clientX === rt.lastHoverX && event.clientY === rt.lastHoverY) return;
				rt.lastHoverTime = now;
				rt.lastHoverX = event.clientX;
				rt.lastHoverY = event.clientY;
				rt.lastHoverShell = shell;
				if (!shell) return;
				const index = Number(shell.dataset.pageIndex);
				if (shell.dataset.textPending !== "1") {
					if (rt.hydratedTextPages.has(index)) markTextLayerHydrated(state, index);
					return;
				}
				pageView.enqueueTextHydrate(index, { priority: 4 });
				return;
			}
			const shell = event.target?.closest?.(".page-shell");
			if (!shell) return;
			const index = Number(shell.dataset.pageIndex);
			if (shell.dataset.textPending !== "1") {
				if (rt.hydratedTextPages.has(index)) markTextLayerHydrated(state, index);
				return;
			}
			pageView.hydratePageTextLayer(index, shell);
		},

		yieldForInteraction(frames = 2) {
			const tab = context.documentTab(), state = tab?.state;
			if (!state) return;
			const rt = getRuntimeState(state);
			rt.interactionYieldFrames = Math.max(rt.interactionYieldFrames || 0, Math.max(1, frames | 0));
			if (rt.interactionYieldFrame) return;
			const tick = () => {
				rt.interactionYieldFrame = 0;
				if (context.activeTab !== tab || state !== tab.state) {
					rt.interactionYieldFrames = 0;
					return;
				}
				if (--rt.interactionYieldFrames > 0) {
					rt.interactionYieldFrame = requestAnimationFrame(tick);
					return;
				}
				rt.interactionYieldFrames = 0;
				if (state.pagePresentQueue.size) pageView.schedulePagePresentation();
				else if (rt.thumbPresentQueue.size) pageView.scheduleThumbPresentation();
				if (rt.textHydrateQueue.size) pageView.scheduleTextHydrate();
				for (const task of rt.svgMountTasks.values()) {
					if (!task.frame && task.step) task.frame = requestAnimationFrame(task.step);
				}
			};
			rt.interactionYieldFrame = requestAnimationFrame(tick);
		},

		markFlowPageError(index, err) {
			const shell = pageView.pageShell(index);
			if (!shell) {
				return;
			}
			shell.classList.add("error");
			const placeholder = shellPlaceholder(shell);
			if (placeholder) {
				placeholder.textContent = String(err.message || err);
			}
		},

		queueNearbyPages(index, openSeq = context.state.openSeq) {
			const state = context.state;
			if (!state.doc || state.viewerFastScroll) return;
			const layout = state.pageLayout;
			const start = pageView.pageGroupStart(index);
			if (state.pagePrefetchIndex !== null && start !== state.pagePrefetchIndex) state.pagePrefetchDirection = Math.sign(start - state.pagePrefetchIndex);
			const direction = state.pagePrefetchDirection || 1;
			state.pagePrefetchIndex = start;
			let pageImageBytes = 0;
			for (const image of state.svgImages.values()) {
				if (!image.thumbOnly && !image.unreferencedGen) pageImageBytes += svgImageBytes(image);
			}
			const bytes = mapTotalBytes(state.pageCache) + pageImageBytes + mapTotalBytes(state.svgFonts);
			const budget = pageCacheBudget(pageView.displayMode() === "raster");
			const cost = Math.max(512 << 10, bytes / Math.max(1, state.pageCache.size));
			const pageCount = state.doc.pageCount || 0;
			const maxAheadRows = layout > 1 ? 3 : 4;
			const maxAheadPages = maxAheadRows * layout;
			const parallelism = nativeHost?.parallelism || context.wasmWorker?.parallelism || 1;
			const budgetPages = Math.max(0, Math.floor((budget - bytes) / cost));
			const aheadCount = Math.min(maxAheadPages, Math.max(layout, parallelism * layout), budgetPages);
			const isRendered = idx => {
				const shell = pageView.pageShell(idx);
				if (!shell?.classList.contains("rendered")) return false;
				if (!state.editing || !state.editorInfo) return true;
				const cached = state.pageCache.get(idx);
				return Boolean(cached?.hasEditorObjects && (pageView.displayMode() !== "svg" || cached.hasObjectIDs));
			};
			for (let i = start; i < Math.min(pageCount, start + layout); i += 1) {
				if (!isRendered(i)) pageView.renderFlowPage(i, { openSeq, priority: 1 });
			}
			for (let offset = 1; offset <= aheadCount; offset += 1) {
				const next = direction > 0 ? start + layout + offset - 1 : start - offset;
				if (next >= 0 && next < pageCount && !isRendered(next)) pageView.renderFlowPage(next, { openSeq, priority: offset <= layout ? 3 : 4 });
			}
			if (budgetPages > aheadCount) {
				for (let offset = 1; offset <= layout; offset += 1) {
					const back = direction > 0 ? start - offset : start + layout + offset - 1;
					if (back >= 0 && back < pageCount && !isRendered(back)) pageView.renderFlowPage(back, { openSeq, priority: 6 });
				}
			}
		},

		pageShell(index) {
			return context.state.pageWindow?.nodes.get(index) || null;
		},

		scrollToPage(index, options = {}) {
			const view = context.state.pageWindow;
			if (!view || view.rows.length === 0) return;
			const viewer = context.el.viewerPanel;
			ensureViewportMetrics(view);
			const rowIndex = pageView.pageRowIndex(view, index);
			const row = rowMetrics(view, rowIndex);
			const viewportHeight = view.viewportHeight || viewer.clientHeight;
			const viewportWidth = view.viewportWidth || viewer.clientWidth;
			const blockSpace = pageView.pageBlockSpace();
			const space = (context.state.fitMode === "height" || context.state.fitMode === "width") && !context.state.continuous
				? Math.max(blockSpace, (viewportHeight - row.height) / 2)
				: blockSpace;
			pageView.syncPageWindow(view, row.top - space);
			if (context.state.viewerScrollTimer) {
				clearTimeout(context.state.viewerScrollTimer);
				context.state.viewerScrollTimer = 0;
			}
			context.state.viewerFastScroll = false;
			pageView.resetScrollTracker(view);
			const scrollW = view.scrollWidth || viewer.scrollWidth;
			const maxLeft = Math.max(0, scrollW - viewportWidth);
			if (context.state.pageLayout > 1) {
				const inlineSpace = pageView.pageSpace();
				if (row.width <= viewportWidth - inlineSpace * 2 + 1) {
					viewer.scrollLeft = maxLeft / 2;
				} else {
					const hostLeft = Math.max(inlineSpace, (scrollW - view.hostWidth) / 2);
					const pageLeft = hostLeft + itemLeft(view, index);
					const pageWidth = itemWidth(view, index) || row.width;
					const pageRight = pageLeft + pageWidth;
					const visibleLeft = viewer.scrollLeft;
					const visibleRight = visibleLeft + viewportWidth;
					const overlap = Math.max(0, Math.min(visibleRight, pageRight) - Math.max(visibleLeft, pageLeft));
					if (!(options.preserveInline && overlap >= Math.min(pageWidth, viewportWidth) * 0.5)) {
						const targetLeft = pageLeft + pageWidth / 2 - viewportWidth / 2;
						viewer.scrollLeft = Math.max(0, Math.min(maxLeft, targetLeft));
					}
				}
			} else {
				viewer.scrollLeft = maxLeft / 2;
			}
			const nav = context.state.pageNavigation;
			if (!(nav && !nav.internal && nav.top === undefined && nav.openSeq === context.state.openSeq && nav.index === index)) {
				context.state.pageNavigation = { openSeq: context.state.openSeq, index, top: view.logicalTop, left: viewer.scrollLeft, internal: true };
			}
		},

		scrollToPageBox(index, box) {
			const view = context.state.pageWindow;
			const pageInfo = pageView.pageInfo(index);
			if (!view || view.rowCount < 1 || !pageInfo || !box) {
				pageView.scrollToPage(index);
				return false;
			}
			const pw = Math.max(1e-3, Number(pageInfo.width) || 210);
			const ph = Math.max(1e-3, Number(pageInfo.height) || 297);
			const bx = Number(box.X ?? box.x) || 0;
			const by = Number(box.Y ?? box.y) || 0;
			const bw = Math.max(0, Number(box.W ?? box.w ?? box.width) || 0);
			const bh = Math.max(0, Number(box.H ?? box.h ?? box.height) || 0);
			const cx = bx + bw / 2;
			const cy = by + bh / 2;
			const rot = ((context.state.rotation || 0) % 360 + 360) % 360;
			let rx, ry, rbw, rbh;
			if (rot === 90) {
				rx = 1 - cy / ph;
				ry = cx / pw;
				rbw = bh / ph;
				rbh = bw / pw;
			} else if (rot === 180) {
				rx = 1 - cx / pw;
				ry = 1 - cy / ph;
				rbw = bw / pw;
				rbh = bh / ph;
			} else if (rot === 270) {
				rx = cy / ph;
				ry = 1 - cx / pw;
				rbw = bh / ph;
				rbh = bw / pw;
			} else {
				rx = cx / pw;
				ry = cy / ph;
				rbw = bw / pw;
				rbh = bh / ph;
			}
			rx = Math.max(0, Math.min(1, rx));
			ry = Math.max(0, Math.min(1, ry));
			ensureViewportMetrics(view);
			const viewer = context.el.viewerPanel;
			const viewportHeight = view.viewportHeight || viewer.clientHeight;
			const viewportWidth = view.viewportWidth || viewer.clientWidth;
			const pageTop = itemOffset(view, index);
			const pageH = itemHeight(view, index);
			const targetTop = pageTop + pageH * ry - viewportHeight / 2;
			pageView.syncPageWindow(view, targetTop);
			if (context.state.viewerScrollTimer) {
				clearTimeout(context.state.viewerScrollTimer);
				context.state.viewerScrollTimer = 0;
			}
			context.state.viewerFastScroll = false;
			pageView.resetScrollTracker(view);
			const scrollW = view.scrollWidth || viewer.scrollWidth;
			const maxLeft = Math.max(0, scrollW - viewportWidth);
			const inlineSpace = view.pageSpace ?? pageView.pageSpace();
			const hostLeft = Math.max(inlineSpace, (scrollW - view.hostWidth) / 2);
			const pageW = itemWidth(view, index);
			const pageLeft = hostLeft + (view.columns > 1 ? itemLeft(view, index) : Math.max(0, (view.hostWidth - pageW) / 2));
			const boxHalfW = pageW * rbw / 2;
			const boxCenterX = pageLeft + pageW * rx;
			const boxLeft = boxCenterX - boxHalfW;
			const boxRight = boxCenterX + boxHalfW;
			const visibleLeft = viewer.scrollLeft;
			const visibleRight = visibleLeft + viewportWidth;
			if (boxLeft < visibleLeft || boxRight > visibleRight) {
				viewer.scrollLeft = Math.max(0, Math.min(maxLeft, boxCenterX - viewportWidth / 2));
			}
			const nav = context.state.pageNavigation;
			if (!(nav && !nav.internal && nav.top === undefined && nav.openSeq === context.state.openSeq && nav.index === index)) {
				context.state.pageNavigation = { openSeq: context.state.openSeq, index, top: view.logicalTop, left: viewer.scrollLeft, internal: true };
			}
			return true;
		},

		schedulePageSync() {
			const state = context.state;
			if (!state.doc) return;
			const view = state.pageWindow;
			if (view?.relativeScrollPending) armRelativeScrollTimer(view);
			if (state.scrollFrame) {
				return;
			}
			state.scrollFrame = requestAnimationFrame(() => {
				state.scrollFrame = 0;
				pageView.syncCurrentPageFromScroll();
			});
		},

		onViewerScrollSettled(openSeq = context.state.openSeq) {
			const state = context.state;
			if (!state.doc || openSeq !== state.openSeq) return;
			const wasFast = state.viewerFastScroll;
			state.viewerFastScroll = false;
			state.viewerLastScrollTime = 0;
			if (wasFast) {
				for (const index of state.visiblePages) {
					const shell = pageView.pageShell(index);
					if (shell && !shell.classList.contains("rendered")) {
						pageView.renderFlowPage(index, { openSeq, priority: 2 });
					}
				}
			}
			pageView.queueNearbyPages(state.pageIndex, openSeq);
			pageView.prunePageRenderQueue();
			pageView.scheduleTrimPageCache();
			evictOffscreenTextLayers(state);
			const rt = getRuntimeState(state);
			if (state.searchMatchMap?.size && state.pageWindow?.nodes.size) {
				let queuedSearch = false;
				for (const idx of rt.inViewportPages) {
					const shell = state.pageWindow.nodes.get(idx);
					const surface = shell ? shellSurface(shell) : null;
					if (surface?.dataset.searchMarkPending === "1" && state.searchMatchMap.get(idx)?.length) {
						rt.searchHighlightQueue.add(idx);
						queuedSearch = true;
					}
				}
				if (queuedSearch) scheduleSearchHighlights(state);
			}
			if (pageView.displayMode() === "raster") pageView.scheduleRasterClarityCheck();
			if (rt.thumbSettleTimer) {
				clearTimeout(rt.thumbSettleTimer);
				rt.thumbSettleTimer = 0;
			}
			if (pageView.thumbnailsVisible()) {
				const loadSeq = state.pageLoadSeq;
				rt.thumbSettleTimer = setTimeout(() => {
					rt.thumbSettleTimer = 0;
					if (openSeq !== context.state.openSeq || loadSeq !== context.state.pageLoadSeq || context.state.viewerFastScroll || context.state.viewerScrollTimer) return;
					pageView.revealThumbnail(context.state.pageIndex);
					const view = context.state.thumbnailWindow;
					if (view && !context.state.thumbFastScroll) {
						const curThumb = thumbPaper(view.nodes.get(context.state.pageIndex));
						if (curThumb && !curThumb.dataset.renderKey) pageView.renderThumbnail(context.state.pageIndex, openSeq);
						for (const index of context.state.visibleThumbnails) {
							const thumb = thumbPaper(view.nodes.get(index));
							if (thumb && !thumb.dataset.renderKey) pageView.renderThumbnail(index, openSeq);
						}
					}
					pageView.scheduleThumbPresentation();
				}, THUMB_AFTER_VIEWER_SETTLE_DELAY);
			}
			if (rt.sizeRelayoutPending && !rt.scrollbarDrag && !state.pageWindow?.relativeScroll) {
				scheduleSizeRelayout(state);
			}
			context.onViewerScrollSettled?.();
		},

		syncCurrentPageFromScroll() {
			const state = context.state;
			const rt = getRuntimeState(state);
			if (!state.doc || !state.pageWindow || state.openActionTask?.navigating) return;
			const viewer = context.el.viewerPanel;
			const view = state.pageWindow;
			const rawScrollTop = viewer.scrollTop;
			const rawScrollLeft = viewer.scrollLeft;
			if (view) {
				ensureViewportMetrics(view);
				pageView.windowInset(view);
			}
			const now = performance.now();
			const scrollTop = view ? pageView.pageWindowTop(view, rawScrollTop) : rawScrollTop;
			const rowHeight = view && view.rowCount > 0
				? (rowMetrics(view, pageView.pageRowIndex(view, state.pageIndex))?.height || view.uniform?.rowHeight || 800)
				: 800;
			const fastThreshold = Math.max(1.6, rowHeight * 2.5 / 1000);
			let decelerating = false;
			if (state.viewerLastScrollTime > 0) {
				const delta = scrollTop - state.viewerLastScrollTop;
				if (Math.abs(delta) > 0.5) {
					rt.scrollDirection = delta > 0 ? 1 : -1;
					state.pagePrefetchDirection = rt.scrollDirection;
				}
				const dt = Math.max(1, now - state.viewerLastScrollTime);
				const velocity = Math.abs(delta) / dt;
				if (velocity > fastThreshold) {
					state.viewerFastScroll = true;
					cancelTextHydration(rt);
					cancelThumbPresentation(rt);
				} else if (state.viewerFastScroll && velocity < fastThreshold * 0.45 && velocity < rt.lastScrollVelocity * 0.7) {
					decelerating = true;
				}
				rt.lastScrollVelocity = velocity;
			}
			state.viewerLastScrollTop = scrollTop;
			state.viewerLastScrollTime = now;
			if (state.revealThumbTimer) {
				clearTimeout(state.revealThumbTimer);
				state.revealThumbTimer = 0;
			}
			if (state.viewerFastScroll) cancelThumbPresentation(rt);
			if (state.viewerScrollTimer) clearTimeout(state.viewerScrollTimer);
			const openSeq = state.openSeq, loadSeq = state.pageLoadSeq;
			state.viewerScrollTimer = setTimeout(() => {
				state.viewerScrollTimer = 0;
				if (openSeq !== context.state.openSeq || loadSeq !== context.state.pageLoadSeq) return;
				pageView.onViewerScrollSettled(openSeq);
			}, SCROLL_SETTLE_DELAY);
			rt.syncingScroll = true;
			try {
				pageView.syncPageWindow(view, null, { scrollTop: rawScrollTop });
				const navigation = state.pageNavigation;
				const top = view ? view.logicalTop : rawScrollTop;
				if (navigation?.openSeq === state.openSeq && navigation.index === state.pageIndex
					&& (navigation.top === undefined || Math.abs(navigation.top - top) < 1 && Math.abs(navigation.left - rawScrollLeft) < 1)) return;
				state.pageNavigation = null;
				if (context.canvasEditor.input || context.canvasEditor.drag || context.canvasEditor.crop) return;
				const nextIndex = pageView.pageIndexFromView(view, top, rawScrollLeft);
				if (Number.isFinite(nextIndex) && nextIndex !== state.pageIndex) {
					pageView.setCurrentPage(nextIndex, { skipPrune: true });
					if (!state.viewerFastScroll) pageView.queueNearbyPages(nextIndex);
					if (pageView.pageHasOpenAction(nextIndex)) context.scheduleOpenActions();
				}
				if (decelerating) {
					const targetIdx = state.pageIndex;
					if (!state.pageCache.has(targetIdx)) pageView.loadPageData(targetIdx, { openSeq, priority: 1, view: true }).catch(() => {});
					const pairIdx = pageView.pairPageIndex(targetIdx);
					if (pairIdx >= 0 && !state.pageCache.has(pairIdx)) pageView.loadPageData(pairIdx, { openSeq, priority: 1, view: true }).catch(() => {});
				}
				pageView.prunePageRenderQueue();
			} finally {
				rt.syncingScroll = false;
			}
		},

		isPageProtectedFromPrune(index, preview, state = context.state) {
			const scrolling = Boolean(state.viewerFastScroll || state.viewerScrollTimer);
			if (preview) {
				if (state.viewerFastScroll || !pageView.thumbnailsVisible()) return false;
				if (index === state.pageIndex) return true;
				if (state.visibleThumbnails.has(index) || state.thumbnailWindow?.nodes.has(index)) return true;
				return false;
			}
			const rt = stateRuntime.get(state);
			const layout = state.pageLayout || 1;
			const start = pageView.pageGroupStart(state.pageIndex);
			const inCurrentGroup = index >= start && index < start + layout;
			const inViewport = rt?.inViewportPages?.size
				? rt.inViewportPages.has(index)
				: pageView.isPageInViewport(index, state.pageWindow);
			if (inCurrentGroup || inViewport) return true;
			const direction = rt?.scrollDirection || state.pagePrefetchDirection || 1;
			let vpMin = start, vpMax = start + layout - 1;
			if (rt?.inViewportPages?.size) {
				vpMin = Infinity;
				vpMax = -1;
				for (const idx of rt.inViewportPages) {
					if (idx < vpMin) vpMin = idx;
					if (idx > vpMax) vpMax = idx;
				}
			}
			if (scrolling) {
				if (direction > 0 ? index < vpMin : index > vpMax) return false;
				if (state.viewerFastScroll) return false;
				return direction > 0 ? index <= vpMax + layout : index >= vpMin - layout;
			}
			const minProtected = direction > 0 ? vpMin - layout : vpMin - layout * 2;
			const maxProtected = direction > 0 ? vpMax + layout * 2 : vpMax + layout;
			if (index >= minProtected && index <= maxProtected) return true;
			if (state.visiblePages.has(index) || state.pageWindow?.nodes.has(index)) return true;
			return false;
		},

		prunePageRenderQueue() {
			const state = context.state;
			state.pageRenderQueue = state.pageRenderQueue.filter(task => {
				if (!task.view || task.refresh || pageView.isPageProtectedFromPrune(task.index, task.preview, state)) return true;
				if (state.pageInFlight.get(task.key) === task) state.pageInFlight.delete(task.key);
				task.canceled = true;
				task.resolve(null);
				return false;
			});
			for (const task of [...state.pageInFlight.values()]) {
				if (!task.dispatched || !task.view || task.refresh) continue;
				if (pageView.isPageProtectedFromPrune(task.index, task.preview, state)) continue;
				pageView.cancelPageTask(task);
			}
			const rt = getRuntimeState(state);
			for (const [index, entry] of [...rt.textInFlight]) {
				if (pageView.isPageProtectedFromPrune(index, false, state)) continue;
				entry.controller.abort();
				rt.textInFlight.delete(index);
			}
		},

		pageIndexFromView(view = context.state.pageWindow, top = null, scrollLeft = null) {
			const count = context.state.doc?.pageCount || 0;
			if (!view || !count || view.rowCount < 1) {
				return context.state.pageIndex;
			}
			ensureViewportMetrics(view);
			const viewer = context.el.viewerPanel;
			const viewportHeight = view.viewportHeight || viewer.clientHeight;
			const viewportWidth = view.viewportWidth || viewer.clientWidth;
			const currentScrollLeft = scrollLeft ?? viewer.scrollLeft;
			const inset = pageView.windowInset(view);
			const activeTop = top ?? (view.logicalTop ?? pageView.pageWindowTop(view));
			const bottom = activeTop + viewportHeight;
			const atBottom = view.total + inset * 2 > viewportHeight + 1 && bottom >= view.total + inset - 1;
			let rowIndex = 0;
			if (atBottom) {
				const currentRowIndex = pageView.pageRowIndex(view, context.state.pageIndex);
				const currentRow = rowMetrics(view, currentRowIndex);
				if (currentRow && currentRow.top >= activeTop - 1 && currentRow.top + currentRow.height <= bottom + 1) {
					return context.state.pageIndex;
				}
				rowIndex = view.rowCount - 1;
			} else if (context.state.continuous) {
				if (activeTop <= 1) {
					rowIndex = 0;
				} else {
					const firstVisibleRow = pageView.virtualRowIndex(view, Math.max(0, activeTop));
					const firstRow = rowMetrics(view, firstVisibleRow);
					const adaptiveOffset = firstRow ? Math.min(viewportHeight * 0.3, Math.max(24, firstRow.height * 0.45)) : viewportHeight * 0.3;
					const focusY = Math.max(0, Math.min(view.total, activeTop + adaptiveOffset));
					rowIndex = pageView.virtualRowIndex(view, focusY);
					const lastVisibleRow = pageView.virtualRowIndex(view, Math.min(view.total, bottom));
					let bestRow = rowIndex;
					let bestVisible = 0;
					const focusRow = rowMetrics(view, rowIndex);
					if (focusRow) {
						bestVisible = Math.max(0, Math.min(bottom, focusRow.top + focusRow.height) - Math.max(activeTop, focusRow.top));
					}
					for (let r = firstVisibleRow; r <= lastVisibleRow; r++) {
						const candidate = rowMetrics(view, r);
						const vis = Math.max(0, Math.min(bottom, candidate.top + candidate.height) - Math.max(activeTop, candidate.top));
						if (vis > viewportHeight * 0.5 && vis > bestVisible + 1) {
							bestRow = r;
							bestVisible = vis;
						}
					}
					rowIndex = bestRow;
				}
			} else {
				let matched = -1;
				for (const ratio of [0.45, 0.25, 0.65]) {
					const y = activeTop + viewportHeight * ratio;
					if (y < 0 || y > view.total) continue;
					const candidateIndex = pageView.virtualRowIndex(view, y);
					const candidate = rowMetrics(view, candidateIndex);
					if (candidate && y <= candidate.top + candidate.height) {
						matched = candidateIndex;
						break;
					}
				}
				if (matched >= 0) {
					rowIndex = matched;
				} else {
					const mid = Math.max(0, Math.min(view.total, activeTop + viewportHeight * 0.45));
					rowIndex = pageView.virtualRowIndex(view, mid);
					const row = rowMetrics(view, rowIndex);
					if (row && mid > row.top + row.height && rowIndex + 1 < view.rowCount) {
						const nextRow = rowMetrics(view, rowIndex + 1);
						if (Math.abs(nextRow.top - mid) < Math.abs(mid - (row.top + row.height))) rowIndex++;
					}
				}
			}
			const row = rowMetrics(view, rowIndex);
			if (!row) return context.state.pageIndex;
			if (context.state.pageLayout === 1 || row.start === row.end) {
				return row.start;
			}
			const inlineSpace = view.pageSpace ?? pageView.pageSpace();
			const scrollW = view.scrollWidth || viewer.scrollWidth;
			const hostLeft = Math.max(inlineSpace, (scrollW - view.hostWidth) / 2);
			const current = context.state.pageIndex;
			const visibleAreaOf = (index) => {
				const pLeft = hostLeft + itemLeft(view, index) - currentScrollLeft;
				const pRight = pLeft + itemWidth(view, index);
				const pTop = itemOffset(view, index) - activeTop;
				const pBottom = pTop + (itemHeight(view, index) || row.height);
				return Math.max(0, Math.min(viewportWidth, pRight) - Math.max(0, pLeft))
					* Math.max(0, Math.min(viewportHeight, pBottom) - Math.max(0, pTop));
			};
			if (current >= row.start && current <= row.end && visibleAreaOf(current) > 1) {
				return current;
			}
			let bestIndex = row.start, bestArea = -1;
			for (let index = row.start; index <= row.end; index++) {
				const area = visibleAreaOf(index);
				if (area > bestArea + 1) { bestIndex = index; bestArea = area; }
			}
			return bestIndex;
		},

		pageShellFromView() {
			return pageView.pageShell(pageView.pageIndexFromView());
		},

		setCurrentPage(index, options = null) {
			if (index !== context.state.pageIndex && !context.state.openActionTask?.navigating) context.state.openActionTask = null;
			context.state.pageIndex = index;
			if (!options?.skipPrune) pageView.prunePageRenderQueue();
			if (context.state.editing) context.state.openActionPage = pageView.pageInfo(index)?.id;
			if (context.state.fitMode === "width" && context.state.pageLayout === 1) {
				const nextPage = pageView.currentPageInfo();
				if (nextPage) {
					context.state.scale = pageView.pageScale(nextPage);
					context.el.zoomLabel.textContent = `${Math.round(context.state.scale * 100)}%`;
				}
			} else if (context.state.fitMode === "height" && context.state.pageLayout === 1) {
				const nextPage = pageView.currentPageInfo();
				if (nextPage) {
					context.el.zoomLabel.textContent = `${Math.round(pageView.pageScale(nextPage) * 100)}%`;
				}
			}
			pageView.updatePageListCurrent();
			context.updatePageNavigationControls();
			if (context.state.doc && !context.state.exporting) {
				context.setStatus(context.pageStatus(index, context.state.doc.pageCount));
			}
		},

		pairPageIndex(index = context.state.pageIndex) {
			if (context.state.pageLayout <= 1 || !context.state.doc) return -1;
			const start = pageView.pageGroupStart(index);
			const other = index === start ? start + 1 : start;
			return other < context.state.doc.pageCount ? other : -1;
		},

		updatePageListCurrent(force = false, options = null) {
			const state = context.state;
			const view = state.thumbnailWindow;
			if (!view) return;
			const index = state.pageIndex;
			const pairIndex = pageView.pairPageIndex(index);
			const prevIndex = state.pageListCurrent;
			const prevPair = state.pageListPair;
			if (!force && prevIndex === index && prevPair === pairIndex) return;
			state.pageListCurrent = index;
			state.pageListPair = pairIndex;
			if (!options?.skipReveal && state.showPages && !context.el.pageList.hidden) pageView.scheduleRevealThumbnail(index, force);
			if (!force && prevIndex !== null) {
				const dirty = new Set([prevIndex, prevPair, index, pairIndex]);
				for (const itemIndex of dirty) {
					const item = view.nodes.get(itemIndex);
					if (!item) continue;
					pageView.setPageItemCurrent(item, itemIndex === index);
					pageView.setPageItemPairCurrent(item, itemIndex === pairIndex);
				}
			} else {
				for (const [itemIndex, item] of view.nodes) {
					pageView.setPageItemCurrent(item, itemIndex === index);
					pageView.setPageItemPairCurrent(item, itemIndex === pairIndex);
				}
			}
			context.syncThumbnailTabIndex?.();
		},

		setPageItemCurrent(item, current) {
			if (current) {
				item.setAttribute("data-current", "page");
				item.classList.add("active");
				return;
			}
			item.removeAttribute("data-current");
			item.classList.remove("active");
		},

		setPageItemPairCurrent(item, active) {
			if (active) {
				item.setAttribute("data-pair-current", "true");
				item.classList.add("pair-active");
				return;
			}
			item.removeAttribute("data-pair-current");
			item.classList.remove("pair-active");
		},

		pageGroupStart(index = context.state.pageIndex) {
			return Math.floor(index / context.state.pageLayout) * context.state.pageLayout;
		},

		syncRenderedPageSize(index, width, height, targetState = context.state) {
			const doc = targetState?.doc;
			if (!doc || index < 0 || index >= (doc.pageCount || 0)) return false;
			if (!(width > 0 && height > 0 && Number.isFinite(width) && Number.isFinite(height))) return false;
			const current = pageSizeAt(doc, index);
			if (current && Math.abs(current.width - width) <= 0.05 && Math.abs(current.height - height) <= 0.05) return false;
			const sparse = getSparseSizes(doc);
			docFitBuckets.delete(doc);
			if (doc.pageSizeBuckets) delete doc.pageSizeBuckets;
			if (sparse) {
				if (Math.abs(width - sparse.base.width) <= 0.05 && Math.abs(height - sparse.base.height) <= 0.05) {
					sparse.overrides.delete(index);
				} else {
					sparse.overrides.set(index, { width, height });
				}
			}
			if (doc.pages) {
				const existing = doc.pages[index];
				if (existing && typeof existing === "object") {
					existing.width = width;
					existing.height = height;
					doc.pages[index] = existing;
				}
			}
			const overrideMap = getDocOverrideMap(doc);
			if (Array.isArray(doc.pageOverrides)) {
				const item = overrideMap?.get(index);
				if (item) {
					item.width = width;
					item.height = height;
				} else {
					const info = doc.pages?.[index];
					const entry = { index, id: info?.id ?? String(index + 1), width, height, hasOpenAction: Boolean(info?.hasOpenAction) };
					doc.pageOverrides.push(entry);
					overrideMap?.set(index, entry);
				}
			} else if (doc.pageOverrides && typeof doc.pageOverrides === "object") {
				const prev = overrideMap?.get(index) || doc.pageOverrides[index];
				const next = prev && typeof prev === "object" ? { ...prev, width, height } : { index, width, height };
				doc.pageOverrides[index] = next;
				overrideMap?.set(index, next);
			}
			const thumbButton = targetState.thumbnailWindow?.nodes.get(index);
			if (thumbButton) {
				const sizeText = `${context.formatSize(width)} x ${context.formatSize(height)} mm`;
				thumbButton.title = sizeText;
				const sizeNode = thumbButton.querySelector(":scope > .thumb-size");
				if (sizeNode) sizeNode.textContent = sizeText;
			}
			const rt = getRuntimeState(targetState);
			rt.dirtySizePages.add(index);
			rt.sizeRelayoutPending = true;
			if (targetState === context.state) scheduleSizeRelayout(targetState);
			return true;
		},

		pageGroupSize(index = context.state.pageIndex) {
			const start = pageView.pageGroupStart(index), widths = [0, 0];
			let height = 0, count = 0;
			const doc = context.state.doc;
			for (let offset = 0; offset < context.state.pageLayout; offset++) {
				const page = pageSizeAt(doc, start + offset);
				if (!page) continue;
				const size = pageView.pageViewSize(page);
				widths[offset] = size.width;
				height = Math.max(height, size.height);
				count++;
			}
			const gap = count > 1 && !context.state.continuous ? PAGE_LAYOUT_GAP : 0;
			return { widths, width: widths[0] + widths[1], height, count, gap };
		},

		async togglePageLayout() {
			const tab = context.documentTab(), state = tab.state;
			if (!(state.doc?.pageCount > 1) || document.body.hasAttribute("data-busy")) return;
			const sessionSeq = state.sessionSeq;
			if (hasPendingEdit() && (!await commitPendingEdit(tab) || !context.isForegroundDocument(tab) || sessionSeq !== state.sessionSeq || !(state.doc?.pageCount > 1) || document.body.hasAttribute("data-busy"))) return;
			state.pageLayoutPreference = state.pageLayout === 1 ? 2 : 1;
			context.wasmWorker?.setPageLayout?.(state.pageLayout);
			const nextFit = pageView.defaultView().fitMode;
			const page = pageView.currentPageInfo();
			if (page) {
				pageView.setScale(pageView.fitPageScale(page, nextFit), true, nextFit, { forceLayout: true, scrollToCurrent: true });
			} else {
				pageView.layoutPages();
			}
			context.updateControls();
			pageView.layoutThumbnails();
			pageView.updatePageListCurrent(true);
			pageView.queueNearbyPages(state.pageIndex);
		},

		layoutPages(options = null) {
			const doc = context.state.doc;
			if (!doc) {
				return;
			}
			context.canvasEditor?.invalidateRects?.();
			if (context.canvasEditor.drag) context.canvasEditor.cancel();
			const view = context.state.pageWindow;
			if (!view) return;
			const viewer = context.el.viewerPanel;
			const rt = getRuntimeState(context.state);
			const preMetrics = options?.predictedMetrics || null;
			const defaultAnchor = view.rowCount > 0 ? pageView.pageWindowAnchor(view) : { index: context.state.pageIndex, offset: -(preMetrics ? preMetrics.pageBlockSpace : pageView.pageBlockSpace()) };
			const inlineSpace = preMetrics ? preMetrics.pageSpace : pageView.pageSpace();
			const blockSpace = preMetrics ? preMetrics.pageBlockSpace : pageView.pageBlockSpace();
			let preClientW = preMetrics ? preMetrics.viewportWidth : (view.metricsValid ? view.viewportWidth : viewer.clientWidth);
			let preClientH = preMetrics ? preMetrics.viewportHeight : (view.metricsValid ? view.viewportHeight : viewer.clientHeight);
			let preScrollW = preMetrics ? preMetrics.scrollWidth : (view.metricsValid ? view.scrollWidth : viewer.scrollWidth);
			let preScrollH = preMetrics ? preMetrics.scrollHeight : (view.metricsValid ? view.scrollHeight : viewer.scrollHeight);
			const scrollbar = preMetrics ? 0 : pageView.scrollbarWidth();
			const gap = options?.gap !== undefined
				? options.gap
				: (context.state.continuous ? 0 : Math.max(
					context.state.pageLayout > 1 ? PAGE_LAYOUT_GAP : 0,
					rt.computedFitGap !== null ? rt.computedFitGap : (Number.parseFloat(getComputedStyle(context.el.svgHost).rowGap) || 0)
				));
			const count = doc.pageCount || 0;
			const sparse = getSparseSizes(doc);
			const uniform = Boolean(sparse && sparse.overrides.size === 0 && count > 0);
			view.nodeStyles.clear();
			const maxWidthOverride = options?.maxWidth ?? (context.state.fitMode === "width"
				? (widthFitTarget > 0 ? Math.min(Math.max(1, preClientW - inlineSpace * 2), widthFitTarget) : Math.max(1, preClientW - inlineSpace * 2))
				: context.state.fitMode === "height"
					? (heightFitWidthLimit > 0 ? Math.min(Math.max(1, preClientW - inlineSpace * 2), heightFitWidthLimit) : Math.max(1, preClientW - inlineSpace * 2))
					: null);
			if (context.state.pageLayout > 1) {
				const spacing = context.state.continuous ? 0 : PAGE_LAYOUT_GAP;
				const rowCount = Math.ceil(count / 2);
				const factor = MM_TO_PX * context.state.scale;
				view.columns = 2;
				view.pageCount = count;
				view.rowCount = rowCount;
				if (uniform) {
					const size = pageView.pageViewSize(sparse.base);
					const rawW = size.width * factor;
					const rawH = size.height * factor;
					const pairWidth = rawW * 2 + spacing;
					const singleWidth = rawW;
					const maxWidth = Math.max(1, count > 1 ? pairWidth : singleWidth);
					const left0 = (maxWidth - pairWidth) / 2;
					const step = rawH + gap;
					view.uniform = {
						step, rowHeight: rawH, rowWidth: count > 1 ? pairWidth : singleWidth, singleWidth,
						itemWidth: Math.max(1, rawW), itemHeight: Math.max(1, rawH),
						left0, left1: left0 + rawW + spacing, lastLeft: (maxWidth - singleWidth) / 2, scale: 1,
					};
					view.runs = null;
					view.blockLayout = null;
					view.offsets = makeUniformOffsets(view);
					view.heights = null;
					view.widths = null;
					view.lefts = null;
					view.rowOffsets = null;
					view.rowHeights = null;
					view.rowWidths = null;
					view.gap = gap;
					view.total = Math.max(0, rowCount * step - gap);
					view.hostWidth = maxWidth;
				} else if (sparse) {
					const baseSize = pageView.pageViewSize(sparse.base);
					const baseW = baseSize.width * factor;
					const baseH = baseSize.height * factor;
					const basePairW = baseW * 2 + spacing;
					const baseStep = baseH + gap;
					const specialSet = new Set();
					for (const idx of sparse.overrides.keys()) {
						if (idx >= 0 && idx < count) specialSet.add(idx >> 1);
					}
					if (count % 2 === 1 && rowCount > 0) specialSet.add(rowCount - 1);
					const specialRows = [...specialSet].sort((a, b) => a - b);
					const runs = [];
					let cursor = 0, top = 0, maxWidth = 1;
					const hasDefaultPair = rowCount > specialRows.length;
					if (hasDefaultPair) maxWidth = Math.max(maxWidth, basePairW);
					for (let s = 0; s < specialRows.length; s++) {
						const rowIdx = specialRows[s];
						if (rowIdx > cursor) {
							runs.push({
								startRow: cursor, endRow: rowIdx - 1, top, step: baseStep,
								rowHeight: baseH, rowWidth: basePairW, singleWidth: baseW,
								itemWidth: Math.max(1, baseW), itemHeight: Math.max(1, baseH),
								left0: 0, left1: 0, lastLeft: 0, scale: 1, uniform: true,
							});
							top += (rowIdx - cursor) * baseStep;
						}
						const start = rowIdx * 2;
						const end = Math.min(count - 1, start + 1);
						const p0 = pageView.pageViewSize(sparse.overrides.get(start) || sparse.base);
						const w0 = p0.width * factor, h0 = p0.height * factor;
						let groupWidth = w0, rowHeight = h0, w1 = 0, h1 = 0;
						if (end > start) {
							const p1 = pageView.pageViewSize(sparse.overrides.get(end) || sparse.base);
							w1 = p1.width * factor;
							h1 = p1.height * factor;
							groupWidth = w0 + w1 + spacing;
							rowHeight = Math.max(h0, h1);
						}
						maxWidth = Math.max(maxWidth, groupWidth);
						runs.push({
							startRow: rowIdx, endRow: rowIdx, top, step: rowHeight + gap,
							rowHeight, rowWidth: groupWidth, singleWidth: w0,
							w0: Math.max(1, w0), h0: Math.max(1, h0),
							w1: Math.max(1, w1), h1: Math.max(1, h1),
							rawW0: w0, left0: 0, left1: 0, scale0: 1, scale1: 1, uniform: false,
						});
						top += rowHeight + gap;
						cursor = rowIdx + 1;
					}
					if (cursor < rowCount) {
						runs.push({
							startRow: cursor, endRow: rowCount - 1, top, step: baseStep,
							rowHeight: baseH, rowWidth: basePairW, singleWidth: baseW,
							itemWidth: Math.max(1, baseW), itemHeight: Math.max(1, baseH),
							left0: 0, left1: 0, lastLeft: 0, scale: 1, uniform: true,
						});
						top += (rowCount - cursor) * baseStep;
					}
					for (let r = 0; r < runs.length; r++) {
						const run = runs[r];
						if (run.uniform) {
							run.left0 = (maxWidth - basePairW) / 2;
							run.left1 = run.left0 + baseW + spacing;
							run.lastLeft = (maxWidth - baseW) / 2;
						} else {
							const rowLeft = (maxWidth - run.rowWidth) / 2;
							run.left0 = rowLeft;
							run.left1 = rowLeft + run.rawW0 + spacing;
						}
					}
					view.uniform = null;
					view.runs = runs;
					view.blockLayout = null;
					view.offsets = makeUniformOffsets(view);
					view.heights = null;
					view.widths = null;
					view.lefts = null;
					view.rowOffsets = null;
					view.rowHeights = null;
					view.rowWidths = null;
					view.gap = gap;
					view.total = Math.max(0, top - gap);
					view.hostWidth = maxWidth;
				} else if (rowCount >= LAYOUT_BLOCK_SIZE) {
					const heights = reuseFloat64(view.heights, count);
					const widths = reuseFloat64(view.widths, count);
					const rowHeights = reuseFloat64(view.rowHeights, rowCount, heights);
					const rowWidths = reuseFloat64(view.rowWidths, rowCount, widths);
					for (let rowIdx = 0; rowIdx < rowCount; rowIdx++) {
						const start = rowIdx * 2;
						const end = Math.min(count - 1, start + 1);
						const p0 = pageView.pageViewSize(pageView.pageInfo(start));
						const w0 = p0.width * factor;
						const h0 = p0.height * factor;
						let groupWidth = w0, rowHeight = h0;
						heights[start] = Math.max(1, h0);
						widths[start] = Math.max(1, w0);
						if (end > start) {
							const p1 = pageView.pageViewSize(pageView.pageInfo(end));
							const w1 = p1.width * factor;
							const h1 = p1.height * factor;
							groupWidth = w0 + w1 + spacing;
							rowHeight = Math.max(h0, h1);
							heights[end] = Math.max(1, h1);
							widths[end] = Math.max(1, w1);
						}
						rowHeights[rowIdx] = rowHeight;
						rowWidths[rowIdx] = groupWidth;
					}
					const blockLayout = new BlockPrefixLayout(rowCount, rowHeights, rowWidths, gap);
					view.uniform = null;
					view.runs = null;
					view.blockLayout = blockLayout;
					view.offsets = makeUniformOffsets(view);
					view.heights = heights;
					view.widths = widths;
					view.lefts = null;
					view.rowOffsets = null;
					view.rowHeights = rowHeights;
					view.rowWidths = rowWidths;
					view.gap = gap;
					view.total = blockLayout.total;
					view.hostWidth = blockLayout.maxWidth;
				} else {
					const offsets = reuseFloat64(view.offsets, count + 1);
					const heights = reuseFloat64(view.heights, count);
					const widths = reuseFloat64(view.widths, count);
					const lefts = reuseFloat64(view.lefts, count);
					const rowOffsets = reuseFloat64(view.rowOffsets, rowCount + 1, offsets);
					const rowHeights = reuseFloat64(view.rowHeights, rowCount, heights);
					const rowWidths = reuseFloat64(view.rowWidths, rowCount, widths);
					let top = 0, maxWidth = 1;
					for (let rowIdx = 0; rowIdx < rowCount; rowIdx++) {
						const start = rowIdx * 2;
						const end = Math.min(count - 1, start + 1);
						const p0 = pageView.pageViewSize(pageView.pageInfo(start));
						const w0 = p0.width * factor;
						const h0 = p0.height * factor;
						let groupWidth = w0, rowHeight = h0;
						offsets[start] = top;
						heights[start] = Math.max(1, h0);
						widths[start] = Math.max(1, w0);
						if (end > start) {
							const p1 = pageView.pageViewSize(pageView.pageInfo(end));
							const w1 = p1.width * factor;
							const h1 = p1.height * factor;
							groupWidth = w0 + w1 + spacing;
							rowHeight = Math.max(h0, h1);
							offsets[end] = top;
							heights[end] = Math.max(1, h1);
							widths[end] = Math.max(1, w1);
							lefts[end] = w0;
						}
						maxWidth = Math.max(maxWidth, groupWidth);
						rowOffsets[rowIdx] = top;
						rowHeights[rowIdx] = rowHeight;
						rowWidths[rowIdx] = groupWidth;
						top += rowHeight + gap;
					}
					for (let rowIdx = 0; rowIdx < rowCount; rowIdx++) {
						const start = rowIdx * 2;
						const end = Math.min(count - 1, start + 1);
						const rowLeft = (maxWidth - rowWidths[rowIdx]) / 2;
						lefts[start] = rowLeft;
						if (end > start) lefts[end] = rowLeft + lefts[end] + spacing;
					}
					offsets[count] = top;
					rowOffsets[rowCount] = top;
					view.uniform = null;
					view.runs = null;
					view.blockLayout = null;
					view.offsets = offsets;
					view.heights = heights;
					view.widths = widths;
					view.lefts = lefts;
					view.rowOffsets = rowOffsets;
					view.rowHeights = rowHeights;
					view.rowWidths = rowWidths;
					view.gap = gap;
					view.total = Math.max(0, top - gap);
					view.hostWidth = maxWidth;
				}
			} else {
				view.columns = 0;
				view.lefts = null;
				view.pageCount = count;
				view.rowCount = count;
				const maxWidth = maxWidthOverride;
				if (uniform) {
					const size = pageView.pageViewSize(sparse.base);
					const scale = pageView.pageScale(sparse.base, context.state.scale, context.state.fitMode, maxWidth);
					const h = Math.max(1, size.height * MM_TO_PX) * scale;
					const w = Math.max(1, size.width * MM_TO_PX) * scale;
					const step = h + gap;
					view.uniform = { step, rowHeight: h, rowWidth: w, singleWidth: w, itemWidth: w, itemHeight: h, left0: 0, left1: 0, lastLeft: 0, scale: 1 };
					view.runs = null;
					view.blockLayout = null;
					view.offsets = makeUniformOffsets(view);
					view.heights = null;
					view.widths = null;
					view.rowOffsets = null;
					view.rowHeights = null;
					view.rowWidths = null;
					view.gap = gap;
					view.total = Math.max(0, count * step - gap);
					view.hostWidth = Math.max(1, w);
				} else if (sparse) {
					const baseSize = pageView.pageViewSize(sparse.base);
					const baseScale = pageView.pageScale(sparse.base, context.state.scale, context.state.fitMode, maxWidth);
					const baseH = Math.max(1, baseSize.height * MM_TO_PX) * baseScale;
					const baseW = Math.max(1, baseSize.width * MM_TO_PX) * baseScale;
					const baseStep = baseH + gap;
					const specialRows = [];
					for (const idx of sparse.overrides.keys()) {
						if (idx >= 0 && idx < count) specialRows.push(idx);
					}
					specialRows.sort((a, b) => a - b);
					const runs = [];
					let cursor = 0, top = 0, width = 1;
					if (count > specialRows.length) width = Math.max(width, baseW);
					for (let s = 0; s < specialRows.length; s++) {
						const rowIdx = specialRows[s];
						if (rowIdx > cursor) {
							runs.push({
								startRow: cursor, endRow: rowIdx - 1, top, step: baseStep,
								rowHeight: baseH, rowWidth: baseW, singleWidth: baseW,
								itemWidth: baseW, itemHeight: baseH,
								left0: 0, left1: 0, lastLeft: 0, scale: 1, uniform: true,
							});
							top += (rowIdx - cursor) * baseStep;
						}
						const page = sparse.overrides.get(rowIdx) || sparse.base;
						const size = pageView.pageViewSize(page);
						const scale = pageView.pageScale(page, context.state.scale, context.state.fitMode, maxWidth);
						const h = Math.max(1, size.height * MM_TO_PX) * scale;
						const w = Math.max(1, size.width * MM_TO_PX) * scale;
						width = Math.max(width, w);
						runs.push({
							startRow: rowIdx, endRow: rowIdx, top, step: h + gap,
							rowHeight: h, rowWidth: w, singleWidth: w,
							w0: w, h0: h, w1: 0, h1: 0, left0: 0, left1: 0, scale0: 1, scale1: 1, uniform: false,
						});
						top += h + gap;
						cursor = rowIdx + 1;
					}
					if (cursor < count) {
						runs.push({
							startRow: cursor, endRow: count - 1, top, step: baseStep,
							rowHeight: baseH, rowWidth: baseW, singleWidth: baseW,
							itemWidth: baseW, itemHeight: baseH,
							left0: 0, left1: 0, lastLeft: 0, scale: 1, uniform: true,
						});
						top += (count - cursor) * baseStep;
					}
					view.uniform = null;
					view.runs = runs;
					view.blockLayout = null;
					view.offsets = makeUniformOffsets(view);
					view.heights = null;
					view.widths = null;
					view.rowOffsets = null;
					view.rowHeights = null;
					view.rowWidths = null;
					view.gap = gap;
					view.total = Math.max(0, top - gap);
					view.hostWidth = width;
				} else if (count >= LAYOUT_BLOCK_SIZE) {
					const heights = reuseFloat64(view.heights, count);
					const widths = reuseFloat64(view.widths, count);
					for (let index = 0; index < count; index++) {
						const page = pageView.pageInfo(index);
						const size = pageView.pageViewSize(page);
						const scale = pageView.pageScale(page, context.state.scale, context.state.fitMode, maxWidth);
						heights[index] = Math.max(1, size.height * MM_TO_PX) * scale;
						widths[index] = Math.max(1, size.width * MM_TO_PX) * scale;
					}
					const blockLayout = new BlockPrefixLayout(count, heights, widths, gap);
					view.uniform = null;
					view.runs = null;
					view.blockLayout = blockLayout;
					view.offsets = makeUniformOffsets(view);
					view.heights = heights;
					view.widths = widths;
					view.rowOffsets = null;
					view.rowHeights = heights;
					view.rowWidths = widths;
					view.gap = gap;
					view.total = blockLayout.total;
					view.hostWidth = blockLayout.maxWidth;
				} else {
					const offsets = reuseFloat64(view.offsets, count + 1);
					const heights = reuseFloat64(view.heights, count);
					const widths = reuseFloat64(view.widths, count);
					let width = 1, top = 0;
					for (let index = 0; index < count; index++) {
						const page = pageView.pageInfo(index);
						const size = pageView.pageViewSize(page);
						const scale = pageView.pageScale(page, context.state.scale, context.state.fitMode, maxWidth);
						const h = Math.max(1, size.height * MM_TO_PX) * scale;
						const w = Math.max(1, size.width * MM_TO_PX) * scale;
						offsets[index] = top;
						heights[index] = h;
						widths[index] = w;
						top += h + gap;
						width = Math.max(width, w);
					}
					offsets[count] = top;
					view.uniform = null;
					view.runs = null;
					view.blockLayout = null;
					view.offsets = offsets;
					view.heights = heights;
					view.widths = widths;
					view.rowOffsets = offsets;
					view.rowHeights = heights;
					view.rowWidths = widths;
					view.gap = gap;
					view.total = Math.max(0, top - gap);
					view.hostWidth = width;
				}
			}
			const extent = Math.min(SCROLL_SEGMENT_SIZE, view.total);
			let nextClientW = preClientW;
			let nextClientH = preClientH;
			const fullW = preMetrics?.fullW || (preClientW > 0 ? preClientW + (preScrollH > preClientH + 0.5 ? scrollbar : 0) : 0);
			const fullH = preMetrics?.fullH || (preClientH > 0 ? preClientH + (preScrollW > preClientW + 0.5 ? scrollbar : 0) : 0);
			const sbW = preMetrics ? (preMetrics.scrollbar || 0) : scrollbar;
			if (fullW > 0 && fullH > 0) {
				let hasV = false, hasH = false;
				for (let pass = 0; pass < 2; pass++) {
					const availW = Math.max(1, fullW - (hasV ? sbW : 0));
					const availH = Math.max(1, fullH - (hasH ? sbW : 0));
					const nV = extent + blockSpace * 2 > availH + 0.5;
					const nH = view.hostWidth + inlineSpace * 2 > availW + 0.5;
					if (nV === hasV && nH === hasH) break;
					hasV = nV;
					hasH = nH;
				}
				nextClientW = Math.max(1, fullW - (hasV ? sbW : 0));
				nextClientH = Math.max(1, fullH - (hasH ? sbW : 0));
			}
			const nextScrollW = Math.max(nextClientW, view.hostWidth + inlineSpace * 2);
			const nextScrollH = Math.max(nextClientH, extent + blockSpace * 2);
			const predictedInset = extent + blockSpace * 2 < nextClientH && !context.state.continuous
				? Math.max(blockSpace, (nextClientH - extent) / 2)
				: blockSpace;
			context.el.svgHost.classList.toggle("two-page", context.state.pageLayout > 1);
			view.host.style.width = `${view.hostWidth}px`;
			view.host.style.height = `${extent}px`;
			view.hostHeight = extent;
			for (const [index, shell] of view.nodes) pageView.layoutPageShell(shell, pageView.pageInfo(index));
			pageView.syncVirtualWheel(view);
			if (preMetrics || (nextClientW > 0 && nextClientH > 0)) {
				view.viewportWidth = nextClientW;
				view.viewportHeight = nextClientH;
				view.scrollWidth = nextScrollW;
				view.scrollHeight = nextScrollH;
				view.pageSpace = inlineSpace;
				view.pageBlockSpace = blockSpace;
				view.inset = predictedInset;
				view.padBottom = blockSpace;
				view.overscan = Math.max(480, Math.min(1600, Math.round(nextClientH * 1.25)));
				view.metricsValid = true;
				if (view.total <= SCROLL_SEGMENT_SIZE || view.logicalTop !== null && view.logicalTop <= 0) {
					view.logicalTop = null;
				}
			} else {
				pageView.invalidateWindowMetrics(view);
				captureViewportMetrics(view);
			}
			if (options?.skipSync) {
				pageView.snapVisiblePageHairlines();
				return;
			}
			const scaleAnchor = options?.anchor || null;
			if (scaleAnchor && (options?.preservePosition || !(context.state.fitMode === "height" || (context.state.fitMode === "width" && scaleAnchor.y <= 0)))) {
				pageView.applyScaleAnchor(view, scaleAnchor, { metricsReady: true });
				pageView.snapVisiblePageHairlines();
				return;
			}
			if (options?.scrollToCurrent || scaleAnchor) {
				pageView.scrollToPage(scaleAnchor ? scaleAnchor.index : context.state.pageIndex);
				pageView.snapVisiblePageHairlines();
				return;
			}
			const targetIndex = Math.max(0, Math.min(defaultAnchor.index, count - 1));
			const targetTop = options?.targetTop ?? ((view.columns > 1
				? (rowMetrics(view, pageView.pageRowIndex(view, targetIndex))?.top || 0)
				: (count > 0 ? itemOffset(view, targetIndex) : 0)) + defaultAnchor.offset);
			const syncOpts = options?.skipObserve ? { metricsReady: true, skipObserve: options.skipObserve } : { metricsReady: true };
			pageView.syncPageWindow(view, targetTop, syncOpts);
			pageView.resetScrollTracker(view);
			pageView.snapVisiblePageHairlines();
		},

		snapPageHairlines(surface) {
			if (!surface || pageView.displayMode() !== "svg") return;
			const rt = context.state ? stateRuntime.get(context.state) : null;
			if (rt?.zoomSession) return;
			const svg = surface.querySelector(":scope > .ofd-svg");
			if (!svg) return;
			snapSVGHairlines(svg, window.devicePixelRatio || 1, {
				widthPx: surface._pageWidthPx,
				heightPx: surface._pageHeightPx,
				viewWidthPx: surface._viewWidthPx,
				viewHeightPx: surface._viewHeightPx,
				scale: surface._scale,
				rotation: surface._rotation,
			});
		},

		snapVisiblePageHairlines() {
			if (pageView.displayMode() !== "svg") return;
			const state = context.state;
			const view = state?.pageWindow;
			if (!view?.nodes?.size) return;
			const rt = stateRuntime.get(state);
			if (rt?.zoomSession) return;
			cancelHairlineIdle();
			const dpr = window.devicePixelRatio || 1;
			const curPage = state.pageIndex || 0;
			const entries = [];
			for (const [idx, shell] of view.nodes) {
				const surface = shellSurface(shell);
				const svg = surface?.querySelector(":scope > .ofd-svg");
				if (!svg) continue;
				const hint = {
					widthPx: surface._pageWidthPx,
					heightPx: surface._pageHeightPx,
					viewWidthPx: surface._viewWidthPx,
					viewHeightPx: surface._viewHeightPx,
					scale: surface._scale,
					rotation: surface._rotation,
				};
				const quickKey = hint.scale > 0 && hint.widthPx > 0 && hint.heightPx > 0 && typeof hint.rotation === "number"
					? `${dpr.toFixed(4)}|${hint.scale.toFixed(5)}|${hint.rotation}|${hint.widthPx.toFixed(2)}|${hint.heightPx.toFixed(2)}`
					: "";
				if (quickKey && svg._hairlineQuickKey === quickKey) continue;
				entries.push({ idx, dist: Math.abs(idx - curPage), svg, hint });
			}
			if (!entries.length) return;
			if (entries.length > 1) entries.sort((a, b) => a.dist - b.dist);
			let cursor = 0;
			const openSeq = state.openSeq;
			const runSlice = () => {
				hairlineSnapIdleRaf = 0;
				if (context.state !== state || state.openSeq !== openSeq || pageView.displayMode() !== "svg" || stateRuntime.get(state)?.zoomSession) return;
				const sliceStart = performance.now();
				const batch = [];
				while (cursor < entries.length) {
					const item = entries[cursor++];
					if (!item.svg.isConnected) continue;
					const plan = computeSVGHairlineWrites(item.svg, dpr, item.hint);
					if (plan) batch.push(plan);
					if (batch.length >= HAIRLINE_SYNC_PAGE_BUDGET || performance.now() - sliceStart >= HAIRLINE_FRAME_BUDGET_MS) break;
				}
				for (let i = 0; i < batch.length; i++) commitSVGHairlineWrites(batch[i]);
				if (cursor < entries.length) {
					hairlineSnapIdleRaf = requestAnimationFrame(runSlice);
				}
			};
			runSlice();
		},

		scheduleHairlineSnap(delay = 0) {
			if (pageView.displayMode() !== "svg") return;
			const run = () => {
				if (hairlineSnapFrame || pageView.displayMode() !== "svg") return;
				hairlineSnapFrame = requestAnimationFrame(() => {
					hairlineSnapFrame = 0;
					pageView.snapVisiblePageHairlines();
				});
			};
			if (delay > 0) {
				if (hairlineSnapTimer) clearTimeout(hairlineSnapTimer);
				hairlineSnapTimer = setTimeout(() => {
					hairlineSnapTimer = 0;
					run();
				}, delay);
				return;
			}
			if (hairlineSnapTimer) {
				clearTimeout(hairlineSnapTimer);
				hairlineSnapTimer = 0;
			}
			run();
		},

		syncSurfaceOverlayScale(surface, scale = surface?._scale, rotation = surface?._rotation) {
			if (!surface) return;
			context.canvasEditor?.invalidateRects?.();
			const resolvedScale = typeof scale === "number" && Number.isFinite(scale) ? scale : (context.state.scale || 1);
			const resolvedRotation = typeof rotation === "number" && Number.isFinite(rotation) ? rotation : (context.state.rotation || 0);
			surface._scale = resolvedScale;
			surface._rotation = resolvedRotation;
			const scaleText = String(resolvedScale);
			const rotText = `${resolvedRotation}deg`;
			if (surface.dataset.hasNotes === "1") {
				for (const note of surface.querySelectorAll(":scope > .annotation-note")) {
					note.style.setProperty("--surface-scale", scaleText);
					note.style.setProperty("--surface-rotation", rotText);
				}
			}
			if (surface.dataset.hasMedia === "1") {
				for (const media of surface.querySelectorAll(":scope > .page-media")) {
					media.style.setProperty("--surface-scale", scaleText);
					media.style.setProperty("--surface-rotation", rotText);
				}
			}
			if (context.state.editing) {
				for (const layer of surface.querySelectorAll(":scope > .edit-layer")) {
					layer.style.setProperty("--edit-scale", scaleText);
				}
				for (const textInput of surface.querySelectorAll(":scope > .edit-text")) {
					textInput.style.setProperty("--surface-scale", scaleText);
				}
			}
		},

		shellLayoutKey(page) {
			if (!page) return "";
			const scale = pageView.pageScale(page);
			const pair = context.state.pageLayout > 1 && page.index % 2 === 0 && page.index + 1 < (context.state.doc?.pageCount || 0) ? 1 : 0;
			return `${page.width}:${page.height}:${scale}:${context.state.rotation}:${pair}`;
		},

		layoutPageShell(shell, page) {
			if (!page) return;
			const width = Math.max(1, page.width * MM_TO_PX);
			const height = Math.max(1, page.height * MM_TO_PX);
			const size = pageView.pageViewSize(page);
			const viewWidth = Math.max(1, size.width * MM_TO_PX);
			const viewHeight = Math.max(1, size.height * MM_TO_PX);
			const scale = pageView.pageScale(page);
			const scaledW = viewWidth * scale;
			const scaledH = viewHeight * scale;
			shell.style.width = `${scaledW}px`;
			shell.style.height = `${scaledH}px`;
			shell.style.containIntrinsicSize = `${scaledW}px ${scaledH}px`;
			shell.dataset.spreadCol = String(page.index % 2);
			const pageCount = context.state.doc?.pageCount || 0;
			const pair = context.state.pageLayout > 1 && page.index % 2 === 0 && page.index + 1 < pageCount ? 1 : 0;
			if (pair) shell.dataset.spreadPair = "1";
			else delete shell.dataset.spreadPair;
			shell._layoutKey = `${page.width}:${page.height}:${scale}:${context.state.rotation}:${pair}`;
			const surface = shellSurface(shell);
			if (surface) {
				surface._pageWidthPx = width;
				surface._pageHeightPx = height;
				surface._viewWidthPx = viewWidth;
				surface._viewHeightPx = viewHeight;
				surface.style.width = `${width}px`;
				surface.style.height = `${height}px`;
				const x = context.state.rotation === 90 || context.state.rotation === 180 ? viewWidth : 0;
				const y = context.state.rotation >= 180 ? viewHeight : 0;
				surface.style.transform = `scale(${scale}) translate(${x}px, ${y}px) rotate(${context.state.rotation}deg)`;
				surface.classList.toggle("sideways", context.state.rotation % 180 !== 0);
				pageView.syncSurfaceOverlayScale(surface, scale, context.state.rotation);
				surface._layoutNotes?.();
			}
		},

		captureThumbnailNodes() {
			const state = context.state;
			const captured = new Map();
			const view = state?.thumbnailWindow;
			const pages = state?.doc?.pages;
			if (!view || !pages) return captured;
			for (const [index, button] of view.nodes) {
				const thumb = thumbPaper(button);
				const node = thumbSVGNode(thumb);
				const id = thumb?._page?.id ?? pages[index]?.id;
				if (!node || !id || captured.has(id)) continue;
				const prevPage = thumb._page || null;
				node.remove();
				thumb._svgNode = null;
				thumb._page = null;
				delete thumb.dataset.renderKey;
				delete thumb.dataset.pendingRenderKey;
				delete thumb.dataset.previewKey;
				captured.set(id, { node, page: prevPage });
			}
			return captured;
		},

		discardCapturedThumbnails(captured) {
			if (!captured?.size) return;
			for (const entry of captured.values()) revokeThumbNode(entry?.node);
			captured.clear();
		},

		renderPageList(transitionThumbs = null, options = null) {
			detachVirtualWindow(context.state.thumbnailWindow);
			context.el.pageList.replaceChildren();
			context.state.thumbnailWindow = null;
			context.state.pageListCurrent = null;
			context.state.pageListPair = -1;
			context.state.visibleThumbnails.clear();
			if (!context.state.doc) {
				pageView.discardCapturedThumbnails(transitionThumbs);
				context.el.pageList.style.height = "";
				context.el.pageList.classList.remove("virtual-pages", "grouped-pages");
				context.el.navigationContent.scrollTop = 0;
				return;
			}
			if (context.state.thumbnailObserver) {
				context.state.thumbnailObserver.disconnect();
				context.state.thumbnailObserver = null;
			}
			if (!context.state.editing) {
				context.state.pageSelectionAll = false;
				context.state.pageSelection.clear();
				context.state.pageSelectionAnchor = null;
			} else if (context.state.pageSelection.size) {
				for (const id of context.state.pageSelection) if (context.pageIndexByID(context.state.doc.pages, id) < 0) context.state.pageSelection.delete(id);
			}
			const rt = getRuntimeState(context.state);
			rt.rebuildThumbNodes = transitionThumbs?.size ? transitionThumbs : null;
			const hasInitialTop = Number.isFinite(options?.initialScrollTop);
			try {
				context.state.thumbnailWindow = pageView.createPageWindow(context.el.pageList, context.el.navigationContent, 180, pageView.createThumbnail, pageView.releaseThumbnail, pageView.observeThumbnail);
				pageView.layoutThumbnails(hasInitialTop ? { initialScrollTop: options.initialScrollTop } : null);
				pageView.updatePageListCurrent(true, hasInitialTop ? { skipReveal: true } : null);
				context.syncPageSelection();
			} finally {
				rt.rebuildThumbNodes = null;
				pageView.discardCapturedThumbnails(transitionThumbs);
			}
		},

		createThumbnail(page) {
			const openSeq = context.state.openSeq;
			const button = document.createElement("button");
			button.type = "button";
			button.className = "page-list-item";
			button.dataset.pageIndex = String(page.index);
			if (context.state.editing) {
				const selected = typeof context.isPageSelected === "function"
					? context.isPageSelected(page.id)
					: (context.state.pageSelectionAll ? !context.state.pageSelection.has(page.id) : context.state.pageSelection.has(page.id));
				button.setAttribute("data-pressed", String(selected));
			}
			button.title = `${context.formatSize(page.width)} x ${context.formatSize(page.height)} mm`;
			pageView.setPageItemCurrent(button, page.index === context.state.pageIndex);
			pageView.setPageItemPairCurrent(button, page.index === pageView.pairPageIndex(context.state.pageIndex));
			pageView.layoutThumbnail(button, page);
			const thumb = document.createElement("span");
			thumb.className = "thumb-paper";
			button._thumb = thumb;
			const renderKey = pageView.thumbRenderKey(page.index, openSeq);
			const detached = getDetachedThumbs(context.state);
			const cachedDom = detached.get(page.index);
			const rebuildMap = getRuntimeState(context.state).rebuildThumbNodes;
			const rebuildEntry = rebuildMap && page.id ? rebuildMap.get(page.id) : null;
			if (rebuildEntry) rebuildMap.delete(page.id);
			if (cachedDom && cachedDom.renderKey === renderKey) {
				detached.delete(page.index);
				if (rebuildEntry) revokeThumbNode(rebuildEntry.node);
				thumb.append(cachedDom.svg);
				thumb._svgNode = cachedDom.svg;
				thumb.dataset.renderKey = renderKey;
				thumb._page = cachedDom.page || null;
			} else {
				if (rebuildEntry?.node) {
					thumb.append(rebuildEntry.node);
					thumb._svgNode = rebuildEntry.node;
					thumb._page = rebuildEntry.page || null;
				}
				const readyPage = !context.state.viewerFastScroll
					? pageView.getThumbnailPage(page.index)
					: null;
				const readyThumbText = hasPageVisual(readyPage)
					? (readyPage.bitmapMode ? (readyPage.bitmapBytes?.byteLength > 0 ? "__bitmap__" : "") : (readyPage.svg || ""))
					: "";
				if (readyThumbText) {
					pageView.setThumbnailContent(thumb, readyThumbText, page.index, openSeq, readyPage);
				} else if (!rebuildEntry?.node) {
					const previewPage = !context.state.viewerFastScroll
						? pageView.getThumbnailPage(page.index, context.state, true)
						: null;
					const previewThumbText = previewPage?.previewOnly && hasPageVisual(previewPage)
						? (previewPage.bitmapMode ? (previewPage.bitmapBytes?.byteLength > 0 ? "__bitmap__" : "") : (previewPage.svg || ""))
						: "";
					if (previewThumbText) {
						pageView.setThumbnailContent(thumb, previewThumbText, page.index, openSeq, previewPage);
					} else {
						thumb.classList.add("pending");
						thumb.textContent = String(page.index + 1);
						thumb._svgNode = null;
						thumb._page = null;
					}
				}
			}
			const label = document.createElement("span");
			label.className = "thumb-label";
			label.textContent = `第${page.index + 1}页`;
			const size = document.createElement("span");
			size.className = "thumb-size";
			size.textContent = `${context.formatSize(page.width)} x ${context.formatSize(page.height)} mm`;
			button.append(thumb, label, size);
			if (context.state.editing && context.pageCan("move", page.index)) context.enablePageDrag(button, page.index);
			button.addEventListener("click", event => context.selectThumbnailPage(event, page.index));
			return button;
		},

		releaseThumbnail(button, index) {
			if (context.state.pageDragIndex === index || button.contains(document.activeElement)) return false;
			getRuntimeState(context.state).thumbPresentQueue.delete(index);
			const thumb = thumbPaper(button);
			if (thumb?.dataset.renderKey || thumbSVGNode(thumb)) pageView.detachThumbnailSVG(thumb, index);
			context.state.thumbnailObserver?.unobserve(button);
			context.state.visibleThumbnails.delete(index);
			return true;
		},

		detachThumbnailSVG(container, index, targetState = context.state, thumbsVisible = pageView.thumbnailsVisible()) {
			if (!container) return;
			const state = targetState;
			if (!state) return;
			const renderKey = container.dataset.renderKey;
			const svg = thumbSVGNode(container);
			if (renderKey && svg && thumbsVisible && (state.pageCache.has(index) || state.thumbCache.has(index))) {
				const detached = getDetachedThumbs(state);
				deleteDetachedThumb(detached, index);
				const page = container._page || null;
				const isImg = svg.tagName === "IMG";
				const nodeCount = isImg ? 1 : estimateSVGNodes(page?.svg);
				const bytes = isImg ? (page?.svg?.length || 0) : (page?.cacheBytes || (page?.svg?.length || 0) * 2);
				if (nodeCount <= DETACHED_THUMB_MAX_NODES) {
					detached.set(index, { renderKey, svg, page, nodeCount, bytes });
					let totalNodes = 0, totalBytes = 0;
					for (const entry of detached.values()) {
						totalNodes += entry.nodeCount || 1;
						totalBytes += entry.bytes || 0;
					}
					while (detached.size > DETACHED_THUMB_LIMIT
						|| (detached.size > 1 && totalNodes > DETACHED_THUMB_MAX_NODES)
						|| (detached.size > 4 && totalBytes > DETACHED_THUMB_MAX_BYTES)) {
						const oldestKey = detached.keys().next().value;
						const oldest = detached.get(oldestKey);
						totalNodes -= oldest?.nodeCount || 1;
						totalBytes -= oldest?.bytes || 0;
						deleteDetachedThumb(detached, oldestKey);
					}
				} else {
					revokeThumbNode(svg);
				}
				svg.remove();
				container._svgNode = null;
				container._page = null;
			} else if (svg) {
				revokeThumbNode(svg);
				svg.remove();
				container._svgNode = null;
				container._page = null;
			}
		},

		layoutThumbnails(options = null) {
			const view = context.state.thumbnailWindow;
			const doc = context.state.doc;
			if (!view || !doc) return;
			const visible = pageView.thumbnailsVisible();
			const styleMetrics = getThumbStyleMetrics(view, context.state.pageLayout);
			const padTop = styleMetrics.padTop;
			const padBottom = styleMetrics.padBottom;
			const gap = styleMetrics.gap;
			const viewportWidth = visible ? view.viewport.clientWidth : 0;
			const viewportHeight = visible ? view.viewport.clientHeight : 0;
			const scrollHeight = visible ? view.viewport.scrollHeight : 0;
			const hadScrollbar = visible ? scrollHeight > viewportHeight + 0.5 : false;
			const inset = visible ? (view.host.offsetTop || padTop) : padTop;
			const anchor = visible && view.rowCount > 0 ? pageView.pageWindowAnchor(view) : view.anchor || { index: context.state.pageIndex, offset: -inset };
			const scrollbarW = visible ? pageView.scrollbarWidth() : 0;
			const initialWidth = pageView.thumbnailHostWidth() || view.width || 180;
			pageView.invalidateWindowMetrics(view);
			view.rotation = context.state.rotation;
			view.layout = context.state.pageLayout;
			view.nodeStyles.clear();
			const count = doc.pageCount || 0;
			const layout = context.state.pageLayout;
			const rowCount = Math.ceil(count / layout);
			const sparse = getSparseSizes(doc);
			const uniform = Boolean(sparse && sparse.overrides.size === 0 && count > 0);
			const measure = (width) => {
				view.width = width;
				view.pageCount = count;
				view.rowCount = rowCount;
				view.columns = layout > 1 ? layout : 0;
				view.itemWidth = layout > 1 ? Math.max(1, (width - gap) / 2) : width;
				if (uniform) {
					const size = pageView.pageViewSize(sparse.base);
					const valid = size && size.width > 0 && size.height > 0 && Number.isFinite(size.width) && Number.isFinite(size.height);
					let h, pageScale = 1;
					if (layout === 1) {
						const ratio = valid ? size.height / size.width : 1 / 0.707;
						h = Math.max(1, width - 20) * ratio + 66;
					} else {
						const innerWidth = Math.max(1, view.itemWidth - 20);
						pageScale = valid ? innerWidth / size.width : 1;
						h = (valid ? Math.max(1, size.height) * pageScale : innerWidth / 0.707) + 66;
					}
					const step = h + gap;
					view.uniform = {
						step, rowHeight: h, rowWidth: width, singleWidth: width,
						itemWidth: view.itemWidth, itemHeight: h,
						left0: 0, left1: view.itemWidth + gap, lastLeft: 0, scale: pageScale,
					};
					view.runs = null;
					view.blockLayout = null;
					view.offsets = makeUniformOffsets(view);
					view.heights = null;
					view.lefts = null;
					view.scales = null;
					view.rowOffsets = null;
					view.rowHeights = null;
					view.rowWidths = null;
					view.gap = gap;
					view.total = Math.ceil(Math.max(0, rowCount * step - gap));
					return;
				}
				if (sparse) {
					const baseSize = pageView.pageViewSize(sparse.base);
					const baseValid = baseSize && baseSize.width > 0 && baseSize.height > 0 && Number.isFinite(baseSize.width) && Number.isFinite(baseSize.height);
					const innerWidth = Math.max(1, view.itemWidth - 20);
					const baseScale = layout === 1 ? 1 : (baseValid ? innerWidth / baseSize.width : 1);
					const baseH = layout === 1
						? Math.max(1, width - 20) * (baseValid ? baseSize.height / baseSize.width : 1 / 0.707) + 66
						: (baseValid ? Math.max(1, baseSize.height) * baseScale : innerWidth / 0.707) + 66;
					const baseStep = baseH + gap;
					const specialSet = new Set();
					for (const idx of sparse.overrides.keys()) {
						if (idx >= 0 && idx < count) specialSet.add(Math.floor(idx / layout));
					}
					const specialRows = [...specialSet].sort((a, b) => a - b);
					const runs = [];
					let cursor = 0, top = 0;
					for (let s = 0; s < specialRows.length; s++) {
						const rowIdx = specialRows[s];
						if (rowIdx > cursor) {
							runs.push({
								startRow: cursor, endRow: rowIdx - 1, top, step: baseStep,
								rowHeight: baseH, rowWidth: width, singleWidth: width,
								itemWidth: view.itemWidth, itemHeight: baseH,
								left0: 0, left1: view.itemWidth + gap, lastLeft: 0, scale: baseScale, uniform: true,
							});
							top += (rowIdx - cursor) * baseStep;
						}
						const start = rowIdx * layout;
						const end = Math.min(count - 1, start + layout - 1);
						if (layout === 1) {
							const size = pageView.pageViewSize(sparse.overrides.get(start) || sparse.base);
							const ratio = size.width > 0 && size.height > 0 ? size.height / size.width : 1 / 0.707;
							const h = Math.max(1, width - 20) * ratio + 66;
							runs.push({
								startRow: rowIdx, endRow: rowIdx, top, step: h + gap,
								rowHeight: h, rowWidth: width, singleWidth: width,
								w0: view.itemWidth, h0: h, w1: 0, h1: 0,
								left0: 0, left1: 0, scale0: 1, scale1: 1, uniform: false,
							});
							top += h + gap;
						} else {
							const s0 = pageView.pageViewSize(sparse.overrides.get(start) || sparse.base);
							const v0 = s0 && s0.width > 0 && s0.height > 0 && Number.isFinite(s0.width) && Number.isFinite(s0.height);
							const scale0 = v0 ? innerWidth / s0.width : 1;
							let rowPaperHeight = v0 ? Math.max(1, s0.height) * scale0 : innerWidth / 0.707;
							let scale1 = 1;
							if (end > start) {
								const s1 = pageView.pageViewSize(sparse.overrides.get(end) || sparse.base);
								const v1 = s1 && s1.width > 0 && s1.height > 0 && Number.isFinite(s1.width) && Number.isFinite(s1.height);
								scale1 = v1 ? innerWidth / s1.width : 1;
								rowPaperHeight = Math.max(rowPaperHeight, v1 ? Math.max(1, s1.height) * scale1 : innerWidth / 0.707);
							}
							const h = rowPaperHeight + 66;
							runs.push({
								startRow: rowIdx, endRow: rowIdx, top, step: h + gap,
								rowHeight: h, rowWidth: width, singleWidth: width,
								w0: view.itemWidth, h0: h, w1: view.itemWidth, h1: h,
								left0: 0, left1: view.itemWidth + gap, scale0, scale1, uniform: false,
							});
							top += h + gap;
						}
						cursor = rowIdx + 1;
					}
					if (cursor < rowCount) {
						runs.push({
							startRow: cursor, endRow: rowCount - 1, top, step: baseStep,
							rowHeight: baseH, rowWidth: width, singleWidth: width,
							itemWidth: view.itemWidth, itemHeight: baseH,
							left0: 0, left1: view.itemWidth + gap, lastLeft: 0, scale: baseScale, uniform: true,
						});
						top += (rowCount - cursor) * baseStep;
					}
					view.uniform = null;
					view.runs = runs;
					view.blockLayout = null;
					view.offsets = makeUniformOffsets(view);
					view.heights = null;
					view.lefts = null;
					view.scales = null;
					view.rowOffsets = null;
					view.rowHeights = null;
					view.rowWidths = null;
					view.gap = gap;
					view.total = Math.ceil(Math.max(0, top - gap));
					return;
				}
				if (rowCount >= LAYOUT_BLOCK_SIZE) {
					const heights = reuseFloat64(view.heights, count);
					const rowHeights = layout > 1 ? reuseFloat64(view.rowHeights, rowCount, heights) : heights;
					const lefts = layout > 1 ? reuseFloat64(view.lefts, count) : null;
					const scales = layout > 1 ? reuseFloat64(view.scales, count) : null;
					for (let rowIdx = 0; rowIdx < rowCount; rowIdx++) {
						const start = rowIdx * layout;
						const end = Math.min(count - 1, start + layout - 1);
						if (layout === 1) {
							const size = pageView.pageViewSize(pageView.pageInfo(start));
							const ratio = size.width > 0 && size.height > 0 ? size.height / size.width : 1 / 0.707;
							heights[start] = Math.max(1, width - 20) * ratio + 66;
							continue;
						}
						const innerWidth = Math.max(1, view.itemWidth - 20);
						let rowPaperHeight = 0;
						for (let index = start; index <= end; index++) {
							const size = pageView.pageViewSize(pageView.pageInfo(index));
							const valid = size && size.width > 0 && size.height > 0 && Number.isFinite(size.width) && Number.isFinite(size.height);
							const pageScale = valid ? innerWidth / size.width : 1;
							scales[index] = pageScale;
							rowPaperHeight = Math.max(rowPaperHeight, valid ? Math.max(1, size.height) * pageScale : innerWidth / 0.707);
						}
						const height = rowPaperHeight + 66;
						rowHeights[rowIdx] = height;
						for (let index = start; index <= end; index++) {
							const column = index - start;
							heights[index] = height;
							lefts[index] = column * (view.itemWidth + gap);
						}
					}
					const blockLayout = new BlockPrefixLayout(rowCount, rowHeights, null, gap);
					view.uniform = null;
					view.runs = null;
					view.blockLayout = blockLayout;
					view.offsets = makeUniformOffsets(view);
					view.heights = heights;
					view.lefts = lefts;
					view.scales = scales;
					view.rowOffsets = null;
					view.rowHeights = rowHeights;
					view.rowWidths = null;
					view.gap = gap;
					view.total = Math.ceil(blockLayout.total);
					return;
				}
				const offsets = reuseFloat64(view.offsets, count + 1);
				const heights = reuseFloat64(view.heights, count);
				const rowOffsets = layout > 1 ? reuseFloat64(view.rowOffsets, rowCount + 1, offsets) : offsets;
				const rowHeights = layout > 1 ? reuseFloat64(view.rowHeights, rowCount, heights) : heights;
				const lefts = layout > 1 ? reuseFloat64(view.lefts, count) : null;
				const scales = layout > 1 ? reuseFloat64(view.scales, count) : null;
				let top = 0;
				for (let rowIdx = 0; rowIdx < rowCount; rowIdx++) {
					const start = rowIdx * layout;
					const end = Math.min(count - 1, start + layout - 1);
					if (layout === 1) {
						const size = pageView.pageViewSize(pageView.pageInfo(start));
						const ratio = size.width > 0 && size.height > 0 ? size.height / size.width : 1 / 0.707;
						const h = Math.max(1, width - 20) * ratio + 66;
						heights[start] = h;
						offsets[start] = top;
						top += h + gap;
						continue;
					}
					const innerWidth = Math.max(1, view.itemWidth - 20);
					let rowPaperHeight = 0;
					for (let index = start; index <= end; index++) {
						const size = pageView.pageViewSize(pageView.pageInfo(index));
						const valid = size && size.width > 0 && size.height > 0 && Number.isFinite(size.width) && Number.isFinite(size.height);
						const pageScale = valid ? innerWidth / size.width : 1;
						scales[index] = pageScale;
						rowPaperHeight = Math.max(rowPaperHeight, valid ? Math.max(1, size.height) * pageScale : innerWidth / 0.707);
					}
					const height = rowPaperHeight + 66;
					rowOffsets[rowIdx] = top;
					rowHeights[rowIdx] = height;
					for (let index = start; index <= end; index++) {
						const column = index - start;
						offsets[index] = top;
						heights[index] = height;
						lefts[index] = column * (view.itemWidth + gap);
					}
					top += height + gap;
				}
				offsets[count] = top;
				rowOffsets[rowCount] = top;
				view.uniform = null;
				view.runs = null;
				view.blockLayout = null;
				view.offsets = offsets;
				view.heights = heights;
				view.lefts = lefts;
				view.scales = scales;
				view.rowOffsets = rowOffsets;
				view.rowHeights = rowHeights;
				view.rowWidths = null;
				view.gap = gap;
				view.total = Math.ceil(Math.max(0, top - gap));
			};
			let width = initialWidth;
			let willHaveScrollbar = hadScrollbar;
			measure(width);
			if (visible && scrollbarW > 0 && viewportHeight > 0) {
				willHaveScrollbar = view.total + inset + padBottom > viewportHeight + 0.5;
				if (willHaveScrollbar !== hadScrollbar) {
					const predictedWidth = Math.max(1, width + (willHaveScrollbar ? -scrollbarW : scrollbarW));
					if (Math.abs(predictedWidth - width) >= 1) {
						width = predictedWidth;
						measure(width);
					}
				}
			}
			if (width > 0) getRuntimeState(context.state).cachedThumbHostWidth = width;
			const extent = Math.min(SCROLL_SEGMENT_SIZE, view.total);
			const nextViewportWidth = viewportWidth > 0 ? Math.max(1, viewportWidth + (willHaveScrollbar === hadScrollbar ? 0 : (willHaveScrollbar ? -scrollbarW : scrollbarW))) : 0;
			view.host.classList.toggle("grouped-pages", context.state.pageLayout > 1);
			view.host.style.height = `${extent}px`;
			view.hostHeight = extent;
			pageView.syncVirtualWheel(view);
			for (const [index, button] of view.nodes) {
				pageView.layoutThumbnail(button, pageView.pageInfo(index));
			}
			const targetIndex = Math.max(0, Math.min(anchor.index, count - 1));
			const targetRow = rowMetrics(view, pageView.pageRowIndex(view, targetIndex));
			if (Number.isFinite(options?.initialScrollTop)) {
				const maxLogical = Math.max(0, view.total + padBottom - (viewportHeight || 0));
				view.pendingTop = Math.max(-inset, Math.min(maxLogical, options.initialScrollTop - inset));
			} else {
				view.pendingTop = (targetRow ? targetRow.top : 0) + anchor.offset;
			}
			if (visible) {
				if (nextViewportWidth > 0 && viewportHeight > 0) {
					view.viewportWidth = nextViewportWidth;
					view.viewportHeight = viewportHeight;
					view.scrollWidth = nextViewportWidth;
					view.scrollHeight = Math.max(viewportHeight, extent + inset + padBottom);
					view.inset = inset;
					view.padBottom = padBottom;
					view.metricsValid = true;
					pageView.syncPageWindow(view, view.pendingTop, { metricsReady: true });
				} else {
					captureViewportMetrics(view);
					pageView.syncPageWindow(view, view.pendingTop);
				}
				view.pendingTop = null;
				pageView.resetScrollTracker(view);
			}
		},

		thumbnailHostWidth() {
			if (context.el.pageList.clientWidth) return context.el.pageList.clientWidth;
			const navWidth = context.el.navigationContent.clientWidth;
			if (!navWidth) return 0;
			const metrics = getThumbStyleMetrics(context.state.thumbnailWindow, context.state.pageLayout);
			return Math.max(0, navWidth - metrics.padLeft - metrics.padRight);
		},

		syncThumbnailWindow(fromScroll = false) {
			const state = context.state;
			const view = state.thumbnailWindow;
			if (!view || !pageView.thumbnailsVisible()) return;
			const rt = getRuntimeState(state);
			if (fromScroll) {
				if (view.relativeScrollPending) armRelativeScrollTimer(view);
				const now = performance.now();
				const scrollTop = pageView.pageWindowTop(view);
				if (state.thumbLastScrollTime > 0) {
					const dt = Math.max(1, now - state.thumbLastScrollTime);
					const velocity = Math.abs(scrollTop - state.thumbLastScrollTop) / dt;
					const thumbRowH = view.uniform?.rowHeight || 200;
					if (velocity > Math.max(1.6, thumbRowH * 2.5 / 1000)) state.thumbFastScroll = true;
				}
				state.thumbLastScrollTop = scrollTop;
				state.thumbLastScrollTime = now;
				if (state.thumbFastScroll) {
					if (state.thumbScrollTimer) clearTimeout(state.thumbScrollTimer);
					const openSeq = state.openSeq, loadSeq = state.pageLoadSeq;
					state.thumbScrollTimer = setTimeout(() => {
						state.thumbScrollTimer = 0;
						if (openSeq !== context.state.openSeq || loadSeq !== context.state.pageLoadSeq) return;
						context.state.thumbFastScroll = false;
						context.state.thumbLastScrollTime = 0;
						if (!context.state.viewerFastScroll) {
							for (const index of context.state.visibleThumbnails) {
								const thumb = thumbPaper(context.state.thumbnailWindow?.nodes.get(index));
								if (thumb && !thumb.dataset.renderKey) pageView.renderThumbnail(index, openSeq);
							}
						}
						pageView.prunePageRenderQueue();
					}, THUMB_SETTLE_DELAY);
				}
			}
			const hostWidth = fromScroll
				? (rt.cachedThumbHostWidth || view.width || 0)
				: pageView.thumbnailHostWidth();
			if (!fromScroll && hostWidth > 0) rt.cachedThumbHostWidth = hostWidth;
			if (hostWidth && (Math.abs((view.width || 0) - hostWidth) >= 1 || view.rotation !== state.rotation || view.layout !== state.pageLayout)) pageView.layoutThumbnails();
			const hadPending = view.pendingTop !== null && view.pendingTop !== undefined;
			pageView.syncPageWindow(view, view.pendingTop ?? null);
			view.pendingTop = null;
			if (hadPending) pageView.resetScrollTracker(view);
			if (!state.thumbFastScroll && !state.viewerFastScroll) {
				const currentThumb = thumbPaper(view.nodes.get(state.pageIndex));
				if (currentThumb && !currentThumb.dataset.renderKey) pageView.renderThumbnail(state.pageIndex, state.openSeq);
				for (const index of state.visibleThumbnails) {
					const thumb = thumbPaper(view.nodes.get(index));
					if (thumb && !thumb.dataset.renderKey) pageView.renderThumbnail(index, state.openSeq);
				}
			}
			pageView.prunePageRenderQueue();
		},

		scheduleRevealThumbnail(index, immediate = false) {
			const state = context.state;
			const rt = getRuntimeState(state);
			if (state.revealThumbTimer) {
				clearTimeout(state.revealThumbTimer);
				state.revealThumbTimer = 0;
			}
			if (!immediate && (state.viewerFastScroll || state.viewerScrollTimer)) return;
			if (immediate || (!rt.syncingScroll && !state.scrollFrame)) {
				pageView.revealThumbnail(index);
				return;
			}
			const openSeq = state.openSeq;
			state.revealThumbTimer = setTimeout(() => {
				state.revealThumbTimer = 0;
				if (openSeq !== context.state.openSeq || context.state.viewerFastScroll || context.state.viewerScrollTimer) return;
				pageView.revealThumbnail(context.state.pageIndex);
			}, REVEAL_THUMB_DEBOUNCE);
		},

		consumeProgrammaticThumbScroll() {
			const rt = stateRuntime.get(context.state);
			if (!rt?.programmaticThumbScroll) return false;
			rt.programmaticThumbScroll = false;
			if (rt.programmaticThumbScrollFrame) {
				cancelAnimationFrame(rt.programmaticThumbScrollFrame);
				rt.programmaticThumbScrollFrame = 0;
			}
			return true;
		},

		revealThumbnail(index) {
			const state = context.state;
			const view = state.thumbnailWindow;
			if (!view || view.rowCount < 1 || !pageView.thumbnailsVisible()) return;
			const hostWidth = pageView.thumbnailHostWidth();
			if (hostWidth && (Math.abs((view.width || 0) - hostWidth) >= 1 || view.rotation !== state.rotation || view.layout !== state.pageLayout)) {
				pageView.layoutThumbnails();
			}
			ensureViewportMetrics(view);
			const inset = pageView.windowInset(view);
			const padBottom = pageView.windowPadBottom(view);
			const hasPending = view.pendingTop !== null && view.pendingTop !== undefined;
			const top = hasPending ? view.pendingTop : (view.logicalTop ?? pageView.pageWindowTop(view));
			const viewHeight = view.viewportHeight || context.el.navigationContent.clientHeight;
			const row = rowMetrics(view, pageView.pageRowIndex(view, index));
			if (!row) return;
			const start = row.top, end = row.top + row.height;
			let target = null;
			if (start - inset < top || end + padBottom > top + viewHeight) {
				target = start - inset < top
					? Math.floor(start - inset)
					: Math.min(start - inset, Math.ceil(end + padBottom - viewHeight));
			} else if (hasPending) {
				target = view.pendingTop;
			}
			view.pendingTop = null;
			if (target !== null) {
				const rt = getRuntimeState(state);
				const prevScrollTop = view.viewport.scrollTop;
				rt.programmaticThumbScroll = true;
				pageView.syncPageWindow(view, target);
				if (Math.abs(view.viewport.scrollTop - prevScrollTop) < 0.5) {
					rt.programmaticThumbScroll = false;
				} else {
					if (rt.programmaticThumbScrollFrame) cancelAnimationFrame(rt.programmaticThumbScrollFrame);
					rt.programmaticThumbScrollFrame = requestAnimationFrame(() => {
						rt.programmaticThumbScrollFrame = 0;
						rt.programmaticThumbScroll = false;
					});
				}
				if (state.thumbScrollTimer) {
					clearTimeout(state.thumbScrollTimer);
					state.thumbScrollTimer = 0;
				}
				state.thumbFastScroll = false;
				pageView.resetScrollTracker(view);
			}
			if (!state.thumbFastScroll && !state.viewerFastScroll) {
				const currentThumb = thumbPaper(view.nodes.get(index));
				if (currentThumb && !currentThumb.dataset.renderKey) pageView.renderThumbnail(index, state.openSeq);
			}
		},

		resetThumbnails() {
			clearThumbRefreshTimers();
			context.state.visibleThumbnails.clear();
			clearDetachedThumbs(context.state);
			if (context.state.thumbnailObserver) {
				context.state.thumbnailObserver.disconnect();
				context.state.thumbnailObserver = null;
			}
		},

		layoutThumbnail(button, page) {
			if (!page) {
				return;
			}
			const view = context.state.thumbnailWindow;
			const fallbackHeight = view ? itemHeight(view, page.index) || 180 : 180;
			button.style.height = `${fallbackHeight}px`;
			const valid = page.width > 0 && page.height > 0 && Number.isFinite(page.width) && Number.isFinite(page.height);
			const grouped = Boolean(view && view.columns > 1);
			if (!valid) {
				if (grouped) {
					const innerWidth = Math.max(1, (view.itemWidth || 90) - 20);
					button.style.width = `calc(50% - ${view.gap / 2}px)`;
					button.style.setProperty("--thumb-paper-width", `${innerWidth}px`);
					button.style.setProperty("--thumb-paper-height", `${Math.max(1, fallbackHeight - 66)}px`);
				} else {
					button.style.removeProperty("width");
					button.style.removeProperty("left");
					button.style.removeProperty("right");
					button.style.removeProperty("--thumb-paper-width");
					button.style.removeProperty("--thumb-paper-height");
				}
				button.style.setProperty("--thumb-ratio", "0.707 / 1");
				button.style.setProperty("--thumb-width", "100%");
				button.style.setProperty("--thumb-height", "100%");
				button.style.setProperty("--thumb-rotation", `${context.state.rotation}deg`);
				return;
			}
			const size = pageView.pageViewSize(page);
			if (grouped) {
				const scale = itemScale(view, page.index);
				button.style.width = `calc(50% - ${view.gap / 2}px)`;
				button.style.setProperty("--thumb-paper-width", `${size.width * scale}px`);
				button.style.setProperty("--thumb-paper-height", `${size.height * scale}px`);
			} else {
				button.style.removeProperty("width");
				button.style.removeProperty("left");
				button.style.removeProperty("right");
				button.style.removeProperty("--thumb-paper-width");
				button.style.removeProperty("--thumb-paper-height");
			}
			button.style.setProperty("--thumb-ratio", `${size.width} / ${size.height}`);
			button.style.setProperty("--thumb-width", `${page.width / size.width * 100}%`);
			button.style.setProperty("--thumb-height", `${page.height / size.height * 100}%`);
			button.style.setProperty("--thumb-rotation", `${context.state.rotation}deg`);
		},

		setThumbnailContent(container, svgText, index, openSeq = context.state.openSeq, page = null) {
			const renderKey = pageView.thumbRenderKey(index, openSeq);
			const resolvedPage = page || pageView.getThumbnailPage(index);
			const isPreviewPlaceholder = Boolean(resolvedPage?.previewOnly);
			const targetRenderKey = isPreviewPlaceholder ? `${renderKey}:preview` : renderKey;
			if (svgText && container.dataset.renderKey === renderKey) {
				return;
			}
			if (svgText && container.dataset.pendingRenderKey === renderKey) {
				return;
			}
			if (svgText && isPreviewPlaceholder && (container.dataset.previewKey === targetRenderKey || container.dataset.pendingRenderKey === targetRenderKey)) {
				return;
			}
			const prevNode = thumbSVGNode(container);
			if (!svgText) {
				if (prevNode) revokeThumbNode(prevNode);
				container._svgNode = null;
				delete container.dataset.renderKey;
				delete container.dataset.pendingRenderKey;
				delete container.dataset.previewKey;
				container.replaceChildren();
				container._page = null;
				container.classList.remove("error");
				container.classList.add("pending");
				container.textContent = String(index + 1);
				return;
			}
			const commitThumbNode = (node, pageObj) => {
				const oldNode = thumbSVGNode(container);
				container.classList.remove("pending", "error");
				container.replaceChildren(node);
				if (oldNode && oldNode !== node) revokeThumbNode(oldNode);
				container._svgNode = node;
				delete container.dataset.pendingRenderKey;
				if (isPreviewPlaceholder) {
					delete container.dataset.renderKey;
					container.dataset.previewKey = targetRenderKey;
				} else {
					delete container.dataset.previewKey;
					container.dataset.renderKey = renderKey;
				}
				container._page = pageObj;
			};
			const resetThumbError = () => {
				const curNode = thumbSVGNode(container);
				if (curNode) revokeThumbNode(curNode);
				container._svgNode = null;
				container._page = null;
				delete container.dataset.renderKey;
				delete container.dataset.pendingRenderKey;
				delete container.dataset.previewKey;
				container.replaceChildren();
				container.classList.remove("pending");
				container.classList.add("error");
				container.textContent = String(index + 1);
			};
			if (!isPreviewPlaceholder) {
				const detached = getDetachedThumbs(context.state);
				const cached = detached.get(index);
				if (cached && cached.renderKey === renderKey) {
					detached.delete(index);
					commitThumbNode(cached.svg, cached.page || resolvedPage);
					return;
				}
			}
			try {
				if (resolvedPage?.bitmapMode && resolvedPage.bitmapBytes?.byteLength > 0) {
					const blob = new Blob([resolvedPage.bitmapBytes], { type: resolvedPage.bitmapMime || "image/jpeg" });
					const blobUrl = URL.createObjectURL(blob);
					const img = document.createElement("img");
					img.className = "thumb-svg";
					img.decoding = "async";
					img.draggable = false;
					img.alt = "";
					img._blobUrl = blobUrl;
					let failed = false;
					let handled = false;
					const handleBitmapFail = () => {
						if (handled) return;
						handled = true;
						failed = true;
						const wasPending = container.dataset.pendingRenderKey === targetRenderKey;
						const wasMounted = img.parentNode === container || container._svgNode === img;
						if (wasPending) delete container.dataset.pendingRenderKey;
						revokeThumbNode(img);
						if (openSeq !== context.state.openSeq || !container.isConnected) return;
						if (wasMounted || wasPending) resetThumbError();
					};
					img.addEventListener("error", handleBitmapFail, { once: true });
					img.src = blobUrl;
					if (prevNode && typeof img.decode === "function") {
						container.dataset.pendingRenderKey = targetRenderKey;
						img.decode().then(() => {
							if (openSeq !== context.state.openSeq || !container.isConnected || container.dataset.pendingRenderKey !== targetRenderKey) {
								if (container.dataset.pendingRenderKey === targetRenderKey) delete container.dataset.pendingRenderKey;
								revokeThumbNode(img);
								return;
							}
							if (failed || !img.complete || img.naturalWidth <= 0) {
								handleBitmapFail();
								return;
							}
							commitThumbNode(img, resolvedPage);
						}, handleBitmapFail);
					} else {
						commitThumbNode(img, resolvedPage);
					}
					return;
				}
				if (svgText === "__bitmap__") {
					if (prevNode) revokeThumbNode(prevNode);
					container._svgNode = null;
					delete container.dataset.renderKey;
					delete container.dataset.pendingRenderKey;
					delete container.dataset.previewKey;
					container.replaceChildren();
					container._page = null;
					container.classList.remove("error");
					container.classList.add("pending");
					container.textContent = String(index + 1);
					return;
				}
				if (resolvedPage?.raster && resolvedPage.imageNames?.length === 1) {
					const imageEntry = context.state.svgImages.get(resolvedPage.imageNames[0]);
					if (imageEntry?.url) {
						const img = document.createElement("img");
						img.className = "thumb-svg";
						img.decoding = "async";
						img.draggable = false;
						img.alt = "";
						let failed = false;
						let handled = false;
						const handleRasterFail = () => {
							if (handled) return;
							handled = true;
							failed = true;
							const wasPending = container.dataset.pendingRenderKey === targetRenderKey;
							const wasMounted = img.parentNode === container || container._svgNode === img;
							if (wasPending) delete container.dataset.pendingRenderKey;
							if (openSeq !== context.state.openSeq || !container.isConnected) return;
							if (wasMounted || wasPending) resetThumbError();
						};
						img.addEventListener("error", handleRasterFail, { once: true });
						img.src = imageEntry.url;
						if (prevNode && typeof img.decode === "function") {
							container.dataset.pendingRenderKey = targetRenderKey;
							img.decode().then(() => {
								if (openSeq !== context.state.openSeq || !container.isConnected || container.dataset.pendingRenderKey !== targetRenderKey) {
									if (container.dataset.pendingRenderKey === targetRenderKey) delete container.dataset.pendingRenderKey;
									return;
								}
								if (failed || !img.complete || img.naturalWidth <= 0) {
									handleRasterFail();
									return;
								}
								commitThumbNode(img, resolvedPage);
							}, handleRasterFail);
						} else {
							commitThumbNode(img, resolvedPage);
						}
						return;
					}
				}
				if (canRenderThumbAsBlob(svgText, resolvedPage)) {
					const standalone = ensureStandaloneSVGMarkup(svgText);
					const blob = new Blob([standalone], { type: "image/svg+xml" });
					const blobUrl = URL.createObjectURL(blob);
					const img = document.createElement("img");
					img.className = "thumb-svg";
					img.decoding = "async";
					img.draggable = false;
					img.alt = "";
					img._blobUrl = blobUrl;
					let blobFailed = false;
					let blobHandled = false;
					const fallbackToInlineSVG = () => {
						if (blobHandled) return;
						blobHandled = true;
						blobFailed = true;
						const wasPending = container.dataset.pendingRenderKey === targetRenderKey;
						const wasMounted = img.parentNode === container || container._svgNode === img;
						if (wasPending) delete container.dataset.pendingRenderKey;
						revokeThumbNode(img);
						if (openSeq !== context.state.openSeq || !container.isConnected) return;
						if (!wasPending && !wasMounted) return;
						try {
							const fallback = createIsolatedThumbNode(pageView.parseSVG(svgText, `t${openSeq}-${index}`, context.state.svgImages, resolvedPage, { isolated: true }));
							commitThumbNode(fallback, resolvedPage);
						} catch {
							resetThumbError();
						}
					};
					img.addEventListener("error", fallbackToInlineSVG, { once: true });
					img.src = blobUrl;
					if (prevNode && typeof img.decode === "function") {
						container.dataset.pendingRenderKey = targetRenderKey;
						img.decode().then(() => {
							if (openSeq !== context.state.openSeq || !container.isConnected || container.dataset.pendingRenderKey !== targetRenderKey) {
								if (container.dataset.pendingRenderKey === targetRenderKey) delete container.dataset.pendingRenderKey;
								revokeThumbNode(img);
								return;
							}
							if (blobFailed || !img.complete || img.naturalWidth <= 0) {
								fallbackToInlineSVG();
								return;
							}
							commitThumbNode(img, resolvedPage);
						}, fallbackToInlineSVG);
					} else {
						commitThumbNode(img, resolvedPage);
					}
					return;
				}
				const isolated = createIsolatedThumbNode(pageView.parseSVG(svgText, `t${openSeq}-${index}`, context.state.svgImages, resolvedPage, { isolated: true }));
				commitThumbNode(isolated, resolvedPage);
			} catch {
				resetThumbError();
			}
		},

		observeThumbnail(button, index, openSeq = context.state.openSeq) {
			if (!button) return;
			const observer = pageView.thumbnailObserver();
			if (observer) {
				observer.observe(button);
			}
			if (!context.state.viewerFastScroll && pageView.thumbnailsVisible() && (index === context.state.pageIndex || !observer)) {
				if (!observer) context.state.visibleThumbnails.add(index);
				pageView.renderThumbnail(index, openSeq);
			}
		},

		thumbnailObserver() {
			if (!("IntersectionObserver" in window)) {
				return null;
			}
			if (!context.state.thumbnailObserver) {
				const openSeq = context.state.openSeq;
				context.state.thumbnailObserver = new IntersectionObserver((entries) => {
					if (openSeq !== context.state.openSeq || !pageView.thumbnailsVisible()) {
						return;
					}
					for (const entry of entries) {
						const index = Number.parseInt(entry.target.dataset.pageIndex, 10);
						if (context.state.thumbnailWindow && context.state.thumbnailWindow.nodes.get(index) !== entry.target) continue;
						if (!entry.isIntersecting) {
							context.state.visibleThumbnails.delete(index);
							getRuntimeState(context.state).thumbPresentQueue.delete(index);
							const thumb = thumbPaper(entry.target);
							if (thumb?.dataset.renderKey || thumbSVGNode(thumb)) {
								pageView.detachThumbnailSVG(thumb, index);
								pageView.setThumbnailContent(thumb, "", index, openSeq);
							}
							continue;
						}
						context.state.visibleThumbnails.add(index);
						if (!context.state.viewerFastScroll && pageView.thumbnailsVisible()) pageView.renderThumbnail(index, openSeq);
					}
					pageView.prunePageRenderQueue();
					pageView.scheduleTrimPageCache();
				}, {
					root: context.el.navigationContent,
					rootMargin: "180px 0px",
				});
			}
			return context.state.thumbnailObserver;
		},

		async renderThumbnail(index, openSeq = context.state.openSeq) {
			const state = context.state;
			const loadSeq = state.pageLoadSeq;
			const current = () => openSeq === context.state.openSeq && loadSeq === context.state.pageLoadSeq;
			if (!current() || !state.doc || !pageView.thumbnailsVisible() || state.viewerFastScroll) {
				return;
			}
			const cachedSVG = pageView.getThumbnailSVG(index, state);
			if (cachedSVG) {
				await pageView.queueThumbPresentation(index, openSeq);
				return;
			}
			const previewPage = pageView.getThumbnailPage(index, state, true);
			if (previewPage?.previewOnly && hasPageVisual(previewPage)) {
				const thumb = thumbPaper(state.thumbnailWindow?.nodes.get(index));
				if (thumb && !thumb.dataset.renderKey && !thumbSVGNode(thumb)) {
					const previewText = previewPage.bitmapMode ? (previewPage.bitmapBytes?.byteLength > 0 ? "__bitmap__" : "") : (previewPage.svg || "");
					if (previewText) pageView.setThumbnailContent(thumb, previewText, index, openSeq, previewPage);
				}
			}
			if (state.thumbFastScroll && index !== state.pageIndex) return;
			try {
				const page = await pageView.loadPageData(index, { openSeq, priority: 5, preview: true, view: true });
				if (!current() || !page || context.state.viewerFastScroll) {
					return;
				}
				await pageView.queueThumbPresentation(index, openSeq);
				if (!current()) return;
				pageView.scheduleTrimPageCache();
			} catch (err) {
				if (err?.name === "AbortError" || !current()) return;
				pageView.markThumbnailError(index);
			}
		},

		updateThumbnail(index, openSeq = context.state.openSeq) {
			if (openSeq !== context.state.openSeq || !pageView.thumbnailsVisible() || (context.state.thumbnailObserver && !context.state.visibleThumbnails.has(index) && index !== context.state.pageIndex)) {
				return;
			}
			const thumb = thumbPaper(context.state.thumbnailWindow?.nodes.get(index))
				|| context.el.pageList.querySelector(`[data-page-index="${index}"] .thumb-paper`);
			if (thumb) {
				const page = pageView.getThumbnailPage(index);
				const thumbText = page?.bitmapMode ? (page.bitmapBytes?.byteLength > 0 ? "__bitmap__" : "") : (page?.svg || "");
				pageView.setThumbnailContent(thumb, thumbText, index, openSeq, page);
			}
		},

		scheduleThumbnailRefresh(index, openSeq = context.state.openSeq, immediate = false) {
			const state = context.state;
			deleteDetachedThumb(getDetachedThumbs(state), index);
			const existing = thumbRefreshTimers.get(index);
			if (existing) {
				clearTimeout(existing.timer);
				if (existing.idle && typeof cancelIdleCallback === "function") cancelIdleCallback(existing.idle);
				thumbRefreshTimers.delete(index);
			}
			const thumb = thumbPaper(state.thumbnailWindow?.nodes.get(index))
				|| context.el.pageList.querySelector(`[data-page-index="${index}"] .thumb-paper`);
			if (!thumb) return;
			delete thumb.dataset.renderKey;
			delete thumb.dataset.pendingRenderKey;
			delete thumb.dataset.previewKey;
			const visible = pageView.thumbnailsVisible()
				&& (!state.thumbnailObserver || state.visibleThumbnails.has(index) || index === state.pageIndex);
			if (!visible) return;
			if (immediate && pageView.getThumbnailSVG(index)) {
				pageView.queueThumbPresentation(index, openSeq);
				return;
			}
			const entry = { timer: 0, idle: 0 };
			const run = () => {
				if (thumbRefreshTimers.get(index) === entry) thumbRefreshTimers.delete(index);
				if (openSeq !== context.state.openSeq) return;
				if (!pageView.getThumbnailSVG(index)) pageView.renderThumbnail(index, openSeq);
				else pageView.queueThumbPresentation(index, openSeq);
			};
			entry.timer = setTimeout(() => {
				entry.timer = 0;
				if (typeof requestIdleCallback === "function") entry.idle = requestIdleCallback(run, { timeout: 250 });
				else run();
			}, 120);
			thumbRefreshTimers.set(index, entry);
		},

		markThumbnailError(index) {
			const thumb = thumbPaper(context.state.thumbnailWindow?.nodes.get(index))
				|| context.el.pageList.querySelector(`[data-page-index="${index}"] .thumb-paper`);
			if (thumb) {
				const prevNode = thumbSVGNode(thumb);
				if (prevNode) revokeThumbNode(prevNode);
				thumb._svgNode = null;
				thumb._page = null;
				delete thumb.dataset.renderKey;
				delete thumb.dataset.pendingRenderKey;
				delete thumb.dataset.previewKey;
				thumb.classList.add("error");
				thumb.textContent = String(index + 1);
			}
		},

		setContinuous(continuous) {
			context.state.continuous = continuous;
			context.el.pageFrame.classList.toggle("continuous", context.state.continuous);
			context.el.continuousButton.setAttribute("data-pressed", String(context.state.continuous));
			pageView.invalidateWindowMetrics(context.state.pageWindow);
		},

		async toggleContinuous() {
			const tab = context.documentTab(), state = tab.state;
			if (!state.doc || document.body.hasAttribute("data-busy")) return;
			const sessionSeq = state.sessionSeq;
			if (hasPendingEdit() && (!await commitPendingEdit(tab) || !context.isForegroundDocument(tab) || sessionSeq !== state.sessionSeq || !state.doc || document.body.hasAttribute("data-busy"))) return;
			pageView.flushScalePreview();
			const anchor = state.fitMode !== "height" ? pageView.scaleAnchor() : null;
			pageView.setContinuous(!state.continuous);
			context.clearRegionHighlights();
			if (state.fitMode === "free") {
				pageView.updateFitSpace();
				if (state.pageWindow) pageView.layoutPages({ anchor });
				else pageView.restoreScaleAnchor(anchor);
			} else {
				const page = pageView.currentPageInfo();
				if (page) {
					pageView.setScale(pageView.fitPageScale(page, state.fitMode), false, state.fitMode, {
						forceLayout: true,
						anchor: state.fitMode === "width" ? anchor : null,
						scrollToCurrent: state.fitMode !== "width" || !anchor,
					});
				}
			}
		},

		rotatePages() {
			if (document.body.hasAttribute("data-busy")) {
				return;
			}
			if (hasPendingEdit()) {
				deferAfterPendingEdit(context.documentTab(), () => pageView.rotatePages());
				return;
			}
			pageView.flushScalePreview();
			const anchor = context.state.fitMode !== "height" ? pageView.scaleAnchor() : null;
			context.state.rotation = (context.state.rotation + 90) % 360;
			context.canvasEditor?.invalidateRects?.();
			context.clearRegionHighlights();
			context.el.viewerPanel.classList.remove("single-page-fits-height");
			if (context.state.fitMode === "free") {
				pageView.updateFitSpace();
				pageView.layoutPages({ anchor });
			} else {
				const page = pageView.currentPageInfo();
				if (page) {
					pageView.setScale(pageView.fitPageScale(page, context.state.fitMode), false, context.state.fitMode, {
						forceLayout: true,
						anchor: context.state.fitMode !== "height" ? anchor : null,
						scrollToCurrent: context.state.fitMode === "height" || !anchor,
					});
				} else {
					pageView.layoutPages();
				}
			}
			pageView.layoutThumbnails();
			if (pageView.thumbnailsVisible()) pageView.revealThumbnail(context.state.pageIndex);
			context.onRotate?.();
		},

		pageViewSize(page) {
			return context.state.rotation % 180 ? { width: page.height, height: page.width } : page;
		},

		togglePan() {
			if (document.body.hasAttribute("data-busy")) {
				return;
			}
			pageView.setPan(!context.state.panMode);
		},

		updatePanControl() {
			context.el.viewerPanel.classList.toggle("pan-mode", context.state.panMode);
			context.el.panButton.setAttribute("data-pressed", String(context.state.panMode));
		},

		setPan(enabled) {
			pageView.endPan();
			context.state.panMode = enabled;
			pageView.updatePanControl();
			context.updateEditorTools();
		},

		startPan(event) {
			if (!context.state.panMode || !context.state.doc || event.pointerType !== "mouse" || event.button !== 0 || document.body.hasAttribute("data-busy") || event.target.closest("button, a:not(.page-link)")) {
				return;
			}
			const rect = context.el.viewerPanel.getBoundingClientRect();
			if (event.clientX >= rect.left + context.el.viewerPanel.clientWidth || event.clientY >= rect.top + context.el.viewerPanel.clientHeight) {
				return;
			}
			event.preventDefault();
			pageView.resetRelativeScroll();
			context.state.pan = {
				id: event.pointerId,
				x: event.clientX + context.el.viewerPanel.scrollLeft,
				y: event.clientY + (context.state.pageWindow ? pageView.pageWindowTop(context.state.pageWindow) : context.el.viewerPanel.scrollTop),
				clientX: event.clientX,
				clientY: event.clientY,
				dirty: false,
				frame: 0,
			};
			try { context.el.viewerPanel.setPointerCapture(event.pointerId); } catch {}
			context.el.viewerPanel.classList.add("panning");
			context.canvasEditor.focus();
		},

		applyPan(pan) {
			if (!pan || !pan.dirty) return;
			pan.dirty = false;
			context.el.viewerPanel.scrollLeft = pan.x - pan.clientX;
			if (context.state.pageWindow) {
				pageView.syncPageWindow(context.state.pageWindow, pan.y - pan.clientY);
				pageView.schedulePageSync();
			} else {
				context.el.viewerPanel.scrollTop = pan.y - pan.clientY;
			}
		},

		movePan(event) {
			const pan = context.state.pan;
			if (!pan || event.pointerId !== pan.id) {
				return;
			}
			if (event.pointerType !== "touch" && typeof event.buttons === "number" && (event.buttons & 1) === 0) {
				pageView.endPan(event);
				return;
			}
			pan.clientX = event.clientX;
			pan.clientY = event.clientY;
			pan.dirty = true;
			if (pan.frame) return;
			pan.frame = requestAnimationFrame(() => {
				pan.frame = 0;
				if (context.state.pan !== pan) return;
				pageView.applyPan(pan);
			});
		},

		endPan(event) {
			const pan = context.state.pan;
			if (!pan || (event && event.pointerId !== pan.id)) {
				return;
			}
			if (pan.frame) {
				cancelAnimationFrame(pan.frame);
				pan.frame = 0;
			}
			if (pan.dirty) pageView.applyPan(pan);
			context.state.pan = null;
			pageView.resetRelativeScroll();
			context.el.viewerPanel.classList.remove("panning");
			if (context.el.viewerPanel.hasPointerCapture?.(pan.id)) {
				try { context.el.viewerPanel.releasePointerCapture(pan.id); } catch {}
			}
		},

		fitWidth(updateStatus = true) {
			if (updateStatus !== false && hasPendingEdit()) {
				deferAfterPendingEdit(context.documentTab(), () => pageView.fitWidth(true));
				return;
			}
			const page = pageView.currentPageInfo();
			if (!page) {
				return;
			}
			pageView.setScale(pageView.fitWidthScale(page), updateStatus, "width", { scrollToCurrent: Boolean(updateStatus) });
		},

		fitWidthScale(page) {
			return pageView.fitPageScale(page, "width");
		},

		fitPageScale(page, mode) {
			const doc = context.state.doc;
			const pageCount = doc?.pageCount || 0;
			const layout = context.state.pageLayout;
			const rotation = context.state.rotation || 0;
			const size = layout > 1 ? pageView.pageGroupSize(page.index) : pageView.pageViewSize(page);
			const width = Math.max(1, size.width * MM_TO_PX), height = Math.max(1, size.height * MM_TO_PX);
			const space = pageView.pageSpace(), gap = layout > 1 && !context.state.continuous ? PAGE_LAYOUT_GAP : 0;
			const singleMode = layout === 1;
			let cacheByConfig = doc ? docFitBuckets.get(doc) : null;
			const cacheKey = `${pageCount}|${layout}|${rotation}|${gap}`;
			let summary = cacheByConfig?.get(cacheKey);
			if (!summary) {
				const bucketMap = new Map();
				const addBucket = (itemWidth, itemHeight, itemGap, count) => {
					if (!(count > 0)) return;
					const key = `${Math.round(itemWidth * 100)}|${Math.round(itemHeight * 100)}|${itemGap}`;
					const prev = bucketMap.get(key);
					if (prev) prev.count += count;
					else bucketMap.set(key, { width: itemWidth, height: itemHeight, gap: itemGap, count });
				};
				let maxGroupWidth = 0, maxGroupGap = 0, maxGroupHeight = 0, contentHeight = 0, rowCount = 0;
				const sparse = getSparseSizes(doc);
				const rawBuckets = singleMode && Array.isArray(doc?.pageSizeBuckets) && doc.pageSizeBuckets.length > 0 ? doc.pageSizeBuckets : null;
				if (rawBuckets) {
					rowCount = pageCount;
					for (let i = 0; i < rawBuckets.length; i++) {
						const b = rawBuckets[i];
						if (!b || !(b.count > 0)) continue;
						const viewSz = pageView.pageViewSize(b);
						addBucket(Math.max(1, viewSz.width * MM_TO_PX), Math.max(1, viewSz.height * MM_TO_PX), 0, b.count);
					}
				} else if (sparse) {
					const defSize = pageView.pageViewSize(sparse.base);
					const defW = Math.max(1, defSize.width * MM_TO_PX), defH = Math.max(1, defSize.height * MM_TO_PX);
					rowCount = Math.ceil(pageCount / layout);
					if (singleMode) {
						const defaultCount = Math.max(0, pageCount - sparse.overrides.size);
						addBucket(defW, defH, 0, defaultCount);
						for (const ov of sparse.overrides.values()) {
							const item = pageView.pageViewSize(ov);
							addBucket(Math.max(1, item.width * MM_TO_PX), Math.max(1, item.height * MM_TO_PX), 0, 1);
						}
					} else {
						const overrideStarts = new Set();
						for (const idx of sparse.overrides.keys()) {
							overrideStarts.add(Math.floor(idx / layout) * layout);
						}
						const hasTrailingSingle = pageCount > 0 && pageCount % layout !== 0;
						const lastRowStart = hasTrailingSingle ? (rowCount - 1) * layout : -1;
						if (hasTrailingSingle && !overrideStarts.has(lastRowStart)) {
							overrideStarts.add(lastRowStart);
						}
						const defaultRowCount = Math.max(0, rowCount - overrideStarts.size);
						if (defaultRowCount > 0) {
							const pairW = defW * 2, pairGap = gap;
							maxGroupWidth = pairW;
							maxGroupGap = pairGap;
							maxGroupHeight = Math.max(maxGroupHeight, defH);
							contentHeight = defH * defaultRowCount;
							addBucket(pairW, defH, pairGap, defaultRowCount);
						}
						for (const start of overrideStarts) {
							const item = pageView.pageGroupSize(start);
							const itemWidth = Math.max(1, item.width * MM_TO_PX), itemHeight = Math.max(1, item.height * MM_TO_PX);
							const itemGap = item.count > 1 ? gap : 0;
							addBucket(itemWidth, itemHeight, itemGap, 1);
							if (itemWidth + itemGap > maxGroupWidth + maxGroupGap) {
								maxGroupWidth = itemWidth;
								maxGroupGap = itemGap;
							}
							maxGroupHeight = Math.max(maxGroupHeight, itemHeight);
							contentHeight += itemHeight;
						}
					}
				} else {
					for (let index = 0; index < pageCount; index += layout) {
						const item = layout > 1 ? pageView.pageGroupSize(index) : pageView.pageViewSize(pageView.pageInfo(index));
						const itemWidth = Math.max(1, item.width * MM_TO_PX), itemHeight = Math.max(1, item.height * MM_TO_PX);
						const itemGap = layout > 1 && item.count > 1 ? gap : 0;
						addBucket(itemWidth, itemHeight, itemGap, 1);
						rowCount++;
						if (!singleMode) {
							if (itemWidth + itemGap > maxGroupWidth + maxGroupGap) {
								maxGroupWidth = itemWidth;
								maxGroupGap = itemGap;
							}
							maxGroupHeight = Math.max(maxGroupHeight, itemHeight);
							contentHeight += itemHeight;
						}
					}
				}
				summary = { items: [...bucketMap.values()], rowCount, maxGroupWidth, maxGroupGap, maxGroupHeight, contentHeight };
				if (doc) {
					if (!cacheByConfig) {
						cacheByConfig = new Map();
						docFitBuckets.set(doc, cacheByConfig);
					}
					if (cacheByConfig.size >= 16) cacheByConfig.clear();
					cacheByConfig.set(cacheKey, summary);
				}
			}
			const { items, rowCount, maxGroupWidth, maxGroupGap, contentHeight } = summary;
			const maxGroupHeight = Math.max(height, summary.maxGroupHeight);
			const fitTargetHeight = !singleMode && context.state.continuous ? maxGroupHeight : height;
			const scrollbar = pageView.scrollbarWidth();
			const viewport = context.el.viewerPanel.getBoundingClientRect();
			let vertical = false, horizontal = false, scale = 1, maxPageWidth = 0;
			for (let pass = 0; pass < 3; pass++) {
				const availableWidth = Math.max(1, viewport.width - (vertical ? scrollbar : 0));
				const availableHeight = Math.max(1, viewport.height - (horizontal ? scrollbar : 0));
				maxPageWidth = Math.max(1, availableWidth - space * 2);
				if (singleMode) {
					scale = Math.min(4, maxPageWidth / width);
					if (mode === "height") scale = Math.min(scale, Math.max(1, availableHeight - space * 2) / height);
				} else {
					scale = 4;
					for (let i = 0; i < items.length; i++) {
						const item = items[i];
						scale = Math.min(scale, Math.max(1, availableWidth - space * 2 - item.gap) / item.width);
					}
					if (mode === "height") scale = Math.min(scale, Math.max(1, availableHeight - space * 2) / fitTargetHeight);
				}
				const blockSpace = context.state.continuous ? 0 : Math.max(space, (availableHeight - fitTargetHeight * scale) / 2);
				const rowGap = context.state.continuous ? 0 : Math.max(gap, blockSpace + 2);
				let totalHeight = contentHeight * scale;
				let nextHorizontal = !singleMode && maxGroupWidth * scale + maxGroupGap + space * 2 > availableWidth + 0.5;
				if (singleMode) {
					totalHeight = 0;
					for (let i = 0; i < items.length; i++) {
						const item = items[i];
						const itemScale = mode === "width" ? Math.min(4, maxPageWidth / item.width) : Math.min(scale, maxPageWidth / item.width);
						totalHeight += item.height * itemScale * item.count;
					}
					nextHorizontal = false;
				}
				const nextVertical = totalHeight + rowGap * Math.max(0, rowCount - 1) + blockSpace * 2 > availableHeight + 0.5;
				if ((!nextVertical || vertical) && (!nextHorizontal || horizontal)) break;
				vertical ||= nextVertical;
				horizontal ||= nextHorizontal;
			}
			if (singleMode && mode === "height") heightFitWidthLimit = maxPageWidth;
			if (singleMode && mode === "width") widthFitTarget = maxPageWidth;
			return scale;
		},

		fitHeight(updateStatus = true) {
			if (updateStatus !== false && hasPendingEdit()) {
				deferAfterPendingEdit(context.documentTab(), () => pageView.fitHeight(true));
				return;
			}
			const page = pageView.currentPageInfo();
			if (!page) {
				return;
			}
			pageView.setScale(pageView.fitPageScale(page, "height"), updateStatus, "height", { scrollToCurrent: Boolean(updateStatus) });
		},

		applyFit(updateStatus = true) {
			if (context.state.fitMode === "height") {
				pageView.fitHeight(updateStatus);
				return;
			}
			if (context.state.fitMode === "width") {
				pageView.fitWidth(updateStatus);
			} else {
				context.updateControls();
			}
		},

		isZoomPreviewScrollNoise() {
			const rt = stateRuntime.get(context.state);
			return Boolean(rt?.zoomSession);
		},

		flushScalePreview() {
			const rt = getRuntimeState(context.state);
			const session = rt.zoomSession;
			if (!session) return false;
			const { targetScale, anchor } = session;
			pageView.setScale(targetScale, true, "free", { anchor, fromZoomPreview: true });
			return true;
		},

		previewScale(nextScale, options = null) {
			if (!context.state.doc) return;
			const state = context.state;
			const rt = getRuntimeState(state);
			const clamped = Math.min(4, Math.max(0.2, nextScale));
			if (hasPendingEdit()) {
				rt.pendingScale = clamped;
				context.el.zoomLabel.textContent = `${Math.round(clamped * 100)}%`;
				deferAfterPendingEdit(context.documentTab(), () => {
					const target = rt.pendingScale;
					rt.pendingScale = null;
					if (target !== null && state === context.state && state.doc) {
						pageView.setScale(target, true, "free");
					}
				});
				return;
			}
			rt.pendingScale = null;
			const currentBase = rt.zoomSession ? rt.zoomSession.baseScale : pageView.pageScale(pageView.currentPageInfo());
			if (!rt.zoomSession) {
				const hasPoint = Number.isFinite(options?.clientX) && Number.isFinite(options?.clientY);
				const anchor = pageView.scaleAnchor(0.45, hasPoint ? options : null);
				const viewer = context.el.viewerPanel;
				const view = state.pageWindow;
				let originX = 0, originY = 0;
				const shells = [];
				if (view && view.rowCount > 0) {
					ensureViewportMetrics(view);
					const scrollW = view.scrollWidth || viewer.scrollWidth;
					const inlineSpace = view.pageSpace ?? pageView.pageSpace();
					const hostLeft = Math.max(inlineSpace, (scrollW - view.hostWidth) / 2);
					const viewWidth = view.viewportWidth || viewer.clientWidth;
					const viewHeight = view.viewportHeight || viewer.clientHeight;
					const vRect = hasPoint ? (rt.viewerRectValid && rt.viewerRect ? rt.viewerRect : (rt.viewerRect = viewer.getBoundingClientRect(), rt.viewerRectValid = true, rt.viewerRect)) : null;
					const localX = hasPoint ? options.clientX - (vRect.left + viewer.clientLeft) : viewWidth * 0.5;
					const localY = hasPoint ? options.clientY - (vRect.top + viewer.clientTop) : viewHeight * 0.45;
					const viewTop = view.logicalTop ?? pageView.pageWindowTop(view);
					originX = viewer.scrollLeft + localX - hostLeft;
					originY = viewTop - view.origin + localY;
					const extent = Math.min(SCROLL_SEGMENT_SIZE, view.total);
					const grouped = view.columns > 1;
					const pad = viewHeight * 0.5;
					for (const [idx, shell] of view.nodes) {
						const top = itemOffset(view, idx);
						const h = itemHeight(view, idx);
						if (top + h < viewTop - pad || top > viewTop + viewHeight + pad) continue;
						const x0 = grouped ? itemLeft(view, idx) : Math.max(0, (view.hostWidth - itemWidth(view, idx)) / 2);
						const y0 = Math.max(-h, Math.min(extent, top - view.origin));
						const baseTransform = shell.style.transform || `translate3d(${x0}px, ${y0}px, 0)`;
						shell.style.transformOrigin = "0 0";
						shells.push({ shell, x0, y0, baseTransform, virtual: true });
					}
				} else {
					const vRect = rt.viewerRectValid && rt.viewerRect ? rt.viewerRect : (rt.viewerRect = viewer.getBoundingClientRect(), rt.viewerRectValid = true, rt.viewerRect);
					const viewWidth = viewer.clientWidth || 1;
					const viewHeight = viewer.clientHeight || 1;
					const targetClientX = hasPoint ? options.clientX : (vRect.left + viewer.clientLeft + viewWidth * 0.5);
					const targetClientY = hasPoint ? options.clientY : (vRect.top + viewer.clientTop + viewHeight * 0.45);
					const children = context.el.svgHost.children;
					for (let i = 0; i < children.length; i++) {
						const shell = children[i];
						if (!shell.classList?.contains("page-shell")) continue;
						const sRect = shell.getBoundingClientRect();
						const baseTransform = shell.style.transform || "";
						shell.style.transformOrigin = `${targetClientX - sRect.left}px ${targetClientY - sRect.top}px`;
						shells.push({ shell, x0: 0, y0: 0, baseTransform, virtual: false });
					}
				}
				rt.zoomSession = {
					baseScale: Math.max(0.05, currentBase),
					targetScale: clamped,
					anchor,
					originX,
					originY,
					shells,
					frame: 0,
					timer: 0,
					openSeq: state.openSeq,
				};
			} else {
				rt.zoomSession.targetScale = clamped;
			}
			const session = rt.zoomSession;
			context.el.zoomLabel.textContent = `${Math.round(clamped * 100)}%`;
			if (!session.frame) {
				session.frame = requestAnimationFrame(() => {
					session.frame = 0;
					if (rt.zoomSession !== session || state !== context.state || session.openSeq !== state.openSeq) return;
					const ratio = session.targetScale / session.baseScale;
					const ox = session.originX, oy = session.originY;
					const shells = session.shells;
					for (let i = 0; i < shells.length; i++) {
						const item = shells[i];
						if (item.virtual) {
							const nx = ox + (item.x0 - ox) * ratio;
							const ny = oy + (item.y0 - oy) * ratio;
							item.shell.style.transform = `translate3d(${nx}px, ${ny}px, 0) scale(${ratio})`;
						} else {
							item.shell.style.transform = `scale(${ratio})`;
						}
					}
					context.canvasEditor?.invalidateRects?.();
				});
			}
			if (session.timer) clearTimeout(session.timer);
			session.timer = setTimeout(() => {
				session.timer = 0;
				if (rt.zoomSession !== session || state !== context.state || session.openSeq !== state.openSeq) return;
				pageView.flushScalePreview();
			}, options?.delay ?? SCALE_COMMIT_DELAY);
		},

		stepScale(delta, options = null) {
			if (!context.state.doc) return;
			const rt = getRuntimeState(context.state);
			const current = rt.pendingScale ?? (rt.zoomSession ? rt.zoomSession.targetScale : pageView.pageScale(pageView.currentPageInfo()));
			pageView.previewScale(current + delta, options);
		},

		setScale(nextScale, updateStatus = true, fitMode = "free", options = null) {
			const hadZoomPreview = Boolean(options?.fromZoomPreview || stateRuntime.get(context.state)?.zoomSession);
			if (updateStatus !== false && hasPendingEdit()) {
				const rt = stateRuntime.get(context.state);
				if (rt?.zoomSession?.timer) {
					clearTimeout(rt.zoomSession.timer);
					rt.zoomSession.timer = 0;
				}
				deferAfterPendingEdit(context.documentTab(), () => pageView.setScale(nextScale, true, fitMode, options));
				return;
			}
			const anchor = options && "anchor" in options
				? options.anchor
				: (updateStatus && fitMode === "free" ? pageView.scaleAnchor() : null);
			const scrollToCurrent = Boolean(options?.scrollToCurrent);
			const scale = Math.min(4, fitMode === "free" ? Math.max(0.2, nextScale) : nextScale);
			if (fitMode !== "height" || context.state.pageLayout > 1) heightFitWidthLimit = 0;
			if (fitMode !== "width" || context.state.pageLayout > 1) widthFitTarget = 0;
			const layoutChanged = Boolean(options?.forceLayout) || scale !== context.state.scale || fitMode !== context.state.fitMode
				|| heightFitWidthLimit !== appliedHeightFitWidthLimit || widthFitTarget !== appliedWidthFitTarget;
			appliedHeightFitWidthLimit = heightFitWidthLimit;
			appliedWidthFitTarget = widthFitTarget;
			context.state.fitMode = fitMode;
			context.state.scale = scale;
			if (layoutChanged) context.canvasEditor?.invalidateRects?.();
			const state = context.state;
			const viewer = context.el.viewerPanel;
			const view = state.pageWindow;
			const rt = getRuntimeState(state);
			const baseClientW = view?.metricsValid && view.viewportWidth > 0 ? view.viewportWidth : viewer.clientWidth;
			const baseClientH = view?.metricsValid && view.viewportHeight > 0 ? view.viewportHeight : viewer.clientHeight;
			const baseScrollW = view?.metricsValid && view.scrollWidth > 0 ? view.scrollWidth : viewer.scrollWidth;
			const baseScrollH = view?.metricsValid && view.scrollHeight > 0 ? view.scrollHeight : viewer.scrollHeight;
			const inlineSpace = pageView.pageSpace();
			const scrollbar = pageView.scrollbarWidth();
			const hadVScroll = baseScrollH > baseClientH + 0.5;
			const hadHScroll = baseScrollW > baseClientW + 0.5;
			const fullW = baseClientW + (hadVScroll ? scrollbar : 0);
			const fullH = baseClientH + (hadHScroll ? scrollbar : 0);
			const page = pageView.currentPageInfo();
			const computeFitMetrics = clientH => {
				if (!page || fitMode === "free") {
					const block = state.continuous ? 0 : inlineSpace;
					const gap = state.continuous ? 0 : Math.max(state.pageLayout > 1 ? PAGE_LAYOUT_GAP : 0, inlineSpace + 2);
					return { blockSpace: block, gap, fitGap: null };
				}
				const group = state.pageLayout > 1 ? pageView.pageGroupSize() : null;
				const height = group ? group.height * MM_TO_PX * scale
					: Math.max(1, pageView.pageViewSize(page).height * MM_TO_PX * pageView.pageScale(page));
				const space = state.continuous ? 0 : Math.max(inlineSpace, (clientH - height) / 2);
				const fitGap = state.continuous ? 0 : space + 2;
				return {
					blockSpace: space,
					gap: state.continuous ? 0 : Math.max(state.pageLayout > 1 ? PAGE_LAYOUT_GAP : 0, fitGap),
					fitGap,
				};
			};
			let predClientW = baseClientW;
			let predClientH = baseClientH;
			let fitMetrics = computeFitMetrics(predClientH);
			let estimatedHostW = view?.hostWidth || 0;
			let estimatedTotal = view?.total || 0;
			if (state.doc && fullW > 0 && fullH > 0) {
				const count = state.doc.pageCount || 0;
				const layout = state.pageLayout;
				const rowCount = Math.ceil(count / layout);
				const spacing = layout > 1 && !state.continuous ? PAGE_LAYOUT_GAP : 0;
				const sample = page || pageSizeAt(state.doc, 0);
				if (sample) {
					const sampleSize = pageView.pageViewSize(sample);
					const sampleScale = layout > 1 ? scale : pageView.pageScale(sample, scale, fitMode,
						fitMode === "width" ? (widthFitTarget > 0 ? Math.min(Math.max(1, predClientW - inlineSpace * 2), widthFitTarget) : Math.max(1, predClientW - inlineSpace * 2))
							: fitMode === "height" ? (heightFitWidthLimit > 0 ? Math.min(Math.max(1, predClientW - inlineSpace * 2), heightFitWidthLimit) : Math.max(1, predClientW - inlineSpace * 2))
								: null);
					const pageW = Math.max(1, sampleSize.width * MM_TO_PX) * sampleScale;
					const pageH = Math.max(1, sampleSize.height * MM_TO_PX) * sampleScale;
					estimatedHostW = layout > 1 && count > 1 ? pageW * 2 + spacing : pageW;
					let hasV = false, hasH = false;
					for (let pass = 0; pass < 2; pass++) {
						predClientW = Math.max(1, fullW - (hasV ? scrollbar : 0));
						predClientH = Math.max(1, fullH - (hasH ? scrollbar : 0));
						fitMetrics = computeFitMetrics(predClientH);
						estimatedTotal = Math.max(0, rowCount * (pageH + fitMetrics.gap) - fitMetrics.gap);
						const extent = Math.min(SCROLL_SEGMENT_SIZE, estimatedTotal);
						const nV = extent + fitMetrics.blockSpace * 2 > predClientH + 0.5;
						const nH = estimatedHostW + inlineSpace * 2 > predClientW + 0.5;
						if (nV === hasV && nH === hasH) break;
						hasV = nV;
						hasH = nH;
					}
					predClientW = Math.max(1, fullW - (hasV ? scrollbar : 0));
					predClientH = Math.max(1, fullH - (hasH ? scrollbar : 0));
					fitMetrics = computeFitMetrics(predClientH);
				}
			}
			const nextGap = fitMetrics.gap;
			const needRelayout = layoutChanged || Boolean(view && view.gap !== nextGap);
			clearZoomPreview(context.state, !(needRelayout && state.doc && view));
			pageView.updateFitSpace(predClientH, inlineSpace);
			let positioned = false;
			if (needRelayout) {
				if (layoutChanged) context.clearRegionHighlights();
				const predictedMetrics = predClientW > 0 && predClientH > 0 ? {
					viewportWidth: predClientW,
					viewportHeight: predClientH,
					scrollWidth: Math.max(predClientW, estimatedHostW + inlineSpace * 2),
					scrollHeight: Math.max(predClientH, Math.min(SCROLL_SEGMENT_SIZE, estimatedTotal) + fitMetrics.blockSpace * 2),
					pageSpace: inlineSpace,
					pageBlockSpace: fitMetrics.blockSpace,
					fullW,
					fullH,
					scrollbar,
				} : null;
				pageView.layoutPages({ anchor, scrollToCurrent, gap: nextGap, predictedMetrics });
				positioned = true;
			}
			if (!positioned) {
				if (anchor) pageView.restoreScaleAnchor(anchor);
				else if (scrollToCurrent) pageView.scrollToPage(state.pageIndex);
				if (hadZoomPreview) pageView.scheduleHairlineSnap();
			}
			if (layoutChanged && pageView.displayMode() === "raster") {
				pageView.scheduleRasterClarityCheck();
			}
			const displayScale = pageView.pageScale(pageView.currentPageInfo());
			context.el.zoomLabel.textContent = `${Math.round(displayScale * 100)}%`;
			if (updateStatus && state.doc && !state.exporting) {
				context.setStatus(`第 ${state.pageIndex + 1} / ${state.doc.pageCount} 页`);
			}
			context.updateZoomControls();
		},

		applyScaleAnchor(view, anchor, options = null) {
			if (!view || !anchor || view.pageCount < 1) return;
			const viewer = context.el.viewerPanel;
			const targetIndex = Math.max(0, Math.min(anchor.index, view.pageCount - 1));
			const viewHeight = view.viewportHeight || viewer.clientHeight;
			const h = itemHeight(view, targetIndex);
			const targetTop = itemOffset(view, targetIndex) + h * anchor.y - viewHeight * anchor.viewY;
			const metricsReady = Boolean(options?.metricsReady);
			pageView.syncPageWindow(view, targetTop, metricsReady ? { metricsReady: true } : null);
			const viewWidth = view.viewportWidth || viewer.clientWidth;
			const scrollW = view.scrollWidth || viewer.scrollWidth;
			const inlineSpace = view.pageSpace ?? pageView.pageSpace();
			const hostLeft = Math.max(inlineSpace, (scrollW - view.hostWidth) / 2);
			const pageW = itemWidth(view, targetIndex);
			const pageLeft = hostLeft + (view.columns > 1 ? itemLeft(view, targetIndex) : Math.max(0, (view.hostWidth - pageW) / 2));
			const maxLeft = Math.max(0, scrollW - viewWidth);
			const viewX = anchor.viewX ?? 0.5;
			viewer.scrollLeft = Math.max(0, Math.min(maxLeft, pageLeft + pageW * anchor.x - viewWidth * viewX));
			pageView.resetScrollTracker(view);
		},

		scaleAnchor(viewY = 0.45, point = null) {
			const viewer = context.el.viewerPanel;
			const view = context.state.pageWindow;
			const hasPoint = Number.isFinite(point?.clientX) && Number.isFinite(point?.clientY);
			if (view && view.rowCount > 0 && view.pageCount > 0) {
				ensureViewportMetrics(view);
				const rt = getRuntimeState(context.state);
				const viewWidth = view.viewportWidth || viewer.clientWidth || 1;
				const viewHeight = view.viewportHeight || viewer.clientHeight || 1;
				let viewX = 0.5;
				let resolvedViewY = viewY;
				if (hasPoint) {
					if (!rt.viewerRectValid || !rt.viewerRect) {
						rt.viewerRect = viewer.getBoundingClientRect();
						rt.viewerRectValid = true;
					}
					const viewerRect = rt.viewerRect;
					viewX = Math.max(0, Math.min(1, (point.clientX - (viewerRect.left + viewer.clientLeft)) / Math.max(1, viewWidth)));
					resolvedViewY = Math.max(0, Math.min(1, (point.clientY - (viewerRect.top + viewer.clientTop)) / Math.max(1, viewHeight)));
				}
				const scrollLeft = viewer.scrollLeft;
				const scrollW = view.scrollWidth || viewer.scrollWidth;
				const inlineSpace = view.pageSpace ?? pageView.pageSpace();
				const hostLeft = Math.max(inlineSpace, (scrollW - view.hostWidth) / 2);
				const viewTop = view.logicalTop ?? pageView.pageWindowTop(view);
				const targetX = scrollLeft + viewWidth * viewX;
				const targetY = viewTop + viewHeight * resolvedViewY;
				let index = -1;
				const rowIdx = pageView.virtualRowIndex(view, Math.max(0, Math.min(view.total, targetY)));
				const row = rowMetrics(view, rowIdx);
				if (row) {
					if (view.columns > 1 && row.end > row.start) {
						let bestDist = Infinity;
						for (let idx = row.start; idx <= row.end; idx++) {
							const pLeft = hostLeft + itemLeft(view, idx);
							const pW = itemWidth(view, idx);
							const pRight = pLeft + pW;
							if (targetX >= pLeft && targetX <= pRight) {
								index = idx;
								break;
							}
							const dist = targetX < pLeft ? pLeft - targetX : targetX - pRight;
							if (dist < bestDist) {
								bestDist = dist;
								index = idx;
							}
						}
					} else {
						index = row.start;
					}
				}
				if (index < 0 || index >= view.pageCount) {
					index = Math.max(0, Math.min(view.pageCount - 1, context.state.pageIndex));
				}
				const pageW = Math.max(1, itemWidth(view, index));
				const pageH = Math.max(1, itemHeight(view, index));
				const pageLeft = hostLeft + (view.columns > 1 ? itemLeft(view, index) : Math.max(0, (view.hostWidth - pageW) / 2));
				const pageTop = itemOffset(view, index);
				return {
					index,
					viewX,
					viewY: resolvedViewY,
					x: (targetX - pageLeft) / pageW,
					y: (targetY - pageTop) / pageH,
				};
			}
			const viewerRect = viewer.getBoundingClientRect();
			const viewWidth = viewer.clientWidth || viewerRect.width;
			const viewHeight = viewer.clientHeight || viewerRect.height;
			const viewX = hasPoint ? Math.max(0, Math.min(1, (point.clientX - (viewerRect.left + viewer.clientLeft)) / Math.max(1, viewWidth))) : 0.5;
			const resolvedViewY = hasPoint ? Math.max(0, Math.min(1, (point.clientY - (viewerRect.top + viewer.clientTop)) / Math.max(1, viewHeight))) : viewY;
			const shell = pageView.pageShellFromView() || pageView.pageShell(context.state.pageIndex);
			if (!shell) return null;
			const shellRect = shell.getBoundingClientRect();
			const targetX = hasPoint ? point.clientX : (viewerRect.left + viewer.clientLeft + viewWidth * viewX);
			const targetY = hasPoint ? point.clientY : (viewerRect.top + viewer.clientTop + viewHeight * resolvedViewY);
			return {
				index: Number.parseInt(shell.dataset.pageIndex, 10),
				viewX,
				viewY: resolvedViewY,
				x: (targetX - shellRect.left) / Math.max(1, shellRect.width),
				y: (targetY - shellRect.top) / Math.max(1, shellRect.height),
			};
		},

		restoreScaleAnchor(anchor) {
			if (!anchor) {
				return;
			}
			if (context.state.fitMode === "height" || (context.state.fitMode === "width" && anchor.y <= 0)) {
				pageView.scrollToPage(anchor.index);
				return;
			}
			const view = context.state.pageWindow;
			if (view) {
				ensureViewportMetrics(view);
				pageView.applyScaleAnchor(view, anchor);
				return;
			}
			const shell = pageView.pageShell(anchor.index);
			if (!shell) return;
			const viewer = context.el.viewerPanel;
			const viewerRect = viewer.getBoundingClientRect();
			const viewWidth = viewer.clientWidth || viewerRect.width;
			const viewHeight = viewer.clientHeight || viewerRect.height;
			const shellRect = shell.getBoundingClientRect();
			const viewX = anchor.viewX ?? 0.5;
			viewer.scrollLeft += shellRect.left + shellRect.width * anchor.x - (viewerRect.left + viewer.clientLeft) - viewWidth * viewX;
			viewer.scrollTop += shellRect.top + shellRect.height * anchor.y - (viewerRect.top + viewer.clientTop) - viewHeight * anchor.viewY;
		},

		currentPageInfo() {
			return context.state.doc?.pages?.[context.state.pageIndex] || null;
		},

		pageSpace() {
			const view = context.state.pageWindow;
			if (view?.metricsValid && view.pageSpace !== null) return view.pageSpace;
			const space = Number.parseFloat(getComputedStyle(context.el.pageFrame).paddingLeft) || 0;
			if (view) view.pageSpace = space;
			return space;
		},

		pageBlockSpace() {
			const view = context.state.pageWindow;
			if (view?.metricsValid && view.pageBlockSpace !== null) return view.pageBlockSpace;
			const block = Number.parseFloat(getComputedStyle(context.el.pageFrame).paddingTop) || pageView.pageSpace();
			if (view) view.pageBlockSpace = block;
			return block;
		},

		refreshScrollbarWidth() {
			if (scrollbarFrame) {
				cancelAnimationFrame(scrollbarFrame);
				scrollbarFrame = 0;
			}
			const style = getComputedStyle(context.el.viewerPanel).scrollbarWidth;
			const key = `${style}:${window.devicePixelRatio || 1}:${window.visualViewport?.scale || 1}`;
			scrollbarDirty = false;
			if (scrollbarMeasurement?.key === key) return scrollbarMeasurement.width;
			const probe = document.createElement("div");
			const content = document.createElement("div");
			probe.className = "scrollbar-probe";
			probe.style.cssText = "position:absolute;width:100px;height:100px;overflow:scroll;left:-9999px;top:-9999px;visibility:hidden;pointer-events:none;";
			probe.append(content);
			document.body.append(probe);
			const width = Math.max(0, 100 - content.offsetWidth);
			probe.remove();
			if (!scrollbarMeasurement || scrollbarMeasurement.width !== width) {
				document.documentElement.style.setProperty("--scrollbar-width", `${width}px`);
			}
			scrollbarMeasurement = { key, width };
			return width;
		},

		scheduleScrollbarWidth() {
			if (scrollbarMeasurement && !scrollbarDirty) return;
			if (scrollbarFrame) return;
			scrollbarFrame = requestAnimationFrame(() => {
				scrollbarFrame = 0;
				if (!scrollbarMeasurement || scrollbarDirty) pageView.refreshScrollbarWidth();
			});
		},

		scrollbarWidth() {
			if (scrollbarMeasurement && !scrollbarDirty) return scrollbarMeasurement.width;
			return pageView.refreshScrollbarWidth();
		},

		updateFitSpace() {
			const overrideClientHeight = arguments[0] ?? null;
			const overrideBase = arguments[1] ?? null;
			const rt = getRuntimeState(context.state);
			const page = pageView.currentPageInfo();
			if (!page || context.state.fitMode === "free") {
				rt.computedFitGap = null;
				context.el.viewerPanel.classList.remove("single-page-fits-height");
				context.el.pageFrame.style.removeProperty("--fit-space");
				context.el.pageFrame.style.removeProperty("--fit-gap");
				pageView.invalidateWindowMetrics(context.state.pageWindow);
				return false;
			}
			const group = context.state.pageLayout > 1 ? pageView.pageGroupSize() : null;
			const height = group ? group.height * MM_TO_PX * context.state.scale
				: Math.max(1, pageView.pageViewSize(page).height * MM_TO_PX * pageView.pageScale(page));
			const base = overrideBase ?? pageView.pageSpace();
			const clientHeight = overrideClientHeight ?? context.el.viewerPanel.clientHeight;
			context.el.viewerPanel.classList.toggle("single-page-fits-height", context.state.doc.pageCount === 1 && height <= clientHeight - base * 2 + 1);
			const space = context.state.continuous ? 0 : Math.max(base, (clientHeight - height) / 2);
			const gap = context.state.continuous ? 0 : space + 2;
			rt.computedFitGap = gap;
			const nextSpace = `${space}px`, nextGap = `${gap}px`;
			const changed = context.el.pageFrame.style.getPropertyValue("--fit-space").trim() !== nextSpace
				|| context.el.pageFrame.style.getPropertyValue("--fit-gap").trim() !== nextGap;
			if (changed) {
				context.el.pageFrame.style.setProperty("--fit-space", nextSpace);
				context.el.pageFrame.style.setProperty("--fit-gap", nextGap);
				pageView.invalidateWindowMetrics(context.state.pageWindow);
			}
			return changed;
		},

		releasePageResources(state = context.documentTab().state, force = false, activeRefs = null) {
			if (!state) return;
			const rt = getRuntimeState(state);
			const foreground = state === context.activeTab?.state;
			const images = activeRefs?.images || new Set();
			const fonts = activeRefs?.fonts || new Set();
			const collectPage = page => {
				if (!page) return;
				for (const name of page.imageNames || []) images.add(name);
				for (const font of page.fonts || []) fonts.add(font.name);
			};
			if (!activeRefs) {
				for (const pool of [state.pageCache, state.thumbCache]) {
					if (!pool) continue;
					for (const page of pool.values()) collectPage(page);
				}
			}
			if (state.detachedPages) {
				for (const entry of state.detachedPages.values()) collectPage(entry?.page);
			}
			if (state.pagePresentQueue) {
				for (const task of state.pagePresentQueue.values()) collectPage(task?.page);
			}
			if (!force && foreground) {
				if (state.pageWindow) {
					for (const shell of state.pageWindow.nodes.values()) {
						if (shell.classList.contains("rendered")) collectPage(shellSurface(shell)?._page);
					}
				}
				if (state.thumbnailWindow) {
					for (const button of state.thumbnailWindow.nodes.values()) {
						const thumb = thumbPaper(button);
						if (thumb?._page && thumbSVGNode(thumb)) collectPage(thumb._page);
					}
				}
			}
			let minInFlightGen = Infinity;
			if (!force && state.pageInFlight?.size) {
				for (const task of state.pageInFlight.values()) {
					if (task.dispatched && task.startGen > 0 && task.startGen < minInFlightGen) {
						minInFlightGen = task.startGen;
					}
				}
			}
			const evictedImages = [];
			const evictedFonts = [];
			let deferredRelease = false;
			if (state.svgImages) {
				for (const [name, image] of state.svgImages) {
					if (images.has(name)) {
						image.unreferencedGen = 0;
						continue;
					}
					if (!image.unreferencedGen) image.unreferencedGen = ++rt.resourceGen;
					if (force || image.unreferencedGen < minInFlightGen) {
						if (!image.native) URL.revokeObjectURL(image.url);
						state.svgImages.delete(name);
						rt.imageDecodeLRU.delete(name);
						evictedImages.push(name);
					} else {
						deferredRelease = true;
					}
				}
			}
			if (state.svgFonts) {
				for (const [name, font] of state.svgFonts) {
					if (fonts.has(name) || (!force && rt.fontRetainOrder.has(name))) {
						rt.fontUnrefGen.delete(name);
						continue;
					}
					let unrefGen = rt.fontUnrefGen.get(name);
					if (!unrefGen) {
						unrefGen = ++rt.resourceGen;
						rt.fontUnrefGen.set(name, unrefGen);
					}
					if (force || unrefGen < minInFlightGen) {
						unmountDocumentFont(name, font);
						state.svgFonts.delete(name);
						rt.fontUnrefGen.delete(name);
						rt.fontRetainOrder.delete(name);
						evictedFonts.push(name);
					} else {
						deferredRelease = true;
					}
				}
			}
			rt.resourcesDirty = deferredRelease;
			if (evictedImages.length || evictedFonts.length) {
				const ownerTab = context.tabs?.find(item => item.state === state);
				const worker = ownerTab?.worker || (foreground ? context.wasmWorker : null);
				if (typeof worker?.evictResources === "function") {
					worker.evictResources({ images: evictedImages, fonts: evictedFonts });
				}
			}
		},

		prepareTabSwitchStash(targetState = context.state) {
			if (!targetState) return null;
			if (targetState.editing) {
				context.canvasEditor?.closeText?.(true);
				context.canvasEditor?.closeCrop?.();
				context.canvasEditor?.cancel?.();
			}
			const rt = getRuntimeState(targetState);
			if (targetState.pageObserver) {
				targetState.pageObserver.disconnect();
				targetState.pageObserver = null;
			}
			if (targetState.thumbnailObserver) {
				targetState.thumbnailObserver.disconnect();
				targetState.thumbnailObserver = null;
			}
			const pageWindow = targetState.pageWindow;
			const thumbnailWindow = targetState.thumbnailWindow;
			const inViewport = new Set();
			if (pageWindow?.nodes.size) {
				for (const [index, shell] of pageWindow.nodes) {
					if (rt.svgMountTasks.has(index)) cancelChunkedSVGMount(targetState, index);
					const surface = shellSurface(shell);
					if (surface) {
						cancelPendingRasterFrame(surface);
						surface._rasterSeq = (surface._rasterSeq || 0) + 1;
					}
				}
				for (const idx of targetState.visiblePages) {
					if (pageView.isPageInViewport(idx, pageWindow)) inViewport.add(idx);
				}
			}
			const hasThumbs = Boolean(targetState.thumbnailWindow?.nodes.size);
			if (!pageWindow?.nodes.size && !hasThumbs) return null;
			return {
				pageWindow,
				thumbnailWindow,
				inViewport,
				thumbsVisible: pageView.thumbnailsVisible(),
				pageIndex: targetState.pageIndex,
				pageLayout: targetState.pageLayout || 1,
				editing: Boolean(targetState.editing),
				docRev: targetState.editing ? (targetState.editorInfo?.revision ?? null) : null,
				openSeq: targetState.openSeq,
			};
		},

		releasePendingTabSwitchStash(snapshot) {
			if (!snapshot) return;
			const thumbView = snapshot.thumbnailWindow;
			if (thumbView?.nodes?.size) {
				for (const button of thumbView.nodes.values()) {
					const paper = thumbPaper(button);
					const node = thumbSVGNode(paper);
					if (node) revokeThumbNode(node);
					if (paper) paper._svgNode = null;
				}
			}
			snapshot.pageWindow = null;
			snapshot.thumbnailWindow = null;
			snapshot.inViewport?.clear?.();
		},

		stashVisiblePagesForTabSwitch(targetState = context.state, snapshot = null) {
			if (!targetState) return;
			if (!snapshot) {
				if (targetState.editing) {
					context.canvasEditor?.closeText?.(true);
					context.canvasEditor?.closeCrop?.();
					context.canvasEditor?.cancel?.();
				}
				if (targetState.thumbnailWindow?.nodes.size) {
					for (const [index, button] of targetState.thumbnailWindow.nodes) {
						const thumb = thumbPaper(button);
						if (thumb?.dataset.renderKey || thumbSVGNode(thumb)) {
							pageView.detachThumbnailSVG(thumb, index, targetState);
						}
					}
				}
			} else if (snapshot.thumbnailWindow?.nodes.size) {
				const thumbsVisible = snapshot.thumbsVisible ?? pageView.thumbnailsVisible();
				for (const [index, button] of snapshot.thumbnailWindow.nodes) {
					const thumb = thumbPaper(button);
					if (thumb?.dataset.renderKey || thumbSVGNode(thumb)) {
						pageView.detachThumbnailSVG(thumb, index, targetState, thumbsVisible);
					}
				}
			}
			const pageWindow = snapshot ? snapshot.pageWindow : targetState.pageWindow;
			if (!snapshot && pageWindow?.nodes.size) {
				for (const shell of pageWindow.nodes.values()) {
					const surface = shellSurface(shell);
					if (surface) {
						cancelPendingRasterFrame(surface);
						surface._rasterSeq = (surface._rasterSeq || 0) + 1;
					}
				}
			}
			if (!pageWindow?.nodes.size) return;
			const rt = getRuntimeState(targetState);
			const keepIndices = new Set();
			const layout = snapshot ? snapshot.pageLayout : (targetState.pageLayout || 1);
			const pageIndex = snapshot ? snapshot.pageIndex : targetState.pageIndex;
			const start = layout > 1 ? Math.floor(Math.max(0, pageIndex) / layout) * layout : Math.max(0, pageIndex);
			for (let i = start; i < start + layout; i++) keepIndices.add(i);
			if (snapshot) {
				for (const idx of snapshot.inViewport) keepIndices.add(idx);
			} else {
				for (const idx of targetState.visiblePages) {
					if (pageView.isPageInViewport(idx, pageWindow)) keepIndices.add(idx);
				}
			}
			const isEditing = snapshot ? snapshot.editing : Boolean(targetState.editing);
			const docRev = snapshot ? snapshot.docRev : (isEditing ? (targetState.editorInfo?.revision ?? null) : null);
			const stashOpenSeq = snapshot ? snapshot.openSeq : targetState.openSeq;
			const nextDetached = new Map();
			for (const index of keepIndices) {
				if (rt.svgMountTasks.has(index)) {
					cancelChunkedSVGMount(targetState, index);
					continue;
				}
				const shell = pageWindow.nodes.get(index);
				if (!shell?.classList.contains("rendered")) continue;
				const cachedPage = targetState.pageCache.get(index);
				if (!cachedPage || cachedPage.previewOnly) continue;
				if (isEditing && targetState.editorInfo && !(cachedPage.hasEditorObjects && (targetState.renderMode !== "svg" || cachedPage.hasObjectIDs))) continue;
				const surface = shellSurface(shell);
				if (!surface || hasSurfaceMedia(targetState.mediaPlayers, surface)) continue;
				const art = surfaceArtwork(surface);
				if (!art) continue;
				const isCanvas = art.tagName === "CANVAS";
				const nodeCount = isCanvas ? 1 : (cachedPage.domNodes || (cachedPage.domNodes = estimateSVGNodes(cachedPage.svg)));
				if (nodeCount > DETACHED_DOM_MAX_NODES) continue;
				context.clearSurfaceOverlays(surface, true);
				const fragment = document.createDocumentFragment();
				while (surface.firstChild) {
					const child = surface.firstChild;
					const cls = child.classList;
					if (cls?.contains("search-highlight") || cls?.contains("region-highlight") || cls?.contains("text-layer")
						|| cls?.contains("edit-layer") || cls?.contains("edit-selection") || cls?.contains("edit-crop")
						|| cls?.contains("edit-preview") || cls?.contains("edit-drag-overlay") || cls?.contains("edit-text")
						|| cls?.contains("edit-hf-layer") || cls?.contains("edit-ink-preview")) {
						child.remove();
					} else {
						fragment.append(child);
					}
				}
				nextDetached.set(index, { openSeq: stashOpenSeq, page: cachedPage, fragment, nodeCount, textPending: true, editing: isEditing, docRev });
				rt.hydratedTextPages.delete(index);
				surface._page = null;
				shell.classList.remove("rendered");
			}
			for (const [oldIdx, oldEntry] of targetState.detachedPages) {
				if (!nextDetached.has(oldIdx) || nextDetached.get(oldIdx)?.fragment !== oldEntry?.fragment) {
					releaseFragmentCanvas(oldEntry?.fragment);
				}
			}
			targetState.detachedPages.clear();
			for (const [idx, entry] of nextDetached) targetState.detachedPages.set(idx, entry);
		},

		syncDetachedPagesOpenSeq(targetState, openSeq) {
			if (!targetState) return;
			if (targetState.detachedPages?.size) {
				for (const entry of targetState.detachedPages.values()) {
					if (entry) entry.openSeq = openSeq;
				}
			}
			const detachedThumbs = stateDetachedThumbs.get(targetState);
			if (detachedThumbs?.size) {
				const revision = targetState.editorInfo?.revision ?? 0;
				for (const [index, entry] of detachedThumbs) {
					if (entry) entry.renderKey = `${openSeq}:${revision}:${index}`;
				}
			}
		},

		shrinkBackgroundTabCache(targetState) {
			if (!targetState || targetState === context.activeTab?.state || !targetState.doc) return false;
			const count = targetState.doc.pageCount || 0;
			const anchor = Math.max(0, Math.min(Math.max(0, count - 1), targetState.pageIndex || 0));
			const layout = targetState.pageLayout > 1 ? 2 : 1;
			const keep = new Set();
			const start = Math.max(0, anchor - layout);
			const end = Math.min(Math.max(0, count - 1), anchor + layout + 1);
			for (let idx = start; idx <= end; idx++) keep.add(idx);
			const keepThumbs = new Set(keep);
			if (targetState.visibleThumbnails?.size) {
				for (const idx of targetState.visibleThumbnails) {
					if (idx >= 0 && idx < count) keepThumbs.add(idx);
				}
			}
			if (targetState.thumbnailWindow?.nodes?.size) {
				for (const idx of targetState.thumbnailWindow.nodes.keys()) {
					if (idx >= 0 && idx < count) keepThumbs.add(idx);
				}
			}
			let changed = false;
			if (targetState.pageCache) {
				for (const [idx, page] of [...targetState.pageCache]) {
					if (keep.has(idx)) continue;
					releaseDeferredPagePayloads(page);
					targetState.pageCache.delete(idx);
					changed = true;
				}
			}
			if (targetState.thumbCache) {
				for (const [idx, page] of [...targetState.thumbCache]) {
					if (keepThumbs.has(idx)) continue;
					releaseDeferredPagePayloads(page);
					targetState.thumbCache.delete(idx);
					changed = true;
				}
			}
			if (targetState.detachedPages?.size) {
				for (const idx of [...targetState.detachedPages.keys()]) {
					if (keep.has(idx)) continue;
					releaseDetachedPage(targetState.detachedPages, idx);
					changed = true;
				}
			}
			const detachedThumbs = stateDetachedThumbs.get(targetState);
			if (detachedThumbs?.size) {
				for (const idx of [...detachedThumbs.keys()]) {
					if (keepThumbs.has(idx)) continue;
					deleteDetachedThumb(detachedThumbs, idx);
					changed = true;
				}
			}
			if (changed) pageView.releasePageResources(targetState, true);
			return changed;
		},

		trimWorkspaceCaches() {
			const budget = pageCacheBudget(pageView.displayMode() === "raster");
			const bytes = tab => mapTotalBytes(tab.state.pageCache)
				+ mapTotalBytes(tab.state.thumbCache)
				+ mapTotalBytes(tab.state.svgImages)
				+ mapTotalBytes(tab.state.svgFonts);
			const backgroundTabs = context.tabs.filter(tab => tab !== context.activeTab).sort((a, b) => b.touched - a.touched);
			for (let i = 1; i < backgroundTabs.length; i++) {
				clearDetachedThumbs(backgroundTabs[i].state);
				if (i >= 2) clearDetachedPages(backgroundTabs[i].state.detachedPages);
			}
			let total = 0;
			for (const tab of context.tabs) total += bytes(tab);
			for (let i = backgroundTabs.length - 1; i >= 0; i--) {
				if (total <= budget) break;
				const tab = backgroundTabs[i];
				const previous = bytes(tab);
				pageView.clearPageCaches(tab.state);
				total -= previous - bytes(tab);
			}
		},

		sanitizeSVG(root, trusted = false) {
			if (!root || root.localName?.toLowerCase() !== "svg") {
				return document.createElementNS("http://www.w3.org/2000/svg", "svg");
			}
			if (trusted) return root;
			sanitizeSVGAttributes(root);
			const toRemove = [];
			const walker = document.createTreeWalker(root, NodeFilter.SHOW_ELEMENT, {
				acceptNode(node) {
					const tag = (node.localName || node.tagName || "").toLowerCase();
					if (SVG_BLOCKED_TAGS.has(tag)) {
						toRemove.push(node);
						return NodeFilter.FILTER_REJECT;
					}
					return NodeFilter.FILTER_ACCEPT;
				},
			});
			let node;
			while ((node = walker.nextNode())) {
				const tag = (node.localName || node.tagName || "").toLowerCase();
				if (SVG_SAFE_GEOM_TAGS.has(tag)) {
					sanitizeSVGGeomAttributes(node);
					continue;
				}
				sanitizeSVGAttributes(node);
			}
			for (const blocked of toRemove) blocked.remove();
			return root;
		},

		prepareSVGMarkup(svgText, images = context.state.svgImages, page = null) {
			if (!svgText.includes("ofdgo-image-")) return svgText;
			let allResolved = true;
			const markup = svgText.replace(/(\b(?:xlink:)?href)\s*=\s*(?:"(ofdgo-image-(?:[a-f0-9]{64}|r[0-9a-zA-Z._-]+))"|'(ofdgo-image-(?:[a-f0-9]{64}|r[0-9a-zA-Z._-]+))')/gi, (match, attr, dblName, sglName) => {
				const name = dblName || sglName;
				if (!name || name.includes("..")) {
					allResolved = false;
					return "";
				}
				const entry = images.get(name);
				if (!entry || !safeSVGURL(entry.url)) allResolved = false;
				return entry && safeSVGURL(entry.url) ? `${attr}="${entry.url}"` : "";
			});
			if (allResolved && page && page.svg === svgText && markup !== svgText) {
				const diffBytes = (markup.length - svgText.length) * 2;
				page.svg = markup;
				if (diffBytes) {
					page.cacheBytes = Math.max(0, (page.cacheBytes || 0) + diffBytes);
					if (context.state?.pageCache?.get(page.index) === page) context.state.pageCache.adjustBytes(diffBytes);
					if (context.state?.thumbCache?.get(page.index) === page) context.state.thumbCache.adjustBytes(diffBytes);
				}
			}
			return markup;
		},

		parseSVG(svgText, prefix = "", images = context.state.svgImages, page = null, options = null) {
			const trusted = page?.trustedSvg === true;
			const prepared = Boolean(options?.prepared);
			const isolated = Boolean(options?.isolated);
			const hasPlaceholderImage = !prepared && svgText.includes("ofdgo-image-");
			const imgSig = hasPlaceholderImage ? pageImageSignature(page, images) : "";
			let markup = hasPlaceholderImage ? pageView.prepareSVGMarkup(svgText, images, page) : svgText;
			const hasLocalID = !isolated && !!prefix && (markup.includes('id="') || markup.includes("id='"));
			let needsPrefixWalk = hasLocalID;
			if (hasLocalID) {
				const scopeMatch = /^([pt])\d+-(\d+)$/.exec(prefix);
				if (scopeMatch) {
					const kind = scopeMatch[1], pageIdx = scopeMatch[2];
					const ownPrefix = `${kind}${pageIdx}-`;
					const prefixSafe = page?.svgPrefixSafe === true && (page.index === undefined || Number(page.index) === Number(pageIdx));
					const isThumbSVG = page?.thumbRender === true;
					if (prefixSafe && (kind === "p" && !isThumbSVG || kind === "t" && isThumbSVG)) {
						needsPrefixWalk = false;
					} else if (prefixSafe && kind === "t" && !isThumbSVG) {
						const pagePrefix = `p${pageIdx}-`;
						markup = rewriteSVGPrefix(markup, pagePrefix, `${prefix}-`);
						needsPrefixWalk = false;
					} else if (allSVGIdsHavePrefix(markup, ownPrefix)) {
						needsPrefixWalk = false;
					} else if (kind === "t") {
						const pagePrefix = `p${pageIdx}-`;
						if (allSVGIdsHavePrefix(markup, pagePrefix)) {
							markup = rewriteSVGPrefix(markup, pagePrefix, `${prefix}-`);
							needsPrefixWalk = false;
						}
					}
				}
			}
			let safeFast;
			if (trusted || page?.svgSafe === true) {
				safeFast = true;
			} else if (page && page._safeChecked !== undefined && (!hasPlaceholderImage || page._safeImageSig === imgSig)) {
				safeFast = page._safeChecked;
			} else {
				safeFast = isSVGMarkupSafeFast(markup);
				if (page) {
					page._safeChecked = safeFast;
					page._safeImageSig = imgSig;
				}
			}
			const template = getSVGParseTemplate();
			template.innerHTML = markup;
			const cleaned = pageView.sanitizeSVG(template.content.firstElementChild, safeFast);
			const svg = document.adoptNode(cleaned);
			template.content.replaceChildren();
			if (needsPrefixWalk) pageView.prefixSVGIds(svg, prefix);
			if (markup.includes("<image")) {
				const imgNodes = svg.querySelectorAll("image");
				const decoding = options?.syncImages ? "sync" : "async";
				for (let i = 0; i < imgNodes.length; i++) {
					if (!imgNodes[i].hasAttribute("decoding")) imgNodes[i].setAttribute("decoding", decoding);
				}
			}
			return svg;
		},

		prefixSVGIds(svg, prefix, existingDefsById = null) {
			if (!prefix) {
				return;
			}
			const idMap = new Map();
			for (const node of svg.querySelectorAll("[id]")) {
				const id = node.getAttribute("id");
				if (!id) {
					continue;
				}
				const next = `${prefix}-${id}`;
				idMap.set(id, next);
				node.setAttribute("id", next);
			}
			if (idMap.size === 0 && !existingDefsById?.size) {
				return;
			}
			const resolveId = id => {
				const mapped = idMap.get(id);
				if (mapped) return mapped;
				if (existingDefsById?.size) {
					const prefixed = `${prefix}-${id}`;
					if (existingDefsById.has(prefixed)) return prefixed;
				}
				return "";
			};
			const replaceRef = (value) => {
				let next = value.replace(/url\((['"]?)#([^)'"]+)\1\)/g, (match, quote, id) => {
					const mapped = resolveId(id);
					return mapped ? `url(${quote}#${mapped}${quote})` : match;
				});
				if (next.startsWith("#")) {
					const mapped = resolveId(next.slice(1));
					if (mapped) {
						next = `#${mapped}`;
					}
				}
				return next;
			};
			const attrs = ["clip-path", "fill", "filter", "href", "marker-end", "marker-mid", "marker-start", "mask", "stroke", "style", "xlink:href"];
			const selector = attrs.map(attr => `[${attr === "xlink:href" ? "*|href" : attr}*="#"]`).join(",");
			for (const node of svg.querySelectorAll(selector)) {
				for (const attr of attrs) {
					const value = node.getAttribute(attr);
					if (!value?.includes("#")) continue;
					const next = replaceRef(value);
					if (next !== value) {
						node.setAttribute(attr, next);
					}
				}
			}
		},

		createTextLayer(text) {
			const parts = pageView.createTextLayerParts(text);
			let next;
			do { next = parts.next(); } while (!next.done);
			return next.value;
		},

		*createTextLayerParts(text) {
			const layer = document.createElement("div");
			layer.className = "text-layer";
			const layerFrag = document.createDocumentFragment();
			const measure = textMeasure ||= document.createElement("canvas").getContext("2d");
			measure.font = "100px sans-serif";
			const measureRaw = value => {
				const measured = measure.measureText(value);
				const w = measured.width || 1;
				const boxHeight = (measured.fontBoundingBoxAscent || 0) + (measured.fontBoundingBoxDescent || 0);
				const h = boxHeight >= 50 && boxHeight <= 300 && Number.isFinite(boxHeight) ? boxHeight : 100;
				return { w, h };
			};
			if (!cjkMonospaceChecked) {
				cjkMonospaceChecked = true;
				const m1 = measureRaw("中");
				const m2 = measureRaw("永");
				if (Math.abs(m1.w - m2.w) <= 0.01 && Math.abs(m1.h - m2.h) <= 0.01) cjkCharMetrics = m1;
			}
			if (!asciiCharMetrics) asciiCharMetrics = new Array(95);
			const isCJKChar = code => code >= 0x4E00 && code <= 0x9FFF || code >= 0x3400 && code <= 0x4DBF;
			const isSafeRepeatChar = code => code === 0x20 || code === 0x2D || code === 0x2E || code === 0x5F || code === 0x3D || code === 0x2A || code >= 0x30 && code <= 0x39;
			const getASCIIMetrics = code => {
				const idx = code - 0x20;
				let cached = asciiCharMetrics[idx];
				if (!cached) {
					cached = measureRaw(String.fromCharCode(code));
					asciiCharMetrics[idx] = cached;
				}
				return cached;
			};
			const measureSpanFast = textValue => {
				const len = textValue.length;
				if (len === 1) {
					const code = textValue.charCodeAt(0);
					if (cjkCharMetrics && isCJKChar(code)) return cjkCharMetrics;
					if (code >= 0x20 && code <= 0x7E) return getASCIIMetrics(code);
				} else if (len > 1) {
					const first = textValue.charCodeAt(0);
					if (cjkCharMetrics && isCJKChar(first)) {
						let allCJK = true;
						for (let i = 1; i < len; i++) {
							if (!isCJKChar(textValue.charCodeAt(i))) {
								allCJK = false;
								break;
							}
						}
						if (allCJK) return { w: cjkCharMetrics.w * len, h: cjkCharMetrics.h };
					} else if (isSafeRepeatChar(first)) {
						let allSame = true;
						for (let i = 1; i < len; i++) {
							if (textValue.charCodeAt(i) !== first) {
								allSame = false;
								break;
							}
						}
						if (allSame) {
							const single = getASCIIMetrics(first);
							return { w: single.w * len, h: single.h };
						}
					}
				}
				let metrics = textWidthCache.get(textValue);
				if (metrics === undefined) {
					metrics = measureRaw(textValue);
					if (textWidthCache.size >= TEXT_WIDTH_CACHE_LIMIT) {
						let drop = TEXT_WIDTH_CACHE_LIMIT >> 2;
						for (const k of textWidthCache.keys()) {
							textWidthCache.delete(k);
							if (--drop <= 0) break;
						}
					}
					textWidthCache.set(textValue, metrics);
				}
				return metrics;
			};
			const countNewlines = (str, from, to) => {
				let n = 0;
				let pos = str.indexOf("\n", from);
				while (pos !== -1 && pos < to) {
					n++;
					pos = str.indexOf("\n", pos + 1);
				}
				return n;
			};
			let count = 0, started = performance.now();
			for (const run of text.runs || []) {
				const line = document.createElement("span");
				line.className = "text-run";
				const lineFrag = document.createDocumentFragment();
				const str = run.text || "";
				let hasSurrogate = false;
				for (let i = 0; i < str.length; i++) {
					if ((str.charCodeAt(i) & 0xF800) === 0xD800) {
						hasSurrogate = true;
						break;
					}
				}
				let runePos = 0, utf16Pos = 0;
				const advanceToRune = target => {
					if (!hasSurrogate) return Math.min(target, str.length);
					if (target < runePos) {
						runePos = 0;
						utf16Pos = 0;
					}
					while (runePos < target && utf16Pos < str.length) {
						const code = str.charCodeAt(utf16Pos);
						utf16Pos += (code >= 0xD800 && code <= 0xDBFF && utf16Pos + 1 < str.length) ? 2 : 1;
						runePos++;
					}
					return utf16Pos;
				};
				let end = 0;
				let prevUItemEnd = 0;
				let grp = null;
				const flushGroup = () => {
					if (!grp) return;
					const span = document.createElement("span");
					span.textContent = grp.text;
					const offsetRatio = (grp.h - 100) / (2 * grp.h);
					const tx = (grp.e + grp.c * offsetRatio) * MM_TO_PX;
					const ty = (grp.f + grp.d * offsetRatio) * MM_TO_PX;
					const mc = grp.c * MM_TO_PX / grp.h;
					const md = grp.d * MM_TO_PX / grp.h;
					if (grp.count === 1) {
						span.style.cssText = `transform:matrix(${grp.a * MM_TO_PX / grp.w},${grp.b * MM_TO_PX / grp.w},${mc},${md},${tx},${ty})`;
					} else if (grp.useLS) {
						const lsCss = Math.abs(grp.ls) > 0.05 ? `letter-spacing:${grp.ls.toFixed(2)}px;` : "";
						span.style.cssText = `${lsCss}transform:matrix(${grp.sx * grp.ux * MM_TO_PX},${grp.sx * grp.uy * MM_TO_PX},${mc},${md},${tx},${ty})`;
					} else {
						const sxOut = grp.lastEndProj > 1e-6 && grp.cumW > 1e-6 ? grp.lastEndProj / grp.cumW : grp.sx;
						span.style.cssText = `transform:matrix(${sxOut * grp.ux * MM_TO_PX},${sxOut * grp.uy * MM_TO_PX},${mc},${md},${tx},${ty})`;
					}
					lineFrag.append(span);
					grp = null;
				};
				for (const item of run.spans || []) {
					const uEnd = advanceToRune(end);
					const uStart = advanceToRune(item.start);
					const breakCount = uStart > uEnd ? countNewlines(str, uEnd, uStart) : 0;
					if (breakCount || uStart !== prevUItemEnd) flushGroup();
					if (breakCount) {
						lineFrag.append(document.createTextNode("\n".repeat(breakCount)));
					}
					const uItemEnd = advanceToRune(item.end);
					const textValue = str.slice(uStart, uItemEnd);
					const metrics = measureSpanFast(textValue);
					const [a, b, c, d, e, f] = item.matrix;
					const { w, h } = metrics;
					const adv = Math.hypot(a, b);
					const fontH = Math.hypot(c, d);
					const canParticipate = textValue.length > 0 && adv > 1e-6 && fontH > 1e-6 && w > 1e-6 && h > 1e-6;
					const isSingle = textValue.length === 1 || (textValue.length === 2 && (textValue.charCodeAt(0) & 0xFC00) === 0xD800);
					let merged = false;
					if (grp && canParticipate && breakCount === 0 && uStart === prevUItemEnd) {
						const ux = a / adv, uy = b / adv;
						const hTol = Math.max(1e-3, grp.fontH * 0.005);
						if (Math.abs(c - grp.c) <= hTol && Math.abs(d - grp.d) <= hTol && Math.abs(h - grp.h) <= 0.1 && (ux * grp.ux + uy * grp.uy) >= 0.9999) {
							const dx = e - grp.e, dy = f - grp.f;
							const proj = dx * grp.ux + dy * grp.uy;
							const perp = Math.abs(-dx * grp.uy + dy * grp.ux);
							const gap = proj - grp.lastEndProj;
							const tol = Math.min(0.32, Math.max(0.10, grp.fontH * 0.045));
							if (perp <= Math.max(0.08, grp.fontH * 0.03) && gap >= -Math.min(0.25, grp.fontH * 0.08) && gap <= grp.fontH * 1.15) {
								if (!grp.useLS) {
									const predStart = grp.sx * grp.cumW;
									const predEnd = grp.sx * (grp.cumW + w);
									if (Math.abs(predStart - proj) <= tol && Math.abs(predEnd - (proj + adv)) <= tol) {
										grp.text += textValue;
										grp.cumW += w;
										if (w < grp.minW) grp.minW = w;
										grp.lastEndProj = proj + adv;
										grp.count++;
										grp.singleOnly = grp.singleOnly && isSingle;
										merged = true;
									} else if (grp.singleOnly && isSingle && grp.count === 1) {
										const candL = gap / grp.sx;
										const predEndLS = grp.sx * (grp.cumW + candL + w);
										if (candL >= -Math.min(grp.minW, w) * 0.12 && candL <= 40 && Math.abs(predEndLS - (proj + adv)) <= tol) {
											grp.useLS = true;
											grp.ls = candL;
											grp.text += textValue;
											grp.cumW += w;
											if (w < grp.minW) grp.minW = w;
											grp.lastEndProj = proj + adv;
											grp.count++;
											merged = true;
										}
									}
								} else if (isSingle) {
									const predStart = grp.sx * (grp.cumW + grp.count * grp.ls);
									const predEnd = grp.sx * (grp.cumW + w + grp.count * grp.ls);
									if (Math.abs(predStart - proj) <= tol && Math.abs(predEnd - (proj + adv)) <= tol) {
										grp.text += textValue;
										grp.cumW += w;
										if (w < grp.minW) grp.minW = w;
										grp.lastEndProj = proj + adv;
										grp.count++;
										merged = true;
									}
								}
							}
						}
					}
					if (!merged) {
						flushGroup();
						if (canParticipate) {
							grp = {
								text: textValue, a, b, c, d, e, f, w, h,
								ux: a / adv, uy: b / adv, sx: adv / w,
								fontH, cumW: w, minW: w, lastEndProj: adv,
								count: 1, singleOnly: isSingle, useLS: false, ls: 0,
							};
						} else {
							const span = document.createElement("span");
							span.textContent = textValue;
							const offsetRatio = (h - 100) / (2 * h);
							span.style.cssText = `transform:matrix(${a * MM_TO_PX / w},${b * MM_TO_PX / w},${c * MM_TO_PX / h},${d * MM_TO_PX / h},${(e + c * offsetRatio) * MM_TO_PX},${(f + d * offsetRatio) * MM_TO_PX})`;
							lineFrag.append(span);
						}
					}
					prevUItemEnd = uItemEnd;
					end = item.end;
					if (++count % 16 === 0 && performance.now() - started >= 4) {
						yield;
						started = performance.now();
					}
				}
				flushGroup();
				const tailStart = advanceToRune(end);
				const tailBreaks = tailStart < str.length ? countNewlines(str, tailStart, str.length) : 0;
				if (tailBreaks) {
					lineFrag.append(document.createTextNode("\n".repeat(tailBreaks)));
				}
				line.append(lineFrag);
				layerFrag.append(line);
			}
			layer.append(layerFrag);
			return layer;
		},

		displayMode() {
			return context.state.editing ? "svg" : context.state.renderMode;
		},
	};
	return pageView;
}
