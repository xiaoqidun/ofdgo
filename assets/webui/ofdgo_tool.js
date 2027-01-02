import { nativeHost, createEngineWorker, directoryPicker } from "./ofdgo_host.js";

const SPLICE_DOC_ACCEPT = ".ofd,.pdf,.xps,.oxps,.docx,.xlsx,.pptx";
const SPLICE_ACCEPT = ".ofd,.pdf,.xps,.oxps,.docx,.xlsx,.pptx,.png,.jpg,.jpeg,.gif,.webp,.bmp,.tif,.tiff,.jb2,.jbig2,.gbig2,.jp2,.j2k,.jpx,.j2c,.jxl,.jxr,.wdp,.hdp,.svg";
const SPLICE_DOC_EXT_RE = /\.(ofd|pdf|xps|oxps|docx|xlsx|pptx|docm|dotx|dotm|xlsm|xltx|xltm|pptm|potx|potm|ppsx|ppsm)$/i;
const SPLICE_IMG_EXT_RE = /\.(png|jpe?g|gif|webp|bmp|tiff?|jb2|jbig2|gbig2|jp2|j2k|jpx|j2c|jxl|jxr|wdp|hdp|svg)$/i;
const SPLICE_DOC_FORMATS = new Set(["ofd", "pdf", "xps", "oxps"]);
const SPLICE_RASTER_FORMATS = new Set(["png", "jpg", "bmp", "tiff", "jb2", "jp2", "jxl", "jxr"]);
const SPLICE_PWD_FORMATS = new Set(["ofd", "pdf"]);
const SPLICE_LOSSLESS_ONLY_FORMATS = new Set(["png", "bmp", "tiff", "jb2"]);
const SPLICE_NO_ALPHA_FORMATS = new Set(["jpg", "bmp", "jb2"]);
const SPLICE_BACKEND_TOOLS = new Set(["ofdgoToolMerge", "ofdgoToolSplit", "ofdgoToolStitch", "ofdgoToolExtract", "ofdgoToolThumb"]);
const CREDENTIAL_ERROR_CODES = new Set(["credentialsRequired", "invalidCredentials", "pdfPassword"]);
const SPLICE_WORKER_IDLE_MS = 35000;
const SPLICE_VIRTUAL_BUFFER_ROWS = 2;
const SPLICE_DOC_TYPES = [{
	description: "支持的文件",
	accept: {
		"application/ofd": [".ofd"],
		"application/pdf": [".pdf"],
		"application/vnd.ms-xpsdocument": [".xps"],
		"application/oxps": [".oxps"],
		"application/vnd.openxmlformats-officedocument.wordprocessingml.document": [".docx"],
		"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet": [".xlsx"],
		"application/vnd.openxmlformats-officedocument.presentationml.presentation": [".pptx"],
	},
}];
const SPLICE_MIXED_TYPES = [{
	description: "支持的文件",
	accept: {
		...SPLICE_DOC_TYPES[0].accept,
		"image/png": [".png"],
		"image/jpeg": [".jpg", ".jpeg"],
		"image/gif": [".gif"],
		"image/webp": [".webp"],
		"image/bmp": [".bmp"],
		"image/tiff": [".tif", ".tiff"],
		"image/jbig2": [".jb2", ".jbig2", ".gbig2"],
		"image/jp2": [".jp2", ".j2k", ".jpx", ".j2c"],
		"image/jxl": [".jxl"],
		"image/vnd.ms-photo": [".jxr", ".wdp", ".hdp"],
		"image/svg+xml": [".svg"],
	},
}];
const SOURCE_COLORS = ["#0b7c6b", "#2d6cb4", "#b8741e", "#7a4fa3", "#b84b62"];
const PAPER_PRESETS = { a4: [210, 297], a3: [297, 420], a5: [148, 210] };
const COMPRESSION_PRESETS = [{ mode: 0 }, { mode: 1 }, { mode: 2, level: 0 }, { mode: 2, level: 1 }, { mode: 2, level: 2 }];

function pad2(n) {
	return String(n).padStart(2, "0");
}

function stripExt(name) {
	const raw = String(name || "document").trim();
	const dot = raw.lastIndexOf(".");
	return dot > 0 ? raw.slice(0, dot) : raw || "document";
}

function extUpper(name, fmt) {
	const value = String(fmt || "").trim().toUpperCase();
	if (value) return value;
	const raw = String(name || "");
	const dot = raw.lastIndexOf(".");
	return dot >= 0 ? raw.slice(dot + 1).toUpperCase() : "FILE";
}

function formatByteSize(bytes) {
	const n = Number(bytes) || 0;
	if (n < 1024) return `${n}B`;
	if (n < 1024 * 1024) return `${(n / 1024).toFixed(n < 10240 ? 1 : 0)}KB`;
	return `${(n / (1024 * 1024)).toFixed(1)}MB`;
}

function syncPaperDimensions(target, presetKey, dirKey, wKey, hKey) {
	const base = PAPER_PRESETS[target[presetKey]];
	if (!base) return;
	if (target[dirKey] === "landscape") {
		target[wKey] = base[1];
		target[hKey] = base[0];
	} else {
		target[wKey] = base[0];
		target[hKey] = base[1];
	}
}

function escapeHTML(text) {
	return String(text ?? "").replace(/[&<>"']/g, ch => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", "\"": "&quot;", "'": "&#39;" }[ch]));
}

function wipeCredentials(cred) {
	if (!cred || typeof cred !== "object") return;
	cred.password?.fill?.(0);
	cred.key?.fill?.(0);
	cred.keyPassword?.fill?.(0);
}

function cloneCredentials(cred) {
	if (!cred || typeof cred !== "object") return null;
	const copy = { ...cred };
	if (cred.password instanceof Uint8Array) copy.password = new Uint8Array(cred.password);
	if (cred.key instanceof Uint8Array) copy.key = new Uint8Array(cred.key);
	if (cred.keyPassword instanceof Uint8Array) copy.keyPassword = new Uint8Array(cred.keyPassword);
	if (cred.certificate instanceof Uint8Array) copy.certificate = new Uint8Array(cred.certificate);
	return copy;
}

function wipeCredentialCollection(items) {
	if (!items) return;
	if (items instanceof Map) {
		for (const cred of items.values()) wipeCredentials(cred);
		items.clear();
		return;
	}
	if (Array.isArray(items)) {
		for (const cred of items) wipeCredentials(cred);
		items.length = 0;
	}
}

function isEncryptionPolicyError(err) {
	return err?.code === "encryptionPolicyRequired" || /owner-only|cannot preserve|请设置加密方式/i.test(String(err?.message || ""));
}

function parseMergeRangeIndices(rangeText, totalPages) {
	const count = Math.max(1, Number(totalPages) || 1);
	const raw = String(rangeText || "").trim().replace(/[，、；;]+/g, ",");
	if (!raw) return Array.from({ length: count }, (_, i) => i);
	const indices = [];
	for (const token of raw.split(",")) {
		const part = token.trim();
		if (!part) continue;
		const match = part.match(/^(\d+)\s*-\s*(\d+)$/);
		if (match) {
			const a = Number(match[1]);
			const b = Number(match[2]);
			if (!Number.isInteger(a) || !Number.isInteger(b) || a < 1 || b < 1) continue;
			const step = a <= b ? 1 : -1;
			for (let p = a; step > 0 ? p <= b : p >= b; p += step) {
				if (p >= 1 && p <= count) indices.push(p - 1);
			}
		} else if (/^\d+$/.test(part)) {
			const p = Number(part);
			if (p >= 1 && p <= count) indices.push(p - 1);
		}
	}
	return indices;
}

function isContiguousRangeText(rangeText, totalPages) {
	const raw = String(rangeText || "").trim().replace(/；+/g, ";").replace(/，+/g, ",");
	if (!raw) return true;
	if (raw.includes(",")) return false;
	const count = Math.max(1, Number(totalPages) || 1);
	let expected = 1;
	const segs = raw.split(";").map(s => s.trim()).filter(Boolean);
	if (!segs.length) return true;
	for (const seg of segs) {
		const m = seg.match(/^(\d+)(?:\s*-\s*(\d+))?$/);
		if (!m) return false;
		const start = Number(m[1]);
		const end = m[2] !== undefined ? Number(m[2]) : start;
		if (!Number.isInteger(start) || !Number.isInteger(end) || start !== expected || end < start || end > count) return false;
		expected = end + 1;
	}
	return expected === count + 1;
}

function isContiguousSplitPlans(plans, totalPages) {
	if (!Array.isArray(plans) || !plans.length) return true;
	const count = Math.max(1, Number(totalPages) || 1);
	let expected = 0;
	for (const pl of plans) {
		const pages = Array.isArray(pl?.pages) ? pl.pages : [];
		if (!pages.length) return false;
		for (const p of pages) {
			if (p !== expected) return false;
			expected++;
		}
	}
	return expected === count;
}

function formatSpliceError(err, fallback = "处理失败") {
	if (err?.canceled || err?.name === "AbortError") return "已取消";
	const code = String(err?.code || "");
	if (code === "credentialsRequired") return "文档已加密，需解锁后处理";
	if (code === "invalidCredentials") return "口令或凭据无效";
	if (code === "pdfPassword") return "PDF口令缺失或错误";
	if (code === "encryptionPolicyRequired") return "加密文档需确认脱密";
	if (code === "documentPending") return "文档尚未准备完成";
	if (code === "unsupportedEncryption") return "不支持此加密方式";
	const msg = String(err?.message || "").trim();
	if (!msg) return fallback;
	if (/[\u4e00-\u9fff]/.test(msg)) return msg;
	if (/cancel|abort/i.test(msg)) return "已取消";
	if (/password|credential|decrypt|encrypt|owner-only|cannot preserve/i.test(msg)) return "文档受加密保护";
	if (/page\s*range|invalid\s*range|out\s*of\s*range|page\s*index/i.test(msg)) return "页码范围无效";
	if (/no\s*(outline|bookmark)|outline/i.test(msg)) return "文档无可用目录";
	if (/single\s*document|multiple\s*document|sub-?document|document\s*count/i.test(msg)) return "文档仅含单个子文档";
	if (/unsupported|not\s*support|unknown\s*format|invalid\s*format/i.test(msg)) return "暂不支持此格式";
	if (/empty|no\s*pages|no\s*images|no\s*files|zero\s*pages/i.test(msg)) return "无可处理内容";
	if (/corrupt|malformed|unexpected\s*eof|invalid\s*(zip|pdf|ofd|xml|image|file)/i.test(msg)) return "文件损坏或格式无效";
	if (/memory|oom|too\s*large|limit|exceed/i.test(msg)) return "文件过大或超出限制";
	if (/timeout/i.test(msg)) return "处理超时，请重试";
	if (/permission|denied|read\s*only|access/i.test(msg)) return "没有写入权限";
	return fallback;
}

export function mountSpliceFeature(deps) {
	const panel = document.getElementById("splicePanel");
	const button = document.getElementById("spliceButton");
	const fileInput = document.getElementById("spliceFileInput");
	const modeTabs = document.getElementById("spliceTabs");
	const headStat = document.getElementById("spliceStat");
	const viewSeg = document.getElementById("spliceViewSeg");
	const panelBody = document.getElementById("spliceBody");
	const panelOptions = document.getElementById("spliceOptions");
	const footLeft = document.getElementById("spliceFootLeft");
	const statusEl = document.getElementById("spliceStatus");
	const closeBtn = document.getElementById("spliceClose");
	const runBtn = document.getElementById("spliceRun");
	if (!panel || !button) return null;

	const state = {
		mode: "merge",
		mergeView: "list",
		splitView: "pages",
		mergeFilterFile: "all",
		mergePadEven: false,
		mergePageNum: false,
		mergeFiles: [],
		mergePages: [],
		mergePagesEdited: false,
		selectedMergePages: new Set(),
		mergeOpts: {
			format: "ofd",
			compression: 3,
			dpi: 300,
			structure: "single",
			paper: "keep",
			paperDir: "auto",
			paperMargin: 0,
			paperW: 210,
			paperH: 297,
			output: "save",
			fontMode: 0,
			outline: "filename",
			password: "",
		},
		splitSources: [],
		splitActiveIndex: 0,
		splitMode: "ranges",
		splitStep: 1,
		splitPartsCount: 2,
		splitMaxMB: 10,
		splitOutlineLevel: 1,
		splitTilePreset: "2x1",
		splitCuts: new Set(),
		splitRangeText: "",
		splitPlans: [],
		splitOpts: { format: "same", compression: 0, dpi: 300, naming: "{名称}_{序号}", output: nativeHost || window.showDirectoryPicker ? "directory" : "archive" },
		stitchLayout: "grid",
		stitchPreset: "2x2",
		stitchLongPreset: "first",
		stitchCols: 2,
		stitchRows: 2,
		stitchLongSize: 1920,
		stitchSegHeight: 8000,
		stitchAlign: "center",
		stitchGap: 10,
		stitchMargin: 12,
		stitchBg: "#ffffff",
		stitchCutMode: "dashed",
		stitchFormat: "ofd",
		stitchPaper: "a4",
		stitchPaperDir: "portrait",
		stitchPaperFit: "contain",
		stitchPaperW: 210,
		stitchPaperH: 297,
		stitchDPI: 300,
		stitchPaging: "auto",
		stitchItems: [],
		stitchCellRects: [],
		extractSubMode: "embedded",
		extractSource: null,
		extractPageFiles: [],
		extractAssets: [],
		extractDedup: true,
		extractMinPx: 64,
		extractEmbedFormat: "raw",
		extractEmbedPages: "",
		extractEmbedNaming: "{名称}_{序号}",
		extractEmbedOutput: nativeHost || window.showDirectoryPicker ? "directory" : "archive",
		extractPageFormat: "png",
		extractPageDPI: 300,
		extractPageColor: "color",
		extractPageOutput: nativeHost || window.showDirectoryPicker ? "directory" : "archive",
		running: false,
		canceled: false,
	};

	const thumbCache = new Map();
	const thumbPending = new Set();
	let thumbObserver = null;
	let workerSlot = null;
	let workerPromise = null;
	let workerIdleTimer = 0;
	let activeVirtualGrid = null;
	let splitVisualCtx = null;
	let workerSeq = 0;
	let fontKeySeq = 0;
	let fileSeq = 0;
	let blankPageSeq = 0;
	const activeRequests = new Map();
	let activePickTarget = "merge";
	let loadingFiles = false;
	let splitPlanSeq = 0;
	let extractScanSeq = 0;
	let assetObjectURLs = [];
	let rendered = false;
	let hasCurrentDoc = Boolean(deps.hasCurrentDocument?.());

	function clearWorkerIdleTimer() {
		if (!workerIdleTimer) return;
		clearTimeout(workerIdleTimer);
		workerIdleTimer = 0;
	}

	function scheduleWorkerIdleReclaim() {
		clearWorkerIdleTimer();
		if (!workerSlot || panel.open || state.running || loadingFiles || activeRequests.size > 0) return;
		workerIdleTimer = setTimeout(() => {
			workerIdleTimer = 0;
			if (!workerSlot || panel.open || state.running || loadingFiles || activeRequests.size > 0) return;
			const slot = workerSlot;
			workerSlot = null;
			workerPromise = null;
			slot.error = new Error("空闲回收");
			try { slot.worker.terminate(); } catch {}
		}, SPLICE_WORKER_IDLE_MS);
	}

	function destroyVirtualGrid() {
		if (!activeVirtualGrid) return;
		activeVirtualGrid.destroy();
		activeVirtualGrid = null;
	}

	function mountVirtualGrid({ scrollEl, gridEl, count, minColWidth, colGap, rowGap, estRowHeight, initialScrollTop = 0, buildItemHTML, onAfterRender }) {
		destroyVirtualGrid();
		if (!scrollEl || !gridEl) return null;
		let totalCount = Math.max(0, Number(count) || 0);
		let rowHeight = estRowHeight;
		let measured = false;
		let lastStart = -1;
		let lastEnd = -1;
		let lastCols = 0;
		let version = 0;
		let rafId = 0;
		let destroyed = false;
		let pendingScrollTop = initialScrollTop > 0 ? initialScrollTop : 0;
		const computeCols = () => {
			const cs = scrollEl.clientWidth > 0 ? getComputedStyle(scrollEl) : null;
			const padX = cs ? (parseFloat(cs.paddingLeft) || 0) + (parseFloat(cs.paddingRight) || 0) : 24;
			const rawW = gridEl.clientWidth || Math.max(0, scrollEl.clientWidth - padX);
			const w = rawW > 0 ? rawW : 840;
			return Math.max(1, Math.floor((w + colGap) / (minColWidth + colGap)));
		};
		const renderWindow = (force = false) => {
			if (destroyed) return;
			if (totalCount <= 0) {
				if (lastStart !== 0 || lastEnd !== 0 || force) {
					gridEl.style.paddingTop = "0px";
					gridEl.style.paddingBottom = "0px";
					gridEl.replaceChildren();
					lastStart = 0;
					lastEnd = 0;
				}
				return;
			}
			const cols = computeCols();
			const stride = rowHeight + rowGap;
			const totalRows = Math.ceil(totalCount / cols);
			const viewH = scrollEl.clientHeight > 0 ? scrollEl.clientHeight : 420;
			const scrollTop = Math.max(0, pendingScrollTop > 0 ? pendingScrollTop : scrollEl.scrollTop);
			const firstRow = Math.max(0, Math.floor(scrollTop / stride));
			const lastRow = Math.min(totalRows - 1, Math.ceil((scrollTop + viewH) / stride));
			const startRow = Math.max(0, firstRow - SPLICE_VIRTUAL_BUFFER_ROWS);
			const endRow = Math.min(totalRows - 1, lastRow + SPLICE_VIRTUAL_BUFFER_ROWS);
			const startIdx = startRow * cols;
			const endIdx = Math.min(totalCount, (endRow + 1) * cols);
			if (!force && startIdx === lastStart && endIdx === lastEnd && cols === lastCols) return;
			const topPad = startRow * stride;
			const bottomPad = Math.max(0, (totalRows - 1 - endRow) * stride);
			gridEl.style.gridTemplateColumns = `repeat(${cols}, minmax(0, 1fr))`;
			gridEl.style.paddingTop = `${topPad}px`;
			gridEl.style.paddingBottom = `${bottomPad}px`;
			const parts = new Array(endIdx - startIdx);
			for (let idx = startIdx; idx < endIdx; idx++) {
				parts[idx - startIdx] = buildItemHTML(idx, cols);
			}
			gridEl.innerHTML = parts.join("");
			lastStart = startIdx;
			lastEnd = endIdx;
			lastCols = cols;
			if (!measured && gridEl.firstElementChild) {
				const rectH = gridEl.firstElementChild.getBoundingClientRect().height;
				if (rectH > 20) {
					measured = true;
					if (Math.abs(rectH - rowHeight) > 1) {
						rowHeight = rectH;
						const nextStride = rowHeight + rowGap;
						gridEl.style.paddingTop = `${startRow * nextStride}px`;
						gridEl.style.paddingBottom = `${Math.max(0, (totalRows - 1 - endRow) * nextStride)}px`;
					}
				}
			}
			if (pendingScrollTop > 0) {
				const targetTop = pendingScrollTop;
				pendingScrollTop = 0;
				scrollEl.scrollTop = targetTop;
			}
			onAfterRender?.(startIdx, endIdx, cols);
		};
		const schedule = (force = false) => {
			if (destroyed) return;
			if (force) version++;
			if (rafId) return;
			const capturedVersion = version;
			rafId = requestAnimationFrame(() => {
				rafId = 0;
				renderWindow(force || capturedVersion !== version);
			});
		};
		const onScroll = () => schedule(false);
		scrollEl.addEventListener("scroll", onScroll, { passive: true });
		let ro = null;
		if (typeof ResizeObserver === "function") {
			ro = new ResizeObserver(() => schedule(true));
			ro.observe(scrollEl);
		}
		renderWindow(true);
		const api = {
			refresh(force = true) { renderWindow(force); },
			updateCount(nextCount) {
				totalCount = Math.max(0, Number(nextCount) || 0);
				renderWindow(true);
			},
			getCols() { return lastCols || computeCols(); },
			getRange() { return [lastStart, lastEnd]; },
			destroy() {
				if (destroyed) return;
				destroyed = true;
				if (rafId) {
					cancelAnimationFrame(rafId);
					rafId = 0;
				}
				scrollEl.removeEventListener("scroll", onScroll);
				ro?.disconnect();
			},
		};
		activeVirtualGrid = api;
		return api;
	}

	function clearMergePassword() {
		state.mergeOpts.password = "";
		const pwdEl = panelOptions?.querySelector("#coMPwd");
		if (pwdEl) pwdEl.value = "";
	}

	function cancelThumbRequests(sourceId = "") {
		if (!sourceId && thumbObserver) {
			thumbObserver.disconnect();
			thumbObserver = null;
		}
		if (workerSlot && !workerSlot.error) {
			for (const [id, req] of activeRequests) {
				if (req.slot !== workerSlot || !req.thumb) continue;
				if (sourceId && req.sourceId !== sourceId) continue;
				try { workerSlot.worker.postMessage({ type: "cancel", id }); } catch {}
			}
		}
		if (sourceId) {
			const prefix = `${sourceId}:`;
			for (const key of Array.from(thumbPending)) {
				if (key.startsWith(prefix)) thumbPending.delete(key);
			}
		} else {
			thumbPending.clear();
		}
	}

	function bindHorizontalWheel(container) {
		if (!container) return;
		container.addEventListener("wheel", e => {
			if (container.scrollWidth <= container.clientWidth) return;
			const delta = Math.abs(e.deltaY) >= Math.abs(e.deltaX) ? e.deltaY : e.deltaX;
			if (!delta) return;
			e.preventDefault();
			container.scrollLeft += delta;
		}, { passive: false });
	}

	function revokeAssetURLs() {
		for (const url of assetObjectURLs) {
			try { URL.revokeObjectURL(url); } catch {}
		}
		assetObjectURLs = [];
	}

	function revokeThumbsForFile(fileId) {
		if (!fileId) return;
		const prefix = `${fileId}:`;
		for (const [key, url] of thumbCache) {
			if (!key.startsWith(prefix)) continue;
			try { URL.revokeObjectURL(url); } catch {}
			thumbCache.delete(key);
		}
	}

	function revokeThumbURLs() {
		for (const url of thumbCache.values()) {
			try { URL.revokeObjectURL(url); } catch {}
		}
		thumbCache.clear();
		thumbPending.clear();
	}

	function collectNativeFiles() {
		const files = [];
		for (const f of state.mergeFiles) if (f?.file) files.push(f.file);
		for (const f of state.splitSources) if (f?.file) files.push(f.file);
		for (const f of state.stitchItems) if (f?.file) files.push(f.file);
		if (state.extractSource?.file) files.push(state.extractSource.file);
		for (const f of state.extractPageFiles) if (f?.file) files.push(f.file);
		return files;
	}

	function releaseFiles(files) {
		const list = (Array.isArray(files) ? files : [files]).filter(Boolean);
		if (list.length) void deps.releaseNative?.(list);
	}

	function postWorkerCall(slot, name, args, options = null) {
		const signal = options?.signal || null;
		if (signal?.aborted) return Promise.reject(Object.assign(new Error("已取消"), { canceled: true, name: "AbortError" }));
		clearWorkerIdleTimer();
		const id = ++workerSeq;
		const isTask = Boolean(options?.task);
		const isThumb = Boolean(options?.thumb);
		const sourceId = String(options?.sourceId || "");
		const onFile = typeof options?.onFile === "function" ? options.onFile : null;
		return new Promise((resolve, reject) => {
			let cleanup = null;
			if (signal) {
				const onAbort = () => {
					const pending = activeRequests.get(id);
					if (!pending) return;
					try { slot.worker.postMessage({ type: "cancel", id }); } catch {}
				};
				signal.addEventListener("abort", onAbort, { once: true });
				cleanup = () => signal.removeEventListener("abort", onAbort);
			}
			activeRequests.set(id, { slot, resolve, reject, task: isTask, thumb: isThumb, sourceId, onFile, cleanup });
			try {
				slot.worker.postMessage({ id, name, args });
			} catch (err) {
				activeRequests.delete(id);
				cleanup?.();
				scheduleWorkerIdleReclaim();
				reject(err);
			}
		});
	}

	function syncWorkerContext(slot, signal = null) {
		if (!slot || slot.error) return Promise.resolve();
		const next = slot.syncQueue.catch(() => {}).then(async () => {
			if (slot.error || signal?.aborted) return;
			const compat = deps.getCompatibility?.();
			if (compat && compat.version !== slot.compatVersion) {
				await postWorkerCall(slot, "ofdgoSetCompatibility", [compat.payload], { signal });
				if (slot.error || signal?.aborted) return;
				slot.compatVersion = compat.version;
			}
			const fontVer = deps.getFontVersion?.();
			if (fontVer !== undefined && fontVer !== slot.fontVersion && typeof deps.getBatchFonts === "function") {
				const fonts = await deps.getBatchFonts();
				if (slot.error || signal?.aborted) return;
				if (Array.isArray(fonts) && fonts.length > 0) {
					const key = `tool-fonts-${++fontKeySeq}`;
					await postWorkerCall(slot, "ofdgoSetBatchFonts", [fonts, key], { signal });
					if (slot.error || signal?.aborted) return;
					slot.batchFontKey = key;
					slot.fontVersion = fontVer;
				} else if (slot.batchFontKey) {
					const oldKey = slot.batchFontKey;
					await postWorkerCall(slot, "ofdgoSetBatchFonts", [null, oldKey], { signal });
					if (slot.error || signal?.aborted) return;
					slot.batchFontKey = "";
					slot.fontVersion = fontVer;
				} else {
					slot.fontVersion = fontVer;
				}
			}
		});
		slot.syncQueue = next;
		return next;
	}

	function injectBackendOption(name, args) {
		if (!SPLICE_BACKEND_TOOLS.has(name) || !Array.isArray(args)) return args;
		const backend = String(deps.getRenderBackend?.() || "default").trim() || "default";
		const idx = name === "ofdgoToolThumb" ? 2 : 1;
		const nextArgs = args.slice();
		const rawOpts = nextArgs[idx];
		if (rawOpts && typeof rawOpts === "object" && !Array.isArray(rawOpts)) {
			if (!rawOpts.backend) nextArgs[idx] = { ...rawOpts, backend };
		} else {
			nextArgs[idx] = { backend };
		}
		return nextArgs;
	}

	function ensureWorker() {
		clearWorkerIdleTimer();
		if (workerSlot && !workerSlot.error) return Promise.resolve(workerSlot);
		if (workerPromise) return workerPromise;
		workerPromise = new Promise((resolve, reject) => {
			const worker = createEngineWorker({ batch: true });
			const slot = { worker, error: null, ready: false, compatVersion: "", fontVersion: "", batchFontKey: "", syncQueue: Promise.resolve() };
			workerSlot = slot;
			const fail = err => {
				slot.error = err;
				if (workerSlot === slot) workerSlot = null;
				workerPromise = null;
				clearWorkerIdleTimer();
				try { worker.terminate(); } catch {}
				for (const [id, req] of activeRequests) {
					if (req.slot !== slot) continue;
					activeRequests.delete(id);
					req.cleanup?.();
					req.reject(err);
				}
				if (!slot.ready) reject(err);
			};
			worker.onerror = ev => fail(new Error(ev.message || "拼拆引擎异常"));
			worker.onmessageerror = () => fail(new Error("拼拆数据传递失败"));
			worker.onmessage = ({ data }) => {
				if (data.type === "ready") {
					slot.ready = true;
					workerPromise = null;
					void syncWorkerContext(slot).catch(() => {}).finally(() => {
						if (slot.error) reject(slot.error);
						else resolve(slot);
					});
					return;
				}
				if (data.type === "exit") {
					fail(new Error(data.error || "拼拆引擎退出"));
					return;
				}
				if (data.type === "tool-file") {
					const req = activeRequests.get(data.id);
					if (!req || typeof req.onFile !== "function") {
						try { worker.postMessage({ type: "tool-file-ack", request: data.request, aborted: true }); } catch {}
						return;
					}
					Promise.resolve().then(() => req.onFile(data.file)).then(
						() => {
							try { worker.postMessage({ type: "tool-file-ack", request: data.request, aborted: false }); } catch {}
						},
						err => {
							const aborted = Boolean(err?.canceled || err?.name === "AbortError" || state.canceled);
							try { worker.postMessage({ type: "tool-file-ack", request: data.request, error: aborted ? "" : (err?.message || "写入失败"), aborted }); } catch {}
						},
					);
					return;
				}
				const req = activeRequests.get(data.id);
				if (!req) return;
				activeRequests.delete(data.id);
				req.cleanup?.();
				if (data.ok) req.resolve(data.data);
				else req.reject(Object.assign(new Error(data.error || "处理失败"), {
					canceled: Boolean(data.canceled),
					code: String(data.code || ""),
					name: data.canceled ? "AbortError" : "Error",
				}));
				scheduleWorkerIdleReclaim();
			};
		});
		return workerPromise;
	}

	async function callTool(name, args, options = null) {
		const signal = options?.signal || null;
		if (signal?.aborted) throw Object.assign(new Error("已取消"), { canceled: true, name: "AbortError" });
		const slot = await ensureWorker();
		if (signal?.aborted) throw Object.assign(new Error("已取消"), { canceled: true, name: "AbortError" });
		if (name !== "ofdgoSetCompatibility" && name !== "ofdgoSetBatchFonts") {
			await syncWorkerContext(slot, signal).catch(err => {
				if (err?.canceled || err?.name === "AbortError" || signal?.aborted) throw err;
			});
			if (signal?.aborted) throw Object.assign(new Error("已取消"), { canceled: true, name: "AbortError" });
		}
		const callArgs = injectBackendOption(name, args);
		return postWorkerCall(slot, name, callArgs, options);
	}

	function cancelRunningTask() {
		cancelThumbRequests();
		if (!state.running || state.canceled) return;
		state.canceled = true;
		if (runBtn) runBtn.disabled = true;
		if (workerSlot && !workerSlot.error) {
			for (const [id, req] of activeRequests) {
				if (req.slot === workerSlot && req.task) {
					try { workerSlot.worker.postMessage({ type: "cancel", id }); } catch {}
				}
			}
		}
		setStatus("正在取消");
	}

	function setStatus(text) {
		if (statusEl) statusEl.textContent = String(text || "");
	}

	function syncRunningUI() {
		if (button) {
			if (state.running) button.setAttribute("data-running", "");
			else button.removeAttribute("data-running");
		}
		if (closeBtn) closeBtn.textContent = state.running ? "收起" : "关闭";
		for (const area of [modeTabs, viewSeg, panelBody, panelOptions, footLeft]) {
			if (area) area.inert = state.running;
		}
		updateRunButton();
	}

	function setRunning(running) {
		const next = Boolean(running);
		if (state.running === next) {
			syncRunningUI();
			if (!next) scheduleWorkerIdleReclaim();
			return;
		}
		state.running = next;
		if (!next) state.canceled = false;
		else clearWorkerIdleTimer();
		deps.onRunningChange?.(next);
		syncRunningUI();
		if (!next) scheduleWorkerIdleReclaim();
	}

	function syncCurrentDoc(available) {
		hasCurrentDoc = available === undefined ? Boolean(deps.hasCurrentDocument?.()) : Boolean(available);
		const curBtn = footLeft?.querySelector("#cfCur");
		if (curBtn) curBtn.disabled = !hasCurrentDoc;
	}

	function updateRunButton() {
		if (!runBtn) return;
		if (state.running) {
			runBtn.textContent = "取消";
			runBtn.disabled = state.canceled;
			return;
		}
		const labels = { merge: "合并", split: "拆分", stitch: "拼图", extract: "提图" };
		runBtn.textContent = labels[state.mode] || "执行";
		let hasData = false;
		if (state.mode === "merge") hasData = state.mergePages.length > 0;
		else if (state.mode === "split") hasData = state.splitSources.length > 0;
		else if (state.mode === "stitch") hasData = state.stitchItems.length > 0;
		else hasData = state.extractSubMode === "embedded" ? state.extractAssets.some(a => a.selected) : state.extractPageFiles.length > 0;
		runBtn.disabled = !hasData;
	}

	function rebuildMergePagesFromFiles() {
		const pages = [];
		let seq = 1;
		for (const f of state.mergeFiles) {
			const pageIndices = parseMergeRangeIndices(f.range, f.pages);
			for (const i of pageIndices) {
				pages.push({
					uid: `p_${f.id}_${i}_${seq++}`,
					fileId: f.id,
					fmt: extUpper(f.name, f.format),
					pageIndex: i,
					rotate: f.rotate || 0,
					color: f.color,
					blank: false,
				});
			}
			if (state.mergePadEven && pageIndices.length % 2 === 1) {
				pages.push({
					uid: `pad_${f.id}_${seq++}`,
					fileId: f.id,
					fmt: "补白",
					pageIndex: -1,
					rotate: 0,
					color: f.color,
					blank: true,
				});
			}
		}
		state.mergePages = pages;
		state.mergePagesEdited = false;
		state.selectedMergePages.clear();
		if (state.mergeFilterFile !== "all" && !state.mergeFiles.some(f => f.id === state.mergeFilterFile)) {
			state.mergeFilterFile = "all";
		}
	}

	async function runWithSourceCredentials(source, invoke, opts = null) {
		let credentials = cloneCredentials(opts?.initialCredentials);
		let allowDecrypted = Boolean(opts?.allowDecrypted !== undefined ? opts.allowDecrypted : source?.allowDecrypted);
		const isCanceled = opts?.isCanceled || (() => state.canceled);
		const fileName = source?.name || "";
		try {
			for (;;) {
				if (isCanceled()) throw Object.assign(new Error("已取消"), { canceled: true, name: "AbortError" });
				const attemptCred = cloneCredentials(credentials);
				try {
					const result = await invoke(attemptCred, allowDecrypted);
					return { result, credentials: opts?.returnCredentials ? cloneCredentials(credentials) : null, allowDecrypted };
				} catch (err) {
					if (isCanceled() || err?.canceled || err?.name === "AbortError") throw err;
					if (opts?.confirmDecrypt && isEncryptionPolicyError(err) && !allowDecrypted) {
						const ok = typeof deps.requestConfirmation === "function"
							? await deps.requestConfirmation(opts.confirmDecrypt)
							: false;
						if (!ok || isCanceled()) throw Object.assign(new Error("已取消"), { canceled: true, name: "AbortError" });
						allowDecrypted = true;
						if (source && opts?.persistAllowDecrypted !== false) source.allowDecrypted = true;
						continue;
					}
					if (CREDENTIAL_ERROR_CODES.has(err?.code) && typeof deps.requestCredentials === "function") {
						const passwordOnly = err.code === "pdfPassword" || /\.pdf$/i.test(fileName);
						const code = err.code === "pdfPassword" ? (credentials ? "invalidCredentials" : "credentialsRequired") : err.code;
						wipeCredentials(credentials);
						credentials = await deps.requestCredentials(code, passwordOnly, fileName, isCanceled);
						if (!credentials || isCanceled()) throw Object.assign(new Error("已取消"), { canceled: true, name: "AbortError" });
						continue;
					}
					throw err;
				} finally {
					wipeCredentials(attemptCred);
				}
			}
		} finally {
			wipeCredentials(credentials);
		}
	}

	async function runWithMultiSourceCredentials(sources, invoke, opts = null) {
		const credMap = new Map();
		const probedIds = new Set();
		let allowDecrypted = Boolean(opts?.allowDecrypted);
		const isCanceled = opts?.isCanceled || (() => state.canceled);
		const list = Array.isArray(sources) ? sources : [];
		try {
			for (;;) {
				if (isCanceled()) throw Object.assign(new Error("已取消"), { canceled: true, name: "AbortError" });
				const attemptCreds = list.map(src => cloneCredentials(credMap.get(src.id)));
				try {
					return await invoke(attemptCreds, allowDecrypted);
				} catch (err) {
					if (isCanceled() || err?.canceled || err?.name === "AbortError") throw err;
					if (opts?.confirmDecrypt && isEncryptionPolicyError(err) && !allowDecrypted) {
						const ok = typeof deps.requestConfirmation === "function"
							? await deps.requestConfirmation(opts.confirmDecrypt)
							: false;
						if (!ok || isCanceled()) throw Object.assign(new Error("已取消"), { canceled: true, name: "AbortError" });
						allowDecrypted = true;
						continue;
					}
					if (CREDENTIAL_ERROR_CODES.has(err?.code) && typeof deps.requestCredentials === "function") {
						let targets = list.filter(src => src?.encrypted && !probedIds.has(src.id));
						if (!targets.length) targets = list.filter(src => src && !probedIds.has(src.id));
						if (!targets.length) throw err;
						let unlocked = 0;
						for (const src of targets) {
							if (isCanceled()) throw Object.assign(new Error("已取消"), { canceled: true, name: "AbortError" });
							const probed = await runWithSourceCredentials(
								src,
								probeCred => callTool("ofdgoToolProbe", [src.file, probeCred ? { credentials: probeCred } : {}], { task: true }),
								{ returnCredentials: true, isCanceled },
							);
							probedIds.add(src.id);
							if (probed.credentials) {
								wipeCredentials(credMap.get(src.id));
								credMap.set(src.id, probed.credentials);
								src.encrypted = true;
								unlocked++;
							}
						}
						if (unlocked > 0) continue;
					}
					throw err;
				} finally {
					wipeCredentialCollection(attemptCreds);
				}
			}
		} finally {
			wipeCredentialCollection(credMap);
		}
	}

	async function probeSourceFile(file, opts = null) {
		const fileName = file.name || "未命名.ofd";
		const { result: info, credentials } = await runWithSourceCredentials(
			{ name: fileName },
			attemptCred => callTool("ofdgoToolProbe", [file, attemptCred ? { credentials: attemptCred } : {}]),
			{ returnCredentials: Boolean(opts?.returnCredentials), isCanceled: () => state.running && state.canceled },
		);
		const item = {
			id: `f_${++fileSeq}`,
			file,
			name: fileName,
			format: String(info.format || ""),
			pages: Math.max(1, Number(info.pages) || 1),
			encrypted: Boolean(info.encrypted),
			allowDecrypted: false,
			range: "",
			rotate: 0,
		};
		if (opts?.returnCredentials) return { item, credentials };
		return item;
	}

	function isThumbSourceAlive(sourceId) {
		return state.mergeFiles.some(f => f.id === sourceId) || state.splitSources.some(f => f.id === sourceId);
	}

	async function requestThumbURL(source, pageIndex) {
		if (!source || pageIndex < 0) return "";
		const key = `${source.id}:${pageIndex}`;
		if (thumbCache.has(key)) return thumbCache.get(key);
		if (thumbPending.has(key)) return "";
		thumbPending.add(key);
		try {
			const res = await callTool("ofdgoToolThumb", [source.file, pageIndex, { maxSide: 160 }], { thumb: true, sourceId: source.id });
			if (!isThumbSourceAlive(source.id)) return "";
			if (res?.bytes?.byteLength) {
				const url = URL.createObjectURL(new Blob([res.bytes], { type: res.mime || "image/png" }));
				thumbCache.set(key, url);
				panelBody?.querySelectorAll(`img[data-thumb-key="${CSS.escape(key)}"]`).forEach(imgEl => {
					imgEl.src = url;
					imgEl.hidden = false;
				});
				return url;
			}
		} catch {}
		finally {
			thumbPending.delete(key);
		}
		return "";
	}

	function scheduleVisibleThumbs() {
		if (thumbObserver) {
			thumbObserver.disconnect();
			thumbObserver = null;
		}
		const imgs = panelBody?.querySelectorAll("img[data-thumb-key]");
		if (!imgs?.length) return;
		const sourceById = new Map();
		for (const f of state.mergeFiles) sourceById.set(f.id, f);
		for (const f of state.splitSources) sourceById.set(f.id, f);
		const loadImg = img => {
			const key = img.dataset.thumbKey;
			if (!key) return;
			if (thumbCache.has(key)) {
				img.src = thumbCache.get(key);
				img.hidden = false;
				return;
			}
			const cut = key.lastIndexOf(":");
			const src = sourceById.get(key.slice(0, cut));
			const pageIndex = Number(key.slice(cut + 1));
			if (src && Number.isInteger(pageIndex) && pageIndex >= 0) void requestThumbURL(src, pageIndex);
		};
		const scrollRoot = panelBody?.querySelector(".splice-grid-scroll") || null;
		if (typeof IntersectionObserver === "function" && scrollRoot) {
			thumbObserver = new IntersectionObserver(entries => {
				for (const entry of entries) {
					if (!entry.isIntersecting) continue;
					thumbObserver?.unobserve(entry.target);
					loadImg(entry.target);
				}
			}, { root: scrollRoot, rootMargin: "240px 0px" });
			for (const img of imgs) {
				const key = img.dataset.thumbKey;
				if (key && thumbCache.has(key)) loadImg(img);
				else thumbObserver.observe(img);
			}
			return;
		}
		let budget = 24;
		for (const img of imgs) {
			const key = img.dataset.thumbKey;
			if (!key) continue;
			if (thumbCache.has(key)) {
				loadImg(img);
				continue;
			}
			if (budget <= 0) break;
			budget--;
			loadImg(img);
		}
	}

	function acceptDroppedFiles(files) {
		const list = Array.from(files || []).filter(Boolean);
		if (!list.length) return [];
		const docsOnly = state.mode === "extract" && state.extractSubMode === "embedded";
		const accepted = list.filter(f => {
			const name = String(f.name || "");
			return docsOnly ? SPLICE_DOC_EXT_RE.test(name) : (SPLICE_DOC_EXT_RE.test(name) || SPLICE_IMG_EXT_RE.test(name));
		});
		if (docsOnly && accepted.length > 1) return [accepted[0]];
		return accepted;
	}

	async function addFilesForMode(files, targetMode = state.mode) {
		const list = Array.from(files || []).filter(Boolean);
		if (!list.length) return;
		if (state.running || loadingFiles) {
			releaseFiles(list);
			return;
		}
		const targetSubMode = state.extractSubMode;
		loadingFiles = true;
		deps.ensureFonts?.();
		setStatus("正在读取");
		const probed = [];
		const tempCreds = [];
		const consumed = new Set();
		try {
			for (const file of list) {
				const res = await probeSourceFile(file, { returnCredentials: true });
				probed.push(res.item);
				tempCreds.push(res.credentials);
			}
			if (state.running) throw new Error("任务运行中");
			let refreshOk = true;
			if (targetMode === "merge") {
				for (const item of probed) {
					item.color = SOURCE_COLORS[state.mergeFiles.length % SOURCE_COLORS.length];
					state.mergeFiles.push(item);
					consumed.add(item.file);
				}
				rebuildMergePagesFromFiles();
			} else if (targetMode === "split") {
				const startIdx = state.splitSources.length;
				for (const item of probed) {
					state.splitSources.push(item);
					consumed.add(item.file);
				}
				state.splitActiveIndex = startIdx;
				state.splitCuts = new Set();
				state.splitRangeText = "";
				refreshOk = await refreshSplitPlans(tempCreds[0], { skipRender: true });
			} else if (targetMode === "stitch") {
				for (const item of probed) {
					state.stitchItems.push({
						id: item.id,
						file: item.file,
						name: item.name,
						format: item.format,
						pages: item.pages,
						encrypted: item.encrypted,
						allowDecrypted: false,
						rotate: 0,
					});
					consumed.add(item.file);
				}
			} else {
				if (targetSubMode === "embedded") {
					const oldFile = state.extractSource?.file;
					state.extractSource = probed[0];
					consumed.add(probed[0].file);
					const extra = list.filter(f => !consumed.has(f));
					releaseFiles([oldFile, ...extra]);
					refreshOk = await refreshExtractAssets(tempCreds[0], { skipRender: true });
				} else {
					for (const item of probed) {
						state.extractPageFiles.push(item);
						consumed.add(item.file);
					}
				}
			}
			if (refreshOk && !state.running && state.mode === targetMode) setStatus("");
			render();
		} catch (err) {
			releaseFiles(list.filter(f => !consumed.has(f)));
			if (!state.running) setStatus(formatSpliceError(err, "读取失败"));
		} finally {
			wipeCredentialCollection(tempCreds);
			loadingFiles = false;
			scheduleWorkerIdleReclaim();
		}
	}

	async function importCurrentDocument() {
		if (state.running || !hasCurrentDoc) return;
		try {
			const current = await deps.getCurrentDocumentFile?.();
			if (!current) {
				syncCurrentDoc(false);
				return;
			}
			await addFilesForMode([current], state.mode);
		} catch (err) {
			if (err?.canceled || err?.name === "AbortError") setStatus("");
			else setStatus(formatSpliceError(err, "导入失败"));
		}
	}

	async function pickFiles(targetMode, multiple, docsOnly = false) {
		if (state.running) return;
		if (!nativeHost && window.showOpenFilePicker) {
			try {
				const handles = await window.showOpenFilePicker({ multiple, types: docsOnly ? SPLICE_DOC_TYPES : SPLICE_MIXED_TYPES });
				const files = await Promise.all(handles.map(handle => handle.getFile()));
				if (files.length) await addFilesForMode(files, targetMode);
			} catch (err) {
				if (err?.name !== "AbortError") setStatus(formatSpliceError(err, "选择失败"));
			}
			return;
		}
		activePickTarget = targetMode;
		fileInput.accept = docsOnly ? SPLICE_DOC_ACCEPT : SPLICE_ACCEPT;
		fileInput.multiple = multiple;
		fileInput.click();
	}

	function activeSplitSource() {
		return state.splitSources[state.splitActiveIndex] || null;
	}

	function effectiveSplitFormat(source = activeSplitSource()) {
		return state.splitOpts.format === "same" ? String(source?.format || "").toLowerCase() : state.splitOpts.format;
	}

	function buildSplitRangeExprFromCuts(totalPages) {
		const cuts = Array.from(state.splitCuts).filter(c => c >= 1 && c < totalPages).sort((a, b) => a - b);
		const parts = [];
		let start = 1;
		for (const cut of cuts) {
			parts.push(start === cut ? String(start) : `${start}-${cut}`);
			start = cut + 1;
		}
		if (start <= totalPages) parts.push(start === totalPages ? String(start) : `${start}-${totalPages}`);
		return parts.join(";");
	}

	function buildSplitPayload(source, extra = {}) {
		const rangeExpr = state.splitMode === "ranges" ? (state.splitRangeText || (state.splitCuts.size ? buildSplitRangeExprFromCuts(source.pages) : "")) : "";
		const effFmt = effectiveSplitFormat(source);
		return {
			mode: state.splitMode,
			name: source.name,
			inputFormat: source.format,
			format: state.splitOpts.format,
			rangeExpr,
			pageCount: Math.max(1, Number(state.splitStep) || 1),
			partCount: Math.max(1, Number(state.splitPartsCount) || 2),
			outlineLevel: Math.max(1, Number(state.splitOutlineLevel) || 1),
			maxMB: Math.max(0.1, Number(state.splitMaxMB) || 10),
			tilePreset: state.splitTilePreset,
			naming: state.splitOpts.naming || "{名称}_{序号}",
			compression: SPLICE_LOSSLESS_ONLY_FORMATS.has(effFmt) ? { mode: 0 } : (COMPRESSION_PRESETS[Number(state.splitOpts.compression) || 0] || { mode: 0 }),
			...(SPLICE_RASTER_FORMATS.has(effFmt) ? { dpi: Number(state.splitOpts.dpi) || 300 } : {}),
			archive: state.splitOpts.output === "archive",
			allowDecrypted: Boolean(source.allowDecrypted),
			...extra,
		};
	}

	function canUseSplitCuts(src, plans = state.splitPlans) {
		return Boolean(src)
			&& state.splitMode !== "parity"
			&& state.splitMode !== "docs"
			&& isContiguousSplitPlans(plans, src.pages)
			&& !(state.splitMode === "ranges" && state.splitRangeText && !isContiguousRangeText(state.splitRangeText, src.pages));
	}

	function computeSplitVisualMap(plans, allowCuts) {
		const pageToGroup = new Map();
		const activeCuts = new Set();
		plans.forEach((pl, gi) => {
			const pages = Array.isArray(pl.pages) ? pl.pages : [];
			for (const p of pages) {
				if (!pageToGroup.has(p)) pageToGroup.set(p, gi);
			}
			if (allowCuts && pages.length && gi < plans.length - 1) {
				activeCuts.add(pages[pages.length - 1] + 1);
			}
		});
		return { pageToGroup, activeCuts };
	}

	function buildSplitPlanBarHTML(plans) {
		if (!plans.length) return "";
		const hasCuts = state.splitCuts.size > 0 || state.splitRangeText !== "";
		return `<div class="splice-plan-bar">
			<span class="splice-muted">预览</span>
			<div class="splice-plan-tags">
				${plans.map((pl, idx) => `<span class="splice-plan-tag"><span class="splice-dot" style="background:${SOURCE_COLORS[idx % SOURCE_COLORS.length]}"></span>${escapeHTML(pl.title || `第${pad2(idx + 1)}份`)} · ${escapeHTML(pl.rangeText || "")}</span>`).join("")}
			</div>
			${plans.length > 1 ? `<span class="splice-muted">共${plans.length}份</span>` : ""}
			${hasCuts ? `<button type="button" class="button splice-mini" id="csResetCuts">重置</button>` : ""}
		</div>`;
	}

	function bindSplitResetCuts() {
		const resetCutsBtn = panelBody.querySelector("#csResetCuts");
		if (resetCutsBtn) resetCutsBtn.onclick = () => {
			state.splitCuts = new Set();
			state.splitRangeText = "";
			setStatus("");
			void refreshSplitPlans();
		};
	}

	function bindSplitRangeInput(rangeEl) {
		if (!rangeEl) return;
		rangeEl.onchange = () => {
			const curSrc = activeSplitSource();
			state.splitRangeText = rangeEl.value.trim().replace(/；+/g, ";").replace(/，+/g, ",");
			if (!curSrc) return;
			const nextCuts = new Set();
			if (isContiguousRangeText(state.splitRangeText, curSrc.pages)) {
				for (const seg of state.splitRangeText.split(";")) {
					const m = seg.trim().match(/(\d+)\s*$/);
					if (m) {
						const end = Number(m[1]);
						if (end >= 1 && end < curSrc.pages) nextCuts.add(end);
					}
				}
			}
			state.splitCuts = nextCuts;
			void refreshSplitPlans();
		};
	}

	function patchSplitPagesInPlace(src) {
		if (!src || state.mode !== "split" || state.splitView !== "pages" || state.splitMode === "tile") return false;
		const splitStrip = panelBody.querySelector(".splice-split-strip");
		if (!splitStrip) return false;
		const allowCuts = canUseSplitCuts(src, state.splitPlans);
		if (splitStrip.dataset.sourceId !== src.id) return false;
		if (Number(splitStrip.dataset.pageCount) !== src.pages) return false;
		if (splitStrip.dataset.allowCuts !== (allowCuts ? "1" : "0")) return false;
		if (splitStrip.dataset.splitMode !== state.splitMode) {
			if (state.splitMode !== "ranges") return false;
			const modeSel = panelBody.querySelector("#csMode");
			if (modeSel) modeSel.value = "ranges";
			const controls = panelBody.querySelector(".splice-split-controls");
			if (controls) {
				let paramWrap = controls.querySelector(".splice-split-param");
				if (!paramWrap) {
					paramWrap = document.createElement("div");
					paramWrap.className = "splice-split-param";
					controls.append(paramWrap);
				}
				paramWrap.innerHTML = `<label>范围</label><input id="csRange" type="text" value="${escapeHTML(state.splitRangeText)}">`;
				bindSplitRangeInput(paramWrap.querySelector("#csRange"));
			}
			splitStrip.dataset.splitMode = "ranges";
		}
		const rangeEl = panelBody.querySelector("#csRange");
		if (rangeEl && state.splitMode === "ranges") rangeEl.value = state.splitRangeText;
		const plans = state.splitPlans;
		const { pageToGroup, activeCuts } = computeSplitVisualMap(plans, allowCuts);
		if (splitVisualCtx && splitVisualCtx.sourceId === src.id) {
			splitVisualCtx.plans = plans;
			splitVisualCtx.visualMap = { pageToGroup, activeCuts };
			splitVisualCtx.allowCuts = allowCuts;
		}
		const items = splitStrip.children;
		for (let i = 0; i < items.length; i++) {
			const itemEl = items[i];
			const p = itemEl.dataset.pageIndex !== undefined ? Number(itemEl.dataset.pageIndex) : i;
			const gi = pageToGroup.has(p) ? pageToGroup.get(p) : -1;
			const col = gi >= 0 ? SOURCE_COLORS[gi % SOURCE_COLORS.length] : "#8e969e";
			const pillText = gi >= 0 ? (plans[gi]?.title || `第${pad2(gi + 1)}份`) : "未选";
			const pillEl = itemEl.querySelector(".splice-group-pill");
			if (pillEl) {
				pillEl.textContent = pillText;
				pillEl.style.background = `color-mix(in srgb,${col} 15%,transparent)`;
				pillEl.style.color = col;
			}
			const slotEl = itemEl.querySelector(".splice-cut-slot");
			if (slotEl) slotEl.classList.toggle("active", allowCuts && activeCuts.has(p + 1));
		}
		const surface = panelBody.querySelector(".splice-surface");
		const oldPlanBar = surface?.querySelector(".splice-plan-bar");
		const nextPlanBarHTML = buildSplitPlanBarHTML(plans);
		if (oldPlanBar) oldPlanBar.remove();
		if (surface && nextPlanBarHTML) {
			surface.insertAdjacentHTML("beforeend", nextPlanBarHTML);
			bindHorizontalWheel(surface.querySelector(".splice-plan-tags"));
			bindSplitResetCuts();
		}
		headStat.textContent = `${src.pages}页 · ${plans.length}份`;
		updateRunButton();
		return true;
	}

	async function refreshSplitPlans(tempCreds = null, opts = null) {
		const seq = ++splitPlanSeq;
		const src = activeSplitSource();
		if (!src) {
			state.splitPlans = [];
			if (!opts?.skipRender && state.mode === "split") render();
			return true;
		}
		try {
			const { result: res } = await runWithSourceCredentials(
				src,
				(attemptCred, allowDecrypted) => callTool("ofdgoToolSplit", [src.file, buildSplitPayload(src, {
					planOnly: true,
					allowDecrypted,
					...(attemptCred ? { credentials: attemptCred } : {}),
				})]),
				{
					initialCredentials: tempCreds,
					confirmDecrypt: `“${src.name}”拆分结果将不保留原加密，是否按明文继续？`,
					isCanceled: () => seq !== splitPlanSeq || state.running,
				},
			);
			if (seq !== splitPlanSeq) return false;
			state.splitPlans = Array.isArray(res?.plans) ? res.plans : [];
			if (state.mode === "split") {
				setStatus("");
				if (!opts?.skipRender && !patchSplitPagesInPlace(src)) render();
			}
			return true;
		} catch (err) {
			if (seq === splitPlanSeq && state.mode === "split") setStatus(formatSpliceError(err, "预估失败"));
			return false;
		}
	}

	async function refreshExtractAssets(tempCreds = null, opts = null) {
		const seq = ++extractScanSeq;
		const src = state.extractSource;
		if (!src) {
			revokeAssetURLs();
			state.extractAssets = [];
			if (!opts?.skipRender && state.mode === "extract" && state.extractSubMode === "embedded") render();
			return true;
		}
		if (state.mode === "extract" && state.extractSubMode === "embedded") setStatus("正在扫描");
		try {
			const { result: res } = await runWithSourceCredentials(
				src,
				(attemptCred, allowDecrypted) => callTool("ofdgoToolExtract", [src.file, {
					inspectOnly: true,
					inputFormat: src.format,
					pageRange: state.extractEmbedPages.trim(),
					deduplicate: state.extractDedup,
					minPx: Number(state.extractMinPx) || 0,
					...(allowDecrypted ? { allowDecrypted: true } : {}),
					...(attemptCred ? { credentials: attemptCred } : {}),
				}]),
				{
					initialCredentials: tempCreds,
					confirmDecrypt: `“${src.name}”提取结果将不保留原加密，是否按明文继续？`,
					isCanceled: () => seq !== extractScanSeq || state.running,
				},
			);
			if (seq !== extractScanSeq) return false;
			const list = Array.isArray(res?.images) ? res.images : [];
			const nextURLs = [];
			const nextAssets = list.map(item => {
				let thumbUrl = "";
				if (item.thumb?.byteLength) {
					thumbUrl = URL.createObjectURL(new Blob([item.thumb], { type: "image/png" }));
					nextURLs.push(thumbUrl);
				}
				const { thumb: _, ...rest } = item;
				return { ...rest, thumbUrl, selected: true };
			});
			revokeAssetURLs();
			assetObjectURLs = nextURLs;
			state.extractAssets = nextAssets;
			if (state.mode === "extract" && state.extractSubMode === "embedded") {
				setStatus("");
				if (!opts?.skipRender) render();
			}
			return true;
		} catch (err) {
			if (seq !== extractScanSeq) return false;
			if (state.mode === "extract" && state.extractSubMode === "embedded") {
				setStatus(formatSpliceError(err, "扫描失败"));
			}
			return false;
		}
	}

	function createDirStreamWriter(dir) {
		const used = new Set();
		let chain = Promise.resolve();
		let count = 0;
		const writeSingle = async f => {
			if (!dir || !f) return;
			if (state.canceled) throw Object.assign(new Error("已取消"), { canceled: true, name: "AbortError" });
			const ext = f.extension ? `.${f.extension}` : "";
			let base = String(f.name || "output").trim() || "output";
			if (ext && base.toLowerCase().endsWith(ext.toLowerCase())) base = base.slice(0, -ext.length) || "output";
			let fileName = `${base}${ext}`;
			for (let n = 2; used.has(fileName.toLowerCase()); n++) fileName = `${base}_${n}${ext}`;
			used.add(fileName.toLowerCase());
			const handle = await dir.getFileHandle(fileName, { create: true });
			try {
				const writer = await handle.createWritable();
				try {
					await writer.write(f.bytes);
					await writer.close();
					count++;
				} catch (err) {
					await writer.abort?.().catch(() => {});
					throw err;
				}
			} finally {
				f.bytes = null;
				releaseFiles([handle]);
			}
		};
		return {
			write(file) {
				const task = chain.then(() => writeSingle(file));
				chain = task.catch(() => {});
				return task;
			},
			flush() {
				return chain;
			},
			get count() {
				return count;
			},
		};
	}

	async function writeFilesToDirHandle(dir, files) {
		if (!dir) return false;
		const writer = createDirStreamWriter(dir);
		for (const f of files) await writer.write(f);
		return true;
	}

	async function runActiveMode() {
		if (state.running) {
			cancelRunningTask();
			return;
		}
		const canDir = Boolean(nativeHost || window.showDirectoryPicker);
		const needsDir = canDir && (
			(state.mode === "split" && state.splitOpts.output === "directory")
			|| (state.mode === "extract" && (state.extractSubMode === "embedded" ? state.extractEmbedOutput === "directory" : state.extractPageOutput === "directory"))
		);
		let targetDir = null;
		if (needsDir) {
			try {
				targetDir = await directoryPicker();
				if (!targetDir) return;
			} catch (err) {
				if (err?.name === "AbortError") return;
				setStatus(formatSpliceError(err, "目录不可用"));
				return;
			}
		}
		const nativeDirHandle = nativeHost && targetDir && (targetDir.nativeHandle || targetDir.id) ? targetDir : null;
		const browserStreamDir = !nativeHost && targetDir ? targetDir : null;
		cancelThumbRequests();
		setRunning(true);
		setStatus("正在处理");
		try {
			if (state.mode === "merge") {
				const sources = state.mergeFiles.slice();
				const fileIndexById = new Map(sources.map((f, idx) => [f.id, idx]));
				const fmt = state.mergeOpts.format;
				const isDoc = SPLICE_DOC_FORMATS.has(fmt);
				const isRaster = SPLICE_RASTER_FORMATS.has(fmt);
				const canPwd = SPLICE_PWD_FORMATS.has(fmt);
				const usePlan = state.mergePagesEdited;
				const pagePlan = usePlan ? state.mergePages.map(p => p.blank ? { blank: true } : {
					itemIndex: fileIndexById.get(p.fileId) ?? 0,
					pageIndex: p.pageIndex,
					rotate: p.rotate || 0,
				}) : [];
				const res = await runWithMultiSourceCredentials(sources, async (attemptCreds, allowDecrypted) => {
					const items = sources.map((f, idx) => ({
						name: f.name,
						input: f.file,
						inputFormat: f.format,
						pageRange: f.range.trim(),
						rotate: f.rotate || 0,
						...(attemptCreds[idx] ? { credentials: attemptCreds[idx] } : {}),
					}));
					const pwdBytes = canPwd && state.mergeOpts.password ? new TextEncoder().encode(state.mergeOpts.password) : null;
					try {
						return await callTool("ofdgoToolMerge", [items, {
							format: fmt,
							compression: SPLICE_LOSSLESS_ONLY_FORMATS.has(fmt) ? { mode: 0 } : (COMPRESSION_PRESETS[Number(state.mergeOpts.compression) || 0] || { mode: 0 }),
							...(isRaster ? { dpi: Number(state.mergeOpts.dpi) || 300 } : {}),
							structure: fmt === "ofd" ? state.mergeOpts.structure : "single",
							paper: {
								preset: state.mergeOpts.paper,
								direction: state.mergeOpts.paperDir,
								margin: Number(state.mergeOpts.paperMargin) || 0,
								width: Number(state.mergeOpts.paperW) || 210,
								height: Number(state.mergeOpts.paperH) || 297,
							},
							fontMode: fmt === "ofd" ? (Number(state.mergeOpts.fontMode) || 0) : 0,
							outlineMode: isDoc ? state.mergeOpts.outline : "none",
							...(pwdBytes ? { outputPassword: pwdBytes } : {}),
							...(nativeDirHandle ? { outputDirHandle: nativeDirHandle } : {}),
							padEvenPages: state.mergePadEven && !usePlan,
							continuousPageNumbers: state.mergePageNum,
							pagePlan,
							allowDecrypted,
						}], { task: true });
					} finally {
						pwdBytes?.fill(0);
					}
				}, { confirmDecrypt: "合并结果将不保留原加密，是否按明文继续？" });
				const outName = `${stripExt(sources[0]?.name || "合并文档")}_合并.${res.extension}`;
				const doneText = res.documents > 1 ? `完成 · ${res.documents}卷 · ${res.pages}页` : `完成 · ${res.pages}页`;
				if (res?.streamedToDisk === true) {
					clearMergePassword();
					setStatus(doneText);
				} else if (state.mergeOpts.output === "open" && deps.openBytesInTab && SPLICE_DOC_FORMATS.has(res.format)) {
					clearMergePassword();
					setStatus(doneText);
					deps.closePanelAll?.();
					await deps.openBytesInTab(res.bytes, res.mime, outName);
				} else {
					await deps.downloadBytes(res.bytes, res.mime, outName);
					clearMergePassword();
					setStatus(doneText);
				}
			} else if (state.mode === "split") {
				const sources = state.splitSources.slice();
				const allFiles = [];
				let totalCount = 0;
				let streamedCount = 0;
				const useArchive = state.splitOpts.output === "archive";
				const dirStream = !useArchive && browserStreamDir ? createDirStreamWriter(browserStreamDir) : null;
				for (let i = 0; i < sources.length; i++) {
					if (state.canceled) throw Object.assign(new Error("已取消"), { canceled: true, name: "AbortError" });
					const src = sources[i];
					const prevStreamCount = dirStream ? dirStream.count : 0;
					const { result: res } = await runWithSourceCredentials(
						src,
						(attemptCred, allowDecrypted) => callTool("ofdgoToolSplit", [src.file, buildSplitPayload(src, {
							archive: useArchive,
							allowDecrypted,
							...(!useArchive && nativeDirHandle ? { outputDirHandle: nativeDirHandle } : {}),
							...(!useArchive && dirStream ? { streamToCallback: true } : {}),
							...(attemptCred ? { credentials: attemptCred } : {}),
						})], { task: true, ...(dirStream ? { onFile: file => dirStream.write(file) } : {}) }),
						{ confirmDecrypt: `“${src.name}”拆分结果将不保留原加密，是否按明文继续？` },
					);
					if (useArchive && res?.bytes) {
						await deps.downloadBytes(res.bytes, "application/zip", `${stripExt(src.name)}_拆分.zip`);
						totalCount += Number(res.count) || 0;
					} else if (res?.streamedToDisk === true) {
						streamedCount += Number(res.count) || (Array.isArray(res.files) ? res.files.length : 0);
					} else if (res?.streamedToCallback === true && dirStream) {
						await dirStream.flush();
						streamedCount += (dirStream.count - prevStreamCount) || Number(res.count) || 0;
					} else if (Array.isArray(res?.files)) {
						for (const f of res.files) allFiles.push(f);
					}
				}
				if (useArchive) {
					setStatus(`完成 · ${totalCount}份`);
				} else if (allFiles.length || streamedCount > 0) {
					if (allFiles.length) {
						if (targetDir) {
							await writeFilesToDirHandle(targetDir, allFiles);
						} else {
							for (const f of allFiles) await deps.downloadBytes(f.bytes, f.mime, `${f.name}.${f.extension}`);
						}
					}
					setStatus(`完成 · ${streamedCount + allFiles.length}份`);
				}
			} else if (state.mode === "stitch") {
				const sources = state.stitchItems.slice();
				const isGrid = state.stitchLayout === "grid";
				const dirStream = browserStreamDir ? createDirStreamWriter(browserStreamDir) : null;
				const res = await runWithMultiSourceCredentials(sources, (attemptCreds, allowDecrypted) => {
					const items = sources.map((it, idx) => ({
						name: it.name,
						input: it.file,
						inputFormat: it.format,
						rotate: it.rotate || 0,
						...(attemptCreds[idx] ? { credentials: attemptCreds[idx] } : {}),
					}));
					return callTool("ofdgoToolStitch", [items, {
						name: stripExt(sources[0]?.name || "拼图"),
						layout: state.stitchLayout,
						format: state.stitchFormat,
						columns: Math.max(1, Number(state.stitchCols) || 2),
						rows: Math.max(1, Number(state.stitchRows) || 2),
						longSizeMode: state.stitchLongPreset,
						longTargetPx: Math.max(100, Number(state.stitchLongSize) || 1920),
						maxSegmentPx: Math.max(0, Number(state.stitchSegHeight) || 0),
						gap: Math.max(0, Number(state.stitchGap) || 0),
						margin: Math.max(0, Number(state.stitchMargin) || 0),
						background: SPLICE_NO_ALPHA_FORMATS.has(state.stitchFormat) && state.stitchBg === "transparent" ? "#ffffff" : state.stitchBg,
						align: state.stitchAlign,
						scaleMode: state.stitchPaperFit,
						cutLine: state.stitchCutMode,
						...(isGrid ? { paging: state.stitchPaging } : {}),
						dpi: Number(state.stitchDPI) || 300,
						paper: {
							preset: state.stitchPaper,
							direction: state.stitchPaperDir,
							width: Number(state.stitchPaperW) || 210,
							height: Number(state.stitchPaperH) || 297,
						},
						...(nativeDirHandle ? { outputDirHandle: nativeDirHandle } : {}),
						...(dirStream ? { streamToCallback: true } : {}),
						...(allowDecrypted ? { allowDecrypted: true } : {}),
					}], { task: true, ...(dirStream ? { onFile: file => dirStream.write(file) } : {}) });
				}, { confirmDecrypt: "拼图结果将不保留原加密，是否按明文继续？" });
				if (res?.streamedToDisk === true) {
					setStatus(`完成 · ${res.pages || res.count || 0}页`);
				} else if (res?.streamedToCallback === true && dirStream) {
					await dirStream.flush();
					setStatus(`完成 · ${res.pages || dirStream.count || 0}页`);
				} else {
					const outName = `${stripExt(sources[0]?.name || "拼图")}_拼图.${res.extension}`;
					await deps.downloadBytes(res.bytes, res.mime, outName);
					setStatus(`完成 · ${res.pages}页`);
				}
			} else {
				if (state.extractSubMode === "embedded") {
					const src = state.extractSource;
					const selectedIds = state.extractAssets.filter(a => a.selected).map(a => a.id);
					if (!src || !selectedIds.length) return;
					const useArchive = state.extractEmbedOutput === "archive";
					const dirStream = !useArchive && browserStreamDir ? createDirStreamWriter(browserStreamDir) : null;
					const { result: res } = await runWithSourceCredentials(
						src,
						(attemptCred, allowDecrypted) => callTool("ofdgoToolExtract", [src.file, {
							mode: "embedded",
							name: src.name,
							inputFormat: src.format,
							format: state.extractEmbedFormat,
							pageRange: state.extractEmbedPages.trim(),
							naming: state.extractEmbedNaming || "{名称}_{序号}",
							deduplicate: state.extractDedup,
							minPx: Number(state.extractMinPx) || 0,
							selectedIds,
							archive: useArchive,
							...(!useArchive && nativeDirHandle ? { outputDirHandle: nativeDirHandle } : {}),
							...(!useArchive && dirStream ? { streamToCallback: true } : {}),
							...(allowDecrypted ? { allowDecrypted: true } : {}),
							...(attemptCred ? { credentials: attemptCred } : {}),
						}], { task: true, ...(dirStream ? { onFile: file => dirStream.write(file) } : {}) }),
						{ confirmDecrypt: `“${src.name}”提取结果将不保留原加密，是否按明文继续？` },
					);
					const count = Number(res.count) || 0;
					if (!count && res?.streamedToDisk !== true && res?.streamedToCallback !== true) {
						setStatus("无匹配图片");
					} else if (useArchive && res.bytes) {
						await deps.downloadBytes(res.bytes, "application/zip", `${stripExt(src.name)}_原图.zip`);
						setStatus(`完成 · ${count}张`);
					} else if (res?.streamedToDisk === true) {
						const written = count || (Array.isArray(res.files) ? res.files.length : 0);
						setStatus(written ? `完成 · ${written}张` : "无匹配图片");
					} else if (res?.streamedToCallback === true && dirStream) {
						await dirStream.flush();
						const written = dirStream.count || count;
						setStatus(written ? `完成 · ${written}张` : "无匹配图片");
					} else if (Array.isArray(res.files) && res.files.length) {
						if (targetDir) await writeFilesToDirHandle(targetDir, res.files);
						else for (const f of res.files) await deps.downloadBytes(f.bytes, f.mime, `${f.name}.${f.extension}`);
						setStatus(`完成 · ${count}张`);
					}
				} else {
					const sources = state.extractPageFiles.slice();
					const filesOut = [];
					let totalCount = 0;
					let streamedCount = 0;
					const useArchive = state.extractPageOutput === "archive";
					const dirStream = !useArchive && browserStreamDir ? createDirStreamWriter(browserStreamDir) : null;
					const fmt = state.extractPageFormat;
					const colorMode = fmt === "jb2" ? "mono" : (SPLICE_NO_ALPHA_FORMATS.has(fmt) && state.extractPageColor === "alpha" ? "color" : state.extractPageColor);
					for (const src of sources) {
						if (state.canceled) throw Object.assign(new Error("已取消"), { canceled: true, name: "AbortError" });
						const prevStreamCount = dirStream ? dirStream.count : 0;
						const { result: res } = await runWithSourceCredentials(
							src,
							(attemptCred, allowDecrypted) => callTool("ofdgoToolExtract", [src.file, {
								mode: "pages",
								name: src.name,
								inputFormat: src.format,
								format: fmt,
								pageRange: src.range.trim(),
								dpi: Number(state.extractPageDPI) || 300,
								colorMode,
								archive: useArchive,
								...(!useArchive && nativeDirHandle ? { outputDirHandle: nativeDirHandle } : {}),
								...(!useArchive && dirStream ? { streamToCallback: true } : {}),
								...(allowDecrypted ? { allowDecrypted: true } : {}),
								...(attemptCred ? { credentials: attemptCred } : {}),
							}], { task: true, ...(dirStream ? { onFile: file => dirStream.write(file) } : {}) }),
							{ confirmDecrypt: `“${src.name}”导出结果将不保留原加密，是否按明文继续？` },
						);
						if (useArchive && res.bytes) {
							await deps.downloadBytes(res.bytes, "application/zip", `${stripExt(src.name)}_出图.zip`);
							totalCount += Number(res.count) || 0;
						} else if (res?.streamedToDisk === true) {
							streamedCount += Number(res.count) || (Array.isArray(res.files) ? res.files.length : 0);
						} else if (res?.streamedToCallback === true && dirStream) {
							await dirStream.flush();
							streamedCount += (dirStream.count - prevStreamCount) || Number(res.count) || 0;
						} else if (Array.isArray(res.files)) {
							for (const f of res.files) filesOut.push(f);
						}
					}
					if (useArchive) {
						setStatus(`完成 · ${totalCount}张`);
					} else if (filesOut.length || streamedCount > 0) {
						if (filesOut.length) {
							if (targetDir) await writeFilesToDirHandle(targetDir, filesOut);
							else for (const f of filesOut) await deps.downloadBytes(f.bytes, f.mime, `${f.name}.${f.extension}`);
						}
						setStatus(`完成 · ${streamedCount + filesOut.length}张`);
					}
				}
			}
		} catch (err) {
			setStatus(formatSpliceError(err, "处理失败"));
		} finally {
			if (targetDir) releaseFiles([targetDir]);
			setRunning(false);
		}
	}

	function syncMergeOptionControls() {
		const fmt = state.mergeOpts.format;
		const isDoc = SPLICE_DOC_FORMATS.has(fmt);
		const isRaster = SPLICE_RASTER_FORMATS.has(fmt);
		const isOFD = fmt === "ofd";
		const canPwd = SPLICE_PWD_FORMATS.has(fmt);
		const compEl = panelOptions.querySelector("#coMComp");
		const structEl = panelOptions.querySelector("#coMStruct");
		const outEl = panelOptions.querySelector("#coMOut");
		const fontEl = panelOptions.querySelector("#coMFont");
		const outlineEl = panelOptions.querySelector("#coMOutline");
		const pwdEl = panelOptions.querySelector("#coMPwd");
		const pwdRow = panelOptions.querySelector("#coMPwdRow");
		const dpiRow = panelOptions.querySelector("#coMDPIRow");
		if (compEl) compEl.disabled = SPLICE_LOSSLESS_ONLY_FORMATS.has(fmt);
		if (structEl) structEl.disabled = !isOFD;
		if (fontEl) fontEl.disabled = !isOFD;
		if (outlineEl) outlineEl.disabled = !isDoc;
		if (pwdRow) pwdRow.hidden = isRaster;
		if (dpiRow) dpiRow.hidden = !isRaster;
		if (pwdEl) {
			pwdEl.disabled = !canPwd;
			if (!canPwd && pwdEl.value) clearMergePassword();
		}
		if (outEl) {
			const openOpt = outEl.querySelector('option[value="open"]');
			if (openOpt) openOpt.disabled = !isDoc;
			if (!isDoc && state.mergeOpts.output === "open") {
				state.mergeOpts.output = "save";
				outEl.value = "save";
			}
		}
	}

	function syncSplitOptionControls() {
		const compEl = panelOptions.querySelector("#coSComp");
		const dpiRow = panelOptions.querySelector("#coSDPIRow");
		const gridEl = panelOptions.querySelector(".splice-options-grid");
		const effFmt = effectiveSplitFormat();
		const isRaster = SPLICE_RASTER_FORMATS.has(effFmt);
		if (compEl) compEl.disabled = SPLICE_LOSSLESS_ONLY_FORMATS.has(effFmt);
		if (dpiRow) dpiRow.hidden = !isRaster;
		if (gridEl) {
			if (isRaster) gridEl.dataset.cols = "5";
			else delete gridEl.dataset.cols;
		}
	}

	function syncStitchOptionControls() {
		const bgEl = panelBody.querySelector("#cstBg");
		if (!bgEl) return;
		const noAlpha = SPLICE_NO_ALPHA_FORMATS.has(state.stitchFormat);
		const transOpt = bgEl.querySelector('option[value="transparent"]');
		if (transOpt) transOpt.disabled = noAlpha;
		if (noAlpha && state.stitchBg === "transparent") {
			state.stitchBg = "#ffffff";
			bgEl.value = "#ffffff";
			drawStitchPreview();
		}
	}

	function syncExtractPageOptionControls() {
		const fmt = state.extractPageFormat;
		const isSVG = fmt === "svg";
		const isJB2 = fmt === "jb2";
		const noAlpha = SPLICE_NO_ALPHA_FORMATS.has(fmt);
		const dpiEl = panelOptions.querySelector("#coPDPI");
		const colEl = panelOptions.querySelector("#coPCol");
		if (dpiEl) dpiEl.disabled = isSVG;
		if (colEl) {
			const alphaOpt = colEl.querySelector('option[value="alpha"]');
			if (alphaOpt) alphaOpt.disabled = noAlpha;
			if (isJB2) {
				state.extractPageColor = "mono";
				colEl.value = "mono";
			} else if (noAlpha && state.extractPageColor === "alpha") {
				state.extractPageColor = "color";
				colEl.value = "color";
			}
			colEl.disabled = isSVG || isJB2;
		}
	}

	function render() {
		destroyVirtualGrid();
		splitVisualCtx = null;
		rendered = true;
		hasCurrentDoc = Boolean(deps.hasCurrentDocument?.());
		modeTabs.querySelectorAll("[data-mode]").forEach(b => {
			b.setAttribute("data-selected", b.dataset.mode === state.mode ? "true" : "false");
		});
		if (state.mode === "merge" || state.mode === "split") {
			viewSeg.hidden = false;
			const curView = state.mode === "merge" ? state.mergeView : state.splitView;
			viewSeg.querySelectorAll("[data-view]").forEach(b => {
				b.setAttribute("data-selected", b.dataset.view === curView ? "true" : "false");
			});
		} else {
			viewSeg.hidden = true;
		}
		if (state.mode === "merge") {
			headStat.textContent = `${state.mergeFiles.length}文件 · ${state.mergePages.length}页`;
			renderMerge();
		} else if (state.mode === "split") {
			const src = activeSplitSource();
			headStat.textContent = src ? `${src.pages}页 · ${state.splitPlans.length}份` : "0页";
			renderSplit();
		} else if (state.mode === "stitch") {
			const tag = state.stitchLayout === "grid" ? `${state.stitchCols}×${state.stitchRows}` : state.stitchLayout === "vertical" ? "竖拼" : "横拼";
			headStat.textContent = `${state.stitchItems.length}项 · ${tag}`;
			renderStitch();
		} else {
			if (state.extractSubMode === "embedded") {
				const sel = state.extractAssets.filter(a => a.selected).length;
				headStat.textContent = `${sel}/${state.extractAssets.length}张`;
			} else {
				const total = state.extractPageFiles.reduce((acc, f) => acc + (f.pages || 1), 0);
				headStat.textContent = `${state.extractPageFiles.length}文件 · ${total}页`;
			}
			renderExtract();
		}
		syncRunningUI();
	}

	function renderMerge() {
		const multiFiles = state.mergeFiles.length >= 2;
		if (state.mergeView === "list") {
			panelBody.innerHTML = `
			<div class="splice-surface">
				<div class="splice-subbar">
					<div class="splice-eq-4">
						<button type="button" class="button splice-mini" id="cmAsc"${multiFiles ? "" : " disabled"}>升序</button>
						<button type="button" class="button splice-mini" id="cmDesc"${multiFiles ? "" : " disabled"}>降序</button>
						<button type="button" class="button splice-mini" id="cmRev"${multiFiles ? "" : " disabled"}>翻转</button>
						<button type="button" class="button splice-mini" id="cmMix"${multiFiles ? "" : " disabled"}>穿插</button>
					</div>
					<div class="splice-subbar-right">
						<div class="splice-inline-opt"><label>补白</label><div class="splice-seg" id="cmPad"><button type="button" data-pad="0" data-selected="${!state.mergePadEven}">关闭</button><button type="button" data-pad="1" data-selected="${state.mergePadEven}">偶页</button></div></div>
						<div class="splice-inline-opt"><label>页码</label><div class="splice-seg" id="cmNum"><button type="button" data-num="0" data-selected="${!state.mergePageNum}">保持</button><button type="button" data-num="1" data-selected="${state.mergePageNum}">连续</button></div></div>
					</div>
				</div>
				<div class="splice-table-wrap">
					<table class="splice-table splice-table-merge">
						<colgroup><col><col><col><col><col><col></colgroup>
						<thead><tr><th>序号</th><th>文件</th><th>页数</th><th>页码</th><th>旋转</th><th>操作</th></tr></thead>
						<tbody>
							${state.mergeFiles.map((f, idx) => `
							<tr>
								<td class="splice-num splice-cell-idx">${pad2(idx + 1)}</td>
								<td class="splice-cell-file"><div class="splice-file-cell"><span class="splice-fname">${escapeHTML(f.name)}</span></div></td>
								<td class="splice-num" data-label="页数">${f.pages}</td>
								<td data-label="页码"><input type="text" data-m-range="${f.id}" value="${escapeHTML(f.range)}"></td>
								<td data-label="旋转"><select data-m-rot="${f.id}"><option value="0"${f.rotate === 0 ? " selected" : ""}>0°</option><option value="90"${f.rotate === 90 ? " selected" : ""}>90°</option><option value="180"${f.rotate === 180 ? " selected" : ""}>180°</option><option value="270"${f.rotate === 270 ? " selected" : ""}>270°</option></select></td>
								<td class="splice-cell-actions"><div class="splice-row-actions"><button type="button" class="splice-act-btn" data-m-up="${idx}"${idx === 0 ? " disabled" : ""}>↑</button><button type="button" class="splice-act-btn" data-m-dn="${idx}"${idx === state.mergeFiles.length - 1 ? " disabled" : ""}>↓</button><button type="button" class="splice-act-btn danger" data-m-rm="${idx}">×</button></div></td>
							</tr>`).join("")}
						</tbody>
					</table>
					${state.mergeFiles.length ? "" : `<div class="splice-empty">暂无文件</div>`}
				</div>
			</div>`;
			panelBody.querySelector("#cmAsc").onclick = () => {
				if (state.mergeFiles.length < 2) return;
				state.mergeFiles.sort((a, b) => a.name.localeCompare(b.name, "zh-CN", { numeric: true }));
				rebuildMergePagesFromFiles();
				render();
			};
			panelBody.querySelector("#cmDesc").onclick = () => {
				if (state.mergeFiles.length < 2) return;
				state.mergeFiles.sort((a, b) => b.name.localeCompare(a.name, "zh-CN", { numeric: true }));
				rebuildMergePagesFromFiles();
				render();
			};
			panelBody.querySelector("#cmRev").onclick = () => {
				if (state.mergeFiles.length < 2) return;
				state.mergeFiles.reverse();
				rebuildMergePagesFromFiles();
				render();
			};
			panelBody.querySelector("#cmMix").onclick = () => {
				if (state.mergeFiles.length < 2) return;
				const a = state.mergePages.filter(p => p.fileId === state.mergeFiles[0].id);
				const b = state.mergePages.filter(p => p.fileId === state.mergeFiles[1].id).slice().reverse();
				const rest = state.mergePages.filter(p => p.fileId !== state.mergeFiles[0].id && p.fileId !== state.mergeFiles[1].id);
				const mixed = [];
				const maxLen = Math.max(a.length, b.length);
				for (let i = 0; i < maxLen; i++) {
					if (a[i]) mixed.push(a[i]);
					if (b[i]) mixed.push(b[i]);
				}
				state.mergePages = mixed.concat(rest);
				state.mergePagesEdited = true;
				state.mergeView = "pages";
				setStatus("");
				render();
			};
			panelBody.querySelectorAll("#cmPad button").forEach(b => b.onclick = () => {
				state.mergePadEven = b.dataset.pad === "1";
				rebuildMergePagesFromFiles();
				render();
			});
			panelBody.querySelectorAll("#cmNum button").forEach(b => b.onclick = () => {
				state.mergePageNum = b.dataset.num === "1";
				render();
			});
			const mergeFileById = new Map(state.mergeFiles.map(f => [f.id, f]));
			const mergeTbody = panelBody.querySelector(".splice-table-merge tbody");
			if (mergeTbody) {
				mergeTbody.addEventListener("change", e => {
					const target = e.target;
					if (target.dataset.mRange) {
						const f = mergeFileById.get(target.dataset.mRange);
						if (f) {
							f.range = target.value.trim();
							rebuildMergePagesFromFiles();
							render();
						}
					} else if (target.dataset.mRot) {
						const f = mergeFileById.get(target.dataset.mRot);
						if (f) {
							f.rotate = Number(target.value) || 0;
							rebuildMergePagesFromFiles();
							render();
						}
					}
				});
				mergeTbody.addEventListener("click", e => {
					const btn = e.target.closest("button");
					if (!btn || btn.disabled) return;
					if (btn.dataset.mUp !== undefined) {
						const i = Number(btn.dataset.mUp);
						if (i > 0) { [state.mergeFiles[i - 1], state.mergeFiles[i]] = [state.mergeFiles[i], state.mergeFiles[i - 1]]; rebuildMergePagesFromFiles(); render(); }
					} else if (btn.dataset.mDn !== undefined) {
						const i = Number(btn.dataset.mDn);
						if (i < state.mergeFiles.length - 1) { [state.mergeFiles[i + 1], state.mergeFiles[i]] = [state.mergeFiles[i], state.mergeFiles[i + 1]]; rebuildMergePagesFromFiles(); render(); }
					} else if (btn.dataset.mRm !== undefined) {
						const [removed] = state.mergeFiles.splice(Number(btn.dataset.mRm), 1);
						if (removed) {
							cancelThumbRequests(removed.id);
							revokeThumbsForFile(removed.id);
							releaseFiles([removed.file]);
						}
						rebuildMergePagesFromFiles();
						render();
					}
				});
			}
		} else {
			const prevScrollTop = panelBody.querySelector(".splice-grid-scroll")?.scrollTop || 0;
			const hasPages = state.mergePages.length > 0;
			const mergePageIndexMap = new Map();
			for (let i = 0; i < state.mergePages.length; i++) mergePageIndexMap.set(state.mergePages[i].uid, i);
			const filtered = state.mergeFilterFile === "all" ? state.mergePages : state.mergePages.filter(p => p.fileId === state.mergeFilterFile);
			const hasFiltered = filtered.length > 0;
			const hasSelected = filtered.some(p => state.selectedMergePages.has(p.uid));
			panelBody.innerHTML = `
			<div class="splice-surface">
				<div class="splice-subbar">
					<div class="splice-eq-4">
						<button type="button" class="button splice-mini" id="cmpAll"${hasFiltered ? "" : " disabled"}>全选</button>
						<button type="button" class="button splice-mini" id="cmpOdd"${hasFiltered ? "" : " disabled"}>奇页</button>
						<button type="button" class="button splice-mini" id="cmpEven"${hasFiltered ? "" : " disabled"}>偶页</button>
						<button type="button" class="button splice-mini" id="cmpInv"${hasFiltered ? "" : " disabled"}>反选</button>
					</div>
					<span class="splice-sep"></span>
					<div class="splice-eq-4">
						<button type="button" class="button splice-mini" id="cmpRotL"${hasFiltered ? "" : " disabled"}>左转</button>
						<button type="button" class="button splice-mini" id="cmpRotR"${hasFiltered ? "" : " disabled"}>右转</button>
						<button type="button" class="button splice-mini" id="cmpBlank"${hasPages ? "" : " disabled"}>空页</button>
						<button type="button" class="button splice-mini" id="cmpDel"${hasSelected ? "" : " disabled"}>删除</button>
					</div>
					${state.mergeFiles.length > 1 ? `<div class="splice-chips">
						<button type="button" class="splice-chip" data-selected="${state.mergeFilterFile === "all"}" data-filter="all">全部</button>
						${state.mergeFiles.map(f => `<button type="button" class="splice-chip" data-selected="${state.mergeFilterFile === f.id}" data-filter="${f.id}"><span class="splice-dot" style="background:${f.color}"></span>${escapeHTML(extUpper(f.name, f.format))}</button>`).join("")}
					</div>` : ""}
				</div>
				<div class="splice-grid-scroll" id="cmPageScroll">
					${filtered.length ? `<div class="splice-page-grid" id="cmPageGrid"></div>` : `<div class="splice-empty">暂无页面</div>`}
				</div>
			</div>`;
			let dragUid = "";
			const pageScroll = panelBody.querySelector("#cmPageScroll");
			const pageGrid = panelBody.querySelector("#cmPageGrid");
			const syncMergePageSelection = () => {
				const delBtn = panelBody.querySelector("#cmpDel");
				if (delBtn) delBtn.disabled = !filtered.some(p => state.selectedMergePages.has(p.uid));
				if (pageGrid) {
					const cards = pageGrid.children;
					for (let i = 0; i < cards.length; i++) {
						const card = cards[i];
						card.dataset.selected = state.selectedMergePages.has(card.dataset.uid) ? "true" : "false";
					}
				}
				headStat.textContent = `${state.mergeFiles.length}文件 · ${state.mergePages.length}页`;
			};
			if (pageScroll && pageGrid && filtered.length) {
				mountVirtualGrid({
					scrollEl: pageScroll,
					gridEl: pageGrid,
					count: filtered.length,
					minColWidth: 110,
					colGap: 10,
					rowGap: 10,
					estRowHeight: 138,
					initialScrollTop: prevScrollTop,
					buildItemHTML: idx => {
						const p = filtered[idx];
						const globalNo = (mergePageIndexMap.get(p.uid) ?? idx) + 1;
						const key = p.blank ? "" : `${p.fileId}:${p.pageIndex}`;
						const cachedUrl = key ? thumbCache.get(key) : "";
						const thumbHTML = p.blank
							? `<span>${escapeHTML(p.fmt)}</span>`
							: `<img data-thumb-key="${escapeHTML(key)}" alt=""${cachedUrl ? ` src="${escapeHTML(cachedUrl)}"` : " hidden"}><span class="splice-thumb-ph">P${p.pageIndex + 1}</span>`;
						return `<div class="splice-page-card" data-selected="${state.selectedMergePages.has(p.uid)}" draggable="true" data-uid="${p.uid}">
							<div class="splice-stripe" style="background:${p.color}"></div>
							<div class="splice-thumb-box${p.blank ? " blank" : ""}" style="transform:rotate(${p.rotate}deg)">${thumbHTML}</div>
							<div class="splice-card-meta"><span>#${pad2(globalNo)}</span><span>${p.blank ? escapeHTML(p.fmt) : `${escapeHTML(p.fmt)}·${p.pageIndex + 1}`}${p.rotate ? ` ${p.rotate}°` : ""}</span></div>
						</div>`;
					},
					onAfterRender: () => scheduleVisibleThumbs(),
				});
				pageGrid.addEventListener("click", e => {
					const card = e.target.closest(".splice-page-card");
					if (!card) return;
					const uid = card.dataset.uid;
					if (state.selectedMergePages.has(uid)) state.selectedMergePages.delete(uid);
					else state.selectedMergePages.add(uid);
					card.dataset.selected = state.selectedMergePages.has(uid) ? "true" : "false";
					const delBtn = panelBody.querySelector("#cmpDel");
					if (delBtn) delBtn.disabled = !filtered.some(p => state.selectedMergePages.has(p.uid));
					headStat.textContent = `${state.mergeFiles.length}文件 · ${state.mergePages.length}页`;
				});
				pageGrid.addEventListener("dragstart", e => {
					const card = e.target.closest(".splice-page-card");
					if (!card) return;
					dragUid = card.dataset.uid;
					if (e.dataTransfer) {
						e.dataTransfer.effectAllowed = "move";
						try { e.dataTransfer.setData("text/plain", dragUid); } catch {}
					}
				});
				pageGrid.addEventListener("dragover", e => {
					const card = e.target.closest(".splice-page-card");
					if (!card) return;
					e.preventDefault();
					card.classList.add("drag-over");
				});
				pageGrid.addEventListener("dragleave", e => {
					const card = e.target.closest(".splice-page-card");
					if (card && !card.contains(e.relatedTarget)) card.classList.remove("drag-over");
				});
				pageGrid.addEventListener("drop", e => {
					const card = e.target.closest(".splice-page-card");
					if (!card) return;
					e.preventDefault();
					card.classList.remove("drag-over");
					const sourceUid = dragUid || e.dataTransfer?.getData("text/plain") || "";
					const target = card.dataset.uid;
					if (!sourceUid || sourceUid === target) return;
					const from = mergePageIndexMap.get(sourceUid);
					const to = mergePageIndexMap.get(target);
					if (from !== undefined && to !== undefined) {
						const [moved] = state.mergePages.splice(from, 1);
						state.mergePages.splice(to, 0, moved);
						state.mergePagesEdited = true;
						render();
					}
				});
			}
			panelBody.querySelectorAll("[data-filter]").forEach(b => b.onclick = () => {
				state.mergeFilterFile = b.dataset.filter;
				if (state.mergeFilterFile !== "all") {
					const visibleUids = new Set(state.mergePages.filter(p => p.fileId === state.mergeFilterFile).map(p => p.uid));
					for (const uid of Array.from(state.selectedMergePages)) {
						if (!visibleUids.has(uid)) state.selectedMergePages.delete(uid);
					}
				}
				render();
			});
			bindHorizontalWheel(panelBody.querySelector(".splice-chips"));
			panelBody.querySelector("#cmpAll").onclick = () => { filtered.forEach(p => state.selectedMergePages.add(p.uid)); syncMergePageSelection(); };
			panelBody.querySelector("#cmpOdd").onclick = () => { state.selectedMergePages.clear(); filtered.forEach((p, i) => { if (i % 2 === 0) state.selectedMergePages.add(p.uid); }); syncMergePageSelection(); };
			panelBody.querySelector("#cmpEven").onclick = () => { state.selectedMergePages.clear(); filtered.forEach((p, i) => { if (i % 2 === 1) state.selectedMergePages.add(p.uid); }); syncMergePageSelection(); };
			panelBody.querySelector("#cmpInv").onclick = () => { filtered.forEach(p => { if (state.selectedMergePages.has(p.uid)) state.selectedMergePages.delete(p.uid); else state.selectedMergePages.add(p.uid); }); syncMergePageSelection(); };
			const rotateSel = delta => {
				const visibleSelected = filtered.filter(p => state.selectedMergePages.has(p.uid));
				const targets = visibleSelected.length ? visibleSelected : filtered;
				if (!targets.length) return;
				const targetMap = new Map();
				targets.forEach(p => {
					p.rotate = (p.rotate + delta + 360) % 360;
					targetMap.set(p.uid, p);
				});
				state.mergePagesEdited = true;
				if (pageGrid) {
					const cards = pageGrid.children;
					for (let i = 0; i < cards.length; i++) {
						const card = cards[i];
						const p = targetMap.get(card.dataset.uid);
						if (!p) continue;
						const box = card.querySelector(".splice-thumb-box");
						if (box) box.style.transform = `rotate(${p.rotate}deg)`;
						const labelEl = card.querySelector(".splice-card-meta > span:last-child");
						if (labelEl) labelEl.textContent = `${p.blank ? p.fmt : `${p.fmt}·${p.pageIndex + 1}`}${p.rotate ? ` ${p.rotate}°` : ""}`;
					}
				}
				headStat.textContent = `${state.mergeFiles.length}文件 · ${state.mergePages.length}页`;
			};
			panelBody.querySelector("#cmpRotL").onclick = () => rotateSel(-90);
			panelBody.querySelector("#cmpRotR").onclick = () => rotateSel(90);
			panelBody.querySelector("#cmpBlank").onclick = () => {
				const visibleSelected = filtered.find(p => state.selectedMergePages.has(p.uid));
				const idx = visibleSelected ? (mergePageIndexMap.get(visibleSelected.uid) ?? state.mergePages.length - 1) + 1 : state.mergePages.length;
				state.mergePages.splice(idx, 0, { uid: `blank_${++blankPageSeq}`, fileId: "blank", fmt: "空白", pageIndex: -1, rotate: 0, color: "#8e969e", blank: true });
				state.mergePagesEdited = true;
				render();
			};
			panelBody.querySelector("#cmpDel").onclick = () => {
				const visibleSet = new Set(filtered.filter(p => state.selectedMergePages.has(p.uid)).map(p => p.uid));
				if (!visibleSet.size) return;
				state.mergePages = state.mergePages.filter(p => !visibleSet.has(p.uid));
				for (const uid of visibleSet) state.selectedMergePages.delete(uid);
				state.mergePagesEdited = true;
				render();
			};
		}

		const mp = state.mergeOpts.paper;
		const showPaper = mp !== "keep";
		const customPaper = mp === "custom";
		const isRaster = SPLICE_RASTER_FORMATS.has(state.mergeOpts.format);
		panelOptions.innerHTML = `
		<div class="splice-options-grid">
			<div class="splice-opt"><label>格式</label><select id="coMFmt"><option value="ofd"${state.mergeOpts.format === "ofd" ? " selected" : ""}>OFD</option><option value="pdf"${state.mergeOpts.format === "pdf" ? " selected" : ""}>PDF</option><option value="xps"${state.mergeOpts.format === "xps" ? " selected" : ""}>XPS</option><option value="oxps"${state.mergeOpts.format === "oxps" ? " selected" : ""}>OXPS</option><option value="tiff"${state.mergeOpts.format === "tiff" ? " selected" : ""}>TIFF</option><option value="jb2"${state.mergeOpts.format === "jb2" ? " selected" : ""}>JB2</option><option value="jxr"${state.mergeOpts.format === "jxr" ? " selected" : ""}>JXR</option></select></div>
			<div class="splice-opt"><label>压缩</label><select id="coMComp"><option value="0"${state.mergeOpts.compression === 0 ? " selected" : ""}>原始</option><option value="1"${state.mergeOpts.compression === 1 ? " selected" : ""}>无损</option><option value="2"${state.mergeOpts.compression === 2 ? " selected" : ""}>轻压</option><option value="3"${state.mergeOpts.compression === 3 ? " selected" : ""}>均衡</option><option value="4"${state.mergeOpts.compression === 4 ? " selected" : ""}>强压</option></select></div>
			<div class="splice-opt"><label>结构</label><select id="coMStruct"><option value="single"${state.mergeOpts.structure === "single" ? " selected" : ""}>单卷</option><option value="multi"${state.mergeOpts.structure === "multi" ? " selected" : ""}>多卷</option></select></div>
			<div class="splice-opt"><label>纸张</label><select id="coMPaper"><option value="keep"${mp === "keep" ? " selected" : ""}>原样</option><option value="a4"${mp === "a4" ? " selected" : ""}>A4</option><option value="a3"${mp === "a3" ? " selected" : ""}>A3</option><option value="a5"${mp === "a5" ? " selected" : ""}>A5</option><option value="custom"${mp === "custom" ? " selected" : ""}>自定</option></select></div>
			<div class="splice-opt"><label>输出</label><select id="coMOut"><option value="save"${state.mergeOpts.output === "save" ? " selected" : ""}>另存</option><option value="open"${state.mergeOpts.output === "open" ? " selected" : ""}>打开</option></select></div>
			<div class="splice-opt"><label>字体</label><select id="coMFont"><option value="0"${state.mergeOpts.fontMode === 0 ? " selected" : ""}>保持</option><option value="1"${state.mergeOpts.fontMode === 1 ? " selected" : ""}>内嵌</option><option value="2"${state.mergeOpts.fontMode === 2 ? " selected" : ""}>外部</option></select></div>
			<div class="splice-opt"><label>目录</label><select id="coMOutline"><option value="filename"${state.mergeOpts.outline === "filename" ? " selected" : ""}>生成</option><option value="keep"${state.mergeOpts.outline === "keep" ? " selected" : ""}>保留</option><option value="none"${state.mergeOpts.outline === "none" ? " selected" : ""}>关闭</option></select></div>
			<div class="splice-opt" id="coMPwdRow"${isRaster ? " hidden" : ""}><label>口令</label><input id="coMPwd" type="password" value="${escapeHTML(state.mergeOpts.password)}" autocomplete="new-password"></div>
			<div class="splice-opt" id="coMDPIRow"${isRaster ? "" : " hidden"}><label>精度</label><select id="coMDPI"><option value="96"${state.mergeOpts.dpi === 96 ? " selected" : ""}>96 DPI</option><option value="150"${state.mergeOpts.dpi === 150 ? " selected" : ""}>150 DPI</option><option value="300"${state.mergeOpts.dpi === 300 ? " selected" : ""}>300 DPI</option><option value="600"${state.mergeOpts.dpi === 600 ? " selected" : ""}>600 DPI</option></select></div>
			${showPaper ? `
			<div class="splice-opt"><label>方向</label><select id="coMPDir"><option value="auto"${state.mergeOpts.paperDir === "auto" ? " selected" : ""}>自动</option><option value="portrait"${state.mergeOpts.paperDir === "portrait" ? " selected" : ""}>竖向</option><option value="landscape"${state.mergeOpts.paperDir === "landscape" ? " selected" : ""}>横向</option></select></div>
			<div class="splice-opt"><label>边距</label><div class="form-unit is-input-unit"><input id="coMPMargin" type="number" min="0" step="any" value="${state.mergeOpts.paperMargin}"><span>mm</span></div></div>
			<div class="splice-opt"><label>宽度</label><div class="form-unit is-input-unit"><input id="coMPW" type="number" min="1" step="any" value="${state.mergeOpts.paperW}"${customPaper ? "" : " readonly"}><span>mm</span></div></div>
			<div class="splice-opt"><label>高度</label><div class="form-unit is-input-unit"><input id="coMPH" type="number" min="1" step="any" value="${state.mergeOpts.paperH}"${customPaper ? "" : " readonly"}><span>mm</span></div></div>` : ""}
		</div>`;
		panelOptions.querySelector("#coMFmt").onchange = e => { state.mergeOpts.format = e.target.value; syncMergeOptionControls(); };
		panelOptions.querySelector("#coMComp").onchange = e => { state.mergeOpts.compression = Number(e.target.value) || 0; };
		panelOptions.querySelector("#coMDPI").onchange = e => { state.mergeOpts.dpi = Number(e.target.value) || 300; };
		panelOptions.querySelector("#coMStruct").onchange = e => { state.mergeOpts.structure = e.target.value; };
		panelOptions.querySelector("#coMOut").onchange = e => { state.mergeOpts.output = e.target.value; };
		panelOptions.querySelector("#coMFont").onchange = e => { state.mergeOpts.fontMode = Number(e.target.value) || 0; };
		panelOptions.querySelector("#coMOutline").onchange = e => { state.mergeOpts.outline = e.target.value; };
		panelOptions.querySelector("#coMPwd").oninput = e => { state.mergeOpts.password = e.target.value; };
		panelOptions.querySelector("#coMPaper").onchange = e => {
			state.mergeOpts.paper = e.target.value;
			syncPaperDimensions(state.mergeOpts, "paper", "paperDir", "paperW", "paperH");
			render();
		};
		if (showPaper) {
			panelOptions.querySelector("#coMPDir").onchange = e => {
				state.mergeOpts.paperDir = e.target.value;
				if (customPaper) {
					if ((e.target.value === "landscape" && state.mergeOpts.paperW < state.mergeOpts.paperH) || (e.target.value === "portrait" && state.mergeOpts.paperW > state.mergeOpts.paperH)) {
						[state.mergeOpts.paperW, state.mergeOpts.paperH] = [state.mergeOpts.paperH, state.mergeOpts.paperW];
					}
				} else {
					syncPaperDimensions(state.mergeOpts, "paper", "paperDir", "paperW", "paperH");
				}
				render();
			};
			panelOptions.querySelector("#coMPMargin").oninput = e => { state.mergeOpts.paperMargin = Number(e.target.value) || 0; };
			panelOptions.querySelector("#coMPW").oninput = e => { state.mergeOpts.paperW = Math.max(1, Number(e.target.value) || 210); };
			panelOptions.querySelector("#coMPH").oninput = e => { state.mergeOpts.paperH = Math.max(1, Number(e.target.value) || 297); };
		}
		syncMergeOptionControls();

		footLeft.innerHTML = `<button type="button" class="button splice-aux" id="cfAdd">添加</button><button type="button" class="button splice-aux" id="cfCur"${hasCurrentDoc ? "" : " disabled"}>当前</button><button type="button" class="button splice-aux" id="cfClr"${state.mergeFiles.length ? "" : " disabled"}>清空</button>`;
		footLeft.querySelector("#cfAdd").onclick = () => void pickFiles("merge", true);
		footLeft.querySelector("#cfCur").onclick = () => void importCurrentDocument();
		footLeft.querySelector("#cfClr").onclick = () => {
			cancelThumbRequests();
			clearMergePassword();
			const oldFiles = state.mergeFiles.map(f => f.file);
			for (const f of state.mergeFiles) revokeThumbsForFile(f.id);
			state.mergeFiles = [];
			state.mergePages = [];
			state.mergePagesEdited = false;
			state.selectedMergePages.clear();
			state.mergeFilterFile = "all";
			releaseFiles(oldFiles);
			setStatus("");
			render();
		};
	}

	function renderSplit() {
		const src = activeSplitSource();
		const plans = state.splitPlans;
		let paramBox = "";
		if (state.splitMode === "pages") {
			paramBox = `<label>每份</label><div class="form-unit is-input-unit"><input id="csStep" type="number" min="1" value="${state.splitStep}"><span>页</span></div>`;
		} else if (state.splitMode === "parts") {
			paramBox = `<label>份数</label><div class="form-unit is-input-unit"><input id="csParts" type="number" min="1" value="${state.splitPartsCount}"><span>份</span></div>`;
		} else if (state.splitMode === "size") {
			paramBox = `<label>上限</label><div class="form-unit is-input-unit"><input id="csMaxMB" type="number" min="0.1" step="any" value="${state.splitMaxMB}"><span>MB</span></div>`;
		} else if (state.splitMode === "outline") {
			paramBox = `<label>层级</label><select id="csLevel"><option value="1"${state.splitOutlineLevel === 1 ? " selected" : ""}>一级</option><option value="2"${state.splitOutlineLevel === 2 ? " selected" : ""}>二级</option><option value="3"${state.splitOutlineLevel === 3 ? " selected" : ""}>三级</option></select>`;
		} else if (state.splitMode === "tile") {
			paramBox = `<label>切法</label><select id="csTile"><option value="2x1"${state.splitTilePreset === "2x1" ? " selected" : ""}>左右中切</option><option value="1x2"${state.splitTilePreset === "1x2" ? " selected" : ""}>上下中切</option><option value="2x2"${state.splitTilePreset === "2x2" ? " selected" : ""}>四宫切图</option><option value="3x3"${state.splitTilePreset === "3x3" ? " selected" : ""}>九宫切图</option><option value="a4"${state.splitTilePreset === "a4" ? " selected" : ""}>A4分页</option><option value="a3"${state.splitTilePreset === "a3" ? " selected" : ""}>A3分页</option></select>`;
		} else if (state.splitMode === "ranges") {
			paramBox = `<label>范围</label><input id="csRange" type="text" value="${escapeHTML(state.splitRangeText)}">`;
		}

		const sourceBlock = src
			? `<div class="splice-src-bar">${state.splitSources.length > 1
				? `<select id="csSrcPick" class="splice-src-select">${state.splitSources.map((s, i) => `<option value="${i}"${i === state.splitActiveIndex ? " selected" : ""}>${escapeHTML(s.name)}</option>`).join("")}</select>`
				: `<strong class="splice-src-name">${escapeHTML(src.name)}</strong>`}<button type="button" class="splice-act-btn danger" id="csRmSrc">×</button></div><span class="splice-sep"></span>`
			: "";

		const subbar = `
		<div class="splice-subbar splice-subbar-split">
			${sourceBlock}
			<div class="splice-split-controls">
				<div class="splice-inline-opt splice-split-mode"><label>方式</label><select id="csMode"><option value="ranges"${state.splitMode === "ranges" ? " selected" : ""}>分段</option><option value="pages"${state.splitMode === "pages" ? " selected" : ""}>页数</option><option value="parts"${state.splitMode === "parts" ? " selected" : ""}>份数</option><option value="outline"${state.splitMode === "outline" ? " selected" : ""}>目录</option><option value="size"${state.splitMode === "size" ? " selected" : ""}>体积</option><option value="parity"${state.splitMode === "parity" ? " selected" : ""}>奇偶</option><option value="tile"${state.splitMode === "tile" ? " selected" : ""}>幅面</option><option value="docs"${state.splitMode === "docs" ? " selected" : ""}>文档</option></select></div>
				${paramBox ? `<div class="splice-split-param">${paramBox}</div>` : ""}
			</div>
		</div>`;

		const planBar = buildSplitPlanBarHTML(plans);
		const allowCuts = canUseSplitCuts(src, plans);

		if (!src) {
			panelBody.innerHTML = `<div class="splice-surface">${subbar}<div class="splice-empty">暂无文件</div></div>`;
		} else if (state.splitView === "pages") {
			if (state.splitMode === "tile") {
				panelBody.innerHTML = `<div class="splice-surface">${subbar}<div class="splice-tile-stage"><canvas id="csTileCanvas" width="440" height="210"></canvas></div>${planBar}</div>`;
				bindHorizontalWheel(panelBody.querySelector(".splice-plan-tags"));
				drawTileSplitPreview();
			} else {
				const ctx = {
					sourceId: src.id,
					plans,
					visualMap: computeSplitVisualMap(plans, allowCuts),
					allowCuts,
				};
				splitVisualCtx = ctx;
				panelBody.innerHTML = `<div class="splice-surface">${subbar}<div class="splice-grid-scroll" id="csSplitScroll"><div class="splice-split-strip" data-source-id="${escapeHTML(src.id)}" data-page-count="${src.pages}" data-allow-cuts="${allowCuts ? "1" : "0"}" data-split-mode="${escapeHTML(state.splitMode)}"></div></div>${planBar}</div>`;
				bindHorizontalWheel(panelBody.querySelector(".splice-plan-tags"));
				const splitStrip = panelBody.querySelector(".splice-split-strip");
				const splitScroll = panelBody.querySelector("#csSplitScroll");
				if (splitStrip && splitScroll) {
					mountVirtualGrid({
						scrollEl: splitScroll,
						gridEl: splitStrip,
						count: src.pages,
						minColWidth: 114,
						colGap: 20,
						rowGap: 10,
						estRowHeight: 151,
						buildItemHTML: (p, cols) => {
							const curPlans = ctx.plans;
							const visualMap = ctx.visualMap;
							const cutsAllowed = ctx.allowCuts;
							const gi = visualMap.pageToGroup.has(p) ? visualMap.pageToGroup.get(p) : -1;
							const col = gi >= 0 ? SOURCE_COLORS[gi % SOURCE_COLORS.length] : "#8e969e";
							const pillText = gi >= 0 ? (curPlans[gi]?.title || `第${pad2(gi + 1)}份`) : "未选";
							const cutAfter = cutsAllowed && visualMap.activeCuts.has(p + 1);
							const cutSlot = cutsAllowed && p + 1 < src.pages
								? `<div class="splice-cut-slot${cutAfter ? " active" : ""}" data-cut="${p + 1}"><span class="splice-cut-btn">✂</span></div>`
								: "";
							const rowEndAttr = (p + 1) % cols === 0 && p + 1 < src.pages ? ` data-row-end="true"` : "";
							const thumbKey = `${src.id}:${p}`;
							const cachedUrl = thumbCache.get(thumbKey) || "";
							return `<div class="splice-split-item" data-page-index="${p}"${rowEndAttr}><div class="splice-split-card"><div class="splice-group-pill" style="background:color-mix(in srgb,${col} 15%,transparent);color:${col}">${escapeHTML(pillText)}</div><div class="splice-thumb-box"><img data-thumb-key="${escapeHTML(thumbKey)}" alt=""${cachedUrl ? ` src="${escapeHTML(cachedUrl)}"` : " hidden"}><span class="splice-thumb-ph">P${p + 1}</span></div><span class="splice-num">第${pad2(p + 1)}页</span></div>${cutSlot}</div>`;
						},
						onAfterRender: () => scheduleVisibleThumbs(),
					});
					splitStrip.addEventListener("click", e => {
						const slot = e.target.closest("[data-cut]");
						if (!slot) return;
						const curSrc = activeSplitSource();
						const curPlans = state.splitPlans;
						const pos = Number(slot.dataset.cut);
						const next = new Set();
						curPlans.forEach((pl, gi) => {
							const pages = Array.isArray(pl.pages) ? pl.pages : [];
							if (pages.length && gi < curPlans.length - 1) next.add(pages[pages.length - 1] + 1);
						});
						if (next.has(pos)) next.delete(pos);
						else next.add(pos);
						state.splitMode = "ranges";
						state.splitCuts = next;
						state.splitRangeText = curSrc && next.size ? buildSplitRangeExprFromCuts(curSrc.pages) : "";
						void refreshSplitPlans();
					});
				}
			}
		} else {
			panelBody.innerHTML = `
			<div class="splice-surface">
				${subbar}
				<div class="splice-table-wrap">
					<table class="splice-table splice-table-split">
						<colgroup><col><col><col><col></colgroup>
						<thead><tr><th>文件</th><th>页码</th><th>页数</th><th>预估</th></tr></thead>
						<tbody>
							${plans.map(pl => `<tr><td class="splice-cell-file splice-split-fname">${escapeHTML(pl.name)}</td><td class="splice-num" data-label="页码">${escapeHTML(pl.rangeText || "-")}</td><td class="splice-num" data-label="页数">${Array.isArray(pl.pages) && pl.pages.length ? `${pl.pages.length}页` : "-"}</td><td class="splice-num" data-label="预估">${formatByteSize(pl.estimatedBytes)}</td></tr>`).join("")}
						</tbody>
					</table>
					${plans.length ? "" : `<div class="splice-empty">暂无结果</div>`}
				</div>
			</div>`;
		}

		const srcPick = panelBody.querySelector("#csSrcPick");
		if (srcPick) srcPick.onchange = () => {
			cancelThumbRequests();
			state.splitActiveIndex = Number(srcPick.value) || 0;
			state.splitCuts = new Set();
			state.splitRangeText = "";
			void refreshSplitPlans();
		};
		const rmSrcBtn = panelBody.querySelector("#csRmSrc");
		if (rmSrcBtn) rmSrcBtn.onclick = () => {
			const [removed] = state.splitSources.splice(state.splitActiveIndex, 1);
			if (removed) {
				cancelThumbRequests(removed.id);
				revokeThumbsForFile(removed.id);
				releaseFiles([removed.file]);
			}
			state.splitActiveIndex = Math.max(0, Math.min(state.splitActiveIndex, state.splitSources.length - 1));
			state.splitCuts = new Set();
			state.splitRangeText = "";
			setStatus("");
			void refreshSplitPlans();
		};
		bindSplitResetCuts();
		const modeSel = panelBody.querySelector("#csMode");
		if (modeSel) modeSel.onchange = () => { state.splitMode = modeSel.value; void refreshSplitPlans(); };
		const stepEl = panelBody.querySelector("#csStep");
		if (stepEl) stepEl.onchange = () => { state.splitStep = Math.max(1, Number(stepEl.value) || 1); void refreshSplitPlans(); };
		const partsEl = panelBody.querySelector("#csParts");
		if (partsEl) partsEl.onchange = () => { state.splitPartsCount = Math.max(1, Number(partsEl.value) || 2); void refreshSplitPlans(); };
		const maxEl = panelBody.querySelector("#csMaxMB");
		if (maxEl) maxEl.onchange = () => { state.splitMaxMB = Math.max(0.1, Number(maxEl.value) || 10); void refreshSplitPlans(); };
		const lvlEl = panelBody.querySelector("#csLevel");
		if (lvlEl) lvlEl.onchange = () => { state.splitOutlineLevel = Number(lvlEl.value) || 1; void refreshSplitPlans(); };
		const tileEl = panelBody.querySelector("#csTile");
		if (tileEl) tileEl.onchange = () => { state.splitTilePreset = tileEl.value; void refreshSplitPlans(); };
		bindSplitRangeInput(panelBody.querySelector("#csRange"));

		const canDir = Boolean(nativeHost || window.showDirectoryPicker);
		const isRaster = SPLICE_RASTER_FORMATS.has(effectiveSplitFormat(src));
		panelOptions.innerHTML = `
		<div class="splice-options-grid"${isRaster ? ' data-cols="5"' : ""}>
			<div class="splice-opt"><label>格式</label><select id="coSFmt"><option value="same"${state.splitOpts.format === "same" ? " selected" : ""}>原样</option><option value="ofd"${state.splitOpts.format === "ofd" ? " selected" : ""}>OFD</option><option value="pdf"${state.splitOpts.format === "pdf" ? " selected" : ""}>PDF</option><option value="xps"${state.splitOpts.format === "xps" ? " selected" : ""}>XPS</option><option value="oxps"${state.splitOpts.format === "oxps" ? " selected" : ""}>OXPS</option><option value="png"${state.splitOpts.format === "png" ? " selected" : ""}>PNG</option><option value="jpg"${state.splitOpts.format === "jpg" ? " selected" : ""}>JPG</option><option value="bmp"${state.splitOpts.format === "bmp" ? " selected" : ""}>BMP</option><option value="tiff"${state.splitOpts.format === "tiff" ? " selected" : ""}>TIFF</option><option value="jb2"${state.splitOpts.format === "jb2" ? " selected" : ""}>JB2</option><option value="jp2"${state.splitOpts.format === "jp2" ? " selected" : ""}>JP2</option><option value="jxl"${state.splitOpts.format === "jxl" ? " selected" : ""}>JXL</option><option value="jxr"${state.splitOpts.format === "jxr" ? " selected" : ""}>JXR</option></select></div>
			<div class="splice-opt"><label>压缩</label><select id="coSComp"><option value="0"${state.splitOpts.compression === 0 ? " selected" : ""}>原始</option><option value="1"${state.splitOpts.compression === 1 ? " selected" : ""}>无损</option><option value="2"${state.splitOpts.compression === 2 ? " selected" : ""}>轻压</option><option value="3"${state.splitOpts.compression === 3 ? " selected" : ""}>均衡</option><option value="4"${state.splitOpts.compression === 4 ? " selected" : ""}>强压</option></select></div>
			<div class="splice-opt" id="coSDPIRow"${isRaster ? "" : " hidden"}><label>精度</label><select id="coSDPI"><option value="96"${state.splitOpts.dpi === 96 ? " selected" : ""}>96 DPI</option><option value="150"${state.splitOpts.dpi === 150 ? " selected" : ""}>150 DPI</option><option value="300"${state.splitOpts.dpi === 300 ? " selected" : ""}>300 DPI</option><option value="600"${state.splitOpts.dpi === 600 ? " selected" : ""}>600 DPI</option></select></div>
			<div class="splice-opt"><label>命名</label><input id="coSName" type="text" value="${escapeHTML(state.splitOpts.naming)}"></div>
			<div class="splice-opt"><label>输出</label><select id="coSOut"><option value="directory"${state.splitOpts.output === "directory" ? " selected" : ""}${canDir ? "" : " disabled"}>目录</option><option value="archive"${state.splitOpts.output === "archive" ? " selected" : ""}>打包</option></select></div>
		</div>`;
		panelOptions.querySelector("#coSFmt").onchange = e => { state.splitOpts.format = e.target.value; syncSplitOptionControls(); };
		panelOptions.querySelector("#coSComp").onchange = e => { state.splitOpts.compression = Number(e.target.value) || 0; };
		panelOptions.querySelector("#coSDPI").onchange = e => { state.splitOpts.dpi = Number(e.target.value) || 300; };
		panelOptions.querySelector("#coSName").onchange = e => { state.splitOpts.naming = e.target.value.trim() || "{名称}_{序号}"; void refreshSplitPlans(); };
		panelOptions.querySelector("#coSOut").onchange = e => { state.splitOpts.output = e.target.value; };
		syncSplitOptionControls();

		footLeft.innerHTML = `<button type="button" class="button splice-aux" id="cfAdd">添加</button><button type="button" class="button splice-aux" id="cfCur"${hasCurrentDoc ? "" : " disabled"}>当前</button><button type="button" class="button splice-aux" id="cfClr"${state.splitSources.length ? "" : " disabled"}>清空</button>`;
		footLeft.querySelector("#cfAdd").onclick = () => void pickFiles("split", true);
		footLeft.querySelector("#cfCur").onclick = () => void importCurrentDocument();
		footLeft.querySelector("#cfClr").onclick = () => {
			splitPlanSeq++;
			cancelThumbRequests();
			const oldFiles = state.splitSources.map(s => s.file);
			for (const s of state.splitSources) revokeThumbsForFile(s.id);
			state.splitSources = [];
			state.splitActiveIndex = 0;
			state.splitCuts = new Set();
			state.splitRangeText = "";
			state.splitPlans = [];
			releaseFiles(oldFiles);
			setStatus("");
			render();
		};
	}

	function drawTileSplitPreview() {
		const canvas = document.getElementById("csTileCanvas");
		if (!canvas) return;
		const ctx = canvas.getContext("2d");
		const W = canvas.width, H = canvas.height;
		const dark = document.documentElement.dataset.theme === "dark";
		ctx.clearRect(0, 0, W, H);
		const map = { "2x1": { c: 2, r: 1, w: 300, h: 170 }, "1x2": { c: 1, r: 2, w: 180, h: 186 }, a4: { c: 1, r: 3, w: 124, h: 190 }, a3: { c: 1, r: 2, w: 132, h: 190 }, "2x2": { c: 2, r: 2, w: 220, h: 180 }, "3x3": { c: 3, r: 3, w: 192, h: 186 } };
		const baseCfg = map[state.splitTilePreset] || map["2x1"];
		const plan0 = state.splitPlans[0];
		const planCols = Number(plan0?.tileCols) > 0 ? Math.trunc(Number(plan0.tileCols)) : 0;
		const planRows = Number(plan0?.tileRows) > 0 ? Math.trunc(Number(plan0.tileRows)) : 0;
		const useDynamic = (state.splitTilePreset === "a4" || state.splitTilePreset === "a3") && planCols > 0 && planRows > 0;
		const cols = useDynamic ? planCols : baseCfg.c;
		const rows = useDynamic ? planRows : baseCfg.r;
		let w = baseCfg.w, h = baseCfg.h;
		if (useDynamic) {
			const ratio = cols / rows;
			const maxW = 340, maxH = 190;
			if (ratio >= maxW / maxH) {
				w = maxW;
				h = Math.max(60, Math.round(maxW / ratio));
			} else {
				h = maxH;
				w = Math.max(80, Math.round(maxH * ratio));
			}
		}
		const sx = Math.round((W - w) / 2), sy = Math.round((H - h) / 2);
		ctx.fillStyle = dark ? "#242a30" : "#ffffff";
		ctx.fillRect(sx, sy, w, h);
		ctx.strokeStyle = dark ? "#45505a" : "#b8c2ca";
		ctx.strokeRect(sx + 0.5, sy + 0.5, w - 1, h - 1);
		const cw = w / cols, ch = h / rows;
		let seq = 1;
		for (let r = 0; r < rows; r++) {
			for (let c = 0; c < cols; c++) {
				const x = sx + c * cw, y = sy + r * ch;
				ctx.fillStyle = seq % 2 === 1 ? (dark ? "rgba(45,180,156,0.16)" : "rgba(11,124,107,0.08)") : (dark ? "rgba(86,156,230,0.16)" : "rgba(45,108,180,0.08)");
				ctx.fillRect(x + 1, y + 1, Math.max(1, cw - 2), Math.max(1, ch - 2));
				if (cw >= 32 && ch >= 18) {
					ctx.fillStyle = dark ? "#e5eaee" : "#1f262a";
					ctx.font = "600 12px 'Segoe UI','Microsoft YaHei',sans-serif";
					ctx.textAlign = "center";
					ctx.textBaseline = "middle";
					ctx.fillText(`切块${pad2(seq)}`, x + cw / 2, y + ch / 2);
				}
				seq++;
			}
		}
		ctx.save();
		ctx.strokeStyle = dark ? "#2db49c" : "#0b7c6b";
		ctx.lineWidth = 1.5;
		ctx.setLineDash([5, 4]);
		for (let c = 1; c < cols; c++) {
			const lx = sx + c * cw;
			ctx.beginPath(); ctx.moveTo(lx, sy - 4); ctx.lineTo(lx, sy + h + 4); ctx.stroke();
		}
		for (let r = 1; r < rows; r++) {
			const ly = sy + r * ch;
			ctx.beginPath(); ctx.moveTo(sx - 4, ly); ctx.lineTo(sx + w + 4, ly); ctx.stroke();
		}
		ctx.restore();
	}

	function renderStitch() {
		const presets = state.stitchLayout === "grid"
			? `<button type="button" class="button splice-preset" data-selected="${state.stitchPreset === "1x2"}" data-spreset="1x2">证件</button><button type="button" class="button splice-preset" data-selected="${state.stitchPreset === "2x2"}" data-spreset="2x2">发票</button><button type="button" class="button splice-preset" data-selected="${state.stitchPreset === "2x3"}" data-spreset="2x3">六合</button><button type="button" class="button splice-preset" data-selected="${state.stitchPreset === "3x3"}" data-spreset="3x3">九宫</button>`
			: `<button type="button" class="button splice-preset" data-selected="${state.stitchLongPreset === "first"}" data-lpreset="first">首图</button><button type="button" class="button splice-preset" data-selected="${state.stitchLongPreset === "max"}" data-lpreset="max">最大</button><button type="button" class="button splice-preset" data-selected="${state.stitchLongPreset === "min"}" data-lpreset="min">最小</button><button type="button" class="button splice-preset" data-selected="${state.stitchLongPreset === "custom"}" data-lpreset="custom">指定</button>`;

		const params = state.stitchLayout === "grid"
			? `<div class="splice-opt"><label>列数</label><div class="form-unit is-input-unit"><input id="cstCols" type="number" min="1" value="${state.stitchCols}"><span>列</span></div></div>
			   <div class="splice-opt"><label>行数</label><div class="form-unit is-input-unit"><input id="cstRows" type="number" min="1" value="${state.stitchRows}"><span>行</span></div></div>
			   <div class="splice-opt"><label>间距</label><div class="form-unit is-input-unit"><input id="cstGap" type="number" min="0" value="${state.stitchGap}"><span>px</span></div></div>
			   <div class="splice-opt"><label>边距</label><div class="form-unit is-input-unit"><input id="cstMargin" type="number" min="0" value="${state.stitchMargin}"><span>px</span></div></div>
			   <div class="splice-opt"><label>底色</label><select id="cstBg"><option value="#ffffff"${state.stitchBg === "#ffffff" ? " selected" : ""}>纯白</option><option value="#f4f6f8"${state.stitchBg === "#f4f6f8" ? " selected" : ""}>浅灰</option><option value="transparent"${state.stitchBg === "transparent" ? " selected" : ""}>透明</option></select></div>
			   <div class="splice-opt"><label>裁线</label><select id="cstCut"><option value="none"${state.stitchCutMode === "none" ? " selected" : ""}>关闭</option><option value="dashed"${state.stitchCutMode === "dashed" ? " selected" : ""}>虚线</option><option value="border"${state.stitchCutMode === "border" ? " selected" : ""}>边框</option></select></div>`
			: `<div class="splice-opt"><label>${state.stitchLayout === "vertical" ? "定宽" : "定高"}</label><div class="form-unit is-input-unit"><input id="cstLongSz" type="number" min="100" value="${state.stitchLongSize}"><span>px</span></div></div>
			   <div class="splice-opt"><label>分段</label><div class="form-unit is-input-unit"><input id="cstSegH" type="number" min="0" value="${state.stitchSegHeight}"><span>px</span></div></div>
			   <div class="splice-opt"><label>间距</label><div class="form-unit is-input-unit"><input id="cstGap" type="number" min="0" value="${state.stitchGap}"><span>px</span></div></div>
			   <div class="splice-opt"><label>边距</label><div class="form-unit is-input-unit"><input id="cstMargin" type="number" min="0" value="${state.stitchMargin}"><span>px</span></div></div>
			   <div class="splice-opt"><label>底色</label><select id="cstBg"><option value="#ffffff"${state.stitchBg === "#ffffff" ? " selected" : ""}>纯白</option><option value="#f4f6f8"${state.stitchBg === "#f4f6f8" ? " selected" : ""}>浅灰</option><option value="transparent"${state.stitchBg === "transparent" ? " selected" : ""}>透明</option></select></div>
			   <div class="splice-opt"><label>对齐</label><select id="cstAlign"><option value="start"${state.stitchAlign === "start" ? " selected" : ""}>靠前</option><option value="center"${state.stitchAlign === "center" ? " selected" : ""}>居中</option><option value="end"${state.stitchAlign === "end" ? " selected" : ""}>靠后</option></select></div>`;

		panelBody.innerHTML = `
		<div class="splice-stitch-layout">
			<div class="splice-surface splice-stitch-left">
				<div class="splice-subbar splice-subbar-row">
					<strong>队列</strong>
					<div class="splice-seg">
						<button type="button" data-sl="vertical" data-selected="${state.stitchLayout === "vertical"}">竖拼</button>
						<button type="button" data-sl="horizontal" data-selected="${state.stitchLayout === "horizontal"}">横拼</button>
						<button type="button" data-sl="grid" data-selected="${state.stitchLayout === "grid"}">宫格</button>
					</div>
				</div>
				<div class="splice-stitch-list">
					${state.stitchItems.length ? `<table class="splice-table">
						<colgroup><col style="width:36px"><col><col style="width:70px"></colgroup>
						<tbody>
							${state.stitchItems.map((it, idx) => `
							<tr>
								<td class="splice-num">${pad2(idx + 1)}</td>
								<td><div class="splice-file-cell"><span class="splice-fname">${escapeHTML(it.name)}</span></div></td>
								<td><div class="splice-row-actions"><button type="button" class="splice-act-btn" data-st-up="${idx}"${idx === 0 ? " disabled" : ""}>↑</button><button type="button" class="splice-act-btn danger" data-st-rm="${idx}">×</button></div></td>
							</tr>`).join("")}
						</tbody>
					</table>` : `<div class="splice-empty">暂无素材</div>`}
				</div>
				<div class="splice-stitch-controls">
					<div class="splice-stitch-presets">${presets}</div>
					<div class="splice-stitch-params">${params}</div>
				</div>
			</div>
			<div class="splice-stitch-preview">
				<div class="splice-stitch-bar"><strong>构图预览</strong></div>
				<div class="splice-stitch-canvas-box"><canvas id="cstCanvas" width="460" height="292"></canvas></div>
			</div>
		</div>`;

		panelBody.querySelectorAll("[data-sl]").forEach(b => b.onclick = () => { state.stitchLayout = b.dataset.sl; render(); });
		panelBody.querySelectorAll("[data-spreset]").forEach(b => b.onclick = () => {
			state.stitchPreset = b.dataset.spreset;
			const [c, r] = b.dataset.spreset.split("x").map(Number);
			state.stitchCols = c;
			state.stitchRows = r;
			render();
		});
		panelBody.querySelectorAll("[data-lpreset]").forEach(b => b.onclick = () => { state.stitchLongPreset = b.dataset.lpreset; render(); });
		panelBody.querySelectorAll("[data-st-up]").forEach(b => b.onclick = () => {
			const i = Number(b.dataset.stUp);
			if (i > 0) { [state.stitchItems[i - 1], state.stitchItems[i]] = [state.stitchItems[i], state.stitchItems[i - 1]]; render(); }
		});
		panelBody.querySelectorAll("[data-st-rm]").forEach(b => b.onclick = () => {
			const [removed] = state.stitchItems.splice(Number(b.dataset.stRm), 1);
			if (removed) releaseFiles([removed.file]);
			render();
		});
		const bindVal = (id, fn) => { const node = panelBody.querySelector(id); if (node) node.oninput = fn; };
		const bindChg = (id, fn) => { const node = panelBody.querySelector(id); if (node) node.onchange = fn; };
		bindVal("#cstCols", e => { state.stitchCols = Math.max(1, Number(e.target.value) || 1); state.stitchPreset = `${state.stitchCols}x${state.stitchRows}`; drawStitchPreview(); });
		bindVal("#cstRows", e => { state.stitchRows = Math.max(1, Number(e.target.value) || 1); state.stitchPreset = `${state.stitchCols}x${state.stitchRows}`; drawStitchPreview(); });
		bindVal("#cstLongSz", e => {
			state.stitchLongSize = Math.max(100, Number(e.target.value) || 1920);
			if (state.stitchLongPreset !== "custom") {
				state.stitchLongPreset = "custom";
				panelBody.querySelectorAll("[data-lpreset]").forEach(btn => {
					btn.setAttribute("data-selected", btn.dataset.lpreset === "custom" ? "true" : "false");
				});
			}
			drawStitchPreview();
		});
		bindVal("#cstSegH", e => { state.stitchSegHeight = Math.max(0, Number(e.target.value) || 0); });
		bindVal("#cstGap", e => { state.stitchGap = Math.max(0, Number(e.target.value) || 0); drawStitchPreview(); });
		bindVal("#cstMargin", e => { state.stitchMargin = Math.max(0, Number(e.target.value) || 0); drawStitchPreview(); });
		bindChg("#cstBg", e => { state.stitchBg = e.target.value; drawStitchPreview(); });
		bindChg("#cstCut", e => { state.stitchCutMode = e.target.value; drawStitchPreview(); });
		bindChg("#cstAlign", e => { state.stitchAlign = e.target.value; drawStitchPreview(); });

		const canvas = panelBody.querySelector("#cstCanvas");
		if (canvas) {
			canvas.onclick = e => {
				const rect = canvas.getBoundingClientRect();
				const x = (e.clientX - rect.left) * (canvas.width / rect.width);
				const y = (e.clientY - rect.top) * (canvas.height / rect.height);
				for (const cell of state.stitchCellRects) {
					if (x >= cell.x && x <= cell.x + cell.w && y >= cell.y && y <= cell.y + cell.h) {
						const it = state.stitchItems[cell.idx];
						if (it) {
							it.rotate = ((it.rotate || 0) + 90) % 360;
							drawStitchPreview();
						}
						break;
					}
				}
			};
		}

		const isGrid = state.stitchLayout === "grid";
		const sp = state.stitchPaper;
		const showPaper = isGrid && sp !== "image";
		const customPaper = sp === "custom";
		panelOptions.innerHTML = `
		<div class="splice-options-grid">
			<div class="splice-opt"><label>格式</label><select id="coStFmt"><option value="ofd"${state.stitchFormat === "ofd" ? " selected" : ""}>OFD</option><option value="pdf"${state.stitchFormat === "pdf" ? " selected" : ""}>PDF</option><option value="png"${state.stitchFormat === "png" ? " selected" : ""}>PNG</option><option value="jpg"${state.stitchFormat === "jpg" ? " selected" : ""}>JPG</option><option value="bmp"${state.stitchFormat === "bmp" ? " selected" : ""}>BMP</option><option value="tiff"${state.stitchFormat === "tiff" ? " selected" : ""}>TIFF</option><option value="jb2"${state.stitchFormat === "jb2" ? " selected" : ""}>JB2</option><option value="jp2"${state.stitchFormat === "jp2" ? " selected" : ""}>JP2</option><option value="jxl"${state.stitchFormat === "jxl" ? " selected" : ""}>JXL</option><option value="jxr"${state.stitchFormat === "jxr" ? " selected" : ""}>JXR</option></select></div>
			${isGrid ? `<div class="splice-opt"><label>纸张</label><select id="coStPaper"><option value="image"${sp === "image" ? " selected" : ""}>随图</option><option value="a4"${sp === "a4" ? " selected" : ""}>A4</option><option value="a3"${sp === "a3" ? " selected" : ""}>A3</option><option value="a5"${sp === "a5" ? " selected" : ""}>A5</option><option value="custom"${sp === "custom" ? " selected" : ""}>自定</option></select></div>` : ""}
			<div class="splice-opt"><label>精度</label><select id="coStDPI"><option value="96"${state.stitchDPI === 96 ? " selected" : ""}>96 DPI</option><option value="150"${state.stitchDPI === 150 ? " selected" : ""}>150 DPI</option><option value="300"${state.stitchDPI === 300 ? " selected" : ""}>300 DPI</option><option value="600"${state.stitchDPI === 600 ? " selected" : ""}>600 DPI</option></select></div>
			${isGrid ? `<div class="splice-opt"><label>分页</label><select id="coStPage"><option value="auto"${state.stitchPaging === "auto" ? " selected" : ""}>自动</option><option value="single"${state.stitchPaging === "single" ? " selected" : ""}>单张</option></select></div>` : ""}
			${showPaper ? `
			<div class="splice-opt"><label>方向</label><select id="coStDir"><option value="portrait"${state.stitchPaperDir === "portrait" ? " selected" : ""}>竖向</option><option value="landscape"${state.stitchPaperDir === "landscape" ? " selected" : ""}>横向</option></select></div>
			<div class="splice-opt"><label>缩放</label><select id="coStFit"><option value="contain"${state.stitchPaperFit === "contain" ? " selected" : ""}>适应</option><option value="cover"${state.stitchPaperFit === "cover" ? " selected" : ""}>铺满</option></select></div>
			<div class="splice-opt"><label>宽度</label><div class="form-unit is-input-unit"><input id="coStW" type="number" min="1" step="any" value="${state.stitchPaperW}"${customPaper ? "" : " readonly"}><span>mm</span></div></div>
			<div class="splice-opt"><label>高度</label><div class="form-unit is-input-unit"><input id="coStH" type="number" min="1" step="any" value="${state.stitchPaperH}"${customPaper ? "" : " readonly"}><span>mm</span></div></div>` : ""}
		</div>`;
		panelOptions.querySelector("#coStFmt").onchange = e => { state.stitchFormat = e.target.value; syncStitchOptionControls(); };
		panelOptions.querySelector("#coStDPI").onchange = e => { state.stitchDPI = Number(e.target.value) || 300; };
		const pageEl = panelOptions.querySelector("#coStPage");
		if (pageEl) pageEl.onchange = e => { state.stitchPaging = e.target.value; };
		const paperEl = panelOptions.querySelector("#coStPaper");
		if (paperEl) paperEl.onchange = e => {
			state.stitchPaper = e.target.value;
			syncPaperDimensions(state, "stitchPaper", "stitchPaperDir", "stitchPaperW", "stitchPaperH");
			render();
		};
		if (showPaper) {
			panelOptions.querySelector("#coStDir").onchange = e => {
				state.stitchPaperDir = e.target.value;
				if (customPaper) {
					if ((e.target.value === "landscape" && state.stitchPaperW < state.stitchPaperH) || (e.target.value === "portrait" && state.stitchPaperW > state.stitchPaperH)) {
						[state.stitchPaperW, state.stitchPaperH] = [state.stitchPaperH, state.stitchPaperW];
					}
				} else {
					syncPaperDimensions(state, "stitchPaper", "stitchPaperDir", "stitchPaperW", "stitchPaperH");
				}
				render();
			};
			panelOptions.querySelector("#coStFit").onchange = e => { state.stitchPaperFit = e.target.value; drawStitchPreview(); };
			panelOptions.querySelector("#coStW").oninput = e => { state.stitchPaperW = Math.max(1, Number(e.target.value) || 210); drawStitchPreview(); };
			panelOptions.querySelector("#coStH").oninput = e => { state.stitchPaperH = Math.max(1, Number(e.target.value) || 297); drawStitchPreview(); };
		}
		syncStitchOptionControls();

		footLeft.innerHTML = `<button type="button" class="button splice-aux" id="cfAdd">添加</button><button type="button" class="button splice-aux" id="cfCur"${hasCurrentDoc ? "" : " disabled"}>当前</button><button type="button" class="button splice-aux" id="cfClr"${state.stitchItems.length ? "" : " disabled"}>清空</button>`;
		footLeft.querySelector("#cfAdd").onclick = () => void pickFiles("stitch", true);
		footLeft.querySelector("#cfCur").onclick = () => void importCurrentDocument();
		footLeft.querySelector("#cfClr").onclick = () => {
			const oldFiles = state.stitchItems.map(it => it.file);
			state.stitchItems = [];
			releaseFiles(oldFiles);
			setStatus("");
			render();
		};
		drawStitchPreview();
	}

	function drawStitchPreview() {
		const canvas = document.getElementById("cstCanvas");
		if (!canvas) return;
		const ctx = canvas.getContext("2d");
		const W = canvas.width, H = canvas.height;
		ctx.clearRect(0, 0, W, H);
		state.stitchCellRects = [];
		const isDark = document.documentElement.getAttribute("data-theme") === "dark";
		let sheetW = 210, sheetH = 270;
		if (state.stitchLayout === "horizontal") { sheetW = 420; sheetH = 140; }
		else if (state.stitchLayout === "vertical") { sheetW = 156; sheetH = 272; }
		else if (state.stitchPaper !== "image") {
			const ratio = Math.max(0.35, Math.min(2.8, (state.stitchPaperW || 210) / Math.max(1, state.stitchPaperH || 297)));
			const maxW = 356, maxH = 268;
			if (ratio >= maxW / maxH) { sheetW = maxW; sheetH = Math.round(maxW / ratio); }
			else { sheetH = maxH; sheetW = Math.round(maxH * ratio); }
		}
		const sx = Math.round((W - sheetW) / 2), sy = Math.round((H - sheetH) / 2);
		if (state.stitchBg === "transparent") {
			const step = 10;
			for (let y = sy; y < sy + sheetH; y += step) {
				for (let x = sx; x < sx + sheetW; x += step) {
					const alt = ((Math.floor((x - sx) / step) + Math.floor((y - sy) / step)) % 2) === 0;
					ctx.fillStyle = alt ? (isDark ? "#2d3238" : "#e5e8ec") : (isDark ? "#23272c" : "#f7f8fa");
					ctx.fillRect(x, y, Math.min(step, sx + sheetW - x), Math.min(step, sy + sheetH - y));
				}
			}
		} else {
			ctx.fillStyle = state.stitchBg;
			ctx.fillRect(sx, sy, sheetW, sheetH);
		}
		ctx.strokeStyle = isDark ? "#4a525a" : "#c7cfd6";
		ctx.lineWidth = 1;
		ctx.strokeRect(sx + 0.5, sy + 0.5, sheetW - 1, sheetH - 1);
		const items = state.stitchItems;
		const cols = state.stitchLayout === "grid" ? Math.max(1, state.stitchCols) : state.stitchLayout === "horizontal" ? Math.max(1, items.length) : 1;
		const rows = state.stitchLayout === "grid" ? Math.max(1, state.stitchRows) : state.stitchLayout === "vertical" ? Math.max(1, items.length) : 1;
		const minCell = 2;
		const maxPadX = Math.max(0, (sheetW - cols * minCell) / 2);
		const maxPadY = Math.max(0, (sheetH - rows * minCell) / 2);
		const pad = Math.min(22, Math.max(0, (Number(state.stitchMargin) || 0) * 0.7), maxPadX, maxPadY);
		const innerW = Math.max(cols * minCell, sheetW - pad * 2);
		const innerH = Math.max(rows * minCell, sheetH - pad * 2);
		const baseGap = Math.min(20, Math.max(0, (Number(state.stitchGap) || 0) * 0.65));
		const gapX = cols > 1 ? Math.max(0, Math.min(baseGap, (innerW - cols * minCell) / (cols - 1))) : 0;
		const gapY = rows > 1 ? Math.max(0, Math.min(baseGap, (innerH - rows * minCell) / (rows - 1))) : 0;
		const cellW = Math.max(minCell, (innerW - gapX * (cols - 1)) / cols);
		const cellH = Math.max(minCell, (innerH - gapY * (rows - 1)) / rows);
		const isLong = state.stitchLayout !== "grid";
		for (let r = 0; r < rows; r++) {
			for (let c = 0; c < cols; c++) {
				const idx = r * cols + c;
				let x = sx + pad + c * (cellW + gapX);
				let y = sy + pad + r * (cellH + gapY);
				let drawW = cellW;
				let drawH = cellH;
				const it = items[idx];
				if (it) {
					if (isLong && items.length > 1) {
						const factor = idx % 2 === 1 ? 0.84 : 1;
						if (state.stitchLayout === "vertical") {
							drawW = Math.max(minCell, cellW * factor);
							if (state.stitchAlign === "center") x += (cellW - drawW) / 2;
							else if (state.stitchAlign === "end") x += cellW - drawW;
						} else {
							drawH = Math.max(minCell, cellH * factor);
							if (state.stitchAlign === "center") y += (cellH - drawH) / 2;
							else if (state.stitchAlign === "end") y += cellH - drawH;
						}
					}
					state.stitchCellRects.push({ idx, x, y, w: drawW, h: drawH });
					ctx.fillStyle = "#e6f3f0";
					ctx.fillRect(x, y, drawW, drawH);
					ctx.strokeStyle = state.stitchCutMode === "border" ? "#6c767f" : "#0b7c6b";
					ctx.strokeRect(x + 0.5, y + 0.5, Math.max(1, drawW - 1), Math.max(1, drawH - 1));
					if (drawW >= 24 && drawH >= 14) {
						ctx.save();
						ctx.translate(x + drawW / 2, y + drawH / 2);
						ctx.rotate((it.rotate || 0) * Math.PI / 180);
						ctx.fillStyle = "#1f262a";
						ctx.font = "600 11px 'Segoe UI','Microsoft YaHei',sans-serif";
						ctx.textAlign = "center";
						ctx.textBaseline = "middle";
						ctx.fillText(`#${pad2(idx + 1)} ${extUpper(it.name, it.format)}${it.rotate ? ` ${it.rotate}°` : ""}`, 0, 0);
						ctx.restore();
					}
				} else {
					ctx.strokeStyle = "#cbd2d8";
					ctx.setLineDash([3, 3]);
					ctx.strokeRect(x + 0.5, y + 0.5, Math.max(1, cellW - 1), Math.max(1, cellH - 1));
					ctx.setLineDash([]);
				}
			}
		}
		if (state.stitchCutMode === "dashed" && state.stitchLayout === "grid") {
			ctx.save();
			ctx.strokeStyle = "#8e99a2";
			ctx.setLineDash([4, 3]);
			for (let c = 1; c < cols; c++) {
				const lx = sx + pad + c * cellW + (c - 0.5) * gapX;
				ctx.beginPath(); ctx.moveTo(lx, sy + 4); ctx.lineTo(lx, sy + sheetH - 4); ctx.stroke();
			}
			for (let r = 1; r < rows; r++) {
				const ly = sy + pad + r * cellH + (r - 0.5) * gapY;
				ctx.beginPath(); ctx.moveTo(sx + 4, ly); ctx.lineTo(sx + sheetW - 4, ly); ctx.stroke();
			}
			ctx.restore();
		}
	}

	function renderExtract() {
		const canDir = Boolean(nativeHost || window.showDirectoryPicker);
		if (state.extractSubMode === "embedded") {
			const src = state.extractSource;
			const srcBlock = src ? `<span class="splice-sep"></span><div class="splice-src-bar"><strong class="splice-src-name">${escapeHTML(src.name)}</strong><button type="button" class="splice-act-btn danger" id="ceRmSrc">×</button></div>` : "";
			panelBody.innerHTML = `
			<div class="splice-surface">
				<div class="splice-subbar">
					<div class="splice-subbar-head">
						<div class="splice-seg" id="ceSubSeg"><button type="button" data-sub="embedded" data-selected="true">原图</button><button type="button" data-sub="pages" data-selected="false">出图</button></div>
						<button type="button" class="button splice-mini" id="ceAll"${state.extractAssets.length ? "" : " disabled"}>全选</button>
						${srcBlock}
					</div>
					<div class="splice-subbar-right">
						<div class="splice-inline-opt"><label>去重</label><div class="splice-seg" id="ceDedup"><button type="button" data-d="1" data-selected="${state.extractDedup}">开启</button><button type="button" data-d="0" data-selected="${!state.extractDedup}">关闭</button></div></div>
						<div class="splice-inline-opt splice-extract-filter"><label>过滤</label><select id="ceMinPx"><option value="0"${state.extractMinPx === 0 ? " selected" : ""}>不限</option><option value="64"${state.extractMinPx === 64 ? " selected" : ""}>≥64px</option><option value="128"${state.extractMinPx === 128 ? " selected" : ""}>≥128px</option><option value="256"${state.extractMinPx === 256 ? " selected" : ""}>≥256px</option></select></div>
					</div>
				</div>
				<div class="splice-grid-scroll" id="ceAssetScroll">
					${state.extractAssets.length ? `<div class="splice-extract-grid" id="ceAssetGrid"></div>` : `<div class="splice-empty">暂无图片</div>`}
				</div>
			</div>`;
			const assetMap = new Map();
			for (let i = 0; i < state.extractAssets.length; i++) assetMap.set(state.extractAssets[i].id, state.extractAssets[i]);
			const assetScroll = panelBody.querySelector("#ceAssetScroll");
			const assetGrid = panelBody.querySelector("#ceAssetGrid");
			const syncExtractSelectionUI = () => {
				const sel = state.extractAssets.filter(a => a.selected).length;
				headStat.textContent = `${sel}/${state.extractAssets.length}张`;
				if (assetGrid) {
					const cards = assetGrid.children;
					for (let i = 0; i < cards.length; i++) {
						const card = cards[i];
						const item = assetMap.get(card.dataset.aid);
						if (!item) continue;
						card.dataset.selected = item.selected ? "true" : "false";
						const chk = card.querySelector(".splice-asset-check");
						if (chk) chk.textContent = item.selected ? "✓" : "";
					}
				}
				updateRunButton();
			};
			if (assetScroll && assetGrid && state.extractAssets.length) {
				mountVirtualGrid({
					scrollEl: assetScroll,
					gridEl: assetGrid,
					count: state.extractAssets.length,
					minColWidth: 150,
					colGap: 10,
					rowGap: 10,
					estRowHeight: 168,
					buildItemHTML: idx => {
						const a = state.extractAssets[idx];
						return `<div class="splice-asset-card" data-selected="${a.selected}" data-aid="${escapeHTML(a.id)}">
							<div class="splice-asset-thumb">${a.thumbUrl ? `<img src="${a.thumbUrl}" alt="">` : `<span>${escapeHTML(extUpper(a.name, a.format))}</span>`}<span class="splice-asset-check">${a.selected ? "✓" : ""}</span></div>
							<div class="splice-fname">${escapeHTML(a.name)}</div>
							<div class="splice-card-meta"><span>${a.width}×${a.height}</span><span>${formatByteSize(a.bytes)}</span></div>
							<div class="splice-card-meta"><span>${escapeHTML(extUpper(a.name, a.format))}</span><span>${a.occurrences > 1 ? `×${a.occurrences}` : "独立"}</span></div>
						</div>`;
					},
				});
				assetGrid.addEventListener("click", e => {
					const c = e.target.closest("[data-aid]");
					if (!c) return;
					const item = assetMap.get(c.dataset.aid);
					if (!item) return;
					item.selected = !item.selected;
					c.dataset.selected = item.selected ? "true" : "false";
					const chk = c.querySelector(".splice-asset-check");
					if (chk) chk.textContent = item.selected ? "✓" : "";
					const sel = state.extractAssets.filter(a => a.selected).length;
					headStat.textContent = `${sel}/${state.extractAssets.length}张`;
					updateRunButton();
				});
			}
			panelBody.querySelector("#ceAll").onclick = () => {
				if (!state.extractAssets.length) return;
				const allSel = state.extractAssets.every(a => a.selected);
				state.extractAssets.forEach(a => { a.selected = !allSel; });
				syncExtractSelectionUI();
			};
			const rmExtractSrc = panelBody.querySelector("#ceRmSrc");
			if (rmExtractSrc) rmExtractSrc.onclick = () => {
				const oldFile = state.extractSource?.file;
				extractScanSeq++;
				revokeAssetURLs();
				state.extractSource = null;
				state.extractAssets = [];
				releaseFiles([oldFile]);
				setStatus("");
				render();
			};
			panelBody.querySelectorAll("#ceDedup button").forEach(b => b.onclick = () => { state.extractDedup = b.dataset.d === "1"; void refreshExtractAssets(); });
			panelBody.querySelector("#ceMinPx").onchange = e => { state.extractMinPx = Number(e.target.value) || 0; void refreshExtractAssets(); };
			panelOptions.innerHTML = `
			<div class="splice-options-grid">
				<div class="splice-opt"><label>格式</label><select id="coEFmt"><option value="raw"${state.extractEmbedFormat === "raw" ? " selected" : ""}>原样</option><option value="png"${state.extractEmbedFormat === "png" ? " selected" : ""}>PNG</option><option value="jpg"${state.extractEmbedFormat === "jpg" ? " selected" : ""}>JPG</option><option value="bmp"${state.extractEmbedFormat === "bmp" ? " selected" : ""}>BMP</option><option value="tiff"${state.extractEmbedFormat === "tiff" ? " selected" : ""}>TIFF</option><option value="jb2"${state.extractEmbedFormat === "jb2" ? " selected" : ""}>JB2</option><option value="jp2"${state.extractEmbedFormat === "jp2" ? " selected" : ""}>JP2</option><option value="jxl"${state.extractEmbedFormat === "jxl" ? " selected" : ""}>JXL</option><option value="jxr"${state.extractEmbedFormat === "jxr" ? " selected" : ""}>JXR</option></select></div>
				<div class="splice-opt"><label>页码</label><input id="coEPages" type="text" value="${escapeHTML(state.extractEmbedPages)}"></div>
				<div class="splice-opt"><label>命名</label><input id="coEName" type="text" value="${escapeHTML(state.extractEmbedNaming)}"></div>
				<div class="splice-opt"><label>输出</label><select id="coEOut"><option value="directory"${state.extractEmbedOutput === "directory" ? " selected" : ""}${canDir ? "" : " disabled"}>目录</option><option value="archive"${state.extractEmbedOutput === "archive" ? " selected" : ""}>打包</option></select></div>
			</div>`;
			panelOptions.querySelector("#coEFmt").onchange = e => { state.extractEmbedFormat = e.target.value; };
			panelOptions.querySelector("#coEPages").onchange = e => {
				state.extractEmbedPages = e.target.value.trim();
				void refreshExtractAssets();
			};
			panelOptions.querySelector("#coEName").onchange = e => { state.extractEmbedNaming = e.target.value.trim() || "{名称}_{序号}"; };
			panelOptions.querySelector("#coEOut").onchange = e => { state.extractEmbedOutput = e.target.value; };
		} else {
			const fmtUpper = state.extractPageFormat.toUpperCase();
			panelBody.innerHTML = `
			<div class="splice-surface">
				<div class="splice-subbar splice-subbar-row">
					<div class="splice-seg" id="ceSubSeg"><button type="button" data-sub="embedded" data-selected="false">原图</button><button type="button" data-sub="pages" data-selected="true">出图</button></div>
				</div>
				<div class="splice-table-wrap">
					<table class="splice-table splice-table-extract">
						<colgroup><col><col><col><col><col></colgroup>
						<thead><tr><th>文件</th><th>页数</th><th>页码</th><th>预估</th><th>操作</th></tr></thead>
						<tbody>
							${state.extractPageFiles.map((f, idx) => `<tr><td class="splice-cell-file"><div class="splice-file-cell"><span class="splice-fname">${escapeHTML(f.name)}</span></div></td><td class="splice-num" data-label="页数">${f.pages}</td><td data-label="页码"><input type="text" data-ep-range="${f.id}" value="${escapeHTML(f.range)}"></td><td class="splice-num" data-label="预估" data-ep-est="${f.id}">${parseMergeRangeIndices(f.range, f.pages).length}张${escapeHTML(fmtUpper)}</td><td class="splice-cell-actions"><div class="splice-row-actions"><button type="button" class="splice-act-btn danger" data-ep-rm="${idx}">×</button></div></td></tr>`).join("")}
						</tbody>
					</table>
					${state.extractPageFiles.length ? "" : `<div class="splice-empty">暂无文件</div>`}
				</div>
			</div>`;
			const extractPageMap = new Map(state.extractPageFiles.map(f => [f.id, f]));
			const updateExtractPageEstimate = f => {
				const cell = panelBody.querySelector(`[data-ep-est="${CSS.escape(f.id)}"]`);
				if (cell) cell.textContent = `${parseMergeRangeIndices(f.range, f.pages).length}张${state.extractPageFormat.toUpperCase()}`;
			};
			const extractTbody = panelBody.querySelector(".splice-table-extract tbody");
			if (extractTbody) {
				const onRangeSync = e => {
					const inp = e.target;
					if (!inp.dataset.epRange) return;
					const f = extractPageMap.get(inp.dataset.epRange);
					if (!f) return;
					f.range = inp.value.trim();
					updateExtractPageEstimate(f);
				};
				extractTbody.addEventListener("input", onRangeSync);
				extractTbody.addEventListener("change", onRangeSync);
				extractTbody.addEventListener("click", e => {
					const btn = e.target.closest("[data-ep-rm]");
					if (!btn) return;
					const [removed] = state.extractPageFiles.splice(Number(btn.dataset.epRm), 1);
					if (removed) releaseFiles([removed.file]);
					render();
				});
			}
			panelOptions.innerHTML = `
			<div class="splice-options-grid">
				<div class="splice-opt"><label>格式</label><select id="coPFmt"><option value="png"${state.extractPageFormat === "png" ? " selected" : ""}>PNG</option><option value="jpg"${state.extractPageFormat === "jpg" ? " selected" : ""}>JPG</option><option value="bmp"${state.extractPageFormat === "bmp" ? " selected" : ""}>BMP</option><option value="tiff"${state.extractPageFormat === "tiff" ? " selected" : ""}>TIFF</option><option value="jb2"${state.extractPageFormat === "jb2" ? " selected" : ""}>JB2</option><option value="jp2"${state.extractPageFormat === "jp2" ? " selected" : ""}>JP2</option><option value="jxl"${state.extractPageFormat === "jxl" ? " selected" : ""}>JXL</option><option value="jxr"${state.extractPageFormat === "jxr" ? " selected" : ""}>JXR</option><option value="svg"${state.extractPageFormat === "svg" ? " selected" : ""}>SVG</option></select></div>
				<div class="splice-opt"><label>精度</label><select id="coPDPI"><option value="96"${state.extractPageDPI === 96 ? " selected" : ""}>96 DPI</option><option value="150"${state.extractPageDPI === 150 ? " selected" : ""}>150 DPI</option><option value="300"${state.extractPageDPI === 300 ? " selected" : ""}>300 DPI</option><option value="600"${state.extractPageDPI === 600 ? " selected" : ""}>600 DPI</option></select></div>
				<div class="splice-opt"><label>色彩</label><select id="coPCol"><option value="color"${state.extractPageColor === "color" ? " selected" : ""}>原色</option><option value="gray"${state.extractPageColor === "gray" ? " selected" : ""}>灰度</option><option value="mono"${state.extractPageColor === "mono" ? " selected" : ""}>黑白</option><option value="alpha"${state.extractPageColor === "alpha" ? " selected" : ""}>透明</option></select></div>
				<div class="splice-opt"><label>输出</label><select id="coPOut"><option value="directory"${state.extractPageOutput === "directory" ? " selected" : ""}${canDir ? "" : " disabled"}>目录</option><option value="archive"${state.extractPageOutput === "archive" ? " selected" : ""}>打包</option></select></div>
			</div>`;
			panelOptions.querySelector("#coPFmt").onchange = e => {
				state.extractPageFormat = e.target.value;
				syncExtractPageOptionControls();
				const nextFmt = state.extractPageFormat.toUpperCase();
				panelBody.querySelectorAll("[data-ep-est]").forEach(cell => {
					const f = extractPageMap.get(cell.dataset.epEst);
					if (f) cell.textContent = `${parseMergeRangeIndices(f.range, f.pages).length}张${nextFmt}`;
				});
			};
			panelOptions.querySelector("#coPDPI").onchange = e => { state.extractPageDPI = Number(e.target.value) || 300; };
			panelOptions.querySelector("#coPCol").onchange = e => { state.extractPageColor = e.target.value; };
			panelOptions.querySelector("#coPOut").onchange = e => { state.extractPageOutput = e.target.value; };
			syncExtractPageOptionControls();
		}
		panelBody.querySelectorAll("#ceSubSeg button").forEach(b => b.onclick = () => {
			state.extractSubMode = b.dataset.sub;
			setStatus("");
			render();
		});
		const canClear = state.extractSubMode === "embedded" ? Boolean(state.extractSource) : state.extractPageFiles.length > 0;
		footLeft.innerHTML = `<button type="button" class="button splice-aux" id="cfAdd">添加</button><button type="button" class="button splice-aux" id="cfCur"${hasCurrentDoc ? "" : " disabled"}>当前</button><button type="button" class="button splice-aux" id="cfClr"${canClear ? "" : " disabled"}>清空</button>`;
		footLeft.querySelector("#cfAdd").onclick = () => void pickFiles("extract", state.extractSubMode === "pages", state.extractSubMode === "embedded");
		footLeft.querySelector("#cfCur").onclick = () => void importCurrentDocument();
		footLeft.querySelector("#cfClr").onclick = () => {
			if (state.extractSubMode === "embedded") {
				const oldFile = state.extractSource?.file;
				extractScanSeq++;
				revokeAssetURLs();
				state.extractSource = null;
				state.extractAssets = [];
				releaseFiles([oldFile]);
				setStatus("");
				render();
			} else {
				const oldFiles = state.extractPageFiles.map(f => f.file);
				state.extractPageFiles = [];
				releaseFiles(oldFiles);
				setStatus("");
				render();
			}
		};
	}

	fileInput.accept = SPLICE_ACCEPT;
	fileInput.addEventListener("change", () => {
		const files = Array.from(fileInput.files || []);
		fileInput.value = "";
		if (files.length) void addFilesForMode(files, activePickTarget);
	});

	panel.addEventListener("dragover", e => {
		if (!e.dataTransfer?.types?.includes("Files")) return;
		e.preventDefault();
		if (!nativeHost) e.stopPropagation();
		e.dataTransfer.dropEffect = state.running ? "none" : "copy";
	});
	panel.addEventListener("drop", e => {
		if (!e.dataTransfer?.files?.length) return;
		e.preventDefault();
		if (nativeHost) return;
		e.stopPropagation();
		if (state.running) return;
		const accepted = acceptDroppedFiles(e.dataTransfer.files);
		if (accepted.length) void addFilesForMode(accepted, state.mode);
	});

	modeTabs.querySelectorAll("[data-mode]").forEach(btn => {
		btn.addEventListener("click", () => {
			if (state.running || state.mode === btn.dataset.mode) return;
			cancelThumbRequests();
			state.mode = btn.dataset.mode;
			setStatus("");
			render();
		});
	});
	viewSeg.querySelectorAll("[data-view]").forEach(btn => {
		btn.addEventListener("click", () => {
			if (state.running) return;
			cancelThumbRequests();
			if (state.mode === "merge") state.mergeView = btn.dataset.view;
			else if (state.mode === "split") state.splitView = btn.dataset.view;
			render();
		});
	});
	closeBtn.addEventListener("click", () => panel.close());
	panel.addEventListener("close", () => {
		cancelThumbRequests();
		clearMergePassword();
		if (thumbObserver) {
			thumbObserver.disconnect();
			thumbObserver = null;
		}
		scheduleWorkerIdleReclaim();
	});
	runBtn.addEventListener("click", () => void runActiveMode());

	window.addEventListener("pagehide", () => {
		clearWorkerIdleTimer();
		destroyVirtualGrid();
		if (thumbObserver) {
			thumbObserver.disconnect();
			thumbObserver = null;
		}
		revokeAssetURLs();
		revokeThumbURLs();
		if (workerSlot) try { workerSlot.worker.terminate(); } catch {}
	});

	return {
		open() {
			clearWorkerIdleTimer();
			deps.detachOther?.();
			if (!rendered) render();
			else {
				syncCurrentDoc();
				syncRunningUI();
				if (state.mode === "stitch") drawStitchPreview();
				else if (state.mode === "split" && state.splitMode === "tile") drawTileSplitPreview();
				scheduleVisibleThumbs();
			}
			if (!panel.open) panel.showModal();
			if (activeVirtualGrid) activeVirtualGrid.refresh(true);
		},
		callTool,
		isRunning: () => state.running,
		cancel: cancelRunningTask,
		syncCurrentDoc,
		nativeFiles: collectNativeFiles,
		acceptDroppedFiles,
		addFiles: files => addFilesForMode(files, state.mode),
	};
}
