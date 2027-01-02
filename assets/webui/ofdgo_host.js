import { setInputFiles } from "./ofdgo_util.js";

const WRITE_CHUNK_BYTES = 4 * 1024 * 1024;
const CANCEL_SLOT_COUNT = 256;
const CANCELED_ID_TTL_MS = 60000;
const SLOT_IDLE_TTL_MS = 45000;
const SLOT_RECYCLE_POOL_LIMIT = 2;
const SLOT_WARMUP_MIN_PAGES = 16;
const SLOT_WARMUP_TWO_PAGE_MIN_PAGES = 8;
const SLOT_LARGE_FILE_BYTES = 48 * 1024 * 1024;
const SLOT_MAX_OPEN_TIME_MS = 1200;
const SLOT_LINEAR_HARD_LIMIT = 1536 * 1024 * 1024;
const TOTAL_LINEAR_HARD_LIMIT = 3072 * 1024 * 1024;
const HEAP_EXCEED_STREAK_LIMIT = 3;
const engineRuntimes = new Map();
const idlePageWorkers = new Map();
const utf8Decoder = new TextDecoder();
const PAYLOAD_URL_FIELDS = [["textUrl", "text", false], ["annotationsUrl", "annotations", false], ["objectsUrl", "objects", true]];
const SKIP_DECODE_FIELDS = new Set(["text", "runs", "searchMatches", "objects", "annotations", "links", "contours", "outlines", "structures", "glyphs", "positions", "points", "matrix", "boxes"]);
const BACKGROUND_FONT_OPERATIONS = new Set([
	"ofdgoFontFaces", "ofdgoFontPreferenceOrder", "ofdgoCheckTextFont", "ofdgoLoadSource",
]);
const LOW_READ_OPERATIONS = new Set([
	"ofdgoPageText", "ofdgoPagesText", "ofdgoSearchPage", "ofdgoSearchPages",
	"ofdgoDocumentInfo", "ofdgoAnnotationInfos", "ofdgoInvoices", "ofdgoInvoice", "ofdgoMatchInvoiceBindings",
	"ofdgoDeclaredResources", "ofdgoResources", "ofdgoResourceLocations", "ofdgoResourceReferences", "ofdgoResourceTargets",
	"ofdgoStructureObjects", "ofdgoStructureTargets", "ofdgoStructureXML",
	"ofdgoDocumentNavigation", "ofdgoDocumentVersions", "ofdgoPackageDocuments",
	"ofdgoOutlineLinks", "ofdgoOpenLinks", "ofdgoPageInteractions", "ofdgoMatchFontFiles", "ofdgoMatchNativeLocalFonts",
	"ofdgoListPageObjects", "ofdgoShrinkSession",
]);
const SLOT_AUX_READ_OPERATIONS = new Set(["ofdgoPageText", "ofdgoPagesText", "ofdgoSearchPages", "ofdgoListPageObjects"]);
const SLOT_SYNC_OPERATIONS = new Set(["ofdgoConfigure", "ofdgoSetCompatibility"]);
const SLOT_SUSPEND_OPERATIONS = new Set(["ofdgoEditDocument", "ofdgoSetEditing"]);
const RAW_CALL_OPERATIONS = new Set([
	"ofdgoOpen", "ofdgoOpenSource", "ofdgoCreateDocument", "ofdgoSelectDocument", "ofdgoSelectVersion", "ofdgoChangeDocument",
	"ofdgoEditDocument", "ofdgoUndo", "ofdgoRedo", "ofdgoFonts", "ofdgoConfigure", "ofdgoSetCompatibility", "ofdgoShrinkSession",
	"ofdgoTransformObject", "ofdgoTransformObjects", "ofdgoTransformMatrix", "ofdgoRotateObjects", "ofdgoFlipObjects", "ofdgoResizeObjects",
	"ofdgoAlignObject", "ofdgoAlignObjects", "ofdgoDistributeObjects", "ofdgoStyleObjects", "ofdgoUpdatePathStyle", "ofdgoCompositeTextColor",
	"ofdgoUpdateText", "ofdgoStyleText", "ofdgoFormatText", "ofdgoStyleTextFonts", "ofdgoLayoutText", "ofdgoLayoutTexts",
	"ofdgoSaveRichText", "ofdgoCommitParagraph", "ofdgoUpdateTextSelection", "ofdgoReplaceTextMatch", "ofdgoReplaceText",
	"ofdgoCropImage", "ofdgoResetImageCrop", "ofdgoResetCompositeCrop", "ofdgoFitImage", "ofdgoReshapeObject", "ofdgoReshapeLine",
	"ofdgoEraseObjects", "ofdgoEraseObjectsPath", "ofdgoCaptureStyle", "ofdgoCaptureTextStyle", "ofdgoPasteStyle", "ofdgoDeleteObject", "ofdgoDeleteObjects", "ofdgoCopyObjects",
	"ofdgoPasteObjects", "ofdgoOrderObjects", "ofdgoGroupObjects", "ofdgoInsertShape", "ofdgoInsertBarcode", "ofdgoUpdateBarcode",
	"ofdgoInsertText", "ofdgoInsertImage", "ofdgoReplaceImage", "ofdgoInsertSVG", "ofdgoInsertInk", "ofdgoInsertTable",
	"ofdgoTableAction", "ofdgoTableCellRichText", "ofdgoStyleTableCells", "ofdgoFormatTableCells", "ofdgoChangeAnnotations",
	"ofdgoChangeSelection", "ofdgoChangeCompositeObjects", "ofdgoApplyObjectOps", "ofdgoAppendFlowContent", "ofdgoWriteAnnotation",
	"ofdgoHeaderFooterAction", "ofdgoUpdateInfo", "ofdgoChangeOutline", "ofdgoMoveOutline", "ofdgoChangePage", "ofdgoBatchPages",
	"ofdgoChangeInvoice", "ofdgoRedactSearch", "ofdgoRedactRegions",
	"ofdgoRenderPage", "ofdgoPageText", "ofdgoPagesText", "ofdgoPageInteractions",
	"ofdgoSearchPage", "ofdgoSearchPages", "ofdgoDocumentInfo", "ofdgoPageInfos",
	"ofdgoDeclaredResources", "ofdgoResources", "ofdgoAnnotationInfos", "ofdgoOutlineLinks",
	"ofdgoDocumentNavigation", "ofdgoStructureObjects", "ofdgoStructureXML",
	"ofdgoPageObjects", "ofdgoListPageObjects", "ofdgoObjectDetail", "ofdgoGetRichText", "ofdgoRichTextFonts",
	"ofdgoFontFaces", "ofdgoFontFace", "ofdgoEditorFont", "ofdgoSVGFontData", "ofdgoPrintSide",
	"ofdgoInvoices", "ofdgoInvoice", "ofdgoEditorInfo", "ofdgoImages",
	"ofdgoResourceLocations", "ofdgoResourceReferences", "ofdgoResourceTargets",
	"ofdgoStructureTargets", "ofdgoStyleResource", "ofdgoFontMenu",
	"ofdgoListHeaderFooter", "ofdgoActionList", "ofdgoDocumentVersions",
	"ofdgoPackageDocuments", "ofdgoPageSettings", "ofdgoOutputFormats", "ofdgoExportFormats",
	"ofdgoMatchNativeLocalFonts",
	"ofdgoToolThumb", "ofdgoInspectImage", "ofdgoPrintSideImage", "ofdgoImagePreview",
	"ofdgoExportPage", "ofdgoToolExtract", "ofdgoToolSplit", "ofdgoToolMerge", "ofdgoToolStitch",
]);
const PURE_JSON_OPERATIONS = new Set([
	"ofdgoActionList", "ofdgoAnnotationInfos", "ofdgoCheckTextFont", "ofdgoDeclaredResources", "ofdgoDestinationView",
	"ofdgoDocumentInfo", "ofdgoDocumentNavigation", "ofdgoDocumentVersions", "ofdgoExportFormats",
	"ofdgoFontFaces", "ofdgoFontMenu", "ofdgoFontPreferenceOrder", "ofdgoGetRichText", "ofdgoInvoice", "ofdgoInvoices",
	"ofdgoListPageObjects", "ofdgoMatchFontFiles", "ofdgoMatchInvoiceBindings", "ofdgoMatchNativeLocalFonts", "ofdgoOFDEntrySignatureProtected", "ofdgoObjectDetail", "ofdgoOpenLinks", "ofdgoOutlineLinks",
	"ofdgoOutputFormats", "ofdgoPackageDocuments", "ofdgoPageInfos", "ofdgoPageObjects", "ofdgoPageSettings",
	"ofdgoPageText", "ofdgoPagesText", "ofdgoPageInteractions", "ofdgoParsePageRange", "ofdgoRenderBackends",
	"ofdgoResourceLocations", "ofdgoResourceReferences", "ofdgoResourceTargets", "ofdgoResources",
	"ofdgoSearchPage", "ofdgoSearchPages", "ofdgoShrinkSession", "ofdgoStructureObjects", "ofdgoStructureTargets",
	"ofdgoStructureXML", "ofdgoStyleResource",
]);
const HEAVY_READ_OPERATIONS = new Set([
	"ofdgoRenderPage", "ofdgoLoadSource", "ofdgoExportDocument", "ofdgoExportPage", "ofdgoExportImages",
	"ofdgoExportAttachment", "ofdgoExportMedia", "ofdgoExportResource", "ofdgoExportSelection", "ofdgoExportVersion",
	"ofdgoPrintPDF", "ofdgoPrintHTML", "ofdgoPrintSide", "ofdgoPrintSideImage",
	"ofdgoToolProbe", "ofdgoToolThumb", "ofdgoToolMerge", "ofdgoToolSplit", "ofdgoToolStitch", "ofdgoToolExtract",
]);
const BACKGROUND_SNAPSHOT_OPERATIONS = new Set([
	"ofdgoSearchPages", "ofdgoPagesText", "ofdgoSearchPage", "ofdgoLoadSource",
	"ofdgoDocumentInfo", "ofdgoInvoices", "ofdgoAnnotationInfos", "ofdgoDocumentNavigation",
	"ofdgoStructureTargets", "ofdgoStructureXML", "ofdgoDeclaredResources", "ofdgoResources",
	"ofdgoExportDocument", "ofdgoExportPage", "ofdgoExportImages", "ofdgoExportAttachment",
	"ofdgoExportMedia", "ofdgoExportResource", "ofdgoExportSelection", "ofdgoExportVersion",
	"ofdgoPrintSide", "ofdgoPrintSideImage", "ofdgoPrintHTML", "ofdgoPrintPDF",
	"ofdgoToolProbe", "ofdgoToolThumb", "ofdgoToolMerge", "ofdgoToolSplit", "ofdgoToolStitch", "ofdgoToolExtract",
]);
const READ_ONLY_OPERATIONS = new Set([
	"ofdgoActionList", "ofdgoAnnotationInfos", "ofdgoCheckDocument", "ofdgoCheckTextFont", "ofdgoCompositeObjects", "ofdgoDeclaredResources", "ofdgoDestinationView",
	"ofdgoDetectParagraph", "ofdgoDetectParagraphs", "ofdgoDistributionAxes", "ofdgoDocumentInfo", "ofdgoDocumentNavigation", "ofdgoDocumentVersions", "ofdgoEditorFont",
	"ofdgoEditorInfo", "ofdgoExportAttachment", "ofdgoExportDocument", "ofdgoExportFormats", "ofdgoExportImages",
	"ofdgoExportInvoice", "ofdgoExportMedia", "ofdgoExportPage", "ofdgoExportResource", "ofdgoExportSelection", "ofdgoExportVersion",
	"ofdgoFontFace", "ofdgoFontFaces", "ofdgoFontMenu", "ofdgoFontPreferenceOrder", "ofdgoFontPreview",
	"ofdgoGenerateVisualSeal", "ofdgoGetRichText", "ofdgoImagePreview", "ofdgoImages", "ofdgoInspectImage", "ofdgoInspectOfficeSource", "ofdgoInvoice", "ofdgoInvoices",
	"ofdgoListHeaderFooter", "ofdgoListPageObjects", "ofdgoLoadSource", "ofdgoMatchFontFiles", "ofdgoMatchInvoiceBindings", "ofdgoOFDEntrySignatureProtected", "ofdgoObjectDetail", "ofdgoOpenLinks", "ofdgoOutlineLinks", "ofdgoOutputFormats",
	"ofdgoPackageDocuments", "ofdgoPageInfos", "ofdgoPageInteractions", "ofdgoPageObjects", "ofdgoPageSettings", "ofdgoPageText", "ofdgoPagesText", "ofdgoParsePageRange", "ofdgoParseSignatureSeal", "ofdgoPlanPrint", "ofdgoPreviewBarcode", "ofdgoPreviewImage",
	"ofdgoPreviewRichText", "ofdgoPreviewSignatureSeal", "ofdgoPreviewText", "ofdgoPreviewTextSelection", "ofdgoPrintHTML", "ofdgoPrintPDF",
	"ofdgoPrintSide", "ofdgoPrintSideImage", "ofdgoReadAnnotation", "ofdgoRemoveImageBackground", "ofdgoRenderBackends", "ofdgoRenderPage", "ofdgoResourceLocations",
	"ofdgoResourceReferences", "ofdgoResourceTargets", "ofdgoResources", "ofdgoRichTextFonts", "ofdgoSVGFontData",
	"ofdgoSearchPage", "ofdgoSearchPages", "ofdgoShrinkSession", "ofdgoSignaturePlacement", "ofdgoStructureObjects", "ofdgoStructureTargets",
	"ofdgoStructureXML", "ofdgoStyleResource", "ofdgoTextSelection", "ofdgoValidateActionTargets", "ofdgoValidateInvoice",
	"ofdgoVerifySignatureRevocation", "ofdgoVerifySignatureTimestamp",
	"ofdgoToolProbe", "ofdgoToolThumb", "ofdgoToolMerge", "ofdgoToolSplit", "ofdgoToolStitch", "ofdgoToolExtract",
]);
const NATIVE_HOST_READ_OPERATIONS = new Set(["ofdgoMatchNativeLocalFonts"]);
const ONE_WAY_HOST_METHODS = new Set(["release", "drop.release", "title", "window.drag", "engine.cancel", "intelligence.cancel"]);
const SOURCE_REPLACE_OPERATIONS = new Set([
	"ofdgoOpen", "ofdgoOpenSource", "ofdgoCreateDocument",
]);
let engineModule = null;
let compiledEngineModule = null;
let moduleCloneUnsupported = false;
let engineScheduler = null;
let engineSequence = 0;

function replacesSourceSession(name, args) {
	return SOURCE_REPLACE_OPERATIONS.has(name) || name === "ofdgoImportImages" && Number(args?.[2]) < 0;
}

function isReadOnlyOperation(name) {
	return READ_ONLY_OPERATIONS.has(name) || NATIVE_HOST_READ_OPERATIONS.has(name);
}

function operationPriority(data) {
	if (typeof data.priority === "number") return data.priority;
	if (data.name === "ofdgoRenderPage") {
		if (typeof data.args?.[7] === "number") return data.args[7];
		return data.args?.[6] ? 5 : data.preload ? 4 : 2;
	}
	if (!isReadOnlyOperation(data.name)) return data.background ? 8 : 0;
	if (BACKGROUND_FONT_OPERATIONS.has(data.name)) {
		if (data.name === "ofdgoLoadSource") return 9;
		return data.background ? 8 : 7;
	}
	if (LOW_READ_OPERATIONS.has(data.name)) return data.background ? 7 : 6;
	if (data.background) return 8;
	if (data.preload) return 4;
	return 2;
}

function preloadEngineModule() {
	if (compiledEngineModule) return Promise.resolve(compiledEngineModule);
	engineModule ||= (async () => {
		const res = await fetch("./ofdgo.wasm");
		if (!res.ok) throw new Error(`加载引擎失败 (${res.status})`);
		const ct = (res.headers.get("Content-Type") || "").toLowerCase();
		let compiled = null;
		if (typeof WebAssembly.compileStreaming === "function" && (!ct || ct.includes("application/wasm"))) {
			try {
				compiled = await WebAssembly.compileStreaming(res);
			} catch {
				const retry = await fetch("./ofdgo.wasm");
				if (!retry.ok) throw new Error(`加载引擎失败 (${retry.status})`);
				compiled = await WebAssembly.compile(await retry.arrayBuffer());
			}
		} else {
			compiled = await WebAssembly.compile(await res.arrayBuffer());
		}
		compiledEngineModule = compiled;
		return compiled;
	})().catch(error => {
		engineModule = null;
		throw error;
	});
	return engineModule;
}

function unpackRenderFrame(message) {
	const rawFrame = message.__frame;
	const preMeta = message.__frameMeta;
	const preSvg = typeof message.__frameSvg === "string" ? message.__frameSvg : null;
	const frameSvgSafe = Boolean(message.__frameSvgSafe);
	delete message.__frame;
	delete message.__frameMeta;
	delete message.__frameSvg;
	delete message.__frameSvgSafe;
	const frame = new Uint8Array(rawFrame.buffer, rawFrame.byteOffset, rawFrame.byteLength);
	if (frame.byteLength < 4) throw new Error("响应帧格式无效");
	const metaLen = new DataView(frame.buffer, frame.byteOffset, frame.byteLength).getUint32(0, false);
	if (4 + metaLen > frame.byteLength) throw new Error("响应帧长度越界");
	let meta = preMeta;
	if (!meta) {
		meta = JSON.parse(utf8Decoder.decode(frame.subarray(4, 4 + metaLen)));
	}
	if (meta && typeof meta === "object" && typeof meta.ok === "boolean") {
		Object.assign(message, meta);
		if (!message.ok) return;
	} else {
		message.ok = true;
		message.data = meta;
	}
	const data = message.data;
	if (!data || typeof data !== "object") return;
	const dataBase = data.relativeOffsets ? 4 + metaLen : 0;
	delete data.relativeOffsets;
	if (frameSvgSafe) data.svgSafe = true;
	if (preSvg !== null) {
		data.svg = preSvg;
		delete data.svgOffset;
		delete data.svgLength;
	} else if (typeof data.svgOffset === "number" && typeof data.svgLength === "number") {
		const svgStart = dataBase + data.svgOffset;
		if (data.svgLength > 0 && svgStart >= dataBase && svgStart + data.svgLength <= frame.byteLength) {
			data.svg = utf8Decoder.decode(frame.subarray(svgStart, svgStart + data.svgLength));
		} else if (typeof data.svg !== "string") {
			data.svg = "";
		}
		delete data.svgOffset;
		delete data.svgLength;
	}
	const fonts = data.fonts;
	if (Array.isArray(fonts)) {
		for (let i = 0; i < fonts.length; i++) {
			const font = fonts[i];
			if (!font || typeof font.offset !== "number" || typeof font.length !== "number") continue;
			const start = dataBase + font.offset;
			if (font.length > 0 && start >= dataBase && start + font.length <= frame.byteLength) {
				font.data = frame.byteLength <= font.length * 2
					? frame.subarray(start, start + font.length)
					: frame.slice(start, start + font.length);
			}
			delete font.offset;
			delete font.length;
		}
	}
	for (const [offsetKey, lenKey, field, parseJSON] of [
		["textOffset", "textLength", "text", false],
		["annotationsOffset", "annotationsLength", "annotations", false],
		["objectsOffset", "objectsLength", "objects", true],
		["linksOffset", "linksLength", "links", true],
	]) {
		if (typeof data[offsetKey] === "number" && typeof data[lenKey] === "number") {
			const off = dataBase + data[offsetKey], len = data[lenKey];
			delete data[offsetKey];
			delete data[lenKey];
			if (len > 0 && off >= dataBase && off + len <= frame.byteLength) {
				const text = utf8Decoder.decode(frame.subarray(off, off + len));
				data[field] = parseJSON ? (text ? JSON.parse(text) : []) : text;
			} else if (data[field] === undefined) {
				data[field] = parseJSON ? [] : "";
			}
		}
	}
	const images = data.images;
	if (Array.isArray(images)) {
		const canCreateURL = typeof URL?.createObjectURL === "function";
		for (let i = 0; i < images.length; i++) {
			const img = images[i];
			if (!img || typeof img.offset !== "number" || typeof img.length !== "number") continue;
			const start = dataBase + img.offset;
			if (!img.url && img.length > 0 && start >= dataBase && start + img.length <= frame.byteLength) {
				const blob = new Blob([frame.subarray(start, start + img.length)], { type: img.mime || "application/octet-stream" });
				if (canCreateURL) img.url = URL.createObjectURL(blob);
				else img.blob = blob;
				img.size = blob.size;
			}
			delete img.offset;
			delete img.length;
		}
	}
}

function unpackWASMMessage(message) {
	if (!message || typeof message !== "object") return;
	try {
		if (ArrayBuffer.isView(message.__frame)) {
			unpackRenderFrame(message);
			return;
		}
		if (!message.ok) return;
		const data = message.data;
		if (!data || typeof data !== "object") return;
		if (ArrayBuffer.isView(data.__frame)) {
			message.__frame = data.__frame;
			unpackRenderFrame(message);
			return;
		}
		if (ArrayBuffer.isView(data.__svgBytes)) {
			data.svg = utf8Decoder.decode(data.__svgBytes);
			delete data.__svgBytes;
		}
		if (Array.isArray(data.images)) materializeSlotBlobImages(data);
		const packed = data.__json;
		if (packed && typeof packed === "object") {
			for (const key in packed) {
				if (!Object.prototype.hasOwnProperty.call(packed, key)) continue;
				const raw = packed[key];
				const text = ArrayBuffer.isView(raw) ? utf8Decoder.decode(raw) : typeof raw === "string" ? raw : "";
				if (key === "text" || key === "annotations") {
					data[key] = text;
				} else {
					data[key] = text ? JSON.parse(text) : (key === "objects" || key === "links" ? [] : null);
				}
			}
			delete data.__json;
		}
	} catch (err) {
		revokeResponseBlobImages(message.data);
		delete message.__frame;
		delete message.__frameMeta;
		delete message.__frameSvg;
		delete message.__frameSvgSafe;
		delete message.data;
		message.ok = false;
		message.error = err?.message || "解析返回数据失败";
	}
}

function revokeResponseBlobImages(data) {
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
		}
	}
}

function materializeSlotBlobImages(data) {
	const images = data?.images;
	if (!Array.isArray(images) || typeof URL?.createObjectURL !== "function") return;
	for (let i = 0; i < images.length; i++) {
		const img = images[i];
		if (!img || img.url) continue;
		if (img.blob instanceof Blob) {
			img.url = URL.createObjectURL(img.blob);
			img.size = img.blob.size;
			delete img.blob;
		} else if (ArrayBuffer.isView(img.bytes) && img.bytes.byteLength > 0) {
			const blob = new Blob([img.bytes], { type: img.mime || "application/octet-stream" });
			img.url = URL.createObjectURL(blob);
			img.size = blob.size;
			delete img.bytes;
		}
	}
}

function fontIdentity(font) {
	if (!font || typeof font !== "object") return { name: "", size: 0, checksum: "" };
	const data = font.data;
	const size = typeof font.size === "number" ? font.size : (data?.byteLength ?? data?.size ?? 0);
	return {
		name: String(font.name || ""),
		size,
		checksum: String(font.checksum || ""),
	};
}

function sameFontList(a, b) {
	if (!a || !b || a.length !== b.length) return false;
	for (let i = 0; i < a.length; i++) {
		if (a[i] === b[i]) continue;
		const fa = fontIdentity(a[i]), fb = fontIdentity(b[i]);
		if (fa.name !== fb.name || fa.size !== fb.size || fa.checksum !== fb.checksum) return false;
		if (!fa.checksum && a[i]?.data !== b[i]?.data) {
			const da = a[i]?.data, db = b[i]?.data;
			if (!da || !db) return false;
			const sa = da.byteLength ?? da.size ?? -1, sb = db.byteLength ?? db.size ?? -1;
			if (sa !== sb) return false;
		}
	}
	return true;
}

function encodeKnownResourceArg(value, fallbackSet) {
	if (typeof value === "string") return value;
	if (Array.isArray(value)) return value.length ? value.join("\n") : "";
	if (value == null && fallbackSet?.size) return [...fallbackSet].join("\n");
	return "";
}

class BrowserScheduler {
	constructor() {
		const cores = Math.max(1, navigator.hardwareConcurrency || 2);
		const deviceGB = typeof navigator.deviceMemory === "number" && navigator.deviceMemory > 0
			? navigator.deviceMemory
			: (cores >= 4 ? 4 : 2);
		this.budget = Math.max(256, Math.min(2048, deviceGB * 256)) * 1024 * 1024;
		this.linearHardLimit = Math.min(TOTAL_LINEAR_HARD_LIMIT, Math.max(SLOT_LINEAR_HARD_LIMIT, deviceGB * 512 * 1024 * 1024));
		this.capacity = Math.max(1, Math.min(Math.max(1, cores - 1), Math.floor(this.budget / (128 << 20))));
		this.limit = Math.min(this.capacity, Math.max(1, Math.min(4, Math.floor(this.budget / (256 << 20)))));
		this.heapOverCount = 0;
		this.workers = new Set();
		this.queue = [];
		this.sequence = 0;
	}

	get memory() {
		return [...this.workers].reduce((total, worker) => total + Math.max(worker.memory, worker.reservation), 0);
	}

	get linearMemory() {
		return [...this.workers].reduce((total, worker) => total + (worker.linearMemory || 0), 0);
	}

	nearLinearHardLimit(extra = 0) {
		return this.linearMemory + extra >= this.linearHardLimit;
	}

	owner(worker, data) {
		return worker.shared ? worker.sessions.get(data.engineID) : worker;
	}

	priority(task) {
		const base = Number(task.worker.batch || this.owner(task.worker, task.data)?.foreground === false) * 10;
		return base + operationPriority(task.data);
	}

	submit(worker, data, transfer) {
		if (data.preload && this.owner(worker, data)?.pagesPaused) {
			worker.receive({data:{engineID:data.engineID, id:data.id, ok:false, canceled:true, error:"预加载已暂停"}});
			return;
		}
		this.queue.push({worker, data, transfer, queued:performance.now(), order:++this.sequence});
		this.drain();
	}

	send(task) {
		const {worker, data, transfer} = task;
		const key = requestKey(worker, data);
		const cancelSlot = worker.allocateCancelSlot(key);
		const payload = cancelSlot >= 0 ? {...data, cancelSlot} : data;
		worker.requests.set(key, performance.now());
		worker.operations.set(key, data);
		try {
			worker.worker.postMessage(payload, transfer);
			return true;
		} catch (error) {
			worker.releaseCancelSlot(key);
			worker.requests.delete(key);
			worker.operations.delete(key);
			worker.receive({data:{engineID:data.engineID, id:data.id, ok:false, error:error.message}});
			return false;
		}
	}

	complete(worker, data) {
		if (data.memory) worker.memory = data.memory;
		if (data.linearMemory) worker.linearMemory = data.linearMemory;
		if (data.id == null || data.type) return;
		const key = requestKey(worker, data);
		const started = worker.requests.get(key);
		const elapsed = data.elapsed ?? (started === undefined ? 0 : performance.now() - started);
		const operation = worker.operations.get(key), owner = this.owner(worker, data);
		if (worker.primary && started !== undefined && data.ok && owner) {
			if (operation?.name === "ofdgoOpen") owner.openTime = elapsed;
			if (operation?.name === "ofdgoRenderPage") {
				owner.pageCount = (owner.pageCount || 0) + 1;
				owner.pageTime = owner.pageTime ? owner.pageTime * 0.65 + elapsed * 0.35 : elapsed;
			}
		}
		worker.requests.delete(key);
		worker.operations.delete(key);
		const overHeap = this.memory > this.budget;
		const overLinear = this.nearLinearHardLimit();
		if (overHeap) this.heapOverCount++;
		else this.heapOverCount = 0;
		if (overLinear || this.heapOverCount >= HEAP_EXCEED_STREAK_LIMIT) {
			this.limit = Math.max(1, this.limit - 1);
			if (this.heapOverCount >= HEAP_EXCEED_STREAK_LIMIT) this.heapOverCount = HEAP_EXCEED_STREAK_LIMIT;
		} else if (started !== undefined && data.ok && elapsed > 60 && this.memory + Math.max(64 << 20, worker.memory) < this.budget && !this.nearLinearHardLimit(128 << 20)) {
			this.limit = Math.min(this.capacity, this.limit + 1);
		}
	}

	drain() {
		if (this.draining) return;
		this.draining = true;
		try {
			const shouldReclaim = this.queue.length && (this.nearLinearHardLimit(128 << 20) || this.heapOverCount >= HEAP_EXCEED_STREAK_LIMIT && this.memory + (64 << 20) > this.budget);
			if (shouldReclaim) for (const worker of [...this.workers].sort((a,b) => b.memory-a.memory)) {
				if (this.memory + (64 << 20) <= this.budget && !this.nearLinearHardLimit(128 << 20)) break;
				if (!worker.requests.size) worker.reclaim?.();
			}
			const pending = [];
			for (let i = 0; i < this.queue.length; i++) {
				const task = this.queue[i];
				if (!task.worker.closed) pending.push(task);
			}
			if (!pending.length) {
				this.queue.length = 0;
				return;
			}
			const taskPriorities = new Map();
			for (let i = 0; i < pending.length; i++) {
				const task = pending[i];
				taskPriorities.set(task, this.priority(task));
			}
			pending.sort((a, b) => taskPriorities.get(a) - taskPriorities.get(b) || a.order - b.order);
			const workerStats = new Map();
			const workerHighActive = new Map();
			let activeCount = 0;
			let foregroundActiveCount = 0;
			const getEngineStat = (worker, engineID, create = false) => {
				let engines = workerStats.get(worker);
				if (!engines) {
					if (!create) return null;
					engines = new Map();
					workerStats.set(worker, engines);
				}
				let stat = engines.get(engineID);
				if (!stat && create) {
					stat = { total: 0, nonSnapshot: 0, snapshot: 0 };
					engines.set(engineID, stat);
				}
				return stat;
			};
			for (const worker of this.workers) {
				if (!worker.operations.size) continue;
				for (const data of worker.operations.values()) {
					const stat = getEngineStat(worker, data.engineID, true);
					if (stat.total === 0) activeCount++;
					stat.total++;
					if (data.name === "ofdgoSaveSnapshot") {
						stat.snapshot++;
					} else {
						stat.nonSnapshot++;
						if (this.owner(worker, data)?.foreground !== false && operationPriority(data) <= 3) {
							if (!worker.batch) foregroundActiveCount++;
							if (worker.shared) workerHighActive.set(worker, (workerHighActive.get(worker) || 0) + 1);
						}
					}
				}
			}
			const groupsByWorker = new Map();
			const groups = [];
			const getGroup = (worker, engineID) => {
				let byEngine = groupsByWorker.get(worker);
				if (!byEngine) {
					byEngine = new Map();
					groupsByWorker.set(worker, byEngine);
				}
				let group = byEngine.get(engineID);
				if (!group) {
					group = { anyOrders: [], anyHead: 0, writeOrders: [], writeHead: 0, highWriteOrders: [], highWriteHead: 0, highReadOrders: [], highReadHead: 0, removed: new Set(), hasUnblockedHighFg: false };
					byEngine.set(engineID, group);
					groups.push(group);
				}
				return group;
			};
			const taskMeta = new Map();
			for (let i = 0; i < pending.length; i++) {
				const task = pending[i];
				const readOnly = READ_ONLY_OPERATIONS.has(task.data.name);
				const taskPrio = operationPriority(task.data);
				const owner = this.owner(task.worker, task.data);
				const group = getGroup(task.worker, task.data.engineID);
				group.anyOrders.push(task.order);
				if (!readOnly && task.data.name !== "ofdgoSaveSnapshot") group.writeOrders.push(task.order);
				if (!task.worker.batch && owner?.foreground !== false && taskPrio <= 3) {
					if (readOnly) group.highReadOrders.push(task.order);
					else group.highWriteOrders.push(task.order);
				}
				taskMeta.set(task, { readOnly, taskPrio, owner, group });
			}
			const minOrder = (orders, group, headKey) => {
				while (group[headKey] < orders.length && group.removed.has(orders[group[headKey]])) group[headKey]++;
				return group[headKey] < orders.length ? orders[group[headKey]] : Infinity;
			};
			const groupHasUnblockedHighFg = group => {
				const minAny = minOrder(group.anyOrders, group, "anyHead");
				const minWrite = minOrder(group.writeOrders, group, "writeHead");
				const minHighWrite = minOrder(group.highWriteOrders, group, "highWriteHead");
				const minHighRead = minOrder(group.highReadOrders, group, "highReadHead");
				return minHighWrite < Infinity && minHighWrite === minAny || minHighRead < minWrite;
			};
			let unblockedHighFgCount = 0;
			for (let i = 0; i < groups.length; i++) {
				const group = groups[i];
				group.anyOrders.sort((a, b) => a - b);
				group.writeOrders.sort((a, b) => a - b);
				group.highWriteOrders.sort((a, b) => a - b);
				group.highReadOrders.sort((a, b) => a - b);
				group.hasUnblockedHighFg = groupHasUnblockedHighFg(group);
				if (group.hasUnblockedHighFg) unblockedHighFgCount++;
			}
			const memoryBudgetExceeded = this.nearLinearHardLimit(128 << 20) || this.heapOverCount >= HEAP_EXCEED_STREAK_LIMIT && this.memory + (64 << 20) > this.budget;
			const remaining = [];
			this.queue = [];
			try {
				for (let i = 0; i < pending.length; i++) {
					const task = pending[i];
					const { readOnly, taskPrio, owner, group } = taskMeta.get(task);
					if (task.worker.closed) {
						group.removed.add(task.order);
						const nextUnblocked = groupHasUnblockedHighFg(group);
						if (nextUnblocked !== group.hasUnblockedHighFg) {
							unblockedHighFgCount += nextUnblocked ? 1 : -1;
							group.hasUnblockedHighFg = nextUnblocked;
						}
						continue;
					}
					const isSnapshot = task.data.name === "ofdgoSaveSnapshot";
					const blockedOrder = readOnly || isSnapshot ? minOrder(group.writeOrders, group, "writeHead") : minOrder(group.anyOrders, group, "anyHead");
					if (blockedOrder < task.order) { remaining.push(task); continue; }
					const stat = getEngineStat(task.worker, task.data.engineID, false);
					const busy = !isSnapshot && Boolean(stat && stat.nonSnapshot > 0);
					if (busy && task.worker.primary && task.data.name === "ofdgoRenderPage" && taskPrio <= 2) {
						this.cancelActiveSource(task.worker, task.data.engineID);
					}
					const snapshot = isSnapshot && Boolean(stat && stat.snapshot > 0);
					const interactive = task.worker.primary && owner?.foreground === true && taskPrio <= 3;
					const blockedByHighOnShared = task.worker.shared && taskPrio >= 6 && ((workerHighActive.get(task.worker) || 0) > 0 || unblockedHighFgCount > 0);
					const continuing = task.worker.primary && Boolean(stat && stat.total > 0);
					const available = continuing || activeCount < this.limit || interactive && foregroundActiveCount === 0 && activeCount < this.limit + 1;
					if (busy || snapshot || blockedByHighOnShared || !available || !task.worker.primary && activeCount && memoryBudgetExceeded) { remaining.push(task); continue; }
					group.removed.add(task.order);
					const nextUnblocked = groupHasUnblockedHighFg(group);
					if (nextUnblocked !== group.hasUnblockedHighFg) {
						unblockedHighFgCount += nextUnblocked ? 1 : -1;
						group.hasUnblockedHighFg = nextUnblocked;
					}
					if (this.send(task)) {
						const nextStat = getEngineStat(task.worker, task.data.engineID, true);
						if (nextStat.total === 0) activeCount++;
						nextStat.total++;
						if (task.data.name === "ofdgoSaveSnapshot") {
							nextStat.snapshot++;
						} else {
							nextStat.nonSnapshot++;
							if (owner?.foreground !== false && taskPrio <= 3) {
								if (!task.worker.batch) foregroundActiveCount++;
								if (task.worker.shared) workerHighActive.set(task.worker, (workerHighActive.get(task.worker) || 0) + 1);
							}
						}
					}
				}
			} finally {
				this.queue = this.queue.length ? remaining.concat(this.queue) : remaining;
			}
		} finally { this.draining = false; }
	}

	cancel(worker, data) {
		const index = this.queue.findIndex(task => task.worker === worker && requestKey(worker, task.data) === requestKey(worker, data));
		if (index < 0) return false;
		const task = this.queue.splice(index, 1)[0];
		worker.receive({data:{engineID:task.data.engineID, id:data.id, ok:false, canceled:true, error:"操作已取消"}});
		this.drain();
		return true;
	}

	pause(worker, engineID) {
		const paused = this.queue.filter(task => task.worker === worker && task.data.engineID === engineID && task.data.preload);
		this.queue = this.queue.filter(task => !paused.includes(task));
		for (const task of paused) worker.receive({data:{engineID, id:task.data.id, ok:false, canceled:true, error:"预加载已暂停"}});
	}

	cancelActiveSource(worker, engineID) {
		if (!worker || worker.closed) return false;
		let preempted = false;
		for (const data of worker.operations.values()) {
			if (data.engineID === engineID && data.name === "ofdgoLoadSource") {
				const key = requestKey(worker, data);
				if (!worker.canceledIDs.has(key)) {
					worker.markCanceled(key);
					worker.worker.postMessage({type:"cancel", engineID, id:data.id});
				}
				preempted = true;
			}
		}
		return preempted;
	}

	cancelSource(worker, engineID) {
		const queued = this.queue.filter(task => task.worker === worker && task.data.engineID === engineID && task.data.name === "ofdgoLoadSource");
		if (queued.length) {
			this.queue = this.queue.filter(task => !queued.includes(task));
			for (const task of queued) worker.receive({data:{engineID, id:task.data.id, ok:false, canceled:true, error:"操作已取消"}});
		}
		this.cancelActiveSource(worker, engineID);
	}

	remove(worker) {
		this.workers.delete(worker);
		this.queue = this.queue.filter(task => task.worker !== worker);
		worker.requests.clear();
		worker.operations.clear();
		this.drain();
	}
}

class BrowserWorker {
	constructor(options) {
		engineScheduler ||= new BrowserScheduler();
		this.primary = !!options.primary;
		this.shared = !!options.shared;
		this.engineID = this.shared ? null : `engine-${++engineSequence}`;
		this.sessions = new Map();
		this.closingSessions = new Set();
		this.batch = !options.primary && !options.page;
		this.requests = new Map();
		this.operations = new Map();
		this.canceledIDs = new Map();
		this.activeCancelSlots = new Map();
		this.cancelBuffer = null;
		this.cancelView = null;
		this.freeCancelSlots = null;
		this.foreground = !this.batch;
		this.pagesPaused = false;
		this.memory = 32 << 20;
		this.linearMemory = 64 << 20;
		this.reservation = 0;
		this.closed = false;
		this.url = String(options.url || "./ofdgo_wasm.js");
		preloadEngineModule();
		this.worker = new Worker(this.url);
		engineScheduler.workers.add(this);
		if (globalThis.crossOriginIsolated && typeof SharedArrayBuffer === "function" && typeof Atomics === "object") {
			try {
				this.cancelBuffer = new SharedArrayBuffer(CANCEL_SLOT_COUNT * 4);
				this.cancelView = new Int32Array(this.cancelBuffer);
				this.freeCancelSlots = [];
				for (let i = CANCEL_SLOT_COUNT - 1; i >= 0; i--) this.freeCancelSlots.push(i);
				this.worker.postMessage({ type: "cancel-buffer", buffer: this.cancelBuffer });
			} catch {
				this.cancelBuffer = null;
				this.cancelView = null;
				this.freeCancelSlots = null;
			}
		}
		this.worker.onmessage = event => {
			const msg = event.data;
			if (msg.type === "module") return;
			if (this.closed) {
				if (!msg.type) revokeResponseBlobImages(msg.data);
				return;
			}
			if (!this.shared && msg.engineID && msg.engineID !== this.engineID) {
				if (!msg.type) revokeResponseBlobImages(msg.data);
				return;
			}
			if (this.shared && !msg.type && msg.engineID && !this.sessions.has(msg.engineID)) {
				const key = requestKey(this, msg);
				this.releaseCancelSlot(key);
				this.canceledIDs.delete(key);
				revokeResponseBlobImages(msg.data);
				engineScheduler.complete(this, msg);
				engineScheduler.drain();
				return;
			}
			if (!msg.type && msg.id != null) {
				const key = requestKey(this, msg);
				this.releaseCancelSlot(key);
				if (this.canceledIDs.delete(key)) {
					revokeResponseBlobImages(msg.data);
					const dropped = {
						engineID: msg.engineID,
						id: msg.id,
						ok: false,
						canceled: true,
						error: "操作已取消",
						memory: msg.memory,
						linearMemory: msg.linearMemory,
					};
					engineScheduler.complete(this, dropped);
					try { this.receive({ data: dropped }); }
					finally { engineScheduler.drain(); }
					return;
				}
				unpackWASMMessage(msg);
			} else if (msg.type === "font" && msg.id != null) {
				const key = requestKey(this, msg);
				if (this.canceledIDs.has(key)) {
					try { this.worker.postMessage({ type: "font", engineID: msg.engineID, request: msg.request, aborted: true }); } catch {}
					return;
				}
			} else if (msg.type === "tool-file" && msg.id != null) {
				const key = requestKey(this, msg);
				if (this.canceledIDs.has(key)) {
					try { this.worker.postMessage({ type: "tool-file-ack", engineID: msg.engineID, request: msg.request, aborted: true }); } catch {}
					return;
				}
			}
			engineScheduler.complete(this, msg);
			if (msg.type === "exit" && (!this.shared || !msg.engineID)) this.terminate();
			try { this.receive(event); }
			finally { engineScheduler.drain(); }
		};
		this.worker.onerror = event => { this.terminate(); this.fail("onerror", event); };
		this.worker.onmessageerror = event => { this.terminate(); this.fail("onmessageerror", event); };
		this.moduleSent = false;
		const postModuleToWorker = module => {
			if (this.closed) return;
			if (!moduleCloneUnsupported && module) {
				try {
					this.worker.postMessage({ type: "module", module });
					return;
				} catch {
					moduleCloneUnsupported = true;
				}
			}
			try {
				this.worker.postMessage({ type: "module", url: "./ofdgo.wasm" });
			} catch {}
		};
		const sendModule = () => {
			if (this.closed || this.moduleSent) return;
			this.moduleSent = true;
			if (moduleCloneUnsupported) {
				postModuleToWorker(null);
				return;
			}
			if (compiledEngineModule) {
				postModuleToWorker(compiledEngineModule);
				return;
			}
			preloadEngineModule().then(module => postModuleToWorker(module), error => { if (!this.closed) this.worker.postMessage({ type: "module", error: error.message }); });
		};
		this.worker.addEventListener("message", event => {
			if (event.data.type !== "module") return;
			event.stopImmediatePropagation();
			sendModule();
		});
		if (compiledEngineModule || moduleCloneUnsupported) sendModule();
		if (!this.shared) this.worker.postMessage({type:"open", engineID:this.engineID, transient:!!options.page});
	}

	allocateCancelSlot(key) {
		if (!this.freeCancelSlots?.length) return -1;
		const slot = this.freeCancelSlots.pop();
		Atomics.store(this.cancelView, slot, 0);
		this.activeCancelSlots.set(key, slot);
		return slot;
	}

	signalCancelSlot(key) {
		const slot = this.activeCancelSlots.get(key);
		if (slot !== undefined && this.cancelView) Atomics.store(this.cancelView, slot, 1);
	}

	releaseCancelSlot(key) {
		const slot = this.activeCancelSlots.get(key);
		if (slot === undefined) return;
		this.activeCancelSlots.delete(key);
		this.freeCancelSlots?.push(slot);
	}

	markCanceled(key) {
		const now = performance.now();
		if (this.canceledIDs.size > 64) {
			for (const [entryKey, ts] of this.canceledIDs) {
				if (now - ts > CANCELED_ID_TTL_MS) this.canceledIDs.delete(entryKey);
			}
		}
		this.canceledIDs.set(key, now);
		this.signalCancelSlot(key);
	}

	receive(event) {
		const msg = event.data;
		if (!msg.engineID && !["progress", "exit"].includes(msg.type)) {
			if (!msg.type) revokeResponseBlobImages(msg.data);
			return;
		}
		if (!this.shared) {
			if (msg.engineID && msg.engineID !== this.engineID || !this.onmessage) {
				if (!msg.type) revokeResponseBlobImages(msg.data);
				return;
			}
			this.onmessage(event);
			return;
		}
		if (msg.type === "closed") {
			if (!this.closingSessions.delete(msg.engineID)) return;
			const prefix = `${msg.engineID}:`;
			for (const [key, data] of this.operations) if (data.engineID === msg.engineID) {
				this.releaseCancelSlot(key);
				this.canceledIDs.delete(key);
				this.requests.delete(key);
				this.operations.delete(key);
			}
			for (const key of [...this.activeCancelSlots.keys()]) {
				if (typeof key === "string" && key.startsWith(prefix)) this.releaseCancelSlot(key);
			}
			for (const key of [...this.canceledIDs.keys()]) {
				if (typeof key === "string" && key.startsWith(prefix)) this.canceledIDs.delete(key);
			}
			if (!this.sessions.size && !this.closingSessions.size) this.terminate();
			return;
		}
		const targets = msg.engineID ? [this.sessions.get(msg.engineID)] : [...this.sessions.values()];
		let delivered = false;
		for (const session of targets) {
			if (session && !session.closed) {
				delivered = true;
				session.receive(event);
			}
		}
		if (!delivered && !msg.type) revokeResponseBlobImages(msg.data);
	}

	fail(name, event) {
		if (!this.shared) { this[name]?.(event); return; }
		for (const session of [...this.sessions.values()]) {
			session.terminate();
			session[name]?.(event);
		}
	}

	postMessage(data, transfer) {
		if (this.closed) throw new DOMException("引擎已关闭", "AbortError");
		if (!this.shared) data = {...data, engineID:this.engineID};
		if (data.type) {
			if (data.type === "cancel") {
				if (engineScheduler.cancel(this, data)) return;
				this.markCanceled(requestKey(this, data));
			}
			this.worker.postMessage(data, transfer);
		} else engineScheduler.submit(this, data, transfer);
	}

	setForeground(foreground) {
		this.foreground = !!foreground;
		this.pausePages(!this.foreground);
	}

	pausePages(paused = true) {
		this.pagesPaused = !!paused;
		if (this.pagesPaused) engineScheduler.pause(this, this.engineID);
		engineScheduler.drain();
	}

	reopen(options = {}) {
		if (this.closed || this.shared) return false;
		const oldID = this.engineID;
		this.requests.clear();
		this.operations.clear();
		this.canceledIDs.clear();
		for (const slot of this.activeCancelSlots.values()) this.freeCancelSlots?.push(slot);
		this.activeCancelSlots.clear();
		this.onmessage = null;
		this.onerror = null;
		this.onmessageerror = null;
		this.reclaim = null;
		this.reservation = 0;
		this.foreground = true;
		this.pagesPaused = false;
		this.engineID = `engine-${++engineSequence}`;
		try {
			if (oldID) this.worker.postMessage({ type: "close", engineID: oldID });
			this.worker.postMessage({ type: "open", engineID: this.engineID, transient: !!options.page });
			return true;
		} catch {
			this.terminate();
			return false;
		}
	}

	terminate() {
		if (this.closed) return;
		this.closed = true;
		const pooled = idlePageWorkers.get(this);
		if (pooled) {
			clearTimeout(pooled.timer);
			idlePageWorkers.delete(this);
		}
		if (engineRuntimes.get(this.url) === this) engineRuntimes.delete(this.url);
		this.closingSessions.clear();
		this.canceledIDs.clear();
		this.activeCancelSlots.clear();
		this.worker.terminate();
		engineScheduler.remove(this);
	}
}

function acquireIdlePageWorker(url) {
	const normalized = String(url || "./ofdgo_wasm.js");
	for (const [worker, entry] of idlePageWorkers) {
		if (worker.closed || entry.url !== normalized) continue;
		clearTimeout(entry.timer);
		idlePageWorkers.delete(worker);
		if (worker.reopen({ page: true })) return worker;
	}
	return null;
}

function recyclePageWorker(worker) {
	if (!worker || worker.closed || worker.shared || worker.batch || idlePageWorkers.has(worker)) return false;
	if (worker.requests.size > 0 || worker.operations.size > 0) return false;
	if (idlePageWorkers.size >= SLOT_RECYCLE_POOL_LIMIT) return false;
	if (worker.linearMemory >= SLOT_LINEAR_HARD_LIMIT / 2 || engineScheduler?.nearLinearHardLimit(128 << 20)) return false;
	const oldID = worker.engineID;
	worker.engineID = null;
	if (engineScheduler) {
		engineScheduler.queue = engineScheduler.queue.filter(task => task.worker !== worker);
	}
	worker.requests.clear();
	worker.operations.clear();
	worker.canceledIDs.clear();
	for (const slot of worker.activeCancelSlots.values()) worker.freeCancelSlots?.push(slot);
	worker.activeCancelSlots.clear();
	worker.onmessage = null;
	worker.onerror = null;
	worker.onmessageerror = null;
	worker.reservation = 0;
	worker.reclaim = () => worker.terminate();
	try {
		if (oldID) worker.worker.postMessage({ type: "close", engineID: oldID });
	} catch {
		worker.terminate();
		return false;
	}
	const timer = setTimeout(() => worker.terminate(), SLOT_IDLE_TTL_MS);
	idlePageWorkers.set(worker, { timer, url: worker.url });
	engineScheduler?.drain();
	return true;
}

class BrowserSession {
	constructor(options) {
		const url = String(options.url || "./ofdgo_wasm.js");
		let runtime = engineRuntimes.get(url);
		if (!runtime || runtime.closed) {
			runtime = new BrowserWorker({primary:true, shared:true, url});
			engineRuntimes.set(url, runtime);
		}
		this.runtime = runtime;
		this.engineID = `engine-${++engineSequence}`;
		this.requests = new Set();
		this.foreground = true;
		this.pagesPaused = false;
		this.closed = false;
		runtime.sessions.set(this.engineID, this);
		runtime.postMessage({type:"open", engineID:this.engineID});
	}

	receive(event) {
		if (this.closed || !this.onmessage) {
			if (!event.data?.type) revokeResponseBlobImages(event.data?.data);
			return;
		}
		if (event.data.id != null && !event.data.type) this.requests.delete(event.data.id);
		if (event.data.type === "exit") this.terminate();
		this.onmessage(event);
	}

	postMessage(data, transfer) {
		if (this.closed) throw new DOMException("引擎已关闭", "AbortError");
		if (!data.type) this.requests.add(data.id);
		this.runtime.postMessage({...data, engineID:this.engineID}, transfer);
	}

	setForeground(foreground) {
		this.foreground = !!foreground;
		this.pausePages(!this.foreground);
	}

	pausePages(paused = true) {
		this.pagesPaused = !!paused;
		if (this.pagesPaused) engineScheduler.pause(this.runtime, this.engineID);
		engineScheduler.drain();
	}

	terminate() {
		if (this.closed) return;
		this.closed = true;
		this.runtime.sessions.delete(this.engineID);
		engineScheduler.queue = engineScheduler.queue.filter(task => task.worker !== this.runtime || task.data.engineID !== this.engineID);
		this.requests.clear();
		if (!this.runtime.closed) {
			this.runtime.closingSessions.add(this.engineID);
			this.runtime.postMessage({type:"close", engineID:this.engineID});
		}
		engineScheduler.drain();
	}
}

class BrowserEngine {
	constructor(options) {
		this.primary = createEngineWorker({primary:true, url:options.url});
		this.engineID = this.primary.engineID;
		this.workerURL = options.url;
		this.primary.onmessage = event => {
			const data = event.data;
			if (data.memory) this.memory = data.memory;
			if (this.source) this.parallelism = engineScheduler.limit;
			if (data.type === "exit") {
				this.rejectPrimaryPending(new Error("引擎已退出"));
			}
			if (typeof data.id === "number" && data.id < 0) {
				if (!data.type) {
					const pending = this.primaryPending.get(data.id);
					if (pending) {
						this.primaryPending.delete(data.id);
						if (data.ok) pending.resolve(data);
						else pending.reject(Object.assign(new Error(data.error), {code:data.code, name:data.canceled ? "AbortError" : "Error"}));
					} else if (data.ok && data.data && typeof data.data === "object") {
						revokeResponseBlobImages(data.data);
					}
					this.dispatchPages();
				}
				return;
			}
			if (data.ok && data.data && typeof data.data === "object") {
				if (typeof data.data.pageCount === "number" && data.data.pageCount > 0) {
					this.docPageCount = data.data.pageCount;
					if (this.source) this.scheduleWarmupSlot();
				}
				this.recordDeliveredResources(data.data);
			}
			const finished = data.id != null && !data.type;
			if (finished) this.requests.delete(data.id);
			if (!this.closed && this.onmessage) this.onmessage(event);
			else if (!data.type) revokeResponseBlobImages(data.data);
			if (finished) this.dispatchPages();
		};
		this.primary.onerror = event => {
			this.rejectPrimaryPending(new Error("引擎异常"));
			this.onerror?.(event);
		};
		this.primary.onmessageerror = event => {
			this.rejectPrimaryPending(new Error("引擎消息异常"));
			this.onmessageerror?.(event);
		};
		this.requests = new Map();
		this.primaryPending = new Map();
		this.fontRequests = new Map();
		this.primaryPages = new Set();
		this.slots = new Set();
		this.sessionKnownFonts = new Set();
		this.sessionKnownImages = new Set();
		this.sequence = 0;
		this.revision = 0;
		this.memory = 0;
		this.parallelism = engineScheduler.limit;
		this.budget = engineScheduler.budget;
		this.docPageCount = 0;
		this.pageLayout = 1;
		this.warmupScheduled = false;
		this.closed = false;
		this.source = null;
		this.pageSource = null;
		this.pagesSuspended = false;
		this.slotBlockedForSource = false;
		this.foreground = true;
		this.pagesPaused = false;
	}

	recordDeliveredResources(data) {
		if (!data || typeof data !== "object") return;
		const fonts = data.fonts;
		if (Array.isArray(fonts)) {
			for (let i = 0; i < fonts.length; i++) {
				const name = fonts[i]?.name;
				if (name) this.sessionKnownFonts.add(name);
			}
		}
		const images = data.images;
		if (Array.isArray(images)) {
			for (let i = 0; i < images.length; i++) {
				const name = images[i]?.name;
				if (name) this.sessionKnownImages.add(name);
			}
		}
	}

	evictResources(names) {
		if (!names) return;
		if (typeof names === "string") {
			this.sessionKnownFonts.delete(names);
			this.sessionKnownImages.delete(names);
			return;
		}
		if (typeof names[Symbol.iterator] === "function") {
			for (const name of names) {
				this.sessionKnownFonts.delete(name);
				this.sessionKnownImages.delete(name);
			}
			return;
		}
		if (Array.isArray(names.fonts)) {
			for (let i = 0; i < names.fonts.length; i++) this.sessionKnownFonts.delete(names.fonts[i]);
		}
		if (Array.isArray(names.images)) {
			for (let i = 0; i < names.images.length; i++) this.sessionKnownImages.delete(names.images[i]);
		}
	}

	packRenderData(data) {
		if (data.name !== "ofdgoRenderPage" || !Array.isArray(data.args)) return data;
		const nextArgs = data.args.slice();
		if (nextArgs.length > 4) nextArgs[4] = encodeKnownResourceArg(nextArgs[4], this.sessionKnownFonts);
		if (nextArgs.length > 5) nextArgs[5] = encodeKnownResourceArg(nextArgs[5], this.sessionKnownImages);
		return {...data, args: nextArgs};
	}

	cancelWarmupSlot() {
		this.warmupScheduled = false;
	}

	setPageLayout(layout) {
		const next = layout > 1 ? 2 : 1;
		if (this.pageLayout === next) return;
		this.pageLayout = next;
		if (this.source) this.scheduleWarmupSlot();
	}

	isLargeDocumentSource(source = this.source) {
		const size = source?.file?.size ?? source?.file?.byteLength ?? 0;
		if (size >= SLOT_LARGE_FILE_BYTES) return true;
		if ((this.primary?.openTime || 0) >= SLOT_MAX_OPEN_TIME_MS) return true;
		return this.memory > 0 && this.memory >= this.budget * 0.55;
	}

	scheduleWarmupSlot() {
		if (this.closed || !this.source || !this.foreground || this.pagesPaused || this.pagesSuspended || this.slotBlockedForSource) return;
		if (this.isLargeDocumentSource(this.source)) return;
		const eligible = this.docPageCount >= SLOT_WARMUP_MIN_PAGES || this.pageLayout > 1 && this.docPageCount >= SLOT_WARMUP_TWO_PAGE_MIN_PAGES;
		if (!eligible || this.slots.size > 0 || this.parallelism <= 1 || this.warmupScheduled) return;
		if (engineScheduler.memory + Math.max(64 << 20, this.memory) > this.budget * 0.8 || engineScheduler.nearLinearHardLimit(192 << 20)) return;
		this.warmupScheduled = true;
		queueMicrotask(() => {
			if (!this.warmupScheduled) return;
			this.warmupScheduled = false;
			if (this.closed || !this.source || !this.foreground || this.pagesPaused || this.pagesSuspended || this.slotBlockedForSource || this.slots.size > 0 || this.parallelism <= 1) return;
			if (this.isLargeDocumentSource(this.source)) return;
			if (engineScheduler.memory + Math.max(64 << 20, this.memory) > this.budget * 0.8 || engineScheduler.nearLinearHardLimit(192 << 20)) return;
			this.createSlot(this.source);
		});
	}

	clearSlotIdle(slot) {
		if (!slot?.idleTimer) return;
		clearTimeout(slot.idleTimer);
		slot.idleTimer = 0;
	}

	scheduleSlotIdle(slot) {
		if (!slot || slot.busy || !this.slots.has(slot)) return;
		this.clearSlotIdle(slot);
		slot.idleTimer = setTimeout(() => {
			slot.idleTimer = 0;
			if (!slot.busy && this.slots.has(slot)) this.closeSlot(slot);
		}, SLOT_IDLE_TTL_MS);
	}

	packSlotFonts(list) {
		return (list || []).map(font => {
			if (!font || font.data === undefined) return font;
			const raw = font.data;
			const data = raw instanceof Blob ? raw : (ArrayBuffer.isView(raw) || raw instanceof ArrayBuffer ? new Blob([raw]) : raw);
			return { name: font.name, data, size: font.size ?? raw?.byteLength ?? raw?.size ?? 0, checksum: font.checksum || "" };
		});
	}

	broadcastSlotConfig(name, args) {
		this.revision++;
		this.primaryPages.clear();
		this.sessionKnownFonts.clear();
		this.sessionKnownImages.clear();
		let slotArgs = args;
		if (name === "ofdgoConfigure") {
			const fonts = this.packSlotFonts(args?.[0]);
			slotArgs = [fonts, ...(args || []).slice(1)];
			if (this.pageSource) {
				this.pageSource.fonts = fonts;
				this.pageSource.annotations = args?.[1];
				if (this.source) {
					this.source.fonts = fonts;
					this.source.annotations = args?.[1];
				}
			}
		} else if (this.pageSource && name === "ofdgoSetCompatibility") {
			const compat = args?.[0] ? {...args[0]} : null;
			this.pageSource.compatibility = compat;
			if (this.source) this.source.compatibility = compat;
		}
		for (const slot of [...this.slots]) {
			if (slot.active) this.cancelSlot(slot, slot.active.requestID);
			this.clearSlotIdle(slot);
			slot.pages.clear();
			slot.readyDone = false;
			const previous = slot.ready;
			slot.ready = previous.catch(() => {}).then(async () => {
				if (!this.slots.has(slot)) return;
				await this.callSlot(slot, name, slotArgs);
				if (this.slots.has(slot)) {
					slot.readyDone = true;
					if (!slot.busy) this.scheduleSlotIdle(slot);
					this.dispatchPages();
				}
			}).catch(error => {
				if (this.slots.has(slot)) this.closeSlot(slot, error);
				throw error;
			});
			slot.ready.catch(() => {});
		}
	}

	suspendPages() {
		if (this.closed) return;
		this.cancelWarmupSlot();
		this.pagesSuspended = true;
		this.rejectPrimaryPending(new DOMException("页面加载已取消", "AbortError"), true);
		for (const slot of this.slots) {
			if (slot.active) this.cancelSlot(slot, slot.active.requestID);
			slot.worker.pausePages(true);
		}
	}

	resumePages() {
		if (this.closed || !this.pagesSuspended) return;
		this.pagesSuspended = false;
		for (const slot of this.slots) {
			slot.worker.pausePages(this.pagesPaused);
			if (!slot.busy && slot.readyDone) this.scheduleSlotIdle(slot);
		}
		if (this.source) {
			this.dispatchPages();
			this.scheduleWarmupSlot();
		}
	}

	configurePages(source) {
		if (typeof source?.pageLayout === "number" && source.pageLayout > 0) this.pageLayout = source.pageLayout > 1 ? 2 : 1;
		const current = this.pageSource;
		const fonts = this.packSlotFonts(source?.fonts);
		const sameNames = JSON.stringify(source?.fontNames || []) === JSON.stringify(current?.fontNames || []);
		const sameCompatibility = JSON.stringify(source?.compatibility || null) === JSON.stringify(current?.compatibility || null);
		const sameFonts = current ? sameFontList(fonts, current.fonts) : false;
		const sameBase = Boolean(source && current && source.file === current.file && !!source.external === !!current.external && (source.document || 0) === current.document && (source.version || "") === current.version && source.revision === current.revision && sameNames);
		if (sameBase && source.annotations === current.annotations && sameFonts && sameCompatibility) {
			if (typeof source.pageCount === "number" && source.pageCount > 0) this.docPageCount = source.pageCount;
			if (this.pagesSuspended) this.resumePages();
			else this.scheduleWarmupSlot();
			return;
		}
		if (sameBase && this.slots.size > 0 && !this.closed) {
			if (typeof source.pageCount === "number" && source.pageCount > 0) this.docPageCount = source.pageCount;
			if (!sameCompatibility) this.broadcastSlotConfig("ofdgoSetCompatibility", [source.compatibility ? {...source.compatibility} : null]);
			if (!sameFonts || source.annotations !== current.annotations) this.broadcastSlotConfig("ofdgoConfigure", [fonts, source.annotations]);
			this.pageSource = {...source, fonts, document:source.document || 0, version:source.version || "", compatibility:source.compatibility ? {...source.compatibility} : null};
			this.source = {...this.pageSource, file: source.file instanceof Blob ? source.file : new Blob([source.file])};
			this.parallelism = engineScheduler.limit;
			if (this.pagesSuspended) this.resumePages();
			return;
		}
		this.invalidatePages();
		if (!source || this.closed) return;
		if (typeof source.pageCount === "number" && source.pageCount > 0) this.docPageCount = source.pageCount;
		this.pageSource = {...source, fonts, document:source.document || 0, version:source.version || "", compatibility:source.compatibility ? {...source.compatibility} : null};
		this.source = {...this.pageSource, file: source.file instanceof Blob ? source.file : new Blob([source.file])};
		this.parallelism = engineScheduler.limit;
		this.scheduleWarmupSlot();
	}

	setSource(file) {
		if (this.closed || !(file instanceof Blob)) return;
		this.primary.postMessage({type:"source", file});
		if (this.source) this.source.file = file;
		if (this.pageSource) this.pageSource.file = file;
		for (const slot of [...this.slots]) this.closeSlot(slot, undefined, true);
	}

	setForeground(foreground) {
		this.foreground = !!foreground;
		this.primary.setForeground(this.foreground);
		for (const slot of this.slots) slot.worker.setForeground(this.foreground);
		this.pausePages(!this.foreground);
		if (this.foreground) this.scheduleWarmupSlot();
	}

	pausePages(paused = true) {
		this.pagesPaused = !!paused;
		this.primary.pausePages(this.pagesPaused);
		const slotPaused = this.pagesPaused || this.pagesSuspended;
		for (const slot of this.slots) slot.worker.pausePages(slotPaused);
	}

	rejectPrimaryPending(error = new DOMException("页面加载已取消", "AbortError"), cancel = false) {
		if (!this.primaryPending.size) return;
		for (const [id, pending] of this.primaryPending) {
			if (cancel) {
				try { this.primary.postMessage({type:"cancel", id}); } catch {}
			}
			pending.reject(error);
		}
		this.primaryPending.clear();
	}

	invalidatePages(recycle = !this.closed) {
		this.cancelWarmupSlot();
		this.revision++;
		this.rejectPrimaryPending(new DOMException("页面加载已取消", "AbortError"), true);
		this.primaryPages.clear();
		this.sessionKnownFonts.clear();
		this.sessionKnownImages.clear();
		this.source = null;
		this.pageSource = null;
		this.pagesSuspended = false;
		this.slotBlockedForSource = false;
		this.parallelism = engineScheduler.limit;
		this.startupTime = 0;
		this.primary.pageTime = 0;
		this.primary.pageCount = 0;
		for (const slot of [...this.slots]) this.closeSlot(slot, undefined, recycle && !this.closed);
	}

	closeSlot(slot, error = new DOMException("页面加载已取消", "AbortError"), recycle = false) {
		if (!this.slots.delete(slot)) return;
		this.clearSlotIdle(slot);
		const wasBusy = Boolean(slot.active || slot.busy);
		if (slot.active) {
			const active = slot.active;
			if (active.primaryCallID != null) {
				const primaryCallID = active.primaryCallID;
				active.primaryCallID = null;
				const pending = this.primaryPending.get(primaryCallID);
				if (pending) {
					this.primaryPending.delete(primaryCallID);
					pending.reject(error);
				}
				try { this.primary.postMessage({type:"cancel", id:primaryCallID}); } catch {}
			}
			clearTimeout(active.timer);
			active.timer = 0;
			slot.active = null;
		}
		if (!recycle || wasBusy || !slot.readyDone || !recyclePageWorker(slot.worker)) slot.worker.terminate();
		for (const [id, request] of this.fontRequests) if (request.worker === slot.worker) this.fontRequests.delete(id);
		slot.rejectReady(error);
		for (const pending of slot.pending.values()) pending.reject(error);
		slot.pending.clear();
	}

	cancelSlot(slot, requestID) {
		const active = slot?.active;
		if (!active || active.requestID !== requestID || active.canceled) return;
		active.canceled = true;
		if (active.primaryCallID != null) {
			const primaryCallID = active.primaryCallID;
			active.primaryCallID = null;
			const pending = this.primaryPending.get(primaryCallID);
			if (pending) {
				this.primaryPending.delete(primaryCallID);
				pending.reject(new DOMException("页面加载已取消", "AbortError"));
			}
			try { this.primary.postMessage({type:"cancel", id:primaryCallID}); } catch {}
			return;
		}
		if (active.callID != null) {
			const callID = active.callID;
			try { slot.worker.postMessage({type:"cancel", id:callID}); } catch {}
			clearTimeout(active.timer);
			active.timer = setTimeout(() => {
				if (slot.active === active && this.slots.has(slot)) this.closeSlot(slot);
			}, 3000);
		} else {
			active.rejectReady?.(new DOMException("页面加载已取消", "AbortError"));
		}
	}

	createSlot(source) {
		const started = performance.now();
		const worker = createEngineWorker({page:true, url:this.workerURL});
		worker.setForeground(this.foreground);
		worker.pausePages(this.pagesPaused || this.pagesSuspended);
		const slot = {worker, pending: new Map(), busy: false, readyDone: false, idleTimer: 0, active: null, memory: Math.max(64 << 20, this.memory), pages:new Set(), lastPage:0};
		worker.reservation = slot.memory;
		worker.reclaim = () => {
			if (!slot.busy) {
				if (this.isLargeDocumentSource(this.source)) this.slotBlockedForSource = true;
				this.closeSlot(slot);
			}
		};
		const ready = new Promise((resolve, reject) => {
			slot.rejectReady = reject;
			worker.onmessage = ({data}) => {
				if (data.memory) slot.memory = data.memory;
				if (this.source) this.parallelism = engineScheduler.limit;
				if (data.type === "ready") { resolve(); return; }
				if (data.type === "exit") { this.closeSlot(slot, new Error("页面加载失败")); return; }
				if (data.type === "font") {
					const request = `${slot.worker.engineID}:${data.request}`;
					this.fontRequests.set(request, {worker:slot.worker, request:data.request});
					this.onmessage?.({data:{...data, id:slot.requestID, request, fromSlot:true}});
					return;
				}
				if (data.type) return;
				const request = slot.pending.get(data.id);
				if (!request || this.closed || !this.slots.has(slot)) {
					revokeResponseBlobImages(data.data);
					return;
				}
				slot.pending.delete(data.id);
				if (data.ok) request.resolve(data);
				else {
					revokeResponseBlobImages(data.data);
					request.reject(Object.assign(new Error(data.error), {code:data.code, name:data.canceled ? "AbortError" : "Error"}));
				}
			};
			worker.onerror = worker.onmessageerror = () => this.closeSlot(slot, new Error("页面加载失败"));
		});
		this.slots.add(slot);
		slot.ready = ready.then(async () => {
			if (source.compatibility) await this.callSlot(slot, "ofdgoSetCompatibility", [source.compatibility]);
			let opened = source.external
				? await this.callSlot(slot, "ofdgoOpenSource", [source.file, source.fonts, null, source.annotations, source.fontNames])
				: await this.callSlot(slot, "ofdgoOpen", [source.file, source.fonts, source.annotations]);
			if (source.external && (source.document || 0) !== (opened.data.documentIndex || 0)) {
				let loaded;
				do {
					if (!this.slots.has(slot)) return;
					loaded = await this.callSlot(slot, "ofdgoLoadSource", []);
				} while (!loaded.data?.done);
				opened = { ...loaded, data: loaded.data.doc || {} };
			}
			if ((source.document || 0) !== (opened.data.documentIndex || 0)) opened = await this.callSlot(slot, "ofdgoSelectDocument", [source.document]);
			if ((source.version || "") !== (opened.data.documentVersion || "")) await this.callSlot(slot, "ofdgoSelectVersion", [source.version || ""]);
			if (this.slots.has(slot)) {
				this.startupTime = performance.now() - started;
				slot.worker.reservation = 0;
				slot.readyDone = true;
				if (!slot.busy) this.scheduleSlotIdle(slot);
				this.dispatchPages();
			}
		}).catch(error => {
			if (this.slots.has(slot)) this.closeSlot(slot, error);
			throw error;
		});
		slot.ready.catch(() => {});
		return slot;
	}

	callSlot(slot, name, args, preload = false, onId = null) {
		return new Promise((resolve, reject) => {
			if (!this.slots.has(slot)) { reject(new DOMException("页面加载已取消", "AbortError")); return; }
			const id = --this.sequence;
			onId?.(id);
			slot.pending.set(id, {resolve, reject});
			try { slot.worker.postMessage({id, name, args, preload}); }
			catch (error) { slot.pending.delete(id); reject(error); }
		});
	}

	callPrimary(name, args, preload = false, priority = null, onId = null) {
		return new Promise((resolve, reject) => {
			if (this.closed) { reject(new DOMException("页面加载已取消", "AbortError")); return; }
			const id = --this.sequence;
			onId?.(id);
			this.primaryPending.set(id, {resolve, reject});
			const payload = {id, name, args, preload};
			if (typeof priority === "number") {
				payload.priority = priority;
				if (priority <= 2) engineScheduler.cancelActiveSource(this.primary.runtime, this.engineID);
			}
			try { this.primary.postMessage(payload); }
			catch (error) { this.primaryPending.delete(id); reject(error); }
		});
	}

	primaryBusyCount(excludeId = null) {
		let count = 0;
		const runtime = this.primary.runtime;
		if (runtime) {
			for (const op of runtime.operations.values()) {
				if (op.engineID === this.engineID && op.id === excludeId) continue;
				count++;
			}
			for (let i = 0; i < engineScheduler.queue.length; i++) {
				const task = engineScheduler.queue[i];
				if (task.worker !== runtime) continue;
				if (task.data.engineID === this.engineID && task.data.id === excludeId) continue;
				count++;
			}
		}
		return count;
	}

	findReadySlot(pageIndex = null) {
		if (pageIndex != null) {
			const preferred = [...this.slots].find(slot => slot.readyDone && !slot.busy && slot.pages.has(pageIndex));
			if (preferred) return preferred;
			return [...this.slots]
				.filter(slot => slot.readyDone && !slot.busy)
				.sort((a, b) => Math.abs(a.lastPage - pageIndex) - Math.abs(b.lastPage - pageIndex))[0] || null;
		}
		return [...this.slots].find(slot => slot.readyDone && !slot.busy) || null;
	}

	shouldSpawnSlot(data, busyCount) {
		if (!this.source || !this.foreground || this.pagesPaused || this.pagesSuspended || this.slotBlockedForSource) return false;
		if (this.slots.size >= Math.max(0, this.parallelism - 1)) return false;
		for (const slot of this.slots) {
			if (!slot.readyDone) return false;
		}
		if (engineScheduler.memory + Math.max(64 << 20, this.memory) > this.budget * 0.85 || engineScheduler.nearLinearHardLimit(192 << 20)) return false;
		const largeDoc = this.isLargeDocumentSource(this.source);
		if (largeDoc && this.slots.size > 0) return false;
		const avgPageTime = this.primary.pageTime || 0;
		const threshold = this.startupTime ? Math.min(480, Math.max(120, this.startupTime * 0.65)) : Math.min(360, Math.max(90, (this.primary.openTime || 160) * 0.4));
		const prio = operationPriority(data);
		if (largeDoc) {
			return busyCount >= 3 && prio <= 2 && avgPageTime >= 120 && (this.primary.pageCount || 0) >= 3 && avgPageTime * busyCount >= threshold * 1.5;
		}
		return busyCount >= 2 && (
			avgPageTime * busyCount >= threshold
			|| prio <= 2 && (avgPageTime >= 45 || (this.primary.pageCount || 0) >= 3 && avgPageTime >= 30 || busyCount >= 4)
			|| busyCount >= 3 && avgPageTime >= 28 && this.docPageCount >= SLOT_WARMUP_TWO_PAGE_MIN_PAGES
		);
	}

	pageSlot(data) {
		if (this.pagesSuspended) return null;
		if (this.primaryPages.has(data.args[0])) return null;
		const busyCount = this.primaryBusyCount(data.id);
		const preferred = [...this.slots].find(slot => slot.readyDone && !slot.busy && slot.pages.has(data.args[0]));
		if (preferred) return preferred;
		if (busyCount <= 0) return null;
		const readySlot = this.findReadySlot(data.args[0]);
		if (readySlot) return readySlot;
		if (this.shouldSpawnSlot(data, busyCount)) this.createSlot(this.source);
		return null;
	}

	dispatchPages() {
		if (this.closed || !this.source || !this.foreground || this.pagesPaused || this.pagesSuspended) return;
		const draining = engineScheduler.draining;
		engineScheduler.draining = true;
		try {
			const queued = engineScheduler.queue
				.filter(task => task.worker === this.primary.runtime && task.data.engineID === this.engineID)
				.sort((a, b) => a.order - b.order);
			const renderCandidates = [];
			const auxCandidates = [];
			for (const task of queued) {
				if (!READ_ONLY_OPERATIONS.has(task.data.name)) break;
				if (task.data.name === "ofdgoRenderPage") renderCandidates.push(task);
				else if (SLOT_AUX_READ_OPERATIONS.has(task.data.name)) auxCandidates.push(task);
			}
			renderCandidates.sort((a, b) => engineScheduler.priority(a) - engineScheduler.priority(b) || a.order - b.order);
			for (const task of renderCandidates) {
				if (this.requests.get(task.data.id) !== null) continue;
				if (this.primaryPages.has(task.data.args[0])) continue;
				let slot;
				try { slot = this.pageSlot(task.data); } catch { break; }
				if (!slot) break;
				const index = engineScheduler.queue.indexOf(task);
				if (index >= 0) engineScheduler.queue.splice(index, 1);
				this.primary.requests.delete(task.data.id);
				this.renderSlot(slot, task.data, task.transfer);
			}
			const remainingRender = renderCandidates.some(task => engineScheduler.queue.includes(task));
			if (!remainingRender && auxCandidates.length) {
				auxCandidates.sort((a, b) => engineScheduler.priority(a) - engineScheduler.priority(b) || a.order - b.order);
				for (const task of auxCandidates) {
					if (this.requests.get(task.data.id) !== null) continue;
					if (this.primaryBusyCount(task.data.id) <= 0) break;
					const slot = this.findReadySlot(task.data.name === "ofdgoPageText" || task.data.name === "ofdgoListPageObjects" ? task.data.args?.[0] : null);
					if (!slot) break;
					const index = engineScheduler.queue.indexOf(task);
					if (index >= 0) engineScheduler.queue.splice(index, 1);
					this.primary.requests.delete(task.data.id);
					this.renderSlot(slot, task.data, task.transfer);
				}
			}
		} finally { engineScheduler.draining = draining; }
	}

	postMessage(data, transfer) {
		if (this.closed) return;
		if (data.type === "font" && typeof data.request === "string") {
			const request = this.fontRequests.get(data.request);
			if (request) {
				this.fontRequests.delete(data.request);
				request.worker.postMessage({...data, request:request.request}, transfer);
			}
			return;
		}
		if (!data.type && data.preload && this.pagesPaused) {
			this.onmessage?.({data:{engineID:this.engineID, id:data.id, ok:false, canceled:true, error:"预加载已暂停"}});
			return;
		}
		if (data.type === "cancel") {
			const slot = this.requests.get(data.id);
			if (slot && slot !== this.primary) this.cancelSlot(slot, data.id);
			else this.primary.postMessage(data);
			return;
		}
		if (!data.type && !READ_ONLY_OPERATIONS.has(data.name)) {
			if (replacesSourceSession(data.name, data.args)) {
				engineScheduler.cancelSource(this.primary.runtime, this.engineID);
				this.docPageCount = 0;
			}
			if (SLOT_SYNC_OPERATIONS.has(data.name) && this.slots.size > 0) {
				this.broadcastSlotConfig(data.name, data.args);
			} else if (SLOT_SUSPEND_OPERATIONS.has(data.name)) {
				if (!(data.name === "ofdgoSetEditing" && data.args?.[0] === false)) this.suspendPages();
			} else if (data.name !== "ofdgoSaveSnapshot") {
				this.invalidatePages();
			}
		}
		const outbound = data.name === "ofdgoRenderPage" ? this.packRenderData(data) : data;
		if (outbound.name === "ofdgoRenderPage" && this.source && !this.pagesSuspended) {
			const slot = this.pageSlot(outbound);
			if (slot) {
				this.renderSlot(slot, outbound, transfer);
				return;
			}
			if (operationPriority(outbound) <= 2) {
				engineScheduler.cancelActiveSource(this.primary.runtime, this.engineID);
			}
			this.requests.set(outbound.id, null);
			this.primary.postMessage(outbound, transfer);
			return;
		}
		if (outbound.name === "ofdgoRenderPage" && operationPriority(outbound) <= 2) {
			engineScheduler.cancelActiveSource(this.primary.runtime, this.engineID);
		}
		if (SLOT_AUX_READ_OPERATIONS.has(outbound.name) && this.source && !this.pagesSuspended) {
			const hasPendingRender = engineScheduler.queue.some(task => task.worker === this.primary.runtime && task.data.engineID === this.engineID && task.data.name === "ofdgoRenderPage");
			if (!hasPendingRender && this.primaryBusyCount(outbound.id) > 0) {
				const slot = this.findReadySlot(outbound.name === "ofdgoPageText" || outbound.name === "ofdgoListPageObjects" ? outbound.args?.[0] : null);
				if (slot) {
					this.renderSlot(slot, outbound, transfer);
					return;
				}
			}
			this.requests.set(outbound.id, null);
			this.primary.postMessage(outbound, transfer);
			return;
		}
		this.primary.postMessage(outbound, transfer);
	}

	renderSlot(slot, data, transfer) {
		this.clearSlotIdle(slot);
		slot.busy = true;
		slot.requestID = data.id;
		const active = {requestID:data.id, callID:null, primaryCallID:null, canceled:false, timer:0, rejectReady:null};
		slot.active = active;
		this.requests.set(data.id, slot);
		const revision = this.revision;
		const isRender = data.name === "ofdgoRenderPage";
		let fallback = false;
		const ready = new Promise((resolve, reject) => {
			active.rejectReady = reject;
			slot.ready.then(resolve, reject);
		});
		ready.then(() => {
			active.rejectReady = null;
			if (active.canceled || revision !== this.revision) throw new DOMException("页面加载已取消", "AbortError");
			return this.callSlot(slot, data.name, data.args, !!data.preload, id => {
				active.callID = id;
			});
		}).then(async result => {
			active.callID = null;
			if (active.canceled || revision !== this.revision || this.closed) {
				revokeResponseBlobImages(result?.data);
				throw new DOMException("页面加载已取消", "AbortError");
			}
			if (isRender) {
				if (this.source?.external) {
					const annotations = typeof result.data?.annotations === "string"
						? (JSON.parse(result.data.annotations || "null") || [])
						: (result.data?.annotations || []);
					const hasLinks = Boolean(result.data?.links?.length);
					const hasAnnotations = Boolean(annotations.length);
					if (hasLinks || hasAnnotations) {
						try {
							const patch = await this.callPrimary(
								"ofdgoPageInteractions",
								[data.args[0], hasLinks, hasAnnotations],
								!!data.preload,
								operationPriority(data),
								id => { active.primaryCallID = id; },
							);
							active.primaryCallID = null;
							if (active.canceled || revision !== this.revision || this.closed) {
								revokeResponseBlobImages(result?.data);
								throw new DOMException("页面加载已取消", "AbortError");
							}
							if (hasLinks && patch?.data && "links" in patch.data) result.data.links = patch.data.links;
							if (hasAnnotations && patch?.data && "annotations" in patch.data) result.data.annotations = patch.data.annotations;
						} catch (patchError) {
							active.primaryCallID = null;
							if (active.canceled || revision !== this.revision || this.closed || patchError?.name === "AbortError") {
								revokeResponseBlobImages(result?.data);
								throw patchError?.name === "AbortError" ? patchError : new DOMException("页面加载已取消", "AbortError");
							}
							revokeResponseBlobImages(result?.data);
							this.primaryPages.add(data.args[0]);
							this.requests.set(data.id, this.primary);
							fallback = true;
							this.primary.postMessage(data, transfer);
							return;
						}
					}
				}
				materializeSlotBlobImages(result.data);
				this.recordDeliveredResources(result.data);
				slot.lastPage = data.args[0];
				slot.pages.delete(slot.lastPage);
				slot.pages.add(slot.lastPage);
				if (slot.pages.size > 16) slot.pages.delete(slot.pages.values().next().value);
			}
			if (!this.closed && this.onmessage) this.onmessage({data: {...result, engineID:this.engineID, id: data.id}});
			else revokeResponseBlobImages(result?.data);
		}).catch(error => {
			if (!this.closed && revision === this.revision && !active.canceled && error.name !== "AbortError") {
				this.closeSlot(slot, error);
				this.parallelism = Math.max(1, this.slots.size + 1);
				this.requests.set(data.id, this.primary);
				fallback = true;
				this.primary.postMessage(data, transfer);
				return;
			}
			if (!this.closed) this.onmessage?.({data: {engineID:this.engineID, id: data.id, ok: false, error: error.message, canceled: active.canceled || error.name === "AbortError"}});
		}).finally(() => {
			clearTimeout(active.timer);
			active.timer = 0;
			if (slot.active === active) {
				slot.active = null;
				slot.busy = false;
			}
			if (!fallback) this.requests.delete(data.id);
			slot.worker.reservation = 0;
			if (engineScheduler.nearLinearHardLimit() || engineScheduler.heapOverCount >= HEAP_EXCEED_STREAK_LIMIT && engineScheduler.memory > this.budget) {
				if (this.isLargeDocumentSource(this.source)) this.slotBlockedForSource = true;
				this.closeSlot(slot);
				this.parallelism = Math.max(1, this.slots.size + 1);
			} else if (this.slots.has(slot) && !slot.busy) {
				this.scheduleSlotIdle(slot);
			}
			this.dispatchPages();
			engineScheduler.drain();
		});
	}

	terminate() {
		if (this.closed) return;
		this.closed = true;
		this.invalidatePages();
		this.primary.terminate();
		this.requests.clear();
	}
}

class NativeFile {
	constructor(value) {
		Object.assign(this, value);
		if (value.handle) this.handle = new NativeHandle(nativeHost, value.handle);
		this.byteLength = this.size;
		this.type ||= "application/octet-stream";
		if (value.nativeFile) nativeHost?.resources?.register(this, {file: value.nativeFile}, this);
	}

	async arrayBuffer(signal) {
		const response = await fetch(this.url, {signal});
		if (!response.ok) throw new Error("读取文件失败");
		return response.arrayBuffer();
	}

	toJSON() {
		return {nativeFile:this.nativeFile, size:this.size, name:this.name};
	}

	async text() {
		return new TextDecoder().decode(await this.arrayBuffer());
	}
}

class NativeHandle {
	constructor(host, value) {
		this.host = host;
		Object.assign(this, value);
		if (value.nativeHandle) host?.resources?.register(this, {handle: value.nativeHandle}, this);
	}

	toJSON() {
		return {nativeHandle:this.nativeHandle, name:this.name, kind:this.kind};
	}

	async getFile() {
		return new NativeFile(await this.host.call("file", {handle:this.nativeHandle}));
	}

	async getFileHandle(name, options = {}) {
		return new NativeHandle(this.host, await this.host.call("child", {handle:this.nativeHandle, name, create:!!options.create, directory:false}));
	}

	async getDirectoryHandle(name, options = {}) {
		return new NativeHandle(this.host, await this.host.call("child", {handle:this.nativeHandle, name, create:!!options.create, directory:true}));
	}

	removeEntry(name, options = {}) {
		return this.host.call("remove", {handle:this.nativeHandle, name, recursive:!!options.recursive});
	}

	async createWritable() {
		const {writer} = await this.host.call("write.begin", {handle:this.nativeHandle});
		return {
			write: async (data, signal) => {
				signal?.throwIfAborted();
				if (data?.nativeFile) {
					await this.host.call("write.data", {writer, data}, signal);
					return;
				}
				if (data instanceof Blob && data.size > WRITE_CHUNK_BYTES) {
					for (let offset = 0; offset < data.size; offset += WRITE_CHUNK_BYTES) {
						signal?.throwIfAborted();
						await this.host.call("write.data", {writer, data:data.slice(offset, offset + WRITE_CHUNK_BYTES)}, signal);
					}
					return;
				}
				if (data instanceof ArrayBuffer || ArrayBuffer.isView(data)) {
					const bytes = data instanceof ArrayBuffer ? new Uint8Array(data) : new Uint8Array(data.buffer, data.byteOffset, data.byteLength);
					if (bytes.byteLength > WRITE_CHUNK_BYTES) {
						for (let offset = 0; offset < bytes.byteLength; offset += WRITE_CHUNK_BYTES) {
							signal?.throwIfAborted();
							await this.host.call("write.data", {writer, data:bytes.subarray(offset, offset + WRITE_CHUNK_BYTES)}, signal);
						}
						return;
					}
				}
				await this.host.call("write.data", {writer, data}, signal);
			},
			close: signal => this.host.call("write.commit", {writer}, signal),
			abort: () => this.host.call("write.abort", {writer}),
		};
	}
}

class NativeHost {
	constructor(bridge) {
		this.bridge = bridge;
		this.parallelism = 1;
		this.cacheBytes = 192 * 1024 * 1024;
		this.reading = 0;
		this.readSeq = 0;
		this.readQueue = [];
		this.rawCallUnsupported = false;
		this.launching = Promise.resolve();
		this.resources = typeof FinalizationRegistry === "function" ? new FinalizationRegistry(entry => {
			this.notify("release", entry);
		}) : null;
	}

	notify(name, value) {
		if (typeof this.bridge?.notify === "function") {
			try {
				this.bridge.notify(`ofdgo.host.${name}`, value);
				return Promise.resolve();
			} catch {}
		}
		return this.bridge.call(`ofdgo.host.${name}`, value).catch(() => {});
	}

	async unpackNativePayload(value, signal) {
		if (!value || typeof value !== "object" || typeof value.__nativePayloadUrl !== "string" || !value.__nativePayloadUrl) return value;
		const url = value.__nativePayloadUrl;
		let consumed = false;
		let unpacked = null;
		try {
			signal?.throwIfAborted();
			const response = await fetch(url, { signal });
			if (!response.ok) throw new Error("读取数据失败");
			consumed = true;
			unpacked = await response.json();
			if (signal?.aborted) {
				const stale = unpacked;
				unpacked = null;
				await this.release(stale, { temporaryOnly: true }).catch(() => {});
				signal.throwIfAborted();
			}
			return unpacked;
		} catch (error) {
			if (!consumed) this.notify("release", { payloadUrl: url });
			else if (unpacked) this.release(unpacked, { temporaryOnly: true }).catch(() => {});
			throw error;
		}
	}

	async call(name, value, signal) {
		if (!signal && ONE_WAY_HOST_METHODS.has(name)) return this.notify(name, value);
		const result = await this.bridge.call(`ofdgo.host.${name}`, value, { signal });
		if (name === "release") return result;
		return this.unpackNativePayload(result, signal);
	}

	async callRaw(name, value, signal) {
		const response = await this.bridge.callRaw(`ofdgo.host.${name}`, value, { signal });
		const contentType = (response.headers.get("Content-Type") || "").toLowerCase();
		if (contentType.includes("application/octet-stream")) {
			const buf = await response.arrayBuffer();
			if (buf.byteLength < 4) {
				signal?.throwIfAborted();
				throw new Error("响应帧格式无效");
			}
			const metaLen = new DataView(buf).getUint32(0, true);
			if (4 + metaLen > buf.byteLength) {
				signal?.throwIfAborted();
				throw new Error("响应帧长度越界");
			}
			const meta = JSON.parse(utf8Decoder.decode(new Uint8Array(buf, 4, metaLen)));
			if (signal?.aborted) {
				await this.release(meta, { temporaryOnly: true }).catch(() => {});
				signal.throwIfAborted();
			}
			const dataBase = 4 + metaLen;
			const binKind = typeof meta?.__bin === "string" ? meta.__bin : "";
			if ("__bin" in (meta || {})) delete meta.__bin;
			const binPack = Array.isArray(meta?.__binPack) ? meta.__binPack : null;
			if ("__binPack" in (meta || {})) delete meta.__binPack;
			if (meta?.ok) {
				if (binKind) {
					if (binKind === "bitmap") {
						if (!meta.data || typeof meta.data !== "object") meta.data = {};
						meta.data.bitmapBytes = new Uint8Array(buf, dataBase);
						meta.data.bitmapLength = meta.data.bitmapBytes.byteLength;
						meta.data.bitmapMode = true;
						if (typeof meta.data.svg !== "string") meta.data.svg = "";
					} else if (binKind === "richTextFonts" && Array.isArray(meta.data)) {
						for (let i = 0; i < meta.data.length; i++) {
							const entry = meta.data[i];
							if (!entry || typeof entry.offset !== "number" || typeof entry.length !== "number") continue;
							const start = dataBase + entry.offset;
							if (entry.length > 0 && start >= dataBase && start + entry.length <= buf.byteLength) {
								entry.data = new Uint8Array(buf.slice(start, start + entry.length));
							} else {
								entry.data = new Uint8Array(0);
							}
							delete entry.offset;
							delete entry.length;
						}
					} else if (binKind === "blob") {
						if (!meta.data || typeof meta.data !== "object") meta.data = {};
						meta.data.blob = new Blob([new Uint8Array(buf, dataBase)], { type: meta.data.mime || "application/octet-stream" });
					} else {
						if (!meta.data || typeof meta.data !== "object") meta.data = {};
						meta.data[binKind] = new Uint8Array(buf, dataBase);
					}
				}
				if (binPack) {
					if (!meta.data || typeof meta.data !== "object") meta.data = {};
					for (let i = 0; i < binPack.length; i++) {
						const item = binPack[i];
						if (!item || typeof item.key !== "string" || typeof item.offset !== "number" || typeof item.length !== "number") continue;
						const start = dataBase + item.offset;
						if (item.length < 0 || start < dataBase || start + item.length > buf.byteLength) continue;
						const slice = item.length > 0 ? new Uint8Array(buf, start, item.length) : new Uint8Array(0);
						if (typeof item.list === "string" && item.list) {
							const list = meta.data[item.list];
							if (Array.isArray(list) && typeof item.index === "number" && list[item.index] && typeof list[item.index] === "object") {
								list[item.index][item.key] = slice;
							}
						} else if (Array.isArray(meta.data) && typeof item.index === "number" && meta.data[item.index] && typeof meta.data[item.index] === "object") {
							meta.data[item.index][item.key] = slice;
						} else if (item.index == null) {
							meta.data[item.key] = slice;
						}
					}
				}
				if (!binKind && !binPack && meta.data && typeof meta.data === "object") {
					meta.data.svg = utf8Decoder.decode(new Uint8Array(buf, dataBase));
				}
			}
			return meta;
		}
		if (contentType.includes("application/json")) {
			const parsed = await response.json();
			if (signal?.aborted) {
				await this.release(parsed, { temporaryOnly: true }).catch(() => {});
				signal.throwIfAborted();
			}
			return parsed;
		}
		const text = await response.text();
		if (signal?.aborted) {
			if (text) {
				try {
					await this.release(JSON.parse(text), { temporaryOnly: true }).catch(() => {});
				} catch {}
			}
			signal.throwIfAborted();
		}
		return text ? JSON.parse(text) : null;
	}

	async readResource(file, signal, priority = 3) {
		let acquired = false;
		try {
			signal?.throwIfAborted();
			if (this.reading >= this.parallelism) await new Promise((resolve, reject) => {
				const entry = {
					priority,
					order: ++this.readSeq,
					next: () => {
						signal?.removeEventListener("abort", cancel);
						acquired = true;
						resolve();
					},
				};
				const cancel = () => {
					const index = this.readQueue.indexOf(entry);
					if (index >= 0) this.readQueue.splice(index, 1);
					reject(signal.reason);
				};
				this.readQueue.push(entry);
				signal?.addEventListener("abort", cancel, {once:true});
			});
			else {
				this.reading++;
				acquired = true;
			}
			signal?.throwIfAborted();
			return await file.arrayBuffer(signal);
		} finally {
			this.resources?.unregister(file);
			if (acquired) {
				if (this.readQueue.length) {
					let best = 0;
					for (let index = 1; index < this.readQueue.length; index++) {
						const candidate = this.readQueue[index], current = this.readQueue[best];
						if (candidate.priority < current.priority || candidate.priority === current.priority && candidate.order < current.order) best = index;
					}
					const [entry] = this.readQueue.splice(best, 1);
					entry.next();
				} else this.reading--;
			}
			this.notify("release", {file:file.nativeFile});
		}
	}

	async readPayload(target, urlField, valueField, parseJSON, signal) {
		const url = target[urlField];
		let consumed = false;
		try {
			signal?.throwIfAborted();
			const response = await fetch(url, {signal});
			if (!response.ok) throw new Error("读取数据失败");
			consumed = true;
			const text = await response.text();
			signal?.throwIfAborted();
			target[valueField] = parseJSON ? (text ? JSON.parse(text) : []) : text;
			delete target[urlField];
		} catch (error) {
			if (target[urlField] === url) {
				delete target[urlField];
				if (!consumed) this.notify("release", {payloadUrl:url});
			}
			throw error;
		}
	}

	async loadDeferredPayloads(target, fields = ["textUrl", "annotationsUrl"], signal = null) {
		if (!target || typeof target !== "object") return false;
		const wanted = new Set(fields);
		const reads = [];
		for (let i = 0; i < PAYLOAD_URL_FIELDS.length; i++) {
			const spec = PAYLOAD_URL_FIELDS[i];
			if (!wanted.has(spec[0])) continue;
			const url = target[spec[0]];
			if (typeof url === "string" && url.startsWith("/__native/payload/")) {
				reads.push(this.readPayload(target, spec[0], spec[1], spec[2], signal));
			}
		}
		if (!reads.length) return false;
		const results = await Promise.allSettled(reads);
		const failed = results.find(result => result.status === "rejected");
		if (failed) throw failed.reason;
		return true;
	}

	async decode(value, signal, priority = 3, options = null) {
		value = await this.unpackNativePayload(value, signal);
		if (!value || typeof value !== "object" || value instanceof Blob || value instanceof ArrayBuffer || ArrayBuffer.isView(value)) return value;
		if (value.data && typeof value.data === "object" && typeof value.data.__nativePayloadUrl === "string") {
			value.data = await this.unpackNativePayload(value.data, signal);
		}
		const deferPayloads = Boolean(options?.deferPayloads);
		const markDeferredPayloads = target => {
			if (!target || typeof target !== "object") return;
			if (typeof target.textUrl === "string" && target.textUrl.startsWith("/__native/payload/")
				|| typeof target.annotationsUrl === "string" && target.annotationsUrl.startsWith("/__native/payload/")) {
				target.textDeferred = true;
			}
		};
		if (value.hasNativeFile === false || options?.pureJSON && value.hasNativeFile !== true) {
			if (deferPayloads) {
				markDeferredPayloads(value);
				if (value.data && typeof value.data === "object") markDeferredPayloads(value.data);
				return value;
			}
			let reads = null;
			const scanPayloads = target => {
				for (let i = 0; i < PAYLOAD_URL_FIELDS.length; i++) {
					const spec = PAYLOAD_URL_FIELDS[i];
					const url = target[spec[0]];
					if (typeof url === "string" && url.startsWith("/__native/payload/")) {
						(reads ||= []).push(this.readPayload(target, spec[0], spec[1], spec[2], signal));
					}
				}
			};
			scanPayloads(value);
			if (value.data && typeof value.data === "object") scanPayloads(value.data);
			if (!reads) return value;
			const results = await Promise.allSettled(reads);
			const failed = results.find(result => result.status === "rejected");
			if (failed) throw failed.reason;
			return value;
		}
		let reads = null;
		const visit = (item, parent, key) => {
			if (!item || typeof item !== "object" || item instanceof Blob || item instanceof ArrayBuffer || ArrayBuffer.isView(item)) return;
			if (item.nativeFile) {
				const file = new NativeFile(item);
				const field = parent && !Array.isArray(parent) ? key : "";
				if (field === "file") {
					if (parent) parent[key] = file;
					else value = file;
				} else {
					const isBlob = field === "blob";
					const type = item.type;
					(reads ||= []).push(this.readResource(file, signal, priority).then(bytes => {
						const resolved = isBlob ? new Blob([bytes], {type}) : new Uint8Array(bytes);
						if (parent) parent[key] = resolved;
						else value = resolved;
					}));
				}
				return;
			}
			if (Array.isArray(item)) {
				for (let i = 0; i < item.length; i++) {
					const content = item[i];
					if (content && typeof content === "object") visit(content, item, i);
				}
				return;
			}
			if (deferPayloads) {
				markDeferredPayloads(item);
			} else {
				for (let i = 0; i < PAYLOAD_URL_FIELDS.length; i++) {
					const spec = PAYLOAD_URL_FIELDS[i];
					const url = item[spec[0]];
					if (typeof url === "string" && url.startsWith("/__native/payload/")) {
						(reads ||= []).push(this.readPayload(item, spec[0], spec[1], spec[2], signal));
					}
				}
			}
			for (const child in item) {
				if (!Object.prototype.hasOwnProperty.call(item, child) || SKIP_DECODE_FIELDS.has(child)) continue;
				const content = item[child];
				if (content && typeof content === "object") visit(content, item, child);
			}
		};
		visit(value, null, "");
		if (!reads) return value;
		const results = await Promise.allSettled(reads);
		const failed = results.find(result => result.status === "rejected");
		if (failed) throw failed.reason;
		return value;
	}

	async release(value, options = {}, visited = new Set()) {
		if (!value || typeof value !== "object" || value instanceof Blob || value instanceof ArrayBuffer || ArrayBuffer.isView(value) || value === this || visited.has(value)) return;
		visited.add(value);
		const temporaryOnly = !!options.temporaryOnly;
		const includeHandle = options.includeHandle !== false;
		const exclude = options.exclude;
		if (typeof value.__nativePayloadUrl === "string" && value.__nativePayloadUrl) {
			const url = value.__nativePayloadUrl;
			delete value.__nativePayloadUrl;
			if (url.startsWith("blob:")) URL.revokeObjectURL(url);
			else this.notify("release", {payloadUrl:url});
		}
		if (typeof value.svgUrl === "string" && value.svgUrl) {
			if (value.svgUrl.startsWith("blob:")) URL.revokeObjectURL(value.svgUrl);
			else this.notify("release", {svgUrl:value.svgUrl});
		}
		for (let i = 0; i < PAYLOAD_URL_FIELDS.length; i++) {
			const url = value[PAYLOAD_URL_FIELDS[i][0]];
			if (typeof url === "string" && url) {
				if (url.startsWith("blob:")) URL.revokeObjectURL(url);
				else this.notify("release", {payloadUrl:url});
			}
		}
		if (value.nativeHandle) {
			if (!temporaryOnly && !exclude?.has(value.nativeHandle)) {
				this.resources?.unregister(value);
				this.notify("release", {handle:value.nativeHandle});
			}
			return;
		}
		if (value.nativeFile) {
			if ((!temporaryOnly || value.temporary) && !exclude?.has(value.nativeFile)) {
				this.resources?.unregister(value);
				this.notify("release", {file:value.nativeFile});
			}
			if (!temporaryOnly && includeHandle && value.handle?.nativeHandle && !exclude?.has(value.handle.nativeHandle)) {
				this.resources?.unregister(value.handle);
				this.notify("release", {handle:value.handle.nativeHandle});
			}
			return;
		}
		if (Array.isArray(value)) {
			for (let i = 0; i < value.length; i++) {
				const item = value[i];
				if (item && typeof item === "object") await this.release(item, options, visited);
			}
			return;
		}
		for (const key in value) {
			if (!Object.prototype.hasOwnProperty.call(value, key) || SKIP_DECODE_FIELDS.has(key)) continue;
			const item = value[key];
			if (item && typeof item === "object") await this.release(item, options, visited);
		}
	}

	worker() {
		const host = this;
		let closed = false;
		let unsubscribe;
		let pending = Promise.resolve();
		let termination = null;
		let activeReads = 0;
		let readOrder = 0;
		let writeEpoch = 0;
		const readers = new Set();
		const bgReaders = new Set();
		const readQueue = [];
		const requests = new Map();
		const completions = new Map();
		const emit = data => {
			if (data.type === "result") { completions.get(data.id)?.(data.result); return; }
			if (!closed) worker.onmessage?.({data:{...data, engineID:worker.engineID}});
		};
		const abortPreloads = (reason, maxEpoch = Infinity) => {
			for (let i = readQueue.length - 1; i >= 0; i--) {
				const entry = readQueue[i];
				if (entry.preload && entry.epoch <= maxEpoch) {
					readQueue.splice(i, 1);
					entry.reject(new DOMException(reason, "AbortError"));
				}
			}
			for (const request of requests.values()) {
				if (request.preload && request.epoch <= maxEpoch) request.controller.abort(new DOMException(reason, "AbortError"));
			}
		};
		const drainReads = () => {
			const baseLimit = Math.max(2, host.parallelism + 2);
			while (readQueue.length) {
				let best = 0;
				for (let i = 1; i < readQueue.length; i++) {
					const a = readQueue[i], b = readQueue[best];
					const aBeforeWrite = a.epoch < writeEpoch, bBeforeWrite = b.epoch < writeEpoch;
					if (aBeforeWrite !== bBeforeWrite) {
						if (aBeforeWrite) best = i;
						continue;
					}
					if (a.priority < b.priority || a.priority === b.priority && a.order < b.order) best = i;
				}
				const next = readQueue[best];
				const limit = next.priority <= 2 || next.epoch < writeEpoch ? baseLimit + 2 : baseLimit;
				if (activeReads >= limit) break;
				readQueue.splice(best, 1);
				activeReads++;
				next.start();
			}
		};
		const acquireReadSlot = (data, controller, priority, epoch) => {
			if (closed) return Promise.reject(new DOMException("会话已关闭", "AbortError"));
			if (data.preload && worker.pagesPaused) return Promise.reject(new DOMException("预加载已暂停", "AbortError"));
			if (controller.signal.aborted) return Promise.reject(controller.signal.reason || new DOMException("操作已取消", "AbortError"));
			const baseLimit = Math.max(2, host.parallelism + 2);
			const limit = priority <= 2 || epoch < writeEpoch ? baseLimit + 2 : baseLimit;
			if (!readQueue.length && activeReads < limit) {
				activeReads++;
				return Promise.resolve();
			}
			return new Promise((resolve, reject) => {
				const entry = {
					id: data.id,
					priority,
					preload: !!data.preload,
					epoch,
					order: ++readOrder,
					start: () => {
						controller.signal.removeEventListener("abort", onAbort);
						resolve();
					},
					reject: error => {
						controller.signal.removeEventListener("abort", onAbort);
						reject(error);
					},
				};
				const onAbort = () => {
					const idx = readQueue.indexOf(entry);
					if (idx >= 0) {
						readQueue.splice(idx, 1);
						reject(controller.signal.reason || new DOMException("操作已取消", "AbortError"));
					}
				};
				controller.signal.addEventListener("abort", onAbort, {once:true});
				readQueue.push(entry);
				drainReads();
			});
		};
		const releaseReadSlot = () => {
			activeReads = Math.max(0, activeReads - 1);
			drainReads();
		};
		const ready = host.call("engine.open", {}).then(({engine, parallelism, cacheBytes}) => {
			worker.engineID = engine;
			if (closed) return engine;
			host.parallelism = Math.max(1, parallelism || 1);
			host.cacheBytes = cacheBytes || host.cacheBytes;
			unsubscribe = host.bridge.on(`ofdgo.engine.${engine}`, emit);
			emit({type:"ready"});
			drainReads();
			return engine;
		}).catch(error => { if (!closed) worker.onerror?.({message:error.message}); throw error; });
		const worker = {
			engineID:null,
			foreground:true,
			pagesPaused:false,
			onmessage:null,
			onerror:null,
			get closed() { return closed; },
			configurePages() {},
			setPageLayout() {},
			evictResources() {},
			setForeground(foreground) {
				worker.foreground = !!foreground;
				worker.pausePages(!worker.foreground);
			},
			pausePages(paused = true) {
				worker.pagesPaused = !!paused;
				if (worker.pagesPaused) abortPreloads("预加载已暂停");
				else drainReads();
			},
			postMessage(data) {
				if (closed) return;
				if (data.type === "cancel") {
					requests.get(data.id)?.controller.abort(new DOMException("操作已取消", "AbortError"));
					return;
				}
				if (data.type === "font") return;
				const parallel = isReadOnlyOperation(data.name);
				const isSpeculativePreload = parallel && data.preload === true;
				const isBgSnapshot = parallel && !isSpeculativePreload && (BACKGROUND_SNAPSHOT_OPERATIONS.has(data.name) || data.background === true);
				if (isSpeculativePreload && worker.pagesPaused) {
					emit({id:data.id, ok:false, canceled:true, error:"预加载已暂停"});
					return;
				}
				const replacesDoc = replacesSourceSession(data.name, data.args);
				let abortBeforeEpoch = -1;
				if (!parallel && data.name !== "ofdgoSaveSnapshot") {
					abortBeforeEpoch = writeEpoch;
					writeEpoch++;
					abortPreloads("操作已取消", abortBeforeEpoch);
				}
				if (replacesDoc) {
					for (const request of requests.values()) {
						if (request.name === "ofdgoLoadSource") request.controller.abort();
					}
				}
				const controller = new AbortController();
				const priority = operationPriority(data);
				const preload = isSpeculativePreload;
				const epoch = writeEpoch;
				const needsReadSlot = parallel && (HEAVY_READ_OPERATIONS.has(data.name) || preload);
				requests.set(data.id, {controller, name:data.name, preload, priority, epoch});
				const barrier = parallel
					? pending
					: replacesDoc
						? Promise.all([pending, ...readers, ...bgReaders])
						: Promise.all([pending, ...readers]);
				const operation = barrier.then(async () => {
					if (abortBeforeEpoch >= 0) abortPreloads("操作已取消", abortBeforeEpoch);
					let slotHeld = false;
					try {
						if (needsReadSlot) {
							await acquireReadSlot({...data, preload}, controller, priority, epoch);
							slotHeld = true;
						}
						const engine = await ready;
						if (closed) return;
						if (preload && worker.pagesPaused) throw new DOMException("预加载已暂停", "AbortError");
						controller.signal.throwIfAborted();
						const args = {engine, id:data.id, name:data.name, args:data.args};
						let result;
						if (data.name === "ofdgoConvertFile" || data.name === "ofdgoPackFiles") {
							const completed = new Promise(resolve => completions.set(data.id, resolve));
							const cancel = () => host.notify("engine.cancel", {engine, id:data.id});
							controller.signal.addEventListener("abort", cancel, {once:true});
							try {
								await host.call("engine.start", args);
								if (controller.signal.aborted) cancel();
								result = await completed;
								await host.call("engine.finish", {engine, id:data.id});
							} finally {
								controller.signal.removeEventListener("abort", cancel);
								completions.delete(data.id);
							}
						} else if (typeof host.bridge.callRaw === "function" && !host.rawCallUnsupported && RAW_CALL_OPERATIONS.has(data.name)) {
							try {
								result = await host.callRaw("engine.callRaw", args, controller.signal);
							} catch (err) {
								if (!controller.signal.aborted && /unknown method/i.test(String(err?.message || ""))) {
									host.rawCallUnsupported = true;
									result = await host.call("engine.call", args, controller.signal);
								} else {
									throw err;
								}
							}
						} else result = await host.call("engine.call", args, controller.signal);
						if (closed) { await host.release(result, {temporaryOnly:true}); return; }
						let decoded;
						try {
							controller.signal.throwIfAborted();
							const isRenderPage = data.name === "ofdgoRenderPage";
							const deferPayloads = Boolean(isRenderPage && (data.deferPayloads || data.args?.[10] === true || data.args?.[6] === true));
							const decodeOptions = isRenderPage
								? { deferPayloads }
								: PURE_JSON_OPERATIONS.has(data.name) ? { pureJSON: true } : null;
							decoded = await host.decode(result, controller.signal, priority, decodeOptions);
							controller.signal.throwIfAborted();
						}
						catch (error) { await host.release(result, {temporaryOnly:true}); throw error; }
						if (closed) { await host.release(result, {temporaryOnly:true}); return; }
						const wrapNativeFontItem = item => {
							if (!item || typeof item !== "object") return item;
							if (item.file) {
								const { file, ...font } = item;
								return { ...font, nativeFile: file instanceof NativeFile ? file : new NativeFile(file) };
							}
							if (item.nativeFile && !(item.nativeFile instanceof NativeFile) && typeof item.nativeFile === "object") {
								return { ...item, nativeFile: new NativeFile(item.nativeFile) };
							}
							return item;
						};
						if (data.name === "ofdgoMatchNativeLocalFonts" && Array.isArray(decoded?.data?.fonts)) {
							decoded.data.fonts = decoded.data.fonts.map(wrapNativeFontItem);
						} else if (data.name === "ofdgoOpen" && decoded?.data?.matchedNativeFonts) {
							const matched = decoded.data.matchedNativeFonts;
							if (Array.isArray(matched)) {
								decoded.data.matchedNativeFonts = matched.map(wrapNativeFontItem);
							} else if (Array.isArray(matched.fonts)) {
								matched.fonts = matched.fonts.map(wrapNativeFontItem);
							}
						}
						emit({id:data.id, ...decoded});
					} finally {
						if (slotHeld) releaseReadSlot();
					}
				}).catch(error => emit({id:data.id, ok:false, error:error.message, code:error.code, canceled:error.name === "AbortError"})).finally(() => requests.delete(data.id));
				if (parallel && !isSpeculativePreload) {
					if (isBgSnapshot) {
						bgReaders.add(operation);
						operation.finally(() => bgReaders.delete(operation));
					} else {
						readers.add(operation);
						operation.finally(() => readers.delete(operation));
					}
				} else if (!parallel && data.name !== "ofdgoSaveSnapshot") pending = operation;
			},
			terminate() {
				if (closed) return termination;
				closed = true;
				for (let i = readQueue.length - 1; i >= 0; i--) {
					readQueue[i].reject(new DOMException("会话已关闭", "AbortError"));
				}
				readQueue.length = 0;
				for (const request of requests.values()) request.controller.abort();
				termination = ready.then(engine => host.call("engine.close", {engine})).catch(() => {}).finally(async () => {
					unsubscribe?.();
					for (const resolve of completions.values()) resolve({ok:false, canceled:true, error:"会话已关闭"});
					completions.clear();
				});
				return termination;
			},
		};
		ready.catch(() => {});
		return worker;
	}

	async savePicker(options) {
		return new NativeHandle(this, await this.call("save", options));
	}

	async directoryPicker() {
		return new NativeHandle(this, await this.call("directory", {}));
	}

	async createTempDirectory() {
		return new NativeHandle(this, await this.call("temp.directory", {}));
	}

	removeTempDirectory(dir) {
		if (!dir) return Promise.resolve();
		return this.call("temp.remove", { id: dir.nativeHandle || dir });
	}

	async fonts() {
		return (await this.call("fonts", {})).map(({file, ...font}) => ({...font, nativeFile:new NativeFile(file)}));
	}

	async defaultFont(families, text) {
		const res = await this.call("fonts.default", { families, text });
		return typeof res?.index === "number" ? res.index : -1;
	}

	async start(onFiles, onError) {
		this.bridge.on("ofdgo.launch", values => {
			this.launching = this.launching.then(async () => {
				try { await onFiles(values.map(value => new NativeFile(value)), true); }
				finally { await this.call("launch.done", {}); }
			}).catch(onError);
		});
		this.bridge.on("ofdgo.files", async values => {
			try { await onFiles(values.map(value => new NativeFile(value))); }
			catch (error) { onError(error); }
		});
		this.bridge.on("ofdgo.error", message => onError(new Error(message)));
		const title = document.querySelector("title");
		if (title) new MutationObserver(() => this.notify("title", {title:document.title})).observe(title, {childList:true});
		await this.call("ready", {});
	}

	async waitLaunch() {
		while (true) {
			const pending = this.launching;
			await pending;
			if (this.launching === pending) return;
		}
	}

	async discardFiles(files) {
		await Promise.all(files.filter(file => file.drop && file.nativeFile).map(file => this.notify("drop.release", {file:file.nativeFile})));
	}

	installFileInputs(onError) {
		let opening = false;
		document.addEventListener("click", async event => {
			const input = event.target;
			if (!(input instanceof HTMLInputElement) || input.type !== "file" || input.disabled) return;
			event.preventDefault();
			if (opening) return;
			opening = true;
			try {
				const files = (await this.call("open", {multiple:input.multiple, directory:input.webkitdirectory, accept:input.accept})).map(value => new NativeFile(value));
				if (!files.length) { input.dispatchEvent(new Event("cancel", {bubbles:true})); return; }
				setInputFiles(input, files);
				input.dispatchEvent(new Event("input", {bubbles:true}));
				input.dispatchEvent(new Event("change", {bubbles:true}));
			} catch (error) {
				if (error.name === "AbortError") input.dispatchEvent(new Event("cancel", {bubbles:true}));
				else onError(error);
			} finally {
				opening = false;
			}
		}, true);
	}

	async download(data, mime, name, signal) {
		const handle = await this.savePicker({suggestedName:name});
		try {
			const writer = await handle.createWritable();
			try { await writer.write(data, signal); await writer.close(signal); }
			catch (error) { await writer.abort().catch(() => {}); throw error; }
		} finally {
			await this.release(handle);
		}
	}
}

export const nativeHost = globalThis.guigo ? new NativeHost(globalThis.guigo) : null;

export function engineLimits() {
	engineScheduler ||= new BrowserScheduler();
	return {parallelism: engineScheduler.capacity, memoryBytes: engineScheduler.budget};
}

export function createEngineWorker(options = {}) {
	if (nativeHost) return nativeHost.worker();
	if (options.page) return acquireIdlePageWorker(options.url) || new BrowserWorker(options);
	if (options.batch) return new BrowserWorker(options);
	if (options.primary) return new BrowserSession(options);
	return new BrowserEngine(options);
}

export async function documentBytes(file) {
	if (file?.nativeFile) return file;
	if (!nativeHost && file instanceof File) return file;
	if (file instanceof Blob) return new Response(file.stream()).blob();
	return new Uint8Array(await file.arrayBuffer());
}

function sanitizeSavePickerOptions(options) {
	if (!options || typeof options !== "object" || !Array.isArray(options.types)) return options;
	const types = options.types.map(entry => {
		if (!entry || typeof entry !== "object" || !entry.accept || typeof entry.accept !== "object") return entry;
		const accept = {};
		for (const [rawMime, exts] of Object.entries(entry.accept)) {
			const mime = String(rawMime).split(";")[0].trim();
			if (!mime) continue;
			if (!accept[mime]) {
				accept[mime] = Array.isArray(exts) ? [...exts] : exts;
			} else if (Array.isArray(accept[mime]) && Array.isArray(exts)) {
				for (const ext of exts) {
					if (!accept[mime].includes(ext)) accept[mime].push(ext);
				}
			}
		}
		return { ...entry, accept };
	});
	return { ...options, types };
}

export function saveFilePicker(options) {
	if (nativeHost) return nativeHost.savePicker(options);
	return window.showSaveFilePicker ? window.showSaveFilePicker(sanitizeSavePickerOptions(options)) : null;
}

export function directoryPicker() {
	return nativeHost ? nativeHost.directoryPicker() : window.showDirectoryPicker({mode:"readwrite"});
}

let aiStreamSeq = 0;
let aiEventBound = false;
const aiStreamListeners = new Map();

function ensureNativeAIEvents() {
	if (aiEventBound) return;
	aiEventBound = true;
	nativeHost.bridge.on("ofdgo.intelligence", payload => {
		const handler = payload?.id ? aiStreamListeners.get(payload.id) : null;
		if (handler) handler(payload);
	});
}

function fetchInit(req, signal) {
	const method = req.method || "POST";
	return {
		method,
		headers: req.headers || {},
		body: method.toUpperCase() === "GET" ? undefined : (req.body || ""),
		signal,
	};
}

export async function aiFetch(req, signal) {
	if (nativeHost) {
		return await nativeHost.call("intelligence.fetch", {
			url: req.url,
			method: req.method || "POST",
			headers: req.headers || {},
			body: req.body || "",
		}, signal);
	}
	const resp = await fetch(req.url, fetchInit(req, signal));
	return {
		status: resp.status,
		ok: resp.ok,
		body: await resp.text(),
	};
}

const AI_STREAM_IDLE_TIMEOUT_MS = 120000;

function parseRetryAfterHeaderMs(raw) {
	const s = String(raw || "").trim();
	if (!s) return 0;
	const secs = Number(s);
	if (Number.isFinite(secs) && secs > 0) return Math.min(60000, Math.round(secs * 1000));
	const ts = Date.parse(s);
	if (Number.isFinite(ts)) {
		const diff = ts - Date.now();
		if (diff > 0) return Math.min(60000, diff);
	}
	return 0;
}

export async function aiStream(req, onLine, signal) {
	if (nativeHost) {
		ensureNativeAIEvents();
		const id = `ai-${++aiStreamSeq}`;
		return await new Promise((resolve, reject) => {
			let settled = false;
			const cleanup = () => {
				aiStreamListeners.delete(id);
				signal?.removeEventListener("abort", onAbort);
			};
			const finish = (err = null) => {
				if (settled) return;
				settled = true;
				cleanup();
				if (err) reject(err);
				else resolve();
			};
			const onAbort = () => {
				nativeHost.notify("intelligence.cancel", { id });
				finish(new DOMException("已中止请求", "AbortError"));
			};
			if (signal?.aborted) {
				finish(new DOMException("已中止请求", "AbortError"));
				return;
			}
			signal?.addEventListener("abort", onAbort, { once: true });
			aiStreamListeners.set(id, payload => {
				if (settled) return;
				if (payload.type === "lines" && Array.isArray(payload.lines)) {
					try {
						for (const line of payload.lines) {
							if (settled) break;
							onLine(line || "");
						}
					} catch (err) {
						nativeHost.notify("intelligence.cancel", { id });
						finish(err);
					}
				} else if (payload.type === "line") {
					try { onLine(payload.line || ""); } catch (err) { nativeHost.notify("intelligence.cancel", { id }); finish(err); }
				} else if (payload.type === "done") {
					finish();
				} else if (payload.type === "aborted") {
					finish(new DOMException("已中止请求", "AbortError"));
				} else if (payload.type === "error") {
					const err = new Error(payload.message || (payload.status ? `HTTP ${payload.status}` : "请求失败"));
					err.status = payload.status || 0;
					if (payload.retryAfterMs > 0) err.retryAfterMs = payload.retryAfterMs;
					finish(err);
				}
			});
			nativeHost.call("intelligence.stream", {
				id,
				url: req.url,
				method: req.method || "POST",
				headers: req.headers || {},
				body: req.body || "",
			}).then(() => {
				if (settled) nativeHost.notify("intelligence.cancel", { id });
			}, err => finish(err));
		});
	}
	const resp = await fetch(req.url, fetchInit(req, signal));
	if (!resp.ok) {
		const msg = (await resp.text()).trim();
		const err = new Error(msg || `HTTP ${resp.status}`);
		err.status = resp.status;
		const retryAfterMs = parseRetryAfterHeaderMs(resp.headers?.get("retry-after"));
		if (retryAfterMs > 0) err.retryAfterMs = retryAfterMs;
		throw err;
	}
	const reader = resp.body.getReader();
	const decoder = new TextDecoder();
	let buffer = "";
	let completed = false;
	let idleTimer = null;
	const readChunkWithTimeout = () => new Promise((resolve, reject) => {
		clearTimeout(idleTimer);
		idleTimer = setTimeout(() => {
			reader.cancel().catch(() => {});
			reject(new Error("流式响应读取超时"));
		}, AI_STREAM_IDLE_TIMEOUT_MS);
		reader.read().then(
			res => { clearTimeout(idleTimer); resolve(res); },
			err => { clearTimeout(idleTimer); reject(err); },
		);
	});
	try {
		while (true) {
			const { value, done } = await readChunkWithTimeout();
			if (value) {
				buffer += decoder.decode(value, { stream: true });
				let start = 0;
				let idx;
				while ((idx = buffer.indexOf("\n", start)) >= 0) {
					const end = idx > start && buffer.charCodeAt(idx - 1) === 13 ? idx - 1 : idx;
					onLine(buffer.slice(start, end));
					start = idx + 1;
				}
				if (start > 0) buffer = buffer.slice(start);
			}
			if (done) {
				completed = true;
				buffer += decoder.decode();
				if (buffer.length > 0) onLine(buffer.replace(/\r$/, ""));
				break;
			}
		}
	} finally {
		clearTimeout(idleTimer);
		if (!completed) await reader.cancel().catch(() => {});
		reader.releaseLock();
	}
}

function requestKey(worker, data) {
	const id = data.engineID || worker.engineID || "";
	return id ? `${id}:${data.id}` : data.id;
}
