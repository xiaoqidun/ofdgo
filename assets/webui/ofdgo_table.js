import { canEditObject, orientedCursor, pagePoint, PX_PER_MM, SVG_NAMESPACE } from "./ofdgo_edit.js";

const CELL_BLOCK_TAGS = new Set([
	"ADDRESS", "ARTICLE", "ASIDE", "BLOCKQUOTE", "DD", "DIV", "DL", "DT", "FIELDSET",
	"FIGCAPTION", "FIGURE", "FOOTER", "FORM", "H1", "H2", "H3", "H4", "H5", "H6",
	"HEADER", "HR", "LI", "MAIN", "NAV", "OL", "P", "PRE", "SECTION", "TABLE", "TR", "UL",
]);
const BORDER_STYLE_RANK = { solid: 3, dashed: 2, dotted: 1, none: 0 };
const MIXED_VALUE = Symbol();
const LARGE_TABLE_CELL_THRESHOLD = 120;

function findOffsetIndex(offsets, value) {
	const last = offsets.length - 2;
	if (last <= 0) return 0;
	let low = 0, high = last;
	while (low < high) {
		const mid = (low + high) >>> 1;
		if (offsets[mid + 1] <= value) low = mid + 1;
		else high = mid;
	}
	return low;
}

function invertMatrix(m) {
	const [a, b, c, d, e, f] = m;
	const det = a * d - b * c;
	if (!Number.isFinite(det) || Math.abs(det) < 1e-9) return [1, 0, 0, 1, -e, -f];
	return [d / det, -b / det, -c / det, a / det, (c * f - d * e) / det, (b * e - a * f) / det];
}

function mulMatrix(m1, m2) {
	const [a1, b1, c1, d1, e1, f1] = m1;
	const [a2, b2, c2, d2, e2, f2] = m2;
	return [
		a1 * a2 + c1 * b2,
		b1 * a2 + d1 * b2,
		a1 * c2 + c1 * d2,
		b1 * c2 + d1 * d2,
		a1 * e2 + c1 * f2 + e1,
		b1 * e2 + d1 * f2 + f1,
	];
}

function applyPoint(m, x, y) {
	return { x: m[0] * x + m[2] * y + m[4], y: m[1] * x + m[3] * y + m[5] };
}

function isCellBreakNode(node) {
	return !node || (node.nodeType === 1 && (node.tagName === "BR" || CELL_BLOCK_TAGS.has(node.tagName)));
}

function extractCellText(root) {
	let out = "";
	const walk = (node, inPre) => {
		if (node.nodeType === 3) {
			const text = node.nodeValue || "";
			if (!inPre && /^[\t \r\n]*\r?\n[\t \r\n]*$/.test(text)) {
				if (isCellBreakNode(node.previousSibling) || isCellBreakNode(node.nextSibling)) return;
				out += " ";
				return;
			}
			out += text;
			return;
		}
		if (node.nodeType !== 1) return;
		const tag = node.tagName;
		if (tag === "STYLE" || tag === "SCRIPT") return;
		if (tag === "BR") {
			out += "\n";
			return;
		}
		const isBlock = node !== root && CELL_BLOCK_TAGS.has(tag);
		if (isBlock && out.length && !out.endsWith("\n")) out += "\n";
		const nextPre = inPre || tag === "PRE";
		for (const child of node.childNodes) walk(child, nextPre);
		if (isBlock && out.length && !out.endsWith("\n")) out += "\n";
	};
	walk(root, false);
	return out.replace(/\r\n?/g, "\n").trim();
}

function parseClipboardGrid(data) {
	const html = typeof data?.getData === "function" ? data.getData("text/html") : (data?.html || "");
	if (html && /<table[\s>]/i.test(html)) {
		const doc = new DOMParser().parseFromString(html, "text/html");
		const table = doc.querySelector("table");
		if (table) {
			const trs = [];
			for (const child of table.children) {
				const tag = child.tagName;
				if (tag === "TR") {
					trs.push(child);
				} else if (tag === "THEAD" || tag === "TBODY" || tag === "TFOOT") {
					for (const tr of child.children) {
						if (tr.tagName === "TR") trs.push(tr);
					}
				}
			}
			if (trs.length) {
				const rows = trs.map(tr => [...tr.children]
					.filter(cell => cell.tagName === "TH" || cell.tagName === "TD")
					.map(extractCellText));
				if (rows.some(r => r.length > 0)) return rows;
			}
		}
	}
	const plain = typeof data?.getData === "function" ? data.getData("text/plain") : (data?.plain || "");
	if (!plain) return null;
	const lines = plain.replace(/\r\n?/g, "\n").replace(/\n$/, "").split("\n");
	if (lines.length === 1 && !lines[0].includes("\t")) return [[lines[0]]];
	return lines.map(line => line.split("\t"));
}

function escapeHTMLText(value) {
	return String(value).replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/\n/g, "<br>");
}

function cellBorder(cell, fallback) {
	if (cell?.border) return cell.border;
	const style = fallback?.style || "solid";
	const visible = style !== "none";
	return {
		visible,
		style,
		width: visible ? (fallback?.width || 0.352778) : 0,
		color: fallback?.color || "#8b9aa2",
	};
}

function preferPreviewBorder(prev, next) {
	if (!prev) return next;
	const pw = prev.width || 0, nw = next.width || 0;
	if (Math.abs(nw - pw) > 1e-4) return nw > pw ? next : prev;
	return (BORDER_STYLE_RANK[next.style] || 0) > (BORDER_STYLE_RANK[prev.style] || 0) ? next : prev;
}

function samePreviewBorder(a, b) {
	if (!a || !b) return false;
	return a.style === b.style
		&& Math.abs(a.width - b.width) < 1e-4
		&& String(a.color).toLowerCase() === String(b.color).toLowerCase();
}

export function createTableController(deps) {
	const {
		el, getState, getCanvasEditor, getDocumentTab, isForegroundDocument,
		changeDocument, waitLightEdit, runLightTask, commitPendingEdit, hasPendingCanvasEdit,
		ensureObjectDetails, pageCan, visiblePageBounds, updateObjectControls,
		syncColorIndicator, displayPoints, pointsMillimeters, inputMillimeters,
		requestLocalFontsBeforeOpen, resolveTableInsertFont, loadCellRichFonts,
		setBusy, showError, getDocumentDialogs, formDialogOpen, closePopovers,
	} = deps;

	const tabStates = new WeakMap();
	let activeDragTab = null;
	let lastToolbarTab = null;

	function createTabState() {
		return {
			tableID: "",
			pageIndex: -1,
			mode: "whole",
			sel: null,
			anchor: null,
			focus: null,
			borderStyle: "solid",
			tableFillColor: "",
			panelMode: "settings",
			initialPreset: "grid",
			initialHeader: true,
			borderDraft: null,
			tableTarget: null,
			borderTarget: null,
			submitting: false,
			inserting: false,
			tabbing: false,
			activeDragCleanup: null,
		};
	}

	function tabState(tab = getDocumentTab()) {
		if (!tab) return createTabState();
		let st = tabStates.get(tab);
		if (!st) {
			st = createTabState();
			tabStates.set(tab, st);
		}
		return st;
	}

	function clearBorderDialogState(tab = getDocumentTab()) {
		if (!tab) return;
		const st = tabStates.get(tab);
		if (!st) return;
		st.borderDraft = null;
		st.borderTarget = null;
	}

	function clearTableDialogState(tab = getDocumentTab()) {
		if (!tab) return;
		const st = tabStates.get(tab);
		if (!st) return;
		st.tableTarget = null;
	}

	function cancelDrag(tab = null) {
		if (tab) {
			const cleanup = tabStates.get(tab)?.activeDragCleanup;
			if (cleanup) cleanup(false);
			if (activeDragTab === tab) activeDragTab = null;
			return;
		}
		if (activeDragTab) {
			const targetTab = activeDragTab;
			activeDragTab = null;
			const cleanup = tabStates.get(targetTab)?.activeDragCleanup;
			if (cleanup) cleanup(false);
		}
		const currentTab = getDocumentTab();
		const cleanup = currentTab ? tabStates.get(currentTab)?.activeDragCleanup : null;
		if (cleanup) cleanup(false);
	}

	function syncTabOpenSeq(tab = getDocumentTab()) {
		if (!tab) return;
		const st = tabStates.get(tab);
		if (!st) return;
		const stack = getDocumentDialogs()?.current(tab)?.stack;
		if (st.tableTarget && stack?.includes(el.tablePanel)) {
			st.tableTarget.openSeq = tab.state.openSeq;
		}
		if (st.borderTarget && stack?.includes(el.tableBorderPanel)) {
			st.borderTarget.openSeq = tab.state.openSeq;
		}
	}

	function isTableInteractionBlocked(overlay = null) {
		const tab = getDocumentTab();
		return !getState().editing
			|| document.body.hasAttribute("data-busy")
			|| Boolean(tab?.lightEditTask || tab?.lightEditQueue || hasPendingCanvasEdit())
			|| Boolean(overlay?.classList.contains("is-resizing"));
	}

	function activeItem() {
		const selected = getCanvasEditor().selected;
		return selected && !selected.items && selected.type === "TableObject" && selected.table ? selected : null;
	}

	function isCellMode(item) {
		const st = tabState();
		return Boolean(item && st.tableID === item.id && st.pageIndex === item.index && st.mode === "cells" && st.sel);
	}

	function selectionSignature(item, cellStyle = null) {
		if (!item?.table) return "";
		const st = tabState();
		const cellMode = isCellMode(item);
		const sel = cellMode ? st.sel : null;
		const anchor = cellMode ? st.anchor : null;
		const focus = cellMode ? st.focus : null;
		const tableStyle = cellStyle?.isTable ? cellStyle : null;
		return [
			cellMode ? 1 : 0,
			item.table.rows ?? 0,
			item.table.cols ?? 0,
			item.table.cells?.length ?? 0,
			sel ? `${sel.startRow},${sel.startCol},${sel.endRow},${sel.endCol}` : "",
			anchor ? `${anchor.row},${anchor.col}` : "",
			focus ? `${focus.row},${focus.col}` : "",
			tableStyle?.fontName ?? "",
			tableStyle?.cellBackground ?? "",
			tableStyle?.cellHasBackground ?? "",
			tableStyle?.valign ?? "",
			tableStyle?.borderVisible ?? "",
			tableStyle?.borderStyle ?? "",
			tableStyle?.borderWidth ?? "",
			tableStyle?.borderColor ?? "",
		].join("~");
	}

	function clampCoord(table, coord) {
		if (!table || !coord) return null;
		return {
			row: Math.max(0, Math.min(table.rows - 1, coord.row)),
			col: Math.max(0, Math.min(table.cols - 1, coord.col)),
		};
	}

	function expandRange(table, range) {
		if (!table || !range) return null;
		let r1 = Math.max(0, Math.min(range.startRow, range.endRow, table.rows - 1));
		let r2 = Math.max(0, Math.min(Math.max(range.startRow, range.endRow), table.rows - 1));
		let c1 = Math.max(0, Math.min(range.startCol, range.endCol, table.cols - 1));
		let c2 = Math.max(0, Math.min(Math.max(range.startCol, range.endCol), table.cols - 1));
		let changed = true;
		while (changed) {
			changed = false;
			for (const cell of table.cells) {
				const er = cell.row + cell.rowSpan - 1;
				const ec = cell.col + cell.colSpan - 1;
				if (cell.row <= r2 && er >= r1 && cell.col <= c2 && ec >= c1) {
					if (cell.row < r1) { r1 = cell.row; changed = true; }
					if (cell.col < c1) { c1 = cell.col; changed = true; }
					if (er > r2) { r2 = er; changed = true; }
					if (ec > c2) { c2 = ec; changed = true; }
				}
			}
		}
		return { startRow: r1, startCol: c1, endRow: r2, endCol: c2 };
	}

	function currentRange(item) {
		if (!item?.table) return null;
		if (isCellMode(item)) {
			return expandRange(item.table, tabState().sel);
		}
		return { startRow: 0, startCol: 0, endRow: item.table.rows - 1, endCol: item.table.cols - 1 };
	}

	function selectedCells(item) {
		if (!item?.table) return [];
		const r = currentRange(item);
		if (!r) return [];
		return item.table.cells.filter(cell =>
			cell.row <= r.endRow && cell.row + cell.rowSpan - 1 >= r.startRow
			&& cell.col <= r.endCol && cell.col + cell.colSpan - 1 >= r.startCol,
		);
	}

	function cellAt(item, row, col) {
		if (!item?.table) return null;
		return item.table.cells.find(cell =>
			row >= cell.row && row < cell.row + cell.rowSpan
			&& col >= cell.col && col < cell.col + cell.colSpan,
		) || null;
	}

	function cellAtPoint(item, point) {
		if (!item?.table || !point) return null;
		const inv = invertMatrix(item.table.matrix);
		const lp = applyPoint(inv, point.x, point.y);
		for (const cell of item.table.cells) {
			if (lp.x >= cell.x - 0.5 && lp.x <= cell.x + cell.width + 0.5
				&& lp.y >= cell.y - 0.5 && lp.y <= cell.y + cell.height + 0.5) {
				return cell;
			}
		}
		return null;
	}

	function hitCell(item, event, rect = item.surface?.getBoundingClientRect()) {
		if (!item?.table || !rect) return null;
		return cellAtPoint(item, pagePoint(event.clientX, event.clientY, rect, item.page, getState().rotation));
	}

	function setCellSelection(item, range, mode = "cells", anchor = undefined, focus = undefined) {
		const st = tabState();
		if (!item?.table) {
			st.tableID = "";
			st.pageIndex = -1;
			st.mode = "whole";
			st.sel = null;
			st.anchor = null;
			st.focus = null;
			return;
		}
		st.tableID = item.id;
		st.pageIndex = item.index;
		st.mode = mode;
		if (mode === "cells" && range) {
			const expanded = expandRange(item.table, range);
			st.sel = expanded;
			st.anchor = clampCoord(item.table, anchor) || { row: expanded.startRow, col: expanded.startCol };
			st.focus = clampCoord(item.table, focus) || { row: expanded.endRow, col: expanded.endCol };
		} else {
			st.sel = null;
			st.anchor = null;
			st.focus = null;
		}
		updateObjectControls(item, true);
	}

	function clearOverlay(item) {
		const existing = item?._tableOverlay?.parentNode === item?.node
			? item._tableOverlay
			: item?.node?.querySelector(":scope > .edit-table-overlay");
		existing?.remove();
		if (item) item._tableOverlay = null;
	}

	function borderDashArray(style, width) {
		if (style === "dashed") return `${Math.max(0.8, width * 3.2)} ${Math.max(0.6, width * 2.2)}`;
		if (style === "dotted") return `${Math.max(0.35, width)} ${Math.max(0.5, width * 1.8)}`;
		return "";
	}

	function cellBorderSides(cell, fallback) {
		if (cell?.borders) return cell.borders;
		const b = cellBorder(cell, fallback);
		return { top: b, right: b, bottom: b, left: b };
	}

	function layoutOverlayControls(overlay, colOffsets, colWidths, rowOffsets, rowHeights, totalW, totalH, colRange = null, rowRange = null) {
		const controls = overlay._controls;
		if (!controls || !(totalW > 0) || !(totalH > 0)) return;
		const toPctX = x => (x / totalW) * 100;
		const toPctY = y => (y / totalH) * 100;
		const toPctW = w => (w / totalW) * 100;
		const toPctH = h => (h / totalH) * 100;
		const cStart = colRange ? Math.max(0, colRange[0]) : 0;
		const cEnd = colRange ? Math.min(colWidths.length, colRange[1]) : colWidths.length;
		for (let c = cStart; c < cEnd; c++) {
			const x0 = colOffsets[c], cw = colWidths[c], edgeX = x0 + cw;
			if (controls.colSels[c]) {
				controls.colSels[c].style.left = `${toPctX(x0) + toPctW(cw) * 0.12}%`;
				controls.colSels[c].style.width = `${toPctW(cw) * 0.76}%`;
			}
			if (controls.colZones[c]) {
				controls.colZones[c].style.left = `calc(${toPctX(edgeX)}% - 8px / var(--table-ui-scale))`;
			}
			if (controls.colResizers[c]) {
				controls.colResizers[c].style.left = `${toPctX(edgeX)}%`;
			}
		}
		const rStart = rowRange ? Math.max(0, rowRange[0]) : 0;
		const rEnd = rowRange ? Math.min(rowHeights.length, rowRange[1]) : rowHeights.length;
		for (let r = rStart; r < rEnd; r++) {
			const y0 = rowOffsets[r], rh = rowHeights[r], edgeY = y0 + rh;
			if (controls.rowSels[r]) {
				controls.rowSels[r].style.top = `${toPctY(y0) + toPctH(rh) * 0.12}%`;
				controls.rowSels[r].style.height = `${toPctH(rh) * 0.76}%`;
			}
			if (controls.rowZones[r]) {
				controls.rowZones[r].style.top = `calc(${toPctY(edgeY)}% - 8px / var(--table-ui-scale))`;
			}
			if (controls.rowResizers[r]) {
				controls.rowResizers[r].style.top = `${toPctY(edgeY)}%`;
			}
		}
	}

	function syncOverlaySelection(overlay, item, geom = null) {
		const st = tabState();
		const table = item.table;
		const anchorBtn = overlay._anchor;
		if (anchorBtn) anchorBtn.classList.toggle("is-whole", !isCellMode(item));
		const selLayer = overlay._selLayer;
		if (!selLayer) return;
		if (!isCellMode(item)) {
			if (selLayer._rangeBox) selLayer._rangeBox.style.display = "none";
			if (selLayer._primaryBox) selLayer._primaryBox.style.display = "none";
			if (selLayer.children.length > (selLayer._rangeBox ? 1 : 0) + (selLayer._primaryBox ? 1 : 0)) {
				selLayer.replaceChildren();
				selLayer._rangeBox = null;
				selLayer._primaryBox = null;
			}
			return;
		}
		const norm = expandRange(table, st.sel);
		const primaryCoord = st.anchor || { row: norm.startRow, col: norm.startCol };
		const primaryCell = cellAt(item, primaryCoord.row, primaryCoord.col);
		const colOffsets = geom ? geom.colOffsets : table.colOffsets;
		const rowOffsets = geom ? geom.rowOffsets : table.rowOffsets;
		const totalW = geom ? geom.width : table.width;
		const totalH = geom ? geom.height : table.height;
		if (!(totalW > 0) || !(totalH > 0)) return;
		const toPctX = x => (x / totalW) * 100;
		const toPctY = y => (y / totalH) * 100;
		const toPctW = w => (w / totalW) * 100;
		const toPctH = h => (h / totalH) * 100;
		const rx = colOffsets[norm.startCol];
		const ry = rowOffsets[norm.startRow];
		const rw = colOffsets[norm.endCol + 1] - rx;
		const rh = rowOffsets[norm.endRow + 1] - ry;
		const px = primaryCell ? colOffsets[primaryCell.col] : rx;
		const py = primaryCell ? rowOffsets[primaryCell.row] : ry;
		const pw = primaryCell ? colOffsets[primaryCell.col + primaryCell.colSpan] - px : rw;
		const ph = primaryCell ? rowOffsets[primaryCell.row + primaryCell.rowSpan] - py : rh;
		const sameBox = !primaryCell || (Math.abs(px - rx) < 1e-6 && Math.abs(py - ry) < 1e-6 && Math.abs(pw - rw) < 1e-6 && Math.abs(ph - rh) < 1e-6);
		let rangeBox = selLayer._rangeBox;
		let primaryBox = selLayer._primaryBox;
		if (!rangeBox || rangeBox.parentNode !== selLayer) {
			selLayer.replaceChildren();
			rangeBox = document.createElement("div");
			primaryBox = document.createElement("div");
			selLayer.append(rangeBox, primaryBox);
			selLayer._rangeBox = rangeBox;
			selLayer._primaryBox = primaryBox;
		}
		rangeBox.className = sameBox ? "edit-table-cell-sel is-primary" : "edit-table-cell-sel";
		rangeBox.style.display = "";
		rangeBox.style.left = `${toPctX(rx)}%`;
		rangeBox.style.top = `${toPctY(ry)}%`;
		rangeBox.style.width = `${toPctW(rw)}%`;
		rangeBox.style.height = `${toPctH(rh)}%`;
		if (sameBox) {
			primaryBox.style.display = "none";
		} else {
			primaryBox.className = "edit-table-cell-sel is-primary is-anchor-only";
			primaryBox.style.display = "";
			primaryBox.style.left = `${toPctX(px)}%`;
			primaryBox.style.top = `${toPctY(py)}%`;
			primaryBox.style.width = `${toPctW(pw)}%`;
			primaryBox.style.height = `${toPctH(ph)}%`;
		}
	}

	function syncOverlay(item) {
		if (!item?.node || item.type !== "TableObject" || !item.table) {
			clearOverlay(item);
			return;
		}
		const table = item.table;
		const rotation = getState().rotation;
		const existing = item._tableOverlay?.parentNode === item.node
			? item._tableOverlay
			: item.node.querySelector(":scope > .edit-table-overlay");
		if (existing && existing._table === table && existing._rotation === rotation) {
			item._tableOverlay = existing;
			syncOverlaySelection(existing, item);
			return;
		}
		if (existing?.classList.contains("is-resizing")) cancelDrag();
		existing?.remove();
		item._tableOverlay = null;
		const overlay = document.createElement("div");
		overlay.className = "edit-table-overlay";
		const [a, b, c, d, e, f] = table.matrix;
		const tableScale = (Math.hypot(a, b) + Math.hypot(c, d)) / 2 || 1;
		const widthPx = `${table.width * PX_PER_MM}px`;
		const heightPx = `${table.height * PX_PER_MM}px`;
		overlay.style.left = "0px";
		overlay.style.top = "0px";
		overlay.style.width = widthPx;
		overlay.style.height = heightPx;
		overlay.style.transformOrigin = "0 0";
		overlay.style.transform = `matrix(${a},${b},${c},${d},${(e - item.x) * PX_PER_MM},${(f - item.y) * PX_PER_MM})`;
		overlay.style.setProperty("--table-scale", String(tableScale));
		overlay.style.setProperty("--table-w", widthPx);
		overlay.style.setProperty("--table-h", heightPx);
		const colResizeCursor = orientedCursor("e", table.matrix, rotation);
		const rowResizeCursor = orientedCursor("s", table.matrix, rotation);

		const selLayer = document.createElement("div");
		selLayer.className = "edit-table-sel-layer";
		overlay.append(selLayer);

		const anchor = document.createElement("button");
		anchor.type = "button";
		anchor.tabIndex = -1;
		anchor.className = "edit-table-anchor edit-table-control";
		anchor.textContent = "✥";
		anchor.dataset.tableAction = "whole";
		overlay.append(anchor);

		const frag = document.createDocumentFragment();
		const controls = { colSels: [], colZones: [], colResizers: [], rowSels: [], rowZones: [], rowResizers: [] };
		for (let c = 0; c < table.cols; c++) {
			const colSel = document.createElement("div");
			colSel.className = "edit-table-col-sel edit-table-control";
			colSel.textContent = "↓";
			colSel.dataset.tableAction = "col-sel";
			colSel.dataset.tableIndex = String(c);
			controls.colSels[c] = colSel;
			frag.append(colSel);

			const zone = document.createElement("div");
			zone.className = "edit-table-plus-zone edit-table-control";
			zone.dataset.tableAction = "col-add";
			zone.dataset.tableIndex = String(c);
			zone.style.top = `calc(-18px / var(--table-ui-scale))`;
			zone.style.width = `calc(16px / var(--table-ui-scale))`;
			zone.style.height = `calc(18px / var(--table-ui-scale))`;
			const pin = document.createElement("span");
			pin.className = "edit-table-plus-pin";
			pin.textContent = "+";
			pin.style.left = "0";
			pin.style.top = "0";
			const guide = document.createElement("span");
			guide.className = "edit-table-plus-guide";
			guide.style.left = `calc(7px / var(--table-ui-scale))`;
			guide.style.top = `calc(18px / var(--table-ui-scale))`;
			guide.style.width = "1.5px";
			guide.style.height = "var(--table-h)";
			guide.style.transformOrigin = "0 0";
			guide.style.transform = "scaleX(calc(1 / var(--table-ui-scale)))";
			zone.append(pin, guide);
			controls.colZones[c] = zone;
			frag.append(zone);

			if (c < table.cols - 1) {
				const resizer = document.createElement("div");
				resizer.className = "edit-table-resizer-v edit-table-control";
				resizer.style.cursor = colResizeCursor;
				resizer.dataset.tableAction = "col-resize";
				resizer.dataset.tableIndex = String(c);
				controls.colResizers[c] = resizer;
				frag.append(resizer);
			}
		}

		for (let r = 0; r < table.rows; r++) {
			const rowSel = document.createElement("div");
			rowSel.className = "edit-table-row-sel edit-table-control";
			rowSel.textContent = "→";
			rowSel.dataset.tableAction = "row-sel";
			rowSel.dataset.tableIndex = String(r);
			controls.rowSels[r] = rowSel;
			frag.append(rowSel);

			const zone = document.createElement("div");
			zone.className = "edit-table-plus-zone edit-table-control";
			zone.dataset.tableAction = "row-add";
			zone.dataset.tableIndex = String(r);
			zone.style.left = `calc(-18px / var(--table-ui-scale))`;
			zone.style.width = `calc(18px / var(--table-ui-scale))`;
			zone.style.height = `calc(16px / var(--table-ui-scale))`;
			const pin = document.createElement("span");
			pin.className = "edit-table-plus-pin";
			pin.textContent = "+";
			pin.style.left = "0";
			pin.style.top = "0";
			const guide = document.createElement("span");
			guide.className = "edit-table-plus-guide";
			guide.style.top = `calc(7px / var(--table-ui-scale))`;
			guide.style.left = `calc(18px / var(--table-ui-scale))`;
			guide.style.height = "1.5px";
			guide.style.width = "var(--table-w)";
			guide.style.transformOrigin = "0 0";
			guide.style.transform = "scaleY(calc(1 / var(--table-ui-scale)))";
			zone.append(pin, guide);
			controls.rowZones[r] = zone;
			frag.append(zone);

			if (r < table.rows - 1) {
				const resizer = document.createElement("div");
				resizer.className = "edit-table-resizer-h edit-table-control";
				resizer.style.cursor = rowResizeCursor;
				resizer.dataset.tableAction = "row-resize";
				resizer.dataset.tableIndex = String(r);
				controls.rowResizers[r] = resizer;
				frag.append(resizer);
			}
		}
		overlay.append(frag);
		overlay.addEventListener("pointerdown", event => {
			if (event.button !== 0 || isTableInteractionBlocked(overlay)) return;
			const target = event.target instanceof Element ? event.target.closest("[data-table-action]") : null;
			if (!target || !overlay.contains(target)) return;
			const action = target.dataset.tableAction;
			if (action === "whole") {
				setCellSelection(item, null, "whole");
				return;
			}
			const idx = Number(target.dataset.tableIndex);
			if (!Number.isInteger(idx) || idx < 0) return;
			if (action === "col-sel") {
				event.preventDefault();
				event.stopPropagation();
				setCellSelection(item, { startRow: 0, startCol: idx, endRow: table.rows - 1, endCol: idx }, "cells", { row: 0, col: idx }, { row: table.rows - 1, col: idx });
				getCanvasEditor().focus();
			} else if (action === "row-sel") {
				event.preventDefault();
				event.stopPropagation();
				setCellSelection(item, { startRow: idx, startCol: 0, endRow: idx, endCol: table.cols - 1 }, "cells", { row: idx, col: 0 }, { row: idx, col: table.cols - 1 });
				getCanvasEditor().focus();
			} else if (action === "col-add") {
				event.preventDefault();
				event.stopPropagation();
				runAction(item, "insertCol", { col: idx + 1, width: 0 }, { startRow: 0, startCol: idx + 1, endRow: table.rows - 1, endCol: idx + 1 });
			} else if (action === "row-add") {
				event.preventDefault();
				event.stopPropagation();
				runAction(item, "insertRow", { row: idx + 1 }, { startRow: idx + 1, startCol: 0, endRow: idx + 1, endCol: table.cols - 1 });
			} else if (action === "col-resize") {
				startColResize(event, item, idx, overlay, target);
			} else if (action === "row-resize") {
				startRowResize(event, item, idx, overlay, target);
			}
		});

		overlay._table = table;
		overlay._rotation = rotation;
		overlay._anchor = anchor;
		overlay._selLayer = selLayer;
		overlay._controls = controls;
		layoutOverlayControls(overlay, table.colOffsets, table.colWidths, table.rowOffsets, table.rowHeights, table.width, table.height);
		syncOverlaySelection(overlay, item);
		item.node.append(overlay);
		item._tableOverlay = overlay;
	}

	function startPointerDrag(event, item, { onMove, onEnd, captureTarget = null, overlay = null, initialRect = null }) {
		cancelDrag();
		const pointerId = event.pointerId;
		const tab = getDocumentTab();
		const st = tabState(tab);
		const openSeq = tab.state.openSeq;
		let active = true;
		let rafId = 0;
		let pendingEvent = null;
		let cachedRect = initialRect || item.surface?.getBoundingClientRect() || null;
		const isAlive = () => isForegroundDocument(tab)
			&& tab.state.openSeq === openSeq
			&& Boolean(item.surface?.isConnected)
			&& (!overlay || overlay.isConnected)
			&& getCanvasEditor().pageItem(item.index, item.id) === item;
		const invalidateRect = () => { cachedRect = null; };
		const flushMove = () => {
			rafId = 0;
			const ev = pendingEvent;
			pendingEvent = null;
			if (!active || !ev) return;
			if (!isAlive()) {
				cleanup(false);
				return;
			}
			if (!cachedRect) cachedRect = item.surface.getBoundingClientRect();
			onMove?.(ev, cachedRect);
		};
		try {
			captureTarget?.setPointerCapture?.(pointerId);
		} catch {}
		const cleanup = (commit, ev = null) => {
			if (!active) return;
			if (rafId) {
				cancelAnimationFrame(rafId);
				rafId = 0;
			}
			if (commit && pendingEvent && isAlive()) {
				const lastEv = pendingEvent;
				pendingEvent = null;
				if (!cachedRect) cachedRect = item.surface.getBoundingClientRect();
				onMove?.(lastEv, cachedRect);
			} else {
				pendingEvent = null;
			}
			active = false;
			if (st.activeDragCleanup === cleanup) st.activeDragCleanup = null;
			if (activeDragTab === tab) activeDragTab = null;
			window.removeEventListener("pointermove", handleMove);
			window.removeEventListener("pointerup", handleUp, true);
			window.removeEventListener("pointercancel", handleCancel, true);
			window.removeEventListener("blur", handleCancel);
			window.removeEventListener("resize", handleCancel);
			window.removeEventListener("scroll", invalidateRect, true);
			window.removeEventListener("keydown", handleKeyDown, true);
			captureTarget?.removeEventListener("lostpointercapture", handleCancel);
			try {
				if (captureTarget?.hasPointerCapture?.(pointerId)) captureTarget.releasePointerCapture(pointerId);
			} catch {}
			const alive = Boolean(commit && isAlive());
			onEnd?.(alive, ev);
		};
		const handleMove = ev => {
			if (!active || ev.pointerId !== pointerId) return;
			if (ev.pointerType !== "touch" && (ev.buttons & 1) === 0) {
				cleanup(true, ev);
				return;
			}
			if (!isAlive()) {
				cleanup(false);
				return;
			}
			pendingEvent = ev;
			if (!rafId) rafId = requestAnimationFrame(flushMove);
		};
		const handleUp = ev => {
			if (!active || ev.pointerId !== pointerId) return;
			cleanup(true, ev);
		};
		const handleCancel = ev => {
			if (!active || (ev?.pointerId !== undefined && ev.pointerId !== pointerId)) return;
			cleanup(false, ev);
		};
		const handleKeyDown = ev => {
			if (!active || ev.key !== "Escape") return;
			ev.preventDefault();
			ev.stopPropagation();
			cleanup(false, ev);
		};
		st.activeDragCleanup = cleanup;
		activeDragTab = tab;
		window.addEventListener("pointermove", handleMove);
		window.addEventListener("pointerup", handleUp, true);
		window.addEventListener("pointercancel", handleCancel, true);
		window.addEventListener("blur", handleCancel);
		window.addEventListener("resize", handleCancel);
		window.addEventListener("scroll", invalidateRect, true);
		window.addEventListener("keydown", handleKeyDown, true);
		captureTarget?.addEventListener("lostpointercapture", handleCancel);
	}

	function createResizePreview(item, overlay, dragAxis = "", dragIndex = -1) {
		const table = item.table;
		const fallbackBorder = table.style.border || { style: "solid", width: 0.352778, color: "#8b9aa2" };
		const baseColOffsets = table.colOffsets;
		const baseRowOffsets = table.rowOffsets;
		const isColDrag = dragAxis === "col" && dragIndex >= 0;
		const isRowDrag = dragAxis === "row" && dragIndex >= 0;
		const lightweight = table.cells.length > LARGE_TABLE_CELL_THRESHOLD;
		if (lightweight) {
			const invMatrix = invertMatrix(table.matrix);
			const rotation = getState().rotation;
			let mounted = false;
			let resizedFrame = false;
			let activeSvg = null;
			let frameRect = null;
			let gridPath = null;
			let activeLine = null;
			let cachedViewerRect = null;
			const computeVisibleRange = (colOffsets, rowOffsets) => {
				const surfRect = item.surface?.getBoundingClientRect();
				if (!surfRect || !(surfRect.width > 0) || !(surfRect.height > 0)) {
					return { c0: 0, c1: table.cols - 1, r0: 0, r1: table.rows - 1 };
				}
				if (!cachedViewerRect) {
					const viewer = overlay.closest(".viewer-panel");
					cachedViewerRect = viewer ? viewer.getBoundingClientRect() : { left: 0, top: 0, right: window.innerWidth, bottom: window.innerHeight };
				}
				const vRect = cachedViewerRect;
				const pad = 96;
				const left = vRect.left - pad, right = vRect.right + pad;
				const top = vRect.top - pad, bottom = vRect.bottom + pad;
				const toLocal = (cx, cy) => {
					const pt = pagePoint(cx, cy, surfRect, item.page, rotation);
					return applyPoint(invMatrix, pt.x, pt.y);
				};
				const corners = [
					toLocal(left, top),
					toLocal(right, top),
					toLocal(left, bottom),
					toLocal(right, bottom),
				];
				let minX = Infinity, maxX = -Infinity, minY = Infinity, maxY = -Infinity;
				for (let i = 0; i < 4; i++) {
					const pt = corners[i];
					if (pt.x < minX) minX = pt.x;
					if (pt.x > maxX) maxX = pt.x;
					if (pt.y < minY) minY = pt.y;
					if (pt.y > maxY) maxY = pt.y;
				}
				const c0 = Math.max(0, findOffsetIndex(colOffsets, minX) - 1);
				const c1 = Math.min(table.cols - 1, findOffsetIndex(colOffsets, maxX) + 1);
				const r0 = Math.max(0, findOffsetIndex(rowOffsets, minY) - 1);
				const r1 = Math.min(table.rows - 1, findOffsetIndex(rowOffsets, maxY) + 1);
				return { c0, c1, r0, r1 };
			};
			const mountLightweight = () => {
				if (mounted) return;
				mounted = true;
				overlay.classList.add("is-resizing");
				activeSvg = document.createElementNS(SVG_NAMESPACE, "svg");
				activeSvg.setAttribute("class", "edit-table-active-guide");
				activeSvg.setAttribute("preserveAspectRatio", "none");
				frameRect = document.createElementNS(SVG_NAMESPACE, "rect");
				frameRect.setAttribute("class", "edit-table-viewport-frame");
				frameRect.setAttribute("x", "0");
				frameRect.setAttribute("y", "0");
				frameRect.style.display = "none";
				gridPath = document.createElementNS(SVG_NAMESPACE, "path");
				gridPath.setAttribute("class", "edit-table-viewport-grid");
				activeLine = document.createElementNS(SVG_NAMESPACE, "line");
				activeLine.setAttribute("class", "edit-table-active-line");
				activeLine.setAttribute("vector-effect", "non-scaling-stroke");
				activeSvg.append(frameRect, gridPath, activeLine);
				overlay.prepend(activeSvg);
			};
			return {
				update(colWidths, rowHeights, activeGuide) {
					mountLightweight();
					const colOffsets = new Array(colWidths.length + 1);
					colOffsets[0] = 0;
					for (let i = 0; i < colWidths.length; i++) colOffsets[i + 1] = colOffsets[i] + colWidths[i];
					const rowOffsets = new Array(rowHeights.length + 1);
					rowOffsets[0] = 0;
					for (let i = 0; i < rowHeights.length; i++) rowOffsets[i + 1] = rowOffsets[i] + rowHeights[i];
					const totalW = colOffsets[colWidths.length];
					const totalH = rowOffsets[rowHeights.length];
					const sizeChanged = Math.abs(totalW - table.width) > 1e-6 || Math.abs(totalH - table.height) > 1e-6;
					if (resizedFrame || sizeChanged) {
						resizedFrame = sizeChanged;
						getCanvasEditor().placeTable(item, { x: 0, y: 0, width: totalW, height: totalH });
					}
					const viewBox = `0 0 ${totalW} ${totalH}`;
					if (activeSvg.getAttribute("viewBox") !== viewBox) activeSvg.setAttribute("viewBox", viewBox);
					if (sizeChanged) {
						frameRect.style.display = "";
						frameRect.setAttribute("width", String(totalW));
						frameRect.setAttribute("height", String(totalH));
					} else {
						frameRect.style.display = "none";
					}
					const clip = computeVisibleRange(colOffsets, rowOffsets);
					const visR0 = clip.r0, visR1 = clip.r1, visC0 = clip.c0, visC1 = clip.c1;
					const segs = [];
					if (isColDrag) {
						const y0 = rowOffsets[visR0];
						const y1 = rowOffsets[visR1 + 1];
						const xLeft = colOffsets[dragIndex];
						const xRight = colOffsets[Math.min(table.cols, dragIndex + 2)];
						segs.push(`M${xLeft} ${y0}V${y1}M${xRight} ${y0}V${y1}`);
						const endR = Math.min(table.rows, visR1 + 1);
						const rowStep = Math.max(1, Math.ceil((endR - visR0 + 1) / 48));
						for (let r = visR0; r <= endR; r += rowStep) {
							segs.push(`M${xLeft} ${rowOffsets[r]}H${xRight}`);
						}
						if ((endR - visR0) % rowStep !== 0) segs.push(`M${xLeft} ${rowOffsets[endR]}H${xRight}`);
					} else if (isRowDrag) {
						const x0 = colOffsets[visC0];
						const x1 = colOffsets[visC1 + 1];
						const startR = Math.max(dragIndex, visR0);
						const endR = Math.min(table.rows, visR1 + 1);
						const rowStep = Math.max(1, Math.ceil((endR - startR + 1) / 48));
						for (let r = startR; r <= endR; r += rowStep) {
							segs.push(`M${x0} ${rowOffsets[r]}H${x1}`);
						}
						if (endR > startR && (endR - startR) % rowStep !== 0) segs.push(`M${x0} ${rowOffsets[endR]}H${x1}`);
						if (endR > startR) {
							const yStart = rowOffsets[startR];
							const yEnd = rowOffsets[endR];
							const endC = Math.min(table.cols, visC1 + 1);
							const colStep = Math.max(1, Math.ceil((endC - visC0 + 1) / 32));
							for (let c = visC0; c <= endC; c += colStep) {
								segs.push(`M${colOffsets[c]} ${yStart}V${yEnd}`);
							}
							if ((endC - visC0) % colStep !== 0) segs.push(`M${colOffsets[endC]} ${yStart}V${yEnd}`);
						}
					}
					gridPath.setAttribute("d", segs.join(""));
					if (activeGuide?.axis === "col") {
						activeLine.style.display = "";
						activeLine.setAttribute("x1", String(activeGuide.pos));
						activeLine.setAttribute("y1", String(rowOffsets[visR0]));
						activeLine.setAttribute("x2", String(activeGuide.pos));
						activeLine.setAttribute("y2", String(rowOffsets[visR1 + 1]));
					} else if (activeGuide?.axis === "row") {
						activeLine.style.display = "";
						activeLine.setAttribute("x1", String(colOffsets[visC0]));
						activeLine.setAttribute("y1", String(activeGuide.pos));
						activeLine.setAttribute("x2", String(colOffsets[visC1 + 1]));
						activeLine.setAttribute("y2", String(activeGuide.pos));
					} else {
						activeLine.style.display = "none";
					}
					const colRange = isColDrag ? [dragIndex, dragIndex + 2] : [0, 0];
					const rowRange = isRowDrag ? [Math.max(dragIndex, visR0), visR1 + 1] : [0, 0];
					layoutOverlayControls(overlay, colOffsets, colWidths, rowOffsets, rowHeights, totalW, totalH, colRange, rowRange);
					syncOverlaySelection(overlay, item, { colOffsets, rowOffsets, width: totalW, height: totalH });
				},
				hideActiveLine() {
					if (activeLine) activeLine.style.display = "none";
					if (gridPath) gridPath.style.display = "none";
				},
				cleanupDetached() {
					if (!mounted) return;
					mounted = false;
					overlay.classList.remove("is-resizing");
					activeSvg?.remove();
				},
				restore() {
					if (!mounted) return;
					mounted = false;
					overlay.classList.remove("is-resizing");
					activeSvg?.remove();
					if (resizedFrame) {
						resizedFrame = false;
						getCanvasEditor().placeTable(item, { x: 0, y: 0, width: table.width, height: table.height });
					}
					layoutOverlayControls(overlay, table.colOffsets, table.colWidths, table.rowOffsets, table.rowHeights, table.width, table.height);
					syncOverlaySelection(overlay, item);
				},
			};
		}
		let mounted = false;
		let resizedFrame = false;
		let prevArtworkVisibility = "";
		let svg = null;
		let activeSvg = null;
		let maskRect = null;
		let activeLine = null;
		let textLayer = null;
		let staticFillGroup = null;
		let shiftFillGroup = null;
		let activeFillGroup = null;
		let staticBorderGroup = null;
		let shiftBorderGroup = null;
		let activeBorderGroup = null;
		let staticTextLayer = null;
		let shiftTextLayer = null;
		let activeTextLayer = null;
		const fillEntries = [];
		const borderEntries = [];
		const textEntries = [];
		const classifyCell = cell => {
			if (isRowDrag) {
				if (cell.row + cell.rowSpan <= dragIndex) return "static";
				if (cell.row > dragIndex) return "shift";
				return "active";
			}
			if (isColDrag) {
				if (cell.col + cell.colSpan <= dragIndex) return "static";
				if (cell.col > dragIndex + 1) return "shift";
				return "active";
			}
			return "active";
		};
		const classifyHBorder = (r, c1, c2) => {
			if (isRowDrag) {
				if (r <= dragIndex) return "static";
				return "shift";
			}
			if (isColDrag) {
				if (c2 <= dragIndex) return "static";
				if (c1 > dragIndex + 1) return "shift";
				return "active";
			}
			return "active";
		};
		const classifyVBorder = (c, r1, r2) => {
			if (isRowDrag) {
				if (r2 <= dragIndex) return "static";
				if (r1 > dragIndex) return "shift";
				return "active";
			}
			if (isColDrag) {
				if (c <= dragIndex) return "static";
				if (c > dragIndex + 1) return "shift";
				return "active";
			}
			return "active";
		};

		const mount = () => {
			if (mounted) return;
			mounted = true;
			overlay.classList.add("is-resizing");
			if (item.artwork) {
				prevArtworkVisibility = item.artwork.style.visibility;
				item.artwork.style.visibility = "hidden";
			}
			svg = document.createElementNS(SVG_NAMESPACE, "svg");
			svg.setAttribute("class", "edit-table-resize-preview");
			svg.setAttribute("preserveAspectRatio", "none");
			if (!item.artwork) {
				maskRect = document.createElementNS(SVG_NAMESPACE, "rect");
				maskRect.setAttribute("fill", "#ffffff");
				svg.append(maskRect);
			}
			staticFillGroup = document.createElementNS(SVG_NAMESPACE, "g");
			shiftFillGroup = document.createElementNS(SVG_NAMESPACE, "g");
			activeFillGroup = document.createElementNS(SVG_NAMESPACE, "g");
			staticBorderGroup = document.createElementNS(SVG_NAMESPACE, "g");
			shiftBorderGroup = document.createElementNS(SVG_NAMESPACE, "g");
			activeBorderGroup = document.createElementNS(SVG_NAMESPACE, "g");
			svg.append(staticFillGroup, shiftFillGroup, activeFillGroup, staticBorderGroup, shiftBorderGroup, activeBorderGroup);
			const hasTexts = table.cells.some(cell => cell.text);
			if (hasTexts) {
				textLayer = document.createElement("div");
				textLayer.className = "edit-table-preview-texts";
				staticTextLayer = document.createElement("div");
				shiftTextLayer = document.createElement("div");
				activeTextLayer = document.createElement("div");
				for (const sub of [staticTextLayer, shiftTextLayer, activeTextLayer]) {
					sub.style.cssText = "position:absolute;inset:0;pointer-events:none;";
				}
				textLayer.append(staticTextLayer, shiftTextLayer, activeTextLayer);
			}
			const hGrid = Array.from({ length: table.rows + 1 }, () => new Array(table.cols).fill(null));
			const vGrid = Array.from({ length: table.rows }, () => new Array(table.cols + 1).fill(null));
			const normalizeSide = side => side?.visible
				? {
					style: side.style || "solid",
					width: side.width || fallbackBorder.width || 0.352778,
					color: side.color || fallbackBorder.color || "#8b9aa2",
				}
				: null;
			for (const cell of table.cells) {
				const bucket = classifyCell(cell);
				const cx = baseColOffsets[cell.col], cy = baseRowOffsets[cell.row];
				const cw = baseColOffsets[cell.col + cell.colSpan] - cx;
				const ch = baseRowOffsets[cell.row + cell.rowSpan] - cy;
				if (cell.background) {
					const rect = document.createElementNS(SVG_NAMESPACE, "rect");
					rect.setAttribute("fill", cell.background);
					rect.setAttribute("x", String(cx));
					rect.setAttribute("y", String(cy));
					rect.setAttribute("width", String(cw));
					rect.setAttribute("height", String(ch));
					if (bucket === "static") staticFillGroup.append(rect);
					else if (bucket === "shift") shiftFillGroup.append(rect);
					else {
						activeFillGroup.append(rect);
						fillEntries.push({ cell, node: rect });
					}
				}
				const sides = cellBorderSides(cell, fallbackBorder);
				const top = normalizeSide(sides.top);
				const bottom = normalizeSide(sides.bottom);
				const left = normalizeSide(sides.left);
				const right = normalizeSide(sides.right);
				if (top) {
					for (let c = cell.col; c < cell.col + cell.colSpan; c++) {
						hGrid[cell.row][c] = preferPreviewBorder(hGrid[cell.row][c], top);
					}
				}
				if (bottom) {
					const br = cell.row + cell.rowSpan;
					for (let c = cell.col; c < cell.col + cell.colSpan; c++) {
						hGrid[br][c] = preferPreviewBorder(hGrid[br][c], bottom);
					}
				}
				if (left) {
					for (let r = cell.row; r < cell.row + cell.rowSpan; r++) {
						vGrid[r][cell.col] = preferPreviewBorder(vGrid[r][cell.col], left);
					}
				}
				if (right) {
					const rc = cell.col + cell.colSpan;
					for (let r = cell.row; r < cell.row + cell.rowSpan; r++) {
						vGrid[r][rc] = preferPreviewBorder(vGrid[r][rc], right);
					}
				}
				if (textLayer && cell.text) {
					const box = document.createElement("div");
					box.className = "edit-table-preview-cell";
					const padL = Math.max(0, cell.contentX - cell.x);
					const padT = Math.max(0, cell.contentY - cell.y);
					const padR = Math.max(0, cell.width - cell.contentWidth - padL);
					const padB = Math.max(0, cell.height - cell.contentHeight - padT);
					const valign = cell.valign || table.style.valign || "middle";
					const align = cell.align || "left";
					const dec = [];
					if (cell.underline) dec.push("underline");
					if (cell.strikeout) dec.push("line-through");
					Object.assign(box.style, {
						left: `${cx * PX_PER_MM}px`,
						top: `${cy * PX_PER_MM}px`,
						width: `${cw * PX_PER_MM}px`,
						height: `${ch * PX_PER_MM}px`,
						padding: `${padT * PX_PER_MM}px ${padR * PX_PER_MM}px ${padB * PX_PER_MM}px ${padL * PX_PER_MM}px`,
						fontFamily: cell.fontName ? `"${cell.fontName.replace(/"/g, '\\"')}", sans-serif` : "sans-serif",
						fontSize: `${(cell.size || 3.704) * PX_PER_MM}px`,
						color: cell.color || "#000000",
						fontWeight: cell.bold ? "700" : "400",
						fontStyle: cell.italic ? "italic" : "normal",
						textDecoration: dec.join(" ") || "none",
						textAlign: align === "distributed" ? "justify" : align,
						justifyContent: valign === "top" ? "flex-start" : valign === "bottom" ? "flex-end" : "center",
						lineHeight: cell.lineHeight > 0 ? `${cell.lineHeight * PX_PER_MM}px` : "1.25",
						letterSpacing: cell.letterSpacing ? `${cell.letterSpacing * PX_PER_MM}px` : "",
					});
					const span = document.createElement("span");
					span.textContent = cell.text;
					if (cell.textBg) span.style.background = cell.textBg;
					if (cell.shadow) span.style.textShadow = "1px 1px 1px rgba(0, 0, 0, 0.35)";
					box.append(span);
					if (bucket === "static") staticTextLayer.append(box);
					else if (bucket === "shift") shiftTextLayer.append(box);
					else {
						activeTextLayer.append(box);
						textEntries.push({ cell, node: box });
					}
				}
			}
			const addBorderLine = (side, group, x1, y1, x2, y2) => {
				const line = document.createElementNS(SVG_NAMESPACE, "line");
				line.setAttribute("stroke", side.color);
				line.setAttribute("stroke-width", String(side.width));
				line.setAttribute("stroke-linecap", "square");
				const dash = borderDashArray(side.style, side.width);
				if (dash) line.setAttribute("stroke-dasharray", dash);
				line.setAttribute("x1", String(x1));
				line.setAttribute("y1", String(y1));
				line.setAttribute("x2", String(x2));
				line.setAttribute("y2", String(y2));
				group.append(line);
				return line;
			};
			for (let r = 0; r <= table.rows; r++) {
				let c = 0;
				while (c < table.cols) {
					const side = hGrid[r][c];
					if (!side) { c++; continue; }
					let c2 = c + 1;
					while (c2 < table.cols && samePreviewBorder(side, hGrid[r][c2])) c2++;
					const bucket = classifyHBorder(r, c, c2);
					const group = bucket === "static" ? staticBorderGroup : bucket === "shift" ? shiftBorderGroup : activeBorderGroup;
					const line = addBorderLine(side, group, baseColOffsets[c], baseRowOffsets[r], baseColOffsets[c2], baseRowOffsets[r]);
					if (bucket === "active") borderEntries.push({ axis: "h", row: r, c1: c, c2, node: line });
					c = c2;
				}
			}
			for (let c = 0; c <= table.cols; c++) {
				let r = 0;
				while (r < table.rows) {
					const side = vGrid[r][c];
					if (!side) { r++; continue; }
					let r2 = r + 1;
					while (r2 < table.rows && samePreviewBorder(side, vGrid[r2][c])) r2++;
					const bucket = classifyVBorder(c, r, r2);
					const group = bucket === "static" ? staticBorderGroup : bucket === "shift" ? shiftBorderGroup : activeBorderGroup;
					const line = addBorderLine(side, group, baseColOffsets[c], baseRowOffsets[r], baseColOffsets[c], baseRowOffsets[r2]);
					if (bucket === "active") borderEntries.push({ axis: "v", col: c, r1: r, r2, node: line });
					r = r2;
				}
			}
			activeSvg = document.createElementNS(SVG_NAMESPACE, "svg");
			activeSvg.setAttribute("class", "edit-table-active-guide");
			activeSvg.setAttribute("preserveAspectRatio", "none");
			activeLine = document.createElementNS(SVG_NAMESPACE, "line");
			activeLine.setAttribute("class", "edit-table-active-line");
			activeLine.setAttribute("vector-effect", "non-scaling-stroke");
			activeSvg.append(activeLine);
			overlay.prepend(svg);
			if (textLayer) {
				svg.after(textLayer);
				textLayer.after(activeSvg);
			} else {
				svg.after(activeSvg);
			}
		};

		return {
			update(colWidths, rowHeights, activeGuide) {
				mount();
				const colOffsets = new Array(colWidths.length + 1);
				colOffsets[0] = 0;
				for (let i = 0; i < colWidths.length; i++) colOffsets[i + 1] = colOffsets[i] + colWidths[i];
				const rowOffsets = new Array(rowHeights.length + 1);
				rowOffsets[0] = 0;
				for (let i = 0; i < rowHeights.length; i++) rowOffsets[i + 1] = rowOffsets[i] + rowHeights[i];
				const totalW = colOffsets[colWidths.length];
				const totalH = rowOffsets[rowHeights.length];
				if (resizedFrame || Math.abs(totalW - table.width) > 1e-6 || Math.abs(totalH - table.height) > 1e-6) {
					resizedFrame = Math.abs(totalW - table.width) > 1e-6 || Math.abs(totalH - table.height) > 1e-6;
					getCanvasEditor().placeTable(item, { x: 0, y: 0, width: totalW, height: totalH });
				}
				const viewBox = `0 0 ${totalW} ${totalH}`;
				if (svg.getAttribute("viewBox") !== viewBox) {
					svg.setAttribute("viewBox", viewBox);
					activeSvg.setAttribute("viewBox", viewBox);
				}
				if (maskRect) {
					maskRect.setAttribute("x", "-1");
					maskRect.setAttribute("y", "-1");
					maskRect.setAttribute("width", String(Math.max(table.width, totalW) + 2));
					maskRect.setAttribute("height", String(Math.max(table.height, totalH) + 2));
				}
				if (isRowDrag) {
					const dy = totalH - table.height;
					const svgTr = dy ? `translate(0 ${dy})` : "";
					if (svgTr) {
						shiftFillGroup.setAttribute("transform", svgTr);
						shiftBorderGroup.setAttribute("transform", svgTr);
					} else {
						shiftFillGroup.removeAttribute("transform");
						shiftBorderGroup.removeAttribute("transform");
					}
					if (shiftTextLayer) shiftTextLayer.style.transform = dy ? `translate3d(0, ${dy * PX_PER_MM}px, 0)` : "";
				} else if (isColDrag) {
					const dx = totalW - table.width;
					const svgTr = dx ? `translate(${dx} 0)` : "";
					if (svgTr) {
						shiftFillGroup.setAttribute("transform", svgTr);
						shiftBorderGroup.setAttribute("transform", svgTr);
					} else {
						shiftFillGroup.removeAttribute("transform");
						shiftBorderGroup.removeAttribute("transform");
					}
					if (shiftTextLayer) shiftTextLayer.style.transform = dx ? `translate3d(${dx * PX_PER_MM}px, 0, 0)` : "";
				}
				for (let i = 0; i < fillEntries.length; i++) {
					const { cell, node } = fillEntries[i];
					const x = colOffsets[cell.col], y = rowOffsets[cell.row];
					node.setAttribute("x", String(x));
					node.setAttribute("y", String(y));
					node.setAttribute("width", String(colOffsets[cell.col + cell.colSpan] - x));
					node.setAttribute("height", String(rowOffsets[cell.row + cell.rowSpan] - y));
				}
				for (let i = 0; i < borderEntries.length; i++) {
					const entry = borderEntries[i];
					const { node } = entry;
					if (entry.axis === "h") {
						const y = rowOffsets[entry.row];
						node.setAttribute("x1", String(colOffsets[entry.c1]));
						node.setAttribute("y1", String(y));
						node.setAttribute("x2", String(colOffsets[entry.c2]));
						node.setAttribute("y2", String(y));
					} else {
						const x = colOffsets[entry.col];
						node.setAttribute("x1", String(x));
						node.setAttribute("y1", String(rowOffsets[entry.r1]));
						node.setAttribute("x2", String(x));
						node.setAttribute("y2", String(rowOffsets[entry.r2]));
					}
				}
				for (let i = 0; i < textEntries.length; i++) {
					const { cell, node } = textEntries[i];
					const x = colOffsets[cell.col], y = rowOffsets[cell.row];
					const w = colOffsets[cell.col + cell.colSpan] - x;
					const h = rowOffsets[cell.row + cell.rowSpan] - y;
					node.style.left = `${x * PX_PER_MM}px`;
					node.style.top = `${y * PX_PER_MM}px`;
					node.style.width = `${w * PX_PER_MM}px`;
					node.style.height = `${h * PX_PER_MM}px`;
				}
				if (activeGuide?.axis === "col") {
					activeLine.style.display = "";
					activeLine.setAttribute("x1", String(activeGuide.pos));
					activeLine.setAttribute("y1", "0");
					activeLine.setAttribute("x2", String(activeGuide.pos));
					activeLine.setAttribute("y2", String(totalH));
				} else if (activeGuide?.axis === "row") {
					activeLine.style.display = "";
					activeLine.setAttribute("x1", "0");
					activeLine.setAttribute("y1", String(activeGuide.pos));
					activeLine.setAttribute("x2", String(totalW));
					activeLine.setAttribute("y2", String(activeGuide.pos));
				} else if (activeLine) {
					activeLine.style.display = "none";
				}
				const colRange = isColDrag && Math.abs(totalW - table.width) <= 1e-6 ? [dragIndex, dragIndex + 2] : (isRowDrag ? [0, 0] : null);
				const rowRange = isColDrag && Math.abs(totalH - table.height) <= 1e-6 ? [0, 0] : null;
				layoutOverlayControls(overlay, colOffsets, colWidths, rowOffsets, rowHeights, totalW, totalH, colRange, rowRange);
				syncOverlaySelection(overlay, item, { colOffsets, rowOffsets, width: totalW, height: totalH });
			},
			hideActiveLine() {
				if (activeLine) activeLine.style.display = "none";
			},
			cleanupDetached() {
				if (!mounted) return;
				mounted = false;
				overlay.classList.remove("is-resizing");
				svg?.remove();
				textLayer?.remove();
				activeSvg?.remove();
				if (item.artwork?.isConnected && item.artwork.style.visibility === "hidden") {
					item.artwork.style.visibility = prevArtworkVisibility;
				}
			},
			restore() {
				if (!mounted) return;
				mounted = false;
				overlay.classList.remove("is-resizing");
				svg?.remove();
				textLayer?.remove();
				activeSvg?.remove();
				if (item.artwork) item.artwork.style.visibility = prevArtworkVisibility;
				if (resizedFrame) {
					resizedFrame = false;
					getCanvasEditor().placeTable(item, { x: 0, y: 0, width: table.width, height: table.height });
				}
				layoutOverlayControls(overlay, table.colOffsets, table.colWidths, table.rowOffsets, table.rowHeights, table.width, table.height);
				syncOverlaySelection(overlay, item);
			},
		};
	}

	function startColResize(event, item, col, overlay, captureTarget = null) {
		if (event.button !== 0 || isTableInteractionBlocked(overlay)) return;
		event.preventDefault();
		event.stopPropagation();
		const table = item.table;
		const startRect = item.surface.getBoundingClientRect();
		const inv = invertMatrix(table.matrix);
		const startVP = pagePoint(event.clientX, event.clientY, startRect, item.page, getState().rotation);
		const startP = applyPoint(inv, startVP.x, startVP.y);
		const preview = createResizePreview(item, overlay, "col", col);
		const colWidths = table.colWidths.slice();
		const rowHeights = table.rowHeights.slice();
		let targetW = table.colWidths[col];
		const pair = table.colWidths[col] + table.colWidths[col + 1];
		const minW = Math.min(6, pair / 2);
		startPointerDrag(event, item, {
			captureTarget: captureTarget || event.currentTarget,
			overlay,
			initialRect: startRect,
			onMove(ev, rect) {
				const vp = pagePoint(ev.clientX, ev.clientY, rect, item.page, getState().rotation);
				const lp = applyPoint(inv, vp.x, vp.y);
				const delta = lp.x - startP.x;
				targetW = Math.max(minW, Math.min(pair - minW, table.colWidths[col] + delta));
				colWidths[col] = targetW;
				colWidths[col + 1] = pair - targetW;
				preview.update(colWidths, rowHeights, { axis: "col", pos: table.colOffsets[col] + targetW });
			},
			onEnd(alive) {
				if (alive && Math.abs(targetW - table.colWidths[col]) >= 0.4) {
					preview.hideActiveLine();
					Promise.resolve(runAction(item, "resizeCol", { col, width: targetW, keepTotalWidth: true })).finally(() => {
						if (getCanvasEditor().pageItem(item.index, item.id) === item) preview.restore();
						else preview.cleanupDetached();
					});
				} else {
					preview.restore();
				}
			},
		});
	}

	function startRowResize(event, item, row, overlay, captureTarget = null) {
		if (event.button !== 0 || isTableInteractionBlocked(overlay)) return;
		event.preventDefault();
		event.stopPropagation();
		const table = item.table;
		const startRect = item.surface.getBoundingClientRect();
		const inv = invertMatrix(table.matrix);
		const startVP = pagePoint(event.clientX, event.clientY, startRect, item.page, getState().rotation);
		const startP = applyPoint(inv, startVP.x, startVP.y);
		const preview = createResizePreview(item, overlay, "row", row);
		const colWidths = table.colWidths.slice();
		const rowHeights = table.rowHeights.slice();
		let targetH = table.rowHeights[row];
		startPointerDrag(event, item, {
			captureTarget: captureTarget || event.currentTarget,
			overlay,
			initialRect: startRect,
			onMove(ev, rect) {
				const vp = pagePoint(ev.clientX, ev.clientY, rect, item.page, getState().rotation);
				const lp = applyPoint(inv, vp.x, vp.y);
				targetH = Math.max(4, table.rowHeights[row] + (lp.y - startP.y));
				rowHeights[row] = targetH;
				preview.update(colWidths, rowHeights, { axis: "row", pos: table.rowOffsets[row] + targetH });
			},
			onEnd(alive) {
				if (alive && Math.abs(targetH - table.rowHeights[row]) >= 0.4) {
					preview.hideActiveLine();
					Promise.resolve(runAction(item, "resizeRow", { row, height: targetH })).finally(() => {
						if (getCanvasEditor().pageItem(item.index, item.id) === item) preview.restore();
						else preview.cleanupDetached();
					});
				} else {
					preview.restore();
				}
			},
		});
	}

	async function prepareTableCommand(needItem = true) {
		const tab = getDocumentTab(), state = tab.state, openSeq = state.openSeq;
		if (!state.editing || document.body.hasAttribute("data-busy")) return null;
		if (hasPendingCanvasEdit() && !await commitPendingEdit(tab, { requireEditing: true })) return null;
		await waitLightEdit(tab);
		if (!isForegroundDocument(tab) || openSeq !== tab.state.openSeq || !tab.state.editing || document.body.hasAttribute("data-busy")) return null;
		if (!needItem) return { tab, item: null };
		const item = activeItem();
		return item ? { tab, item } : null;
	}

	async function ensureTableItem(tab, index, id) {
		const canvas = getCanvasEditor();
		let current = canvas.pageItem(index, id);
		if (current && (current.lite || !current.table) && typeof ensureObjectDetails === "function") {
			await ensureObjectDetails(tab, index, [current], { priority: 0 });
			current = canvas.pageItem(index, id);
		}
		return current?.type === "TableObject" && current.table ? current : null;
	}

	async function runAction(item, action, payload = {}, nextRange = undefined) {
		const tab = getDocumentTab();
		const st = tabState(tab);
		const saved = await changeDocument("ofdgoTableAction", item, action, JSON.stringify(payload));
		if (!saved || !isForegroundDocument(tab)) return false;
		if (action === "deleteTable") {
			setCellSelection(null, null, "whole");
			return true;
		}
		const updated = await ensureTableItem(tab, item.index, item.id);
		if (!isForegroundDocument(tab)) return false;
		if (updated?.type === "TableObject") {
			if (nextRange === null) setCellSelection(updated, null, "whole");
			else if (nextRange) setCellSelection(updated, nextRange, "cells");
			else if (st.mode === "cells" && st.sel) setCellSelection(updated, st.sel, "cells", st.anchor, st.focus);
		}
		return true;
	}

	async function styleCells(item, style, range = currentRange(item)) {
		const norm = range && item?.table ? expandRange(item.table, range) : null;
		if (!norm) return false;
		const saved = await changeDocument("ofdgoStyleTableCells", item, JSON.stringify(norm), JSON.stringify(style));
		return Boolean(saved);
	}

	async function formatCells(item, format, fontData = null) {
		const range = currentRange(item);
		if (!range) return false;
		const saved = await changeDocument("ofdgoFormatTableCells", item, JSON.stringify(range), JSON.stringify(format), fontData || null);
		return Boolean(saved);
	}

	async function editCell(item, row, col) {
		const canvas = getCanvasEditor();
		const tab = getDocumentTab(), state = tab.state;
		if (!item?.table || !state.editing || canvas.input || document.body.hasAttribute("data-busy") || tab.editTask) return false;
		const openSeq = state.openSeq;
		const itemIndex = item.index, itemID = item.id;
		await waitLightEdit(tab);
		if (!isForegroundDocument(tab) || openSeq !== state.openSeq || !state.editing || canvas.input || document.body.hasAttribute("data-busy") || tab.editTask) return false;
		const latest = canvas.pageItem(itemIndex, itemID);
		if (!latest?.table || !latest.surface?.isConnected) return false;
		const coord = clampCoord(latest.table, { row, col });
		const cell = coord ? cellAt(latest, coord.row, coord.col) : null;
		if (!cell) return false;
		setCellSelection(latest, { startRow: cell.row, startCol: cell.col, endRow: cell.row + cell.rowSpan - 1, endCol: cell.col + cell.colSpan - 1 }, "cells", { row: cell.row, col: cell.col }, { row: cell.row, col: cell.col });
		return Boolean(await runLightTask(tab, openSeq, async () => {
			try {
				const model = structuredClone(cell.richText);
				const loaded = await loadCellRichFonts(latest, model, tab);
				if (!isForegroundDocument(tab) || openSeq !== state.openSeq || !state.editing || canvas.input) return false;
				const current = canvas.pageItem(itemIndex, itemID);
				if (!current?.table || !current.surface?.isConnected) return false;
				const freshCell = cellAt(current, cell.row, cell.col);
				if (!freshCell) return false;
				const valign = freshCell.valign || current.table.style.valign || "middle";
				const frameMatrix = mulMatrix(current.table.matrix, [1, 0, 0, 1, freshCell.contentX, freshCell.contentY]);
				const frame = { width: freshCell.contentWidth, height: freshCell.contentHeight, matrix: frameMatrix };
				const cellItem = {
					...current,
					type: "TextObject",
					text: freshCell.text,
					richText: model,
					font: freshCell.font,
					fontName: freshCell.fontName,
					size: freshCell.size,
					color: freshCell.color,
					bold: freshCell.bold,
					italic: freshCell.italic,
					underline: freshCell.underline,
					strikeout: freshCell.strikeout,
					shadow: freshCell.shadow,
					background: freshCell.textBg || "",
					align: freshCell.align || "left",
					wrap: true,
					paragraphHeight: freshCell.lineHeight || 0,
					letterSpacing: freshCell.letterSpacing || 0,
					x: current.x + freshCell.x,
					y: current.y + freshCell.y,
					width: freshCell.contentWidth,
					height: freshCell.contentHeight,
					textFrame: frame,
					tableCell: {
						item: current,
						row: freshCell.row,
						col: freshCell.col,
						background: freshCell.background || "#ffffff",
						valign,
					},
					capabilities: { ...current.capabilities, textContent: true, reflow: true, layoutKnown: true, replaceFont: true, paint: true },
				};
				canvas.editText(cellItem, loaded.firstFace, null, { model, faces: loaded.faces, resources: loaded.resources, frame, reflow: false });
				return true;
			} catch (err) {
				if (isForegroundDocument(tab) && openSeq === state.openSeq) showError(err, false);
				return false;
			}
		}));
	}

	async function handleTextTab(editing, shift) {
		const tc = editing?.item?.tableCell;
		if (!tc) return false;
		const canvas = getCanvasEditor();
		const tableItem = tc.item;
		const tab = getDocumentTab();
		const st = tabState(tab);
		if (st.tabbing || canvas.input !== editing) return true;
		const mastersBefore = tableItem.table?.cells || [];
		const idxBefore = mastersBefore.findIndex(c => c.row === tc.row && c.col === tc.col);
		if (shift && idxBefore === 0) return true;
		const openSeq = tab.state.openSeq;
		const isStillTarget = (allowLite = false) => {
			if (!isForegroundDocument(tab) || openSeq !== tab.state.openSeq || !tab.state.editing || canvas.input || formDialogOpen()) return false;
			const sel = allowLite ? canvas.selected : activeItem();
			if (!sel || sel.items || sel.id !== tableItem.id || sel.index !== tableItem.index) return false;
			if (allowLite && !sel.table && !sel.lite) return false;
			const activeEl = document.activeElement;
			return !activeEl || activeEl === document.body || activeEl === document.documentElement || el.viewerPanel.contains(activeEl);
		};
		st.tabbing = true;
		try {
			const committed = await canvas.commitText();
			if (!committed || !isStillTarget(true)) return true;
			await waitLightEdit(tab);
			if (!isStillTarget(true)) return true;
			const fresh = await ensureTableItem(tab, tableItem.index, tableItem.id);
			if (!fresh || !isStillTarget()) return true;
			const masters = fresh.table.cells;
			const idx = masters.findIndex(c => c.row === tc.row && c.col === tc.col);
			if (idx < 0) return true;
			const nextIdx = idx + (shift ? -1 : 1);
			if (nextIdx < 0) return true;
			if (nextIdx >= masters.length) {
				const newRow = fresh.table.rows;
				if (await runAction(fresh, "insertRow", { row: newRow }, { startRow: newRow, startCol: 0, endRow: newRow, endCol: 0 })) {
					if (!isStillTarget(true)) return true;
					const grown = await ensureTableItem(tab, tableItem.index, tableItem.id);
					if (grown && isStillTarget()) await editCell(grown, newRow, 0);
				}
				return true;
			}
			const target = masters[nextIdx];
			await editCell(fresh, target.row, target.col);
			return true;
		} finally {
			st.tabbing = false;
		}
	}

	function handlePointerDown(item, event) {
		if (!item?.table) return false;
		if (event.target.closest(".edit-table-control") || event.target.dataset.corner) return false;
		const st = tabState();
		const startRect = item.surface?.getBoundingClientRect();
		const cell = hitCell(item, event, startRect);
		if (!cell) return false;
		if (event.shiftKey && isCellMode(item)) {
			const anchor = st.anchor || { row: st.sel.startRow, col: st.sel.startCol };
			const focus = { row: cell.row, col: cell.col };
			setCellSelection(item, { startRow: anchor.row, startCol: anchor.col, endRow: focus.row, endCol: focus.col }, "cells", anchor, focus);
			return true;
		}
		const anchor = { row: cell.row, col: cell.col };
		setCellSelection(item, { startRow: cell.row, startCol: cell.col, endRow: cell.row + cell.rowSpan - 1, endCol: cell.col + cell.colSpan - 1 }, "cells", anchor, anchor);
		const overlay = item._tableOverlay?.parentNode === item.node
			? item._tableOverlay
			: item.node?.querySelector(":scope > .edit-table-overlay") || null;
		startPointerDrag(event, item, {
			captureTarget: item.surface,
			overlay,
			initialRect: startRect,
			onMove(ev, rect) {
				const hover = hitCell(item, ev, rect);
				if (!hover) return;
				const focus = { row: hover.row, col: hover.col };
				const expanded = expandRange(item.table, { startRow: anchor.row, startCol: anchor.col, endRow: focus.row, endCol: focus.col });
				if (!st.sel || expanded.startRow !== st.sel.startRow || expanded.startCol !== st.sel.startCol || expanded.endRow !== st.sel.endRow || expanded.endCol !== st.sel.endCol
					|| st.focus?.row !== focus.row || st.focus?.col !== focus.col) {
					st.sel = expanded;
					st.anchor = anchor;
					st.focus = focus;
					updateObjectControls(item, true);
				}
			},
		});
		return true;
	}

	function handleKeyDown(event) {
		const item = activeItem();
		if (!item || getCanvasEditor().input || !isCellMode(item)) return false;
		const st = tabState();
		const table = item.table;
		const norm = expandRange(table, st.sel);
		if (event.key === "Escape") {
			event.preventDefault();
			event.stopPropagation();
			setCellSelection(item, null, "whole");
			return true;
		}
		if (event.key === "Delete" || event.key === "Backspace") {
			event.preventDefault();
			event.stopPropagation();
			if (getState().editing && !document.body.hasAttribute("data-busy")) {
				runAction(item, "clearCells", { range: norm }, norm);
			}
			return true;
		}
		if (event.key === "Enter" || event.key === "F2") {
			event.preventDefault();
			event.stopPropagation();
			const targetCoord = clampCoord(table, st.anchor) || { row: norm.startRow, col: norm.startCol };
			editCell(item, targetCoord.row, targetCoord.col);
			return true;
		}
		if (event.key === "Tab") {
			event.preventDefault();
			event.stopPropagation();
			const masters = table.cells;
			const primary = clampCoord(table, st.anchor) || { row: norm.startRow, col: norm.startCol };
			const primaryCell = cellAt(item, primary.row, primary.col);
			const idx = primaryCell ? masters.indexOf(primaryCell) : masters.findIndex(c => c.row === norm.startRow && c.col === norm.startCol);
			const nextIdx = ((idx < 0 ? 0 : idx) + (event.shiftKey ? -1 : 1) + masters.length) % masters.length;
			const target = masters[nextIdx];
			setCellSelection(item, { startRow: target.row, startCol: target.col, endRow: target.row + target.rowSpan - 1, endCol: target.col + target.colSpan - 1 }, "cells", { row: target.row, col: target.col }, { row: target.row, col: target.col });
			return true;
		}
		const delta = { ArrowUp: [-1, 0], ArrowDown: [1, 0], ArrowLeft: [0, -1], ArrowRight: [0, 1] }[event.key];
		if (delta) {
			event.preventDefault();
			event.stopPropagation();
			const anchor = clampCoord(table, st.anchor) || { row: norm.startRow, col: norm.startCol };
			const curFocus = clampCoord(table, st.focus) || { row: norm.endRow, col: norm.endCol };
			const fc = cellAt(item, curFocus.row, curFocus.col);
			const baseRow = delta[0] > 0 && fc ? fc.row + fc.rowSpan - 1 : delta[0] < 0 && fc ? fc.row : curFocus.row;
			const baseCol = delta[1] > 0 && fc ? fc.col + fc.colSpan - 1 : delta[1] < 0 && fc ? fc.col : curFocus.col;
			const nr = Math.max(0, Math.min(table.rows - 1, baseRow + delta[0]));
			const nc = Math.max(0, Math.min(table.cols - 1, baseCol + delta[1]));
			const target = cellAt(item, nr, nc);
			if (event.shiftKey) {
				const nextFocus = target
					? {
						row: delta[0] > 0 ? target.row + target.rowSpan - 1 : delta[0] < 0 ? target.row : curFocus.row,
						col: delta[1] > 0 ? target.col + target.colSpan - 1 : delta[1] < 0 ? target.col : curFocus.col,
					}
					: { row: nr, col: nc };
				setCellSelection(item, { startRow: anchor.row, startCol: anchor.col, endRow: nextFocus.row, endCol: nextFocus.col }, "cells", anchor, nextFocus);
			} else if (target) {
				const coord = { row: target.row, col: target.col };
				setCellSelection(item, { startRow: target.row, startCol: target.col, endRow: target.row + target.rowSpan - 1, endCol: target.col + target.colSpan - 1 }, "cells", coord, coord);
			}
			return true;
		}
		return false;
	}

	function handleCopy(event) {
		const item = activeItem();
		if (!item || getCanvasEditor().input || !isCellMode(item)) return false;
		const norm = expandRange(item.table, tabState().sel);
		const rows = [];
		const htmlRows = [];
		for (let r = norm.startRow; r <= norm.endRow; r++) {
			const cols = [];
			const htmlCols = [];
			for (let c = norm.startCol; c <= norm.endCol; c++) {
				const cell = cellAt(item, r, c);
				const text = cell && cell.row === r && cell.col === c ? cell.text : "";
				cols.push(text.replace(/\t/g, " ").replace(/\n/g, " "));
				htmlCols.push(`<td>${escapeHTMLText(text)}</td>`);
			}
			rows.push(cols.join("\t"));
			htmlRows.push(`<tr>${htmlCols.join("")}</tr>`);
		}
		event.preventDefault();
		event.clipboardData.setData("text/plain", rows.join("\n"));
		event.clipboardData.setData("text/html", `<table>${htmlRows.join("")}</table>`);
		if (event.type === "cut") runAction(item, "clearCells", { range: norm }, norm);
		return true;
	}

	function handlePaste(data, event = null) {
		const item = activeItem();
		if (!item || getCanvasEditor().input || !isCellMode(item)) return false;
		const grid = parseClipboardGrid(data);
		if (!grid || !grid.length) return false;
		event?.preventDefault?.();
		const norm = expandRange(item.table, tabState().sel);
		const endRow = norm.startRow + grid.length - 1;
		const maxCols = Math.max(...grid.map(row => row.length));
		const endCol = norm.startCol + Math.max(1, maxCols) - 1;
		runAction(item, "pasteCells", { startRow: norm.startRow, startCol: norm.startCol, grid }, { startRow: norm.startRow, startCol: norm.startCol, endRow, endCol });
		return true;
	}

	function currentCellStyle(item) {
		const cells = selectedCells(item);
		if (!cells.length) return null;
		const merge = (cur, val) => cur === MIXED_VALUE ? MIXED_VALUE : val === undefined ? MIXED_VALUE : cur === undefined ? val : cur === val ? cur : MIXED_VALUE;
		const mergeNum = (cur, val) => cur === MIXED_VALUE ? MIXED_VALUE : val === undefined ? MIXED_VALUE : cur === undefined ? val : Math.abs(cur - val) < 1e-4 ? cur : MIXED_VALUE;
		const finish = cur => cur === MIXED_VALUE ? undefined : cur;
		let font, size, color, bold, italic, underline, strikeout, shadow, background;
		let align, lineHeight, letterSpacing;
		let cellBackground, cellHasBackground, valign;
		let borderVisible, borderStyle, borderWidth, borderColor;
		let visibleBorders = 0;
		let firstFont, hasFontName = false, matchedFontName = "";
		const fallbackBorder = item.table.style.border || { style: "solid", width: 0.352778, color: "#8b9aa2" };
		const defaultValign = item.table.style.valign || "middle";
		const pushRun = (f, sz, col, b, it, u, st, sh, bg) => {
			if (firstFont === undefined) firstFont = f;
			font = merge(font, f);
			size = merge(size, sz);
			color = merge(color, col);
			bold = merge(bold, b);
			italic = merge(italic, it);
			underline = merge(underline, u);
			strikeout = merge(strikeout, st);
			shadow = merge(shadow, sh);
			background = merge(background, bg);
		};
		const pushPara = (al, lh, ls) => {
			align = merge(align, al);
			lineHeight = merge(lineHeight, lh);
			letterSpacing = merge(letterSpacing, ls);
		};
		const pushBorder = side => {
			const vis = Boolean(side?.visible);
			borderVisible = merge(borderVisible, vis);
			if (vis) {
				visibleBorders++;
				borderStyle = merge(borderStyle, side.style || undefined);
				borderWidth = mergeNum(borderWidth, side.width > 0 ? side.width : undefined);
				borderColor = merge(borderColor, side.color || undefined);
			}
		};
		for (let i = 0; i < cells.length; i++) {
			const cell = cells[i];
			const runs = cell.richText?.runs;
			if (runs?.length) {
				for (let j = 0; j < runs.length; j++) {
					const fmt = runs[j].format || {};
					pushRun(
						fmt.font || "",
						fmt.size,
						fmt.color || "",
						Boolean(fmt.bold),
						Boolean(fmt.italic),
						Boolean(fmt.underline),
						Boolean(fmt.strikeout),
						Boolean(fmt.shadow),
						fmt.background || "",
					);
				}
			} else {
				pushRun(
					cell.font || "",
					cell.size,
					cell.color || "",
					Boolean(cell.bold),
					Boolean(cell.italic),
					Boolean(cell.underline),
					Boolean(cell.strikeout),
					Boolean(cell.shadow),
					cell.textBg || "",
				);
			}
			if (!hasFontName && firstFont !== undefined && cell.font === firstFont) {
				hasFontName = true;
				matchedFontName = cell.fontName || "";
			}
			const layout = cell.richText?.layout;
			const paras = cell.richText?.paragraphs;
			if (paras?.length) {
				for (let j = 0; j < paras.length; j++) {
					const p = paras[j];
					pushPara(
						p?.align || layout?.align || cell.align || "left",
						p?.lineHeight ?? layout?.lineHeight ?? cell.lineHeight ?? 0,
						p?.letterSpacing ?? layout?.letterSpacing ?? cell.letterSpacing ?? 0,
					);
				}
			} else {
				pushPara(
					layout?.align || cell.align || "left",
					layout?.lineHeight ?? cell.lineHeight ?? 0,
					layout?.letterSpacing ?? cell.letterSpacing ?? 0,
				);
			}
			cellBackground = merge(cellBackground, cell.background || "");
			cellHasBackground = merge(cellHasBackground, Boolean(cell.background));
			valign = merge(valign, cell.valign || defaultValign);
			const sides = cellBorderSides(cell, fallbackBorder);
			pushBorder(sides.top);
			pushBorder(sides.right);
			pushBorder(sides.bottom);
			pushBorder(sides.left);
		}
		const resolvedFont = finish(font);
		return {
			font: resolvedFont,
			fontName: resolvedFont !== undefined ? matchedFontName : undefined,
			size: finish(size),
			color: finish(color),
			bold: finish(bold),
			italic: finish(italic),
			underline: finish(underline),
			strikeout: finish(strikeout),
			shadow: finish(shadow),
			background: finish(background),
			align: finish(align),
			paragraphHeight: finish(lineHeight),
			letterSpacing: finish(letterSpacing),
			cellBackground: finish(cellBackground),
			cellHasBackground: finish(cellHasBackground),
			valign: finish(valign),
			borderVisible: finish(borderVisible),
			borderStyle: visibleBorders ? finish(borderStyle) : "none",
			borderWidth: visibleBorders ? finish(borderWidth) : (fallbackBorder.width || 0.352778),
			borderColor: visibleBorders ? finish(borderColor) : (fallbackBorder.color || "#8b9aa2"),
			wrap: true,
			isTable: true,
		};
	}

	function syncToolbar(item, reset = false, cellStyle = null) {
		const tab = getDocumentTab();
		if (lastToolbarTab && lastToolbarTab !== tab) cancelDrag(lastToolbarTab);
		lastToolbarTab = tab;
		const st = tabState(tab);
		const isTable = Boolean(item && !item.items && item.type === "TableObject" && item.table);
		el.editorImageGroup.hidden = isTable;
		el.editorTableGroup.hidden = !isTable;
		const fillLabel = isTable ? "底纹" : "填充";
		if (el.shapeFillLabel.textContent !== fillLabel) el.shapeFillLabel.textContent = fillLabel;
		const strokeLabel = isTable ? "边框" : "描边";
		if (el.shapeStrokeLabel.textContent !== strokeLabel) el.shapeStrokeLabel.textContent = strokeLabel;
		const groupTitle = isTable ? "样式" : "图形";
		if (el.shapeGroupTitle.textContent !== groupTitle) el.shapeGroupTitle.textContent = groupTitle;
		if (!isTable) {
			if (st.activeDragCleanup) cancelDrag(tab);
			if (st.tableID && !getCanvasEditor().input?.item?.tableCell) {
				st.tableID = "";
				st.pageIndex = -1;
				st.mode = "whole";
				st.sel = null;
				st.anchor = null;
				st.focus = null;
			}
			el.tableAlign.dataset.activeValue = "";
			el.tableBorder.dataset.activeValue = "";
			return false;
		}
		if (st.tableID !== item.id || st.pageIndex !== item.index) {
			st.tableID = item.id;
			st.pageIndex = item.index;
			st.mode = "whole";
			st.sel = null;
			st.anchor = null;
			st.focus = null;
		} else if (st.mode === "cells" && st.sel) {
			const norm = expandRange(item.table, st.sel);
			st.sel = norm;
			const anchor = clampCoord(item.table, st.anchor);
			const focus = clampCoord(item.table, st.focus);
			st.anchor = anchor && anchor.row >= norm.startRow && anchor.row <= norm.endRow && anchor.col >= norm.startCol && anchor.col <= norm.endCol
				? anchor
				: { row: norm.startRow, col: norm.startCol };
			st.focus = focus && focus.row >= norm.startRow && focus.row <= norm.endRow && focus.col >= norm.startCol && focus.col <= norm.endCol
				? focus
				: { row: norm.endRow, col: norm.endCol };
		}
		syncOverlay(item);
		const state = getState();
		const disabled = !state.ready || state.exporting || document.body.hasAttribute("data-busy") || !canEditObject(item, "table");
		const cells = selectedCells(item);
		const range = currentRange(item);
		const canMerge = st.mode === "cells" && cells.length > 1;
		const single = cells.length === 1 ? cells[0] : null;
		const canSplit = st.mode === "cells" && Boolean(single && (single.rowSpan > 1 || single.colSpan > 1));
		const canDeleteRows = Boolean(range && (range.endRow - range.startRow + 1) < item.table.rows);
		const canDeleteCols = Boolean(range && (range.endCol - range.startCol + 1) < item.table.cols);
		el.tableRowCol.disabled = disabled;
		for (const option of el.tableRowCol.options) {
			if (option.value === "del-row") option.disabled = disabled || !canDeleteRows;
			else if (option.value === "del-col") option.disabled = disabled || !canDeleteCols;
		}
		el.tableBorder.disabled = disabled;
		el.tableAlign.disabled = disabled;
		el.tableSettingsButton.disabled = disabled;
		el.tableMergeButton.textContent = canSplit ? "拆分" : "合并";
		el.tableMergeButton.dataset.mode = canSplit ? "split" : "merge";
		el.tableMergeButton.disabled = disabled || (!canMerge && !canSplit);
		const style = cellStyle || currentCellStyle(item);
		const fallbackBorder = item.table.style.border || { style: "solid", width: 0.352778, color: "#8b9aa2" };
		if (style?.borderStyle && ["solid", "dashed", "dotted"].includes(style.borderStyle)) {
			st.borderStyle = style.borderStyle;
		}
		if (style?.cellBackground) st.tableFillColor = style.cellBackground;
		el.tableAlign.dataset.activeValue = style?.valign || "";
		el.tableBorder.dataset.activeValue = style?.borderVisible === false
			? "none"
			: style?.borderVisible === true && ["solid", "dashed", "dotted"].includes(style.borderStyle)
				? style.borderStyle
				: "";
		const hasFill = style?.cellHasBackground === undefined ? "mixed" : String(Boolean(style.cellHasBackground));
		const strokeState = style?.borderVisible === undefined ? "mixed" : String(Boolean(style.borderVisible));
		el.shapeFill.setAttribute("data-pressed", hasFill);
		el.shapeStroke.setAttribute("data-pressed", strokeState);
		el.shapeFill.disabled = el.shapeFillColor.disabled = disabled;
		el.shapeStroke.disabled = el.shapeStrokeColor.disabled = disabled;
		el.shapeWidth.disabled = disabled;
		const fillMixed = style?.cellBackground === undefined;
		if (reset || document.activeElement !== el.shapeFillColor) {
			el.shapeFillColor.value = fillMixed ? "#010101" : style?.cellBackground || st.tableFillColor || "#dfefeb";
			el.shapeFillColor.dataset.mixed = fillMixed ? "1" : "";
			el.shapeFillColor.classList.toggle("mixed-color", fillMixed);
		}
		const strokeColorMixed = style?.borderColor === undefined;
		if (reset || document.activeElement !== el.shapeStrokeColor) {
			el.shapeStrokeColor.value = strokeColorMixed ? "#010101" : style?.borderColor || fallbackBorder.color || "#8b9aa2";
			el.shapeStrokeColor.dataset.mixed = strokeColorMixed ? "1" : "";
			el.shapeStrokeColor.classList.toggle("mixed-color", strokeColorMixed);
		}
		const widthMixed = style?.borderWidth === undefined;
		el.shapeWidth.placeholder = widthMixed ? "混合" : "";
		if (reset || document.activeElement !== el.shapeWidth) {
			el.shapeWidth.value = widthMixed ? "" : style?.borderWidth > 0 ? String(displayPoints(style.borderWidth)) : "1";
		}
		syncColorIndicator(el.shapeFillColor);
		syncColorIndicator(el.shapeStrokeColor);
		return true;
	}

	async function insertNewTable(rows, cols, options = {}) {
		const tab = getDocumentTab(), state = tab.state;
		const st = tabState(tab);
		const openSeq = state.openSeq;
		const fromDialog = Boolean(options.fromDialog);
		const canInsert = () => isForegroundDocument(tab) && openSeq === state.openSeq && state.editing && state.doc && pageCan("insert") && !document.body.hasAttribute("data-busy") && (fromDialog ? el.tablePanel.open : !formDialogOpen());
		if (st.inserting || !canInsert()) return false;
		st.inserting = true;
		try {
			if (hasPendingCanvasEdit() && !await commitPendingEdit(tab, { requireEditing: true })) return false;
			if (!canInsert()) return false;
			if (!state.textFonts.length) {
				await requestLocalFontsBeforeOpen();
				if (!canInsert()) return false;
			}
			const fontInfo = await resolveTableInsertFont(tab);
			if (!fontInfo) {
				if (isForegroundDocument(tab) && openSeq === state.openSeq && el.tablePanel.open) {
					el.tableStatus.textContent = "尚未添加字体";
				}
				return false;
			}
			if (!canInsert()) return false;
			const pageIndex = state.pageIndex;
			const page = state.doc.pages[pageIndex];
			if (!page) return false;
			const vis = visiblePageBounds(pageIndex);
			const width = Math.max(40, Math.min(page.width - 24, vis.width * 0.82));
			const x = Math.max(12, Math.min(page.width - width - 12, vis.x + (vis.width - width) / 2));
			const y = Math.max(16, Math.min(page.height - 40, vis.y + Math.min(28, vis.height * 0.14)));
			const preset = options.preset || "grid";
			const header = options.header !== undefined ? options.header : true;
			const heightMode = options.heightMode || "auto";
			const padV = options.padV ?? 1.8;
			const padH = options.padH ?? 2.4;
			const size = state.textDefaults.size || 3.704;
			const color = state.textDefaults.color || "#000000";
			const saved = await changeDocument("ofdgoInsertTable", null, pageIndex, x, y, width, rows, cols, preset, header, heightMode, padV, padH, fontInfo.id || "", fontInfo.data || null, size, color);
			if (saved && isForegroundDocument(tab) && openSeq === state.openSeq) {
				const selected = getCanvasEditor().selected;
				if (selected?.type === "TableObject") {
					setCellSelection(selected, null, "whole");
				}
			}
			return Boolean(saved);
		} catch (err) {
			if (isForegroundDocument(tab) && openSeq === state.openSeq) showError(err, false);
			return false;
		} finally {
			st.inserting = false;
		}
	}

	const BORDER_SIDE_KEYS = ["top", "bottom", "left", "right", "innerH", "innerV"];
	const BORDER_EDGE_COORDS = {
		top: [18, 18, 102, 18],
		bottom: [18, 102, 102, 102],
		left: [18, 18, 18, 102],
		right: [102, 18, 102, 102],
		innerH: [18, 60, 102, 60],
		innerV: [60, 18, 60, 102],
	};

	function sameBorderSpec(a, b) {
		if (!a || !b) return false;
		if (a.style === "none" && b.style === "none") return true;
		return a.style === b.style
			&& Math.abs((a.width || 0) - (b.width || 0)) < 1e-3
			&& String(a.color || "").toLowerCase() === String(b.color || "").toLowerCase();
	}

	function summarizeBorderList(list) {
		if (!list.length) return { mixed: false, style: "none", width: 0, color: "" };
		const first = list[0];
		if (list.every(item => sameBorderSpec(item, first))) return { mixed: false, ...first };
		return { mixed: true, style: "none", width: 0, color: "" };
	}

	function inspectRangeBorders(item) {
		const norm = currentRange(item);
		const cells = selectedCells(item);
		const fallback = item.table.style.border || { style: "solid", width: 0.352778, color: "#8b9aa2" };
		const buckets = { top: [], bottom: [], left: [], right: [], innerH: [], innerV: [] };
		const normalizeSide = side => side?.visible
			? { style: side.style || "solid", width: side.width || fallback.width || 0.352778, color: side.color || fallback.color || "#8b9aa2" }
			: { style: "none", width: 0, color: "" };
		for (const cell of cells) {
			const sides = cellBorderSides(cell, fallback);
			if (cell.row === norm.startRow) buckets.top.push(normalizeSide(sides.top));
			else buckets.innerH.push(normalizeSide(sides.top));
			if (cell.row + cell.rowSpan - 1 === norm.endRow) buckets.bottom.push(normalizeSide(sides.bottom));
			else buckets.innerH.push(normalizeSide(sides.bottom));
			if (cell.col === norm.startCol) buckets.left.push(normalizeSide(sides.left));
			else buckets.innerV.push(normalizeSide(sides.left));
			if (cell.col + cell.colSpan - 1 === norm.endCol) buckets.right.push(normalizeSide(sides.right));
			else buckets.innerV.push(normalizeSide(sides.right));
		}
		const available = {
			top: true,
			bottom: true,
			left: true,
			right: true,
			innerH: buckets.innerH.length > 0,
			innerV: buckets.innerV.length > 0,
		};
		const sides = {};
		for (const key of BORDER_SIDE_KEYS) sides[key] = summarizeBorderList(buckets[key]);
		return { available, sides };
	}

	function currentBorderPen() {
		const style = el.tableBorderStyle.value;
		if (style === "none") return { style: "none", width: 0, color: "" };
		if (!el.tableBorderWidth.checkValidity() || Number(el.tableBorderWidth.value) <= 0) {
			el.tableBorderWidth.reportValidity();
			return null;
		}
		const width = Math.max(0.035, pointsMillimeters(Number(el.tableBorderWidth.value), 0.352778));
		return { style, width, color: el.tableBorderColor.value || "#8b9aa2" };
	}

	function syncBorderPenControls() {
		const isNone = el.tableBorderStyle.value === "none";
		el.tableBorderWidth.disabled = isNone;
		el.tableBorderColor.disabled = isNone;
	}

	function renderBorderDialog(tab = getDocumentTab()) {
		const draft = tabState(tab).borderDraft;
		if (!draft) return;
		const svg = el.tableBorderPreview;
		svg.replaceChildren();
		const cornerMarks = [
			"M 10 18 H 18 V 10",
			"M 110 18 H 102 V 10",
			"M 10 102 H 18 V 110",
			"M 110 102 H 102 V 110",
		];
		if (draft.available.innerH) cornerMarks.push("M 11 60 H 16", "M 104 60 H 109");
		if (draft.available.innerV) cornerMarks.push("M 60 11 V 16", "M 60 104 V 109");
		const marks = document.createElementNS(SVG_NAMESPACE, "path");
		marks.setAttribute("class", "table-border-marks");
		marks.setAttribute("d", cornerMarks.join(" "));
		svg.append(marks);
		const cols = draft.available.innerV ? [28, 70] : [30];
		const rows = draft.available.innerH ? [35, 77] : [52];
		const glyphW = draft.available.innerV ? 22 : 60;
		for (const rx of cols) {
			for (const ry of rows) {
				const bar = document.createElementNS(SVG_NAMESPACE, "rect");
				bar.setAttribute("class", "table-border-placeholder");
				bar.setAttribute("x", String(rx));
				bar.setAttribute("y", String(ry));
				bar.setAttribute("width", String(glyphW));
				bar.setAttribute("height", "4");
				bar.setAttribute("rx", "2");
				svg.append(bar);
				const bar2 = document.createElementNS(SVG_NAMESPACE, "rect");
				bar2.setAttribute("class", "table-border-placeholder");
				bar2.setAttribute("x", String(rx));
				bar2.setAttribute("y", String(ry + 10));
				bar2.setAttribute("width", String(Math.round(glyphW * 0.68)));
				bar2.setAttribute("height", "4");
				bar2.setAttribute("rx", "2");
				svg.append(bar2);
			}
		}
		for (const side of BORDER_SIDE_KEYS) {
			if (!draft.available[side]) continue;
			const spec = draft.sides[side];
			const [x1, y1, x2, y2] = BORDER_EDGE_COORDS[side];
			const group = document.createElementNS(SVG_NAMESPACE, "g");
			group.setAttribute("class", "table-border-edge");
			group.dataset.side = side;
			const guide = document.createElementNS(SVG_NAMESPACE, "line");
			guide.setAttribute("class", "table-border-hover");
			guide.setAttribute("x1", String(x1));
			guide.setAttribute("y1", String(y1));
			guide.setAttribute("x2", String(x2));
			guide.setAttribute("y2", String(y2));
			const line = document.createElementNS(SVG_NAMESPACE, "line");
			line.setAttribute("class", "table-border-line");
			line.setAttribute("x1", String(x1));
			line.setAttribute("y1", String(y1));
			line.setAttribute("x2", String(x2));
			line.setAttribute("y2", String(y2));
			line.setAttribute("stroke-linecap", "square");
			if (spec.mixed) {
				line.classList.add("is-mixed");
			} else if (spec.style === "none") {
				line.classList.add("is-none");
			} else {
				const sw = Math.max(1.2, Math.min(7, (spec.width || 0.352778) * 3.6));
				line.setAttribute("stroke", spec.color || "#8b9aa2");
				line.setAttribute("stroke-width", String(sw));
				if (spec.style === "dashed") line.setAttribute("stroke-dasharray", `${Math.max(4, sw * 2.8)} ${Math.max(3, sw * 1.8)}`);
				else if (spec.style === "dotted") line.setAttribute("stroke-dasharray", `${Math.max(1.5, sw)} ${Math.max(2.5, sw * 1.6)}`);
			}
			const hit = document.createElementNS(SVG_NAMESPACE, "line");
			hit.setAttribute("class", "table-border-hit");
			hit.setAttribute("x1", String(x1));
			hit.setAttribute("y1", String(y1));
			hit.setAttribute("x2", String(x2));
			hit.setAttribute("y2", String(y2));
			group.append(guide, line, hit);
			svg.append(group);
		}
		for (const button of el.tableBorderForm.querySelectorAll("[data-border-side]")) {
			const side = button.dataset.borderSide;
			const avail = draft.available[side];
			const spec = draft.sides[side];
			button.disabled = !avail;
			button.setAttribute("data-pressed", !avail ? "false" : spec.mixed ? "mixed" : spec.style !== "none" ? "true" : "false");
		}
		const innerPreset = el.tableBorderForm.querySelector('[data-border-preset="inner"]');
		if (innerPreset) innerPreset.disabled = !draft.available.innerH && !draft.available.innerV;
	}

	function toggleBorderSide(side) {
		const tab = getDocumentTab();
		const draft = tabState(tab).borderDraft;
		if (!draft || !draft.available[side]) return;
		const pen = currentBorderPen();
		if (!pen) return;
		const cur = draft.sides[side];
		if (pen.style === "none" || (!cur.mixed && sameBorderSpec(cur, pen))) {
			draft.sides[side] = { mixed: false, style: "none", width: 0, color: "" };
		} else {
			draft.sides[side] = { mixed: false, ...pen };
		}
		draft.dirty[side] = true;
		renderBorderDialog(tab);
	}

	function applyBorderPresetInDialog(preset) {
		const tab = getDocumentTab();
		const draft = tabState(tab).borderDraft;
		if (!draft) return;
		const targets = preset === "outer"
			? ["top", "bottom", "left", "right"]
			: preset === "inner"
				? ["innerH", "innerV"].filter(side => draft.available[side])
				: BORDER_SIDE_KEYS.filter(side => draft.available[side]);
		if (!targets.length) return;
		const pen = preset === "none" ? { style: "none", width: 0, color: "" } : currentBorderPen();
		if (!pen) return;
		for (const side of targets) {
			draft.sides[side] = { mixed: false, ...pen };
			draft.dirty[side] = true;
		}
		renderBorderDialog(tab);
	}

	function openBorderDialog() {
		const tab = getDocumentTab();
		const st = tabState(tab);
		const item = activeItem();
		if (!item?.table) return;
		el.tableBorderStatus.textContent = "";
		const inspected = inspectRangeBorders(item);
		const fallback = item.table.style.border || { style: "solid", width: 0.352778, color: "#8b9aa2" };
		const style = currentCellStyle(item);
		const firstVisible = BORDER_SIDE_KEYS.map(key => inspected.sides[key]).find(spec => !spec.mixed && spec.style !== "none");
		const initStyle = firstVisible?.style || (style?.borderStyle && style.borderStyle !== "none" ? style.borderStyle : st.borderStyle || "solid");
		const initWidth = firstVisible?.width || style?.borderWidth || fallback.width || 0.352778;
		const initColor = firstVisible?.color || style?.borderColor || fallback.color || "#8b9aa2";
		const initPt = displayPoints(initWidth);
		el.tableBorderStyle.value = ["solid", "dashed", "dotted"].includes(initStyle) ? initStyle : "solid";
		el.tableBorderWidth.value = String(initPt);
		el.tableBorderColor.value = initColor;
		syncBorderPenControls();
		st.borderDraft = {
			available: inspected.available,
			sides: inspected.sides,
			dirty: {},
		};
		st.borderTarget = {
			tab,
			openSeq: tab.state.openSeq,
			tableID: item.id,
			pageIndex: item.index,
			range: currentRange(item),
		};
		renderBorderDialog(tab);
		el.tableBorderPanel.showModal();
	}

	function openTableDialog(mode) {
		const tab = getDocumentTab();
		const st = tabState(tab);
		st.panelMode = mode;
		const item = activeItem();
		el.tableStatus.textContent = "";
		if (mode === "insert" || !item?.table) {
			el.tablePanelTitle.textContent = "插入表格";
			el.tableSubmit.textContent = "插入";
			el.tableRowsInput.value = "3";
			el.tableColsInput.value = "4";
			el.tableHeightMode.value = "auto";
			el.tablePadV.value = "1.8";
			el.tablePadH.value = "2.4";
			el.tableHeaderCheck.checked = true;
			el.tablePresetSelect.value = "grid";
			st.initialPreset = "grid";
			st.initialHeader = true;
			st.tableTarget = {
				tab,
				openSeq: tab.state.openSeq,
				tableID: "",
				pageIndex: -1,
				range: null,
			};
		} else {
			const t = item.table;
			el.tablePanelTitle.textContent = "表格设置";
			el.tableSubmit.textContent = "确定";
			el.tableRowsInput.value = String(t.rows);
			el.tableColsInput.value = String(t.cols);
			el.tableHeightMode.value = t.autoHeights.every(Boolean) ? "auto" : "fixed";
			el.tablePadV.value = String(Math.round((t.style.padding.top ?? 1.8) * 100) / 100);
			el.tablePadH.value = String(Math.round((t.style.padding.left ?? 2.4) * 100) / 100);
			st.initialHeader = Boolean(t.headers[0]);
			st.initialPreset = t.style.preset || "grid";
			el.tableHeaderCheck.checked = st.initialHeader;
			el.tablePresetSelect.value = st.initialPreset;
			st.tableTarget = {
				tab,
				openSeq: tab.state.openSeq,
				tableID: item.id,
				pageIndex: item.index,
				range: currentRange(item),
			};
		}
		el.tablePanel.showModal();
		el.tableRowsInput.select();
	}

	function closeGridPopover() {
		if (el.tableGridPopover.matches(":popover-open")) el.tableGridPopover.hidePopover();
		el.insertTableButton.setAttribute("data-pressed", "false");
	}

	let resetGridHighlight = null;

	function toggleGridPopover() {
		if (el.tableGridPopover.matches(":popover-open")) {
			closeGridPopover();
			return;
		}
		closePopovers?.();
		resetGridHighlight?.();
		const rect = el.insertTableButton.getBoundingClientRect();
		el.tableGridPopover.showPopover();
		const popW = el.tableGridPopover.offsetWidth || 184;
		const popH = el.tableGridPopover.offsetHeight || 196;
		const left = Math.max(8, Math.min(window.innerWidth - popW - 8, rect.left));
		const spaceBelow = window.innerHeight - rect.bottom - 8;
		const spaceAbove = rect.top - 8;
		const top = spaceBelow >= popH + 4 || spaceBelow >= spaceAbove
			? Math.max(8, Math.min(window.innerHeight - popH - 8, rect.bottom + 4))
			: Math.max(8, Math.min(window.innerHeight - popH - 8, rect.top - popH - 4));
		el.tableGridPopover.style.left = `${left}px`;
		el.tableGridPopover.style.top = `${top}px`;
		el.insertTableButton.setAttribute("data-pressed", "true");
	}

	function initGridPopover() {
		el.tableGridMatrix.innerHTML = "";
		const cells = [];
		const highlight = (rows, cols) => {
			el.tableGridSize.textContent = rows > 0 && cols > 0 ? `${rows}×${cols}` : "";
			for (const cell of cells) {
				cell.classList.toggle("is-active", rows > 0 && cols > 0 && Number(cell.dataset.row) <= rows && Number(cell.dataset.col) <= cols);
			}
		};
		resetGridHighlight = () => highlight(0, 0);
		for (let r = 1; r <= 6; r++) {
			for (let c = 1; c <= 8; c++) {
				const cell = document.createElement("div");
				cell.className = "table-grid-cell";
				cell.dataset.row = String(r);
				cell.dataset.col = String(c);
				cell.addEventListener("mouseenter", () => highlight(r, c));
				cell.addEventListener("click", () => {
					closeGridPopover();
					insertNewTable(r, c);
				});
				cells.push(cell);
				el.tableGridMatrix.append(cell);
			}
		}
		el.tableGridMatrix.addEventListener("mouseleave", () => highlight(0, 0));
		highlight(0, 0);
		el.tableGridCustom.addEventListener("click", async () => {
			closeGridPopover();
			if (!await prepareTableCommand(false) || !pageCan("insert")) return;
			openTableDialog("insert");
		});
		document.addEventListener("pointerdown", event => {
			if (!el.tableGridPopover.matches(":popover-open")) return;
			if (!el.tableGridPopover.contains(event.target) && !el.insertTableButton.contains(event.target)) closeGridPopover();
		}, true);
		window.addEventListener("resize", closeGridPopover);
		window.addEventListener("blur", closeGridPopover);
		el.editorTools?.addEventListener("scroll", closeGridPopover);
		document.addEventListener("keydown", event => {
			if (event.key === "Escape" && el.tableGridPopover.matches(":popover-open")) {
				event.preventDefault();
				event.stopPropagation();
				closeGridPopover();
			}
		}, true);
	}

	function bindEvents() {
		initGridPopover();
		el.insertTableButton.addEventListener("click", async () => {
			if (el.tableGridPopover.matches(":popover-open")) {
				closeGridPopover();
				return;
			}
			if (!await prepareTableCommand(false) || !pageCan("insert")) return;
			toggleGridPopover();
		});
		el.tableRowCol.addEventListener("change", async () => {
			const action = el.tableRowCol.value;
			el.tableRowCol.value = "";
			if (!action) return;
			const ready = await prepareTableCommand(true);
			if (!ready) return;
			const item = ready.item;
			const r = currentRange(item);
			const t = item.table;
			if (action === "row-above") runAction(item, "insertRow", { row: r.startRow }, { startRow: r.startRow, startCol: 0, endRow: r.startRow, endCol: t.cols - 1 });
			else if (action === "row-below") runAction(item, "insertRow", { row: r.endRow + 1 }, { startRow: r.endRow + 1, startCol: 0, endRow: r.endRow + 1, endCol: t.cols - 1 });
			else if (action === "col-left") runAction(item, "insertCol", { col: r.startCol, width: 0 }, { startRow: 0, startCol: r.startCol, endRow: t.rows - 1, endCol: r.startCol });
			else if (action === "col-right") runAction(item, "insertCol", { col: r.endCol + 1, width: 0 }, { startRow: 0, startCol: r.endCol + 1, endRow: t.rows - 1, endCol: r.endCol + 1 });
			else if (action === "del-row") {
				if ((r.endRow - r.startRow + 1) < t.rows) runAction(item, "deleteRows", { startRow: r.startRow, endRow: r.endRow });
			} else if (action === "del-col") {
				if ((r.endCol - r.startCol + 1) < t.cols) runAction(item, "deleteCols", { startCol: r.startCol, endCol: r.endCol });
			} else if (action === "del-table") runAction(item, "deleteTable", {});
			else if (action === "dist-rows") runAction(item, "distributeRows", {});
			else if (action === "dist-cols") runAction(item, "distributeCols", {});
		});
		el.tableMergeButton.addEventListener("click", async () => {
			if (el.tableMergeButton.disabled) return;
			const mode = el.tableMergeButton.dataset.mode;
			const ready = await prepareTableCommand(true);
			if (!ready) return;
			const item = ready.item;
			const r = currentRange(item);
			if (mode === "split") runAction(item, "split", { row: r.startRow, col: r.startCol }, r);
			else runAction(item, "merge", { range: r }, r);
		});
		el.tableBorder.addEventListener("change", async () => {
			const value = el.tableBorder.value;
			el.tableBorder.value = "";
			if (!value) return;
			const ready = await prepareTableCommand(true);
			if (!ready) return;
			if (value === "custom") {
				openBorderDialog();
				return;
			}
			const st = tabState(ready.tab);
			const item = ready.item;
			const style = currentCellStyle(item);
			const fallbackBorder = item.table.style.border || { style: "solid", width: 0.352778, color: "#8b9aa2" };
			const fallbackWidth = style?.borderWidth || fallbackBorder.width || 0.352778;
			const width = el.shapeWidth.value !== "" && el.shapeWidth.checkValidity() && Number(el.shapeWidth.value) > 0
				? pointsMillimeters(Number(el.shapeWidth.value), fallbackWidth)
				: fallbackWidth;
			const color = el.shapeStrokeColor.dataset.mixed
				? (style?.borderColor || fallbackBorder.color || "#8b9aa2")
				: (el.shapeStrokeColor.value || fallbackBorder.color || "#8b9aa2");
			if (["solid", "dashed", "dotted"].includes(value)) {
				st.borderStyle = value;
				styleCells(item, { borderScope: "all", borderStyle: value, borderWidth: Math.max(0.035, width), borderColor: color });
			} else if (value === "none") {
				styleCells(item, { borderScope: "none", borderStyle: "none" });
			} else {
				styleCells(item, { borderScope: value, borderStyle: st.borderStyle || "solid", borderWidth: Math.max(0.035, width), borderColor: color });
			}
		});
		el.tableBorderStyle.addEventListener("change", syncBorderPenControls);
		el.tableBorderPreview.addEventListener("click", event => {
			const edge = event.target.closest(".table-border-edge");
			if (edge?.dataset.side) toggleBorderSide(edge.dataset.side);
		});
		for (const button of el.tableBorderForm.querySelectorAll("[data-border-side]")) {
			button.addEventListener("click", () => toggleBorderSide(button.dataset.borderSide));
		}
		for (const button of el.tableBorderForm.querySelectorAll("[data-border-preset]")) {
			button.addEventListener("click", () => applyBorderPresetInDialog(button.dataset.borderPreset));
		}
		el.tableBorderCancel.addEventListener("click", () => {
			if (!tabState().submitting) el.tableBorderPanel.close();
		});
		el.tableBorderPanel.addEventListener("cancel", event => {
			if (tabState().submitting) event.preventDefault();
		});
		el.tableBorderPanel.addEventListener("close", () => clearBorderDialogState(getDocumentTab()));
		el.tableBorderForm.addEventListener("submit", async event => {
			event.preventDefault();
			const owner = getDocumentTab();
			const st = tabState(owner);
			if (st.submitting || !owner.state.editing || document.body.hasAttribute("data-busy")) return;
			const draft = st.borderDraft;
			const target = st.borderTarget;
			if (!draft || !target || target.tab !== owner || target.openSeq !== owner.state.openSeq) {
				clearBorderDialogState(owner);
				getDocumentDialogs().closeFor(owner, el.tableBorderPanel);
				return;
			}
			const item = getCanvasEditor().pageItem(target.pageIndex, target.tableID);
			if (!item?.table) {
				clearBorderDialogState(owner);
				getDocumentDialogs().closeFor(owner, el.tableBorderPanel);
				return;
			}
			const borders = {};
			for (const side of BORDER_SIDE_KEYS) {
				if (!draft.dirty[side] || !draft.available[side]) continue;
				const spec = draft.sides[side];
				borders[side] = spec.style === "none"
					? { style: "none" }
					: { style: spec.style, width: Math.max(0.035, spec.width), color: spec.color };
			}
			if (!Object.keys(borders).length) {
				clearBorderDialogState(owner);
				getDocumentDialogs().closeFor(owner, el.tableBorderPanel);
				if (isForegroundDocument(owner) && !getCanvasEditor().input && !formDialogOpen()) getCanvasEditor().focus();
				return;
			}
			st.submitting = true;
			try {
				if (await styleCells(item, { borders }, target.range)) {
					clearBorderDialogState(owner);
					getDocumentDialogs().closeFor(owner, el.tableBorderPanel);
					if (isForegroundDocument(owner) && !getCanvasEditor().input) getCanvasEditor().focus();
				}
			} finally {
				st.submitting = false;
			}
		});
		el.tableAlign.addEventListener("change", async () => {
			const valign = el.tableAlign.value;
			el.tableAlign.value = "";
			if (!valign) return;
			const ready = await prepareTableCommand(true);
			if (!ready) return;
			styleCells(ready.item, { valign });
		});
		el.tableSettingsButton.addEventListener("click", async () => {
			const ready = await prepareTableCommand(true);
			if (ready) openTableDialog("settings");
		});
		el.tableCancel.addEventListener("click", () => {
			if (!tabState().submitting) el.tablePanel.close();
		});
		el.tablePanel.addEventListener("cancel", event => {
			if (tabState().submitting) event.preventDefault();
		});
		el.tablePanel.addEventListener("close", () => clearTableDialogState(getDocumentTab()));
		el.tableForm.addEventListener("submit", async event => {
			event.preventDefault();
			const owner = getDocumentTab();
			const st = tabState(owner);
			if (st.submitting || !owner.state.editing || document.body.hasAttribute("data-busy") || !el.tableForm.reportValidity()) return;
			const target = st.tableTarget;
			if (!target || target.tab !== owner || target.openSeq !== owner.state.openSeq) {
				clearTableDialogState(owner);
				getDocumentDialogs().closeFor(owner, el.tablePanel);
				return;
			}
			const rows = Number(el.tableRowsInput.value);
			const cols = Number(el.tableColsInput.value);
			const heightMode = el.tableHeightMode.value;
			const padV = Number(el.tablePadV.value);
			const padH = Number(el.tablePadH.value);
			const header = el.tableHeaderCheck.checked;
			const preset = el.tablePresetSelect.value;
			const panelMode = st.panelMode;
			const initialPreset = st.initialPreset;
			const initialHeader = st.initialHeader;
			st.submitting = true;
			try {
				let ok = false;
				if (panelMode === "insert") {
					ok = await insertNewTable(rows, cols, { preset, header, heightMode, padV, padH, fromDialog: true });
				} else {
					const item = getCanvasEditor().pageItem(target.pageIndex, target.tableID);
					if (!item?.table) {
						clearTableDialogState(owner);
						getDocumentDialogs().closeFor(owner, el.tablePanel);
						return;
					}
					const payload = {
						rows,
						cols,
						autoHeight: heightMode === "auto",
						padV,
						padH,
						preset: preset !== initialPreset ? preset : "",
					};
					if (preset !== initialPreset || header !== initialHeader) payload.header = header;
					ok = await runAction(item, "settings", payload);
				}
				if (ok) {
					clearTableDialogState(owner);
					getDocumentDialogs().closeFor(owner, el.tablePanel);
					if (isForegroundDocument(owner) && !getCanvasEditor().input) getCanvasEditor().focus();
				}
			} finally {
				st.submitting = false;
			}
		});
	}

	function handleShapeStyle(target, overrideValue = undefined) {
		const item = activeItem();
		if (!item) return null;
		const st = tabState();
		const style = currentCellStyle(item);
		const fallbackBorder = item.table.style.border || { style: "solid", width: 0.352778, color: "#8b9aa2" };
		const fallbackWidth = style?.borderWidth || fallbackBorder.width || 0.352778;
		const activeStyle = style?.borderStyle && style.borderStyle !== "none" ? style.borderStyle : st.borderStyle || "solid";
		const strokeColor = el.shapeStrokeColor.dataset.mixed
			? (style?.borderColor || fallbackBorder.color || "#8b9aa2")
			: (el.shapeStrokeColor.value || fallbackBorder.color || "#8b9aa2");
		if (target === el.shapeFill) {
			if (style?.cellBackground) st.tableFillColor = style.cellBackground;
			const fallbackFill = st.tableFillColor || "#dfefeb";
			const next = style?.cellHasBackground === true ? "" : (el.shapeFillColor.dataset.mixed ? fallbackFill : el.shapeFillColor.value || fallbackFill);
			return styleCells(item, { background: next });
		}
		if (target === el.shapeFillColor) {
			const fillColor = overrideValue ?? el.shapeFillColor.value;
			if (fillColor) st.tableFillColor = fillColor;
			return styleCells(item, { background: fillColor });
		}
		if (target === el.shapeStroke) {
			const on = style?.borderVisible !== true;
			const width = el.shapeWidth.value !== "" && el.shapeWidth.checkValidity() && Number(el.shapeWidth.value) > 0
				? inputMillimeters(el.shapeWidth, fallbackWidth)
				: fallbackWidth;
			return styleCells(item, on
				? { borderScope: "all", borderStyle: activeStyle, borderWidth: Math.max(0.035, width), borderColor: strokeColor }
				: { borderScope: "none", borderStyle: "none" });
		}
		if (target === el.shapeWidth) {
			if (overrideValue !== undefined) el.shapeWidth.value = overrideValue;
			if (!el.shapeWidth.checkValidity() || Number(el.shapeWidth.value) <= 0) {
				syncToolbar(item, true);
				return Promise.resolve(false);
			}
			const width = inputMillimeters(el.shapeWidth, fallbackWidth);
			return styleCells(item, { borderScope: "all", borderStyle: activeStyle, borderWidth: Math.max(0.035, width), borderColor: strokeColor });
		}
		if (target === el.shapeStrokeColor) {
			const width = el.shapeWidth.value !== "" && el.shapeWidth.checkValidity() && Number(el.shapeWidth.value) > 0
				? inputMillimeters(el.shapeWidth, fallbackWidth)
				: fallbackWidth;
			return styleCells(item, { borderScope: "all", borderStyle: activeStyle, borderWidth: Math.max(0.035, width), borderColor: overrideValue ?? el.shapeStrokeColor.value });
		}
		return null;
	}

	function selectCellAtPoint(item, point) {
		const cell = cellAtPoint(item, point);
		if (!cell) return false;
		const coord = { row: cell.row, col: cell.col };
		setCellSelection(item, { startRow: cell.row, startCol: cell.col, endRow: cell.row + cell.rowSpan - 1, endCol: cell.col + cell.colSpan - 1 }, "cells", coord, coord);
		return true;
	}

	function editCellAtPoint(item, point) {
		if (!item?.table) return false;
		const cell = cellAtPoint(item, point);
		if (cell) return editCell(item, cell.row, cell.col);
		const r = currentRange(item);
		return r ? editCell(item, r.startRow, r.startCol) : false;
	}

	bindEvents();

	return {
		activeItem,
		isCellMode,
		selectionSignature,
		currentCellStyle,
		syncToolbar,
		syncOverlay,
		closeGridPopover,
		cancelDrag,
		syncTabOpenSeq,
		selectCellAtPoint,
		editCellAtPoint,
		runAction,
		formatCells,
		handlePointerDown,
		handleKeyDown,
		handleTextTab,
		handleCopy,
		handlePaste,
		handleShapeStyle,
		isDialogOpen: () => el.tablePanel.open || el.tableBorderPanel.open || el.tableGridPopover.matches(":popover-open"),
	};
}
