import { nativeHost, createEngineWorker, directoryPicker } from "./ofdgo_host.js";

const SPLICE_DOC_ACCEPT = ".ofd,.pdf,.xps,.oxps,.docx,.xlsx,.pptx";
const SPLICE_ACCEPT = ".ofd,.pdf,.xps,.oxps,.docx,.xlsx,.pptx,.png,.jpg,.jpeg,.bmp,.gif,.tif,.tiff,.webp,.jxl,.jxr,.wdp,.hdp,.jp2,.j2k,.jb2,.svg";
const SPLICE_DOC_EXT_RE = /\.(ofd|pdf|xps|oxps|docx|xlsx|pptx|docm|dotx|dotm|xlsm|xltx|xltm|pptm|potx|potm|ppsx|ppsm)$/i;
const SPLICE_IMG_EXT_RE = /\.(png|jpe?g|bmp|gif|webp|tiff?|jxl|jxr|wdp|hdp|jp2|j2k|jpx|j2c|jb2|jbig2|gbig2|svg)$/i;
const SPLICE_DOC_FORMATS = new Set(["ofd", "pdf", "xps", "oxps"]);
const SPLICE_PWD_FORMATS = new Set(["ofd", "pdf"]);
const SPLICE_LOSSLESS_ONLY_FORMATS = new Set(["png", "bmp", "tiff", "jb2"]);
const SPLICE_NO_ALPHA_FORMATS = new Set(["jpg", "bmp", "jb2"]);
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
		"image/bmp": [".bmp"],
		"image/gif": [".gif"],
		"image/tiff": [".tif", ".tiff"],
		"image/webp": [".webp"],
		"image/jxl": [".jxl"],
		"image/vnd.ms-photo": [".jxr", ".wdp", ".hdp"],
		"image/jp2": [".jp2", ".j2k"],
		"image/jbig2": [".jb2"],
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
		splitOpts: { format: "same", compression: 0, naming: "{名称}_{序号}", output: nativeHost || window.showDirectoryPicker ? "directory" : "archive" },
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
	let workerSeq = 0;
	const activeRequests = new Map();
	let activePickTarget = "merge";
	let loadingFiles = false;
	let splitPlanSeq = 0;
	let extractScanSeq = 0;
	let assetObjectURLs = [];
	let rendered = false;
	let hasCurrentDoc = Boolean(deps.hasCurrentDocument?.());
	const splitRowObserver = typeof ResizeObserver === "function" ? new ResizeObserver(entries => {
		for (const entry of entries) syncSplitRowEnds(entry.target);
	}) : null;

	function syncSplitRowEnds(strip) {
		if (!strip) return;
		const items = strip.children;
		for (let i = 0; i < items.length; i++) {
			const next = items[i + 1];
			const rowEnd = Boolean(next && next.offsetTop > items[i].offsetTop);
			if (rowEnd) items[i].dataset.rowEnd = "true";
			else delete items[i].dataset.rowEnd;
		}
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

	function ensureWorker() {
		if (workerSlot && !workerSlot.error) return Promise.resolve(workerSlot);
		if (workerPromise) return workerPromise;
		workerPromise = new Promise((resolve, reject) => {
			const worker = createEngineWorker({ batch: true });
			const slot = { worker, error: null, ready: false };
			workerSlot = slot;
			const fail = err => {
				slot.error = err;
				if (workerSlot === slot) workerSlot = null;
				workerPromise = null;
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
					resolve(slot);
					return;
				}
				if (data.type === "exit") {
					fail(new Error(data.error || "拼拆引擎退出"));
					return;
				}
				const req = activeRequests.get(data.id);
				if (!req) return;
				activeRequests.delete(data.id);
				req.cleanup?.();
				if (data.ok) req.resolve(data.data);
				else req.reject(Object.assign(new Error(data.error || "处理失败"), { canceled: Boolean(data.canceled), name: data.canceled ? "AbortError" : "Error" }));
			};
		});
		return workerPromise;
	}

	async function callTool(name, args, options = null) {
		const signal = options?.signal || null;
		if (signal?.aborted) throw Object.assign(new Error("已取消"), { canceled: true, name: "AbortError" });
		const slot = await ensureWorker();
		if (signal?.aborted) throw Object.assign(new Error("已取消"), { canceled: true, name: "AbortError" });
		const id = ++workerSeq;
		const isTask = Boolean(options?.task);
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
			activeRequests.set(id, { slot, resolve, reject, task: isTask, cleanup });
			try {
				slot.worker.postMessage({ id, name, args });
			} catch (err) {
				activeRequests.delete(id);
				cleanup?.();
				reject(err);
			}
		});
	}

	function cancelRunningTask() {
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
			return;
		}
		state.running = next;
		if (!next) state.canceled = false;
		deps.onRunningChange?.(next);
		syncRunningUI();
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
			const count = Math.max(1, f.pages || 1);
			for (let i = 0; i < count; i++) {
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
			if (state.mergePadEven && count % 2 === 1) {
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

	async function probeSourceFile(file) {
		const info = await callTool("ofdgoToolProbe", [file, {}]);
		return {
			id: `f_${Date.now()}_${Math.random().toString(36).slice(2, 7)}`,
			file,
			name: file.name || "未命名.ofd",
			format: String(info.format || ""),
			pages: Math.max(1, Number(info.pages) || 1),
			range: "",
			rotate: 0,
		};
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
			const res = await callTool("ofdgoToolThumb", [source.file, pageIndex, { maxSide: 160 }]);
			if (!isThumbSourceAlive(source.id)) return "";
			if (res?.bytes?.byteLength) {
				const url = URL.createObjectURL(new Blob([res.bytes], { type: res.mime || "image/png" }));
				thumbCache.set(key, url);
				const imgEl = panelBody?.querySelector(`img[data-thumb-key="${CSS.escape(key)}"]`);
				if (imgEl) {
					imgEl.src = url;
					imgEl.hidden = false;
				}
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
		const consumed = new Set();
		try {
			for (const file of list) {
				probed.push(await probeSourceFile(file));
			}
			if (state.running) throw new Error("任务运行中");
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
				await refreshSplitPlans();
			} else if (targetMode === "stitch") {
				for (const item of probed) {
					state.stitchItems.push({
						id: item.id,
						file: item.file,
						name: item.name,
						format: item.format,
						pages: item.pages,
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
					await refreshExtractAssets();
				} else {
					for (const item of probed) {
						state.extractPageFiles.push(item);
						consumed.add(item.file);
					}
				}
			}
			if (!state.running && state.mode === targetMode) setStatus("");
			render();
		} catch (err) {
			releaseFiles(list.filter(f => !consumed.has(f)));
			if (!state.running) setStatus(err?.message || "读取失败");
		} finally {
			loadingFiles = false;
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
			setStatus(err?.message || "导入失败");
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
				if (err?.name !== "AbortError") setStatus(err?.message || "选择失败");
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
			compression: SPLICE_LOSSLESS_ONLY_FORMATS.has(state.splitOpts.format) ? { mode: 0 } : (COMPRESSION_PRESETS[Number(state.splitOpts.compression) || 0] || { mode: 0 }),
			archive: state.splitOpts.output === "archive",
			...extra,
		};
	}

	async function refreshSplitPlans() {
		const seq = ++splitPlanSeq;
		const src = activeSplitSource();
		if (!src) {
			state.splitPlans = [];
			if (state.mode === "split") render();
			return;
		}
		try {
			const res = await callTool("ofdgoToolSplit", [src.file, buildSplitPayload(src, { planOnly: true })]);
			if (seq !== splitPlanSeq) return;
			state.splitPlans = Array.isArray(res?.plans) ? res.plans : [];
			if (state.mode === "split") render();
		} catch (err) {
			if (seq === splitPlanSeq && state.mode === "split") setStatus(err?.message || "预算失败");
		}
	}

	async function refreshExtractAssets() {
		const seq = ++extractScanSeq;
		const src = state.extractSource;
		revokeAssetURLs();
		if (!src) {
			state.extractAssets = [];
			if (state.mode === "extract" && state.extractSubMode === "embedded") render();
			return;
		}
		if (state.mode === "extract" && state.extractSubMode === "embedded") setStatus("正在扫描");
		try {
			const res = await callTool("ofdgoToolExtract", [src.file, {
				inspectOnly: true,
				inputFormat: src.format,
				deduplicate: state.extractDedup,
				minPx: Number(state.extractMinPx) || 0,
			}]);
			if (seq !== extractScanSeq) return;
			const list = Array.isArray(res?.images) ? res.images : [];
			state.extractAssets = list.map(item => {
				let thumbUrl = "";
				if (item.thumb?.byteLength) {
					thumbUrl = URL.createObjectURL(new Blob([item.thumb], { type: "image/png" }));
					assetObjectURLs.push(thumbUrl);
				}
				return { ...item, thumbUrl, selected: true };
			});
			if (state.mode === "extract" && state.extractSubMode === "embedded") {
				setStatus("");
				render();
			}
		} catch (err) {
			if (seq !== extractScanSeq) return;
			state.extractAssets = [];
			if (state.mode === "extract" && state.extractSubMode === "embedded") {
				setStatus(err?.message || "扫描失败");
				render();
			}
		}
	}

	async function writeFilesToDirHandle(dir, files) {
		if (!dir) return false;
		const used = new Set();
		for (const f of files) {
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
				} catch (err) {
					await writer.abort?.().catch(() => {});
					throw err;
				}
			} finally {
				releaseFiles([handle]);
			}
		}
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
				setStatus(err?.message || "目录不可用");
				return;
			}
		}
		setRunning(true);
		setStatus("正在处理");
		try {
			if (state.mode === "merge") {
				const fileIndexById = new Map(state.mergeFiles.map((f, idx) => [f.id, idx]));
				const items = state.mergeFiles.map(f => ({
					name: f.name,
					input: f.file,
					inputFormat: f.format,
					pageRange: f.range.trim(),
					rotate: f.rotate || 0,
				}));
				const fmt = state.mergeOpts.format;
				const isDoc = SPLICE_DOC_FORMATS.has(fmt);
				const canPwd = SPLICE_PWD_FORMATS.has(fmt);
				const usePlan = state.mergePagesEdited;
				const pagePlan = usePlan ? state.mergePages.map(p => p.blank ? { blank: true } : {
					itemIndex: fileIndexById.get(p.fileId) ?? 0,
					pageIndex: p.pageIndex,
					rotate: p.rotate || 0,
				}) : [];
				const res = await callTool("ofdgoToolMerge", [items, {
					format: fmt,
					compression: SPLICE_LOSSLESS_ONLY_FORMATS.has(fmt) ? { mode: 0 } : (COMPRESSION_PRESETS[Number(state.mergeOpts.compression) || 0] || { mode: 0 }),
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
					outputPassword: canPwd ? (state.mergeOpts.password || "") : "",
					padEvenPages: state.mergePadEven && !usePlan,
					continuousPageNumbers: state.mergePageNum,
					pagePlan,
					allowDecrypted: true,
				}], { task: true });
				const outName = `${stripExt(state.mergeFiles[0]?.name || "合并文档")}_合并.${res.extension}`;
				const doneText = res.documents > 1 ? `完成 · ${res.documents}卷 · ${res.pages}页` : `完成 · ${res.pages}页`;
				if (state.mergeOpts.output === "open" && deps.openBytesInTab && SPLICE_DOC_FORMATS.has(res.format)) {
					setStatus(doneText);
					deps.closePanelAll?.();
					await deps.openBytesInTab(res.bytes, res.mime, outName);
				} else {
					await deps.downloadBytes(res.bytes, res.mime, outName);
					setStatus(doneText);
				}
			} else if (state.mode === "split") {
				const sources = state.splitSources.slice();
				const allFiles = [];
				let totalCount = 0;
				const useArchive = state.splitOpts.output === "archive";
				for (let i = 0; i < sources.length; i++) {
					if (state.canceled) throw Object.assign(new Error("已取消"), { canceled: true, name: "AbortError" });
					const src = sources[i];
					const res = await callTool("ofdgoToolSplit", [src.file, buildSplitPayload(src, { archive: useArchive })], { task: true });
					if (useArchive && res.bytes) {
						await deps.downloadBytes(res.bytes, "application/zip", `${stripExt(src.name)}_拆分.zip`);
						totalCount += Number(res.count) || 0;
					} else if (Array.isArray(res.files)) {
						for (const f of res.files) allFiles.push(f);
					}
				}
				if (useArchive) {
					setStatus(`完成 · ${totalCount}份`);
				} else if (allFiles.length) {
					if (targetDir) {
						await writeFilesToDirHandle(targetDir, allFiles);
					} else {
						for (const f of allFiles) await deps.downloadBytes(f.bytes, f.mime, `${f.name}.${f.extension}`);
					}
					setStatus(`完成 · ${allFiles.length}份`);
				}
			} else if (state.mode === "stitch") {
				const items = state.stitchItems.map(it => ({
					name: it.name,
					input: it.file,
					inputFormat: it.format,
					rotate: it.rotate || 0,
				}));
				const res = await callTool("ofdgoToolStitch", [items, {
					name: stripExt(state.stitchItems[0]?.name || "拼图"),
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
					paging: state.stitchPaging,
					dpi: Number(state.stitchDPI) || 300,
					paper: {
						preset: state.stitchPaper,
						direction: state.stitchPaperDir,
						width: Number(state.stitchPaperW) || 210,
						height: Number(state.stitchPaperH) || 297,
					},
				}], { task: true });
				const outName = `${stripExt(state.stitchItems[0]?.name || "拼图")}_拼图.${res.extension}`;
				await deps.downloadBytes(res.bytes, res.mime, outName);
				setStatus(`完成 · ${res.pages}页`);
			} else {
				if (state.extractSubMode === "embedded") {
					const src = state.extractSource;
					const selectedIds = state.extractAssets.filter(a => a.selected).map(a => a.id);
					if (!src || !selectedIds.length) return;
					const useArchive = state.extractEmbedOutput === "archive";
					const res = await callTool("ofdgoToolExtract", [src.file, {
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
					}], { task: true });
					const count = Number(res.count) || 0;
					if (!count) {
						setStatus("无匹配图片");
					} else if (useArchive && res.bytes) {
						await deps.downloadBytes(res.bytes, "application/zip", `${stripExt(src.name)}_原图.zip`);
						setStatus(`完成 · ${count}张`);
					} else if (Array.isArray(res.files) && res.files.length) {
						if (targetDir) await writeFilesToDirHandle(targetDir, res.files);
						else for (const f of res.files) await deps.downloadBytes(f.bytes, f.mime, `${f.name}.${f.extension}`);
						setStatus(`完成 · ${count}张`);
					}
				} else {
					const sources = state.extractPageFiles.slice();
					const filesOut = [];
					let totalCount = 0;
					const useArchive = state.extractPageOutput === "archive";
					const fmt = state.extractPageFormat;
					const colorMode = fmt === "jb2" ? "mono" : (SPLICE_NO_ALPHA_FORMATS.has(fmt) && state.extractPageColor === "alpha" ? "color" : state.extractPageColor);
					for (const src of sources) {
						if (state.canceled) throw Object.assign(new Error("已取消"), { canceled: true, name: "AbortError" });
						const res = await callTool("ofdgoToolExtract", [src.file, {
							mode: "pages",
							name: src.name,
							inputFormat: src.format,
							format: fmt,
							pageRange: src.range.trim(),
							dpi: Number(state.extractPageDPI) || 300,
							colorMode,
							archive: useArchive,
						}], { task: true });
						if (useArchive && res.bytes) {
							await deps.downloadBytes(res.bytes, "application/zip", `${stripExt(src.name)}_出图.zip`);
							totalCount += Number(res.count) || 0;
						} else if (Array.isArray(res.files)) {
							for (const f of res.files) filesOut.push(f);
						}
					}
					if (useArchive) {
						setStatus(`完成 · ${totalCount}张`);
					} else if (filesOut.length) {
						if (targetDir) await writeFilesToDirHandle(targetDir, filesOut);
						else for (const f of filesOut) await deps.downloadBytes(f.bytes, f.mime, `${f.name}.${f.extension}`);
						setStatus(`完成 · ${filesOut.length}张`);
					}
				}
			}
		} catch (err) {
			setStatus(err?.canceled || err?.name === "AbortError" ? "已取消" : (err?.message || "处理失败"));
		} finally {
			if (targetDir) releaseFiles([targetDir]);
			setRunning(false);
		}
	}

	function syncMergeOptionControls() {
		const fmt = state.mergeOpts.format;
		const isDoc = SPLICE_DOC_FORMATS.has(fmt);
		const isOFD = fmt === "ofd";
		const canPwd = SPLICE_PWD_FORMATS.has(fmt);
		const compEl = panelOptions.querySelector("#coMComp");
		const structEl = panelOptions.querySelector("#coMStruct");
		const outEl = panelOptions.querySelector("#coMOut");
		const fontEl = panelOptions.querySelector("#coMFont");
		const outlineEl = panelOptions.querySelector("#coMOutline");
		const pwdEl = panelOptions.querySelector("#coMPwd");
		if (compEl) compEl.disabled = SPLICE_LOSSLESS_ONLY_FORMATS.has(fmt);
		if (structEl) structEl.disabled = !isOFD;
		if (fontEl) fontEl.disabled = !isOFD;
		if (outlineEl) outlineEl.disabled = !isDoc;
		if (pwdEl) {
			pwdEl.disabled = !canPwd;
			if (!canPwd && pwdEl.value) {
				pwdEl.value = "";
				state.mergeOpts.password = "";
			}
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
		if (!compEl) return;
		const effFmt = state.splitOpts.format === "same" ? (activeSplitSource()?.format || "") : state.splitOpts.format;
		compEl.disabled = SPLICE_LOSSLESS_ONLY_FORMATS.has(effFmt);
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
		splitRowObserver?.disconnect();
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
			panelBody.querySelectorAll("[data-m-range]").forEach(inp => inp.onchange = () => {
				const f = state.mergeFiles.find(x => x.id === inp.dataset.mRange);
				if (f) f.range = inp.value.trim();
			});
			panelBody.querySelectorAll("[data-m-rot]").forEach(sel => sel.onchange = () => {
				const f = state.mergeFiles.find(x => x.id === sel.dataset.mRot);
				if (f) { f.rotate = Number(sel.value) || 0; rebuildMergePagesFromFiles(); render(); }
			});
			panelBody.querySelectorAll("[data-m-up]").forEach(b => b.onclick = () => {
				const i = Number(b.dataset.mUp);
				if (i > 0) { [state.mergeFiles[i - 1], state.mergeFiles[i]] = [state.mergeFiles[i], state.mergeFiles[i - 1]]; rebuildMergePagesFromFiles(); render(); }
			});
			panelBody.querySelectorAll("[data-m-dn]").forEach(b => b.onclick = () => {
				const i = Number(b.dataset.mDn);
				if (i < state.mergeFiles.length - 1) { [state.mergeFiles[i + 1], state.mergeFiles[i]] = [state.mergeFiles[i], state.mergeFiles[i + 1]]; rebuildMergePagesFromFiles(); render(); }
			});
			panelBody.querySelectorAll("[data-m-rm]").forEach(b => b.onclick = () => {
				const [removed] = state.mergeFiles.splice(Number(b.dataset.mRm), 1);
				if (removed) {
					revokeThumbsForFile(removed.id);
					releaseFiles([removed.file]);
				}
				rebuildMergePagesFromFiles();
				render();
			});
		} else {
			const hasPages = state.mergePages.length > 0;
			const hasSelected = state.selectedMergePages.size > 0;
			const filtered = state.mergeFilterFile === "all" ? state.mergePages : state.mergePages.filter(p => p.fileId === state.mergeFilterFile);
			panelBody.innerHTML = `
			<div class="splice-surface">
				<div class="splice-subbar">
					<div class="splice-eq-4">
						<button type="button" class="button splice-mini" id="cmpAll"${hasPages ? "" : " disabled"}>全选</button>
						<button type="button" class="button splice-mini" id="cmpOdd"${hasPages ? "" : " disabled"}>奇页</button>
						<button type="button" class="button splice-mini" id="cmpEven"${hasPages ? "" : " disabled"}>偶页</button>
						<button type="button" class="button splice-mini" id="cmpInv"${hasPages ? "" : " disabled"}>反选</button>
					</div>
					<span class="splice-sep"></span>
					<div class="splice-eq-4">
						<button type="button" class="button splice-mini" id="cmpRotL"${hasPages ? "" : " disabled"}>左转</button>
						<button type="button" class="button splice-mini" id="cmpRotR"${hasPages ? "" : " disabled"}>右转</button>
						<button type="button" class="button splice-mini" id="cmpBlank"${hasPages ? "" : " disabled"}>空页</button>
						<button type="button" class="button splice-mini" id="cmpDel"${hasSelected ? "" : " disabled"}>删除</button>
					</div>
					${state.mergeFiles.length > 1 ? `<div class="splice-chips">
						<button type="button" class="splice-chip" data-selected="${state.mergeFilterFile === "all"}" data-filter="all">全部</button>
						${state.mergeFiles.map(f => `<button type="button" class="splice-chip" data-selected="${state.mergeFilterFile === f.id}" data-filter="${f.id}"><span class="splice-dot" style="background:${f.color}"></span>${escapeHTML(extUpper(f.name, f.format))}</button>`).join("")}
					</div>` : ""}
				</div>
				<div class="splice-grid-scroll">
					${filtered.length ? `<div class="splice-page-grid">${filtered.map(p => {
						const key = p.blank ? "" : `${p.fileId}:${p.pageIndex}`;
						return `<div class="splice-page-card" data-selected="${state.selectedMergePages.has(p.uid)}" draggable="true" data-uid="${p.uid}">
							<div class="splice-stripe" style="background:${p.color}"></div>
							<div class="splice-thumb-box${p.blank ? " blank" : ""}" style="transform:rotate(${p.rotate}deg)">
								${p.blank ? `<span>${escapeHTML(p.fmt)}</span>` : `<img data-thumb-key="${escapeHTML(key)}" alt="" hidden><span class="splice-thumb-ph">P${p.pageIndex + 1}</span>`}
							</div>
							<div class="splice-card-meta"><span>#${pad2(state.mergePages.indexOf(p) + 1)}</span><span>${p.blank ? escapeHTML(p.fmt) : `${escapeHTML(p.fmt)}·${p.pageIndex + 1}`}${p.rotate ? ` ${p.rotate}°` : ""}</span></div>
						</div>`;
					}).join("")}</div>` : `<div class="splice-empty">暂无页面</div>`}
				</div>
			</div>`;
			let dragUid = "";
			panelBody.querySelectorAll(".splice-page-card").forEach(card => {
				card.onclick = () => {
					const uid = card.dataset.uid;
					if (state.selectedMergePages.has(uid)) state.selectedMergePages.delete(uid);
					else state.selectedMergePages.add(uid);
					render();
				};
				card.ondragstart = () => { dragUid = card.dataset.uid; };
				card.ondragover = e => { e.preventDefault(); card.classList.add("drag-over"); };
				card.ondragleave = () => card.classList.remove("drag-over");
				card.ondrop = e => {
					e.preventDefault();
					card.classList.remove("drag-over");
					const target = card.dataset.uid;
					if (!dragUid || dragUid === target) return;
					const from = state.mergePages.findIndex(x => x.uid === dragUid);
					const to = state.mergePages.findIndex(x => x.uid === target);
					if (from >= 0 && to >= 0) {
						const [moved] = state.mergePages.splice(from, 1);
						state.mergePages.splice(to, 0, moved);
						state.mergePagesEdited = true;
						render();
					}
				};
			});
			panelBody.querySelectorAll("[data-filter]").forEach(b => b.onclick = () => { state.mergeFilterFile = b.dataset.filter; render(); });
			panelBody.querySelector("#cmpAll").onclick = () => { state.mergePages.forEach(p => state.selectedMergePages.add(p.uid)); render(); };
			panelBody.querySelector("#cmpOdd").onclick = () => { state.selectedMergePages.clear(); state.mergePages.forEach((p, i) => { if (i % 2 === 0) state.selectedMergePages.add(p.uid); }); render(); };
			panelBody.querySelector("#cmpEven").onclick = () => { state.selectedMergePages.clear(); state.mergePages.forEach((p, i) => { if (i % 2 === 1) state.selectedMergePages.add(p.uid); }); render(); };
			panelBody.querySelector("#cmpInv").onclick = () => { state.mergePages.forEach(p => { if (state.selectedMergePages.has(p.uid)) state.selectedMergePages.delete(p.uid); else state.selectedMergePages.add(p.uid); }); render(); };
			const rotateSel = delta => {
				const targets = state.selectedMergePages.size ? state.mergePages.filter(p => state.selectedMergePages.has(p.uid)) : state.mergePages;
				targets.forEach(p => { p.rotate = (p.rotate + delta + 360) % 360; });
				state.mergePagesEdited = true;
				render();
			};
			panelBody.querySelector("#cmpRotL").onclick = () => rotateSel(-90);
			panelBody.querySelector("#cmpRotR").onclick = () => rotateSel(90);
			panelBody.querySelector("#cmpBlank").onclick = () => {
				const idx = state.selectedMergePages.size ? state.mergePages.findIndex(p => state.selectedMergePages.has(p.uid)) + 1 : state.mergePages.length;
				state.mergePages.splice(idx, 0, { uid: `blank_${Date.now()}`, fileId: "blank", fmt: "空白", pageIndex: -1, rotate: 0, color: "#8e969e", blank: true });
				state.mergePagesEdited = true;
				render();
			};
			panelBody.querySelector("#cmpDel").onclick = () => {
				if (!state.selectedMergePages.size) return;
				state.mergePages = state.mergePages.filter(p => !state.selectedMergePages.has(p.uid));
				state.selectedMergePages.clear();
				state.mergePagesEdited = true;
				render();
			};
			scheduleVisibleThumbs();
		}

		const mp = state.mergeOpts.paper;
		const showPaper = mp !== "keep";
		const customPaper = mp === "custom";
		panelOptions.innerHTML = `
		<div class="splice-options-grid">
			<div class="splice-opt"><label>格式</label><select id="coMFmt"><option value="ofd"${state.mergeOpts.format === "ofd" ? " selected" : ""}>OFD</option><option value="pdf"${state.mergeOpts.format === "pdf" ? " selected" : ""}>PDF</option><option value="xps"${state.mergeOpts.format === "xps" ? " selected" : ""}>XPS</option><option value="oxps"${state.mergeOpts.format === "oxps" ? " selected" : ""}>OXPS</option><option value="tiff"${state.mergeOpts.format === "tiff" ? " selected" : ""}>TIFF</option><option value="jxr"${state.mergeOpts.format === "jxr" ? " selected" : ""}>JXR</option><option value="jb2"${state.mergeOpts.format === "jb2" ? " selected" : ""}>JB2</option></select></div>
			<div class="splice-opt"><label>压缩</label><select id="coMComp"><option value="0"${state.mergeOpts.compression === 0 ? " selected" : ""}>原始</option><option value="1"${state.mergeOpts.compression === 1 ? " selected" : ""}>无损</option><option value="2"${state.mergeOpts.compression === 2 ? " selected" : ""}>轻压</option><option value="3"${state.mergeOpts.compression === 3 ? " selected" : ""}>均衡</option><option value="4"${state.mergeOpts.compression === 4 ? " selected" : ""}>强压</option></select></div>
			<div class="splice-opt"><label>结构</label><select id="coMStruct"><option value="single"${state.mergeOpts.structure === "single" ? " selected" : ""}>单卷</option><option value="multi"${state.mergeOpts.structure === "multi" ? " selected" : ""}>多卷</option></select></div>
			<div class="splice-opt"><label>纸张</label><select id="coMPaper"><option value="keep"${mp === "keep" ? " selected" : ""}>原样</option><option value="a4"${mp === "a4" ? " selected" : ""}>A4</option><option value="a3"${mp === "a3" ? " selected" : ""}>A3</option><option value="a5"${mp === "a5" ? " selected" : ""}>A5</option><option value="custom"${mp === "custom" ? " selected" : ""}>自定</option></select></div>
			<div class="splice-opt"><label>输出</label><select id="coMOut"><option value="save"${state.mergeOpts.output === "save" ? " selected" : ""}>另存</option><option value="open"${state.mergeOpts.output === "open" ? " selected" : ""}>打开</option></select></div>
			<div class="splice-opt"><label>字体</label><select id="coMFont"><option value="0"${state.mergeOpts.fontMode === 0 ? " selected" : ""}>保持</option><option value="1"${state.mergeOpts.fontMode === 1 ? " selected" : ""}>内嵌</option><option value="2"${state.mergeOpts.fontMode === 2 ? " selected" : ""}>外部</option></select></div>
			<div class="splice-opt"><label>目录</label><select id="coMOutline"><option value="filename"${state.mergeOpts.outline === "filename" ? " selected" : ""}>生成</option><option value="keep"${state.mergeOpts.outline === "keep" ? " selected" : ""}>保留</option><option value="none"${state.mergeOpts.outline === "none" ? " selected" : ""}>关闭</option></select></div>
			<div class="splice-opt"><label>口令</label><input id="coMPwd" type="password" value="${escapeHTML(state.mergeOpts.password)}" autocomplete="new-password"></div>
			${showPaper ? `
			<div class="splice-opt"><label>方向</label><select id="coMPDir"><option value="auto"${state.mergeOpts.paperDir === "auto" ? " selected" : ""}>自动</option><option value="portrait"${state.mergeOpts.paperDir === "portrait" ? " selected" : ""}>竖向</option><option value="landscape"${state.mergeOpts.paperDir === "landscape" ? " selected" : ""}>横向</option></select></div>
			<div class="splice-opt"><label>边距</label><div class="form-unit"><input id="coMPMargin" type="number" min="0" step="any" value="${state.mergeOpts.paperMargin}"><span>mm</span></div></div>
			<div class="splice-opt"><label>宽度</label><div class="form-unit"><input id="coMPW" type="number" min="1" step="any" value="${state.mergeOpts.paperW}"${customPaper ? "" : " readonly"}><span>mm</span></div></div>
			<div class="splice-opt"><label>高度</label><div class="form-unit"><input id="coMPH" type="number" min="1" step="any" value="${state.mergeOpts.paperH}"${customPaper ? "" : " readonly"}><span>mm</span></div></div>` : ""}
		</div>`;
		panelOptions.querySelector("#coMFmt").onchange = e => { state.mergeOpts.format = e.target.value; syncMergeOptionControls(); };
		panelOptions.querySelector("#coMComp").onchange = e => { state.mergeOpts.compression = Number(e.target.value) || 0; };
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
			paramBox = `<label>每份</label><div class="form-unit"><input id="csStep" type="number" min="1" value="${state.splitStep}"><span>页</span></div>`;
		} else if (state.splitMode === "parts") {
			paramBox = `<label>份数</label><div class="form-unit"><input id="csParts" type="number" min="1" value="${state.splitPartsCount}"><span>份</span></div>`;
		} else if (state.splitMode === "size") {
			paramBox = `<label>上限</label><div class="form-unit"><input id="csMaxMB" type="number" min="0.1" step="any" value="${state.splitMaxMB}"><span>MB</span></div>`;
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

		const hasCuts = state.splitCuts.size > 0 || state.splitRangeText !== "";
		const planBar = plans.length ? `
		<div class="splice-plan-bar">
			<span class="splice-muted">预览</span>
			${plans.slice(0, 8).map((pl, idx) => `<span class="splice-plan-tag"><span class="splice-dot" style="background:${SOURCE_COLORS[idx % SOURCE_COLORS.length]}"></span>${escapeHTML(pl.title || `第${pad2(idx + 1)}份`)} · ${escapeHTML(pl.rangeText || "")}</span>`).join("")}
			${plans.length > 8 ? `<span class="splice-plan-tag">共${plans.length}份</span>` : ""}
			${hasCuts ? `<button type="button" class="button splice-mini" id="csResetCuts">重置</button>` : ""}
		</div>` : "";

		if (!src) {
			panelBody.innerHTML = `<div class="splice-surface">${subbar}<div class="splice-empty">暂无文件</div></div>`;
		} else if (state.splitView === "pages") {
			if (state.splitMode === "tile") {
				panelBody.innerHTML = `<div class="splice-surface">${subbar}<div class="splice-tile-stage"><canvas id="csTileCanvas" width="440" height="210"></canvas></div>${planBar}</div>`;
				drawTileSplitPreview();
			} else {
				const pageToGroup = new Map();
				const activeCuts = new Set();
				plans.forEach((pl, gi) => {
					const pages = Array.isArray(pl.pages) ? pl.pages : [];
					for (const p of pages) pageToGroup.set(p, gi);
					if (state.splitMode !== "parity" && pages.length && gi < plans.length - 1) {
						activeCuts.add(pages[pages.length - 1] + 1);
					}
				});
				const maxVisual = Math.min(src.pages, 200);
				const itemsHTML = [];
				for (let p = 0; p < maxVisual; p++) {
					const gi = pageToGroup.get(p) ?? 0;
					const col = SOURCE_COLORS[gi % SOURCE_COLORS.length];
					const cutAfter = activeCuts.has(p + 1);
					itemsHTML.push(`<div class="splice-split-item"><div class="splice-split-card"><div class="splice-group-pill" style="background:color-mix(in srgb,${col} 15%,transparent);color:${col}">${escapeHTML(plans[gi]?.title || `第${pad2(gi + 1)}份`)}</div><div class="splice-thumb-box"><img data-thumb-key="${escapeHTML(`${src.id}:${p}`)}" alt="" hidden><span class="splice-thumb-ph">P${p + 1}</span></div><span class="splice-num">第${pad2(p + 1)}页</span></div>${p + 1 < maxVisual ? `<div class="splice-cut-slot${cutAfter ? " active" : ""}" data-cut="${p + 1}"><span class="splice-cut-btn">✂</span></div>` : ""}</div>`);
				}
				panelBody.innerHTML = `<div class="splice-surface">${subbar}<div class="splice-grid-scroll"><div class="splice-split-strip">${itemsHTML.join("")}</div></div>${planBar}</div>`;
				const splitStrip = panelBody.querySelector(".splice-split-strip");
				if (splitStrip) {
					syncSplitRowEnds(splitStrip);
					splitRowObserver?.observe(splitStrip);
				}
				scheduleVisibleThumbs();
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
		if (srcPick) srcPick.onchange = () => { state.splitActiveIndex = Number(srcPick.value) || 0; state.splitCuts = new Set(); state.splitRangeText = ""; void refreshSplitPlans(); };
		const rmSrcBtn = panelBody.querySelector("#csRmSrc");
		if (rmSrcBtn) rmSrcBtn.onclick = () => {
			const [removed] = state.splitSources.splice(state.splitActiveIndex, 1);
			if (removed) {
				revokeThumbsForFile(removed.id);
				releaseFiles([removed.file]);
			}
			state.splitActiveIndex = Math.max(0, Math.min(state.splitActiveIndex, state.splitSources.length - 1));
			state.splitCuts = new Set();
			state.splitRangeText = "";
			setStatus("");
			void refreshSplitPlans();
		};
		const resetCutsBtn = panelBody.querySelector("#csResetCuts");
		if (resetCutsBtn) resetCutsBtn.onclick = () => {
			state.splitCuts = new Set();
			state.splitRangeText = "";
			setStatus("");
			void refreshSplitPlans();
		};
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
		const rangeEl = panelBody.querySelector("#csRange");
		if (rangeEl) rangeEl.onchange = () => {
			state.splitRangeText = rangeEl.value.trim().replace(/；+/g, ";").replace(/，+/g, ",");
			if (!src) return;
			const nextCuts = new Set();
			for (const seg of state.splitRangeText.split(";")) {
				const m = seg.trim().match(/(\d+)\s*$/);
				if (m) {
					const end = Number(m[1]);
					if (end >= 1 && end < src.pages) nextCuts.add(end);
				}
			}
			state.splitCuts = nextCuts;
			void refreshSplitPlans();
		};
		panelBody.querySelectorAll("[data-cut]").forEach(slot => slot.onclick = () => {
			if (state.splitMode === "parity") return;
			const pos = Number(slot.dataset.cut);
			const next = new Set();
			plans.forEach((pl, gi) => {
				const pages = Array.isArray(pl.pages) ? pl.pages : [];
				if (pages.length && gi < plans.length - 1) next.add(pages[pages.length - 1] + 1);
			});
			if (next.has(pos)) next.delete(pos);
			else next.add(pos);
			state.splitMode = "ranges";
			state.splitCuts = next;
			state.splitRangeText = src && next.size ? buildSplitRangeExprFromCuts(src.pages) : "";
			void refreshSplitPlans();
		});

		const canDir = Boolean(nativeHost || window.showDirectoryPicker);
		panelOptions.innerHTML = `
		<div class="splice-options-grid">
			<div class="splice-opt"><label>格式</label><select id="coSFmt"><option value="same"${state.splitOpts.format === "same" ? " selected" : ""}>原样</option><option value="ofd"${state.splitOpts.format === "ofd" ? " selected" : ""}>OFD</option><option value="pdf"${state.splitOpts.format === "pdf" ? " selected" : ""}>PDF</option><option value="xps"${state.splitOpts.format === "xps" ? " selected" : ""}>XPS</option><option value="oxps"${state.splitOpts.format === "oxps" ? " selected" : ""}>OXPS</option><option value="png"${state.splitOpts.format === "png" ? " selected" : ""}>PNG</option><option value="jpg"${state.splitOpts.format === "jpg" ? " selected" : ""}>JPG</option><option value="tiff"${state.splitOpts.format === "tiff" ? " selected" : ""}>TIFF</option><option value="bmp"${state.splitOpts.format === "bmp" ? " selected" : ""}>BMP</option><option value="jxl"${state.splitOpts.format === "jxl" ? " selected" : ""}>JXL</option><option value="jxr"${state.splitOpts.format === "jxr" ? " selected" : ""}>JXR</option><option value="jp2"${state.splitOpts.format === "jp2" ? " selected" : ""}>JP2</option><option value="jb2"${state.splitOpts.format === "jb2" ? " selected" : ""}>JB2</option></select></div>
			<div class="splice-opt"><label>压缩</label><select id="coSComp"><option value="0"${state.splitOpts.compression === 0 ? " selected" : ""}>原始</option><option value="1"${state.splitOpts.compression === 1 ? " selected" : ""}>无损</option><option value="2"${state.splitOpts.compression === 2 ? " selected" : ""}>轻压</option><option value="3"${state.splitOpts.compression === 3 ? " selected" : ""}>均衡</option><option value="4"${state.splitOpts.compression === 4 ? " selected" : ""}>强压</option></select></div>
			<div class="splice-opt"><label>命名</label><input id="coSName" type="text" value="${escapeHTML(state.splitOpts.naming)}"></div>
			<div class="splice-opt"><label>输出</label><select id="coSOut"><option value="directory"${state.splitOpts.output === "directory" ? " selected" : ""}${canDir ? "" : " disabled"}>目录</option><option value="archive"${state.splitOpts.output === "archive" ? " selected" : ""}>打包</option></select></div>
		</div>`;
		panelOptions.querySelector("#coSFmt").onchange = e => { state.splitOpts.format = e.target.value; syncSplitOptionControls(); };
		panelOptions.querySelector("#coSComp").onchange = e => { state.splitOpts.compression = Number(e.target.value) || 0; };
		panelOptions.querySelector("#coSName").onchange = e => { state.splitOpts.naming = e.target.value.trim() || "{名称}_{序号}"; void refreshSplitPlans(); };
		panelOptions.querySelector("#coSOut").onchange = e => { state.splitOpts.output = e.target.value; };
		syncSplitOptionControls();

		footLeft.innerHTML = `<button type="button" class="button splice-aux" id="cfAdd">添加</button><button type="button" class="button splice-aux" id="cfCur"${hasCurrentDoc ? "" : " disabled"}>当前</button><button type="button" class="button splice-aux" id="cfClr"${state.splitSources.length ? "" : " disabled"}>清空</button>`;
		footLeft.querySelector("#cfAdd").onclick = () => void pickFiles("split", true);
		footLeft.querySelector("#cfCur").onclick = () => void importCurrentDocument();
		footLeft.querySelector("#cfClr").onclick = () => {
			splitPlanSeq++;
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
		const cfg = map[state.splitTilePreset] || map["2x1"];
		const sx = Math.round((W - cfg.w) / 2), sy = Math.round((H - cfg.h) / 2);
		ctx.fillStyle = dark ? "#242a30" : "#ffffff";
		ctx.fillRect(sx, sy, cfg.w, cfg.h);
		ctx.strokeStyle = dark ? "#45505a" : "#b8c2ca";
		ctx.strokeRect(sx + 0.5, sy + 0.5, cfg.w - 1, cfg.h - 1);
		const cw = cfg.w / cfg.c, ch = cfg.h / cfg.r;
		let seq = 1;
		for (let r = 0; r < cfg.r; r++) {
			for (let c = 0; c < cfg.c; c++) {
				const x = sx + c * cw, y = sy + r * ch;
				ctx.fillStyle = seq % 2 === 1 ? (dark ? "rgba(45,180,156,0.16)" : "rgba(11,124,107,0.08)") : (dark ? "rgba(86,156,230,0.16)" : "rgba(45,108,180,0.08)");
				ctx.fillRect(x + 2, y + 2, cw - 4, ch - 4);
				ctx.fillStyle = dark ? "#e5eaee" : "#1f262a";
				ctx.font = "600 12px 'Segoe UI','Microsoft YaHei',sans-serif";
				ctx.textAlign = "center";
				ctx.textBaseline = "middle";
				ctx.fillText(`切块${pad2(seq++)}`, x + cw / 2, y + ch / 2);
			}
		}
		ctx.save();
		ctx.strokeStyle = dark ? "#2db49c" : "#0b7c6b";
		ctx.lineWidth = 1.5;
		ctx.setLineDash([5, 4]);
		for (let c = 1; c < cfg.c; c++) {
			const lx = sx + c * cw;
			ctx.beginPath(); ctx.moveTo(lx, sy - 4); ctx.lineTo(lx, sy + cfg.h + 4); ctx.stroke();
		}
		for (let r = 1; r < cfg.r; r++) {
			const ly = sy + r * ch;
			ctx.beginPath(); ctx.moveTo(sx - 4, ly); ctx.lineTo(sx + cfg.w + 4, ly); ctx.stroke();
		}
		ctx.restore();
	}

	function renderStitch() {
		const presets = state.stitchLayout === "grid"
			? `<button type="button" class="button splice-preset" data-selected="${state.stitchPreset === "1x2"}" data-spreset="1x2">证件</button><button type="button" class="button splice-preset" data-selected="${state.stitchPreset === "2x2"}" data-spreset="2x2">发票</button><button type="button" class="button splice-preset" data-selected="${state.stitchPreset === "2x3"}" data-spreset="2x3">六合</button><button type="button" class="button splice-preset" data-selected="${state.stitchPreset === "3x3"}" data-spreset="3x3">九宫</button>`
			: `<button type="button" class="button splice-preset" data-selected="${state.stitchLongPreset === "first"}" data-lpreset="first">首图</button><button type="button" class="button splice-preset" data-selected="${state.stitchLongPreset === "max"}" data-lpreset="max">最大</button><button type="button" class="button splice-preset" data-selected="${state.stitchLongPreset === "min"}" data-lpreset="min">最小</button><button type="button" class="button splice-preset" data-selected="${state.stitchLongPreset === "custom"}" data-lpreset="custom">指定</button>`;

		const params = state.stitchLayout === "grid"
			? `<div class="splice-opt"><label>列数</label><div class="form-unit"><input id="cstCols" type="number" min="1" max="12" value="${state.stitchCols}"><span>列</span></div></div>
			   <div class="splice-opt"><label>行数</label><div class="form-unit"><input id="cstRows" type="number" min="1" max="12" value="${state.stitchRows}"><span>行</span></div></div>
			   <div class="splice-opt"><label>间距</label><div class="form-unit"><input id="cstGap" type="number" min="0" value="${state.stitchGap}"><span>px</span></div></div>
			   <div class="splice-opt"><label>边距</label><div class="form-unit"><input id="cstMargin" type="number" min="0" value="${state.stitchMargin}"><span>px</span></div></div>
			   <div class="splice-opt"><label>底色</label><select id="cstBg"><option value="#ffffff"${state.stitchBg === "#ffffff" ? " selected" : ""}>纯白</option><option value="#f4f6f8"${state.stitchBg === "#f4f6f8" ? " selected" : ""}>浅灰</option><option value="transparent"${state.stitchBg === "transparent" ? " selected" : ""}>透明</option></select></div>
			   <div class="splice-opt"><label>裁线</label><select id="cstCut"><option value="none"${state.stitchCutMode === "none" ? " selected" : ""}>关闭</option><option value="dashed"${state.stitchCutMode === "dashed" ? " selected" : ""}>虚线</option><option value="border"${state.stitchCutMode === "border" ? " selected" : ""}>边框</option></select></div>`
			: `<div class="splice-opt"><label>${state.stitchLayout === "vertical" ? "定宽" : "定高"}</label><div class="form-unit"><input id="cstLongSz" type="number" min="100" value="${state.stitchLongSize}"${state.stitchLongPreset === "custom" ? "" : " disabled"}><span>px</span></div></div>
			   <div class="splice-opt"><label>分段</label><div class="form-unit"><input id="cstSegH" type="number" min="0" value="${state.stitchSegHeight}"><span>px</span></div></div>
			   <div class="splice-opt"><label>间距</label><div class="form-unit"><input id="cstGap" type="number" min="0" value="${state.stitchGap}"><span>px</span></div></div>
			   <div class="splice-opt"><label>边距</label><div class="form-unit"><input id="cstMargin" type="number" min="0" value="${state.stitchMargin}"><span>px</span></div></div>
			   <div class="splice-opt"><label>底色</label><select id="cstBg"><option value="#ffffff"${state.stitchBg === "#ffffff" ? " selected" : ""}>纯白</option><option value="#f4f6f8"${state.stitchBg === "#f4f6f8" ? " selected" : ""}>浅灰</option><option value="transparent"${state.stitchBg === "transparent" ? " selected" : ""}>透明</option></select></div>
			   <div class="splice-opt"><label>对齐</label><select id="cstAlign"><option value="center"${state.stitchAlign === "center" ? " selected" : ""}>居中</option><option value="start"${state.stitchAlign === "start" ? " selected" : ""}>靠前</option><option value="end"${state.stitchAlign === "end" ? " selected" : ""}>靠后</option></select></div>`;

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
		bindVal("#cstLongSz", e => { state.stitchLongSize = Math.max(100, Number(e.target.value) || 1920); });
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
			<div class="splice-opt"><label>格式</label><select id="coStFmt"><option value="ofd"${state.stitchFormat === "ofd" ? " selected" : ""}>OFD</option><option value="pdf"${state.stitchFormat === "pdf" ? " selected" : ""}>PDF</option><option value="png"${state.stitchFormat === "png" ? " selected" : ""}>PNG</option><option value="jpg"${state.stitchFormat === "jpg" ? " selected" : ""}>JPG</option><option value="tiff"${state.stitchFormat === "tiff" ? " selected" : ""}>TIFF</option><option value="bmp"${state.stitchFormat === "bmp" ? " selected" : ""}>BMP</option><option value="jxl"${state.stitchFormat === "jxl" ? " selected" : ""}>JXL</option><option value="jxr"${state.stitchFormat === "jxr" ? " selected" : ""}>JXR</option><option value="jp2"${state.stitchFormat === "jp2" ? " selected" : ""}>JP2</option><option value="jb2"${state.stitchFormat === "jb2" ? " selected" : ""}>JB2</option></select></div>
			${isGrid ? `<div class="splice-opt"><label>纸张</label><select id="coStPaper"><option value="image"${sp === "image" ? " selected" : ""}>随图</option><option value="a4"${sp === "a4" ? " selected" : ""}>A4</option><option value="a3"${sp === "a3" ? " selected" : ""}>A3</option><option value="a5"${sp === "a5" ? " selected" : ""}>A5</option><option value="custom"${sp === "custom" ? " selected" : ""}>自定</option></select></div>` : ""}
			<div class="splice-opt"><label>精度</label><select id="coStDPI"><option value="96"${state.stitchDPI === 96 ? " selected" : ""}>96 DPI</option><option value="150"${state.stitchDPI === 150 ? " selected" : ""}>150 DPI</option><option value="300"${state.stitchDPI === 300 ? " selected" : ""}>300 DPI</option><option value="600"${state.stitchDPI === 600 ? " selected" : ""}>600 DPI</option></select></div>
			${isGrid ? `<div class="splice-opt"><label>分页</label><select id="coStPage"><option value="auto"${state.stitchPaging === "auto" ? " selected" : ""}>自动</option><option value="single"${state.stitchPaging === "single" ? " selected" : ""}>单张</option></select></div>` : ""}
			${showPaper ? `
			<div class="splice-opt"><label>方向</label><select id="coStDir"><option value="portrait"${state.stitchPaperDir === "portrait" ? " selected" : ""}>竖向</option><option value="landscape"${state.stitchPaperDir === "landscape" ? " selected" : ""}>横向</option></select></div>
			<div class="splice-opt"><label>缩放</label><select id="coStFit"><option value="contain"${state.stitchPaperFit === "contain" ? " selected" : ""}>适应</option><option value="cover"${state.stitchPaperFit === "cover" ? " selected" : ""}>铺满</option></select></div>
			<div class="splice-opt"><label>宽度</label><div class="form-unit"><input id="coStW" type="number" min="1" step="any" value="${state.stitchPaperW}"${customPaper ? "" : " readonly"}><span>mm</span></div></div>
			<div class="splice-opt"><label>高度</label><div class="form-unit"><input id="coStH" type="number" min="1" step="any" value="${state.stitchPaperH}"${customPaper ? "" : " readonly"}><span>mm</span></div></div>` : ""}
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
		const pad = Math.min(22, (Number(state.stitchMargin) || 0) * 0.7);
		const gap = Math.min(20, (Number(state.stitchGap) || 0) * 0.65);
		const innerW = sheetW - pad * 2, innerH = sheetH - pad * 2;
		const items = state.stitchItems;
		const cols = state.stitchLayout === "grid" ? Math.max(1, state.stitchCols) : state.stitchLayout === "horizontal" ? Math.max(1, items.length) : 1;
		const rows = state.stitchLayout === "grid" ? Math.max(1, state.stitchRows) : state.stitchLayout === "vertical" ? Math.max(1, items.length) : 1;
		const cellW = (innerW - gap * (cols - 1)) / cols;
		const cellH = (innerH - gap * (rows - 1)) / rows;
		for (let r = 0; r < rows; r++) {
			for (let c = 0; c < cols; c++) {
				const idx = r * cols + c;
				const x = sx + pad + c * (cellW + gap);
				const y = sy + pad + r * (cellH + gap);
				const it = items[idx];
				if (it) {
					state.stitchCellRects.push({ idx, x, y, w: cellW, h: cellH });
					ctx.fillStyle = "#e6f3f0";
					ctx.fillRect(x, y, cellW, cellH);
					ctx.strokeStyle = state.stitchCutMode === "border" ? "#6c767f" : "#0b7c6b";
					ctx.strokeRect(x + 0.5, y + 0.5, cellW - 1, cellH - 1);
					ctx.save();
					ctx.translate(x + cellW / 2, y + cellH / 2);
					ctx.rotate((it.rotate || 0) * Math.PI / 180);
					ctx.fillStyle = "#1f262a";
					ctx.font = "600 11px 'Segoe UI','Microsoft YaHei',sans-serif";
					ctx.textAlign = "center";
					ctx.textBaseline = "middle";
					ctx.fillText(`#${pad2(idx + 1)} ${extUpper(it.name, it.format)}${it.rotate ? ` ${it.rotate}°` : ""}`, 0, 0);
					ctx.restore();
				} else {
					ctx.strokeStyle = "#cbd2d8";
					ctx.setLineDash([3, 3]);
					ctx.strokeRect(x + 0.5, y + 0.5, cellW - 1, cellH - 1);
					ctx.setLineDash([]);
				}
			}
		}
		if (state.stitchCutMode === "dashed" && state.stitchLayout === "grid") {
			ctx.save();
			ctx.strokeStyle = "#8e99a2";
			ctx.setLineDash([4, 3]);
			for (let c = 1; c < cols; c++) {
				const lx = sx + pad + c * cellW + (c - 0.5) * gap;
				ctx.beginPath(); ctx.moveTo(lx, sy + 4); ctx.lineTo(lx, sy + sheetH - 4); ctx.stroke();
			}
			for (let r = 1; r < rows; r++) {
				const ly = sy + pad + r * cellH + (r - 0.5) * gap;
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
				<div class="splice-grid-scroll">
					${state.extractAssets.length ? `<div class="splice-extract-grid">${state.extractAssets.map(a => `
					<div class="splice-asset-card" data-selected="${a.selected}" data-aid="${escapeHTML(a.id)}">
						<div class="splice-asset-thumb">${a.thumbUrl ? `<img src="${a.thumbUrl}" alt="">` : `<span>${escapeHTML(extUpper(a.name, a.format))}</span>`}<span class="splice-asset-check">${a.selected ? "✓" : ""}</span></div>
						<div class="splice-fname">${escapeHTML(a.name)}</div>
						<div class="splice-card-meta"><span>${a.width}×${a.height}</span><span>${formatByteSize(a.bytes)}</span></div>
						<div class="splice-card-meta"><span>${escapeHTML(extUpper(a.name, a.format))}</span><span>${a.occurrences > 1 ? `×${a.occurrences}` : "独立"}</span></div>
					</div>`).join("")}</div>` : `<div class="splice-empty">暂无图片</div>`}
				</div>
			</div>`;
			panelBody.querySelector("#ceAll").onclick = () => {
				if (!state.extractAssets.length) return;
				const allSel = state.extractAssets.every(a => a.selected);
				state.extractAssets.forEach(a => { a.selected = !allSel; });
				render();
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
			panelBody.querySelectorAll("[data-aid]").forEach(c => c.onclick = () => {
				const item = state.extractAssets.find(x => x.id === c.dataset.aid);
				if (item) { item.selected = !item.selected; render(); }
			});
			panelOptions.innerHTML = `
			<div class="splice-options-grid">
				<div class="splice-opt"><label>格式</label><select id="coEFmt"><option value="raw"${state.extractEmbedFormat === "raw" ? " selected" : ""}>原样</option><option value="png"${state.extractEmbedFormat === "png" ? " selected" : ""}>PNG</option><option value="jpg"${state.extractEmbedFormat === "jpg" ? " selected" : ""}>JPG</option><option value="tiff"${state.extractEmbedFormat === "tiff" ? " selected" : ""}>TIFF</option><option value="bmp"${state.extractEmbedFormat === "bmp" ? " selected" : ""}>BMP</option><option value="jxl"${state.extractEmbedFormat === "jxl" ? " selected" : ""}>JXL</option><option value="jxr"${state.extractEmbedFormat === "jxr" ? " selected" : ""}>JXR</option><option value="jp2"${state.extractEmbedFormat === "jp2" ? " selected" : ""}>JP2</option><option value="jb2"${state.extractEmbedFormat === "jb2" ? " selected" : ""}>JB2</option></select></div>
				<div class="splice-opt"><label>页码</label><input id="coEPages" type="text" value="${escapeHTML(state.extractEmbedPages)}"></div>
				<div class="splice-opt"><label>命名</label><input id="coEName" type="text" value="${escapeHTML(state.extractEmbedNaming)}"></div>
				<div class="splice-opt"><label>输出</label><select id="coEOut"><option value="directory"${state.extractEmbedOutput === "directory" ? " selected" : ""}${canDir ? "" : " disabled"}>目录</option><option value="archive"${state.extractEmbedOutput === "archive" ? " selected" : ""}>打包</option></select></div>
			</div>`;
			panelOptions.querySelector("#coEFmt").onchange = e => { state.extractEmbedFormat = e.target.value; };
			panelOptions.querySelector("#coEPages").onchange = e => { state.extractEmbedPages = e.target.value.trim(); };
			panelOptions.querySelector("#coEName").onchange = e => { state.extractEmbedNaming = e.target.value.trim() || "{名称}_{序号}"; };
			panelOptions.querySelector("#coEOut").onchange = e => { state.extractEmbedOutput = e.target.value; };
		} else {
			panelBody.innerHTML = `
			<div class="splice-surface">
				<div class="splice-subbar splice-subbar-row">
					<div class="splice-seg" id="ceSubSeg"><button type="button" data-sub="embedded" data-selected="false">原图</button><button type="button" data-sub="pages" data-selected="true">出图</button></div>
				</div>
				<div class="splice-table-wrap">
					<table class="splice-table splice-table-extract">
						<colgroup><col><col><col><col><col></colgroup>
						<thead><tr><th>文件</th><th>页数</th><th>页码</th><th>预计</th><th>操作</th></tr></thead>
						<tbody>
							${state.extractPageFiles.map((f, idx) => `<tr><td class="splice-cell-file"><div class="splice-file-cell"><span class="splice-fname">${escapeHTML(f.name)}</span></div></td><td class="splice-num" data-label="页数">${f.pages}</td><td data-label="页码"><input type="text" data-ep-range="${f.id}" value="${escapeHTML(f.range)}"></td><td class="splice-num" data-label="预计">${f.pages}张${escapeHTML(state.extractPageFormat.toUpperCase())}</td><td class="splice-cell-actions"><div class="splice-row-actions"><button type="button" class="splice-act-btn danger" data-ep-rm="${idx}">×</button></div></td></tr>`).join("")}
						</tbody>
					</table>
					${state.extractPageFiles.length ? "" : `<div class="splice-empty">暂无文件</div>`}
				</div>
			</div>`;
			panelBody.querySelectorAll("[data-ep-range]").forEach(inp => inp.onchange = () => {
				const f = state.extractPageFiles.find(x => x.id === inp.dataset.epRange);
				if (f) f.range = inp.value.trim();
			});
			panelBody.querySelectorAll("[data-ep-rm]").forEach(b => b.onclick = () => {
				const [removed] = state.extractPageFiles.splice(Number(b.dataset.epRm), 1);
				if (removed) releaseFiles([removed.file]);
				render();
			});
			panelOptions.innerHTML = `
			<div class="splice-options-grid">
				<div class="splice-opt"><label>格式</label><select id="coPFmt"><option value="png"${state.extractPageFormat === "png" ? " selected" : ""}>PNG</option><option value="jpg"${state.extractPageFormat === "jpg" ? " selected" : ""}>JPG</option><option value="svg"${state.extractPageFormat === "svg" ? " selected" : ""}>SVG</option><option value="tiff"${state.extractPageFormat === "tiff" ? " selected" : ""}>TIFF</option><option value="bmp"${state.extractPageFormat === "bmp" ? " selected" : ""}>BMP</option><option value="jxl"${state.extractPageFormat === "jxl" ? " selected" : ""}>JXL</option><option value="jxr"${state.extractPageFormat === "jxr" ? " selected" : ""}>JXR</option><option value="jp2"${state.extractPageFormat === "jp2" ? " selected" : ""}>JP2</option><option value="jb2"${state.extractPageFormat === "jb2" ? " selected" : ""}>JB2</option></select></div>
				<div class="splice-opt"><label>精度</label><select id="coPDPI"><option value="96"${state.extractPageDPI === 96 ? " selected" : ""}>96 DPI</option><option value="150"${state.extractPageDPI === 150 ? " selected" : ""}>150 DPI</option><option value="300"${state.extractPageDPI === 300 ? " selected" : ""}>300 DPI</option><option value="600"${state.extractPageDPI === 600 ? " selected" : ""}>600 DPI</option></select></div>
				<div class="splice-opt"><label>色彩</label><select id="coPCol"><option value="color"${state.extractPageColor === "color" ? " selected" : ""}>原色</option><option value="gray"${state.extractPageColor === "gray" ? " selected" : ""}>灰度</option><option value="mono"${state.extractPageColor === "mono" ? " selected" : ""}>黑白</option><option value="alpha"${state.extractPageColor === "alpha" ? " selected" : ""}>透明</option></select></div>
				<div class="splice-opt"><label>输出</label><select id="coPOut"><option value="directory"${state.extractPageOutput === "directory" ? " selected" : ""}${canDir ? "" : " disabled"}>目录</option><option value="archive"${state.extractPageOutput === "archive" ? " selected" : ""}>打包</option></select></div>
			</div>`;
			panelOptions.querySelector("#coPFmt").onchange = e => { state.extractPageFormat = e.target.value; render(); };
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
			state.mode = btn.dataset.mode;
			setStatus("");
			render();
		});
	});
	viewSeg.querySelectorAll("[data-view]").forEach(btn => {
		btn.addEventListener("click", () => {
			if (state.running) return;
			if (state.mode === "merge") state.mergeView = btn.dataset.view;
			else if (state.mode === "split") state.splitView = btn.dataset.view;
			render();
		});
	});
	closeBtn.addEventListener("click", () => panel.close());
	panel.addEventListener("close", () => {
		splitRowObserver?.disconnect();
		if (thumbObserver) {
			thumbObserver.disconnect();
			thumbObserver = null;
		}
	});
	runBtn.addEventListener("click", () => void runActiveMode());

	window.addEventListener("unload", () => {
		splitRowObserver?.disconnect();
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
			const splitStrip = panelBody.querySelector(".splice-split-strip");
			if (splitStrip) {
				splitRowObserver?.observe(splitStrip);
				syncSplitRowEnds(splitStrip);
			}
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
