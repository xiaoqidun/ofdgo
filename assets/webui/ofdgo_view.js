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
const PAGE_CACHE_BYTES = 32 * 1024 * 1024;
const THUMB_CACHE_LIMIT = 96;
const THUMB_CACHE_BYTES = 16 * 1024 * 1024;
const DETACHED_DOM_LIMIT = 8;
const DETACHED_THUMB_LIMIT = 24;
const TEXT_WIDTH_CACHE_LIMIT = 4096;
const RASTER_UPGRADE_DELAY = 160;
const SLOW_PAGE_DELAY = 300;
const FAST_SCROLL_VELOCITY = 3.5;
const SCROLL_SETTLE_DELAY = 55;
const THUMB_SETTLE_DELAY = 80;
const REVEAL_THUMB_DEBOUNCE = 48;
const PAGE_LAYOUT_GAP = 16;
const svgFontBytes = new WeakMap();
const docSparseSizes = new WeakMap();
const stateDetachedThumbs = new WeakMap();
const textWidthCache = new Map();
let textMeasure = null;

class SizedMap extends Map {
	constructor(measure) {
		super();
		this.measure = measure;
		this.totalBytes = 0;
	}

	set(key, value) {
		if (super.has(key)) this.totalBytes = Math.max(0, this.totalBytes - (this.measure(super.get(key)) || 0));
		this.totalBytes += this.measure(value) || 0;
		return super.set(key, value);
	}

	delete(key) {
		if (!super.has(key)) return false;
		this.totalBytes = Math.max(0, this.totalBytes - (this.measure(super.get(key)) || 0));
		return super.delete(key);
	}

	clear() {
		this.totalBytes = 0;
		super.clear();
	}
}

export function createCacheMaps() {
	return {
		pageCache: new SizedMap(page => page?.cacheBytes || 0),
		thumbCache: new SizedMap(page => page?.cacheBytes || 0),
		svgImages: new SizedMap(image => image?.size || 0),
		svgFonts: new SizedMap(face => svgFontBytes.get(face) || 0),
	};
}

function mapTotalBytes(map) {
	return map?.totalBytes || 0;
}

function pageCacheBudget(rasterMode) {
	if (nativeHost?.cacheBytes) return nativeHost.cacheBytes;
	if (!rasterMode) return PAGE_CACHE_BYTES;
	const mem = engineLimits().memoryBytes || 0;
	return Math.max(128 << 20, Math.min(256 << 20, Math.floor(mem / 4)));
}

function getDetachedThumbs(state) {
	let map = stateDetachedThumbs.get(state);
	if (!map) {
		map = new Map();
		stateDetachedThumbs.set(state, map);
	}
	return map;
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
	return { row: rowIdx, start, end, top: view.rowOffsets[rowIdx], height: view.rowHeights[rowIdx], width: view.rowWidths ? view.rowWidths[rowIdx] : view.width };
}

function itemOffset(view, index) {
	const u = view.uniform;
	if (u) {
		if (index >= view.pageCount) return view.rowCount * u.step;
		const stride = view.columns > 1 ? view.columns : 1;
		return Math.floor(index / stride) * u.step;
	}
	return view.offsets[index];
}

function itemHeight(view, index) {
	if (view.uniform) return view.uniform.itemHeight;
	return view.heights ? view.heights[index] : view.offsets[index + 1] - view.offsets[index] - view.gap;
}

function itemWidth(view, index) {
	if (view.uniform) return view.uniform.itemWidth;
	return view.widths ? view.widths[index] : 0;
}

function itemLeft(view, index) {
	const u = view.uniform;
	if (u) {
		if (view.columns <= 1) return 0;
		if (index % 2 === 0) return index + 1 >= view.pageCount ? u.lastLeft : u.left0;
		return u.left1;
	}
	return view.lefts ? view.lefts[index] : 0;
}

function itemScale(view, index) {
	if (view.uniform) return view.uniform.scale;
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
	const placeholder = shell.querySelector(".page-placeholder");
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
		if (b.getAttribute(attr.name) !== attr.value) return false;
	}
	return true;
}

function syncElementAttributes(target, source) {
	for (const attr of [...target.attributes]) {
		if (!source.hasAttribute(attr.name)) target.removeAttribute(attr.name);
	}
	for (const attr of source.attributes) {
		if (target.getAttribute(attr.name) !== attr.value) target.setAttribute(attr.name, attr.value);
	}
}

function patchSVGDefs(oldDefs, newDefs) {
	const oldById = new Map();
	for (const child of [...oldDefs.children]) {
		const id = child.getAttribute("id");
		if (id) oldById.set(id, child);
		else child.remove();
	}
	const kept = new Set();
	for (const next of [...newDefs.children]) {
		const id = next.getAttribute("id");
		const existing = id ? oldById.get(id) : null;
		if (existing) {
			kept.add(id);
			if (!existing.isEqualNode(next)) existing.replaceWith(next);
		} else {
			oldDefs.append(next);
		}
	}
	for (const [id, node] of oldById) {
		if (!kept.has(id)) node.remove();
	}
}

function cleanSVGPreviewState(root) {
	for (const node of root.querySelectorAll("[data-ofd-object], [data-ofd-child]")) {
		if (node.hasAttribute("transform")) node.removeAttribute("transform");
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

function patchSVGContainer(oldParent, newParent) {
	const oldByKey = new Map();
	for (const child of oldParent.childNodes) {
		const key = svgNodeKey(child);
		if (key && !oldByKey.has(key)) oldByKey.set(key, child);
	}
	const nextChildren = [...newParent.childNodes];
	const nextKeys = new Set();
	for (const node of nextChildren) {
		const key = svgNodeKey(node);
		if (key) nextKeys.add(key);
	}
	let cursor = oldParent.firstChild;
	for (const next of nextChildren) {
		const key = svgNodeKey(next);
		if (key) {
			const match = oldByKey.get(key);
			if (match) {
				oldByKey.delete(key);
				if (match.isEqualNode(next)) {
					if (match !== cursor) oldParent.insertBefore(match, cursor);
					else cursor = cursor.nextSibling;
				} else if (match.tagName === next.tagName && match.tagName.toLowerCase() === "g"
					&& match.querySelector("[data-ofd-child]") && next.querySelector("[data-ofd-child]")) {
					if (match !== cursor) oldParent.insertBefore(match, cursor);
					else cursor = cursor.nextSibling;
					syncElementAttributes(match, next);
					patchSVGContainer(match, next);
				} else {
					if (match === cursor) cursor = cursor.nextSibling;
					match.remove();
					oldParent.insertBefore(next, cursor);
				}
			} else {
				oldParent.insertBefore(next, cursor);
			}
			continue;
		}
		while (cursor && svgNodeKey(cursor) && oldByKey.has(svgNodeKey(cursor))) {
			const skipped = cursor;
			cursor = cursor.nextSibling;
			if (!nextKeys.has(svgNodeKey(skipped))) {
				oldByKey.delete(svgNodeKey(skipped));
				skipped.remove();
			}
		}
		if (cursor && cursor.nodeType === next.nodeType && !svgNodeKey(cursor)) {
			if (cursor.nodeType === 1 && cursor.tagName === next.tagName) {
				const tag = cursor.tagName.toLowerCase();
				if (tag === "defs") {
					patchSVGDefs(cursor, next);
					cursor = cursor.nextSibling;
					continue;
				}
				if (cursor.isEqualNode(next)) {
					cursor = cursor.nextSibling;
					continue;
				}
				if (tag === "g" && sameElementAttributes(cursor, next)) {
					patchSVGContainer(cursor, next);
					cursor = cursor.nextSibling;
					continue;
				}
			} else if (cursor.isEqualNode(next)) {
				cursor = cursor.nextSibling;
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
		remove.remove();
	}
	for (const stale of oldByKey.values()) stale.remove();
}

function patchSVGInPlace(oldSvg, newSvg, preserveHidden = null) {
	cleanSVGPreviewState(oldSvg);
	syncElementAttributes(oldSvg, newSvg);
	patchSVGContainer(oldSvg, newSvg);
	if (preserveHidden?.size) {
		for (const node of oldSvg.querySelectorAll("[data-ofd-object], [data-ofd-child]")) {
			if (preserveHidden.has(svgNodeKey(node))) node.classList.add("edit-text-source");
		}
	}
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
	let heightFitWidthLimit = 0;
	let appliedHeightFitWidthLimit = 0;
	let widthFitTarget = 0;
	let appliedWidthFitTarget = 0;
	const thumbRefreshTimers = new Map();
	let rasterUpgradeTimer = 0;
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
	};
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
		commitPendingEdit(tab).then(ok => {
			if (pendingEdit === entry) pendingEdit = null;
			if (ok && context.isForegroundDocument(tab)) entry.action();
		}, () => {
			if (pendingEdit === entry) pendingEdit = null;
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
				if (options.scroll !== false) {
					pageView.scrollToPage(index, scrollOptions);
				} else if (state.pageWindow && (!pageView.pageShell(index) || pageView.pageShell(index).style.visibility === "hidden")) {
					pageView.scrollToPage(index, scrollOptions);
				}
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
				if (!page || openSeq !== state.openSeq || index !== state.pageIndex) {
					return null;
				}
				if (options.scroll !== false) {
					pageView.scrollToPage(index, scrollOptions);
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
				pageCount: 0, rowCount: 0, uniform: null,
				offsets: new Float64Array(1), rows: null, rowOffsets: new Float64Array(1),
				rowHeights: new Float64Array(0), rowWidths: new Float64Array(0),
				heights: null, widths: null, lefts: null, scales: null,
				origin: 0, total: 0, gap: 0, inset: null, padBottom: null,
				hostWidth: 0, columns: 0, logicalTop: null, scrollTop: 0, relativeScroll: false,
			};
			view.rows = makeRowsView(view);
			return view;
		},

		invalidateWindowMetrics(view) {
			if (!view) return;
			view.inset = null;
			view.padBottom = null;
			if (view.total <= SCROLL_SEGMENT_SIZE || view.logicalTop !== null && view.logicalTop <= 0) {
				view.logicalTop = null;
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
			view.padBottom = Number.parseFloat(getComputedStyle(view.viewport).paddingBottom) || 0;
			return view.padBottom;
		},

		virtualScrollMetrics(view, inset) {
			const extent = Math.min(SCROLL_SEGMENT_SIZE, view.total);
			const height = view.viewport.clientHeight;
			const maxTop = Math.max(0, view.viewport.scrollHeight - height);
			const bottomInset = Math.max(0, view.viewport.scrollHeight - extent - inset);
			const contentScrollMax = Math.max(0, maxTop - inset - bottomInset);
			const contentLogicalMax = Math.max(0, view.total - height);
			return { height, maxTop, bottomInset, contentScrollMax, contentLogicalMax };
		},

		pageWindowTop(view) {
			const inset = pageView.windowInset(view);
			if (view.total <= SCROLL_SEGMENT_SIZE) return view.viewport.scrollTop - inset;
			const delta = view.viewport.scrollTop - view.scrollTop;
			if (!delta && view.logicalTop !== null) return view.logicalTop;
			if (view.relativeScroll && view.logicalTop !== null) return view.logicalTop + delta;
			const { maxTop, bottomInset, contentScrollMax, contentLogicalMax } = pageView.virtualScrollMetrics(view, inset);
			const scrollTop = view.viewport.scrollTop;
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

		syncPageWindow(view, target = null) {
			if (!view || view.rowCount < 1) return;
			const { host, viewport, nodes, nodeStyles } = view;
			if (target !== null) view.relativeScroll = false;
			const extent = Math.min(SCROLL_SEGMENT_SIZE, view.total);
			const heightText = `${extent}px`;
			if (host.style.height !== heightText) {
				host.style.height = heightText;
				pageView.invalidateWindowMetrics(view);
			}
			const inset = pageView.windowInset(view);
			const { height, maxTop, bottomInset, contentScrollMax, contentLogicalMax } = pageView.virtualScrollMetrics(view, inset);
			const logicalMax = view.total > SCROLL_SEGMENT_SIZE ? contentLogicalMax + bottomInset : maxTop - inset;
			const logical = Math.max(-inset, Math.min(logicalMax, target ?? pageView.pageWindowTop(view)));
			let nextTop;
			if (view.total <= SCROLL_SEGMENT_SIZE) {
				nextTop = Math.max(0, Math.min(maxTop, logical + inset));
			} else if (logical <= 0) {
				nextTop = Math.max(0, logical + inset);
			} else if (logical >= contentLogicalMax) {
				nextTop = Math.min(maxTop, maxTop - bottomInset + logical - contentLogicalMax);
			} else {
				nextTop = inset + (contentScrollMax > 0 && contentLogicalMax > 0 ? logical * contentScrollMax / contentLogicalMax : 0);
			}
			if (target !== null || view.total > SCROLL_SEGMENT_SIZE && Math.abs(viewport.scrollTop - nextTop) >= 1) {
				viewport.scrollTop = nextTop;
			}
			const activeLogical = view.total <= SCROLL_SEGMENT_SIZE && height > 0 ? viewport.scrollTop - inset : logical;
			view.scrollTop = viewport.scrollTop;
			view.logicalTop = activeLogical;
			view.origin = view.total > SCROLL_SEGMENT_SIZE ? Math.max(0, Math.min(view.total - extent, activeLogical - viewport.scrollTop + inset)) : 0;
			const firstRow = pageView.virtualRowIndex(view, Math.max(view.origin, activeLogical - view.overscan));
			const lastRow = pageView.virtualRowIndex(view, Math.min(view.origin + extent, activeLogical + height + view.overscan));
			const first = rowMetrics(view, firstRow).start;
			const last = rowMetrics(view, lastRow).end;
			const selection = host === context.el.svgHost && context.state.documentSelection ? document.getSelection() : null;
			const selected = selection?.rangeCount && context.isDocumentSelection(selection.getRangeAt(0));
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
				let nextNode = null, nextIndex = Infinity;
				for (const [existingIndex, existingNode] of nodes) {
					if (existingIndex > index && existingIndex < nextIndex && existingNode.parentNode === host) {
						nextIndex = existingIndex;
						nextNode = existingNode;
					}
				}
				host.insertBefore(node, nextNode);
				changed = true;
				created.push([node, index]);
			}
			const isPageList = host === context.el.pageList;
			const grouped = view.columns > 1;
			for (const [index, node] of nodes) {
				const top = itemOffset(view, index) - view.origin;
				const h = itemHeight(view, index);
				const clampedTop = `${Math.max(-h, Math.min(extent, top))}px`;
				const visibility = top + h < 0 || top >= extent ? "hidden" : "";
				let styleCache = nodeStyles.get(index);
				if (!styleCache) {
					styleCache = { top: "", left: "", right: "", transform: "", visibility: null };
					nodeStyles.set(index, styleCache);
				}
				if (grouped) {
					const leftVal = isPageList
						? index % 2 ? `calc(50% + ${view.gap / 2}px)` : "0px"
						: `${itemLeft(view, index)}px`;
					if (styleCache.left !== leftVal) { node.style.left = leftVal; styleCache.left = leftVal; }
					if (styleCache.right !== "auto") { node.style.right = "auto"; styleCache.right = "auto"; }
					if (styleCache.transform !== "none") { node.style.transform = "none"; styleCache.transform = "none"; }
				}
				if (styleCache.top !== clampedTop) { node.style.top = clampedTop; styleCache.top = clampedTop; }
				if (styleCache.visibility !== visibility) { node.style.visibility = visibility; styleCache.visibility = visibility; }
			}
			for (const [node, index] of created) view.observe(node, index);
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
			if (view) view.relativeScroll = false;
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
			if (shell.contains(document.activeElement) || context.canvasEditor.drag?.item?.index === index || context.canvasEditor.drag?.page?.index === index) return false;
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
			shell.append(surface, placeholder);
			pageView.layoutPageShell(shell, page);
			return shell;
		},

		resetViewState() {
			heightFitWidthLimit = 0;
			appliedHeightFitWidthLimit = 0;
			widthFitTarget = 0;
			appliedWidthFitTarget = 0;
			context.el.viewerPanel.classList.remove("single-page-fits-height");
			context.el.pageFrame.style.removeProperty("--fit-space");
			context.el.pageFrame.style.removeProperty("--fit-gap");
			context.el.svgHost.style.width = "";
			context.el.svgHost.style.height = "";
		},

		renderPageFlow() {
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
			context.state.pageWindow = pageView.createPageWindow(context.el.svgHost, context.el.viewerPanel, 600, pageView.createFlowShell, pageView.releaseFlowShell, pageView.observeFlowPage);
			pageView.layoutPages();
		},

		resetPageFlow(keepCache = false) {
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
			context.state.detachedPages.clear();
			getDetachedThumbs(context.state).clear();
			if (!keepCache) {
				context.state.pageCache.clear();
				context.state.thumbCache.clear();
				pageView.releasePageResources();
			}
		},

		cancelPageTask(task) {
			if (!task) return;
			task.canceled = true;
			task.controller?.abort();
			if (task.requestID) {
				context.wasmWorker?.postMessage({ type: "cancel", id: task.requestID });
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
			state.pageRenderQueue = state.pageRenderQueue.filter(task => {
				if (task.index !== index) return true;
				pageView.cancelPageTask(task);
				return false;
			});
			for (const task of [...state.pageInFlight.values()]) {
				if (task.index === index) pageView.cancelPageTask(task);
			}
			state.detachedPages.delete(index);
			getDetachedThumbs(state).delete(index);
			state.thumbCache.delete(index);
			const thumb = state.thumbnailWindow?.nodes.get(index)?.querySelector(".thumb-paper")
				|| context.el.pageList.querySelector(`[data-page-index="${index}"] .thumb-paper`);
			if (thumb) delete thumb.dataset.renderKey;
		},

		resetPageLoading() {
			const state = context.state;
			state.pageLoadSeq++;
			clearThumbRefreshTimers();
			clearRasterUpgradeTimer();
			context.releaseMediaPlayers();
			if (state.pagePresentFrame) cancelAnimationFrame(state.pagePresentFrame);
			state.pagePresentFrame = 0;
			if (state.viewerScrollTimer) { clearTimeout(state.viewerScrollTimer); state.viewerScrollTimer = 0; }
			if (state.thumbScrollTimer) { clearTimeout(state.thumbScrollTimer); state.thumbScrollTimer = 0; }
			if (state.revealThumbTimer) { clearTimeout(state.revealThumbTimer); state.revealThumbTimer = 0; }
			state.viewerFastScroll = false;
			state.thumbFastScroll = false;
			for (const task of state.pagePresentQueue.values()) task.resolve(null);
			state.pagePresentQueue.clear();
			for (const [id, request] of context.wasmRequests) {
				if (request.tab === context.documentTab() && request.name === "ofdgoRenderPage") context.wasmWorker?.postMessage({ type: "cancel", id });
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
						} else if (context.state.detachedPages.has(index) && context.state.pageCache.has(index)) {
							pageView.mountPageSVG(index, context.state.pageCache.get(index), openSeq);
						}
					}
					pageView.prunePageRenderQueue();
					pageView.trimPageCache();
				}, {
					root: context.el.viewerPanel,
					rootMargin: "600px 0px",
				});
			}
			return context.state.pageObserver;
		},

		unmountPage(index) {
			const shell = pageView.pageShell(index);
			if (!shell) return;
			if (context.state.editing && shell.classList.contains("rendered")) {
				const bounds = shell.getBoundingClientRect(), viewport = context.el.viewerPanel.getBoundingClientRect();
				const margin = context.state.pageWindow?.overscan ?? 600;
				const bottom = Math.max(bounds.bottom, bounds.top + shell.scrollHeight);
				if (bottom >= viewport.top - margin && bounds.top <= viewport.bottom + margin) {
					context.state.selectedPages.add(index);
					return;
				}
			}
			const selection = document.getSelection();
			const range = !selection.isCollapsed && selection.rangeCount ? selection.getRangeAt(0) : null;
			const endpointShell = node => (node?.nodeType === 1 ? node : node?.parentElement)?.closest?.(".page-shell");
			const selectedEndpoint = range && (!context.state.documentSelection || !context.isDocumentSelection(range))
				&& (endpointShell(range.startContainer) === shell || endpointShell(range.endContainer) === shell);
			const hasPendingInk = Boolean(context.canvasEditor.hasPageInk?.(index));
			if (context.canvasEditor.input?.item.index === index || context.canvasEditor.crop?.item.index === index || hasPendingInk || selectedEndpoint) {
				context.state.selectedPages.add(index);
				return;
			}
			const surface = shell.querySelector(".page-surface");
			context.canvasEditor.detachPage?.(index, surface);
			const hasMedia = !!surface.querySelector("audio, video");
			context.releaseMediaPlayers(surface);
			const cachedPage = context.state.pageCache.get(index);
			if (!context.state.editing && !hasMedia && shell.classList.contains("rendered") && cachedPage && !cachedPage.previewOnly) {
				const svg = surface.querySelector(":scope > .ofd-svg");
				if (svg) {
					const fragment = document.createDocumentFragment();
					for (const child of [...surface.childNodes]) {
						if (child.classList?.contains("search-highlight") || child.classList?.contains("region-highlight")) child.remove();
						else fragment.append(child);
					}
					const detached = context.state.detachedPages;
					detached.delete(index);
					detached.set(index, { openSeq: context.state.openSeq, page: cachedPage, fragment, textPending: shell.dataset.textPending === "1" });
					while (detached.size > DETACHED_DOM_LIMIT) {
						detached.delete(detached.keys().next().value);
					}
				} else {
					surface.replaceChildren();
				}
			} else {
				surface.replaceChildren();
			}
			delete shell.dataset.textPending;
			shell.classList.remove("rendered");
			context.state.selectedPages.delete(index);
		},

		async renderFlowPage(index, options = {}) {
			const openSeq = options.openSeq || context.state.openSeq;
			const loadSeq = context.state.pageLoadSeq;
			const current = () => openSeq === context.state.openSeq && loadSeq === context.state.pageLoadSeq;
			if (!current()) {
				return null;
			}
			try {
				const page = await pageView.loadPageData(index, { openSeq, priority: options.priority ?? 2, view: true,
					refresh: context.state.editing && context.state.pageCache.get(index)?.previewOnly });
				if (!current()) {
					return null;
				}
				if (page) {
					await pageView.queuePagePresentation(index, page, openSeq, true);
					if (current() && pageView.displayMode() === "raster" && page.raster
						&& (page.renderDPI || 0) < pageView.targetRasterDPI(index, false) * 0.75) {
						pageView.scheduleRasterClarityCheck();
					}
				}
				if (!current()) return null;
				pageView.trimPageCache();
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

		scheduleRasterClarityCheck() {
			const tab = context.documentTab(), state = tab.state;
			if (!state.doc || pageView.displayMode() !== "raster") return;
			clearRasterUpgradeTimer();
			const openSeq = state.openSeq, loadSeq = state.pageLoadSeq;
			rasterUpgradeTimer = setTimeout(() => {
				rasterUpgradeTimer = 0;
				pageView.checkRasterClarity(openSeq, loadSeq, tab);
			}, RASTER_UPGRADE_DELAY);
		},

		checkRasterClarity(openSeq = context.state.openSeq, loadSeq = context.state.pageLoadSeq, tab = context.documentTab()) {
			const state = tab.state;
			if (!context.isForegroundDocument(tab) || !state.doc || openSeq !== state.openSeq || loadSeq !== state.pageLoadSeq || state.viewerFastScroll || pageView.displayMode() !== "raster") return;
			const candidates = new Set([state.pageIndex, ...state.visiblePages]);
			for (const index of candidates) {
				const shell = pageView.pageShell(index);
				if (!shell || !shell.classList.contains("rendered")) continue;
				const cached = state.pageCache.get(index);
				if (!cached || cached.previewOnly || !cached.raster) continue;
				const targetDPI = pageView.targetRasterDPI(index, false, state);
				if ((cached.renderDPI || 0) < targetDPI * 0.75) {
					pageView.upgradeRasterPage(index, openSeq, loadSeq, tab);
				}
			}
		},

		async upgradeRasterPage(index, openSeq = context.state.openSeq, loadSeq = context.state.pageLoadSeq, tab = context.documentTab()) {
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
				});
				if (!current() || !page || state.pageCache.get(index) !== page) return;
				state.detachedPages.delete(index);
				const shell = pageView.pageShell(index);
				if (shell?.classList.contains("rendered")) {
					pageView.mountPageSVG(index, page, openSeq, null, { upgrade: true });
				} else if (shell) {
					await pageView.queuePagePresentation(index, page, openSeq, true);
				}
				const thumb = state.thumbnailWindow?.nodes.get(index)?.querySelector(".thumb-paper")
					|| context.el.pageList.querySelector(`[data-page-index="${index}"] .thumb-paper`);
				if (current() && thumb) {
					delete thumb.dataset.renderKey;
					if (pageView.thumbnailsVisible()) pageView.updateThumbnail(index, openSeq);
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
				const cached = state.pageCache.get(index);
				if (cached && (preview || !cached.previewOnly && (!state.editing || !state.editorInfo || cached.hasEditorObjects))) {
					state.pageCache.delete(index);
					state.pageCache.set(index, cached);
					return Promise.resolve(cached);
				}
				if (preview && state.thumbCache.has(index)) {
					const thumb = state.thumbCache.get(index);
					state.thumbCache.delete(index);
					state.thumbCache.set(index, thumb);
					return Promise.resolve(thumb);
				}
			}
			const current = state.pageInFlight.get(key);
			if (current) {
				const rasterUpgrade = !preview && options.upgrade && pageView.displayMode() === "raster"
					&& (current.renderDPI || 0) < pageView.targetRasterDPI(index, false, state) * 0.75;
				if (current.preview && !preview || !preview && current.editing !== !!state.editing || rasterUpgrade) {
					if (!current.dispatched) {
						current.preview = false;
						current.editing = !!state.editing;
						current.priority = Math.min(current.priority, priority);
						current.view = current.view || !!options.view;
						current.refresh = current.refresh || !!options.refresh;
						current.upgrade = current.upgrade || !!options.upgrade;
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
						context.wasmWorker?.postMessage({ type: "cancel", id: current.requestID });
						current.requestID = 0;
					}
					state.pageInFlight.delete(key);
					const upgraded = pageView.loadPageData(index, options);
					upgraded.then(previousResolve, previousReject);
					return upgraded;
				}
				current.priority = Math.min(current.priority, priority);
				current.view = current.view || !!options.view;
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
				selection: options.selection || null,
				editing: !!state.editing, renderDPI: 0, dispatched: false, canceled: false, requestID: 0, controller: null, resolve, reject, promise,
			};
			state.pageInFlight.set(key, task);
			state.pageRenderQueue.push(task);
			pageView.schedulePageRender();
			return promise;
		},

		schedulePageRender() {
			if (context.state.pageRenderRunning) {
				if (context.state.pageRenderWorkers) {
					while (context.state.pageRenderQueue.length && context.state.pageRenderWorkers < (nativeHost?.parallelism || context.wasmWorker?.parallelism || 1)) pageView.processPageRenderTasks();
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
			const available = (nativeHost?.parallelism || context.wasmWorker?.parallelism || 1) - tab.state.pageRenderWorkers;
			if (available <= 0) {
				tab.state.pageRenderRunning = tab.state.pageRenderWorkers > 0;
				return;
			}
			await Promise.all(Array.from({ length: available }, () => pageView.processPageRenderTasks()));
		},

		async processPageRenderTasks() {
			const tab = context.documentTab(), state = tab.state;
			state.pageRenderWorkers++;
			try {
				while (context.activeTab === tab && state.pageRenderQueue.length) {
					let next = 0;
					for (let index = 1; index < state.pageRenderQueue.length; index++) {
						if (pageView.comparePageRenderTask(state.pageRenderQueue[index], state.pageRenderQueue[next]) < 0) next = index;
					}
					const [task] = state.pageRenderQueue.splice(next, 1);
					try {
						const staleEditing = () => !task.preview && task.editing !== !!state.editing;
						const staleTask = () => task.canceled || context.activeTab !== tab || state.pageInFlight.get(task.key) !== task || task.openSeq !== state.openSeq || staleEditing();
						if (task.canceled || task.openSeq !== state.openSeq || staleEditing()) {
							task.resolve(null);
							continue;
						}
						if (!task.refresh) {
							const cached = state.pageCache.get(task.index);
							if (cached && (task.preview || !cached.previewOnly && (!state.editing || !state.editorInfo || cached.hasEditorObjects))) {
								task.resolve(cached);
								continue;
							}
							if (task.preview && state.thumbCache.has(task.index)) {
								task.resolve(state.thumbCache.get(task.index));
								continue;
							}
						}
						task.dispatched = true;
						task.controller = new AbortController();
						const priority = pageView.pageRenderPriority(task, state);
						const raster = pageView.displayMode() === "raster";
						const renderDPI = raster ? pageView.targetRasterDPI(task.index, task.preview, state) : state.renderDPI;
						task.renderDPI = renderDPI;
						const args = raster
							? [task.index, state.renderBackend, renderDPI, true,
								[...state.svgFonts.keys()], [...state.svgImages.keys()], task.preview, priority,
								task.preview ? "jpeg" : "", task.preview ? 82 : 0]
							: [task.index, state.renderBackend, renderDPI, false,
								[...state.svgFonts.keys()], [...state.svgImages.keys()], task.preview, priority];
						const page = await context.callRenderPage(args, task);
						const releaseSvgUrl = url => {
							if (!url) return;
							if (url.startsWith("blob:")) URL.revokeObjectURL(url);
							else nativeHost?.call("release", { svgUrl: url }).catch(() => {});
						};
						if (staleTask()) {
							releaseSvgUrl(page?.svgUrl);
							task.resolve(null);
							continue;
						}
						if (page.svgUrl) {
							const svgUrl = page.svgUrl;
							let consumed = false;
							try {
								const response = await fetch(svgUrl, { signal: task.controller.signal });
								if (staleTask()) {
									response.body?.cancel?.().catch(() => {});
									task.resolve(null);
									continue;
								}
								if (!response.ok) throw new Error("读取页面矢量失败");
								page.svg = await response.text();
								consumed = true;
							} finally {
								if (!consumed || svgUrl.startsWith("blob:")) releaseSvgUrl(svgUrl);
								delete page.svgUrl;
							}
						} else if (typeof page.svg !== "string") {
							page.svg = "";
						}
						if (staleTask()) {
							task.resolve(null);
							continue;
						}
						if (state.editing && !task.preview) await context.loadEditorMembers(tab, page, task.index, task.selection);
						if (staleTask()) {
							task.resolve(null);
							continue;
						}
						await pageView.loadSVGFonts(page.fonts || [], task.openSeq, tab, state);
						for (const font of page.fonts || []) delete font.data;
						if (staleTask()) {
							task.resolve(null);
							continue;
						}
						const images = page.images || [];
						for (const image of images) {
							if (image.url) {
								const existing = state.svgImages.get(image.name);
								if (existing?.native && existing.url === image.url && existing.size === (image.size || 0)) continue;
								if (existing && !existing.native) URL.revokeObjectURL(existing.url);
								state.svgImages.set(image.name, { url: image.url, size: image.size || 0, native: true, decoded: false });
							} else if (image.bytes && !state.svgImages.has(image.name)) {
								const blob = new Blob([image.bytes], { type: image.mime });
								state.svgImages.set(image.name, { url: URL.createObjectURL(blob), size: blob.size, native: false, decoded: false });
							}
						}
						page.imageNames = images.map((image) => image.name);
						delete page.images;
						if (task.upgrade || task.refresh && state.editing) {
							await Promise.all(page.imageNames.map(name => {
								const entry = state.svgImages.get(name);
								if (!entry || entry.decoded) return Promise.resolve();
								const image = new Image();
								image.src = entry.url;
								return image.decode().then(() => {
									if (state.svgImages.get(name) === entry) entry.decoded = true;
								}).catch(() => {});
							}));
						}
						if (staleTask()) {
							task.resolve(null);
							continue;
						}
						const rawText = typeof page.text === "string" ? page.text : "";
						const rawAnn = typeof page.annotations === "string" ? page.annotations : "";
						const rawTextLen = rawText.length;
						const rawAnnLen = rawAnn.length;
						page.textHash = fastHash(rawText);
						page.annotationsHash = fastHash(rawAnn);
						page.linksHash = fastHash(JSON.stringify(page.links || []));
						if (typeof page.text === "string") page.text = page.text ? JSON.parse(page.text) : { runs: [] };
						else if (!page.text) page.text = { runs: [] };
						if (typeof page.annotations === "string") page.annotations = page.annotations ? JSON.parse(page.annotations) : [];
						else if (!page.annotations) page.annotations = [];
						page.raster = raster;
						page.renderDPI = renderDPI;
						let decodedBytes = 0;
						if (raster) {
							const size = page.width > 0 && page.height > 0 ? page : pageSizeAt(state.doc, task.index) || { width: 210, height: 297 };
							decodedBytes = Math.ceil(size.width / 25.4 * renderDPI) * Math.ceil(size.height / 25.4 * renderDPI) * 4;
						}
						page.decodedBytes = decodedBytes;
						page.cacheBytes = (page.svg.length + rawTextLen + rawAnnLen) * 2
							+ (rawTextLen ? 0 : (page.text.runs?.length || 0) * 128)
							+ (rawAnnLen ? 0 : page.annotations.length * 128)
							+ decodedBytes;
						if (typeof page.hasOpenAction === "boolean") {
							context.setPageOpenAction?.(task.index, page.hasOpenAction, !task.preview);
						}
						getDetachedThumbs(state).delete(task.index);
						if (task.preview) {
							page.previewOnly = true;
							state.thumbCache.delete(task.index);
							state.thumbCache.set(task.index, page);
						} else {
							const previous = state.pageCache.get(task.index) || state.thumbCache.get(task.index);
							page.previewOnly = false;
							page.hasEditorObjects = Boolean(state.editing && state.editorInfo && Array.isArray(page.objects));
							state.thumbCache.delete(task.index);
							state.detachedPages.delete(task.index);
							state.pageCache.delete(task.index);
							state.pageCache.set(task.index, page);
							if (previous && (previous.raster || previous.imageNames?.length) && previous.svg !== page.svg) {
								const thumb = state.thumbnailWindow?.nodes.get(task.index)?.querySelector(".thumb-paper")
									|| context.el.pageList.querySelector(`[data-page-index="${task.index}"] .thumb-paper`);
								if (thumb) {
									delete thumb.dataset.renderKey;
									if (!pageView.thumbnailsVisible() || state.thumbnailObserver && !state.visibleThumbnails.has(task.index) && task.index !== state.pageIndex) {
										if (thumb.querySelector(".thumb-svg")) pageView.setThumbnailContent(thumb, "", task.index, task.openSeq);
									}
								}
							}
						}
						task.resolve(page);
					} catch (err) {
						if (task.canceled || err?.name === "AbortError") task.resolve(null);
						else task.reject(err);
					} finally {
						task.requestID = 0;
						if (state.pageInFlight.get(task.key) === task) state.pageInFlight.delete(task.key);
					}
				}
			} finally {
				if (--state.pageRenderWorkers === 0) {
					state.pageRenderRunning = false;
					if (!state.pageInFlight.size) pageView.releasePageResources(state);
					if (context.activeTab === tab && state.pageRenderQueue.length) pageView.schedulePageRender();
				}
			}
		},

		trimPageCache() {
			const state = context.state;
			const protectedPages = new Set([state.pageIndex, ...state.visiblePages, ...state.selectedPages]);
			for (const [index, task] of state.pagePresentQueue) {
				if (task.shell) protectedPages.add(index);
			}
			for (const index of state.pageWindow?.nodes.keys() || []) protectedPages.add(index);
			for (const task of state.pageInFlight.values()) {
				if (!task.preview) protectedPages.add(task.index);
			}
			const showThumbs = pageView.thumbnailsVisible();
			const protectedThumbs = new Set();
			if (showThumbs) {
				protectedThumbs.add(state.pageIndex);
				for (const index of state.visibleThumbnails) protectedThumbs.add(index);
				for (const [index, task] of state.pagePresentQueue) {
					if (task.thumb) protectedThumbs.add(index);
				}
				for (const index of state.thumbnailWindow?.nodes.keys() || []) protectedThumbs.add(index);
			}
			for (const task of state.pageInFlight.values()) {
				if (task.preview) protectedThumbs.add(task.index);
			}
			const references = new Map(), pageImageRefs = new Map(), fontReferences = new Map();
			let pageBytes = 0, thumbBytes = 0, thumbExclusiveImageBytes = 0;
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
			let sharedBytes = 0;
			for (const [name, image] of state.svgImages) {
				const size = image.size || 0;
				sharedBytes += size;
				if (!pageImageRefs.has(name) && references.has(name)) thumbExclusiveImageBytes += size;
			}
			for (const face of state.svgFonts.values()) sharedBytes += svgFontBytes.get(face) || 0;
			const releaseUnused = (page, fromThumb = false) => {
				for (const name of page.imageNames || []) {
					const count = (references.get(name) || 0) - 1;
					references.set(name, count);
					if (count <= 0) {
						const image = state.svgImages.get(name);
						if (image) {
							if (fromThumb && !pageImageRefs.has(name)) thumbExclusiveImageBytes = Math.max(0, thumbExclusiveImageBytes - (image.size || 0));
							if (!state.pageInFlight.size) {
								sharedBytes -= image.size || 0;
								if (!image.native) URL.revokeObjectURL(image.url);
								state.svgImages.delete(name);
							}
						}
					}
				}
				for (const font of page.fonts || []) {
					const count = (fontReferences.get(font.name) || 0) - 1;
					fontReferences.set(font.name, count);
					if (count <= 0 && !state.pageInFlight.size) {
						const face = state.svgFonts.get(font.name);
						if (face) {
							sharedBytes -= svgFontBytes.get(face) || 0;
							document.fonts.delete(face);
							state.svgFonts.delete(font.name);
						}
					}
				}
			};
			const rasterMode = pageView.displayMode() === "raster";
			const budget = pageCacheBudget(rasterMode);
			const thumbBudget = Math.max(THUMB_CACHE_BYTES, Math.min(48 << 20, Math.floor(budget / 4)));
			const thumbLimit = showThumbs ? THUMB_CACHE_LIMIT : 0;
			const detachedThumbs = getDetachedThumbs(state);
			if (!showThumbs) detachedThumbs.clear();
			for (const [index, page] of state.thumbCache) {
				if (state.thumbCache.size <= thumbLimit && thumbBytes + thumbExclusiveImageBytes <= thumbBudget) break;
				if (protectedThumbs.has(index)) continue;
				state.thumbCache.delete(index);
				detachedThumbs.delete(index);
				if (!state.pageCache.has(index)) {
					const thumb = state.thumbnailWindow?.nodes.get(index)?.querySelector(".thumb-paper");
					if (thumb?.dataset.renderKey) pageView.setThumbnailContent(thumb, "", index, state.openSeq);
				}
				thumbBytes -= page.cacheBytes || 0;
				releaseUnused(page, true);
			}
			const minKeepPages = rasterMode ? 3 : 0;
			const pageLimit = rasterMode
				? Math.min(PAGE_CACHE_LIMIT, Math.max(4, Math.floor(budget / (8 << 20))))
				: Math.round(PAGE_CACHE_LIMIT * Math.max(1, budget / PAGE_CACHE_BYTES));
			for (const [index, page] of state.pageCache) {
				if (state.pageCache.size <= pageLimit && (state.pageCache.size <= minKeepPages || pageBytes + sharedBytes <= budget)) break;
				if (protectedPages.has(index)) continue;
				state.pageCache.delete(index);
				state.detachedPages.delete(index);
				if (!state.thumbCache.has(index)) {
					detachedThumbs.delete(index);
					if (!showThumbs || page.imageNames?.length) {
						const thumb = state.thumbnailWindow?.nodes.get(index)?.querySelector(".thumb-paper");
						if (thumb?.dataset.renderKey) {
							pageView.setThumbnailContent(thumb, "", index, state.openSeq);
							if (showThumbs && state.visibleThumbnails.has(index)) pageView.renderThumbnail(index, state.openSeq);
						}
					}
				}
				pageBytes -= page.cacheBytes || 0;
				releaseUnused(page);
			}
			if (!state.pageInFlight.size) pageView.releasePageResources();
			pageView.trimWorkspaceCaches();
		},

		async loadSVGFonts(fonts, openSeq, tab = context.activeTab, state = tab?.state || context.state) {
			const loadSeq = state.pageLoadSeq;
			const current = () => tab === context.activeTab && state === context.state && openSeq === state.openSeq && loadSeq === state.pageLoadSeq;
			if (!current()) return;
			for (let offset = 0; offset < fonts.length && current(); offset += 4) {
				const results = await Promise.allSettled(fonts.slice(offset, offset + 4).map(async font => {
					if (!current() || state.svgFonts.has(font.name)) return;
					const key = `${openSeq}:${loadSeq}:${font.name}`;
					while (current() && !state.svgFonts.has(font.name) && !state.svgFontLoads.has(key) && state.svgFontLoads.size >= 4) {
						await Promise.race([...state.svgFontLoads.values()].map(loading => loading.catch(() => {})));
					}
					if (!current() || state.svgFonts.has(font.name)) return;
					let loading = state.svgFontLoads.get(key);
					if (!loading) {
						loading = pageView.loadSVGFont(font, openSeq, loadSeq, tab, state);
						state.svgFontLoads.set(key, loading);
					}
					try { await loading; }
					finally { if (state.svgFontLoads.get(key) === loading) state.svgFontLoads.delete(key); }
				}));
				if (!current()) return;
				const failed = results.find(result => result.status === "rejected");
				if (failed) throw failed.reason;
			}
		},

		async loadSVGFont(font, openSeq, loadSeq = context.state.pageLoadSeq, tab = context.activeTab, state = tab?.state || context.state) {
			const current = () => tab === context.activeTab && state === context.state && openSeq === state.openSeq && loadSeq === state.pageLoadSeq;
			if (!current()) return;
			let face;
			let byteSize = font.size || 0;
			if (font.url) {
				face = new FontFace(font.name, `url("${font.url}")`, { weight: String(font.weight), style: font.style });
			} else {
				const data = font.data ? { bytes: font.data } : await context.callWASM("ofdgoSVGFontData", font.name);
				if (!current()) {
					return;
				}
				if (data?.url) {
					byteSize = data.size || 0;
					face = new FontFace(font.name, `url("${data.url}")`, { weight: String(font.weight), style: font.style });
				} else {
					byteSize = data?.bytes?.byteLength || 0;
					face = new FontFace(font.name, data?.bytes, { weight: String(font.weight), style: font.style });
				}
			}
			await face.load();
			if (!current()) {
				return;
			}
			document.fonts.add(face);
			svgFontBytes.set(face, byteSize);
			state.svgFonts.set(font.name, face);
		},

		comparePageRenderTask(a, b) {
			return pageView.pageRenderPriority(a) - pageView.pageRenderPriority(b) || Math.abs(a.index - context.state.pageIndex) - Math.abs(b.index - context.state.pageIndex);
		},

		pageRenderPriority(task, state = context.state) {
			if (!task.view || task.refresh) return task.priority;
			if (task.index === state.pageIndex) return 0;
			if (Math.floor(task.index / state.pageLayout) === Math.floor(state.pageIndex / state.pageLayout)) return 1;
			if (state.visiblePages.has(task.index)) return 2;
			if (!task.preview) {
				if (state.pageWindow?.nodes.has(task.index)) return 3;
				return 4;
			}
			if (state.visibleThumbnails.has(task.index) || state.thumbnailWindow?.nodes.has(task.index)) return 5;
			return 6;
		},

		getThumbnailSVG(index, state = context.state) {
			return state.pageCache.get(index)?.svg || state.thumbCache.get(index)?.svg || "";
		},

		queuePagePresentation(index, page, openSeq, flow = false) {
			const state = context.state;
			const inPage = state.pageCache.get(index) === page;
			const inThumb = state.thumbCache.get(index) === page;
			if (openSeq !== state.openSeq || (!inPage && !inThumb)) return Promise.resolve(null);
			let shell = flow && inPage ? pageView.pageShell(index) : null;
			const showThumbs = pageView.thumbnailsVisible();
			let thumb = showThumbs ? state.thumbnailWindow?.nodes.get(index)?.querySelector(".thumb-paper") || null : null;
			if (shell?.classList.contains("rendered") || state.pageObserver && !state.visiblePages.has(index) && index !== state.pageIndex) shell = null;
			const thumbKey = `${openSeq}:${state.editorInfo?.revision ?? 0}:${index}`;
			if (!showThumbs || thumb?.dataset.renderKey === thumbKey || state.thumbnailObserver && !state.visibleThumbnails.has(index) && index !== state.pageIndex) thumb = null;
			if (!shell && !thumb) return Promise.resolve(null);
			const queue = state.pagePresentQueue, current = queue.get(index);
			if (current?.page === page) {
				if (shell) { current.shell = shell; current.preview = false; }
				if (thumb) current.thumb = thumb;
				return current.promise;
			}
			current?.resolve(null);
			let resolve, reject;
			const promise = new Promise((done, fail) => { resolve = done; reject = fail; });
			queue.set(index, { index, page, openSeq, shell, thumb, view: true, preview: !shell, resolve, reject, promise });
			pageView.schedulePagePresentation();
			return promise;
		},

		schedulePagePresentation() {
			const tab = context.documentTab(), state = tab.state, openSeq = state.openSeq, loadSeq = state.pageLoadSeq;
			if (state.pagePresentFrame || !state.pagePresentQueue.size) return;
			state.pagePresentFrame = requestAnimationFrame(() => {
				state.pagePresentFrame = 0;
				if (context.activeTab !== tab || openSeq !== state.openSeq || loadSeq !== state.pageLoadSeq) return;
				const started = performance.now();
				do {
					const task = [...state.pagePresentQueue.values()].sort(pageView.comparePageRenderTask)[0];
					try {
						const inPage = state.pageCache.get(task.index) === task.page;
						const inThumb = state.thumbCache.get(task.index) === task.page;
						if (inPage || inThumb) {
							if (inPage && task.shell && pageView.pageShell(task.index) === task.shell && !task.shell.classList.contains("rendered")
								&& (!state.pageObserver || state.visiblePages.has(task.index) || task.index === state.pageIndex)) {
								const detached = !state.editing ? state.detachedPages.get(task.index) : null;
								if (detached && detached.openSeq === task.openSeq && detached.page === task.page) {
									pageView.mountPageSVG(task.index, task.page, task.openSeq, null);
								} else if (state.viewerFastScroll || state.editing) {
									pageView.mountPageSVG(task.index, task.page, task.openSeq, false);
								} else {
									task.text ||= pageView.createTextLayerParts(task.page.text);
									let text;
									do { text = task.text.next(); } while (!text.done && performance.now() - started < 6);
									if (!text.done) break;
									pageView.mountPageSVG(task.index, task.page, task.openSeq, text.value);
								}
							}
							if (task.thumb && pageView.thumbnailsVisible() && state.thumbnailWindow?.nodes.get(task.index)?.querySelector(".thumb-paper") === task.thumb) {
								pageView.updateThumbnail(task.index, task.openSeq);
							}
						}
						task.resolve(null);
					} catch (err) { task.reject(err); }
					state.pagePresentQueue.delete(task.index);
				} while (state.pagePresentQueue.size && performance.now() - started < 6);
				pageView.schedulePagePresentation();
			});
		},

		mountPageSVG(index, page, openSeq = context.state.openSeq, textLayer = null, options = {}) {
			if (openSeq !== context.state.openSeq) {
				return;
			}
			const shell = pageView.pageShell(index);
			if (!shell) {
				return;
			}
			const surface = shell.querySelector(".page-surface");
			const detached = !context.state.editing ? context.state.detachedPages.get(index) : null;
			if (!options.upgrade && detached && detached.openSeq === openSeq && detached.page === page) {
				context.state.detachedPages.delete(index);
				surface.replaceChildren(detached.fragment);
				if (detached.textPending) {
					if (context.state.viewerFastScroll) {
						shell.dataset.textPending = "1";
					} else {
						delete shell.dataset.textPending;
						const svg = surface.querySelector(":scope > .ofd-svg");
						const layer = textLayer || pageView.createTextLayer(page.text);
						if (svg?.nextSibling) surface.insertBefore(layer, svg.nextSibling);
						else surface.append(layer);
					}
				} else {
					delete shell.dataset.textPending;
				}
				clearFlowPageError(shell, index);
				shell.classList.add("rendered");
				context.renderSearchHighlights(index);
				const info = pageView.pageInfo(index);
				if (info) pageView.layoutPageShell(shell, info);
				return;
			}
			const svg = pageView.parseSVG(page.svg, `p${openSeq}-${index}`);
			svg.classList.add("ofd-svg");
			if (options.upgrade && shell.classList.contains("rendered") && pageView.displayMode() === "raster") {
				const existingRaster = surface.querySelector(":scope > .ofd-svg");
				if (existingRaster) {
					existingRaster.replaceWith(svg);
					clearFlowPageError(shell, index);
					return;
				}
			}
			const existingSvg = options.patch && context.state.editing && pageView.displayMode() === "svg" && !surface.classList.contains("cropping")
				? surface.querySelector(":scope > .ofd-svg") : null;
			if (existingSvg && shell.classList.contains("rendered")) {
				const editing = context.canvasEditor.input;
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
				patchSVGInPlace(existingSvg, svg, hiddenTextKeys);
				clearFlowPageError(shell, index);
				const existingText = surface.querySelector(":scope > .text-layer");
				if (existingText && (!page.textHash || surface.dataset.textHash !== page.textHash)) {
					existingText.remove();
					delete surface.dataset.textHash;
					shell.dataset.textPending = "1";
				} else if (!existingText) {
					shell.dataset.textPending = "1";
					delete surface.dataset.textHash;
				}
				if (context.state.editorInfo && pageView.displayMode() === "svg") {
					context.mountEditorObjects(index, page, surface);
				}
				if (!page.annotationsHash || surface.dataset.annotationsHash !== page.annotationsHash) {
					context.mountAnnotationNotes(index, surface, page.annotations);
					if (page.annotationsHash) surface.dataset.annotationsHash = page.annotationsHash;
				}
				if (!page.linksHash || surface.dataset.linksHash !== page.linksHash) {
					for (const link of surface.querySelectorAll(":scope > .page-link")) link.remove();
					context.mountPageLinks(page, surface);
					if (page.linksHash) surface.dataset.linksHash = page.linksHash;
				}
				context.renderSearchHighlights(index);
				const info = pageView.pageInfo(index);
				if (info) pageView.layoutPageShell(shell, info);
				return;
			}
			const preservedInk = context.state.editing && context.canvasEditor.hasPageInk?.(index)
				? surface.querySelector(":scope > .edit-ink-preview") : null;
			surface.replaceChildren(svg);
			if (preservedInk) surface.append(preservedInk);
			if (textLayer === false || context.state.editing) {
				shell.dataset.textPending = "1";
				delete surface.dataset.textHash;
			} else {
				delete shell.dataset.textPending;
				surface.append(textLayer || pageView.createTextLayer(page.text));
				if (page.textHash) surface.dataset.textHash = page.textHash;
				else delete surface.dataset.textHash;
			}
			if (context.state.editing && context.state.editorInfo && pageView.displayMode() === "svg") {
				context.mountEditorObjects(index, page, surface);
			}
			context.mountAnnotationNotes(index, surface, page.annotations);
			if (page.annotationsHash) surface.dataset.annotationsHash = page.annotationsHash;
			else delete surface.dataset.annotationsHash;
			context.mountPageLinks(page, surface);
			if (page.linksHash) surface.dataset.linksHash = page.linksHash;
			else delete surface.dataset.linksHash;
			clearFlowPageError(shell, index);
			shell.classList.add("rendered");
			context.renderSearchHighlights(index);
			const info = pageView.pageInfo(index);
			if (info) {
				pageView.layoutPageShell(shell, info);
			}
		},

		hydratePageTextLayer(index, shell = pageView.pageShell(index)) {
			const state = context.state;
			if (!state.doc || state.editing || !shell || shell.dataset.textPending !== "1") return false;
			const page = state.pageCache.get(index);
			if (!page) return false;
			const surface = shell.querySelector(".page-surface");
			if (!surface || surface.querySelector(":scope > .text-layer")) {
				delete shell.dataset.textPending;
				return true;
			}
			const svg = surface.querySelector(":scope > .ofd-svg");
			const layer = pageView.createTextLayer(page.text);
			if (svg?.nextSibling) surface.insertBefore(layer, svg.nextSibling);
			else surface.append(layer);
			if (page.textHash) surface.dataset.textHash = page.textHash;
			delete shell.dataset.textPending;
			context.renderSearchHighlights(index);
			return true;
		},

		hydrateTargetTextLayer(event) {
			if (!context.state.doc || context.state.editing) return;
			if (event.type === "pointermove" && !(event.buttons & 1)) return;
			let shell = event.target?.closest?.(".page-shell");
			if (!shell && event.type === "pointermove" && Number.isFinite(event.clientX) && Number.isFinite(event.clientY)) {
				shell = document.elementFromPoint(event.clientX, event.clientY)?.closest?.(".page-shell") || null;
			}
			if (shell?.dataset.textPending === "1") pageView.hydratePageTextLayer(Number(shell.dataset.pageIndex), shell);
		},

		hydratePendingTextLayers() {
			const state = context.state;
			if (!state.doc || state.viewerFastScroll || state.editing) return;
			const nodes = state.pageWindow?.nodes;
			if (!nodes) return;
			for (const [index, shell] of nodes) {
				if (shell.dataset.textPending === "1") pageView.hydratePageTextLayer(index, shell);
			}
		},

		markFlowPageError(index, err) {
			const shell = pageView.pageShell(index);
			if (!shell) {
				return;
			}
			shell.classList.add("error");
			const placeholder = shell.querySelector(".page-placeholder");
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
			const bytes = mapTotalBytes(state.pageCache)
				+ mapTotalBytes(state.svgImages)
				+ mapTotalBytes(state.svgFonts);
			const budget = pageCacheBudget(pageView.displayMode() === "raster");
			const cost = Math.max(512 << 10, bytes / Math.max(1, state.pageCache.size));
			const pageCount = state.doc.pageCount || 0;
			const maxAheadRows = layout > 1 ? 3 : 4;
			const maxAheadPages = maxAheadRows * layout;
			const parallelism = nativeHost?.parallelism || context.wasmWorker?.parallelism || 1;
			const budgetPages = Math.max(0, Math.floor((budget - bytes) / cost));
			const aheadCount = Math.min(maxAheadPages, Math.max(layout, parallelism * layout), budgetPages);
			for (let i = start; i < Math.min(pageCount, start + layout); i += 1) {
				pageView.renderFlowPage(i, { openSeq, priority: 1 });
			}
			for (let offset = 1; offset <= aheadCount; offset += 1) {
				const next = direction > 0 ? start + layout + offset - 1 : start - offset;
				if (next >= 0 && next < pageCount) pageView.renderFlowPage(next, { openSeq, priority: offset <= layout ? 3 : 4 });
			}
			if (budgetPages > aheadCount) {
				for (let offset = 1; offset <= layout; offset += 1) {
					const back = direction > 0 ? start - offset : start + layout + offset - 1;
					if (back >= 0 && back < pageCount) pageView.renderFlowPage(back, { openSeq, priority: 6 });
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
			const rowIndex = pageView.pageRowIndex(view, index);
			const row = rowMetrics(view, rowIndex);
			const viewportHeight = viewer.clientHeight;
			const viewportWidth = viewer.clientWidth;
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
			const maxLeft = Math.max(0, viewer.scrollWidth - viewportWidth);
			if (context.state.pageLayout > 1) {
				const inlineSpace = pageView.pageSpace();
				if (row.width <= viewportWidth - inlineSpace * 2 + 1) {
					viewer.scrollLeft = maxLeft / 2;
				} else {
					const hostLeft = Math.max(inlineSpace, (viewer.scrollWidth - view.hostWidth) / 2);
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

		schedulePageSync() {
			const state = context.state;
			if (!state.doc) return;
			const now = performance.now();
			const view = state.pageWindow;
			const scrollTop = view ? pageView.pageWindowTop(view) : context.el.viewerPanel.scrollTop;
			if (state.viewerLastScrollTime > 0) {
				const dt = Math.max(1, now - state.viewerLastScrollTime);
				const velocity = Math.abs(scrollTop - state.viewerLastScrollTop) / dt;
				if (velocity > FAST_SCROLL_VELOCITY) {
					state.viewerFastScroll = true;
				}
			}
			state.viewerLastScrollTop = scrollTop;
			state.viewerLastScrollTime = now;
			if (state.viewerFastScroll) {
				if (state.viewerScrollTimer) clearTimeout(state.viewerScrollTimer);
				const openSeq = state.openSeq, loadSeq = state.pageLoadSeq;
				state.viewerScrollTimer = setTimeout(() => {
					state.viewerScrollTimer = 0;
					if (openSeq !== context.state.openSeq || loadSeq !== context.state.pageLoadSeq) return;
					pageView.onViewerScrollSettled(openSeq);
				}, SCROLL_SETTLE_DELAY);
			}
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
			state.viewerFastScroll = false;
			state.viewerLastScrollTime = 0;
			for (const index of state.visiblePages) {
				const shell = pageView.pageShell(index);
				if (shell && !shell.classList.contains("rendered")) {
					pageView.renderFlowPage(index, { openSeq, priority: 2 });
				}
			}
			pageView.hydratePendingTextLayers();
			pageView.queueNearbyPages(state.pageIndex, openSeq);
			pageView.prunePageRenderQueue();
			if (pageView.displayMode() === "raster") pageView.scheduleRasterClarityCheck();
		},

		syncCurrentPageFromScroll() {
			if (context.state.openActionTask?.navigating) return;
			pageView.syncPageWindow(context.state.pageWindow);
			const navigation = context.state.pageNavigation;
			const top = context.state.pageWindow ? context.state.pageWindow.logicalTop : context.el.viewerPanel.scrollTop;
			if (navigation?.openSeq === context.state.openSeq && navigation.index === context.state.pageIndex
				&& (navigation.top === undefined || Math.abs(navigation.top - top) < 1 && Math.abs(navigation.left - context.el.viewerPanel.scrollLeft) < 1)) return;
			context.state.pageNavigation = null;
			if (context.canvasEditor.input || context.canvasEditor.drag || context.canvasEditor.crop) return;
			const shell = pageView.pageShellFromView();
			if (!shell) {
				return;
			}
			const nextIndex = Number.parseInt(shell.dataset.pageIndex, 10);
			if (Number.isFinite(nextIndex) && nextIndex !== context.state.pageIndex) {
				pageView.setCurrentPage(nextIndex);
				if (!context.state.viewerFastScroll) pageView.queueNearbyPages(nextIndex);
				if (pageView.pageHasOpenAction(nextIndex)) context.scheduleOpenActions();
			}
			pageView.prunePageRenderQueue();
		},

		isPageProtectedFromPrune(index, preview, state = context.state) {
			if (preview) {
				if (!pageView.thumbnailsVisible()) return false;
				if (index === state.pageIndex) return true;
				if (state.visibleThumbnails.has(index) || state.thumbnailWindow?.nodes.has(index)) return true;
				return false;
			}
			const layout = state.pageLayout;
			const start = pageView.pageGroupStart(state.pageIndex);
			const direction = state.pagePrefetchDirection || 1;
			const minProtected = direction > 0 ? start - layout * 2 : start - layout * 3;
			const maxProtected = direction > 0 ? start + layout * 4 - 1 : start + layout * 3 - 1;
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
		},

		pageShellFromView() {
			const view = context.state.pageWindow, count = context.state.doc?.pageCount || 0;
			if (!view || !count || view.rowCount < 1) {
				return pageView.pageShell(context.state.pageIndex);
			}
			const viewer = context.el.viewerPanel;
			const viewportHeight = viewer.clientHeight;
			const viewportWidth = viewer.clientWidth;
			const scrollLeft = viewer.scrollLeft;
			const inset = pageView.windowInset(view);
			const top = view.logicalTop ?? pageView.pageWindowTop(view);
			const bottom = top + viewportHeight;
			const atBottom = view.total + inset * 2 > viewportHeight + 1 && bottom >= view.total + inset - 1;
			let rowIndex = 0;
			if (atBottom) {
				const currentRowIndex = pageView.pageRowIndex(view, context.state.pageIndex);
				const currentRow = rowMetrics(view, currentRowIndex);
				if (currentRow && currentRow.top >= top - 1 && currentRow.top + currentRow.height <= bottom + 1) {
					return pageView.pageShell(context.state.pageIndex);
				}
				rowIndex = view.rowCount - 1;
			} else if (context.state.continuous) {
				if (top <= 1) {
					rowIndex = 0;
				} else {
					const firstVisibleRow = pageView.virtualRowIndex(view, Math.max(0, top));
					const firstRow = rowMetrics(view, firstVisibleRow);
					const adaptiveOffset = firstRow ? Math.min(viewportHeight * 0.3, Math.max(24, firstRow.height * 0.45)) : viewportHeight * 0.3;
					const focusY = Math.max(0, Math.min(view.total, top + adaptiveOffset));
					rowIndex = pageView.virtualRowIndex(view, focusY);
					const lastVisibleRow = pageView.virtualRowIndex(view, Math.min(view.total, bottom));
					let bestRow = rowIndex;
					let bestVisible = 0;
					const focusRow = rowMetrics(view, rowIndex);
					if (focusRow) {
						bestVisible = Math.max(0, Math.min(bottom, focusRow.top + focusRow.height) - Math.max(top, focusRow.top));
					}
					for (let r = firstVisibleRow; r <= lastVisibleRow; r++) {
						const candidate = rowMetrics(view, r);
						const vis = Math.max(0, Math.min(bottom, candidate.top + candidate.height) - Math.max(top, candidate.top));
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
					const y = top + viewportHeight * ratio;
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
					const mid = Math.max(0, Math.min(view.total, top + viewportHeight * 0.45));
					rowIndex = pageView.virtualRowIndex(view, mid);
					const row = rowMetrics(view, rowIndex);
					if (row && mid > row.top + row.height && rowIndex + 1 < view.rowCount) {
						const nextRow = rowMetrics(view, rowIndex + 1);
						if (Math.abs(nextRow.top - mid) < Math.abs(mid - (row.top + row.height))) rowIndex++;
					}
				}
			}
			const row = rowMetrics(view, rowIndex);
			if (!row) return pageView.pageShell(context.state.pageIndex);
			if (context.state.pageLayout === 1 || row.start === row.end) {
				return pageView.pageShell(row.start);
			}
			const hostLeft = Math.max(pageView.pageSpace(), (viewer.scrollWidth - view.hostWidth) / 2);
			const current = context.state.pageIndex;
			const visibleAreaOf = (index) => {
				const pLeft = hostLeft + itemLeft(view, index) - scrollLeft;
				const pRight = pLeft + itemWidth(view, index);
				const pTop = itemOffset(view, index) - top;
				const pBottom = pTop + (itemHeight(view, index) || row.height);
				return Math.max(0, Math.min(viewportWidth, pRight) - Math.max(0, pLeft))
					* Math.max(0, Math.min(viewportHeight, pBottom) - Math.max(0, pTop));
			};
			if (current >= row.start && current <= row.end && visibleAreaOf(current) > 1) {
				return pageView.pageShell(current);
			}
			let bestIndex = row.start, bestArea = -1;
			for (let index = row.start; index <= row.end; index++) {
				const area = visibleAreaOf(index);
				if (area > bestArea + 1) { bestIndex = index; bestArea = area; }
			}
			return pageView.pageShell(bestIndex);
		},

		setCurrentPage(index) {
			if (index !== context.state.pageIndex && !context.state.openActionTask?.navigating) context.state.openActionTask = null;
			context.state.pageIndex = index;
			pageView.prunePageRenderQueue();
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
			context.updateControls();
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

		updatePageListCurrent(force = false) {
			const state = context.state;
			const view = state.thumbnailWindow;
			if (!view) return;
			const index = state.pageIndex;
			const pairIndex = pageView.pairPageIndex(index);
			if (!force && state.pageListCurrent === index && state.pageListPair === pairIndex) return;
			state.pageListCurrent = index;
			state.pageListPair = pairIndex;
			if (state.showPages && !context.el.pageList.hidden) pageView.scheduleRevealThumbnail(index, force);
			for (const [itemIndex, item] of view.nodes) {
				pageView.setPageItemCurrent(item, itemIndex === index);
				pageView.setPageItemPairCurrent(item, itemIndex === pairIndex);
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
			pageView.layoutPages();
			pageView.layoutThumbnails();
			pageView.updatePageListCurrent(true);
			if (pageView.defaultView().fitMode === "height") pageView.fitHeight();
			else pageView.fitWidth();
			pageView.queueNearbyPages(state.pageIndex);
		},

		layoutPages() {
			const doc = context.state.doc;
			if (!doc) {
				return;
			}
			if (context.canvasEditor.drag) context.canvasEditor.cancel();
			const view = context.state.pageWindow;
			if (!view) return;
			pageView.invalidateWindowMetrics(view);
			const anchor = view.rowCount > 0 ? pageView.pageWindowAnchor(view) : { index: context.state.pageIndex, offset: -pageView.pageBlockSpace() };
			const gap = context.state.continuous ? 0 : Math.max(context.state.pageLayout > 1 ? PAGE_LAYOUT_GAP : 0, Number.parseFloat(getComputedStyle(context.el.svgHost).rowGap) || 0);
			const count = doc.pageCount || 0;
			const sparse = getSparseSizes(doc);
			const uniform = Boolean(sparse && sparse.overrides.size === 0 && count > 0);
			view.nodeStyles.clear();
			context.el.svgHost.classList.toggle("two-page", context.state.pageLayout > 1);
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
				} else {
					const offsets = new Float64Array(count + 1);
					const heights = new Float64Array(count);
					const widths = new Float64Array(count);
					const lefts = new Float64Array(count);
					const rowOffsets = new Float64Array(rowCount + 1);
					const rowHeights = new Float64Array(rowCount);
					const rowWidths = new Float64Array(rowCount);
					let top = 0, maxWidth = 1;
					for (let rowIdx = 0; rowIdx < rowCount; rowIdx++) {
						const start = rowIdx * 2;
						const end = Math.min(count - 1, start + 1);
						const p0 = pageView.pageViewSize(sparse ? (sparse.overrides.get(start) || sparse.base) : pageView.pageInfo(start));
						const w0 = p0.width * factor;
						const h0 = p0.height * factor;
						let groupWidth = w0, rowHeight = h0;
						offsets[start] = top;
						heights[start] = Math.max(1, h0);
						widths[start] = Math.max(1, w0);
						if (end > start) {
							const p1 = pageView.pageViewSize(sparse ? (sparse.overrides.get(end) || sparse.base) : pageView.pageInfo(end));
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
				view.host.style.width = `${view.hostWidth}px`;
				for (const [index, shell] of view.nodes) pageView.layoutPageShell(shell, pageView.pageInfo(index));
				const targetIndex = Math.max(0, Math.min(anchor.index, count - 1));
				const targetRow = rowMetrics(view, pageView.pageRowIndex(view, targetIndex));
				pageView.syncPageWindow(view, (targetRow ? targetRow.top : 0) + anchor.offset);
				pageView.resetScrollTracker(view);
				return;
			}
			view.columns = 0;
			view.lefts = null;
			view.pageCount = count;
			view.rowCount = count;
			for (const shell of view.nodes.values()) {
				shell.style.removeProperty("left");
				shell.style.removeProperty("right");
				shell.style.removeProperty("transform");
			}
			const maxWidth = context.state.fitMode === "width" ? pageView.widthFitTargetWidth()
				: context.state.fitMode === "height" ? pageView.heightFitMaxWidth() : null;
			if (uniform) {
				const size = pageView.pageViewSize(sparse.base);
				const scale = pageView.pageScale(sparse.base, context.state.scale, context.state.fitMode, maxWidth);
				const h = Math.max(1, size.height * MM_TO_PX) * scale;
				const w = Math.max(1, size.width * MM_TO_PX) * scale;
				const step = h + gap;
				view.uniform = { step, rowHeight: h, rowWidth: w, singleWidth: w, itemWidth: w, itemHeight: h, left0: 0, left1: 0, lastLeft: 0, scale: 1 };
				view.offsets = makeUniformOffsets(view);
				view.heights = null;
				view.widths = null;
				view.rowOffsets = null;
				view.rowHeights = null;
				view.rowWidths = null;
				view.gap = gap;
				view.total = Math.max(0, count * step - gap);
				view.hostWidth = Math.max(1, w);
			} else {
				const offsets = new Float64Array(count + 1);
				const heights = new Float64Array(count);
				const widths = new Float64Array(count);
				let width = 1, top = 0;
				for (let index = 0; index < count; index++) {
					const page = sparse ? (sparse.overrides.get(index) || sparse.base) : pageView.pageInfo(index);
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
			view.host.style.width = `${view.hostWidth}px`;
			for (const [index, shell] of view.nodes) pageView.layoutPageShell(shell, pageView.pageInfo(index));
			const targetIndex = Math.max(0, Math.min(anchor.index, count - 1));
			pageView.syncPageWindow(view, (count > 0 ? itemOffset(view, targetIndex) : 0) + anchor.offset);
			pageView.resetScrollTracker(view);
		},

		layoutPageShell(shell, page) {
			if (!page) return;
			const width = Math.max(1, page.width * MM_TO_PX);
			const height = Math.max(1, page.height * MM_TO_PX);
			const size = pageView.pageViewSize(page);
			const viewWidth = Math.max(1, size.width * MM_TO_PX);
			const viewHeight = Math.max(1, size.height * MM_TO_PX);
			const scale = pageView.pageScale(page);
			shell.style.width = `${viewWidth * scale}px`;
			shell.style.height = `${viewHeight * scale}px`;
			shell.dataset.spreadCol = String(page.index % 2);
			const pageCount = context.state.doc?.pageCount || 0;
			if (context.state.pageLayout > 1 && page.index % 2 === 0 && page.index + 1 < pageCount) shell.dataset.spreadPair = "1";
			else delete shell.dataset.spreadPair;
			const surface = shell.querySelector(".page-surface");
			if (surface) {
				surface.style.width = `${width}px`;
				surface.style.height = `${height}px`;
				const x = context.state.rotation === 90 || context.state.rotation === 180 ? viewWidth : 0;
				const y = context.state.rotation >= 180 ? viewHeight : 0;
				surface.style.transform = `scale(${scale}) translate(${x}px, ${y}px) rotate(${context.state.rotation}deg)`;
				surface.style.setProperty("--surface-scale", String(scale));
				surface.style.setProperty("--surface-rotation", `${context.state.rotation}deg`);
				surface.classList.toggle("sideways", context.state.rotation % 180 !== 0);
				surface._layoutNotes?.();
			}
		},

		renderPageList() {
			context.el.pageList.replaceChildren();
			context.state.thumbnailWindow = null;
			context.state.pageListCurrent = null;
			context.state.pageListPair = -1;
			context.state.visibleThumbnails.clear();
			if (!context.state.doc) {
				context.el.pageList.style.height = "";
				context.el.pageList.classList.remove("virtual-pages", "grouped-pages");
				context.el.navigationContent.scrollTop = 0;
				return;
			}
			if (context.state.thumbnailObserver) {
				context.state.thumbnailObserver.disconnect();
				context.state.thumbnailObserver = null;
			}
			if (context.state.pageSelection.size) {
				if (!context.state.editing) context.state.pageSelection.clear();
				else {
					for (const id of context.state.pageSelection) if (context.pageIndexByID(context.state.doc.pages, id) < 0) context.state.pageSelection.delete(id);
				}
			}
			context.state.thumbnailWindow = pageView.createPageWindow(context.el.pageList, context.el.navigationContent, 180, pageView.createThumbnail, pageView.releaseThumbnail, pageView.observeThumbnail);
			pageView.layoutThumbnails();
			pageView.updatePageListCurrent(true);
			context.syncPageSelection();
		},

		createThumbnail(page) {
			const openSeq = context.state.openSeq;
			const button = document.createElement("button");
			button.type = "button";
			button.className = "page-list-item";
			button.dataset.pageIndex = String(page.index);
			if (context.state.editing) button.setAttribute("data-pressed", String(context.state.pageSelection.has(page.id)));
			button.title = `${context.formatSize(page.width)} x ${context.formatSize(page.height)} mm`;
			pageView.setPageItemCurrent(button, page.index === context.state.pageIndex);
			pageView.setPageItemPairCurrent(button, page.index === pageView.pairPageIndex(context.state.pageIndex));
			pageView.layoutThumbnail(button, page);
			const thumb = document.createElement("span");
			thumb.className = "thumb-paper";
			pageView.setThumbnailContent(thumb, pageView.getThumbnailSVG(page.index), page.index, openSeq);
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
			const thumb = button.querySelector(".thumb-paper");
			if (thumb?.dataset.renderKey) pageView.detachThumbnailSVG(thumb, index);
			context.state.thumbnailObserver?.unobserve(button);
			context.state.visibleThumbnails.delete(index);
			return true;
		},

		detachThumbnailSVG(container, index) {
			if (!container) return;
			const state = context.state;
			const renderKey = container.dataset.renderKey;
			const svg = renderKey ? container.querySelector(":scope > .thumb-svg") : null;
			if (svg && pageView.thumbnailsVisible() && (state.pageCache.has(index) || state.thumbCache.has(index))) {
				const detached = getDetachedThumbs(state);
				detached.delete(index);
				detached.set(index, { renderKey, svg });
				while (detached.size > DETACHED_THUMB_LIMIT) {
					detached.delete(detached.keys().next().value);
				}
				svg.remove();
			}
		},

		layoutThumbnails() {
			const view = context.state.thumbnailWindow;
			const doc = context.state.doc;
			if (!view || !doc) return;
			const visible = pageView.thumbnailsVisible();
			pageView.invalidateWindowMetrics(view);
			const inset = visible ? pageView.windowInset(view) : Number.parseFloat(getComputedStyle(view.viewport).paddingTop) || 0;
			const anchor = visible && view.rowCount > 0 ? pageView.pageWindowAnchor(view) : view.anchor || { index: context.state.pageIndex, offset: -inset };
			view.rotation = context.state.rotation;
			view.layout = context.state.pageLayout;
			view.nodeStyles.clear();
			view.host.classList.toggle("grouped-pages", context.state.pageLayout > 1);
			const gap = Number.parseFloat(getComputedStyle(view.host).columnGap) || 0;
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
					view.offsets = makeUniformOffsets(view);
					view.heights = null;
					view.lefts = null;
					view.scales = null;
					view.rowOffsets = null;
					view.rowHeights = null;
					view.rowWidths = null;
					view.gap = gap;
					view.total = Math.ceil(Math.max(0, rowCount * step - gap));
					view.host.style.height = `${Math.min(SCROLL_SEGMENT_SIZE, view.total)}px`;
					return;
				}
				const offsets = new Float64Array(count + 1);
				const heights = new Float64Array(count);
				const rowOffsets = layout > 1 ? new Float64Array(rowCount + 1) : offsets;
				const rowHeights = layout > 1 ? new Float64Array(rowCount) : heights;
				const lefts = layout > 1 ? new Float64Array(count) : null;
				const scales = layout > 1 ? new Float64Array(count) : null;
				let top = 0;
				for (let rowIdx = 0; rowIdx < rowCount; rowIdx++) {
					const start = rowIdx * layout;
					const end = Math.min(count - 1, start + layout - 1);
					if (layout === 1) {
						const size = pageView.pageViewSize(sparse ? (sparse.overrides.get(start) || sparse.base) : pageView.pageInfo(start));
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
						const size = pageView.pageViewSize(sparse ? (sparse.overrides.get(index) || sparse.base) : pageView.pageInfo(index));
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
				view.offsets = offsets;
				view.heights = heights;
				view.lefts = lefts;
				view.scales = scales;
				view.rowOffsets = rowOffsets;
				view.rowHeights = rowHeights;
				view.rowWidths = null;
				view.gap = gap;
				view.total = Math.ceil(Math.max(0, top - gap));
				view.host.style.height = `${Math.min(SCROLL_SEGMENT_SIZE, view.total)}px`;
			};
			if (visible && !uniform && rowCount > 0 && view.viewport.scrollHeight <= view.viewport.clientHeight && rowCount * 106 > view.viewport.clientHeight) {
				view.host.style.height = `${Math.min(SCROLL_SEGMENT_SIZE, Math.max(view.viewport.clientHeight + 1, rowCount * 120))}px`;
			}
			let width = pageView.thumbnailHostWidth() || view.width || 180;
			measure(width);
			const nextWidth = pageView.thumbnailHostWidth();
			if (nextWidth && Math.abs(nextWidth - width) >= 1) {
				measure(nextWidth);
				view.width = nextWidth;
			}
			for (const [index, button] of view.nodes) {
				pageView.layoutThumbnail(button, pageView.pageInfo(index));
			}
			const targetIndex = Math.max(0, Math.min(anchor.index, count - 1));
			const targetRow = rowMetrics(view, pageView.pageRowIndex(view, targetIndex));
			view.pendingTop = (targetRow ? targetRow.top : 0) + anchor.offset;
			if (visible) {
				pageView.syncPageWindow(view, view.pendingTop);
				view.pendingTop = null;
				pageView.resetScrollTracker(view);
			}
		},

		thumbnailHostWidth() {
			if (context.el.pageList.clientWidth) return context.el.pageList.clientWidth;
			const navWidth = context.el.navigationContent.clientWidth;
			if (!navWidth) return 0;
			const navStyle = getComputedStyle(context.el.navigationContent);
			return Math.max(0, navWidth - (Number.parseFloat(navStyle.paddingLeft) || 0) - (Number.parseFloat(navStyle.paddingRight) || 0));
		},

		syncThumbnailWindow(fromScroll = false) {
			const state = context.state;
			const view = state.thumbnailWindow;
			if (!view || !pageView.thumbnailsVisible()) return;
			if (fromScroll) {
				const now = performance.now();
				const scrollTop = pageView.pageWindowTop(view);
				if (state.thumbLastScrollTime > 0) {
					const dt = Math.max(1, now - state.thumbLastScrollTime);
					const velocity = Math.abs(scrollTop - state.thumbLastScrollTop) / dt;
					if (velocity > FAST_SCROLL_VELOCITY) state.thumbFastScroll = true;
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
						for (const index of context.state.visibleThumbnails) {
							const thumb = context.state.thumbnailWindow?.nodes.get(index)?.querySelector(".thumb-paper");
							if (thumb && !thumb.dataset.renderKey) pageView.renderThumbnail(index, openSeq);
						}
						pageView.prunePageRenderQueue();
					}, THUMB_SETTLE_DELAY);
				}
			}
			const hostWidth = pageView.thumbnailHostWidth();
			if (hostWidth && (Math.abs((view.width || 0) - hostWidth) >= 1 || view.rotation !== state.rotation || view.layout !== state.pageLayout)) pageView.layoutThumbnails();
			const hadPending = view.pendingTop !== null && view.pendingTop !== undefined;
			pageView.syncPageWindow(view, view.pendingTop ?? null);
			view.pendingTop = null;
			if (hadPending) pageView.resetScrollTracker(view);
			if (!state.thumbFastScroll) {
				const currentThumb = view.nodes.get(state.pageIndex)?.querySelector(".thumb-paper");
				if (currentThumb && !currentThumb.dataset.renderKey) pageView.renderThumbnail(state.pageIndex, state.openSeq);
				for (const index of state.visibleThumbnails) {
					const thumb = view.nodes.get(index)?.querySelector(".thumb-paper");
					if (thumb && !thumb.dataset.renderKey) pageView.renderThumbnail(index, state.openSeq);
				}
			}
			pageView.prunePageRenderQueue();
		},

		scheduleRevealThumbnail(index, immediate = false) {
			const state = context.state;
			if (state.revealThumbTimer) {
				clearTimeout(state.revealThumbTimer);
				state.revealThumbTimer = 0;
			}
			if (immediate || !state.viewerFastScroll && !state.scrollFrame) {
				pageView.revealThumbnail(index);
				return;
			}
			const openSeq = state.openSeq;
			state.revealThumbTimer = setTimeout(() => {
				state.revealThumbTimer = 0;
				if (openSeq !== context.state.openSeq) return;
				pageView.revealThumbnail(context.state.pageIndex);
			}, REVEAL_THUMB_DEBOUNCE);
		},

		revealThumbnail(index) {
			pageView.syncThumbnailWindow();
			const view = context.state.thumbnailWindow;
			if (!view || view.rowCount < 1) return;
			const inset = pageView.windowInset(view);
			const padBottom = pageView.windowPadBottom(view);
			const top = view.logicalTop ?? pageView.pageWindowTop(view);
			const viewHeight = context.el.navigationContent.clientHeight;
			const row = rowMetrics(view, pageView.pageRowIndex(view, index));
			if (!row) return;
			const start = row.top, end = row.top + row.height;
			if (start - inset >= top && end + padBottom <= top + viewHeight) return;
			const target = start - inset < top
				? Math.floor(start - inset)
				: Math.min(start - inset, Math.ceil(end + padBottom - viewHeight));
			pageView.syncPageWindow(view, target);
			if (context.state.thumbScrollTimer) {
				clearTimeout(context.state.thumbScrollTimer);
				context.state.thumbScrollTimer = 0;
			}
			context.state.thumbFastScroll = false;
			pageView.resetScrollTracker(view);
		},

		resetThumbnails() {
			clearThumbRefreshTimers();
			context.state.visibleThumbnails.clear();
			getDetachedThumbs(context.state).clear();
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
					button.style.removeProperty("transform");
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
				button.style.removeProperty("transform");
				button.style.removeProperty("--thumb-paper-width");
				button.style.removeProperty("--thumb-paper-height");
			}
			button.style.setProperty("--thumb-ratio", `${size.width} / ${size.height}`);
			button.style.setProperty("--thumb-width", `${page.width / size.width * 100}%`);
			button.style.setProperty("--thumb-height", `${page.height / size.height * 100}%`);
			button.style.setProperty("--thumb-rotation", `${context.state.rotation}deg`);
		},

		setThumbnailContent(container, svgText, index, openSeq = context.state.openSeq) {
			const renderKey = `${openSeq}:${context.state.editorInfo?.revision ?? 0}:${index}`;
			if (svgText && container.dataset.renderKey === renderKey) {
				return;
			}
			delete container.dataset.renderKey;
			container.replaceChildren();
			if (!svgText) {
				container.classList.remove("error");
				container.classList.add("pending");
				container.textContent = String(index + 1);
				return;
			}
			const detached = getDetachedThumbs(context.state);
			const cached = detached.get(index);
			if (cached && cached.renderKey === renderKey) {
				detached.delete(index);
				container.classList.remove("pending", "error");
				container.append(cached.svg);
				container.dataset.renderKey = renderKey;
				return;
			}
			try {
				const svg = pageView.parseSVG(svgText, `t${openSeq}-${index}`);
				svg.classList.add("thumb-svg");
				container.classList.remove("pending", "error");
				container.append(svg);
				container.dataset.renderKey = renderKey;
			} catch {
				container.classList.add("error");
				container.textContent = String(index + 1);
			}
		},

		observeThumbnail(button, index, openSeq = context.state.openSeq) {
			if (!button) return;
			const observer = pageView.thumbnailObserver();
			if (observer) {
				observer.observe(button);
			}
			if (pageView.thumbnailsVisible() && (index === context.state.pageIndex || !observer)) {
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
					if (openSeq !== context.state.openSeq) {
						return;
					}
					for (const entry of entries) {
						const index = Number.parseInt(entry.target.dataset.pageIndex, 10);
						if (context.state.thumbnailWindow && context.state.thumbnailWindow.nodes.get(index) !== entry.target) continue;
						if (!entry.isIntersecting) {
							context.state.visibleThumbnails.delete(index);
							const thumb = entry.target.querySelector(".thumb-paper");
							if (thumb?.dataset.renderKey) {
								pageView.detachThumbnailSVG(thumb, index);
								pageView.setThumbnailContent(thumb, "", index, openSeq);
							}
							continue;
						}
						context.state.visibleThumbnails.add(index);
						if (pageView.thumbnailsVisible()) pageView.renderThumbnail(index, openSeq);
					}
					pageView.prunePageRenderQueue();
					pageView.trimPageCache();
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
			if (!current() || !state.doc || !pageView.thumbnailsVisible()) {
				return;
			}
			const cachedSVG = pageView.getThumbnailSVG(index, state);
			if (cachedSVG) {
				const cachedPage = state.pageCache.get(index) || state.thumbCache.get(index);
				if (cachedPage) await pageView.queuePagePresentation(index, cachedPage, openSeq);
				return;
			}
			if (state.thumbFastScroll && index !== state.pageIndex) return;
			try {
				const page = await pageView.loadPageData(index, { openSeq, priority: 5, preview: true, view: true });
				if (!current() || !page) {
					return;
				}
				await pageView.queuePagePresentation(index, page, openSeq);
				if (!current()) return;
				pageView.trimPageCache();
			} catch (err) {
				if (err?.name === "AbortError" || !current()) return;
				pageView.markThumbnailError(index);
			}
		},

		updateThumbnail(index, openSeq = context.state.openSeq) {
			if (openSeq !== context.state.openSeq || !pageView.thumbnailsVisible() || (context.state.thumbnailObserver && !context.state.visibleThumbnails.has(index) && index !== context.state.pageIndex)) {
				return;
			}
			const thumb = context.state.thumbnailWindow?.nodes.get(index)?.querySelector(".thumb-paper")
				|| context.el.pageList.querySelector(`[data-page-index="${index}"] .thumb-paper`);
			if (thumb) {
				pageView.setThumbnailContent(thumb, pageView.getThumbnailSVG(index), index, openSeq);
			}
		},

		scheduleThumbnailRefresh(index, openSeq = context.state.openSeq) {
			const state = context.state;
			getDetachedThumbs(state).delete(index);
			const existing = thumbRefreshTimers.get(index);
			if (existing) {
				clearTimeout(existing.timer);
				if (existing.idle && typeof cancelIdleCallback === "function") cancelIdleCallback(existing.idle);
				thumbRefreshTimers.delete(index);
			}
			const thumb = state.thumbnailWindow?.nodes.get(index)?.querySelector(".thumb-paper")
				|| context.el.pageList.querySelector(`[data-page-index="${index}"] .thumb-paper`);
			if (!thumb) return;
			delete thumb.dataset.renderKey;
			const visible = pageView.thumbnailsVisible()
				&& (!state.thumbnailObserver || state.visibleThumbnails.has(index) || index === state.pageIndex);
			if (!visible) return;
			const entry = { timer: 0, idle: 0 };
			const run = () => {
				if (thumbRefreshTimers.get(index) === entry) thumbRefreshTimers.delete(index);
				if (openSeq !== context.state.openSeq) return;
				if (!pageView.getThumbnailSVG(index)) pageView.renderThumbnail(index, openSeq);
				else pageView.updateThumbnail(index, openSeq);
			};
			entry.timer = setTimeout(() => {
				entry.timer = 0;
				if (typeof requestIdleCallback === "function") entry.idle = requestIdleCallback(run, { timeout: 250 });
				else run();
			}, 120);
			thumbRefreshTimers.set(index, entry);
		},

		markThumbnailError(index) {
			const thumb = context.state.thumbnailWindow?.nodes.get(index)?.querySelector(".thumb-paper")
				|| context.el.pageList.querySelector(`[data-page-index="${index}"] .thumb-paper`);
			if (thumb) {
				delete thumb.dataset.renderKey;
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
			const anchor = state.fitMode !== "height" ? pageView.scaleAnchor() : null;
			pageView.setContinuous(!state.continuous);
			if (state.pageWindow) {
				pageView.updateFitSpace();
				pageView.layoutPages();
			}
			context.clearRegionHighlights();
			if (state.fitMode === "free") {
				pageView.restoreScaleAnchor(anchor);
			} else {
				pageView.applyFit(false);
				if (state.fitMode === "width" && anchor) pageView.restoreScaleAnchor(anchor);
				else pageView.scrollToPage(state.pageIndex);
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
			const anchor = context.state.fitMode !== "height" ? pageView.scaleAnchor() : null;
			context.state.rotation = (context.state.rotation + 90) % 360;
			context.clearRegionHighlights();
			context.el.viewerPanel.classList.remove("single-page-fits-height");
			pageView.layoutPages();
			pageView.layoutThumbnails();
			if (context.state.fitMode === "free") {
				pageView.updateFitSpace();
			} else {
				pageView.applyFit(false);
			}
			if (context.state.fitMode !== "height" && anchor) pageView.restoreScaleAnchor(anchor);
			else pageView.scrollToPage(context.state.pageIndex);
			if (pageView.thumbnailsVisible()) pageView.revealThumbnail(context.state.pageIndex);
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
			context.state.pan = { id: event.pointerId, x: event.clientX + context.el.viewerPanel.scrollLeft,
				y: event.clientY + (context.state.pageWindow ? pageView.pageWindowTop(context.state.pageWindow) : context.el.viewerPanel.scrollTop) };
			context.el.viewerPanel.setPointerCapture(event.pointerId);
			context.el.viewerPanel.classList.add("panning");
			context.canvasEditor.focus();
		},

		movePan(event) {
			const pan = context.state.pan;
			if (!pan || event.pointerId !== pan.id) {
				return;
			}
			context.el.viewerPanel.scrollLeft = pan.x - event.clientX;
			if (context.state.pageWindow) {
				pageView.syncPageWindow(context.state.pageWindow, pan.y - event.clientY);
				pageView.schedulePageSync();
			} else {
				context.el.viewerPanel.scrollTop = pan.y - event.clientY;
			}
		},

		endPan(event) {
			const pan = context.state.pan;
			if (!pan || (event && event.pointerId !== pan.id)) {
				return;
			}
			context.state.pan = null;
			pageView.resetRelativeScroll();
			context.el.viewerPanel.classList.remove("panning");
			if (context.el.viewerPanel.hasPointerCapture(pan.id)) {
				context.el.viewerPanel.releasePointerCapture(pan.id);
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
			pageView.setScale(pageView.fitWidthScale(page), updateStatus, "width");
			if (updateStatus) {
				pageView.scrollToPage(context.state.pageIndex);
			}
		},

		fitWidthScale(page) {
			return pageView.fitPageScale(page, "width");
		},

		fitPageScale(page, mode) {
			const doc = context.state.doc;
			const pageCount = doc?.pageCount || 0;
			const layout = context.state.pageLayout;
			const size = layout > 1 ? pageView.pageGroupSize(page.index) : pageView.pageViewSize(page);
			const width = Math.max(1, size.width * MM_TO_PX), height = Math.max(1, size.height * MM_TO_PX);
			const space = pageView.pageSpace(), gap = layout > 1 && !context.state.continuous ? PAGE_LAYOUT_GAP : 0;
			const singleMode = layout === 1;
			const items = [];
			let maxGroupWidth = 0, maxGroupGap = 0, maxGroupHeight = height, contentHeight = 0, rowCount = 0;
			const sparse = getSparseSizes(doc);
			if (sparse) {
				const defSize = pageView.pageViewSize(sparse.base);
				const defW = Math.max(1, defSize.width * MM_TO_PX), defH = Math.max(1, defSize.height * MM_TO_PX);
				rowCount = Math.ceil(pageCount / layout);
				const overrideStarts = new Set();
				for (const idx of sparse.overrides.keys()) {
					overrideStarts.add(Math.floor(idx / layout) * layout);
				}
				if (singleMode) {
					const defaultCount = Math.max(0, pageCount - overrideStarts.size);
					if (defaultCount > 0) items.push({ width: defW, height: defH, gap: 0, count: defaultCount });
				} else {
					const defaultRowCount = Math.max(0, rowCount - overrideStarts.size);
					if (defaultRowCount > 0) {
						const pairW = defW * (pageCount > 1 ? 2 : 1), pairGap = pageCount > 1 ? gap : 0;
						maxGroupWidth = pairW;
						maxGroupGap = pairGap;
						maxGroupHeight = Math.max(maxGroupHeight, defH);
						contentHeight = defH * defaultRowCount;
						items.push({ width: pairW, height: defH, gap: pairGap, count: defaultRowCount });
					}
				}
				for (const start of overrideStarts) {
					const item = layout > 1 ? pageView.pageGroupSize(start) : pageView.pageViewSize(pageSizeAt(doc, start));
					const itemWidth = Math.max(1, item.width * MM_TO_PX), itemHeight = Math.max(1, item.height * MM_TO_PX);
					const itemGap = layout > 1 && item.count > 1 ? gap : 0;
					items.push({ width: itemWidth, height: itemHeight, gap: itemGap, count: 1 });
					if (!singleMode) {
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
					items.push({ width: itemWidth, height: itemHeight, gap: itemGap, count: 1 });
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
					for (const item of items) {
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
					for (const item of items) {
						const itemScale = mode === "width" ? Math.min(4, maxPageWidth / item.width) : Math.min(scale, maxPageWidth / item.width);
						totalHeight += item.height * itemScale * (item.count || 1);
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
			pageView.setScale(pageView.fitPageScale(page, "height"), updateStatus, "height");
			if (updateStatus) {
				pageView.scrollToPage(context.state.pageIndex);
			}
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

		setScale(nextScale, updateStatus = true, fitMode = "free") {
			if (updateStatus !== false && hasPendingEdit()) {
				deferAfterPendingEdit(context.documentTab(), () => pageView.setScale(nextScale, true, fitMode));
				return;
			}
			const anchor = updateStatus && fitMode === "free" ? pageView.scaleAnchor() : null;
			const scale = Math.min(4, fitMode === "free" ? Math.max(0.2, nextScale) : nextScale);
			if (fitMode !== "height" || context.state.pageLayout > 1) heightFitWidthLimit = 0;
			if (fitMode !== "width" || context.state.pageLayout > 1) widthFitTarget = 0;
			const layoutChanged = scale !== context.state.scale || fitMode !== context.state.fitMode
				|| heightFitWidthLimit !== appliedHeightFitWidthLimit || widthFitTarget !== appliedWidthFitTarget;
			appliedHeightFitWidthLimit = heightFitWidthLimit;
			appliedWidthFitTarget = widthFitTarget;
			context.state.fitMode = fitMode;
			context.state.scale = scale;
			const prevClientHeight = context.el.viewerPanel.clientHeight;
			pageView.updateFitSpace();
			const readGap = () => context.state.continuous ? 0
				: Math.max(context.state.pageLayout > 1 ? PAGE_LAYOUT_GAP : 0, Number.parseFloat(getComputedStyle(context.el.svgHost).rowGap) || 0);
			if (layoutChanged || context.state.pageWindow && context.state.pageWindow.gap !== readGap()) {
				if (layoutChanged) context.clearRegionHighlights();
				pageView.layoutPages();
				if (context.el.viewerPanel.clientHeight !== prevClientHeight) {
					pageView.updateFitSpace();
					if (context.state.pageWindow && context.state.pageWindow.gap !== readGap()) pageView.layoutPages();
				}
			}
			if (layoutChanged) {
				pageView.restoreScaleAnchor(anchor);
				if (pageView.displayMode() === "raster") pageView.scheduleRasterClarityCheck();
			}
			const displayScale = pageView.pageScale(pageView.currentPageInfo());
			context.el.zoomLabel.textContent = `${Math.round(displayScale * 100)}%`;
			if (updateStatus && context.state.doc && !context.state.exporting) {
				context.setStatus(`第 ${context.state.pageIndex + 1} / ${context.state.doc.pageCount} 页`);
			}
			context.updateControls();
		},

		scaleAnchor(viewY = 0.45) {
			const shell = pageView.pageShellFromView() || pageView.pageShell(context.state.pageIndex);
			if (!shell) {
				return null;
			}
			const viewerRect = context.el.viewerPanel.getBoundingClientRect();
			const shellRect = shell.getBoundingClientRect();
			return {
				index: Number.parseInt(shell.dataset.pageIndex, 10),
				viewY,
				x: (viewerRect.left + viewerRect.width / 2 - shellRect.left) / Math.max(1, shellRect.width),
				y: (viewerRect.top + viewerRect.height * viewY - shellRect.top) / Math.max(1, shellRect.height),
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
				const height = itemHeight(view, anchor.index);
				pageView.syncPageWindow(view, itemOffset(view, anchor.index) + height * anchor.y - context.el.viewerPanel.clientHeight * anchor.viewY);
			}
			const shell = pageView.pageShell(anchor.index);
			if (!shell) {
				pageView.resetScrollTracker(view);
				return;
			}
			const viewerRect = context.el.viewerPanel.getBoundingClientRect();
			const shellRect = shell.getBoundingClientRect();
			context.el.viewerPanel.scrollLeft += shellRect.left + shellRect.width * anchor.x - viewerRect.left - viewerRect.width / 2;
			const deltaY = shellRect.top + shellRect.height * anchor.y - viewerRect.top - viewerRect.height * anchor.viewY;
			if (view) pageView.syncPageWindow(view, pageView.pageWindowTop(view) + deltaY);
			else context.el.viewerPanel.scrollTop += deltaY;
			pageView.resetScrollTracker(view);
		},

		currentPageInfo() {
			return context.state.doc?.pages?.[context.state.pageIndex] || null;
		},

		pageSpace() {
			return Number.parseFloat(getComputedStyle(context.el.pageFrame).paddingLeft) || 0;
		},

		pageBlockSpace() {
			return Number.parseFloat(getComputedStyle(context.el.pageFrame).paddingTop) || pageView.pageSpace();
		},

		scrollbarWidth() {
			const style = getComputedStyle(context.el.viewerPanel).scrollbarWidth;
			const key = `${style}:${window.devicePixelRatio || 1}:${window.innerWidth}:${window.innerHeight}:${window.visualViewport?.scale || 1}`;
			if (scrollbarMeasurement?.key === key) return scrollbarMeasurement.width;
			const probe = document.createElement("div");
			const content = document.createElement("div");
			probe.className = "scrollbar-probe";
			probe.style.position = "absolute";
			probe.style.width = "100px";
			probe.style.height = "100px";
			probe.style.overflow = "scroll";
			probe.style.left = "-9999px";
			probe.append(content);
			document.body.append(probe);
			const width = Math.max(0, 100 - Number.parseFloat(getComputedStyle(content).width));
			probe.remove();
			document.documentElement.style.setProperty("--scrollbar-width", `${width}px`);
			scrollbarMeasurement = { key, width };
			return width;
		},

		updateFitSpace() {
			const page = pageView.currentPageInfo();
			if (!page || context.state.fitMode === "free") {
				context.el.viewerPanel.classList.remove("single-page-fits-height");
				context.el.pageFrame.style.removeProperty("--fit-space");
				context.el.pageFrame.style.removeProperty("--fit-gap");
				pageView.invalidateWindowMetrics(context.state.pageWindow);
				return false;
			}
			const group = context.state.pageLayout > 1 ? pageView.pageGroupSize() : null;
			const height = group ? group.height * MM_TO_PX * context.state.scale
				: Math.max(1, pageView.pageViewSize(page).height * MM_TO_PX * pageView.pageScale(page));
			const base = pageView.pageSpace();
			context.el.viewerPanel.classList.toggle("single-page-fits-height", context.state.doc.pageCount === 1 && height <= context.el.viewerPanel.clientHeight - base * 2 + 1);
			const space = context.state.continuous ? 0 : Math.max(base, (context.el.viewerPanel.clientHeight - height) / 2);
			const gap = context.state.continuous ? 0 : space + 2;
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

		releasePageResources(state = context.documentTab().state) {
			if (state.pageInFlight.size) return;
			const foreground = state === context.activeTab?.state;
			const images = new Set(), fonts = new Set();
			for (const pool of [state.pageCache, state.thumbCache]) {
				if (!pool) continue;
				for (const page of pool.values()) {
					for (const name of page.imageNames || []) images.add(name);
					for (const font of page.fonts || []) fonts.add(font.name);
				}
			}
			for (const [name, image] of state.svgImages) {
				if (!images.has(name)) {
					if (!image.native) URL.revokeObjectURL(image.url);
					state.svgImages.delete(name);
				}
			}
			for (const [name, font] of state.svgFonts) {
				if (!fonts.has(name)) {
					if (foreground) document.fonts.delete(font);
					state.svgFonts.delete(name);
				}
			}
		},

		trimWorkspaceCaches() {
			const budget = nativeHost?.cacheBytes || Math.max(PAGE_CACHE_BYTES, Math.min(256 << 20, engineLimits().memoryBytes / 4));
			const bytes = tab => mapTotalBytes(tab.state.pageCache)
				+ mapTotalBytes(tab.state.thumbCache)
				+ mapTotalBytes(tab.state.svgImages)
				+ mapTotalBytes(tab.state.svgFonts);
			let total = 0;
			for (const tab of context.tabs) total += bytes(tab);
			for (const tab of context.tabs.filter(tab => tab !== context.activeTab).sort((a, b) => a.touched - b.touched)) {
				if (total <= budget) break;
				const previous = bytes(tab);
				tab.state.pageCache.clear();
				tab.state.thumbCache?.clear();
				tab.state.detachedPages?.clear();
				stateDetachedThumbs.delete(tab.state);
				pageView.releasePageResources(tab.state);
				total -= previous - bytes(tab);
			}
		},

		sanitizeSVG(root) {
			if (!root || root.localName?.toLowerCase() !== "svg") {
				return document.createElementNS("http://www.w3.org/2000/svg", "svg");
			}
			const blockedTags = new Set([
				"script", "style", "foreignobject", "iframe", "object", "embed", "applet",
				"frame", "frameset", "meta", "link", "base", "animate", "set",
				"animatemotion", "animatetransform", "handler", "listener",
			]);
			const urlAttrs = new Set(["href", "xlink:href", "src", "action", "formaction", "poster", "data", "codebase"]);
			const safeURL = value => {
				const cleaned = String(value || "").replace(/[\u0000-\u0020\u007f]+/g, "");
				if (!cleaned) return false;
				if (cleaned.startsWith("#") || cleaned.startsWith("/__native/resource/")) return true;
				const lower = cleaned.toLowerCase();
				if (lower.startsWith("blob:")) return true;
				return /^data:image\/(?:png|jpeg|jpg|gif|webp|bmp);/i.test(cleaned);
			};
			const dangerousStyle = /javascript\s*:|vbscript\s*:|expression\s*\(|behavior\s*:|-moz-binding|@import|url\s*\(\s*['"]?\s*(?!#)/i;
			const nodes = [root, ...root.querySelectorAll("*")];
			for (const node of nodes) {
				if (node !== root && !root.contains(node)) continue;
				const tag = (node.localName || node.tagName || "").toLowerCase();
				if (node !== root && blockedTags.has(tag)) {
					node.remove();
					continue;
				}
				for (const attr of [...node.attributes]) {
					const name = attr.name.toLowerCase();
					const local = (attr.localName || "").toLowerCase();
					if (name.startsWith("on") || local.startsWith("on")) {
						node.removeAttributeNode(attr);
						continue;
					}
					if (urlAttrs.has(name) || local === "href") {
						if (!safeURL(attr.value)) node.removeAttributeNode(attr);
						continue;
					}
					if (name === "style" && dangerousStyle.test(attr.value)) {
						node.removeAttributeNode(attr);
					}
				}
			}
			return root;
		},

		parseSVG(svgText, prefix = "", images = context.state.svgImages) {
			let markup = svgText.includes("ofdgo-image-")
				? svgText.replace(/(\b(?:xlink:)?href)="(ofdgo-image-[a-f0-9]{64})"/g, (match, attr, name) => {
					const entry = images.get(name);
					return entry ? `${attr}="${entry.url}"` : "";
				})
				: svgText;
			const hasLocalID = !!prefix && (markup.includes('id="') || markup.includes("id='"));
			let needsPrefixWalk = hasLocalID;
			if (hasLocalID) {
				const scopeMatch = /^([pt])\d+-(\d+)$/.exec(prefix);
				if (scopeMatch) {
					const kind = scopeMatch[1], pageIdx = scopeMatch[2];
					const ownPrefix = `${kind}${pageIdx}-`;
					if (!(new RegExp(`\\sid=["'](?!${ownPrefix})`)).test(markup)) {
						needsPrefixWalk = false;
					} else if (kind === "t") {
						const pagePrefix = `p${pageIdx}-`;
						if (!(new RegExp(`\\sid=["'](?!${pagePrefix})`)).test(markup)) {
							const thumbPrefix = `${prefix}-`;
							const attrPattern = new RegExp(`(\\sid=["']|\\s(?:xlink:)?href=["']#|url\\(["']?#)${pagePrefix}`, "g");
							markup = markup.replace(/<(?:[^>"']|"[^"]*"|'[^']*')*>/g, tag => tag.replace(attrPattern, `$1${thumbPrefix}`));
							needsPrefixWalk = false;
						}
					}
				}
			}
			const template = document.createElement("template");
			template.innerHTML = markup;
			const cleaned = pageView.sanitizeSVG(template.content.firstElementChild);
			const svg = document.adoptNode(cleaned);
			if (needsPrefixWalk) pageView.prefixSVGIds(svg, prefix);
			return svg;
		},

		prefixSVGIds(svg, prefix) {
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
			if (idMap.size === 0) {
				return;
			}
			const replaceRef = (value) => {
				let next = value.replace(/url\((['"]?)#([^)'"]+)\1\)/g, (match, quote, id) => {
					const mapped = idMap.get(id);
					return mapped ? `url(${quote}#${mapped}${quote})` : match;
				});
				if (next.startsWith("#")) {
					const mapped = idMap.get(next.slice(1));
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
			const measure = textMeasure ||= document.createElement("canvas").getContext("2d");
			measure.font = "100px sans-serif";
			let count = 0, started = performance.now();
			for (const run of text.runs || []) {
				const line = document.createElement("span");
				line.className = "text-run";
				const chars = Array.from(run.text);
				let end = 0;
				for (const item of run.spans || []) {
					const breaks = chars.slice(end, item.start).filter((char) => char === "\n").join("");
					if (breaks) {
						line.append(document.createTextNode(breaks));
					}
					const span = document.createElement("span");
					const textValue = chars.slice(item.start, item.end).join("");
					span.textContent = textValue;
					let metrics = textWidthCache.get(textValue);
					if (metrics === undefined) {
						const measured = measure.measureText(textValue);
						const w = measured.width || 1;
						const boxHeight = (measured.fontBoundingBoxAscent || 0) + (measured.fontBoundingBoxDescent || 0);
						const h = boxHeight >= 50 && boxHeight <= 300 && Number.isFinite(boxHeight) ? boxHeight : 100;
						metrics = { w, h };
						if (textWidthCache.size >= TEXT_WIDTH_CACHE_LIMIT) {
							textWidthCache.delete(textWidthCache.keys().next().value);
						}
						textWidthCache.set(textValue, metrics);
					} else {
						textWidthCache.delete(textValue);
						textWidthCache.set(textValue, metrics);
					}
					const [a, b, c, d, e, f] = item.matrix;
					const { w, h } = metrics;
					const offsetRatio = (h - 100) / (2 * h);
					span.style.transform = `matrix(${a * MM_TO_PX / w}, ${b * MM_TO_PX / w}, ${c * MM_TO_PX / h}, ${d * MM_TO_PX / h}, ${(e + c * offsetRatio) * MM_TO_PX}, ${(f + d * offsetRatio) * MM_TO_PX})`;
					line.append(span);
					end = item.end;
					if (++count % 16 === 0 && performance.now() - started >= 4) {
						yield;
						started = performance.now();
					}
				}
				const breaks = chars.slice(end).filter((char) => char === "\n").join("");
				if (breaks) {
					line.append(document.createTextNode(breaks));
				}
				layer.append(line);
			}
			return layer;
		},

		displayMode() {
			return context.state.editing ? "svg" : context.state.renderMode;
		},
	};
	return pageView;
}
