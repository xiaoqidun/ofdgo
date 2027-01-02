import { randomID } from "./ofdgo_util.js";

export const SVG_NAMESPACE = "http://www.w3.org/2000/svg";

export const PX_PER_MM = 96 / 25.4;
const FORMAT_KEYS = ["font", "size", "color", "bold", "italic", "underline", "strikeout", "shadow", "background"];
const RICH_CLIPBOARD = "application/x-ofdgo-rich-text";
const VIRTUAL_EDIT_THRESHOLD = 200;
const INDEX_CHUNK_THRESHOLD = 500;
const INDEX_CHUNK_BUDGET_MS = 4;
const HOVER_CONTOUR_DEBOUNCE_MS = 50;
const ALIGNMENT_TARGET_LIMIT = 300;
const RICH_HISTORY_LIMIT = 200;
const RICH_HISTORY_MERGE_MS = 300;
const DRAG_PROXY_MAX_MEMBERS = 64;
const DRAG_PROXY_MAX_CLONE_NODES = 600;
const SUPPORTS_INTER_CHARACTER = typeof CSS !== "undefined" && typeof CSS.supports === "function" && CSS.supports("text-justify", "inter-character");
const graphemes = new Intl.Segmenter(undefined, { granularity: "grapheme" });
let textMeasureContext = null;

function invertAffine6(m) {
	const [a, b, c, d, e, f] = m;
	const det = a * d - b * c;
	if (!Number.isFinite(det) || Math.abs(det) <= 1e-12) return null;
	const inv = 1 / det;
	return [
		d * inv,
		-b * inv,
		-c * inv,
		a * inv,
		(c * f - d * e) * inv,
		(b * e - a * f) * inv,
	];
}

function mulAffine6(m1, m2) {
	return [
		m1[0] * m2[0] + m1[2] * m2[1],
		m1[1] * m2[0] + m1[3] * m2[1],
		m1[0] * m2[2] + m1[2] * m2[3],
		m1[1] * m2[2] + m1[3] * m2[3],
		m1[0] * m2[4] + m1[2] * m2[5] + m1[4],
		m1[1] * m2[4] + m1[3] * m2[5] + m1[5],
	];
}

function composeFrameScaleTransform(base, baseInv, tx, ty, sx, sy) {
	const shifted = [base[0] * sx, base[1] * sx, base[2] * sy, base[3] * sy, base[0] * tx + base[2] * ty + base[4], base[1] * tx + base[3] * ty + base[5]];
	return mulAffine6(shifted, baseInv);
}

function getSurfaceArtworkMap(surface) {
	const svg = surface?.querySelector(":scope > .ofd-svg") || null;
	if (svg && svg._artworkMap) return svg._artworkMap;
	const artwork = new Map();
	const root = svg || surface;
	if (root) {
		const artworkNodes = root.querySelectorAll("[data-ofd-object], [data-ofd-child]");
		for (let i = 0; i < artworkNodes.length; i++) {
			const node = artworkNodes[i];
			const key = node.getAttribute("data-ofd-object") || node.getAttribute("data-ofd-child");
			if (key) artwork.set(key, { node, order: i });
		}
		if (svg) svg._artworkMap = artwork;
	}
	return artwork;
}

function countSubtreeNodesBounded(root, limit) {
	if (!root) return 0;
	let count = 1;
	if (count > limit) return count;
	const stack = [root];
	while (stack.length) {
		const cur = stack.pop();
		for (let child = cur.firstElementChild; child; child = child.nextElementSibling) {
			count++;
			if (count > limit) return count;
			if (child.firstElementChild) stack.push(child);
		}
	}
	return count;
}

function sameRichLayout(a, b) {
	if (a === b) return true;
	if (!a || !b) return false;
	return Boolean(a.wrap) === Boolean(b.wrap)
		&& (a.align || "left") === (b.align || "left")
		&& (a.lineHeight || 0) === (b.lineHeight || 0)
		&& (a.letterSpacing || 0) === (b.letterSpacing || 0)
		&& (a.wordSpacing || 0) === (b.wordSpacing || 0)
		&& (a.leftIndent || 0) === (b.leftIndent || 0)
		&& (a.rightIndent || 0) === (b.rightIndent || 0)
		&& (a.firstLineIndent || 0) === (b.firstLineIndent || 0)
		&& Boolean(a.autoBidi) === Boolean(b.autoBidi)
		&& Boolean(a.autoSpace) === Boolean(b.autoSpace)
		&& Boolean(a.compressPunct) === Boolean(b.compressPunct)
		&& Boolean(a.syntheticBoldAdvance) === Boolean(b.syntheticBoldAdvance);
}

function sameRichParagraphs(a, b) {
	if (a === b) return true;
	const lenA = a?.length || 0, lenB = b?.length || 0;
	if (lenA !== lenB) return false;
	for (let i = 0; i < lenA; i++) {
		const pa = a[i], pb = b[i];
		if (pa === pb) continue;
		if (!pa || !pb) return false;
		if ((pa.align || "") !== (pb.align || "")
			|| (pa.lineHeight ?? 0) !== (pb.lineHeight ?? 0)
			|| (pa.letterSpacing ?? 0) !== (pb.letterSpacing ?? 0)
			|| (pa.leftIndent ?? 0) !== (pb.leftIndent ?? 0)
			|| (pa.rightIndent ?? 0) !== (pb.rightIndent ?? 0)
			|| (pa.firstLineIndent ?? 0) !== (pb.firstLineIndent ?? 0)) return false;
	}
	return true;
}

function sameRichRuns(a, b) {
	if (a === b) return true;
	const lenA = a?.length || 0, lenB = b?.length || 0;
	if (lenA !== lenB) return false;
	for (let i = 0; i < lenA; i++) {
		const ra = a[i], rb = b[i];
		if (ra.text !== rb.text) return false;
		for (let k = 0; k < FORMAT_KEYS.length; k++) {
			const key = FORMAT_KEYS[k];
			if (ra.format[key] !== rb.format[key]) return false;
		}
	}
	return true;
}

function mergeSequentialTextChange(prev, next) {
	if (!prev || !next) return false;
	if (!prev.before.length && !next.before.length && prev.after.length === 1 && next.after.length === 1) {
		const pa = prev.after[0], na = next.after[0];
		if (next.start === prev.start + pa.text.length && FORMAT_KEYS.every(key => pa.format[key] === na.format[key])) {
			pa.text += na.text;
			return true;
		}
	}
	if (!prev.after.length && !next.after.length && prev.before.length === 1 && next.before.length === 1) {
		const pb = prev.before[0], nb = next.before[0];
		if (FORMAT_KEYS.every(key => pb.format[key] === nb.format[key])) {
			if (next.start + nb.text.length === prev.start) {
				prev.start = next.start;
				pb.text = nb.text + pb.text;
				return true;
			}
			if (next.start === prev.start) {
				pb.text += nb.text;
				return true;
			}
		}
	}
	return false;
}

function getContourKey(item) {
	if (!item?.needContour) return "";
	if (item._contourKey !== undefined) return item._contourKey;
	const single = Boolean(item.shape || item.oriented || !item.contours?.length);
	const shape = item.shape || item.oriented?.kind || "";
	const tag = shape === "line" ? "line" : shape === "ellipse" ? "ellipse" : shape === "rectangle" ? "rect" : "path";
	return item._contourKey = `${item.framed ? "f:" : ""}${single ? `s:${tag}:${shape ? "" : item.outline || ""}` : `m:${item.contours.map(path => path.path).join("\0")}`}`;
}

function isFixedTextWidth(item) {
	return Boolean(item?.type === "TextObject" && (item.wrap || item.richText && !item.richText.autoWidth));
}

function richTextUniformAlign(model, text) {
	const first = model.paragraphs?.[0]?.align || model.layout?.align || "left";
	if (first !== "center" && first !== "right") return "left";
	if (!model.paragraphs?.length) return first;
	const count = text.split("\n").length;
	for (let i = 1; i < count; i++) {
		if ((model.paragraphs[i]?.align || model.layout?.align || "left") !== first) return "left";
	}
	return first;
}

export class RichTextSession {
	constructor(editor, model, faces = new Map(), imports = [], resources = new Map()) {
		this.editor = editor;
		this.editing = editor.input;
		this.destroyed = false;
		this.model = structuredClone(model);
		this.model.runs = normalizeRuns(model.runs);
		this.initialModel = structuredClone(this.model);
		this.initialTextLength = this.text.length;
		this.version = 0;
		this.initialVersion = 0;
		this.changedVersion = 0;
		this.changedValue = false;
		this.lastRecordTime = 0;
		this.recordedParagraphs = this.model.paragraphs;
		this.recordedLayout = this.model.layout;
		this.recordedAutoWidth = Boolean(this.model.autoWidth);
		this.initialAutoWidth = Boolean(this.model.autoWidth && !this.model.layout.wrap);
		this.faces = faces;
		for (const face of faces.values()) document.fonts.add(face);
		this.imports = new Map(imports.map(font => [font.key, font.data]));
		this.resources = resources;
		this.choices = new Map();
		if (this.editing.item.fontChoice && imports.length === 1) this.choices.set(imports[0].key, this.editing.item.fontChoice);
		this.typing = { ...(model.runs[0]?.format || richTextModel(this.editing.item).runs[0].format) };
		this.caret = [0, 0];
		this.entries = [{ typing: { ...this.typing }, caret: [...this.caret], version: 0 }];
		this.index = 0;
		this.distributeCache = new Map();
		this.pendingDistribute = new Map();
		this.distributeFrame = 0;
		this.selectionListener = () => {
			if (this.destroyed || editor.input !== this.editing || this.rendering || this.editing.composing || this.editing.saving) return;
			const caret = editTextSelection(this.editing.input);
			if (!caret) return;
			if (caret.join() !== this.caret.join()) {
				this.caret = caret;
				this.typing = { ...this.formatAt(Math.min(...caret)) };
			}
			editor.options.onTextChange();
		};
		document.addEventListener("selectionchange", this.selectionListener);
	}

	get text() { return this.model.runs.map(run => run.text).join(""); }
	markSaved() {
		this.initialModel = structuredClone(this.model);
		this.initialTextLength = this.text.length;
		this.initialVersion = this.entries[this.index]?.version ?? this.version;
		this.changedVersion = -1;
	}
	get changed() {
		const currentVersion = this.entries[this.index]?.version ?? this.version;
		if (currentVersion === this.initialVersion) return false;
		if (this.changedVersion === currentVersion) return this.changedValue;
		this.changedVersion = currentVersion;
		if (this.text.length !== this.initialTextLength) return this.changedValue = true;
		return this.changedValue = !sameRichRuns(this.model.runs, this.initialModel.runs)
			|| !sameRichLayout(this.model.layout, this.initialModel.layout)
			|| Boolean(this.model.autoWidth) !== Boolean(this.initialModel.autoWidth)
			|| !sameRichParagraphs(this.model.paragraphs, this.initialModel.paragraphs);
	}
	get fonts() { return [...this.imports].filter(([key]) => this.model.runs.some(run => run.format.font === key)).map(([key, data]) => ({ key, data })); }
	selection() {
		const caret = editTextSelection(this.editing.input);
		if (caret) this.caret = caret;
		return graphemeRange(this.text, ...[...this.caret].sort((a, b) => a - b));
	}
	formatAt(position) {
		const text = this.text;
		const target = position > 0 && text[position - 1] === "\n" && position < text.length ? position + 1 : position;
		let offset = 0;
		for (const run of this.model.runs) {
			offset += run.text.length;
			if (target <= offset) return run.format;
		}
		return this.model.runs.at(-1)?.format || this.typing;
	}
	state() {
		const [start, end] = this.selection();
		if (start === end) return { ...this.typing };
		const runs = sliceRuns(this.model.runs, start, end);
		return Object.fromEntries(FORMAT_KEYS.map(key => [key, runs.every(run => run.format[key] === runs[0]?.format[key]) ? runs[0]?.format[key] : undefined]));
	}
	selectedRuns() {
		const [start, end] = this.selection();
		return start === end ? [{ text: "", format: { ...this.typing } }] : sliceRuns(this.model.runs, start, end);
	}
	remember() {
		this.selection();
		this.entries[this.index].caret = [...this.caret];
	}
	record(before, mergeable = false) {
		const change = textChange(before, this.model.runs);
		const entry = { change, typing: { ...this.typing }, caret: [...this.caret] }, old = this.entries[this.index];
		const paragraphsChanged = !sameRichParagraphs(this.recordedParagraphs, this.model.paragraphs);
		const layoutChanged = !sameRichLayout(this.recordedLayout, this.model.layout);
		const autoWidthChanged = this.recordedAutoWidth !== Boolean(this.model.autoWidth);
		if (layoutChanged) entry.layout = { before: this.recordedLayout, after: this.model.layout };
		this.recordedLayout = this.model.layout;
		if (autoWidthChanged) entry.autoWidth = { before: this.recordedAutoWidth, after: Boolean(this.model.autoWidth) };
		this.recordedAutoWidth = Boolean(this.model.autoWidth);
		if (paragraphsChanged) entry.paragraphs = { before: this.recordedParagraphs, after: this.model.paragraphs };
		this.recordedParagraphs = this.model.paragraphs;
		const changed = change.before.length || change.after.length;
		const typingChanged = FORMAT_KEYS.some(key => entry.typing[key] !== old.typing[key]);
		if (!changed && !paragraphsChanged && !layoutChanged && !autoWidthChanged && !typingChanged) return;
		const now = performance.now();
		if (mergeable && changed && !paragraphsChanged && !layoutChanged && !autoWidthChanged && !typingChanged
			&& this.index === this.entries.length - 1 && this.index > 0
			&& now - this.lastRecordTime <= RICH_HISTORY_MERGE_MS
			&& old.change && !old.paragraphs && !old.layout && !old.autoWidth
			&& mergeSequentialTextChange(old.change, change)) {
			old.caret = entry.caret;
			old.version = ++this.version;
			this.lastRecordTime = now;
			this.preview();
			return;
		}
		if (!changed) entry.change = null;
		entry.version = changed || paragraphsChanged || layoutChanged || autoWidthChanged ? ++this.version : (old.version ?? 0);
		this.entries.splice(++this.index, Infinity, entry);
		if (this.entries.length > RICH_HISTORY_LIMIT + 1) {
			const overflow = this.entries.length - (RICH_HISTORY_LIMIT + 1);
			this.entries.splice(0, overflow);
			this.index = Math.max(0, this.index - overflow);
			const base = this.entries[0];
			if (base) {
				base.change = null;
				delete base.paragraphs;
				delete base.layout;
				delete base.autoWidth;
			}
		}
		this.lastRecordTime = mergeable && changed && !paragraphsChanged && !layoutChanged && !autoWidthChanged ? now : 0;
		if (changed || paragraphsChanged || layoutChanged || autoWidthChanged) this.preview();
	}
	undo(direction) {
		if (this.destroyed || this.editing.composing || this.editing.saving) return;
		const entry = this.entries[this.index + direction];
		if (!entry) return;
		const change = (direction < 0 ? this.entries[this.index] : entry).change;
		if (change) {
			const removed = direction < 0 ? change.after : change.before, added = direction < 0 ? change.before : change.after;
			const end = change.start + removed.reduce((length, run) => length + run.text.length, 0);
			this.model.runs = normalizeRuns([...sliceRuns(this.model.runs, 0, change.start), ...added, ...sliceRuns(this.model.runs, end, this.text.length)]);
		}
		const paragraphs = (direction < 0 ? this.entries[this.index] : entry).paragraphs;
		if (paragraphs) this.model.paragraphs = direction < 0 ? paragraphs.before : paragraphs.after;
		const layout = (direction < 0 ? this.entries[this.index] : entry).layout;
		if (layout) this.model.layout = direction < 0 ? layout.before : layout.after;
		const autoWidth = (direction < 0 ? this.entries[this.index] : entry).autoWidth;
		if (autoWidth) this.model.autoWidth = direction < 0 ? autoWidth.before : autoWidth.after;
		this.recordedLayout = this.model.layout;
		this.recordedAutoWidth = Boolean(this.model.autoWidth);
		this.recordedParagraphs = this.model.paragraphs;
		this.index += direction;
		this.typing = { ...entry.typing };
		this.caret = [...entry.caret];
		this.render();
		this.editor.options.onTextChange();
		this.preview();
	}
	preview() {
		if (this.destroyed || !this.editor.options.onPreviewRichText) return;
		clearTimeout(this.previewTimer);
		const sequence = this.previewSequence = (this.previewSequence || 0) + 1;
		this.previewTimer = setTimeout(async () => {
			const editing = this.editing;
			if (this.destroyed || this.editor.input !== editing || editing.composing || editing.saving) return;
			const current = () => !this.destroyed && this.editor.input === editing && this.previewSequence === sequence && !editing.composing && !editing.saving;
			if (!this.model.runs.length) { this.editor.setTextError(null); return; }
			try {
				await this.editor.options.onPreviewRichText(editing.item, this.model, editing.frame.width, this.fonts);
				if (!current()) return;
				this.editor.setTextError(null);
			} catch (error) {
				if (!current()) return;
				this.editor.setTextError(error);
			}
		}, 300);
	}
	apply(values) {
		if (this.destroyed || this.editing.composing || this.editing.saving) return;
		this.remember();
		const [start, end] = this.selection();
		const before = this.model.runs;
		const apply = format => typeof values === "function" ? values(format) : { ...format, ...values };
		this.caret = this.caret[0] > this.caret[1] ? [end, start] : [start, end];
		if (start !== end) this.model.runs = normalizeRuns([
			...sliceRuns(this.model.runs, 0, start),
			...sliceRuns(this.model.runs, start, end).map(run => ({ ...run, format: apply(run.format) })),
			...sliceRuns(this.model.runs, end, this.text.length),
		]);
		this.typing = apply(this.typing);
		this.record(before);
		this.render();
		this.editor.options.onTextChange();
	}
	applyToFont(targetFont, values) {
		if (this.destroyed || this.editing.composing || this.editing.saving) return;
		this.remember();
		const before = this.model.runs;
		const apply = format => format.font === targetFont ? (typeof values === "function" ? values(format) : { ...format, ...values }) : format;
		this.model.runs = normalizeRuns(this.model.runs.map(run => ({ ...run, format: apply(run.format) })));
		this.typing = apply(this.typing);
		this.record(before);
		this.render();
		this.editor.options.onTextChange();
	}
	align(value) {
		this.paragraph({ align: value });
	}
	paragraph(values) {
		if (this.destroyed || this.editing.composing || this.editing.saving) return;
		this.remember();
		const [start, end] = this.selection(), [first, last] = paragraphRange(this.text, start, end);
		const { wrap, ...patch } = values;
		if (wrap !== undefined) {
			this.model.layout = { ...this.model.layout, wrap };
			this.model.autoWidth = !wrap;
		}
		if (Object.keys(patch).length) this.model.paragraphs = this.text.split("\n").map((_, i) => ({ align: "", ...this.model.paragraphs?.[i], ...(i >= first && i <= last ? patch : {}) }));
		this.record(this.model.runs);
		this.render();
		this.editor.options.onTextChange();
	}
	brushSnapshot() {
		const text = this.text;
		const [start, end] = this.selection();
		const format = start !== end
			? { ...(sliceRuns(this.model.runs, start, end)[0]?.format || this.typing) }
			: { ...this.formatAt(start) };
		const [firstPara, lastPara] = paragraphRange(text, start, end);
		const lines = text.split("\n");
		let paraStart = 0;
		for (let i = 0; i < firstPara; i++) paraStart += lines[i].length + 1;
		let paraEnd = paraStart;
		for (let i = firstPara; i <= lastPara; i++) paraEnd += lines[i].length + (i < lastPara ? 1 : 0);
		const charOnly = start !== end && (start > paraStart || end < paraEnd);
		const layout = richTextLayout(this.model, start, end);
		return {
			format,
			layout: {
				wrap: Boolean(layout.wrap),
				align: layout.align || this.model.layout.align || "left",
				lineHeight: layout.lineHeight ?? this.model.layout.lineHeight ?? 0,
				letterSpacing: layout.letterSpacing ?? this.model.layout.letterSpacing ?? 0,
				leftIndent: layout.leftIndent ?? this.model.layout.leftIndent ?? 0,
				rightIndent: layout.rightIndent ?? this.model.layout.rightIndent ?? 0,
				firstLineIndent: layout.firstLineIndent ?? this.model.layout.firstLineIndent ?? 0,
			},
			charOnly,
			fontData: this.imports.get(format.font) || null,
			fontFace: this.faces.get(format.font) || null,
		};
	}
	applyBrush(textInfo, face = null, fontData = null) {
		if (this.destroyed || this.editing.composing || this.editing.saving || !textInfo) return false;
		if (textInfo.font && face && !this.faces.has(textInfo.font)) {
			document.fonts.add(face);
			this.faces.set(textInfo.font, face);
		}
		if (textInfo.font && fontData && !this.imports.has(textInfo.font)) {
			this.imports.set(textInfo.font, fontData);
		}
		this.remember();
		const text = this.text;
		let [start, end] = this.selection();
		const before = this.model.runs;
		const patch = {
			...(textInfo.font ? { font: textInfo.font } : {}),
			...(textInfo.size > 0 ? { size: textInfo.size } : {}),
			...(textInfo.color ? { color: textInfo.color } : {}),
			bold: Boolean(textInfo.bold),
			italic: Boolean(textInfo.italic),
			underline: Boolean(textInfo.underline),
			strikeout: Boolean(textInfo.strikeout),
			shadow: Boolean(textInfo.shadow),
			background: textInfo.background || "",
		};
		let applyParagraph = false;
		if (start === end && text.length > 0) {
			if (!textInfo.charOnly && textInfo.hasLayout) {
				const [paraIdx] = paragraphRange(text, start, end);
				const lines = text.split("\n");
				let offset = 0;
				for (let i = 0; i < paraIdx; i++) offset += lines[i].length + 1;
				start = offset;
				end = offset + lines[paraIdx].length;
				applyParagraph = true;
			} else if (typeof Intl?.Segmenter === "function") {
				const wordSeg = new Intl.Segmenter(undefined, { granularity: "word" });
				for (const part of wordSeg.segment(text)) {
					const partEnd = part.index + part.segment.length;
					if (start >= part.index && start <= partEnd && part.isWordLike) {
						start = part.index;
						end = partEnd;
						break;
					}
				}
			}
		} else if (start !== end && !textInfo.charOnly && textInfo.hasLayout) {
			const [firstPara, lastPara] = paragraphRange(text, start, end);
			const lines = text.split("\n");
			let paraStart = 0;
			for (let i = 0; i < firstPara; i++) paraStart += lines[i].length + 1;
			let paraEnd = paraStart;
			for (let i = firstPara; i <= lastPara; i++) paraEnd += lines[i].length + (i < lastPara ? 1 : 0);
			if (start <= paraStart && end >= paraEnd) applyParagraph = true;
		}
		if (start !== end) {
			this.model.runs = normalizeRuns([
				...sliceRuns(this.model.runs, 0, start),
				...sliceRuns(this.model.runs, start, end).map(run => ({ ...run, format: { ...run.format, ...patch } })),
				...sliceRuns(this.model.runs, end, text.length),
			]);
			this.caret = [start, end];
		}
		this.typing = { ...this.typing, ...patch };
		if (applyParagraph && textInfo.hasLayout) {
			const [first, last] = paragraphRange(text, start, end);
			const paraPatch = {
				align: textInfo.align || "left",
				lineHeight: textInfo.lineHeight || 0,
				letterSpacing: textInfo.letterSpacing || 0,
				leftIndent: textInfo.leftIndent || 0,
				rightIndent: textInfo.rightIndent || 0,
				firstLineIndent: textInfo.firstLineIndent || 0,
			};
			if (!this.editing.item.tableCell && typeof textInfo.wrap === "boolean") {
				this.model.layout = { ...this.model.layout, wrap: textInfo.wrap };
				this.model.autoWidth = !textInfo.wrap;
			}
			this.model.paragraphs = text.split("\n").map((_, i) => ({ align: "", ...this.model.paragraphs?.[i], ...(i >= first && i <= last ? paraPatch : {}) }));
		}
		this.record(before);
		this.render();
		this.editor.options.onTextChange();
		return true;
	}
	replace(runs, paragraphs, range) {
		if (this.destroyed) return;
		this.remember();
		const [start, end] = range || this.selection();
		const before = this.model.runs;
		replaceParagraphs(this.model, this.text, start, end, runs.map(run => run.text).join(""), paragraphs);
		this.model.runs = normalizeRuns([...sliceRuns(this.model.runs, 0, start), ...runs, ...sliceRuns(this.model.runs, end, this.text.length)]);
		this.caret = [start + runs.reduce((length, run) => length + run.text.length, 0)];
		this.caret.push(this.caret[0]);
		if (runs.length) this.typing = { ...runs.at(-1).format };
		this.record(before);
		this.render();
		this.editor.options.onTextChange();
	}
	tryFastReadInput(previous, value, start, end, nextEnd, caret) {
		if (!this.renderedLines?.length || this.pendingDistribute.size) return false;
		const inserted = value.slice(start, nextEnd);
		const removed = previous.slice(start, end);
		if (inserted.includes("\n") || removed.includes("\n")) return false;
		if (caret[0] !== caret[1]) return false;
		const layout = this.model.layout;
		const lineIdx = previous.slice(0, start).split("\n").length - 1;
		const paraLayout = { ...layout, ...this.model.paragraphs?.[lineIdx] };
		const align = paraLayout.align || layout.align || "left";
		if ((align === "distributed" || (align === "justify" && paraLayout.wrap)) && !SUPPORTS_INTER_CHARACTER) return false;
		if (paraLayout.autoSpace || paraLayout.compressPunct || paraLayout.syntheticBoldAdvance) return false;
		const entry = this.renderedLines[lineIdx];
		const paragraph = entry?.node;
		const input = this.editing.input;
		if (!paragraph || paragraph.parentNode !== input) return false;
		const sel = document.getSelection();
		if (!sel?.rangeCount || !sel.isCollapsed) return false;
		const anchorNode = sel.anchorNode;
		if (!anchorNode || anchorNode.nodeType !== 3 || !paragraph.contains(anchorNode)) return false;
		const span = anchorNode.parentElement;
		if (!span || span.tagName !== "SPAN" || span.parentNode !== paragraph || span.childNodes.length !== 1) return false;
		const valueLines = value.split("\n");
		const lineText = valueLines[lineIdx] ?? "";
		if (!lineText) return false;
		if (paragraph.querySelector("br")) return false;
		let domLineText = "";
		for (let i = 0; i < paragraph.childNodes.length; i++) {
			const child = paragraph.childNodes[i];
			if (child.nodeType !== 1 || child.tagName !== "SPAN") return false;
			domLineText += child.textContent;
		}
		if (domLineText !== lineText) return false;
		let lineOffset = 0;
		for (let i = 0; i < lineIdx; i++) lineOffset += valueLines[i].length + 1;
		const localStart = start - lineOffset;
		const localEnd = end - lineOffset;
		let spanOffset = 0;
		let targetSpanIdx = -1;
		for (let i = 0; i < paragraph.children.length; i++) {
			const child = paragraph.children[i];
			const nextLen = child.textContent.length;
			const oldLen = child === span ? nextLen - inserted.length + removed.length : nextLen;
			if (child === span) {
				if (localStart < spanOffset || localEnd > spanOffset + oldLen) return false;
				targetSpanIdx = i;
				break;
			}
			spanOffset += oldLen;
		}
		if (targetSpanIdx < 0) return false;
		const targetFormat = this.formatAt(start);
		if (!FORMAT_KEYS.every(key => targetFormat[key] === this.typing[key])) return false;
		const runs = this.model.runs;
		this.model.runs = normalizeRuns([
			...sliceRuns(runs, 0, start),
			...(inserted ? [{ text: inserted, format: { ...this.typing } }] : []),
			...sliceRuns(runs, end, previous.length),
		]);
		const nextLines = [[]];
		for (const run of this.model.runs) {
			const pieces = run.text.split("\n");
			for (let i = 0; i < pieces.length; i++) {
				if (i) nextLines.push([]);
				nextLines.at(-1).push({ text: pieces[i], format: run.format });
			}
		}
		const parts = nextLines[lineIdx];
		if (!parts || parts.length !== paragraph.children.length) {
			this.model.runs = runs;
			return false;
		}
		let nextKey = `${align}|${paraLayout.lineHeight || 0}|${paraLayout.letterSpacing || 0}|${paraLayout.wordSpacing || 0}|${paraLayout.leftIndent || 0}|${paraLayout.rightIndent || 0}|${paraLayout.firstLineIndent || 0}|${paraLayout.wrap ? 1 : 0}|${paraLayout.autoSpace ? 1 : 0}|${paraLayout.compressPunct ? 1 : 0}|${paraLayout.syntheticBoldAdvance ? 1 : 0}`;
		let leadPart = parts[0] || null;
		for (let i = 0; i < parts.length; i++) {
			const part = parts[i], f = part.format;
			if (paragraph.children[i].textContent !== part.text) {
				this.model.runs = runs;
				return false;
			}
			if (part.text && (!leadPart?.text || (f?.size || 0) > (leadPart.format?.size || 0))) leadPart = part;
			nextKey += `\x01${part.text}\x02${f.font}|${f.size}|${f.color}|${f.bold ? 1 : 0}|${f.italic ? 1 : 0}|${f.underline ? 1 : 0}|${f.strikeout ? 1 : 0}|${f.shadow ? 1 : 0}|${f.background || ""}|${this.faces.get(f.font)?.family || ""}`;
		}
		this.caret = caret;
		if (nextEnd === start && end > start && this.model.runs.length) this.typing = { ...this.formatAt(Math.min(...caret)) };
		const leadSize = leadPart?.format?.size || this.typing.size || 0;
		const leadFace = this.faces.get(leadPart?.format?.font) || this.editing.face;
		const leadFamily = leadFace ? `"${leadFace.family}"` : "";
		if (entry.leadSize !== leadSize || entry.leadFamily !== leadFamily) entry.trimmedSingleLine = true;
		entry.key = nextKey;
		entry.leadSize = leadSize;
		entry.leadFamily = leadFamily;
		this.record(runs, true);
		if (this.model.autoWidth && !this.model.layout.wrap && !this.initialAutoWidth) this.editor.fitTextInput();
		if (!this.editing.item.tableCell && paraLayout.lineHeight > 0 && (lineIdx === 0 || lineIdx === this.renderedLines.length - 1)) {
			this.pendingEdgeTrimIndex = this.pendingEdgeTrimIndex == null || this.pendingEdgeTrimIndex === lineIdx ? lineIdx : -1;
			if (!this.edgeTrimFrame) {
				this.edgeTrimFrame = requestAnimationFrame(() => {
					this.edgeTrimFrame = 0;
					if (!this.destroyed && this.editor.input === this.editing && !this.editing.composing && !this.editing.saving) this.syncEdgeTrim();
					this.pendingEdgeTrimIndex = null;
				});
			}
		}
		return true;
	}
	readInput() {
		if (this.destroyed || this.editing.composing) return;
		const before = this.beforeCaret;
		this.beforeCaret = null;
		const value = editTextValue(this.editing.input), previous = this.text;
		if (value === previous) return;
		const caret = editTextSelection(this.editing.input) || this.caret;
		let start = 0, end = previous.length, nextEnd = value.length;
		if (before && value.startsWith(previous.slice(0, before[0])) && value.endsWith(previous.slice(before[1]))
			&& value.length >= previous.length - before[1] + before[0]) {
			start = before[0]; end = before[1]; nextEnd = value.length - (previous.length - end);
		} else {
			while (start < end && start < nextEnd && previous[start] === value[start]) start++;
			if (start && /[\uD800-\uDBFF]/.test(previous[start - 1])) start--;
			while (end > start && nextEnd > start && previous[end - 1] === value[nextEnd - 1]) { end--; nextEnd--; }
			if (end < previous.length && /[\uDC00-\uDFFF]/.test(previous[end])) { end++; nextEnd++; }
		}
		if (this.tryFastReadInput(previous, value, start, end, nextEnd, caret)) return;
		const runs = this.model.runs;
		replaceParagraphs(this.model, previous, start, end, value.slice(start, nextEnd));
		this.model.runs = normalizeRuns([...sliceRuns(this.model.runs, 0, start),
			{ text: value.slice(start, nextEnd), format: { ...this.typing } }, ...sliceRuns(this.model.runs, end, previous.length)]);
		this.caret = caret;
		if (nextEnd === start && end > start && this.model.runs.length) this.typing = { ...this.formatAt(Math.min(...caret)) };
		this.record(runs, true);
		this.render();
	}
	copy(event, cut = false) {
		if (this.editing.composing || this.editing.saving) return;
		const [start, end] = this.selection();
		if (start === end || !event.clipboardData) return;
		const runs = sliceRuns(this.model.runs, start, end), text = runs.map(run => run.text).join("");
		const keys = new Set(runs.map(run => run.format.font));
		const fonts = new Map([...keys].map(key => [key, this.imports.get(key) || this.resources.get(key)]).filter(([, data]) => data));
		const first = this.text.slice(0, start).split("\n").length - 1;
		const paragraphs = text.split("\n").map((_, i) => {
			const layout = { ...this.model.layout, ...this.model.paragraphs?.[first + i] };
			return Object.fromEntries(["align", "lineHeight", "letterSpacing", "leftIndent", "rightIndent", "firstLineIndent"].map(key => [key, key === "align" ? layout[key] || this.model.layout.align || "left" : layout[key] || 0]));
		});
		const clipboard = { token: randomID(), runs, text, paragraphs, scope: this.editor.options.textClipboardScope?.(),
			fonts, faces: new Map([...this.faces].filter(([key]) => keys.has(key))), choices: new Map([...this.choices].filter(([key]) => keys.has(key))) };
		if (this.editor.options.setTextClipboard) this.editor.options.setTextClipboard(clipboard);
		else this.editor.richClipboard = clipboard;
		event.preventDefault();
		event.clipboardData.setData("text/plain", text);
		event.clipboardData.setData(RICH_CLIPBOARD, clipboard.token);
		if (cut) this.replace([]);
	}
	async paste(event) {
		event.preventDefault();
		if (this.destroyed || this.editing.composing || this.editing.saving) return;
		const text = event.clipboardData.getData("text/plain").replace(/\r\n?/g, "\n");
		const copy = this.editor.options.getTextClipboard ? this.editor.options.getTextClipboard() : this.editor.richClipboard;
		const sameScope = copy?.scope === this.editor.options.textClipboardScope?.();
		const internal = copy && (sameScope || copy.runs.every(run => copy.fonts.has(run.format.font)))
			&& event.clipboardData.getData(RICH_CLIPBOARD) === copy.token && text === copy.text;
		let runs;
		if (internal) {
			const keys = new Map(copy.runs.map(run => [run.format.font, sameScope ? run.format.font : `temp-font-${randomID()}`]));
			let faces = copy.faces;
			if (!sameScope) {
				const original = this.model.runs, paragraphs = this.model.paragraphs, caret = this.selection();
				faces = new Map(await Promise.all([...copy.fonts].map(async ([key, data]) =>
					[key, await new FontFace(`ofdgo-paste-${keys.get(key)}`, data, fontFaceStyle(data)).load()])));
				if (this.destroyed || this.editor.input !== this.editing || this.editing.composing || this.editing.saving || this.model.runs !== original || this.model.paragraphs !== paragraphs || this.selection().join() !== caret.join()) return;
			}
			for (const [key, data] of copy.fonts) this.imports.set(keys.get(key), data);
			for (const [key, face] of faces) if (!this.faces.has(keys.get(key))) { this.faces.set(keys.get(key), face); document.fonts.add(face); }
			for (const [key, choice] of copy.choices) this.choices.set(keys.get(key), choice);
			runs = copy.runs.map(run => ({ text: run.text, format: { ...run.format, font: keys.get(run.format.font) } }));
		}
		this.replace(runs || [{ text, format: { ...this.typing } }], internal ? copy.paragraphs : null);
	}
	render() {
		if (this.destroyed) return;
		this.rendering = true;
		const input = this.editing.input, layout = this.model.layout, lines = [[]], distributed = [];
		const autoWidth = this.model.autoWidth && !layout.wrap;
		const isCell = Boolean(this.editing.item.tableCell);
		input.classList.toggle("edit-text-rich", !isCell);
		Object.assign(input.style, { display: isCell ? "flex" : "flow-root", whiteSpace: layout.wrap ? "pre-wrap" : "pre",
			fontSize: this.model.runs.length ? "0px" : `${this.typing.size * PX_PER_MM}px`,
			caretColor: this.typing.color || "#000000",
			lineHeight: layout.lineHeight ? `${layout.lineHeight * PX_PER_MM}px` : "normal",
			textIndent: `${(layout.firstLineIndent || 0) * PX_PER_MM}px`, letterSpacing: `${(layout.letterSpacing || 0) * PX_PER_MM}px`,
			wordSpacing: `${(layout.wordSpacing || 0) * PX_PER_MM}px` });
		for (const run of this.model.runs) {
			const pieces = run.text.split("\n");
			for (let i = 0; i < pieces.length; i++) {
				if (i) lines.push([]);
				lines.at(-1).push({ text: pieces[i], format: run.format });
			}
		}
		if (!lines[0].length) lines[0].push({ text: "", format: this.typing });
		this.editor.fitTextInput(autoWidth && !this.initialAutoWidth);
		const hasEastAsianLayout = Boolean(layout.autoSpace || layout.compressPunct || layout.syntheticBoldAdvance);
		const needsDistributeWidth = hasEastAsianLayout || (!SUPPORTS_INTER_CHARACTER && (layout.align === "distributed"
			|| (layout.align === "justify" && layout.wrap)
			|| Boolean(this.model.paragraphs?.some(p => p?.align === "distributed" || (p?.align === "justify" && (p?.wrap ?? layout.wrap))))));
		const cachedInputWidth = needsDistributeWidth ? (parseFloat(input.style.width) || input.offsetWidth) : 0;
		const cachedWidthKey = Math.round(cachedInputWidth * 100);
		const previous = this.renderedLines || [];
		this.renderedLines = lines.map((parts, index) => {
			const layout = { ...this.model.layout, ...this.model.paragraphs?.[index] };
			const align = layout.align || this.model.layout.align || "left";
			const autoSpace = Boolean(layout.autoSpace), compressPunct = Boolean(layout.compressPunct);
			const syntheticBoldAdvance = Boolean(layout.syntheticBoldAdvance) && parts.some(part => {
				const face = this.faces.get(part.format.font) || this.editing.face;
				return Boolean(part.format.bold) && Number(face?.weight || 400) < 600;
			});
			const customAlign = !SUPPORTS_INTER_CHARACTER ? (align === "distributed" ? "distributed" : align === "justify" && layout.wrap ? "justify" : "") : "";
			const customMode = customAlign || ((autoSpace || compressPunct || syntheticBoldAdvance) ? (align === "distributed" ? "distributed" : align === "justify" && layout.wrap ? "justify" : align) : "");
			const distribute = Boolean(customMode);
			let baseKey = `${align}|${layout.lineHeight || 0}|${layout.letterSpacing || 0}|${layout.wordSpacing || 0}|${layout.leftIndent || 0}|${layout.rightIndent || 0}|${layout.firstLineIndent || 0}|${layout.wrap ? 1 : 0}|${autoSpace ? 1 : 0}|${compressPunct ? 1 : 0}|${syntheticBoldAdvance ? 1 : 0}`;
			let leadPart = parts[0] || null;
			for (const part of parts) {
				const f = part.format;
				if (part.text && (!leadPart?.text || (f?.size || 0) > (leadPart.format?.size || 0))) leadPart = part;
				baseKey += `\x01${part.text}\x02${f.font}|${f.size}|${f.color}|${f.bold ? 1 : 0}|${f.italic ? 1 : 0}|${f.underline ? 1 : 0}|${f.strikeout ? 1 : 0}|${f.shadow ? 1 : 0}|${f.background || ""}|${this.faces.get(f.font)?.family || ""}`;
			}
			const key = distribute ? `${baseKey}|${cachedWidthKey}` : baseKey;
			let paragraph = (!autoWidth || !distribute) && previous[index]?.key === key && previous[index].node.parentNode === input ? previous[index].node : null;
			if (!paragraph) {
				paragraph = document.createElement("div");
				for (const {text, format} of parts) {
					const span = document.createElement("span"), face = this.faces.get(format.font) || this.editing.face;
					Object.assign(span.style, { fontFamily: `"${face.family}"`, fontSize: `${format.size * PX_PER_MM}px`, lineHeight: "normal", color: format.color,
						fontWeight: format.bold ? "700" : face.weight || "400", fontStyle: format.italic ? "italic" : face.style || "normal",
						textDecoration: [format.underline && "underline", format.strikeout && "line-through"].filter(Boolean).join(" ") || "none",
						textShadow: format.shadow ? "0.06em 0.06em 0 #808080" : "none", backgroundColor: format.background || "transparent" });
					if (syntheticBoldAdvance && format.bold && Number(face?.weight || 400) < 600) span.dataset.synBold = "true";
					span.append(document.createTextNode(text));
					paragraph.append(span);
				}
				if (!paragraph.textContent) {
					paragraph.style.fontSize = paragraph.firstElementChild.style.fontSize;
					paragraph.style.fontFamily = paragraph.firstElementChild.style.fontFamily;
					paragraph.append(document.createElement("br"));
				}
				Object.assign(paragraph.style, { minWidth: layout.wrap ? "" : "max-content", textAlign: distribute ? (customMode === "center" || customMode === "right" ? customMode : "left") : align === "distributed" ? "justify" : align,
					marginLeft: `${(layout.leftIndent || 0) * PX_PER_MM}px`, marginRight: `${(layout.rightIndent || 0) * PX_PER_MM}px`,
					letterSpacing: `${(layout.letterSpacing || 0) * PX_PER_MM}px`, wordSpacing: `${(layout.wordSpacing || 0) * PX_PER_MM}px`,
					textIndent: `${(layout.firstLineIndent || 0) * PX_PER_MM}px`,
					textAlignLast: !distribute && align === "distributed" ? "justify" : "auto", textJustify: align === "distributed" || align === "justify" ? "inter-character" : "auto" });
			}
			const leadSize = leadPart?.format?.size || this.typing.size || 0;
			const leadFace = this.faces.get(leadPart?.format?.font) || this.editing.face;
			const leadFamily = leadFace ? `"${leadFace.family}"` : "";
			paragraph.style.lineHeight = layout.lineHeight ? `${layout.lineHeight * PX_PER_MM}px` : "normal";
			if (!paragraph.textContent) {
				paragraph.style.fontSize = paragraph.firstElementChild?.style.fontSize || (leadSize > 0 ? `${leadSize * PX_PER_MM}px` : "");
				paragraph.style.fontFamily = paragraph.firstElementChild?.style.fontFamily || leadFamily;
			} else if (layout.lineHeight > 0 && leadSize > 0) {
				paragraph.style.fontSize = `${leadSize * PX_PER_MM}px`;
				paragraph.style.fontFamily = leadFamily;
			} else {
				paragraph.style.fontSize = "";
				paragraph.style.fontFamily = "";
			}
			paragraph.style.marginTop = "";
			paragraph.style.marginBottom = "";
			if (distribute && paragraph.textContent && (autoWidth || previous[index]?.node !== paragraph)) {
				distributed.push({ paragraph, key: baseKey, mode: customMode, wrap: Boolean(layout.wrap), autoSpace, compressPunct, syntheticBoldAdvance, firstIndent: (layout.firstLineIndent || 0) * PX_PER_MM });
			}
			if (input.childNodes[index] !== paragraph) input.insertBefore(paragraph, input.childNodes[index] || null);
			return { key, node: paragraph, leadSize, leadFamily, trimmedSingleLine: false };
		});
		while (input.childNodes.length > lines.length) input.lastChild.remove();
		if (autoWidth && !this.initialAutoWidth) this.editor.fitTextInput();
		if (distributed.length) {
			const width = autoWidth ? (parseFloat(input.style.width) || input.offsetWidth) : cachedInputWidth;
			const widthKey = Math.round(width * 100);
			const uncached = [];
			let uncachedChars = 0;
			for (const entry of distributed) {
				const cacheKey = `${entry.key}|${widthKey}`;
				entry.cacheKey = cacheKey;
				if (this.distributeCache.has(cacheKey)) {
					this.pendingDistribute.delete(entry.paragraph);
					const cached = this.distributeCache.get(cacheKey);
					if (cached?.length) applyDistributedParagraph(entry.paragraph, cached);
				} else {
					uncached.push(entry);
					uncachedChars += entry.paragraph.textContent.length;
				}
			}
			if (uncached.length) {
				if (input.isConnected && width > 0 && uncachedChars <= 2000) {
					const measured = measureDistributedParagraphs(input, uncached, width);
					for (let i = 0; i < uncached.length; i++) {
						if (measured[i] === undefined) {
							this.pendingDistribute.set(uncached[i].paragraph, uncached[i]);
							continue;
						}
						if (this.distributeCache.size >= 128) this.distributeCache.delete(this.distributeCache.keys().next().value);
						this.distributeCache.set(uncached[i].cacheKey, measured[i]);
						this.pendingDistribute.delete(uncached[i].paragraph);
						if (measured[i]?.length) applyDistributedParagraph(uncached[i].paragraph, measured[i]);
					}
				} else {
					for (const entry of uncached) this.pendingDistribute.set(entry.paragraph, entry);
				}
			}
		}
		for (const paragraph of this.pendingDistribute.keys()) {
			if (paragraph.parentNode !== input) this.pendingDistribute.delete(paragraph);
		}
		if (this.edgeTrimFrame) {
			cancelAnimationFrame(this.edgeTrimFrame);
			this.edgeTrimFrame = 0;
			this.pendingEdgeTrimIndex = null;
		}
		this.pendingEdgeTrimIndex = -1;
		this.syncEdgeTrim();
		this.pendingEdgeTrimIndex = null;
		this.editing.range = null;
		input.focus({ preventScroll: true });
		restoreTextSelection(collectTextPositions(input), this.caret);
		this.rendering = false;
		if (this.pendingDistribute.size) this.scheduleDistribute();
		else if (this.distributeFrame) { cancelAnimationFrame(this.distributeFrame); this.distributeFrame = 0; }
	}
	syncEdgeTrim() {
		const dirtyIndex = this.pendingEdgeTrimIndex ?? -1;
		const isCell = Boolean(this.editing.item.tableCell);
		const input = this.editing.input;
		const rendered = this.renderedLines;
		if (isCell || !rendered?.length || !input.isConnected) return;
		const singlePara = rendered.length === 1;
		const lastIdx = rendered.length - 1;
		if (!singlePara && dirtyIndex >= 0 && dirtyIndex !== 0 && dirtyIndex !== lastIdx) return;
		const checkFirst = singlePara || dirtyIndex < 0 || dirtyIndex === 0;
		const checkLast = singlePara || dirtyIndex < 0 || dirtyIndex === lastIdx;
		const rawRot = this.editor.options.rotation?.() || 0;
		const rot = ((rawRot % 360) + 360) % 360;
		const cos = rot === 0 ? 1 : rot === 90 ? 0 : rot === 180 ? -1 : rot === 270 ? 0 : Math.cos(rot * Math.PI / 180);
		const sin = rot === 0 ? 0 : rot === 90 ? 1 : rot === 180 ? 0 : rot === 270 ? -1 : Math.sin(rot * Math.PI / 180);
		const [a, b, c, d] = this.editing.frame.matrix;
		const ma = a * cos - b * sin;
		const mb = a * sin + b * cos;
		const mc = c * cos - d * sin;
		const md = c * sin + d * cos;
		const det = ma * md - mb * mc;
		const eps = 1e-6 * Math.max(1, Math.abs(ma), Math.abs(mb), Math.abs(mc), Math.abs(md));
		const verticalAligned = Math.abs(mb) <= eps && Math.abs(mc) <= eps && Math.abs(ma) > eps && Math.abs(md) > eps;
		const horizontalAligned = Math.abs(ma) <= eps && Math.abs(md) <= eps && Math.abs(mb) > eps && Math.abs(mc) > eps;
		const axisAligned = verticalAligned || horizontalAligned;
		const paraHeightCache = new WeakMap();
		const getParaHeight = para => {
			const cached = paraHeightCache.get(para);
			if (cached !== undefined) return cached;
			const h = para.offsetHeight;
			paraHeightCache.set(para, h);
			return h;
		};
		const projectLocalYSpans = (para, rects) => {
			if (!rects.length || !(Math.abs(det) > 1e-12)) return null;
			const pRect = para.getBoundingClientRect();
			const pHeight = getParaHeight(para);
			if (!(pHeight > 0)) return null;
			if (verticalAligned) {
				const scaleY = pRect.height / pHeight;
				if (!(scaleY > 0)) return null;
				return md > 0
					? rects.map(r => ({ top: (r.top - pRect.top) / scaleY, bottom: (r.bottom - pRect.top) / scaleY }))
					: rects.map(r => ({ top: (pRect.bottom - r.bottom) / scaleY, bottom: (pRect.bottom - r.top) / scaleY }));
			}
			if (horizontalAligned) {
				const scaleY = pRect.width / pHeight;
				if (!(scaleY > 0)) return null;
				return mc > 0
					? rects.map(r => ({ top: (r.left - pRect.left) / scaleY, bottom: (r.right - pRect.left) / scaleY }))
					: rects.map(r => ({ top: (pRect.right - r.right) / scaleY, bottom: (pRect.right - r.left) / scaleY }));
			}
			const pWidth = para.offsetWidth;
			const denom = (Math.abs(ma) + Math.abs(mb)) * pWidth + (Math.abs(mc) + Math.abs(md)) * pHeight;
			if (!(denom > 1e-9)) return null;
			const surfaceScale = (pRect.width + pRect.height) / denom;
			if (!(surfaceScale > 0)) return null;
			const pcx = (pRect.left + pRect.right) / 2;
			const pcy = (pRect.top + pRect.bottom) / 2;
			return rects.map(r => {
				const cx = (r.left + r.right) / 2;
				const cy = (r.top + r.bottom) / 2;
				const centerY = pHeight / 2 + (-mb * (cx - pcx) + ma * (cy - pcy)) / (surfaceScale * det);
				const halfH = Math.max((r.fontSize || 0) * 0.45, 1);
				return { top: centerY - halfH, bottom: centerY + halfH };
			});
		};
		const isSingleVisualLine = (spans, lhPx, explicitLH) => {
			let lineTop = spans[0].top, lineBottom = spans[0].bottom;
			let lineCenter = (lineTop + lineBottom) / 2;
			for (let i = 1; i < spans.length; i++) {
				const cur = spans[i];
				if (cur.top >= lineBottom - 1 || cur.bottom <= lineTop + 1) return false;
				if (explicitLH && lhPx > 0) {
					const curCenter = (cur.top + cur.bottom) / 2;
					const shiftedDown = cur.top > lineTop + 1 && cur.bottom > lineBottom + 1;
					const shiftedUp = cur.top < lineTop - 1 && cur.bottom < lineBottom - 1;
					if ((shiftedDown || shiftedUp) && Math.abs(curCenter - lineCenter) >= Math.max(lhPx * 0.75, 2)) return false;
				}
				lineTop = Math.min(lineTop, cur.top);
				lineBottom = Math.max(lineBottom, cur.bottom);
				lineCenter = (lineTop + lineBottom) / 2;
			}
			return true;
		};
		const measureEdge = (index, wantTop, wantBottom, preSpans = null) => {
			const entry = rendered[index];
			const para = entry?.node;
			if (!para) return { para: null, top: 0, bottom: 0 };
			const paraLayout = { ...this.model.layout, ...this.model.paragraphs?.[index] };
			if (!(paraLayout.lineHeight > 0)) return { para, top: 0, bottom: 0 };
			const leadSize = entry.leadSize || this.typing.size || 0;
			let top = 0, bottom = 0;
			if (axisAligned) {
				const pHeight = getParaHeight(para);
				const spans = pHeight > 0 ? (preSpans || projectLocalYSpans(para, collectParagraphInkRects(para))) : null;
				if (spans && spans.length) {
					if (wantTop) {
						let minTop = Infinity;
						for (let i = 0; i < spans.length; i++) if (spans[i].top < minTop) minTop = spans[i].top;
						top = minTop;
					}
					if (wantBottom) {
						let maxBottom = -Infinity;
						for (let i = 0; i < spans.length; i++) if (spans[i].bottom > maxBottom) maxBottom = spans[i].bottom;
						bottom = pHeight - maxBottom;
					}
				} else if (leadSize > 0) {
					let est = Math.max(0, (paraLayout.lineHeight - leadSize * 1.18) * PX_PER_MM / 2);
					if (pHeight > 0) est = Math.min(est, Math.max(0, pHeight - leadSize * PX_PER_MM) / 2);
					if (wantTop) top = est;
					if (wantBottom) bottom = est;
				}
			} else if (leadSize > 0) {
				const est = Math.max(0, (paraLayout.lineHeight - leadSize * 1.18) * PX_PER_MM / 2);
				if (wantTop) top = est;
				if (wantBottom) bottom = est;
			}
			return { para, top: Number.isFinite(top) && top > 0.1 ? top : 0, bottom: Number.isFinite(bottom) && bottom > 0.1 ? bottom : 0 };
		};
		const explicitInputLineHeight = this.model.layout.lineHeight ? `${this.model.layout.lineHeight * PX_PER_MM}px` : "normal";
		let cachedFirstSpans = null;
		let singleLineTrimmed = false;
		let singleLineRestore = null;
		let needRestoreInputLH = false;
		let singleEdge = null;
		let first = null;
		let last = null;
		if (singlePara) {
			const p0 = rendered[0]?.node;
			const p0Layout = { ...this.model.layout, ...this.model.paragraphs?.[0] };
			if (p0 && p0Layout.lineHeight > 0) {
				const lineHeightPx = `${p0Layout.lineHeight * PX_PER_MM}px`;
				let singleLine = true;
				if (p0.querySelector("br[data-text-wrap]")) {
					singleLine = false;
				} else {
					const rects = collectParagraphInkRects(p0);
					if (rects.length > 1) {
						const spans = projectLocalYSpans(p0, rects);
						if (spans && spans.length > 1) {
							if (axisAligned) cachedFirstSpans = spans;
							singleLine = isSingleVisualLine(spans, p0Layout.lineHeight * PX_PER_MM, p0.style.lineHeight !== "normal");
						} else {
							singleLine = false;
						}
					} else if (axisAligned && rects.length === 1) {
						cachedFirstSpans = projectLocalYSpans(p0, rects);
					}
				}
				if (singleLine) {
					singleLineTrimmed = true;
				} else {
					const leadSize = rendered[0].leadSize || this.typing.size || 0;
					const leadFamily = rendered[0].leadFamily || (this.editing.face ? `"${this.editing.face.family}"` : "");
					const expectedFontSize = !p0.textContent
						? (p0.firstElementChild?.style.fontSize || (leadSize > 0 ? `${leadSize * PX_PER_MM}px` : ""))
						: (leadSize > 0 ? `${leadSize * PX_PER_MM}px` : "");
					const expectedFontFamily = !p0.textContent
						? (p0.firstElementChild?.style.fontFamily || leadFamily)
						: (leadSize > 0 ? leadFamily : "");
					const needsRestore = Boolean(rendered[0].trimmedSingleLine) || p0.style.lineHeight === "normal"
						|| (this.model.layout.lineHeight > 0 && input.style.lineHeight === "normal")
						|| (expectedFontSize && !p0.style.fontSize) || (expectedFontFamily && !p0.style.fontFamily);
					if (needsRestore) {
						singleLineRestore = { p0, lineHeightPx, expectedFontSize, expectedFontFamily };
						cachedFirstSpans = null;
					}
				}
			}
			if (!singleLineTrimmed && !singleLineRestore) {
				singleEdge = measureEdge(0, true, true, cachedFirstSpans);
			}
		} else {
			if (this.model.layout.lineHeight > 0 && input.style.lineHeight === "normal") {
				needRestoreInputLH = true;
			}
			first = checkFirst ? measureEdge(0, true, false) : null;
			last = checkLast ? measureEdge(lastIdx, false, true) : null;
		}
		if (singleLineTrimmed) {
			const p0 = rendered[0].node;
			if (p0.style.marginTop) p0.style.marginTop = "";
			if (p0.style.marginBottom) p0.style.marginBottom = "";
			if (p0.style.lineHeight !== "normal") p0.style.lineHeight = "normal";
			if (p0.textContent) {
				if (p0.style.fontSize) p0.style.fontSize = "";
				if (p0.style.fontFamily) p0.style.fontFamily = "";
			}
			if (input.style.lineHeight !== "normal") input.style.lineHeight = "normal";
			rendered[0].trimmedSingleLine = true;
			return;
		}
		if (singleLineRestore) {
			const { p0, lineHeightPx, expectedFontSize, expectedFontFamily } = singleLineRestore;
			p0.style.lineHeight = lineHeightPx;
			p0.style.fontSize = expectedFontSize;
			p0.style.fontFamily = expectedFontFamily;
			input.style.lineHeight = explicitInputLineHeight;
			rendered[0].trimmedSingleLine = false;
			paraHeightCache.delete(p0);
			singleEdge = measureEdge(0, true, true, null);
		}
		if (singlePara) {
			if (singleEdge?.para) {
				const nextTop = singleEdge.top > 0 ? `${-singleEdge.top}px` : "";
				const nextBottom = singleEdge.bottom > 0 ? `${-singleEdge.bottom}px` : "";
				if (singleEdge.para.style.marginTop !== nextTop) singleEdge.para.style.marginTop = nextTop;
				if (singleEdge.para.style.marginBottom !== nextBottom) singleEdge.para.style.marginBottom = nextBottom;
			}
			return;
		}
		if (needRestoreInputLH) {
			input.style.lineHeight = explicitInputLineHeight;
		}
		if (dirtyIndex < 0) {
			for (let i = 1; i < lastIdx; i++) {
				const node = rendered[i]?.node;
				if (!node) continue;
				if (node.style.marginTop) node.style.marginTop = "";
				if (node.style.marginBottom) node.style.marginBottom = "";
			}
		}
		if (first?.para) {
			const nextTop = first.top > 0 ? `${-first.top}px` : "";
			if (first.para.style.marginTop !== nextTop) first.para.style.marginTop = nextTop;
			if (first.para.style.marginBottom) first.para.style.marginBottom = "";
		}
		if (last?.para) {
			const nextBottom = last.bottom > 0 ? `${-last.bottom}px` : "";
			if (last.para.style.marginTop) last.para.style.marginTop = "";
			if (last.para.style.marginBottom !== nextBottom) last.para.style.marginBottom = nextBottom;
		}
	}
	scheduleDistribute() {
		if (this.destroyed) return;
		cancelAnimationFrame(this.distributeFrame);
		this.distributeFrame = requestAnimationFrame(() => {
			this.distributeFrame = 0;
			if (this.destroyed || this.editor.input !== this.editing || this.editing.composing || this.editing.saving) return;
			const input = this.editing.input;
			const active = [...this.pendingDistribute.values()].filter(entry => entry.paragraph.parentNode === input);
			this.pendingDistribute.clear();
			if (!active.length) return;
			const width = parseFloat(input.style.width) || input.offsetWidth;
			if (!(width > 0)) return;
			const widthKey = Math.round(width * 100);
			const uncached = [];
			for (const entry of active) {
				entry.cacheKey = `${entry.key}|${widthKey}`;
				if (!this.distributeCache.has(entry.cacheKey)) uncached.push(entry);
			}
			if (uncached.length) {
				const measured = measureDistributedParagraphs(input, uncached, width);
				for (let i = 0; i < uncached.length; i++) {
					if (measured[i] === undefined) continue;
					if (this.distributeCache.size >= 128) this.distributeCache.delete(this.distributeCache.keys().next().value);
					this.distributeCache.set(uncached[i].cacheKey, measured[i]);
				}
			}
			const caret = editTextSelection(input) || this.caret;
			this.rendering = true;
			try {
				for (const entry of active) {
					const rows = this.distributeCache.get(entry.cacheKey);
					if (rows?.length) applyDistributedParagraph(entry.paragraph, rows);
				}
				this.syncEdgeTrim();
				restoreTextSelection(collectTextPositions(input), caret);
			} finally {
				this.rendering = false;
			}
		});
	}
	destroy() {
		this.destroyed = true;
		this.previewSequence = (this.previewSequence || 0) + 1;
		clearTimeout(this.previewTimer);
		cancelAnimationFrame(this.distributeFrame);
		this.distributeFrame = 0;
		if (this.edgeTrimFrame) {
			cancelAnimationFrame(this.edgeTrimFrame);
			this.edgeTrimFrame = 0;
		}
		this.pendingEdgeTrimIndex = null;
		this.pendingDistribute.clear();
		this.distributeCache.clear();
		document.removeEventListener("selectionchange", this.selectionListener);
		for (const face of this.faces.values()) document.fonts.delete(face);
	}
}

export class AlignmentIndex {
	constructor(targets) {
		for (const [axis, size] of [["x", "width"], ["y", "height"]]) {
			this[axis] = targets.flatMap((target, index) => [0, 0.5, 1].map((anchor, order) => ({
				position: target[axis] + target[size] * anchor, target, order: index * 3 + order,
			}))).sort((a, b) => a.position - b.position || a.order - b.order);
		}
	}

	snap(box, tolerance) {
		const lines = [], offset = { x: 0, y: 0 };
		for (const [axis, size, cross, span] of [["x", "width", "y", "height"], ["y", "height", "x", "width"]]) {
			const best = this.matchEdges(box, axis, size, [0, 1, 2], tolerance[axis]);
			if (best) {
				offset[axis] = best.delta;
				lines.push(alignmentGuidePath(axis, best.position, best.target, box));
			}
		}
		return { ...offset, path: lines.join("") };
	}

	snapEdges(box, edges, tolerance) {
		const xEdges = [];
		if (edges.left) xEdges.push(0);
		if (edges.right) xEdges.push(2);
		const yEdges = [];
		if (edges.top) yEdges.push(0);
		if (edges.bottom) yEdges.push(2);
		return {
			x: xEdges.length ? this.matchEdges(box, "x", "width", xEdges, tolerance.x) : null,
			y: yEdges.length ? this.matchEdges(box, "y", "height", yEdges, tolerance.y) : null,
		};
	}

	matchEdges(box, axis, size, edges, tolerance) {
		if (!(tolerance > 0)) return null;
		const anchors = this[axis];
		let best = null, distance = Infinity, rank = Infinity;
		for (let e = 0; e < edges.length; e++) {
			const edge = edges[e];
			const value = box[axis] + box[size] * edge / 2;
			let low = 0, high = anchors.length;
			while (low < high) {
				const middle = (low + high) >> 1;
				if (anchors[middle].position < value - tolerance) low = middle + 1;
				else high = middle;
			}
			for (let i = low; i < anchors.length && anchors[i].position <= value + tolerance; i++) {
				const anchor = anchors[i], delta = anchor.position - value;
				const next = Math.abs(delta), order = anchor.order * 3 + edge;
				if (next > tolerance || next > distance || next === distance && order >= rank) continue;
				best = { edge, delta, position: anchor.position, target: anchor.target, dist: next };
				distance = next;
				rank = order;
			}
		}
		return best;
	}
}

function alignmentGuidePath(axis, position, target, box) {
	const cross = axis === "x" ? "y" : "x", span = axis === "x" ? "height" : "width";
	const from = Math.min(box[cross], target[cross]);
	const to = Math.max(box[cross] + box[span], target[cross] + target[span]);
	return axis === "x" ? `M${position} ${from}V${to}` : `M${from} ${position}H${to}`;
}

export class ObjectIndex {
	constructor(source, deferBuild = false) {
		this.leafById = new Map();
		this.slotById = new Map();
		this.itemCount = source.length;
		this.updateCount = 0;
		this.root = null;
		if (deferBuild) return;
		const builder = ObjectIndex.createIncremental(source, this);
		builder.finish();
	}

	static createIncremental(source, instance = null) {
		const index = instance || new ObjectIndex(source, true);
		const items = [...source];
		const stack = items.length ? [{ start: 0, end: items.length, parent: null, slot: "root" }] : [];
		const processOne = () => {
			const job = stack.pop();
			if (!job) return false;
			const { start, end, parent, slot } = job;
			let x = Infinity, y = Infinity, right = -Infinity, bottom = -Infinity;
			for (let i = start; i < end; i++) {
				const item = items[i];
				if (item.x < x) x = item.x;
				if (item.y < y) y = item.y;
				if (item.x + item.width > right) right = item.x + item.width;
				if (item.y + item.height > bottom) bottom = item.y + item.height;
			}
			const bounds = { x, y, width: right - x, height: bottom - y, parent };
			let node;
			if (end - start <= 16) {
				const leafItems = items.slice(start, end);
				node = { ...bounds, items: leafItems };
				for (let i = 0; i < leafItems.length; i++) {
					if (leafItems[i]?.id != null) {
						index.leafById.set(leafItems[i].id, node);
						index.slotById.set(leafItems[i].id, i);
					}
				}
			} else {
				const axis = bounds.width >= bounds.height ? "x" : "y", middle = (start + end) >> 1;
				let low = start, high = end - 1;
				while (low < high) {
					const pivot = items[(low + high) >> 1][axis];
					let i = low, j = high;
					while (i <= j) {
						while (items[i][axis] < pivot) i++;
						while (items[j][axis] > pivot) j--;
						if (i <= j) {
							const item = items[i];
							items[i++] = items[j];
							items[j--] = item;
						}
					}
					if (middle <= j) high = j;
					else if (middle >= i) low = i;
					else break;
				}
				node = { ...bounds, left: null, right: null };
				stack.push({ start: middle, end, parent: node, slot: "right" });
				stack.push({ start, end: middle, parent: node, slot: "left" });
			}
			if (slot === "root") index.root = node;
			else parent[slot] = node;
			return true;
		};
		return {
			index,
			get done() { return stack.length === 0; },
			step(budgetMs = INDEX_CHUNK_BUDGET_MS) {
				const started = performance.now();
				while (stack.length) {
					processOne();
					if (performance.now() - started >= budgetMs) break;
				}
				return stack.length === 0;
			},
			finish() {
				while (stack.length) processOne();
				return index;
			},
		};
	}

	recomputeUp(node) {
		let cur = node;
		while (cur) {
			let x = Infinity, y = Infinity, right = -Infinity, bottom = -Infinity;
			if (cur.items) {
				for (let i = 0; i < cur.items.length; i++) {
					const item = cur.items[i];
					if (item.x < x) x = item.x;
					if (item.y < y) y = item.y;
					if (item.x + item.width > right) right = item.x + item.width;
					if (item.y + item.height > bottom) bottom = item.y + item.height;
				}
			} else {
				for (const child of [cur.left, cur.right]) {
					if (!child || !Number.isFinite(child.x)) continue;
					if (child.x < x) x = child.x;
					if (child.y < y) y = child.y;
					if (child.x + child.width > right) right = child.x + child.width;
					if (child.y + child.height > bottom) bottom = child.y + child.height;
				}
			}
			cur.x = x;
			cur.y = y;
			cur.width = Number.isFinite(x) ? right - x : 0;
			cur.height = Number.isFinite(y) ? bottom - y : 0;
			cur = cur.parent;
		}
	}

	insertIntoLeaf(item) {
		let node = this.root;
		if (!node) {
			this.root = { x: item.x, y: item.y, width: item.width, height: item.height, parent: null, items: [item] };
			if (item.id != null) {
				this.leafById.set(item.id, this.root);
				this.slotById.set(item.id, 0);
			}
			return;
		}
		const expandedArea = box => {
			if (!box || !Number.isFinite(box.x)) return item.width * item.height;
			const nx = Math.min(box.x, item.x), ny = Math.min(box.y, item.y);
			const nr = Math.max(box.x + box.width, item.x + item.width);
			const nb = Math.max(box.y + box.height, item.y + item.height);
			return (nr - nx) * (nb - ny) - box.width * box.height;
		};
		while (!node.items) {
			if (!node.left) node = node.right;
			else if (!node.right) node = node.left;
			else node = expandedArea(node.left) <= expandedArea(node.right) ? node.left : node.right;
		}
		const slot = node.items.length;
		node.items.push(item);
		if (item.id != null) {
			this.leafById.set(item.id, node);
			this.slotById.set(item.id, slot);
		}
		this.recomputeUp(node);
	}

	updateIncremental(oldById, newItems, newById) {
		if (!this.root || !oldById || newItems.length <= 64 || this.updateCount >= 64) return false;
		if (newItems.length !== newById.size || this.leafById.size !== oldById.size || this.itemCount !== this.leafById.size) return false;
		let deltaCount = 0;
		const added = [];
		const moved = [];
		const replaced = [];
		for (let i = 0; i < newItems.length; i++) {
			const item = newItems[i];
			const oldItem = oldById.get(item.id);
			if (!oldItem) {
				added.push(item);
				if (++deltaCount > 16) return false;
			} else if (oldItem !== item) {
				replaced.push(item);
				if (oldItem.x !== item.x || oldItem.y !== item.y || oldItem.width !== item.width || oldItem.height !== item.height) {
					moved.push(item);
					if (++deltaCount > 16) return false;
				}
			}
		}
		const removed = [];
		for (const id of oldById.keys()) {
			if (!newById.has(id)) {
				removed.push(id);
				if (++deltaCount > 16) return false;
			}
		}
		const dirtyLeaves = new Set();
		for (let i = 0; i < removed.length; i++) {
			const id = removed[i];
			const leaf = this.leafById.get(id);
			if (!leaf) return false;
			const slot = this.slotById.get(id);
			const pos = slot !== undefined && leaf.items[slot]?.id === id ? slot : leaf.items.findIndex(member => member.id === id);
			if (pos >= 0) {
				const last = leaf.items.pop();
				if (pos < leaf.items.length) {
					leaf.items[pos] = last;
					if (last?.id != null) this.slotById.set(last.id, pos);
				}
			}
			this.leafById.delete(id);
			this.slotById.delete(id);
			dirtyLeaves.add(leaf);
		}
		for (let i = 0; i < replaced.length; i++) {
			const item = replaced[i];
			const leaf = this.leafById.get(item.id);
			if (!leaf) continue;
			const slot = this.slotById.get(item.id);
			if (slot !== undefined && leaf.items[slot]?.id === item.id) {
				leaf.items[slot] = item;
			} else {
				const pos = leaf.items.findIndex(member => member.id === item.id);
				if (pos >= 0) {
					leaf.items[pos] = item;
					this.slotById.set(item.id, pos);
				}
			}
		}
		for (let i = 0; i < moved.length; i++) {
			const leaf = this.leafById.get(moved[i].id);
			if (leaf) dirtyLeaves.add(leaf);
		}
		for (const leaf of dirtyLeaves) this.recomputeUp(leaf);
		for (let i = 0; i < added.length; i++) this.insertIntoLeaf(added[i]);
		this.itemCount = newItems.length;
		if (deltaCount > 0) this.updateCount++;
		return true;
	}

	queryBox(box, parent = "") {
		const result = [];
		const intersects = node => node.x <= box.x + box.width && node.x + node.width >= box.x
			&& node.y <= box.y + box.height && node.y + node.height >= box.y;
		const visit = node => {
			if (!node || !intersects(node)) return;
			if (node.items) {
				for (const item of node.items) {
					if ((item.parent || "") === parent && item.x >= box.x && item.x + item.width <= box.x + box.width
						&& item.y >= box.y && item.y + item.height <= box.y + box.height) result.push(item);
				}
			} else { visit(node.left); visit(node.right); }
		};
		visit(this.root);
		return result.sort((a, b) => a.order - b.order);
	}

	queryIntersects(box) {
		const result = [];
		const intersects = node => node.x <= box.x + box.width && node.x + node.width >= box.x
			&& node.y <= box.y + box.height && node.y + node.height >= box.y;
		const visit = node => {
			if (!node || !intersects(node)) return;
			if (node.items) {
				for (const item of node.items) {
					if (intersects(item)) result.push(item);
				}
			} else { visit(node.left); visit(node.right); }
		};
		visit(this.root);
		return result.sort((a, b) => b.order - a.order);
	}

	query(point, tolerance = 0) {
		const result = [];
		const contains = box => point.x >= box.x - tolerance && point.x <= box.x + box.width + tolerance
			&& point.y >= box.y - tolerance && point.y <= box.y + box.height + tolerance;
		const visit = node => {
			if (!node || !contains(node)) return;
			if (node.items) result.push(...node.items.filter(contains));
			else { visit(node.left); visit(node.right); }
		};
		visit(this.root);
		return result.sort((a, b) => b.order - a.order);
	}
}

export class CanvasEditor {
	constructor(viewer, options) {
		this.viewer = viewer;
		this.options = options;
		this.enabled = false;
		this.selected = null;
		this.selectedSet = new Set();
		this.selectedParentPrefixes = new Set();
		this.hovered = null;
		this.hoverFrame = 0;
		this.hoverEvent = null;
		this.hoverContourTimer = 0;
		this.nodes = new WeakMap();
		this.pages = new WeakMap();
		this.pageItemMap = new Map();
		this.indexFrames = new Map();
		this.activeEditShells = new Set();
		this.surfaceRectCache = new WeakMap();
		this.rectVersion = 0;
		this.alignmentPrebuildFrame = 0;
		this.parentNodes = new Set();
		this.parentItems = new Set();
		this.tool = "";
		this.eraseScope = null;
		this.clearSeq = 0;
		this.postCommitSelection = null;
		this.postCommitSeq = 0;
		this.inkQueue = [];
		this.inkLayers = new Map();
		this.inkSubmitting = false;
		this.inkFlushing = false;
		this.inkFlushPromise = null;
		this.nudgeTimer = null;
		this.pendingNudge = null;
		this.handlePool = new Map();
		viewer.addEventListener("pointerdown", (event) => this.start(event));
		viewer.addEventListener("pointermove", (event) => { if (!this.drag) this.move(event); });
		viewer.addEventListener("pointerleave", () => this.setHovered(null));
		window.addEventListener("pointermove", (event) => { if (this.drag) this.move(event); }, true);
		window.addEventListener("pointerup", (event) => { if (this.drag) this.end(event); }, true);
		window.addEventListener("pointercancel", (event) => { if (this.drag && (typeof event.pointerId !== "number" || this.drag.pointerID == null || event.pointerId === this.drag.pointerID)) this.cancel(); }, true);
		viewer.addEventListener("focusin", (event) => {
			const target = event.target;
			if (!target?.classList?.contains("edit-object")) return;
			const current = this.nodes.get(target);
			if (!current) return;
			if (this.input) this.selectAfterText(current);
			else this.select(current);
		});
		viewer.addEventListener("focusout", (event) => {
			const target = event.target;
			if (!target?.classList?.contains("edit-object")) return;
			const current = this.nodes.get(target);
			if (!current) return;
			queueMicrotask(() => {
				if (current.node === target) this.syncItemDOM(current);
			});
		});
		viewer.addEventListener("contextmenu", event => {
			if (!this.enabled || this.input || this.options.busy()) return;
			const items = this.itemsAt(event);
			if (items.length > 1) {
				event.preventDefault();
				this.cancel();
				this.options.onPick?.(items);
			}
		});
		viewer.addEventListener("lostpointercapture", () => this.cancel());
		viewer.addEventListener("keydown", (event) => this.keyDown(event));
		viewer.addEventListener("keyup", (event) => this.keyUp(event));
		viewer.addEventListener("blur", () => this.commitNudge());
		viewer.addEventListener("dblclick", (event) => {
			const item = this.selected;
			const target = event.target === viewer ? document.elementFromPoint?.(event.clientX, event.clientY) : event.target;
			if (!event.altKey && this.enabled && item && !item.items && !this.input && !this.options.busy()
				&& target && !target.closest(".edit-table-control") && (!target.dataset.corner || item.type === "TextObject")
				&& this.targetAt({ target, clientX: event.clientX, clientY: event.clientY }) === item) {
				const corner = target.dataset.corner;
				if (item.type === "TextObject" && (corner === "w" || corner === "e") && isFixedTextWidth(item) && this.options.onTextAutoWidth) {
					this.options.onTextAutoWidth(item);
					return;
				}
				this.options.onEdit(item, (canEditObject(item, "children") || item.type === "TableObject") ? pagePoint(event.clientX, event.clientY, this.getSurfaceRect(item.surface), item.page, this.options.rotation()) : null, event.ctrlKey || event.metaKey);
			}
		});
		viewer.addEventListener("scroll", () => { this.invalidateRects(); this.scroll(); }, { passive: true });
		window.addEventListener("blur", () => { this.cancel(); this.commitNudge(); });
		window.addEventListener("resize", () => { this.invalidateRects(); this.cancel(); });
		document.addEventListener("visibilitychange", () => { if (document.hidden) { this.cancel(); this.commitNudge(); } });
		this.resizeObserver = null;
		if (typeof ResizeObserver === "function") {
			this.resizeObserver = new ResizeObserver(() => this.invalidateRects());
			this.resizeObserver.observe(viewer);
			const svgHost = options?.svgHost || viewer.querySelector("#svgHost");
			if (svgHost && svgHost !== viewer) this.resizeObserver.observe(svgHost);
		}
	}

	invalidateRects() {
		this.rectVersion++;
	}

	destroy() {
		if (this.resizeObserver) {
			this.resizeObserver.disconnect();
			this.resizeObserver = null;
		}
		this.clear();
		this.clearPages();
	}

	getSurfaceRect(surface) {
		if (!surface) return null;
		const cached = this.surfaceRectCache.get(surface);
		if (cached && cached.version === this.rectVersion) return cached.rect;
		const rect = surface.getBoundingClientRect();
		this.surfaceRectCache.set(surface, { version: this.rectVersion, rect });
		return rect;
	}

	ensureHitIndex(page) {
		if (!page) return null;
		if (page.hitIndex) return page.hitIndex;
		if (page.pendingIndex) {
			const frame = this.indexFrames.get(page.index);
			if (frame) {
				cancelAnimationFrame(frame);
				this.indexFrames.delete(page.index);
			}
			page.hitIndex = page.pendingIndex.finish();
			page.pendingIndex = null;
			return page.hitIndex;
		}
		page.hitIndex = new ObjectIndex(page.items || []);
		return page.hitIndex;
	}

	syncActiveEditShells() {
		const activePages = new Set();
		if (this.selected) activePages.add(this.selected.index);
		if (this.drag) {
			if (this.drag.item?.index != null) activePages.add(this.drag.item.index);
			if (this.drag.page?.index != null) activePages.add(this.drag.page.index);
		}
		if (this.input?.item?.index != null) activePages.add(this.input.item.index);
		if (this.crop?.item?.index != null) activePages.add(this.crop.item.index);
		for (let i = 0; i < this.inkQueue.length; i++) {
			activePages.add(this.inkQueue[i].pageIndex);
		}
		const nextShells = new Set();
		for (const idx of activePages) {
			const entry = this.pageItemMap.get(idx);
			const surface = entry?.layer?.parentElement
				|| (this.selected?.index === idx ? this.selected.surface : null)
				|| (this.input?.item?.index === idx ? this.input.item.surface : null)
				|| (this.crop?.item?.index === idx ? this.crop.item.surface : null);
			const shell = surface?.closest?.(".page-shell");
			if (shell) nextShells.add(shell);
		}
		for (const shell of this.activeEditShells) {
			if (!nextShells.has(shell)) shell.classList.remove("editing-active");
		}
		for (const shell of nextShells) {
			if (!this.activeEditShells.has(shell)) shell.classList.add("editing-active");
		}
		this.activeEditShells = nextShells;
	}

	clearHoverContourTimer() {
		if (this.hoverContourTimer) {
			clearTimeout(this.hoverContourTimer);
			this.hoverContourTimer = 0;
		}
	}

	isComplexContour(item) {
		return Boolean(item?.needContour && ((item.contours?.length || 0) > 1 || (item.outline?.length || 0) > 256));
	}

	focus() {
		this.viewer.classList.remove("keyboard-focus");
		this.viewer.focus({ preventScroll: true });
	}

	setEnabled(enabled) {
		this.enabled = enabled;
		this.viewer.classList.toggle("editing-select", enabled);
		if (!enabled) {
			this.setHovered(null);
			this.setTool("");
			this.clear();
		}
	}

	capturePointer(pointerID) {
		if (pointerID != null) {
			try { this.viewer.setPointerCapture?.(pointerID); } catch {}
		}
	}

	releaseCapture(pointerID) {
		if (pointerID != null && this.viewer.hasPointerCapture?.(pointerID)) {
			try { this.viewer.releasePointerCapture(pointerID); } catch {}
		}
	}

	isSelectedItem(item) {
		return Boolean(item && this.selectedSet.has(item));
	}

	shouldKeepContour(item) {
		return Boolean(item && item.needContour && (item === this.hovered || this.isSelectedItem(item) && this.selectedSet.size <= VIRTUAL_EDIT_THRESHOLD || this.drag?.erased?.has(item)));
	}

	shouldKeepVirtualNode(item) {
		return Boolean(item && (item.note || item === this.hovered || this.isSelectedItem(item) && this.selectedSet.size <= VIRTUAL_EDIT_THRESHOLD || this.drag?.item === item || this.drag?.erased?.has(item)
			|| this.parentItems.has(item) || this.input?.item === item || this.crop?.item === item));
	}

	ensureNode(item) {
		if (!item) return null;
		if (item.node) {
			if (item.layer && item.node.parentNode !== item.layer) item.layer.append(item.node);
			return item.node;
		}
		if (!item.layer) return null;
		const node = document.createElement("div");
		node.className = "edit-object";
		node.tabIndex = 0;
		node.classList.toggle("read-only", !canEditObject(item, "move"));
		const title = objectEditReason(item);
		if (title) node.title = title;
		if (item.note) {
			const icon = document.createElement("span");
			icon.className = "edit-note-icon";
			icon.textContent = "\u24d8";
			node.append(icon);
		}
		if (item.needContour) {
			node.classList.add("edit-contour");
			node.classList.toggle("edit-framed", Boolean(item.framed));
		}
		if (item.type === "TableObject") {
			node.classList.add("edit-table");
			const frame = document.createElement("div");
			frame.className = "edit-table-frame";
			node.append(frame);
			item._tableFrame = frame;
		}
		item.node = node;
		this.nodes.set(node, item);
		item.layer.append(node);
		this.place(item);
		return node;
	}

	ensureContour(item) {
		if (!item?.needContour) return null;
		const node = this.ensureNode(item);
		if (!node) return null;
		if (item.contour?.svg) {
			if (item.contour.svg.parentNode !== node) node.append(item.contour.svg);
			return item.contour;
		}
		const single = Boolean(item.shape || item.oriented || !item.contours?.length);
		const shape = item.shape || item.oriented?.kind || "";
		const tag = shape === "line" ? "line" : shape === "ellipse" ? "ellipse" : shape === "rectangle" ? "rect" : "path";
		const svg = document.createElementNS(SVG_NAMESPACE, "svg");
		svg.classList.add("edit-outline");
		svg.setAttribute("preserveAspectRatio", "none");
		let contour, frame;
		if (single) {
			contour = document.createElementNS(SVG_NAMESPACE, tag);
			if (!shape && item.outline) contour.setAttribute("d", item.outline);
			svg.append(contour);
		} else {
			for (const path of item.contours) {
				const element = document.createElementNS(SVG_NAMESPACE, "path");
				element.setAttribute("d", path.path);
				svg.append(element);
			}
		}
		if (item.framed) {
			frame = document.createElementNS(SVG_NAMESPACE, "rect");
			frame.classList.add("edit-frame");
			svg.append(frame);
		}
		node.append(svg);
		item.contour = { svg, path: contour, frame };
		return item.contour;
	}

	syncItemDOM(item) {
		if (!item) return;
		if (item.contour?.svg?.parentNode && !this.shouldKeepContour(item)) {
			item.contour.svg.remove();
		}
		if (item.virtual && item.node && !this.shouldKeepVirtualNode(item) && document.activeElement !== item.node) {
			this.nodes.delete(item.node);
			item.node.remove();
			item.node = null;
		}
	}

	isBrushTool(tool = this.tool) {
		return tool === "brush-pick" || tool === "brush-apply";
	}

	setHovered(item) {
		const next = item || null;
		const prev = this.hovered;
		const brush = this.isBrushTool();
		const nextValid = brush ? (next ? this.options.canBrushTarget?.(next, this.tool) !== false : null) : null;
		if (brush) {
			this.viewer.classList.toggle("brush-invalid", nextValid === false);
		} else {
			this.viewer.classList.remove("brush-invalid");
		}
		if (prev === next) {
			if (brush && next?.node) next.node.classList.toggle("brush-target", nextValid === true);
			return;
		}
		this.clearHoverContourTimer();
		this.hovered = next;
		if (prev) {
			prev.node?.classList.remove("brush-target");
			this.syncItemDOM(prev);
		}
		if (next && this.enabled && (!this.tool || brush) && !this.input && !this.crop) {
			if (!brush || nextValid === true) {
				if (next.virtual) this.ensureNode(next);
				if (brush) next.node?.classList.add("brush-target");
				if (next.needContour) {
					if (this.isComplexContour(next) && !this.isSelectedItem(next)) {
						this.hoverContourTimer = setTimeout(() => {
							this.hoverContourTimer = 0;
							if (this.hovered !== next || !this.enabled || this.drag || (this.tool && !this.isBrushTool()) || this.input || this.crop) return;
							this.ensureContour(next);
							this.place(next);
						}, HOVER_CONTOUR_DEBOUNCE_MS);
					} else {
						this.ensureContour(next);
						this.place(next);
					}
				}
			}
			this.options.onHover?.(next);
		} else {
			this.options.onHover?.(null);
		}
	}

	scheduleHover(event) {
		this.hoverEvent = { target: event.target, clientX: event.clientX, clientY: event.clientY };
		if (this.hoverFrame) return;
		this.hoverFrame = requestAnimationFrame(() => {
			this.hoverFrame = 0;
			const pending = this.hoverEvent;
			this.hoverEvent = null;
			const brush = this.isBrushTool();
			if (!pending || this.drag || !this.enabled || (this.tool && !brush) || this.input || this.crop) {
				this.setHovered(null);
				return;
			}
			if (!pending.target?.isConnected) {
				this.setHovered(null);
				return;
			}
			const hit = this.targetAt(pending);
			this.setHovered(hit && !hit.items ? hit : null);
		});
	}

	clearPages(keepInk = false) {
		if (this.hoverFrame) { cancelAnimationFrame(this.hoverFrame); this.hoverFrame = 0; }
		this.clearHoverContourTimer();
		if (this.alignmentPrebuildFrame) { cancelAnimationFrame(this.alignmentPrebuildFrame); this.alignmentPrebuildFrame = 0; }
		for (const frame of this.indexFrames.values()) cancelAnimationFrame(frame);
		this.indexFrames.clear();
		this.hoverEvent = null;
		this.hovered = null;
		this.eraseScope = null;
		this.pageItemMap.clear();
		if (!keepInk) this.clearInkQueue(true);
		this.syncActiveEditShells();
	}

	hasPageInk(index) {
		return Boolean(this.drag?.ink && this.drag.page?.index === index
			|| this.inkQueue.some(stroke => stroke.pageIndex === index));
	}

	detachPage(index, surface = null) {
		if (this.hovered?.index === index) this.hovered = null;
		if (this.nudge?.item.index === index) this.commitNudge();
		if (this.pendingNudge?.index === index) this.pendingNudge = null;
		const entry = this.pageItemMap.get(index);
		const targetSurface = surface || entry?.layer?.parentElement || null;
		if (this.selected) {
			const selectedItems = this.items();
			if (selectedItems.some(item => item.index === index)) {
				const remaining = selectedItems.filter(item => item.index !== index);
				this.setSelection(remaining);
			}
		}
		if (targetSurface && !this.hasPageInk(index)) {
			const layer = this.inkLayers.get(targetSurface);
			if (layer) {
				layer.canvas.remove();
				this.inkLayers.delete(targetSurface);
			}
			this.pages.delete(targetSurface);
		}
		for (const [key, layer] of [...this.inkLayers]) {
			if (!key.isConnected && !this.inkQueue.some(stroke => stroke.surface === key) && !(this.drag?.ink && this.drag.surface === key)) {
				layer.canvas.remove();
				this.inkLayers.delete(key);
			}
		}
		const pendingFrame = this.indexFrames.get(index);
		if (pendingFrame) {
			cancelAnimationFrame(pendingFrame);
			this.indexFrames.delete(index);
		}
		this.pageItemMap.delete(index);
		this.syncActiveEditShells();
	}

	acquireHandle(corner) {
		const bucket = this.handlePool.get(corner);
		let handle = bucket?.length ? bucket.pop() : null;
		if (!handle) {
			handle = document.createElement("span");
			handle.className = `edit-handle edit-${corner}`;
			handle.dataset.corner = corner;
		} else {
			clearSelectionHandleStyle(handle);
			if (handle.title) handle.removeAttribute("title");
		}
		return handle;
	}

	releaseHandle(handle) {
		if (!handle) return;
		const corner = handle.dataset?.corner;
		handle.remove();
		if (!corner) return;
		clearSelectionHandleStyle(handle);
		if (handle.title) handle.removeAttribute("title");
		let bucket = this.handlePool.get(corner);
		if (!bucket) {
			bucket = [];
			this.handlePool.set(corner, bucket);
		}
		if (bucket.length < 16) bucket.push(handle);
	}

	releaseHandlesIn(node) {
		if (!node) return;
		for (const child of [...node.children]) {
			if (child.dataset?.corner) this.releaseHandle(child);
		}
	}

	singleSelectionHandles(item) {
		const handles = !canEditObject(item, "transform") ? [] : lineShape(item.shape) ? ["start", "end"]
			: item.shape || item.oriented || canEditObject(item, "stretch") ? ["nw", "n", "ne", "e", "se", "s", "sw", "w"]
				: item.type === "TextObject" && canEditObject(item, "reflow") && canEditObject(item, "layoutKnown") && isAxisAlignedMatrix(item.textFrame?.matrix)
					? ["nw", "ne", "sw", "se", "w", "e"] : ["nw", "ne", "sw", "se"];
		if (canRotateObject(item)) handles.push("rotate");
		return handles;
	}

	syncSingleSelectionHandles(item) {
		if (!item?.node) return;
		const wanted = this.singleSelectionHandles(item);
		const existing = new Map();
		for (const child of [...item.node.children]) {
			const corner = child.dataset.corner;
			if (!corner) continue;
			if (wanted.includes(corner) && !existing.has(corner)) existing.set(corner, child);
			else this.releaseHandle(child);
		}
		for (const corner of wanted) {
			let handle = existing.get(corner);
			if (!handle) {
				handle = this.acquireHandle(corner);
				item.node.append(handle);
			} else {
				clearSelectionHandleStyle(handle);
			}
			if (item.type === "TextObject" && (corner === "w" || corner === "e")) {
				const title = isFixedTextWidth(item) ? "拖动调宽，双击自适应" : "拖动调宽";
				if (handle.title !== title) handle.title = title;
			} else if (handle.title) {
				handle.removeAttribute("title");
			}
		}
	}

	hydrateObjectDetail(index, detail, options = null) {
		if (!detail || detail.id == null) return null;
		const entry = this.pageItemMap.get(index);
		if (!entry) return null;
		const item = entry.byId.get(detail.id);
		if (!item) return null;
		const kept = {
			order: item.order,
			index: item.index,
			page: item.page,
			node: item.node,
			surface: item.surface,
			layer: item.layer,
			virtual: item.virtual,
			artwork: item.artwork,
			contour: item.contour,
			_tableFrame: item._tableFrame,
			_tableOverlay: item._tableOverlay,
		};
		Object.assign(item, detail, kept);
		item.lite = false;
		item.framed = Boolean(item.frame && !item.shape && !item.oriented || framedShape(item.shape) || framedShape(item.oriented?.kind));
		item.needContour = item.type === "PathObject" && Boolean(item.shape || item.oriented || item.framed || item.outline || item.contours?.length);
		delete item._contourKey;
		delete item.hitPaths;
		if (item.contour?.svg) {
			item.contour.svg.remove();
			item.contour = null;
		}
		if (item.node) {
			item.node.classList.toggle("read-only", !canEditObject(item, "move"));
			const title = objectEditReason(item);
			if (item.node.title !== title) item.node.title = title;
			item.node.classList.toggle("edit-contour", item.needContour);
			item.node.classList.toggle("edit-framed", item.framed);
			const isTable = item.type === "TableObject";
			item.node.classList.toggle("edit-table", isTable);
			if (isTable) {
				let frame = item._tableFrame?.parentNode === item.node ? item._tableFrame : item.node.querySelector(":scope > .edit-table-frame");
				if (!frame) {
					frame = document.createElement("div");
					frame.className = "edit-table-frame";
					item.node.prepend(frame);
				}
				item._tableFrame = frame;
			} else {
				if (item._tableFrame) {
					item._tableFrame.remove();
					item._tableFrame = null;
				}
				if (item._tableOverlay) {
					item._tableOverlay.remove();
					item._tableOverlay = null;
				}
			}
		}
		if (this.selected === item && !this.drag && !this.input) {
			this.ensureNode(item);
			if (item.node) {
				item.node.classList.add("selected");
				item.node.classList.remove("multi-selected");
				item.node.setAttribute("data-pressed", "true");
			}
			if (item.needContour) this.ensureContour(item);
			this.syncSingleSelectionHandles(item);
			this.place(item);
		} else if (this.isSelectedItem(item) && !this.drag) {
			if (item.needContour && this.selectedSet.size <= VIRTUAL_EDIT_THRESHOLD) {
				this.ensureContour(item);
			}
			if (item.node && !this.input) this.place(item);
			if (!options?.deferMultiSync && this.selected?.items && !this.input) this.syncMultiSelection();
		} else if (this.hovered === item && item.needContour && this.enabled && !this.tool && !this.input && !this.crop) {
			this.ensureContour(item);
			this.place(item);
		} else if (item.node && !this.drag && !this.input) {
			this.place(item);
		}
		return item;
	}

	syncMultiSelection() {
		const selected = this.selected;
		if (!selected?.items?.length || !selected.node) return;
		Object.assign(selected, selectionBounds(selected.items));
		const corners = canEditObject(selected, "transform") ? ["nw", "ne", "sw", "se"] : [];
		if (canRotateObject(selected)) corners.push("rotate");
		const existing = [...selected.node.children].map(handle => handle.dataset.corner || "");
		if (existing.length !== corners.length || existing.some((corner, idx) => corner !== corners[idx])) {
			this.releaseHandlesIn(selected.node);
			selected.node.replaceChildren();
			for (const corner of corners) selected.node.append(this.acquireHandle(corner));
		}
		this.place(selected);
	}

	setTool(tool) {
		this.cancel();
		this.setHovered(null);
		const wasErase = this.tool.startsWith("erase-");
		const isErase = Boolean(tool && tool.startsWith("erase-"));
		const isBrush = this.isBrushTool(tool);
		if (isErase && !wasErase) {
			const selected = this.items();
			const scopePage = selected[0]?.index;
			const scopeParent = selected.length ? this.activeParent(scopePage, selected) : "";
			this.eraseScope = scopeParent ? { index: scopePage, parent: scopeParent } : null;
		} else if (!isErase) {
			this.eraseScope = null;
		}
		this.tool = tool;
		this.viewer.classList.toggle("editing-draw", Boolean(tool) && !isBrush);
		this.viewer.classList.toggle("editing-brush-pick", tool === "brush-pick");
		this.viewer.classList.toggle("editing-brush-apply", tool === "brush-apply");
		this.viewer.classList.remove("brush-invalid");
		if (this.input?.input) {
			this.input.input.classList.toggle("editing-brush-apply", tool === "brush-apply");
		}
		if (tool && !isBrush) {
			this.select(null);
		}
		this.options.onTool?.(tool);
	}

	mount(index, page, surface) {
		const crop = this.crop?.item.index === index ? this.crop : null;
		const keepCrop = Boolean(crop && !crop.committing);
		if (crop) this.closeCrop(true);
		const pending = this.pendingSelection?.index === index;
		const prevSelectedIds = new Set(this.items().filter(item => item.index === index && typeof item.id === "string").map(item => item.id));
		const selected = new Set(pending ? this.pendingSelection.ids || page.objects.slice(-1).map(item => item.id) : prevSelectedIds);
		const prevHoveredId = this.hovered?.index === index ? this.hovered.id : null;
		if (prevHoveredId != null) this.hovered = null;
		const selection = [], items = [];
		const existingLayer = surface.querySelector(":scope > .edit-layer:not(.edit-selection):not(.edit-crop)");
		const existingEntry = this.pageItemMap.get(index);
		const reuse = Boolean(existingLayer && existingEntry?.layer === existingLayer);
		const oldById = reuse ? existingEntry.byId : null;
		const layer = reuse ? existingLayer : document.createElement("div");
		if (!reuse) {
			existingLayer?.remove();
			layer.className = "edit-layer";
		}
		const artwork = getSurfaceArtworkMap(surface);
		const ranked = new Array(page.objects.length);
		for (let i = 0; i < page.objects.length; i++) {
			const object = page.objects[i];
			let order = artwork.get(object.id)?.order;
			if (order === undefined && typeof object.id === "string") {
				const slash = object.id.indexOf("/");
				if (slash >= 0) order = artwork.get(object.id.slice(0, slash))?.order;
			}
			ranked[i] = { object, order: order ?? 0, index: i };
		}
		ranked.sort((a, b) => a.order - b.order || a.index - b.index);
		const virtual = true;
		layer.dataset.virtual = "1";
		const seenIds = new Set();
		const mountedNodes = [];
		const byId = new Map();
		const pageSize = { width: page.width, height: page.height };
		for (let order = 0; order < ranked.length; order++) {
			const object = ranked[order].object;
			const oldItem = !seenIds.has(object.id) ? oldById?.get(object.id) : null;
			seenIds.add(object.id);
			const framed = Boolean(object.frame && !object.shape && !object.oriented || framedShape(object.shape) || framedShape(object.oriented?.kind));
			const needContour = object.type === "PathObject" && Boolean(object.shape || object.oriented || framed || object.outline || object.contours?.length);
			const isSelected = selected.has(object.id);
			const isHovered = prevHoveredId !== null && object.id === prevHoveredId;
			const needNode = !virtual || isSelected && selected.size <= VIRTUAL_EDIT_THRESHOLD || isHovered || Boolean(object.note);
			const artNode = artwork.get(object.id)?.node;
			if (!needNode && oldItem && !oldItem.node && oldItem._source === object && oldItem.order === order && oldItem.surface === surface && oldItem.layer === layer && oldItem.page.width === pageSize.width && oldItem.page.height === pageSize.height) {
				oldItem.artwork = artNode;
				items.push(oldItem);
				byId.set(oldItem.id, oldItem);
				if (isSelected) selection.push(oldItem);
				if (isHovered) this.hovered = oldItem;
				continue;
			}
			const item = { ...object, _source: object, order, index, page: pageSize, node: null, surface, layer, virtual, framed, needContour };
			item.artwork = artNode;
			let sameContour = false;
			if (needContour && (oldItem?.hitPaths || oldItem?.contour)) {
				sameContour = getContourKey(oldItem) === getContourKey(item);
			}
			if (needContour && oldItem?.hitPaths && sameContour
				&& oldItem.x === item.x && oldItem.y === item.y && oldItem.width === item.width && oldItem.height === item.height
				&& oldItem.contours?.length === item.contours?.length
				&& (!item.contours || item.contours.every((contour, i) => Boolean(contour.evenOdd) === Boolean(oldItem.contours[i]?.evenOdd)))) {
				item.hitPaths = oldItem.hitPaths;
			}
			if (needNode) {
				let node = oldItem?.node;
				if (!node) {
					node = document.createElement("div");
					node.className = "edit-object";
					node.tabIndex = 0;
				}
				node.classList.toggle("read-only", !canEditObject(object, "move"));
				const title = objectEditReason(object);
				if (node.title !== title) node.title = title;
				const oldNote = oldItem?.node ? node.querySelector(":scope > .edit-note-icon") : null;
				if (object.note) {
					if (!oldNote) {
						const icon = document.createElement("span");
						icon.className = "edit-note-icon";
						icon.textContent = "\u24d8";
						node.append(icon);
					}
				} else if (oldNote) {
					oldNote.remove();
				}
				if (needContour) {
					node.classList.add("edit-contour");
					node.classList.toggle("edit-framed", framed);
					if (oldItem?.contour && sameContour) {
						item.contour = oldItem.contour;
						if (!isSelected && !isHovered && item.contour.svg.parentNode === node) item.contour.svg.remove();
					} else {
						oldItem?.contour?.svg.remove();
					}
				} else {
					node.classList.remove("edit-contour", "edit-framed");
					oldItem?.contour?.svg.remove();
				}
				const isTable = object.type === "TableObject";
				node.classList.toggle("edit-table", isTable);
				const oldTableFrame = oldItem?._tableFrame?.parentNode === node ? oldItem._tableFrame : node.querySelector(":scope > .edit-table-frame");
				const oldTableOverlay = oldItem?._tableOverlay?.parentNode === node ? oldItem._tableOverlay : node.querySelector(":scope > .edit-table-overlay");
				if (isTable) {
					let frame = oldTableFrame;
					if (!frame) {
						frame = document.createElement("div");
						frame.className = "edit-table-frame";
						node.append(frame);
					}
					item._tableFrame = frame;
					if (oldTableOverlay) item._tableOverlay = oldTableOverlay;
				} else {
					oldTableFrame?.remove();
					oldTableOverlay?.remove();
				}
				item.node = node;
				this.nodes.set(node, item);
				mountedNodes.push(node);
				if (needContour && (isSelected && selected.size <= VIRTUAL_EDIT_THRESHOLD || isHovered)) {
					this.ensureContour(item);
				}
				const unchanged = Boolean(oldItem?.node && !oldItem.previewed && !prevSelectedIds.has(object.id) && !isSelected && !isHovered
					&& !node.style.transform && !item.artwork?.hasAttribute("transform")
					&& oldItem.x === item.x && oldItem.y === item.y && oldItem.width === item.width && oldItem.height === item.height
					&& !item.oriented && !oldItem.oriented && !item.frame && !oldItem.frame && !item.shape && !oldItem.shape && !item.textFrame && !oldItem.textFrame
					&& !item.table && !oldItem.table
					&& (!item.contour || sameContour));
				if (!unchanged) this.place(item);
			} else if (oldItem?.node) {
				this.nodes.delete(oldItem.node);
				oldItem.node.remove();
			}
			items.push(item);
			byId.set(item.id, item);
			if (isSelected) selection.push(item);
			if (isHovered) this.hovered = item;
		}
		if (reuse) {
			const retained = new Set(mountedNodes);
			for (let i = layer.childNodes.length - 1; i >= 0; i--) {
				const child = layer.childNodes[i];
				if (!retained.has(child)) child.remove();
			}
			for (let i = 0; i < mountedNodes.length; i++) {
				const node = mountedNodes[i];
				if (layer.childNodes[i] !== node) layer.insertBefore(node, layer.childNodes[i] || null);
			}
		} else {
			if (mountedNodes.length) layer.append(...mountedNodes);
			surface.append(layer);
		}
		const prevPage = reuse ? this.pages.get(surface) : null;
		const prevFrame = this.indexFrames.get(index);
		if (prevFrame) {
			cancelAnimationFrame(prevFrame);
			this.indexFrames.delete(index);
		}
		let hitIndex = null;
		let pendingIndex = null;
		if (prevPage?.hitIndex && prevPage.hitIndex.updateIncremental(oldById, items, byId)) {
			hitIndex = prevPage.hitIndex;
		} else if (items.length > INDEX_CHUNK_THRESHOLD) {
			pendingIndex = ObjectIndex.createIncremental(items);
		} else {
			hitIndex = new ObjectIndex(items);
		}
		const pageRecord = { index, width: page.width, height: page.height, items, hitIndex, pendingIndex, virtual, layer, cachedAlignment: null };
		this.pages.set(surface, pageRecord);
		this.pageItemMap.set(index, { layer, items, byId });
		if (pendingIndex) {
			const pump = () => {
				this.indexFrames.delete(index);
				if (this.pages.get(surface) !== pageRecord || !pageRecord.pendingIndex) return;
				if (pageRecord.pendingIndex.step(INDEX_CHUNK_BUDGET_MS)) {
					pageRecord.hitIndex = pageRecord.pendingIndex.index;
					pageRecord.pendingIndex = null;
				} else {
					this.indexFrames.set(index, requestAnimationFrame(pump));
				}
			};
			this.indexFrames.set(index, requestAnimationFrame(pump));
		}
		if (pending || selected.size) this.setSelection(selection, true);
		if (pending) this.pendingSelection = null;
		this.reconcileInkPreview(index, page, surface);
		this.syncActiveEditShells();
		if (keepCrop && selection.length === 1 && selection[0].id === crop.item.id
			&& selection[0].imageBounds && surface.querySelector(".ofd-svg")
			&& ["x", "y", "width", "height"].every(key => selection[0][key] === crop.item[key])) {
			this.startCrop(selection[0], crop.pagePreview);
			this.crop.box = { ...crop.box };
			this.paintCrop();
		} else if (keepCrop) {
			crop.pagePreview.urls.forEach(url => URL.revokeObjectURL(url));
		}
	}

	rebindArtwork(index, surface) {
		const entry = this.pageItemMap.get(index);
		if (!entry || !surface) return;
		const artwork = getSurfaceArtworkMap(surface);
		for (let i = 0; i < entry.items.length; i++) {
			const item = entry.items[i];
			item.artwork = artwork.get(item.id)?.node;
		}
		if (this.drag?.item?.index === index) {
			const dragItem = this.drag.item;
			if (dragItem.items) {
				for (let i = 0; i < dragItem.items.length; i++) {
					dragItem.items[i].artwork = artwork.get(dragItem.items[i].id)?.node;
				}
			} else if (dragItem.id) {
				dragItem.artwork = artwork.get(dragItem.id)?.node;
			}
		}
	}

	ensureMultiDragGroup(item) {
		if (item._dragGroup !== undefined) return item._dragGroup;
		const selectedSet = new Set();
		for (let i = 0; i < item.items.length; i++) {
			const art = item.items[i].artwork;
			if (art && art.parentNode) selectedSet.add(art);
		}
		if (!selectedSet.size) return item._dragGroup = null;
		const parents = new Map();
		for (const art of selectedSet) {
			let nested = false;
			for (let cur = art.parentNode; cur; cur = cur.parentNode) {
				if (selectedSet.has(cur)) {
					nested = true;
					break;
				}
			}
			if (nested) continue;
			const parent = art.parentNode;
			let set = parents.get(parent);
			if (!set) {
				set = new Set();
				parents.set(parent, set);
			}
			set.add(art);
		}
		const plans = [];
		for (const [parent, set] of parents) {
			const entries = [];
			for (let child = parent.firstChild; child; child = child.nextSibling) {
				if (set.has(child)) entries.push({ art: child, next: child.nextSibling });
			}
			if (entries.length) plans.push({ parent, entries });
		}
		if (!plans.length) return item._dragGroup = null;
		const groups = [];
		for (let i = 0; i < plans.length; i++) {
			const { parent, entries } = plans[i];
			const group = document.createElementNS(SVG_NAMESPACE, "g");
			group.classList.add("edit-drag-group");
			const last = entries[entries.length - 1];
			parent.insertBefore(group, last.next && last.next.parentNode === parent ? last.next : null);
			for (let j = 0; j < entries.length; j++) group.append(entries[j].art);
			groups.push({ group, parent, entries });
		}
		return item._dragGroup = { groups };
	}

	unmountMultiDragGroup(item) {
		const record = item?._dragGroup;
		if (!record) return;
		item._dragGroup = undefined;
		const { groups } = record;
		for (let i = 0; i < groups.length; i++) {
			const { group, parent, entries } = groups[i];
			if (group.parentNode !== parent) continue;
			for (let j = entries.length - 1; j >= 0; j--) {
				const { art, next } = entries[j];
				if (art.parentNode !== group) continue;
				const ref = next && next.parentNode === parent ? next : group.nextSibling;
				parent.insertBefore(art, ref);
			}
			group.remove();
		}
	}

	mountDragProxy(drag) {
		if (!drag || drag.skipProxy || drag.proxyOverlay || !drag.item?.surface) return;
		const item = drag.item;
		const surface = item.surface;
		const members = item.items || [item];
		if (members.length > DRAG_PROXY_MAX_MEMBERS) {
			drag.skipProxy = true;
			return;
		}
		const srcSvg = surface.querySelector(":scope > .ofd-svg");
		let estimatedNodes = 0;
		const preSeen = new Set();
		for (let i = 0; i < members.length; i++) {
			const art = members[i].artwork;
			if (!art || !art.isConnected || preSeen.has(art)) continue;
			preSeen.add(art);
			estimatedNodes += countSubtreeNodesBounded(art, DRAG_PROXY_MAX_CLONE_NODES - estimatedNodes);
			if (estimatedNodes > DRAG_PROXY_MAX_CLONE_NODES) {
				drag.skipProxy = true;
				return;
			}
		}
		const overlay = document.createElementNS(SVG_NAMESPACE, "svg");
		overlay.classList.add("edit-drag-overlay");
		const viewBox = srcSvg?.getAttribute("viewBox") || `0 0 ${item.page.width} ${item.page.height}`;
		overlay.setAttribute("viewBox", viewBox);
		const hidden = [];
		const seenArt = new Set();
		const stripIds = root => {
			if (root.hasAttribute?.("id")) root.removeAttribute("id");
			const nodes = root.querySelectorAll?.("[id]");
			if (nodes) {
				for (let i = 0; i < nodes.length; i++) nodes[i].removeAttribute("id");
			}
		};
		const wrapAncestors = (art, clone) => {
			let wrapped = clone;
			for (let cur = art.parentNode; cur && cur !== srcSvg && cur.nodeType === 1; cur = cur.parentNode) {
				const tag = (cur.localName || cur.tagName || "").toLowerCase();
				if (tag !== "g" && tag !== "svg") continue;
				const g = document.createElementNS(SVG_NAMESPACE, "g");
				for (const attr of ["transform", "opacity", "clip-path", "mask", "fill", "stroke", "fill-opacity", "stroke-opacity", "fill-rule", "stroke-width", "stroke-linecap", "stroke-linejoin", "stroke-dasharray", "font-family", "font-size", "font-weight", "font-style"]) {
					const val = cur.getAttribute(attr);
					if (val !== null) g.setAttribute(attr, val);
				}
				g.append(wrapped);
				wrapped = g;
			}
			return wrapped;
		};
		for (let i = 0; i < members.length; i++) {
			const member = members[i];
			const art = member.artwork;
			if (art && art.isConnected && !seenArt.has(art)) {
				let nested = false;
				for (let cur = art.parentNode; cur; cur = cur.parentNode) {
					if (seenArt.has(cur)) { nested = true; break; }
				}
				if (nested) continue;
				seenArt.add(art);
				const clone = art.cloneNode(true);
				clone.classList?.remove("edit-drag-hidden");
				stripIds(clone);
				overlay.append(wrapAncestors(art, clone));
				art.classList.add("edit-drag-hidden");
				hidden.push(art);
			} else if (!art) {
				if (member.contours?.length) {
					for (let j = 0; j < member.contours.length; j++) {
						const path = document.createElementNS(SVG_NAMESPACE, "path");
						path.setAttribute("d", member.contours[j].path);
						path.setAttribute("fill", "var(--accent-soft)");
						path.setAttribute("stroke", "var(--accent)");
						path.setAttribute("stroke-width", "0.35");
						path.setAttribute("vector-effect", "non-scaling-stroke");
						overlay.append(path);
					}
				} else if (member.outline) {
					const path = document.createElementNS(SVG_NAMESPACE, "path");
					path.setAttribute("d", member.outline);
					path.setAttribute("fill", "var(--accent-soft)");
					path.setAttribute("stroke", "var(--accent)");
					path.setAttribute("stroke-width", "0.35");
					path.setAttribute("vector-effect", "non-scaling-stroke");
					overlay.append(path);
				} else {
					const rect = document.createElementNS(SVG_NAMESPACE, "rect");
					rect.setAttribute("x", String(member.x));
					rect.setAttribute("y", String(member.y));
					rect.setAttribute("width", String(Math.max(0.5, member.width)));
					rect.setAttribute("height", String(Math.max(0.5, member.height)));
					rect.setAttribute("fill", "var(--accent-soft)");
					rect.setAttribute("stroke", "var(--accent)");
					rect.setAttribute("stroke-width", "1");
					rect.setAttribute("stroke-dasharray", "3 2");
					rect.setAttribute("vector-effect", "non-scaling-stroke");
					overlay.append(rect);
				}
			}
		}
		surface.append(overlay);
		drag.proxyOverlay = overlay;
		drag.proxyHidden = hidden;
	}

	unmountDragProxy(drag) {
		if (!drag) return;
		if (drag.proxyOverlay) {
			drag.proxyOverlay.remove();
			drag.proxyOverlay = null;
		}
		if (drag.proxyHidden) {
			for (let i = 0; i < drag.proxyHidden.length; i++) {
				const art = drag.proxyHidden[i];
				art.classList.remove("edit-drag-hidden");
				if (!art.classList.length) art.removeAttribute("class");
			}
			drag.proxyHidden = null;
		}
	}

	place(item, change = { x: 0, y: 0, scale: 1 }) {
		if (change.angle) {
			if (item._dragGroup) this.unmountMultiDragGroup(item);
			item.previewed = true;
			const { x: cx, y: cy } = change.center || rotationCenter(item);
			const cxPx = cx * PX_PER_MM, cyPx = cy * PX_PER_MM;
			const rotateNode = (node, fallbackX, fallbackY) => {
				if (!node) return;
				const left = Number.parseFloat(node.style.left);
				const top = Number.parseFloat(node.style.top);
				const originX = cxPx - (Number.isFinite(left) ? left : fallbackX * PX_PER_MM);
				const originY = cyPx - (Number.isFinite(top) ? top : fallbackY * PX_PER_MM);
				node.style.transformOrigin = `${originX}px ${originY}px`;
				node.style.transform = `rotate(${change.angle}deg)`;
			};
			if (this.drag?.item === item && !this.drag.proxyOverlay) this.mountDragProxy(this.drag);
			const activeProxy = this.drag?.item === item ? this.drag.proxyOverlay : null;
			if (activeProxy) {
				activeProxy.style.transformOrigin = `${cxPx}px ${cyPx}px`;
				activeProxy.style.transform = `rotate(${change.angle}deg)`;
				for (const member of item.items || [item]) {
					member.previewed = true;
					if (item.items && member.node) rotateNode(member.node, member.x, member.y);
				}
				rotateNode(item.node, item.x, item.y);
				return;
			}
			for (const member of item.items || [item]) {
				member.previewed = true;
				member.artwork?.setAttribute("transform", `rotate(${change.angle} ${cx} ${cy})`);
				if (item.items && member.node) rotateNode(member.node, member.x, member.y);
			}
			rotateNode(item.node, item.x, item.y);
			return;
		}
		if (change.scale === 1 && (change.x || change.y)) {
			item.previewed = true;
			const tx = change.x * PX_PER_MM, ty = change.y * PX_PER_MM;
			const translateCss = `translate3d(${tx}px, ${ty}px, 0)`;
			if (item.node) {
				item.node.style.transformOrigin = "";
				item.node.style.transform = translateCss;
			}
			if (item.items) {
				for (let i = 0; i < item.items.length; i++) {
					const member = item.items[i];
					member.previewed = true;
					if (member.node) {
						member.node.style.transformOrigin = "";
						member.node.style.transform = translateCss;
					}
				}
			}
			const activeProxy = this.drag?.item === item ? this.drag.proxyOverlay : null;
			if (activeProxy) {
				activeProxy.style.transformOrigin = "";
				activeProxy.style.transform = translateCss;
				return;
			}
			if (this.drag?.proxyOverlay) return;
			if (item.items && item.items.length > 1) {
				const groupRecord = this.ensureMultiDragGroup(item);
				const translate = `translate(${change.x} ${change.y})`;
				if (groupRecord) {
					for (let i = 0; i < groupRecord.groups.length; i++) {
						groupRecord.groups[i].group.setAttribute("transform", translate);
					}
				} else {
					for (let i = 0; i < item.items.length; i++) {
						item.items[i].artwork?.setAttribute("transform", translate);
					}
				}
			} else if (item.artwork) {
				item.artwork.setAttribute("transform", `translate(${change.x} ${change.y})`);
			}
			return;
		}
		if (this.drag?.item === item && this.drag.corner && !this.drag.proxyOverlay && change.scale !== 1) {
			this.mountDragProxy(this.drag);
		}
		const activeScaleProxy = this.drag?.item === item ? this.drag.proxyOverlay : null;
		if (activeScaleProxy) {
			if (change.x || change.y || change.scale !== 1) {
				const scale = change.scale, x = item.x * (1 - scale) + change.x, y = item.y * (1 - scale) + change.y;
				activeScaleProxy.style.transformOrigin = "0 0";
				activeScaleProxy.style.transform = `translate3d(${x * PX_PER_MM}px, ${y * PX_PER_MM}px, 0) scale(${scale})`;
			} else {
				activeScaleProxy.style.transformOrigin = "";
				activeScaleProxy.style.transform = "";
			}
		}
		if (item._dragGroup) this.unmountMultiDragGroup(item);
		item.previewed = Boolean(change.x || change.y || change.scale !== 1);
		if (item.node) {
			item.node.style.transform = "";
			item.node.style.transformOrigin = "";
		}
		if (item.items) {
			for (const member of item.items) this.place(member, {
				x: change.x + (member.x - item.x) * (change.scale - 1),
				y: change.y + (member.y - item.y) * (change.scale - 1), scale: change.scale,
			});
		}
		if (item.artwork && !activeScaleProxy && !this.drag?.proxyOverlay) {
			const scale = change.scale, x = item.x * (1 - scale) + change.x, y = item.y * (1 - scale) + change.y;
			if (x || y || scale !== 1) item.artwork.setAttribute("transform", `translate(${x} ${y}) scale(${scale})`);
			else item.artwork.removeAttribute("transform");
		}
		if (!item.node) return;
		if (item.oriented) {
			this.placeOriented(item, item.oriented.box, change);
			return;
		}
		if (item.frame) {
			this.placeFrame(item, change);
			return;
		}
		if (item.type === "TableObject" && item.table?.matrix) {
			this.placeTable(item, { x: 0, y: 0, width: item.table.width, height: item.table.height }, change);
			return;
		}
		if (item.shape) {
			this.placeShape(item, { x: item.geometry.x + change.x + (item.geometry.x - item.x) * (change.scale - 1),
				y: item.geometry.y + change.y + (item.geometry.y - item.y) * (change.scale - 1),
				width: item.geometry.width * change.scale, height: item.geometry.height * change.scale });
			return;
		}
		Object.assign(item.node.style, {
			left: `${(item.x + change.x) * PX_PER_MM}px`, top: `${(item.y + change.y) * PX_PER_MM}px`,
			width: `${item.width * change.scale * PX_PER_MM}px`, height: `${item.height * change.scale * PX_PER_MM}px`,
		});
		clearSelectionHandleStyles(item.node);
		if (item.contour?.svg) item.contour.svg.setAttribute("viewBox", `${item.x} ${item.y} ${item.width} ${item.height}`);
		if (item.textFrame) this.placeTextHandles(item, textFrameBox(item), item, change.scale);
	}

	restoreItem(item) {
		if (!item) return;
		if (item._dragGroup) this.unmountMultiDragGroup(item);
		const alive = member => this.pageItem(member.index, member.id) === member
			&& (!member.node || member.node.isConnected && this.nodes.get(member.node) === member);
		if (item.items) {
			if (item.node?.isConnected && this.nodes.get(item.node) === item && item.items.every(alive)) {
				this.place(item);
				return;
			}
			for (const member of item.items) {
				if (alive(member)) this.place(member);
			}
			return;
		}
		if (alive(item)) this.place(item);
	}

	placeTextHandles(item, box, bounds, scale = 1) {
		if (!item.node) return;
		const [a, b, c, d, e, f] = item.textFrame.matrix;
		for (const handle of item.node.children) {
			if (handle.dataset.corner !== "w" && handle.dataset.corner !== "e") continue;
			const x = box.x + (handle.dataset.corner === "e" ? box.width : 0), y = box.y + box.height / 2;
			handle.style.left = `${(a * x + c * y + e - bounds.x) * scale * PX_PER_MM}px`;
			handle.style.top = `${(b * x + d * y + f - bounds.y) * scale * PX_PER_MM}px`;
			handle.style.cursor = Math.abs(a) < 1e-9 ? "var(--resize-vertical, ns-resize)" : "var(--resize-horizontal, ew-resize)";
		}
	}

	placeOriented(item, box, change = { x: 0, y: 0, scale: 1 }) {
		if (!item.node) return;
		const frame = item.oriented;
		const bounds = this.placeFramedBox(item, frame.matrix, box, change);
		if (item.contour?.svg) {
			const { svg, path, frame: rect } = item.contour;
			svg.setAttribute("viewBox", `${bounds.x} ${bounds.y} ${bounds.width} ${bounds.height}`);
			path.setAttribute("transform", `matrix(${frame.matrix.join(" ")})`);
			paintShape(path, frame.kind, box);
			if (rect) {
				rect.setAttribute("transform", `matrix(${frame.matrix.join(" ")})`);
				paintShape(rect, "rectangle", box);
			}
		}
	}

	placeFrame(item, change = { x: 0, y: 0, scale: 1 }) {
		if (!item.node) return;
		const frame = item.frame, box = frame.box;
		const bounds = this.placeFramedBox(item, frame.matrix, box, change);
		if (item.contour?.svg) {
			const { svg, frame: rect } = item.contour;
			svg.setAttribute("viewBox", `${bounds.x} ${bounds.y} ${bounds.width} ${bounds.height}`);
			if (rect) {
				rect.setAttribute("transform", `matrix(${frame.matrix.join(" ")})`);
				paintShape(rect, "rectangle", box);
			}
		}
	}

	placeTable(item, box, change = { x: 0, y: 0, scale: 1 }) {
		if (!item.node || !item.table?.matrix) return;
		const matrix = item.table.matrix;
		const bounds = this.placeFramedBox(item, matrix, box, change);
		const [a, b, c, d, e, f] = matrix;
		const scale = change.scale;
		const tx = (a * box.x + c * box.y + e - bounds.x) * scale * PX_PER_MM;
		const ty = (b * box.x + d * box.y + f - bounds.y) * scale * PX_PER_MM;
		const tableScale = scale * ((Math.hypot(a, b) + Math.hypot(c, d)) / 2 || 1);
		const transform = `matrix(${a * scale},${b * scale},${c * scale},${d * scale},${tx},${ty})`;
		const width = `${box.width * PX_PER_MM}px`, height = `${box.height * PX_PER_MM}px`;
		let frame = item._tableFrame;
		if (!frame || frame.parentNode !== item.node) {
			frame = item._tableFrame = item.node.querySelector(":scope > .edit-table-frame");
		}
		if (frame) {
			Object.assign(frame.style, { width, height, transform });
			frame.style.setProperty("--table-scale", String(tableScale));
		}
		let overlay = item._tableOverlay;
		if (!overlay || overlay.parentNode !== item.node) {
			overlay = item._tableOverlay = item.node.querySelector(":scope > .edit-table-overlay");
		}
		if (overlay) {
			Object.assign(overlay.style, { width, height, transform });
			overlay.style.setProperty("--table-scale", String(tableScale));
			overlay.style.setProperty("--table-w", width);
			overlay.style.setProperty("--table-h", height);
		}
	}

	placeFramedBox(item, matrix, box, change = { x: 0, y: 0, scale: 1 }) {
		const bounds = transformedBox(box, matrix), scale = change.scale;
		if (!item.node) return bounds;
		const [a, b, c, d, e, f] = matrix;
		Object.assign(item.node.style, {
			left: `${(item.x + change.x + (bounds.x - item.x) * scale) * PX_PER_MM}px`,
			top: `${(item.y + change.y + (bounds.y - item.y) * scale) * PX_PER_MM}px`,
			width: `${bounds.width * scale * PX_PER_MM}px`, height: `${bounds.height * scale * PX_PER_MM}px`,
		});
		for (const handle of item.node.children) {
			const corner = handle.dataset.corner;
			if (!corner) continue;
			if (corner === "rotate") {
				handle.style.cursor = "";
				const topX = a * (box.x + box.width / 2) + c * box.y + e;
				const topY = b * (box.x + box.width / 2) + d * box.y + f;
				const nyLen = Math.hypot(c, d) || 1;
				placeRotateHandle(handle, (topX - bounds.x) * scale * PX_PER_MM, (topY - bounds.y) * scale * PX_PER_MM, -c / nyLen, -d / nyLen);
				continue;
			}
			const x = box.x + box.width * (corner.includes("w") ? 0 : corner.includes("e") ? 1 : .5);
			const y = box.y + box.height * (corner.includes("n") ? 0 : corner.includes("s") ? 1 : .5);
			handle.style.left = `${(a * x + c * y + e - bounds.x) * scale * PX_PER_MM}px`;
			handle.style.top = `${(b * x + d * y + f - bounds.y) * scale * PX_PER_MM}px`;
			handle.style.cursor = orientedCursor(corner, matrix, this.options.rotation());
			handle.style.removeProperty("--rotate-stem");
		}
		return bounds;
	}

	placeShape(item, box) {
		if (!item.node) return;
		const x = Math.min(box.x, box.x + box.width), y = Math.min(box.y, box.y + box.height);
		Object.assign(item.node.style, {
			left: `${x * PX_PER_MM}px`, top: `${y * PX_PER_MM}px`,
			width: `${Math.abs(box.width) * PX_PER_MM}px`, height: `${Math.abs(box.height) * PX_PER_MM}px`,
		});
		if (lineShape(item.shape)) {
			const length = Math.hypot(box.width, box.height);
			const mx = (box.x + box.width / 2 - x) * PX_PER_MM, my = (box.y + box.height / 2 - y) * PX_PER_MM;
			const ux = length > 1e-9 ? box.height / length : 0, uy = length > 1e-9 ? -box.width / length : -1;
			for (const handle of item.node.children) {
				if (!handle.dataset.corner) continue;
				if (handle.dataset.corner === "rotate") {
					handle.style.cursor = "";
					placeRotateHandle(handle, mx, my, ux, uy);
					continue;
				}
				const end = handle.dataset.corner === "end";
				handle.style.left = `${(box.x + (end ? box.width : 0) - x) * PX_PER_MM}px`;
				handle.style.top = `${(box.y + (end ? box.height : 0) - y) * PX_PER_MM}px`;
				handle.style.cursor = "";
				handle.style.removeProperty("--rotate-stem");
			}
		} else {
			clearSelectionHandleStyles(item.node);
		}
		if (item.contour?.svg) {
			const { svg, path, frame: rect } = item.contour;
			const width = Math.abs(box.width), height = Math.abs(box.height);
			path.removeAttribute("transform");
			svg.setAttribute("viewBox", `0 0 ${width || 1} ${height || 1}`);
			paintShape(path, item.shape, lineShape(item.shape)
				? { x: box.x - x, y: box.y - y, width: box.width, height: box.height }
				: { x: 0, y: 0, width, height });
			if (rect) {
				rect.removeAttribute("transform");
				paintShape(rect, "rectangle", { x: 0, y: 0, width, height });
			}
		}
	}

	items() {
		return this.selected?.items || (this.selected ? [this.selected] : []);
	}

	setSelection(items, restoring = false) {
		const unique = [], seen = new Set();
		for (const item of items) {
			if (!item) continue;
			if (typeof item.id === "string") {
				if (seen.has(item.id)) continue;
				seen.add(item.id);
			} else if (unique.includes(item)) continue;
			unique.push(item);
		}
		items = unique.filter(item => {
			if (typeof item.id !== "string") return true;
			for (let slash = item.id.indexOf("/"); slash >= 0; slash = item.id.indexOf("/", slash + 1)) {
				if (seen.has(item.id.slice(0, slash))) return false;
			}
			return true;
		});
		this.cancelNudge();
		if (!restoring && items.length && !this.input) {
			const domSelection = document.getSelection();
			if (domSelection && !domSelection.isCollapsed) {
				const anchor = domSelection.anchorNode?.nodeType === 1 ? domSelection.anchorNode : domSelection.anchorNode?.parentElement;
				if (!anchor?.closest("input, textarea, [contenteditable]")) domSelection.removeAllRanges();
			}
		}
		const previous = this.selected;
		const oldItems = this.items();
		if (this.crop && (items.length !== 1 || items[0] !== this.crop.item)) this.closeCrop();
		if (this.selected?.items) {
			if (this.selected._dragGroup) this.unmountMultiDragGroup(this.selected);
			if (this.selected.node?.classList.contains("edit-selection")) {
				this.releaseHandlesIn(this.selected.node);
				this.selected.node.remove();
			}
		}
		this.selectedSet = new Set(items);
		this.selectedParentPrefixes.clear();
		for (let i = 0; i < items.length; i++) {
			const id = items[i]?.id;
			if (typeof id !== "string") continue;
			for (let slash = id.indexOf("/"); slash >= 0; slash = id.indexOf("/", slash + 1)) {
				this.selectedParentPrefixes.add(id.slice(0, slash));
			}
		}
		const mountMembers = items.length <= VIRTUAL_EDIT_THRESHOLD;
		for (const item of oldItems) {
			if (item.node) {
				item.node.classList.remove("selected", "multi-selected");
				item.node.setAttribute("data-pressed", "false");
				item.node.querySelector(".edit-table-overlay")?.remove();
				this.releaseHandlesIn(item.node);
			}
			if (!this.selectedSet.has(item) || !mountMembers) this.syncItemDOM(item);
		}
		this.selected = items.length < 2 ? items[0] || null : { ...selectionBounds(items), items,
			id: items.map(item => item.id), index: items[0].index, page: items[0].page, surface: items[0].surface };
		if (items.length > 1) {
			const node = document.createElement("div");
			node.className = "edit-layer edit-selection";
			const corners = canEditObject(this.selected, "transform") ? ["nw", "ne", "sw", "se"] : [];
			if (canRotateObject(this.selected)) corners.push("rotate");
			for (const corner of corners) node.append(this.acquireHandle(corner));
			this.selected.node = node;
			this.nodes.set(node, this.selected);
			if (mountMembers) {
				for (const item of items) {
					this.ensureNode(item);
					if (item.needContour) this.ensureContour(item);
				}
			}
			this.place(this.selected);
			this.selected.surface.append(node);
		} else if (items.length === 1) {
			const item = items[0];
			this.ensureNode(item);
			if (item.needContour) this.ensureContour(item);
			this.syncSingleSelectionHandles(item);
			this.place(item);
		}
		for (const item of items) {
			if (!item.node) continue;
			item.node.classList.add("selected");
			item.node.classList.toggle("multi-selected", items.length > 1);
			item.node.setAttribute("data-pressed", "true");
		}
		const oldParents = [...this.parentItems];
		for (const node of this.parentNodes) node.classList.remove("edit-parent");
		this.parentNodes.clear();
		this.parentItems.clear();
		for (const item of items) {
			if (!item.parent) continue;
			const parentItem = this.pageItem(item.index, item.parent);
			if (!parentItem) continue;
			this.parentItems.add(parentItem);
			const parentNode = this.ensureNode(parentItem);
			if (parentNode) { parentNode.classList.add("edit-parent"); this.parentNodes.add(parentNode); }
		}
		for (const oldParent of oldParents) {
			if (!this.parentItems.has(oldParent)) this.syncItemDOM(oldParent);
		}
		this.syncActiveEditShells();
		this.scheduleAlignmentPrebuild();
		this.options.onSelect(this.selected, previous, restoring);
	}

	buildAlignmentIndex(item, rect = null, rotation = this.options.rotation()) {
		const page = item?.surface ? this.pages.get(item.surface) : null;
		if (!page) return new AlignmentIndex([{ x: 0, y: 0, ...item.page }]);
		const selected = this.items();
		const selectedItems = new Set(selected);
		const selectedIds = new Set();
		const selectedAncestors = new Set();
		for (let i = 0; i < selected.length; i++) {
			const id = selected[i]?.id;
			if (typeof id !== "string") continue;
			selectedIds.add(id);
			for (let slash = id.indexOf("/"); slash >= 0; slash = id.indexOf("/", slash + 1)) {
				selectedAncestors.add(id.slice(0, slash));
			}
		}
		let candidates = page.items || [];
		if (candidates.length > ALIGNMENT_TARGET_LIMIT) {
			const surfaceRect = rect || this.getSurfaceRect(item.surface);
			const viewerRect = this.viewer.getBoundingClientRect();
			if (surfaceRect && surfaceRect.width > 0 && surfaceRect.height > 0) {
				const p1 = pagePoint(Math.max(surfaceRect.left, viewerRect.left), Math.max(surfaceRect.top, viewerRect.top), surfaceRect, item.page, rotation);
				const p2 = pagePoint(Math.min(surfaceRect.right, viewerRect.right), Math.min(surfaceRect.bottom, viewerRect.bottom), surfaceRect, item.page, rotation);
				const pad = 100;
				const minX = Math.min(p1.x, p2.x) - pad;
				const minY = Math.min(p1.y, p2.y) - pad;
				const maxX = Math.max(p1.x, p2.x) + pad;
				const maxY = Math.max(p1.y, p2.y) + pad;
				const hitIndex = this.ensureHitIndex(page);
				candidates = hitIndex.queryIntersects({ x: minX, y: minY, width: Math.max(1, maxX - minX), height: Math.max(1, maxY - minY) });
			}
		}
		const targets = [];
		for (let i = 0; i < candidates.length; i++) {
			const member = candidates[i];
			if (selectedItems.has(member)) continue;
			const id = member.id;
			if (typeof id === "string") {
				if (selectedIds.has(id) || selectedAncestors.has(id)) continue;
				let excluded = false;
				for (let slash = id.indexOf("/"); slash >= 0; slash = id.indexOf("/", slash + 1)) {
					if (selectedIds.has(id.slice(0, slash))) { excluded = true; break; }
				}
				if (excluded) continue;
			}
			targets.push(member);
			if (targets.length >= ALIGNMENT_TARGET_LIMIT) break;
		}
		targets.push({ x: 0, y: 0, ...item.page });
		return new AlignmentIndex(targets);
	}

	scheduleAlignmentPrebuild() {
		if (this.alignmentPrebuildFrame) {
			cancelAnimationFrame(this.alignmentPrebuildFrame);
			this.alignmentPrebuildFrame = 0;
		}
		const item = this.selected;
		if (!item?.surface || !this.enabled || this.drag || this.input || this.crop) return;
		const page = this.pages.get(item.surface);
		if (!page || page.items.length < 32) return;
		const selKey = (item.items || [item]).map(m => m.id).join("\0");
		this.alignmentPrebuildFrame = requestAnimationFrame(() => {
			this.alignmentPrebuildFrame = 0;
			if (this.selected !== item || this.drag || !item.surface?.isConnected) return;
			const curPage = this.pages.get(item.surface);
			if (curPage !== page || curPage.cachedAlignment?.selKey === selKey && curPage.cachedAlignment?.rectVer === this.rectVersion) return;
			curPage.cachedAlignment = {
				selKey,
				rectVer: this.rectVersion,
				index: this.buildAlignmentIndex(item, null, this.options.rotation()),
			};
		});
	}

	select(item, add = false) {
		if (!add || !item || this.selected && item.index !== this.selected.index) {
			this.setSelection(item ? [item] : []);
			return;
		}
		const items = this.items();
		this.setSelection(items.includes(item) ? items.filter(member => member !== item) : [...items, item]);
	}

	selectParent() {
		const item = this.selected;
		if (!item?.parent) return false;
		const parent = this.pageItem(item.index, item.parent);
		if (!parent) return false;
		this.select(parent);
		this.focus();
		return true;
	}

	selectAll(index) {
		if (!this.enabled || this.input || this.crop || this.drag || this.nudge || this.nudgeCommit || this.options.busy()) return;
		this.setTool("");
		document.getSelection()?.removeAllRanges();
		this.setSelection(this.pageItems(index));
		this.focus();
	}

	clear() {
		this.clearSeq++;
		clearDistributeGlyphWidthCache();
		this.clearSelection();
	}

	clearSelection() {
		this.closeText();
		this.closeCrop();
		this.cancel();
		this.pendingSelection = null;
		this.select(null);
		if (!this.tool.startsWith("erase-")) this.eraseScope = null;
	}

	start(event) {
		if (event.target === this.viewer) {
			const rect = this.viewer.getBoundingClientRect();
			const left = rect.left + (this.viewer.clientLeft || 0), top = rect.top + (this.viewer.clientTop || 0);
			if (event.clientX < left || event.clientX >= left + this.viewer.clientWidth
				|| event.clientY < top || event.clientY >= top + this.viewer.clientHeight) return;
		}
		if (this.nudge) {
			this.commitNudge();
			return;
		}
		if (this.input) {
			if (event.button === 0 && !this.input.input.contains(event.target)) {
				const target = this.targetAt(event);
				const surface = event.target.closest(".page-surface");
				const page = this.pages.get(surface);
				const point = target?.type === "TableObject" && target.surface
					? pagePoint(event.clientX, event.clientY, this.getSurfaceRect(target.surface), target.page, this.options.rotation())
					: null;
				if (this.tool === "brush-apply") {
					event.preventDefault();
					const clientX = event.clientX, clientY = event.clientY;
					const clearSeq = this.clearSeq;
					Promise.resolve(this.commitText()).then(committed => {
						if (!committed || this.clearSeq !== clearSeq || this.input || !this.enabled || this.options.busy() || this.tool !== "brush-apply") return;
						if (page) this.options.onPage?.(page.index);
						if (!target) return;
						const fresh = this.pageItem(target.index, target.id);
						if (!fresh) return;
						if (fresh.type === "TableObject" && this.options.canBrushTableCell?.(fresh)) {
							this.options.onBrushApplyTablePoint?.(fresh, { clientX, clientY, target: fresh.surface });
						} else {
							this.options.onBrushApply?.(fresh.index, [fresh], false);
						}
					});
					return;
				}
				if (this.input.composing) {
					this.input.pendingSelectTarget = { target, index: page?.index, point };
					this.commitText();
				} else {
					event.preventDefault();
					this.selectAfterText(target, page?.index, point);
				}
			}
			return;
		}
		const blocked = this.tool.startsWith("pen-") ? this.isInkBlocked() : this.options.busy();
		if (!this.enabled || blocked || this.nudgeCommit || event.button !== 0 || this.drag) {
			return;
		}
		this.clearHoverContourTimer();
		const viewerRect = this.viewer.getBoundingClientRect();
		const viewerMetrics = { viewerRect, viewerWidth: this.viewer.clientWidth, viewerHeight: this.viewer.clientHeight };
		if (this.crop) {
			if (!event.target.closest(".edit-crop")) {
				this.commitCrop();
				return;
			}
			event.preventDefault();
			this.focus();
			const { item, box } = this.crop;
			const rect = this.getSurfaceRect(item.surface), rotation = this.options.rotation();
			this.drag = { crop: true, box: { ...box }, pointerID: event.pointerId, corner: resizeCorner(this.crop.node, event),
				page: item.page, surface: item.surface, rect, rotation, ...viewerMetrics,
				origin: pagePoint(event.clientX, event.clientY, rect, item.page, rotation),
				clientX: event.clientX, clientY: event.clientY };
			this.capturePointer(event.pointerId);
			this.syncActiveEditShells();
			return;
		}
		if (this.tool) {
			const page = this.pages.get(event.target.closest(".page-surface"));
			if (page) this.options.onPage?.(page.index);
			if (this.tool === "brush-pick") {
				event.preventDefault();
				this.focus();
				const target = this.targetAt(event);
				if (target) this.options.onBrushPick?.(target, event);
				return;
			}
			if (this.tool === "brush-apply") {
				this.startBrushApply(event, viewerMetrics);
				return;
			}
			if (this.tool.startsWith("erase-")) this.startErase(event);
			else if (this.tool.startsWith("pen-")) this.startInk(event);
			else this.startShape(event);
			return;
		}
		if (event.altKey && !event.shiftKey && !event.ctrlKey && !event.metaKey && !event.target.dataset.corner) {
			this.cycleSelection(event);
			return;
		}
		if (event.target.closest(".edit-table-control:not(.edit-table-anchor)")) return;
		const anchorHit = Boolean(event.target.closest(".edit-table-anchor"));
		const target = anchorHit ? this.selected : this.targetAt(event);
		const page = this.pages.get(event.target.closest(".page-surface"));
		if (page) this.options.onPage?.(page.index);
		if (event.target.closest(".edit-object, .edit-selection") || target) event.preventDefault();
		this.focus();
		const additive = event.shiftKey || event.ctrlKey || event.metaKey;
		if (!target) {
			this.startMarquee(event, additive);
			return;
		}
		const wasSelected = target === this.selected;
		if (additive && !event.target.dataset.corner && !(target.type === "TableObject" && event.shiftKey && !event.ctrlKey && !event.metaKey && wasSelected)) {
			this.select(target, true);
			return;
		}
		if (!wasSelected && !this.items().includes(target)) this.select(target);
		const node = target === this.selected ? target.node : this.selected?.node || target?.node;
		if (!node || this.options.busy()) {
			return;
		}
		const item = this.selected;
		const corner = !item.items || target === item ? resizeCorner(node, event) : "";
		if (wasSelected && !item.items && item.type === "TableObject" && !corner && !anchorHit) {
			if (this.options.isTableCellMode?.(item) && this.options.onTablePointerDown?.(item, event)) return;
		}
		if (corner === "rotate") {
			if (!canRotateObject(item)) return;
			const rect = this.getSurfaceRect(item.surface), rotation = this.options.rotation();
			const center = rotationCenter(item);
			const from = pagePoint(event.clientX, event.clientY, rect, item.page, rotation);
			const startAngle = Math.atan2(from.y - center.y, from.x - center.x) * 180 / Math.PI;
			const baseAngle = item.items ? 0 : item.angle || 0;
			item.surface.classList.add("edit-rotating");
			this.drag = { item, rotate: true, pointerID: event.pointerId, rect, rotation, center, startAngle, baseAngle, delta: 0,
				clientX: event.clientX, clientY: event.clientY };
			this.capturePointer(event.pointerId);
			this.syncActiveEditShells();
			return;
		}
		if (!canEditObject(item, "move")) return;
		this.drag = {
			item, pointerID: event.pointerId, corner,
			rect: this.getSurfaceRect(item.surface), rotation: this.options.rotation(),
			...viewerMetrics,
			clientX: event.clientX, clientY: event.clientY,
			tableClickSelect: Boolean(wasSelected && !item.items && item.type === "TableObject" && !corner && !anchorHit),
		};
		this.capturePointer(event.pointerId);
		this.syncActiveEditShells();
	}

	ensureHitPaths(item) {
		if (!item.hitPaths && item.contours) {
			item.hitPaths = item.contours.map(contour => ({
				path: new Path2D(contour.path),
				rule: contour.evenOdd ? "evenodd" : "nonzero",
				bounds: svgPathBounds(contour.path),
			}));
		}
		return item.hitPaths;
	}

	contains(item, point, tolerance = 0) {
		if (point.x < item.x - tolerance || point.x > item.x + item.width + tolerance || point.y < item.y - tolerance || point.y > item.y + item.height + tolerance) return false;
		if (item.type === "TableObject" && item.table?.matrix) {
			const [a, b, c, d, e, f] = item.table.matrix;
			const det = a * d - b * c;
			if (Number.isFinite(det) && Math.abs(det) > 1e-9) {
				const lx = (d * (point.x - e) - c * (point.y - f)) / det;
				const ly = (-b * (point.x - e) + a * (point.y - f)) / det;
				const tolX = tolerance / (Math.hypot(a, b) || 1);
				const tolY = tolerance / (Math.hypot(c, d) || 1);
				return lx >= -tolX && lx <= item.table.width + tolX && ly >= -tolY && ly <= item.table.height + tolY;
			}
			return true;
		}
		if (!item.contours) return point.x >= item.x && point.x <= item.x + item.width && point.y >= item.y && point.y <= item.y + item.height;
		this.hitContext ||= document.createElement("canvas").getContext("2d");
		const paths = this.ensureHitPaths(item);
		this.hitContext.lineWidth = tolerance * 2;
		for (let i = 0; i < paths.length; i++) {
			const entry = paths[i];
			const b = entry.bounds;
			if (b && (point.x < b.minX - tolerance || point.x > b.maxX + tolerance || point.y < b.minY - tolerance || point.y > b.maxY + tolerance)) continue;
			if (this.hitContext.isPointInPath(entry.path, point.x, point.y, entry.rule)
				|| tolerance > 0 && this.hitContext.isPointInStroke(entry.path, point.x, point.y)) return true;
		}
		return false;
	}

	targetAt(event) {
		if (event.target === this.viewer) {
			const target = document.elementFromPoint?.(event.clientX, event.clientY);
			if (!target || target === this.viewer) return;
			event = { target, clientX: event.clientX, clientY: event.clientY };
		}
		const hitNode = event.target.closest(".edit-object, .edit-selection");
		const direct = this.nodes.get(hitNode);
		if (event.target.dataset.corner) return direct;
		if (direct && !direct.contours && !direct.passive && (!direct.parent || this.selectedParentPrefixes.has(direct.parent))) {
			if (direct.items || hitNode?.classList.contains("edit-selection")) return direct;
			const rotatedTable = direct.type === "TableObject" && direct.table?.matrix
				&& (Math.abs(direct.table.matrix[1]) > 1e-6 || Math.abs(direct.table.matrix[2]) > 1e-6);
			const surface = direct.surface || event.target.closest(".page-surface");
			if (!rotatedTable && !direct.virtual && !this.pages.get(surface)?.virtual) return direct;
		}
		return this.itemsAt(event)[0];
	}

	itemsAt(event) {
		const surface = event.target.closest(".page-surface");
		const page = this.pages.get(surface);
		if (!page) return [];
		const rect = this.getSurfaceRect(surface), rotation = this.options.rotation();
		if (!rect || !rect.width || !rect.height) return [];
		const point = pagePoint(event.clientX, event.clientY, rect, page, rotation);
		const tolerance = 3 * page.width / (rotation % 180 ? rect.height : rect.width);
		const hitIndex = this.ensureHitIndex(page);
		const hits = hitIndex.query(point, tolerance).filter(item => !item.parent || this.selectedParentPrefixes.has(item.parent)).filter(item => item.type === "TextObject"
			? point.x >= item.x - tolerance && point.x <= item.x + item.width + tolerance
				&& point.y >= item.y - tolerance && point.y <= item.y + item.height + tolerance
			: this.contains(item, point, tolerance));
		if (hits.length > 1 && hits.some(item => item.passive)) {
			hits.sort((a, b) => Number(Boolean(a.passive)) - Number(Boolean(b.passive)));
		}
		return hits;
	}

	async selectAfterText(target, index, point = null) {
		const clearSeq = this.clearSeq;
		const seq = ++this.postCommitSeq;
		const post = { target, index };
		this.postCommitSelection = post;
		let committed = false;
		try {
			committed = await this.commitText();
		} finally {
			if (this.postCommitSelection === post) this.postCommitSelection = null;
		}
		if (!committed || this.postCommitSeq !== seq || this.clearSeq !== clearSeq || this.input || !this.enabled || this.options.busy() || this.tool) return;
		if (index !== undefined) this.options.onPage?.(index);
		if (target) {
			const item = this.pageItem(target.index, target.id);
			if (item) {
				if (this.selected !== item) this.select(item);
				if (item.type === "TableObject" && point) this.options.onTableSelectPoint?.(item, point);
			}
		} else if (index !== undefined && this.selected) this.select(null);
		this.focus();
	}

	pageItems(index) {
		const entry = this.pageItemMap.get(index);
		if (entry?.layer.isConnected) return entry.items;
		if (entry) this.pageItemMap.delete(index);
		return [];
	}

	pageItem(index, id) {
		const entry = this.pageItemMap.get(index);
		if (entry?.layer.isConnected) return entry.byId.get(id) || null;
		if (entry) this.pageItemMap.delete(index);
		return null;
	}

	cycleSelection(event) {
		const items = this.itemsAt(event);
		if (!items.length) return;
		event.preventDefault();
		this.focus();
		this.select(items[(items.indexOf(this.selected) + 1) % items.length]);
	}

	move(event) {
		const drag = this.drag;
		if (!drag) {
			if (this.enabled && (!this.tool || this.isBrushTool()) && !this.input && !this.crop && event.pointerType !== "touch") {
				this.scheduleHover(event);
			}
			return;
		}
		if (drag.pointerID !== event.pointerId) {
			return;
		}
		if (event.type === "pointermove" && event.pointerType !== "touch" && typeof event.buttons === "number" && (event.buttons & 1) === 0) {
			this.end({
				pointerId: event.pointerId, clientX: event.clientX, clientY: event.clientY,
				shiftKey: event.shiftKey, altKey: event.altKey, ctrlKey: event.ctrlKey, metaKey: event.metaKey,
				pointerType: event.pointerType, pressure: event.pressure, timeStamp: event.timeStamp,
				type: "pointerup", preventDefault() {},
			});
			return;
		}
		event.preventDefault();
		drag.pointer = event;
		if (drag.ink) {
			this.moveInk(event, drag);
			this.autoScroll(drag);
			return;
		}
		if (drag.erase === "erase-object" || drag.erase === "erase-path") {
			this.enqueueErase(event, drag);
			if (event.type === "pointerup") {
				if (drag.frame) {
					cancelAnimationFrame(drag.frame);
					drag.frame = 0;
				}
				this.flushErase(drag, true);
				return;
			}
			this.scheduleErase(drag);
			return;
		}
		if (event.type === "pointerup") {
			if (drag.frame) {
				cancelAnimationFrame(drag.frame);
				drag.frame = 0;
			}
			drag.pendingEvent = null;
			this.applyMove(event, drag);
			return;
		}
		drag.pendingEvent = {
			pointerId: event.pointerId, clientX: event.clientX, clientY: event.clientY,
			shiftKey: event.shiftKey, altKey: event.altKey, ctrlKey: event.ctrlKey, metaKey: event.metaKey,
			pointerType: event.pointerType, pressure: event.pressure, timeStamp: event.timeStamp, type: event.type,
		};
		if (!drag.frame) {
			drag.frame = requestAnimationFrame(() => {
				drag.frame = 0;
				if (this.drag !== drag || !drag.pendingEvent) return;
				const pending = drag.pendingEvent;
				drag.pendingEvent = null;
				this.applyMove(pending, drag);
			});
		}
	}

	applyMove(event, drag) {
		if (drag.erase) {
			this.moveErase(event, drag);
			this.autoScroll(drag);
			return;
		}
		if (drag.crop) {
			const from = drag.origin ||= pagePoint(drag.clientX, drag.clientY, drag.rect, drag.page, drag.rotation);
			const to = pagePoint(event.clientX, event.clientY, drag.rect, drag.page, drag.rotation);
			this.crop.box = cropBox(drag.box, this.crop.item.imageBounds, to.x - from.x, to.y - from.y, drag.corner, event.shiftKey);
			this.paintCrop();
			this.autoScroll(drag);
			return;
		}
		if (drag.shape) {
			this.moveShape(event, drag);
			this.autoScroll(drag);
			return;
		}
		if (drag.brush) {
			this.moveBrushApply(event, drag);
			this.autoScroll(drag);
			return;
		}
		if (drag.marquee) {
			this.moveMarquee(event, drag);
			this.autoScroll(drag);
			return;
		}
		if (drag.rotate) {
			const to = pagePoint(event.clientX, event.clientY, drag.rect, drag.item.page, drag.rotation);
			if (!drag.moved && Math.hypot(event.clientX - drag.clientX, event.clientY - drag.clientY) < 3) return;
			drag.moved = true;
			let delta = normalizeAngle(Math.atan2(to.y - drag.center.y, to.x - drag.center.x) * 180 / Math.PI - drag.startAngle);
			const total = normalizeAngle(drag.baseAngle + delta);
			if (event.shiftKey) {
				const snapped = Math.round(total / 15) * 15;
				delta = normalizeAngle(snapped - drag.baseAngle);
			} else if (!event.altKey) {
				const nearestRight = Math.round(total / 90) * 90;
				if (Math.abs(normalizeAngle(total - nearestRight)) <= 2.5) delta = normalizeAngle(nearestRight - drag.baseAngle);
				else if (Math.abs(delta) <= 2.5) delta = 0;
			}
			drag.delta = delta;
			this.place(drag.item, { x: 0, y: 0, scale: 1, angle: delta, center: drag.center });
			const display = drag.item.items ? delta : normalizeAngle(drag.baseAngle + delta);
			const rounded = Math.round(display * 10) / 10;
			this.showRotateTip(drag, event.clientX, event.clientY, `${drag.item.items && rounded > 0 ? "+" : ""}${rounded}°`);
			return;
		}
		if (!drag.change && !drag.box && Math.hypot(event.clientX - drag.clientX, event.clientY - drag.clientY) < 3) {
			return;
		}
		if (!drag.extent) {
			const extent = drag.extent = document.createElement("div");
			Object.assign(extent.style, { position: "absolute", left: "0", top: "0", pointerEvents: "none",
				width: `${this.viewer.scrollWidth}px`, height: `${this.viewer.scrollHeight}px` });
			this.viewer.append(extent);
		}
		const from = drag.origin ||= pagePoint(drag.clientX, drag.clientY, drag.rect, drag.item.page, drag.rotation);
		const to = pagePoint(event.clientX, event.clientY, drag.rect, drag.item.page, drag.rotation);
		this.autoScroll(drag);
		if (drag.item.type === "TextObject" && (drag.corner === "w" || drag.corner === "e")) {
			drag.item.previewed = true;
			if (drag.item.textFrame) {
				const frame = drag.item.textFrame, [a, b, c, d] = frame.matrix;
				const det = a * d - b * c;
				const dx = Math.abs(det) > 1e-9 ? (d * (to.x - from.x) - c * (to.y - from.y)) / det : 0;
				const base = textFrameBox(drag.item);
				const box = reshapeBox({ geometry: base }, dx, 0, drag.corner, false);
				if (Math.abs(b) <= 1e-5 && Math.abs(c) <= 1e-5 && a > 1e-6 && d > 1e-6) {
					const pageBox = { x: frame.matrix[4] + box.x * a, y: frame.matrix[5] + box.y * d, width: box.width * a, height: box.height * d };
					const snapped = this.snapBoxResize(drag, pageBox, drag.corner, Math.min(1, base.width) * a, 0, false, event.altKey);
					box.x = (snapped.x - frame.matrix[4]) / a;
					box.width = snapped.width / a;
				}
				drag.box = { x: drag.item.x + box.x, width: box.width };
				const bounds = transformedBox(box, frame.matrix);
				Object.assign(drag.item.node.style, { left: `${bounds.x * PX_PER_MM}px`, top: `${bounds.y * PX_PER_MM}px`,
					width: `${bounds.width * PX_PER_MM}px`, height: `${bounds.height * PX_PER_MM}px` });
				this.placeTextHandles(drag.item, box, bounds);
				return;
			}
			const box = reshapeBox({ geometry: drag.item }, to.x - from.x, 0, drag.corner, false);
			drag.box = this.snapBoxResize(drag, box, drag.corner, Math.min(1, drag.item.width), 0, false, event.altKey);
			Object.assign(drag.item.node.style, { left: `${drag.box.x * PX_PER_MM}px`, width: `${drag.box.width * PX_PER_MM}px` });
			return;
		}
		if (drag.item.type === "TableObject" && drag.item.table?.matrix && drag.corner.length === 1) {
			drag.item.previewed = true;
			const table = drag.item.table;
			const frame = { box: { x: 0, y: 0, width: table.width, height: table.height }, matrix: table.matrix };
			const box = reshapeFrame(frame, to.x - from.x, to.y - from.y, drag.corner, false);
			const minW = Math.min(table.width, table.cols * 6), minH = Math.min(table.height, table.rows * 4);
			if (box.width < minW) {
				if (drag.corner === "w") box.x = table.width - minW;
				box.width = minW;
			}
			if (box.height < minH) {
				if (drag.corner === "n") box.y = table.height - minH;
				box.height = minH;
			}
			const [ta, tb, tc, td] = table.matrix;
			const axisAligned = Math.abs(tb) <= 1e-5 && Math.abs(tc) <= 1e-5 && ta > 1e-6 && td > 1e-6;
			if (axisAligned) {
				const pageBox = { x: table.matrix[4] + box.x * ta, y: table.matrix[5] + box.y * td, width: box.width * ta, height: box.height * td };
				const snapped = this.snapBoxResize(drag, pageBox, drag.corner, minW * ta, minH * td, false, event.altKey);
				box.x = (snapped.x - table.matrix[4]) / ta;
				box.y = (snapped.y - table.matrix[5]) / td;
				box.width = snapped.width / ta;
				box.height = snapped.height / td;
			}
			drag.box = box;
			this.placeTable(drag.item, drag.box);
			if (table.width > 1e-6 && table.height > 1e-6) {
				const base = drag.baseMatrix || (drag.baseMatrix = table.matrix);
				const baseInv = drag.baseMatrixInverse !== undefined ? drag.baseMatrixInverse : (drag.baseMatrixInverse = invertAffine6(base));
				if (baseInv) {
					const sx = drag.box.width / table.width, sy = drag.box.height / table.height;
					const m = composeFrameScaleTransform(base, baseInv, drag.box.x, drag.box.y, sx, sy);
					if (!drag.proxyOverlay) this.mountDragProxy(drag);
					if (drag.proxyOverlay) {
						drag.proxyOverlay.style.transformOrigin = "0 0";
						drag.proxyOverlay.style.transform = Math.abs(m[1]) <= 1e-5 && Math.abs(m[2]) <= 1e-5
							? `translate3d(${m[4] * PX_PER_MM}px, ${m[5] * PX_PER_MM}px, 0) scale(${m[0]}, ${m[3]})`
							: `matrix(${m[0]}, ${m[1]}, ${m[2]}, ${m[3]}, ${m[4] * PX_PER_MM}, ${m[5] * PX_PER_MM}) translateZ(0)`;
					} else {
						drag.item.artwork?.setAttribute("transform", `matrix(${m[0]} ${m[1]} ${m[2]} ${m[3]} ${m[4]} ${m[5]})`);
					}
				}
			}
			return;
		}
		if (canEditObject(drag.item, "stretch") && drag.corner.length === 1) {
			drag.item.previewed = true;
			const rawBox = reshapeBox({ geometry: drag.item }, to.x - from.x, to.y - from.y, drag.corner, false);
			drag.box = this.snapBoxResize(drag, rawBox, drag.corner, Math.min(1, drag.item.width), Math.min(1, drag.item.height), false, event.altKey);
			const sx = drag.item.width > 1e-6 ? drag.box.width / drag.item.width : 1;
			const sy = drag.item.height > 1e-6 ? drag.box.height / drag.item.height : 1;
			Object.assign(drag.item.node.style, { left: `${drag.box.x * PX_PER_MM}px`, top: `${drag.box.y * PX_PER_MM}px`,
				width: `${drag.box.width * PX_PER_MM}px`, height: `${drag.box.height * PX_PER_MM}px` });
			if (drag.item.width > 1e-6 && drag.item.height > 1e-6) {
				if (!drag.proxyOverlay) this.mountDragProxy(drag);
				const tx = drag.box.x - drag.item.x * sx, ty = drag.box.y - drag.item.y * sy;
				if (drag.proxyOverlay) {
					drag.proxyOverlay.style.transformOrigin = "0 0";
					drag.proxyOverlay.style.transform = `translate3d(${tx * PX_PER_MM}px, ${ty * PX_PER_MM}px, 0) scale(${sx}, ${sy})`;
				} else {
					drag.item.artwork?.setAttribute("transform", `translate(${tx} ${ty}) scale(${sx} ${sy})`);
				}
			}
			return;
		}
		if (drag.item.oriented && drag.corner) {
			drag.item.previewed = true;
			const frame = drag.item.oriented;
			drag.box = reshapeFrame(frame, to.x - from.x, to.y - from.y, drag.corner, event.shiftKey);
			this.placeOriented(drag.item, drag.box);
			if (frame.box.width > 1e-6 && frame.box.height > 1e-6) {
				const base = drag.baseMatrix || (drag.baseMatrix = frame.matrix);
				const baseInv = drag.baseMatrixInverse !== undefined ? drag.baseMatrixInverse : (drag.baseMatrixInverse = invertAffine6(base));
				if (baseInv) {
					const sx = drag.box.width / frame.box.width, sy = drag.box.height / frame.box.height;
					const m = composeFrameScaleTransform(base, baseInv, drag.box.x - frame.box.x * sx, drag.box.y - frame.box.y * sy, sx, sy);
					if (!drag.proxyOverlay) this.mountDragProxy(drag);
					if (drag.proxyOverlay) {
						drag.proxyOverlay.style.transformOrigin = "0 0";
						drag.proxyOverlay.style.transform = Math.abs(m[1]) <= 1e-5 && Math.abs(m[2]) <= 1e-5
							? `translate3d(${m[4] * PX_PER_MM}px, ${m[5] * PX_PER_MM}px, 0) scale(${m[0]}, ${m[3]})`
							: `matrix(${m[0]}, ${m[1]}, ${m[2]}, ${m[3]}, ${m[4] * PX_PER_MM}, ${m[5] * PX_PER_MM}) translateZ(0)`;
					} else {
						drag.item.artwork?.setAttribute("transform", `matrix(${m[0]} ${m[1]} ${m[2]} ${m[3]} ${m[4]} ${m[5]})`);
					}
				}
			}
			return;
		}
		if (drag.item.shape && drag.corner) {
			drag.item.previewed = true;
			let box = reshapeBox(drag.item, to.x - from.x, to.y - from.y, drag.corner, event.shiftKey);
			if (box) {
				if (lineShape(drag.item.shape)) {
					box = this.snapLineEndpoint(drag, box, drag.corner, event.altKey || event.shiftKey);
				} else {
					const orig = drag.item.geometry;
					box = this.snapBoxResize(drag, box, drag.corner, Math.min(1, orig.width), Math.min(1, orig.height), event.shiftKey && drag.corner.length === 2, event.altKey, orig);
				}
			} else {
				this.showGuides(drag, drag.item.surface, drag.item.page, "");
			}
			drag.box = box;
			const original = drag.item.geometry, drawBox = drag.box || original;
			this.placeShape(drag.item, drawBox);
			if (lineShape(drag.item.shape)) {
				if (!drag.preview) {
					const shapeNode = drag.item.artwork?.matches?.("path, line") ? drag.item.artwork : drag.item.artwork?.querySelector?.("path, line");
					const stroke = shapeNode?.getAttribute("stroke") || drag.item.strokeColor || "#000000";
					const lineWidth = Number.parseFloat(shapeNode?.getAttribute("stroke-width")) || drag.item.lineWidth || 0.353;
					const created = this.createPreview(drag.item.surface, drag.item.page, drag.item.shape, { fill: false, stroke: true, strokeColor: stroke, lineWidth });
					created.node.setAttribute("stroke-linecap", shapeNode?.getAttribute("stroke-linecap") || "round");
					created.node.setAttribute("stroke-linejoin", shapeNode?.getAttribute("stroke-linejoin") || "round");
					const dash = shapeNode?.getAttribute("stroke-dasharray");
					if (dash) created.node.setAttribute("stroke-dasharray", dash);
					const strokeOpacity = shapeNode?.getAttribute("stroke-opacity");
					if (strokeOpacity) created.node.setAttribute("stroke-opacity", strokeOpacity);
					const opacity = shapeNode?.getAttribute("opacity") || (drag.item.alpha != null && drag.item.alpha < 255 ? String(drag.item.alpha / 255) : "");
					if (opacity) created.node.setAttribute("opacity", opacity);
					drag.preview = created.preview;
					drag.previewNode = created.node;
					if (drag.item.artwork) {
						drag.hiddenArtwork = drag.item.artwork;
						drag.artworkVisibility = drag.item.artwork.style.visibility;
						drag.item.artwork.style.visibility = "hidden";
					}
				}
				paintShape(drag.previewNode, drag.item.shape, drawBox);
				return;
			}
			if (original.width > 1e-6 && original.height > 1e-6) {
				const a = drawBox.width / original.width, d = drawBox.height / original.height;
				const x = drawBox.x - a * original.x, y = drawBox.y - d * original.y;
				if (!drag.proxyOverlay) this.mountDragProxy(drag);
				if (drag.proxyOverlay) {
					drag.proxyOverlay.style.transformOrigin = "0 0";
					drag.proxyOverlay.style.transform = `translate3d(${x * PX_PER_MM}px, ${y * PX_PER_MM}px, 0) scale(${a}, ${d})`;
				} else {
					drag.item.artwork?.setAttribute("transform", `matrix(${a} 0 0 ${d} ${x} ${y})`);
				}
			}
			return;
		}
		const usesFrame = Boolean((drag.item.frame || drag.item.type === "TableObject" && drag.item.table?.matrix) && drag.corner);
		const transform = drag.item.type === "TextObject" ? textTransform : usesFrame ? frameTransform : objectTransform;
		drag.change = transform(drag.item, to.x - from.x, to.y - from.y, drag.corner);
		if (!drag.corner) {
			if (!drag.proxyOverlay) this.mountDragProxy(drag);
			drag.axis = event.shiftKey ? Math.abs(drag.change.x) >= Math.abs(drag.change.y) ? "x" : "y" : "";
			if (drag.axis) drag.change[drag.axis === "x" ? "y" : "x"] = 0;
			this.snap(drag, event.altKey);
		} else if (!usesFrame) {
			this.snapTransformResize(drag, event.altKey);
		}
		this.place(drag.item, drag.change);
	}

	scroll() {
		const drag = this.drag;
		if (!drag) return;
		const surface = drag.item?.surface || drag.surface;
		if (!surface?.isConnected) {
			this.cancel();
			return;
		}
		const page = drag.item?.page || drag.page;
		if (drag.clientX !== undefined && drag.clientY !== undefined && !drag.origin && page) {
			drag.origin = pagePoint(drag.clientX, drag.clientY, drag.rect, page, drag.rotation);
		}
		drag.rect = surface.getBoundingClientRect();
		if (drag.pointer) {
			const pointer = drag.pointer;
			this.move({ pointerId: pointer.pointerId, clientX: pointer.clientX, clientY: pointer.clientY,
				shiftKey: pointer.shiftKey, altKey: pointer.altKey, pointerType: pointer.pointerType,
				pressure: pointer.pressure, timeStamp: performance.now(), type: "pointermove", preventDefault() {} });
		}
	}

	autoScroll(drag) {
		const pointer = drag.pointer;
		if (!pointer) return;
		const rect = drag.viewerRect || (drag.viewerRect = this.viewer.getBoundingClientRect());
		const vw = drag.viewerWidth ?? (drag.viewerWidth = this.viewer.clientWidth);
		const vh = drag.viewerHeight ?? (drag.viewerHeight = this.viewer.clientHeight);
		const nearEdge = pointer.clientX < rect.left + 32 || pointer.clientX > rect.left + vw - 32
			|| pointer.clientY < rect.top + 32 || pointer.clientY > rect.top + vh - 32;
		if (!nearEdge) {
			drag.scrollTime = null;
			return;
		}
		if (drag.scrolling) return;
		drag.scrolling = true;
		requestAnimationFrame(time => {
			drag.scrolling = false;
			if (this.drag !== drag) return;
			const viewer = this.viewer, curPointer = drag.pointer;
			if (!curPointer) { drag.scrollTime = null; return; }
			const vRect = drag.viewerRect || viewer.getBoundingClientRect();
			const width = drag.viewerWidth ?? viewer.clientWidth;
			const height = drag.viewerHeight ?? viewer.clientHeight;
			const speed = (value, start, size) => value < start + 32 ? Math.max(-1, (value - start - 32) / 32)
				: value > start + size - 32 ? Math.min(1, (value - start - size + 32) / 32) : 0;
			const elapsed = Math.min(32, time - (drag.scrollTime ?? time - 16));
			drag.scrollTime = time;
			const left = viewer.scrollLeft, top = viewer.scrollTop;
			const x = speed(curPointer.clientX, vRect.left, width) * elapsed;
			const y = speed(curPointer.clientY, vRect.top, height) * elapsed;
			if (!x && !y) { drag.scrollTime = null; return; }
			if (this.options.scrollBy) this.options.scrollBy(x, y);
			else { viewer.scrollLeft += x; viewer.scrollTop += y; }
			if (viewer.scrollLeft !== left || viewer.scrollTop !== top) this.scroll();
			else drag.scrollTime = null;
		});
	}

	showRotateTip(drag, clientX, clientY, text) {
		let tip = drag.tip;
		if (!tip) {
			tip = document.createElement("div");
			tip.className = "edit-drag-tip";
			document.body.append(tip);
			drag.tip = tip;
		}
		if (drag.tipText !== text) {
			tip.textContent = text;
			drag.tipText = text;
			drag.tipWidth = Math.max(44, text.length * 8 + 16);
			drag.tipHeight = 24;
		}
		const width = drag.tipWidth, height = drag.tipHeight;
		const left = Math.round(Math.min(Math.max(8, clientX + 14), Math.max(8, window.innerWidth - width - 8)));
		const top = Math.round(clientY - height - 14 >= 8 ? clientY - height - 14 : Math.min(window.innerHeight - height - 8, clientY + 18));
		tip.style.transform = `translate3d(${left}px, ${top}px, 0)`;
		if (!tip.classList.contains("visible")) tip.classList.add("visible");
	}

	ensureAlignment(drag, target = drag.item) {
		if (drag.alignment) return drag.alignment;
		const surface = target?.surface || drag.surface, page = target?.page || drag.page;
		if (target) {
			const pageEntry = surface ? this.pages.get(surface) : null;
			const selKey = (target.items || [target]).map(m => m.id).join("\0");
			if (pageEntry?.cachedAlignment && pageEntry.cachedAlignment.selKey === selKey && pageEntry.cachedAlignment.rectVer === this.rectVersion) {
				drag.alignment = pageEntry.cachedAlignment.index;
				return drag.alignment;
			}
			drag.alignment = this.buildAlignmentIndex(target, drag.rect, drag.rotation);
		} else {
			drag.alignment = this.buildAlignmentIndex({ surface, page }, drag.rect, drag.rotation);
		}
		return drag.alignment;
	}

	alignmentTolerance(drag, page = drag.item?.page || drag.page) {
		return {
			x: 4 * page.width / (drag.rotation % 180 ? drag.rect.height : drag.rect.width),
			y: 4 * page.height / (drag.rotation % 180 ? drag.rect.width : drag.rect.height),
		};
	}

	showGuides(drag, surface, page, path) {
		if (!drag.guides && path) {
			drag.guides = this.createPreview(surface, page, "path", {
				fill: false, stroke: true, strokeColor: "var(--accent)", lineWidth: 1,
			});
			drag.guides.node.setAttribute("vector-effect", "non-scaling-stroke");
			drag.guides.node.setAttribute("stroke-dasharray", "4 3");
		}
		drag.guides?.node.setAttribute("d", path);
	}

	snap(drag, bypass = false) {
		const { item, change } = drag;
		if (bypass) {
			this.showGuides(drag, item.surface, item.page, "");
			return;
		}
		const alignment = this.ensureAlignment(drag, item);
		const tol = this.alignmentTolerance(drag, item.page);
		const { x, y, path } = alignment.snap({ ...item, x: item.x + change.x, y: item.y + change.y }, {
			x: drag.axis === "y" ? 0 : tol.x,
			y: drag.axis === "x" ? 0 : tol.y,
		});
		change.x += x;
		change.y += y;
		this.showGuides(drag, item.surface, item.page, path);
	}

	snapBoxResize(drag, box, corner, minWidth, minHeight, proportional, bypass, origin = null) {
		const { item } = drag;
		if (bypass) {
			this.showGuides(drag, item.surface, item.page, "");
			return box;
		}
		const alignment = this.ensureAlignment(drag, item);
		const tol = this.alignmentTolerance(drag, item.page);
		const edges = { left: corner.includes("w"), right: corner.includes("e"), top: corner.includes("n"), bottom: corner.includes("s") };
		const hit = alignment.snapEdges(box, edges, tol);
		const next = { ...box };
		const lines = [];
		if (proportional && origin && origin.width > 1e-6 && origin.height > 1e-6 && edges.left !== edges.right && edges.top !== edges.bottom) {
			const candidates = [];
			if (hit.x) {
				const w = edges.left ? box.width - hit.x.delta : box.width + hit.x.delta;
				const scale = w / origin.width;
				if (w >= minWidth && origin.height * scale >= minHeight) candidates.push({ axis: "x", hit: hit.x, scale, norm: hit.x.dist / tol.x });
			}
			if (hit.y) {
				const h = edges.top ? box.height - hit.y.delta : box.height + hit.y.delta;
				const scale = h / origin.height;
				if (h >= minHeight && origin.width * scale >= minWidth) candidates.push({ axis: "y", hit: hit.y, scale, norm: hit.y.dist / tol.y });
			}
			candidates.sort((a, b) => a.norm - b.norm);
			if (candidates.length) {
				const chosen = candidates[0];
				const w = origin.width * chosen.scale, h = origin.height * chosen.scale;
				next.x = edges.left ? origin.x + origin.width - w : origin.x;
				next.y = edges.top ? origin.y + origin.height - h : origin.y;
				next.width = w;
				next.height = h;
				lines.push(alignmentGuidePath(chosen.axis, chosen.hit.position, chosen.hit.target, next));
				const otherAxis = chosen.axis === "x" ? "y" : "x";
				const otherHit = hit[otherAxis];
				if (otherHit) {
					const otherEdge = otherAxis === "x" ? (edges.left ? next.x : next.x + next.width) : (edges.top ? next.y : next.y + next.height);
					if (Math.abs(otherHit.position - otherEdge) <= 0.05) {
						lines.push(alignmentGuidePath(otherAxis, otherHit.position, otherHit.target, next));
					}
				}
			}
		} else {
			if (hit.x) {
				if (hit.x.edge === 0 && next.width - hit.x.delta >= minWidth) {
					next.x += hit.x.delta;
					next.width -= hit.x.delta;
					lines.push(alignmentGuidePath("x", hit.x.position, hit.x.target, next));
				} else if (hit.x.edge === 2 && next.width + hit.x.delta >= minWidth) {
					next.width += hit.x.delta;
					lines.push(alignmentGuidePath("x", hit.x.position, hit.x.target, next));
				}
			}
			if (hit.y) {
				if (hit.y.edge === 0 && next.height - hit.y.delta >= minHeight) {
					next.y += hit.y.delta;
					next.height -= hit.y.delta;
					lines.push(alignmentGuidePath("y", hit.y.position, hit.y.target, next));
				} else if (hit.y.edge === 2 && next.height + hit.y.delta >= minHeight) {
					next.height += hit.y.delta;
					lines.push(alignmentGuidePath("y", hit.y.position, hit.y.target, next));
				}
			}
		}
		this.showGuides(drag, item.surface, item.page, lines.join(""));
		return next;
	}

	snapLineEndpoint(drag, box, corner, bypass) {
		const { item } = drag;
		if (bypass) {
			this.showGuides(drag, item.surface, item.page, "");
			return box;
		}
		const alignment = this.ensureAlignment(drag, item);
		const tol = this.alignmentTolerance(drag, item.page);
		const movingStart = corner === "start";
		const mx = movingStart ? box.x : box.x + box.width;
		const my = movingStart ? box.y : box.y + box.height;
		const hit = alignment.snapEdges({ x: mx, y: my, width: 0, height: 0 }, { left: true, top: true }, tol);
		const nx = mx + (hit.x?.delta || 0), ny = my + (hit.y?.delta || 0);
		const fx = movingStart ? box.x + box.width : box.x;
		const fy = movingStart ? box.y + box.height : box.y;
		if (nx === fx && ny === fy) {
			this.showGuides(drag, item.surface, item.page, "");
			return box;
		}
		const next = movingStart ? { x: nx, y: ny, width: fx - nx, height: fy - ny } : { x: fx, y: fy, width: nx - fx, height: ny - fy };
		const bounds = { x: Math.min(nx, fx), y: Math.min(ny, fy), width: Math.abs(nx - fx), height: Math.abs(ny - fy) };
		const lines = [];
		if (hit.x) lines.push(alignmentGuidePath("x", hit.x.position, hit.x.target, bounds));
		if (hit.y) lines.push(alignmentGuidePath("y", hit.y.position, hit.y.target, bounds));
		this.showGuides(drag, item.surface, item.page, lines.join(""));
		return next;
	}

	snapTransformResize(drag, bypass) {
		const { item, change, corner } = drag;
		if (bypass || !(item.width > 1e-6 && item.height > 1e-6)) {
			this.showGuides(drag, item.surface, item.page, "");
			return;
		}
		const box = { x: item.x + change.x, y: item.y + change.y, width: item.width * change.scale, height: item.height * change.scale };
		if (item.type === "TextObject" && (corner === "n" || corner === "s")) {
			const alignment = this.ensureAlignment(drag, item);
			const tol = this.alignmentTolerance(drag, item.page);
			const hit = alignment.snapEdges(box, { top: corner === "n", bottom: corner === "s" }, tol);
			if (hit.y) {
				const h = corner === "n" ? box.height - hit.y.delta : box.height + hit.y.delta;
				const minimum = Math.min(1, 1 / item.height);
				const scale = h / item.height;
				if (scale >= minimum) {
					change.scale = scale;
					change.x = item.width * (1 - scale) / 2;
					change.y = corner === "n" ? item.height * (1 - scale) : 0;
					const next = { x: item.x + change.x, y: item.y + change.y, width: item.width * scale, height: item.height * scale };
					this.showGuides(drag, item.surface, item.page, alignmentGuidePath("y", hit.y.position, hit.y.target, next));
					return;
				}
			}
			this.showGuides(drag, item.surface, item.page, "");
			return;
		}
		const minimum = Math.min(1, 1 / Math.min(item.width, item.height));
		const next = this.snapBoxResize(drag, box, corner, item.width * minimum, item.height * minimum, true, false, item);
		if (next.width !== box.width || next.height !== box.height) {
			const scale = next.width / item.width;
			change.scale = scale;
			change.x = next.x - item.x;
			change.y = next.y - item.y;
		}
	}

	end(event) {
		const drag = this.drag;
		if (!drag || drag.pointerID !== event.pointerId) {
			return;
		}
		this.move(event);
		if (drag.ink) {
			this.drag = null;
			this.releaseCapture(drag.pointerID);
			this.finishInk(drag);
			return;
		}
		if (drag.erase) {
			if (drag.erase === "erase-redact") {
				const box = drag.box;
				const pageIndex = drag.page.index;
				this.cancel();
				if (box && box.width > 0.2 && box.height > 0.2) this.options.onRedact?.(pageIndex, box);
				return;
			}
			const items = drag.erase === "erase-object" ? [...drag.erased] : drag.box
				? drag.items.filter(item => item.x < drag.box.x + drag.box.width && item.x + item.width > drag.box.x
					&& item.y < drag.box.y + drag.box.height && item.y + item.height > drag.box.y) : [];
			this.cancel();
			if (items.length && (!drag.points || drag.points.length >= 3)) this.options.onErase(items, drag.box, drag.points);
			return;
		}
		if (drag.crop) {
			this.drag = null;
			this.releaseCapture(drag.pointerID);
			this.syncActiveEditShells();
			return;
		}
		if (drag.brush) {
			this.drag = null;
			drag.preview?.remove();
			this.releaseCapture(drag.pointerID);
			let targets = [];
			if (drag.moved && drag.box) {
				const hitIndex = this.ensureHitIndex(drag.page);
				targets = hitIndex.queryBox(drag.box, drag.parent || "");
			} else if (drag.target) {
				targets = drag.target.items ? [...drag.target.items] : [drag.target];
			}
			if (targets.length) {
				this.options.onBrushApply?.(drag.page.index, targets, drag.moved);
			}
			return;
		}
		if (drag.marquee) {
			this.drag = null;
			drag.preview.remove();
			this.releaseCapture(drag.pointerID);
			const items = [...drag.base];
			if (drag.moved && drag.box) {
				const selected = new Set(items);
				const hitIndex = this.ensureHitIndex(drag.page);
				for (const item of hitIndex.queryBox(drag.box, drag.parent || "")) {
					if (!selected.has(item)) items.push(item);
				}
			}
			const current = this.items();
			if (current.length !== items.length || !current.every((item, i) => item.id === items[i].id && item.index === items[i].index)) {
				this.setSelection(items);
			} else {
				this.syncActiveEditShells();
			}
			return;
		}
		if (drag.rotate) {
			this.drag = null;
			drag.tip?.remove();
			drag.item.surface.classList.remove("edit-rotating");
			this.releaseCapture(drag.pointerID);
			const finishProxy = () => {
				this.unmountDragProxy(drag);
				this.restoreItem(drag.item);
				this.syncActiveEditShells();
			};
			if (Math.abs(drag.delta) > 1e-4 && this.options.onRotate) {
				Promise.resolve(this.options.onRotate(drag.item, drag.delta)).then(finishProxy, finishProxy);
			} else finishProxy();
			return;
		}
		if (drag.shape) {
			this.drag = null;
			drag.guides?.preview.remove();
			this.releaseCapture(drag.pointerID);
			this.syncActiveEditShells();
			if (drag.annotation) {
				const point = drag.origin || pagePoint(drag.clientX, drag.clientY, drag.rect, drag.page, drag.rotation);
				const box = drag.box || { ...point, width: drag.annotation === "watermark" ? 0 : drag.annotation === "note" ? 5 : 40, height: drag.annotation === "watermark" ? 0 : drag.annotation === "note" ? 5 : 12 };
				drag.preview.remove();
				this.setTool("");
				this.options.onDrawAnnotation(drag.page.index, drag.annotation, box);
				return;
			}
			if (drag.shape === "text") {
				const from = drag.origin || pagePoint(drag.clientX, drag.clientY, drag.rect, drag.page, drag.rotation);
				const x = Math.max(0, Math.min(from.x, drag.page.width - 1));
				const y = Math.max(0, Math.min(from.y, drag.page.height - 1));
				const box = drag.box ? { ...drag.box, wrap: true } : { x, y, width: Math.min(80, drag.page.width - x), height: 5, wrap: false };
				drag.preview.remove();
				this.setTool("");
				this.options.onDrawText(drag.page.index, box, drag.surface, drag.page);
				return;
			}
			if (!drag.box) {
				drag.preview.remove();
				return;
			}
			this.setTool("");
			Promise.resolve(this.options.onDraw(drag.page.index, drag.shape, drag.box, drag.style))
				.finally(() => drag.preview.remove());
			return;
		}
		if (drag.corner && drag.box) {
			this.drag = null;
			drag.extent?.remove();
			drag.guides?.preview.remove();
			this.releaseCapture(drag.pointerID);
			this.syncActiveEditShells();
			const frame = drag.item.textFrame;
			const geometry = drag.item.type === "TableObject" && drag.item.table
				? { x: 0, y: 0, width: drag.item.table.width, height: drag.item.table.height }
				: drag.item.oriented?.box || drag.item.geometry || (frame ? { x: drag.item.x, width: textFrameBox(drag.item).width } : drag.item);
			const changed = Object.keys(drag.box).some((key) => drag.box[key] !== geometry[key]);
			const apply = drag.item.shape || drag.item.oriented ? this.options.onReshape : canEditObject(drag.item, "stretch") ? this.options.onResize : this.options.onTextWidth;
			const cleanupPreview = () => {
				drag.preview?.remove();
				if (drag.hiddenArtwork) drag.hiddenArtwork.style.visibility = drag.artworkVisibility;
				this.unmountDragProxy(drag);
			};
			Promise.resolve(changed && apply(drag.item, drag.box)).then(
				() => {
					cleanupPreview();
					this.restoreItem(drag.item);
				},
				() => {
					cleanupPreview();
					this.restoreItem(drag.item);
				}
			);
			return;
		}
		if (drag.change && (drag.change.x || drag.change.y || drag.change.scale !== 1)) {
			this.drag = null;
			drag.extent?.remove();
			drag.guides?.preview.remove();
			this.releaseCapture(drag.pointerID);
			const finishProxy = () => {
				this.unmountDragProxy(drag);
				this.restoreItem(drag.item);
				this.syncActiveEditShells();
			};
			Promise.resolve(this.options.onTransform(drag.item, drag.change)).then(finishProxy, finishProxy);
		} else {
			const clickTable = Boolean(drag.tableClickSelect && !drag.change && !drag.box && drag.item === this.selected);
			const clickPoint = clickTable ? (drag.origin || pagePoint(drag.clientX, drag.clientY, drag.rect, drag.item.page, drag.rotation)) : null;
			const clickItem = drag.item;
			this.cancel();
			if (clickTable && clickPoint) this.options.onTableSelectPoint?.(clickItem, clickPoint);
		}
	}

	cancel() {
		const drag = this.drag;
		this.drag = null;
		if (drag) {
			if (drag.frame) {
				cancelAnimationFrame(drag.frame);
				drag.frame = 0;
			}
			drag.pendingEvent = null;
			if (drag.eraseQueue) drag.eraseQueue.length = 0;
			drag.extent?.remove();
			drag.tip?.remove();
			drag.item?.surface?.classList.remove("edit-rotating");
			this.unmountDragProxy(drag);
			if (drag.hiddenArtwork) drag.hiddenArtwork.style.visibility = drag.artworkVisibility;
			for (const item of drag.erased || []) {
				item.node?.classList.remove("erasing");
				this.syncItemDOM(item);
			}
			if (drag.crop) {
				this.crop.box = drag.box;
				this.paintCrop();
			}
			drag.preview?.remove();
			drag.guides?.preview.remove();
			if (drag.ink) this.redrawInkSurface(drag.surface);
			if (drag.marquee) {
				const current = this.items();
				if (current.length !== drag.before.length || !current.every((item, i) => item === drag.before[i])) {
					this.setSelection(drag.before);
				}
			}
			if (drag.item) this.restoreItem(drag.item);
			this.releaseCapture(drag.pointerID);
			this.syncActiveEditShells();
		}
	}

	isInkBlocked() {
		return Boolean((this.options.heavyBusy || this.options.busy)());
	}

	flushInk() {
		return this.inkFlushPromise || Promise.resolve(true);
	}

	clearInkQueue(force = false) {
		this.inkQueue.length = 0;
		const activeSurface = !force && this.drag?.ink ? this.drag.surface : null;
		for (const [surface, layer] of [...this.inkLayers]) {
			if (surface === activeSurface) continue;
			if (layer.removeFrame) {
				cancelAnimationFrame(layer.removeFrame);
				layer.removeFrame = 0;
			}
			layer.canvas.remove();
			this.inkLayers.delete(surface);
		}
	}

	ensureInkLayer(surface, page, rect, rotation) {
		const dispW = rotation % 180 ? rect.height : rect.width, dispH = rotation % 180 ? rect.width : rect.height;
		const dpr = Math.min(window.devicePixelRatio || 1, 3);
		const cap = Math.min(1, 4096 / Math.max(dispW * dpr, dispH * dpr, 1));
		const width = Math.max(1, Math.round(dispW * dpr * cap)), height = Math.max(1, Math.round(dispH * dpr * cap));
		let layer = this.inkLayers.get(surface);
		let resized = false;
		if (!layer) {
			const canvas = document.createElement("canvas");
			canvas.className = "edit-preview edit-ink-preview";
			canvas.width = width;
			canvas.height = height;
			Object.assign(canvas.style, { position: "absolute", inset: "0", width: "100%", height: "100%", pointerEvents: "none" });
			const ctx = canvas.getContext("2d");
			surface.append(canvas);
			layer = { canvas, ctx, buffer: null, bufferCtx: null, removeFrame: 0, width, height, pageWidth: page.width, pageHeight: page.height };
			this.inkLayers.set(surface, layer);
		} else {
			if (layer.removeFrame) {
				cancelAnimationFrame(layer.removeFrame);
				layer.removeFrame = 0;
			}
			if (layer.canvas.parentNode !== surface) surface.append(layer.canvas);
			if (Math.abs(layer.width - width) > 2 || Math.abs(layer.height - height) > 2 || layer.pageWidth !== page.width || layer.pageHeight !== page.height) {
				layer.canvas.width = width;
				layer.canvas.height = height;
				if (layer.buffer) {
					layer.buffer.width = width;
					layer.buffer.height = height;
				}
				layer.width = width;
				layer.height = height;
				layer.pageWidth = page.width;
				layer.pageHeight = page.height;
				resized = true;
			}
		}
		layer.ctx.setTransform(layer.width / page.width, 0, 0, layer.height / page.height, 0, 0);
		if (resized) this.redrawInkSurface(surface);
		return layer;
	}

	redrawInkSurface(surface, deferRemove = false) {
		const layer = this.inkLayers.get(surface);
		const pending = this.inkQueue.filter(stroke => stroke.surface === surface);
		const active = this.drag?.ink && this.drag.surface === surface ? this.drag : null;
		if (!pending.length && !active) {
			if (layer) {
				if (deferRemove && surface?.isConnected) {
					if (!layer.removeFrame) {
						layer.removeFrame = requestAnimationFrame(() => {
							layer.removeFrame = 0;
							const stillPending = this.inkQueue.some(stroke => stroke.surface === surface);
							const stillActive = this.drag?.ink && this.drag.surface === surface;
							if (!stillPending && !stillActive && this.inkLayers.get(surface) === layer) {
								layer.canvas.remove();
								this.inkLayers.delete(surface);
							}
						});
					}
				} else {
					if (layer.removeFrame) {
						cancelAnimationFrame(layer.removeFrame);
						layer.removeFrame = 0;
					}
					layer.canvas.remove();
					this.inkLayers.delete(surface);
				}
			}
			return;
		}
		if (!layer) return;
		if (layer.removeFrame) {
			cancelAnimationFrame(layer.removeFrame);
			layer.removeFrame = 0;
		}
		const { canvas, ctx } = layer;
		if (canvas.parentNode !== surface && surface.isConnected) surface.append(canvas);
		const strokeCount = pending.length + (active ? 1 : 0);
		if (strokeCount > 1) {
			if (!layer.buffer) {
				layer.buffer = document.createElement("canvas");
				layer.buffer.width = canvas.width;
				layer.buffer.height = canvas.height;
				layer.bufferCtx = layer.buffer.getContext("2d");
			} else if (layer.buffer.width !== canvas.width || layer.buffer.height !== canvas.height) {
				layer.buffer.width = canvas.width;
				layer.buffer.height = canvas.height;
			}
			const bctx = layer.bufferCtx;
			if (bctx) {
				bctx.save();
				bctx.setTransform(1, 0, 0, 1, 0, 0);
				bctx.clearRect(0, 0, layer.buffer.width, layer.buffer.height);
				bctx.restore();
				bctx.setTransform(layer.width / layer.pageWidth, 0, 0, layer.height / layer.pageHeight, 0, 0);
				for (const stroke of pending) drawInkStroke(bctx, stroke.points, stroke.style, stroke.pressure);
				if (active) drawInkStroke(bctx, active.points, active.style, active.pressure);
				ctx.save();
				ctx.setTransform(1, 0, 0, 1, 0, 0);
				ctx.clearRect(0, 0, canvas.width, canvas.height);
				ctx.drawImage(layer.buffer, 0, 0);
				ctx.restore();
				ctx.setTransform(layer.width / layer.pageWidth, 0, 0, layer.height / layer.pageHeight, 0, 0);
				return;
			}
		}
		ctx.save();
		ctx.setTransform(1, 0, 0, 1, 0, 0);
		ctx.clearRect(0, 0, canvas.width, canvas.height);
		ctx.restore();
		ctx.setTransform(layer.width / layer.pageWidth, 0, 0, layer.height / layer.pageHeight, 0, 0);
		for (const stroke of pending) drawInkStroke(ctx, stroke.points, stroke.style, stroke.pressure);
		if (active) drawInkStroke(ctx, active.points, active.style, active.pressure);
	}

	reconcileInkPreview(index, page, surface) {
		let touched = false;
		for (const stroke of this.inkQueue) {
			if (stroke.pageIndex !== index) continue;
			if (stroke.surface !== surface) {
				const oldSurface = stroke.surface;
				stroke.surface = surface;
				this.redrawInkSurface(oldSurface);
			}
			touched = true;
		}
		const active = this.drag?.ink && this.drag.page.index === index ? this.drag : null;
		if (active) {
			if (active.surface !== surface) {
				const oldSurface = active.surface;
				const oldLayer = this.inkLayers.get(oldSurface) || active.layer;
				active.surface = surface;
				if (oldLayer && !this.inkLayers.has(surface)) {
					this.inkLayers.delete(oldSurface);
					this.inkLayers.set(surface, oldLayer);
					surface.append(oldLayer.canvas);
				}
				this.redrawInkSurface(oldSurface);
			}
			touched = true;
		}
		if (!touched && !this.inkLayers.has(surface)) return;
		const hasVisible = Boolean(active || this.inkQueue.some(stroke => stroke.surface === surface));
		if (hasVisible) {
			const rect = surface.getBoundingClientRect();
			if (rect.width > 0 && rect.height > 0) {
				const layer = this.ensureInkLayer(surface, page, rect, this.options.rotation());
				if (active) {
					active.layer = layer;
					active.rect = rect;
				}
			} else if (active?.layer && active.layer.canvas.parentNode !== surface) {
				this.inkLayers.set(surface, active.layer);
				surface.append(active.layer.canvas);
			}
		}
		this.redrawInkSurface(surface);
	}

	startInk(event) {
		const surface = event.target.closest(".page-surface") || this.nearestSurface(event), page = this.pages.get(surface);
		if (!page || !this.options.canInsert(page.index)) return;
		event.preventDefault();
		this.focus();
		const style = { ...this.options.drawStyle(), fill: false, stroke: true };
		const pressure = this.tool === "pen-pressure";
		const rect = surface.getBoundingClientRect(), rotation = this.options.rotation();
		const layer = this.ensureInkLayer(surface, page, rect, rotation);
		const initialRealPressure = event.pointerType === "pen" && event.pressure > 0 && Math.abs(event.pressure - 0.5) > 1e-3;
		this.drag = { ink: true, pressure, realPressure: initialRealPressure, points: [], lastTime: event.timeStamp || performance.now(),
			page, surface, style, layer, pointerID: event.pointerId, rect, rotation };
		this.capturePointer(event.pointerId);
		this.syncActiveEditShells();
		this.moveInk(event, this.drag);
	}

	moveInk(event, drag) {
		if (!drag.surface?.isConnected) {
			const mountedSurface = this.pageItemMap.get(drag.page.index)?.layer?.parentElement;
			if (mountedSurface?.isConnected) {
				drag.surface = mountedSurface;
				const rect = mountedSurface.getBoundingClientRect();
				if (rect.width > 0 && rect.height > 0) {
					drag.rect = rect;
					drag.layer = this.ensureInkLayer(mountedSurface, drag.page, rect, drag.rotation);
					this.redrawInkSurface(mountedSurface);
				}
			}
		}
		if (drag.surface?.isConnected && drag.layer.canvas.parentNode !== drag.surface) {
			this.inkLayers.set(drag.surface, drag.layer);
			drag.surface.append(drag.layer.canvas);
		}
		const coalesced = event.getCoalescedEvents?.() || [];
		const list = coalesced.length ? coalesced : [event];
		const pxSize = drag.page.width / Math.max(1, drag.rotation % 180 ? drag.rect.height : drag.rect.width);
		const minDist = Math.max(0.12, Math.min(0.4, pxSize * 0.75));
		const isUp = event.type === "pointerup";
		const ctx = drag.layer.ctx;
		for (const sample of list) {
			const raw = pagePoint(sample.clientX, sample.clientY, drag.rect, drag.page, drag.rotation);
			const point = {
				x: Math.max(0, Math.min(drag.page.width, raw.x)),
				y: Math.max(0, Math.min(drag.page.height, raw.y)),
			};
			const last = drag.points.at(-1);
			const time = sample.timeStamp || performance.now();
			const dist = last ? Math.hypot(point.x - last.x, point.y - last.y) : Infinity;
			if (!drag.pressure) {
				point.pressure = 0.5;
			} else if (sample.pointerType === "pen") {
				const detected = sample.pressure > 0 && Math.abs(sample.pressure - 0.5) > 1e-3;
				const switched = !drag.realPressure && detected;
				if (detected) drag.realPressure = true;
				if (drag.realPressure) {
					const target = isUp ? last?.pressure ?? sample.pressure : sample.pressure;
					point.pressure = last ? last.pressure + (target - last.pressure) * (switched ? 0.25 : 0.45) : target;
				} else if (sample.pressure === 0) {
					point.pressure = isUp ? last?.pressure ?? 0 : 0;
				} else {
					point.pressure = simulateInkPressure(last, dist, time - drag.lastTime);
				}
			} else {
				point.pressure = simulateInkPressure(last, dist, time - drag.lastTime);
			}
			point.pressure = Math.max(0, Math.min(1, point.pressure));
			if (last) {
				if (isUp) {
					if (dist < 0.02) continue;
				} else if (drag.pressure ? dist < minDist && Math.abs(point.pressure - last.pressure) < 0.03 : dist < minDist) {
					continue;
				}
			}
			drag.lastTime = time;
			drag.points.push(point);
			drawInkSegment(ctx, last, point, drag.style, drag.pressure);
		}
	}

	finishInk(drag) {
		if (!drag.points.length || drag.pressure && drag.points.every(point => point.pressure === 0)) {
			this.redrawInkSurface(drag.surface);
			return;
		}
		const points = simplifyInkPoints(drag.points, drag.style.lineWidth, drag.pressure);
		if (!points.length) {
			this.redrawInkSurface(drag.surface);
			return;
		}
		this.inkQueue.push({ pageIndex: drag.page.index, surface: drag.surface, page: drag.page,
			points, style: drag.style, pressure: drag.pressure, state: "queued" });
		this.syncActiveEditShells();
		this.drainInkQueue();
	}

	drainInkQueue() {
		if (this.inkFlushing) return this.inkFlushPromise;
		this.inkFlushing = true;
		const run = async () => {
			let ok = true;
			try {
				while (this.inkQueue.length) {
					const stroke = this.inkQueue.find(entry => entry.state === "queued");
					if (!stroke) break;
					stroke.state = "submitting";
					this.inkSubmitting = true;
					let saved = false;
					let failedError = null;
					try {
						saved = Boolean(await this.options.onDrawInk(stroke.pageIndex, stroke.points, stroke.style, stroke.pressure));
					} catch (error) {
						failedError = error;
					} finally {
						this.inkSubmitting = false;
					}
					const idx = this.inkQueue.indexOf(stroke);
					if (idx >= 0) this.inkQueue.splice(idx, 1);
					if (stroke.surface?.isConnected) {
						this.redrawInkSurface(stroke.surface, saved);
					} else if (stroke.surface && this.inkLayers.has(stroke.surface)) {
						const layer = this.inkLayers.get(stroke.surface);
						if (!this.inkQueue.some(entry => entry.surface === stroke.surface) && !(this.drag?.ink && this.drag.surface === stroke.surface)) {
							if (layer.removeFrame) {
								cancelAnimationFrame(layer.removeFrame);
								layer.removeFrame = 0;
							}
							layer.canvas.remove();
							this.inkLayers.delete(stroke.surface);
						}
					}
					if (!saved) {
						ok = false;
						if (failedError) this.options.onInkError?.(failedError);
					}
				}
			} finally {
				this.inkFlushing = false;
				this.inkFlushPromise = null;
				this.syncActiveEditShells();
			}
			return ok;
		};
		this.inkFlushPromise = run();
		return this.inkFlushPromise;
	}

	startErase(event) {
		const surface = event.target.closest(".page-surface") || this.nearestSurface(event);
		const page = this.pages.get(surface);
		if (!page) return;
		let eraseParent = "";
		let items;
		if (this.tool !== "erase-redact" && this.eraseScope?.parent) {
			if (this.eraseScope.index !== page.index) return;
			eraseParent = this.eraseScope.parent;
			items = page.items.filter(item => (item.parent || "") === eraseParent);
			if (!items.length) return;
		} else {
			items = page.items.filter(item => !(item.parent || ""));
		}
		event.preventDefault();
		this.focus();
		const rect = surface.getBoundingClientRect(), rotation = this.options.rotation();
		this.drag = { erase: this.tool, page, surface, parent: eraseParent, items,
			erased: new Set(), eraseQueue: [], shape: "rectangle", pointerID: event.pointerId, clientX: event.clientX, clientY: event.clientY,
			origin: pagePoint(event.clientX, event.clientY, rect, page, rotation), rect, rotation };
		if (this.tool === "erase-region") Object.assign(this.drag, this.createPreview(surface, page, "rectangle",
			{ fill: true, fillColor: "var(--accent-soft)", stroke: true, strokeColor: "var(--accent)", lineWidth: 0.2 }));
		if (this.tool === "erase-redact") {
			Object.assign(this.drag, this.createPreview(surface, page, "rectangle",
				{ fill: true, fillColor: "var(--danger-soft)", stroke: true, strokeColor: "var(--danger)", lineWidth: 0.25 }));
			this.drag.node.setAttribute("stroke-dasharray", "1.2 0.8");
		}
		if (this.tool === "erase-path") {
			Object.assign(this.drag, this.createPreview(surface, page, "path",
				{ fill: true, fillColor: "var(--accent-soft)", stroke: true, strokeColor: "var(--accent)", lineWidth: 0.2 }), { points: [], path: "" });
			this.drag.node.setAttribute("fill-rule", "evenodd");
		}
		this.capturePointer(event.pointerId);
		if (this.tool === "erase-object" || this.tool === "erase-path") {
			this.enqueueErase(event, this.drag);
			this.flushErase(this.drag, false);
		} else {
			this.moveErase(event, this.drag);
		}
	}

	markErased(drag, item) {
		drag.erased.add(item);
		const node = this.ensureNode(item);
		if (node) node.classList.add("erasing");
		if (item.needContour) {
			this.ensureContour(item);
			this.place(item);
		}
	}

	enqueueErase(event, drag) {
		const coalesced = event.getCoalescedEvents?.() || [];
		if (coalesced.length) {
			for (let i = 0; i < coalesced.length; i++) {
				drag.eraseQueue.push({ clientX: coalesced[i].clientX, clientY: coalesced[i].clientY });
			}
		} else {
			drag.eraseQueue.push({ clientX: event.clientX, clientY: event.clientY });
		}
	}

	scheduleErase(drag) {
		if (drag.frame) return;
		drag.frame = requestAnimationFrame(() => {
			drag.frame = 0;
			if (this.drag !== drag) return;
			this.flushErase(drag, false);
			this.autoScroll(drag);
			if (this.drag === drag && drag.eraseQueue.length) this.scheduleErase(drag);
		});
	}

	flushErase(drag, final = false) {
		const queue = drag.eraseQueue;
		if (!queue.length) return;
		if (drag.points) {
			const minStep = 2 * drag.page.width / Math.max(1, drag.rotation % 180 ? drag.rect.height : drag.rect.width);
			let updated = false;
			for (let i = 0; i < queue.length; i++) {
				const sample = queue[i];
				const point = pagePoint(sample.clientX, sample.clientY, drag.rect, drag.page, drag.rotation);
				const last = drag.points.at(-1);
				if (last && Math.hypot(point.x - last.x, point.y - last.y) < minStep) continue;
				drag.points.push(point);
				const box = drag.box || { x: point.x, y: point.y, width: 0, height: 0 };
				const right = Math.max(box.x + box.width, point.x), bottom = Math.max(box.y + box.height, point.y);
				drag.box = { x: Math.min(box.x, point.x), y: Math.min(box.y, point.y) };
				Object.assign(drag.box, { width: right - drag.box.x, height: bottom - drag.box.y });
				drag.path += `${drag.path ? " L" : "M"}${point.x} ${point.y}`;
				updated = true;
			}
			queue.length = 0;
			if (updated) drag.node.setAttribute("d", `${drag.path} Z`);
			return;
		}
		const tolerance = 3 * drag.page.width / Math.max(1, drag.rotation % 180 ? drag.rect.height : drag.rect.width);
		const startTime = performance.now();
		let processed = 0;
		while (processed < queue.length) {
			if (!final && processed > 0 && performance.now() - startTime >= 8) break;
			const sample = queue[processed++];
			const point = pagePoint(sample.clientX, sample.clientY, drag.rect, drag.page, drag.rotation);
			const prev = drag.lastErasePoint;
			drag.lastErasePoint = point;
			if (!prev) {
				const hitIndex = this.ensureHitIndex(drag.page);
				const hit = hitIndex.query(point, tolerance).find(item => (item.parent || "") === drag.parent && !drag.erased.has(item) && this.contains(item, point, tolerance));
				if (hit) this.markErased(drag, hit);
				continue;
			}
			const minX = Math.min(prev.x, point.x) - tolerance, minY = Math.min(prev.y, point.y) - tolerance;
			const maxX = Math.max(prev.x, point.x) + tolerance, maxY = Math.max(prev.y, point.y) + tolerance;
			const hitIndex = this.ensureHitIndex(drag.page);
			const candidates = hitIndex.queryIntersects({ x: minX, y: minY, width: maxX - minX, height: maxY - minY })
				.filter(item => (item.parent || "") === drag.parent && !drag.erased.has(item));
			if (!candidates.length) continue;
			const contourCandidates = [];
			for (let c = 0; c < candidates.length; c++) {
				const candidate = candidates[c];
				if (!candidate.contours) {
					if (segmentIntersectsBox(prev, point, candidate)) this.markErased(drag, candidate);
				} else if (segmentIntersectsBox(prev, point, candidate, tolerance)) {
					const hitPaths = this.ensureHitPaths(candidate);
					let subHit = false;
					for (let j = 0; j < hitPaths.length; j++) {
						const b = hitPaths[j].bounds;
						if (!b || segmentIntersectsBox(prev, point, { x: b.minX, y: b.minY, width: b.maxX - b.minX, height: b.maxY - b.minY }, tolerance)) {
							subHit = true;
							break;
						}
					}
					if (subHit) contourCandidates.push(candidate);
				}
			}
			if (!contourCandidates.length) continue;
			const dx = point.x - prev.x, dy = point.y - prev.y, dist = Math.hypot(dx, dy);
			const step = Math.max(tolerance * 0.45, 0.2);
			const steps = Math.max(1, Math.min(64, Math.ceil(dist / step)));
			for (let i = 1; i <= steps; i++) {
				const t = i / steps;
				const pt = { x: prev.x + dx * t, y: prev.y + dy * t };
				for (let c = 0; c < contourCandidates.length; c++) {
					const candidate = contourCandidates[c];
					if (drag.erased.has(candidate)) continue;
					if (this.contains(candidate, pt, tolerance)) this.markErased(drag, candidate);
				}
			}
		}
		if (processed >= queue.length) queue.length = 0;
		else queue.splice(0, processed);
	}

	moveErase(event, drag) {
		this.moveShape(event, drag);
	}

	activeParent(index, items = this.items()) {
		if (!items.length) return "";
		const parent = items[0].parent || "";
		if (!parent) return "";
		return items.every(item => item.index === index && (item.parent || "") === parent) ? parent : "";
	}

	startBrushApply(event, viewerMetrics) {
		const target = this.targetAt(event);
		const surface = target?.surface || event.target.closest(".page-surface");
		const page = this.pages.get(surface);
		if (!page) return;
		event.preventDefault();
		this.focus();
		if (target && !target.items && target.type === "TableObject" && this.options.canBrushTableCell?.(target)) {
			if (this.options.onBrushTablePointerDown?.(target, event)) return;
		}
		const rect = this.getSurfaceRect(surface), rotation = this.options.rotation();
		const origin = pagePoint(event.clientX, event.clientY, rect, page, rotation);
		const scopeParent = target?.parent || this.activeParent(page.index, this.items());
		this.drag = {
			brush: true, target, page, surface, origin, parent: scopeParent || "",
			box: null, moved: false, preview: null, node: null,
			pointerID: event.pointerId, clientX: event.clientX, clientY: event.clientY, rect, rotation, ...viewerMetrics,
		};
		this.capturePointer(event.pointerId);
	}

	moveBrushApply(event, drag) {
		if (!drag.moved && Math.hypot(event.clientX - drag.clientX, event.clientY - drag.clientY) < 3) return;
		if (!drag.preview) {
			const created = this.createPreview(drag.surface, drag.page, "rectangle", { fill: true, fillColor: "var(--accent-soft)", stroke: true, strokeColor: "var(--accent)", lineWidth: 0.2 });
			drag.preview = created.preview;
			drag.node = created.node;
		}
		drag.moved = true;
		const from = drag.origin ||= pagePoint(drag.clientX, drag.clientY, drag.rect, drag.page, drag.rotation);
		const to = pagePoint(event.clientX, event.clientY, drag.rect, drag.page, drag.rotation);
		const box = { x: Math.min(from.x, to.x), y: Math.min(from.y, to.y), width: Math.abs(to.x - from.x), height: Math.abs(to.y - from.y) };
		paintShape(drag.node, "rectangle", box);
		drag.box = box;
	}

	startMarquee(event, additive) {
		const surface = event.target.closest(".page-surface"), page = this.pages.get(surface);
		if (!page) {
			this.select(null);
			return;
		}
		event.preventDefault();
		const before = this.items();
		const rect = surface.getBoundingClientRect(), rotation = this.options.rotation();
		const origin = pagePoint(event.clientX, event.clientY, rect, page, rotation);
		const scopeParent = this.activeParent(page.index, before);
		const parentItem = scopeParent ? this.pageItem(page.index, scopeParent) : null;
		const insideParent = Boolean(parentItem && origin.x >= parentItem.x && origin.x <= parentItem.x + parentItem.width
			&& origin.y >= parentItem.y && origin.y <= parentItem.y + parentItem.height);
		const marqueeParent = scopeParent && (additive || insideParent) ? scopeParent : "";
		const base = additive ? before.filter(item => item.index === page.index && (item.parent || "") === marqueeParent) : [];
		this.drag = { marquee: true, page, surface, before, base, parent: marqueeParent, origin, box: null, moved: false,
			...this.createPreview(surface, page, "rectangle", { fill: true, fillColor: "var(--accent-soft)", stroke: true, strokeColor: "var(--accent)", lineWidth: 0.2 }),
			pointerID: event.pointerId, clientX: event.clientX, clientY: event.clientY, rect, rotation };
		this.capturePointer(event.pointerId);
	}

	moveMarquee(event, drag) {
		const from = drag.origin ||= pagePoint(drag.clientX, drag.clientY, drag.rect, drag.page, drag.rotation);
		const to = pagePoint(event.clientX, event.clientY, drag.rect, drag.page, drag.rotation);
		const box = { x: Math.min(from.x, to.x), y: Math.min(from.y, to.y), width: Math.abs(to.x - from.x), height: Math.abs(to.y - from.y) };
		paintShape(drag.node, "rectangle", box);
		drag.box = box;
		drag.moved ||= Math.hypot(event.clientX - drag.clientX, event.clientY - drag.clientY) >= 3 || Math.hypot(to.x - from.x, to.y - from.y) > 0.2;
	}

	startShape(event) {
		const surface = event.target.closest(".page-surface") || (this.tool !== "text" && this.nearestSurface(event));
		const page = this.pages.get(surface);
		if (!page || !this.options.canInsert(page.index)) {
			return;
		}
		event.preventDefault();
		this.focus();
		const annotation = this.tool.startsWith("annotation:") ? this.tool.slice(11) : "";
		const shape = annotation ? "rectangle" : this.tool;
		const style = this.options.drawStyle();
		if (annotation === "watermark") {
			Object.assign(style, { fill: false, stroke: true, strokeColor: "var(--accent)", lineWidth: 1 });
		}
		if (openShape(shape)) {
			style.fill = false;
			style.stroke = true;
		}
		const rect = surface.getBoundingClientRect(), rotation = this.options.rotation();
		const rawOrigin = pagePoint(event.clientX, event.clientY, rect, page, rotation);
		const origin = { x: Math.max(0, Math.min(rawOrigin.x, page.width)), y: Math.max(0, Math.min(rawOrigin.y, page.height)) };
		this.drag = { shape, annotation, page, surface, ...this.createPreview(surface, page, shape === "text" ? "rectangle" : shape, style), style, pointerID: event.pointerId,
			rect, rotation, origin, clientX: event.clientX, clientY: event.clientY };
		if (annotation === "watermark") this.drag.node.setAttribute("vector-effect", "non-scaling-stroke");
		this.capturePointer(event.pointerId);
	}

	nearestSurface(event) {
		let nearest = null, distance = Infinity;
		for (const surface of this.viewer.querySelectorAll(".page-surface")) {
			if (!this.pages.has(surface)) continue;
			const rect = surface.getBoundingClientRect();
			const next = Math.hypot(Math.max(rect.left - event.clientX, 0, event.clientX - rect.right),
				Math.max(rect.top - event.clientY, 0, event.clientY - rect.bottom));
			if (next < distance) {
				nearest = surface;
				distance = next;
			}
		}
		return nearest;
	}

	createPreview(surface, page, shape, style) {
		const preview = document.createElementNS(SVG_NAMESPACE, "svg");
		preview.classList.add("edit-preview");
		preview.setAttribute("viewBox", `0 0 ${page.width} ${page.height}`);
		const node = document.createElementNS(SVG_NAMESPACE, shapeSVGTag(shape));
		node.setAttribute("fill", style.fill ? style.fillColor : "none");
		node.setAttribute("stroke", style.stroke ? style.strokeColor : "none");
		node.setAttribute("stroke-width", style.lineWidth);
		preview.append(node);
		surface.append(preview);
		return { preview, node };
	}

	moveShape(event, drag) {
		const clamp = p => ({ x: Math.max(0, Math.min(p.x, drag.page.width)), y: Math.max(0, Math.min(p.y, drag.page.height)) });
		const from = drag.origin = drag.origin ? clamp(drag.origin) : clamp(pagePoint(drag.clientX, drag.clientY, drag.rect, drag.page, drag.rotation));
		const raw = clamp(pagePoint(event.clientX, event.clientY, drag.rect, drag.page, drag.rotation));
		const shift = event.shiftKey && drag.shape !== "text";
		let to = constrainedPoint(from, raw, drag.shape, shift);
		if (shift) {
			const dx = to.x - from.x, dy = to.y - from.y;
			if (lineShape(drag.shape)) {
				let t = 1;
				if (dx > 0) t = Math.min(t, (drag.page.width - from.x) / dx);
				else if (dx < 0) t = Math.min(t, -from.x / dx);
				if (dy > 0) t = Math.min(t, (drag.page.height - from.y) / dy);
				else if (dy < 0) t = Math.min(t, -from.y / dy);
				t = Math.max(0, t);
				to = { x: from.x + dx * t, y: from.y + dy * t };
			} else {
				const maxX = dx < 0 ? from.x : drag.page.width - from.x;
				const maxY = dy < 0 ? from.y : drag.page.height - from.y;
				const size = Math.min(Math.abs(dx), Math.abs(dy), maxX, maxY);
				to = { x: from.x + (dx < 0 ? -size : size), y: from.y + (dy < 0 ? -size : size) };
			}
		}
		to = clamp(to);
		if (!event.altKey && !shift) {
			const alignment = this.ensureAlignment(drag, null);
			const tol = this.alignmentTolerance(drag, drag.page);
			const hit = alignment.snapEdges({ x: to.x, y: to.y, width: 0, height: 0 }, { left: true, top: true }, tol);
			if (hit.x) to.x = Math.max(0, Math.min(drag.page.width, to.x + hit.x.delta));
			if (hit.y) to.y = Math.max(0, Math.min(drag.page.height, to.y + hit.y.delta));
			const bounds = { x: Math.min(from.x, to.x), y: Math.min(from.y, to.y), width: Math.abs(to.x - from.x), height: Math.abs(to.y - from.y) };
			const lines = [];
			if (hit.x) lines.push(alignmentGuidePath("x", hit.x.position, hit.x.target, bounds));
			if (hit.y) lines.push(alignmentGuidePath("y", hit.y.position, hit.y.target, bounds));
			this.showGuides(drag, drag.surface, drag.page, lines.join(""));
		} else {
			this.showGuides(drag, drag.surface, drag.page, "");
		}
		const x = Math.min(from.x, to.x), y = Math.min(from.y, to.y);
		const width = Math.abs(to.x - from.x);
		const height = drag.shape === "text" ? Math.min(Math.max(5, Math.abs(to.y - from.y)), Math.max(0, drag.page.height - y)) : Math.abs(to.y - from.y);
		const moved = Math.hypot(event.clientX - drag.clientX, event.clientY - drag.clientY) >= 3 || Math.hypot(to.x - from.x, to.y - from.y) > 0.2;
		const valid = moved && (lineShape(drag.shape) ? width > 0 || height > 0 : width > 0 && height > 0);
		drag.box = valid ? lineShape(drag.shape)
			? { x: from.x, y: from.y, width: to.x - from.x, height: to.y - from.y }
			: { x, y, width, height } : null;
		paintShape(drag.node, drag.shape === "text" ? "rectangle" : drag.shape, lineShape(drag.shape)
			? { x: from.x, y: from.y, width: to.x - from.x, height: to.y - from.y } : { x, y, width, height });
	}

	modifierChange(event) {
		const pointer = this.drag?.pointer;
		if ((event.key === "Shift" || event.key === "Alt") && pointer) {
			this.move({ pointerId: pointer.pointerId, clientX: pointer.clientX, clientY: pointer.clientY,
				shiftKey: event.shiftKey, altKey: event.altKey, preventDefault() {} });
		}
	}

	keyUp(event) {
		this.modifierChange(event);
		if (this.nudge?.keys.delete(event.key) && !this.nudge.keys.size) this.scheduleNudgeCommit();
	}

	nudgeStep(item, shiftKey) {
		const rect = item.surface.getBoundingClientRect();
		const pxPerMm = (this.options.rotation() % 180 ? rect.height : rect.width) / item.page.width;
		const base = Math.round(Math.max(0.1, Math.min(1, 1 / (pxPerMm || PX_PER_MM))) * 100) / 100;
		return shiftKey ? Math.round(base * 10 * 100) / 100 : base;
	}

	scheduleNudgeCommit() {
		clearTimeout(this.nudgeTimer);
		this.nudgeTimer = setTimeout(() => {
			this.nudgeTimer = null;
			this.commitNudge();
		}, 350);
	}

	nudgeChanged() {
		return Boolean(this.nudge && (this.nudge.x || this.nudge.y) || this.pendingNudge && (this.pendingNudge.x || this.pendingNudge.y));
	}

	discardPendingNudge() {
		if (!this.nudge && !this.pendingNudge) return false;
		const changed = this.nudgeChanged();
		this.cancelNudge();
		return changed;
	}

	cancelNudge() {
		clearTimeout(this.nudgeTimer);
		this.nudgeTimer = null;
		this.pendingNudge = null;
		const nudge = this.nudge;
		this.nudge = null;
		if (nudge) {
			this.restoreItem(nudge.item);
			this.options.onNudgeChange?.();
		}
	}

	commitNudge() {
		clearTimeout(this.nudgeTimer);
		this.nudgeTimer = null;
		if (this.nudgeCommit) return this.nudgeCommit;
		const nudge = this.nudge;
		if (!nudge) return Promise.resolve(true);
		this.nudge = null;
		const clearSeq = this.clearSeq;
		this.nudgeCommit = Promise.resolve().then(() => nudge.x || nudge.y
			? this.options.onTransform(nudge.item, { x: nudge.x, y: nudge.y, scale: 1 }) : true).finally(() => {
			this.restoreItem(nudge.item);
			this.nudgeCommit = null;
			const queued = this.pendingNudge;
			this.pendingNudge = null;
			if (queued && this.clearSeq === clearSeq && this.enabled && this.selected && this.selected.index === queued.index && canEditObject(this.selected, "move")) {
				const currentIDs = this.items().map(member => member.id).join("\0");
				if (currentIDs === queued.ids && (queued.x || queued.y)) {
					this.nudge = { item: this.selected, x: queued.x, y: queued.y, keys: new Set() };
					this.place(this.nudge.item, { x: queued.x, y: queued.y, scale: 1 });
					this.scheduleNudgeCommit();
				}
			}
			this.options.onNudgeChange?.();
		});
		return this.nudgeCommit;
	}

	keyDown(event, toolbar = false) {
		if (event.defaultPrevented || !toolbar && event.target?.closest("input, textarea, select, [contenteditable]")) return;
		if (this.crop && !this.options.busy()) {
			if (event.key === "Escape" || event.key === "Enter") {
				event.preventDefault();
				event.stopPropagation();
				if (event.key === "Enter") this.commitCrop();
				else if (this.drag) this.cancel();
				else this.closeCrop();
			}
			return;
		}
		this.modifierChange(event);
		if (event.key === "Escape" && this.drag && !this.tool && !this.options.busy()) {
			event.preventDefault();
			event.stopPropagation();
			this.cancel();
			return;
		}
		if (event.key === "Escape" && this.tool && !this.options.busy()) {
			event.preventDefault();
			event.stopPropagation();
			this.setTool("");
			return;
		}
		if (event.key === "Escape" && !this.input && this.enabled && !this.options.busy() && !this.nudge && this.selectParent()) {
			event.preventDefault();
			event.stopPropagation();
			return;
		}
		const directions = { ArrowLeft: [-1, 0], ArrowRight: [1, 0], ArrowUp: [0, -1], ArrowDown: [0, 1] };
		if (this.nudgeCommit && !this.input && this.enabled && this.selected && !this.drag
			&& !event.ctrlKey && !event.metaKey && !event.altKey && !event.isComposing
			&& directions[event.key] && canEditObject(this.selected, "move") && !document.body.hasAttribute("data-busy")) {
			event.preventDefault();
			event.stopPropagation();
			const [x, y] = directions[event.key];
			const [dx, dy] = [[x, y], [y, -x], [-x, -y], [-y, x]][this.options.rotation() / 90];
			const step = this.nudgeStep(this.selected, event.shiftKey);
			const ids = this.items().map(member => member.id).join("\0");
			if (!this.pendingNudge || this.pendingNudge.index !== this.selected.index || this.pendingNudge.ids !== ids) {
				this.pendingNudge = { index: this.selected.index, ids, x: 0, y: 0 };
			}
			this.pendingNudge.x = Math.round((this.pendingNudge.x + dx * step) * 1000) / 1000;
			this.pendingNudge.y = Math.round((this.pendingNudge.y + dy * step) * 1000) / 1000;
			return;
		}
		if (this.input || !this.enabled || !this.selected || this.options.busy() || this.nudgeCommit || event.ctrlKey || event.metaKey || event.altKey || event.isComposing) {
			return;
		}
		if (!this.drag && !this.nudge && this.options.onTableKeyDown?.(event)) return;
		if (event.key === "Tab" && !this.drag && !this.nudge) {
			const selectedItems = this.items();
			const scopeParent = (event.shiftKey ? selectedItems[0] : selectedItems.at(-1))?.parent || "";
			const items = this.pageItems(this.selected.index).filter(item => (item.parent || "") === scopeParent);
			if (items.length) {
				event.preventDefault();
				event.stopPropagation();
				const indexes = selectedItems.map(item => items.indexOf(item)).filter(index => index >= 0);
				const anchorIndex = indexes.length ? (event.shiftKey ? Math.min(...indexes) : Math.max(...indexes)) : -1;
				const next = anchorIndex < 0 ? (event.shiftKey ? items.length - 1 : 0)
					: (anchorIndex + (event.shiftKey ? -1 : 1) + items.length) % items.length;
				this.select(items[next]);
			}
			return;
		}
		const edit = event.key === "Enter" || event.key === "F2";
		const remove = event.key === "Delete" || event.key === "Backspace";
		if (event.key !== "Escape" && !remove && !edit && !directions[event.key]) {
			return;
		}
		event.preventDefault();
		event.stopPropagation();
		if (event.key === "Escape") {
			this.nudge ? this.cancelNudge() : this.drag ? this.cancel() : this.clear();
		} else if (remove && canEditObject(this.selected, "delete")) {
			if (this.nudge) {
				const clearSeq = this.clearSeq;
				this.commitNudge().then(saved => { if (saved && this.clearSeq === clearSeq && this.selected) this.options.onDelete(this.selected); });
			} else this.options.onDelete(this.selected);
		} else if (edit && !this.drag && !this.selected.items) {
			if (this.nudge) {
				const clearSeq = this.clearSeq;
				this.commitNudge().then(saved => { if (saved && this.clearSeq === clearSeq && this.selected) this.options.onEdit(this.selected); });
			} else this.options.onEdit(this.selected);
		} else if (!this.drag && directions[event.key] && canEditObject(this.selected, "move")) {
			const [x, y] = directions[event.key];
			const [dx, dy] = [[x, y], [y, -x], [-x, -y], [-y, x]][this.options.rotation() / 90];
			const step = this.nudgeStep(this.selected, event.shiftKey);
			const nudge = this.nudge ||= { item: this.selected, x: 0, y: 0, keys: new Set() };
			nudge.keys.add(event.key);
			nudge.x = Math.round((nudge.x + dx * step) * 1000) / 1000;
			nudge.y = Math.round((nudge.y + dy * step) * 1000) / 1000;
			this.place(nudge.item, { x: nudge.x, y: nudge.y, scale: 1 });
			this.scheduleNudgeCommit();
			this.options.onNudgeChange?.();
		}
	}

	editText(item, face, source = null, rich = null, faces = null) {
		this.cancel();
		this.closeText();
		if (!item.tableCell && (!item.selectionIDs || item.paragraphIDs)) this.select(item);
		for (const face of faces?.values() || []) document.fonts.add(face);
		document.fonts.add(face);
		const input = document.createElement("div");
		input.className = item.tableCell ? "edit-text edit-table-cell-input" : "edit-text";
		input.setAttribute("dir", "auto");
		input.contentEditable = "true";
		input.spellcheck = false;
		if (!rich) {
			for (const text of item.text.split("\n")) {
				const paragraph = document.createElement("div");
				paragraph.setAttribute("dir", "auto");
				if (text) paragraph.textContent = text;
				else paragraph.append(document.createElement("br"));
				input.append(paragraph);
			}
		}
		const left = rich ? 0 : item.leftIndent || 0;
		const frame = { ...(rich?.frame || item.textFrame || { width: item.width, height: item.height, matrix: [1, 0, 0, 1, item.x, item.y] }) };
		if (!rich?.frame && item.paragraphWidth != null) frame.width = item.paragraphWidth;
		const [a, b, c, d, e, f] = frame.matrix;
		Object.assign(input.style, {
			left: "0px", top: "0px",
			transform: `matrix(${a},${b},${c},${d},${(e + a * left) * PX_PER_MM},${(f + b * left) * PX_PER_MM})`,
			whiteSpace: item.wrap ? "pre-wrap" : "pre",
			unicodeBidi: "plaintext",
			fontFamily: `"${face.family}"`, fontSize: `${item.size * PX_PER_MM}px`,
			lineHeight: item.paragraphHeight || item.lineHeight ? `${(item.paragraphHeight || item.lineHeight) * PX_PER_MM}px` : "normal", color: item.color,
			textAlign: item.align || "left",
			letterSpacing: `${(item.letterSpacing || 0) * PX_PER_MM}px`,
			textIndent: `${(item.firstLineIndent || 0) * PX_PER_MM}px`,
		});
		const hiddenMembers = item.selectionIDs || item.paragraphIDs ? [...(item.items || [])] : [];
		this.input = { input, item, face, faces, frame, source: Boolean(source), fontChoice: item.fontChoice, hiddenMembers };
		const editing = this.input;
		if (rich) editing.rich = new RichTextSession(this, rich.model, rich.faces, rich.fonts, rich.resources);
		if (source) {
			editing.selectionListener = () => {
				if (this.input !== editing) return;
				this.paintSourceSelection();
			};
			document.addEventListener("selectionchange", editing.selectionListener);
		}
		if (source) editing.history = { entries: [{ value: item.text, face, fontChoice: item.fontChoice }], index: 0 };
		if (typeof item.surface?._scale === "number" && Number.isFinite(item.surface._scale)) {
			input.style.setProperty("--surface-scale", String(item.surface._scale));
		}
		const matrixScale = source ? 1 : Math.min(Math.hypot(a, b), Math.hypot(c, d)) || 1;
		input.style.setProperty("--text-matrix-scale", String(matrixScale));
		if (item.tableCell) {
			item.tableCell.item.node?.classList.add("edit-table-editing");
			input.style.background = item.tableCell.background || "#ffffff";
			const valign = item.tableCell.valign || "middle";
			input.style.justifyContent = valign === "top" ? "flex-start" : valign === "bottom" ? "flex-end" : "center";
		} else {
			this.ensureNode(item);
			item.artwork?.classList.add("edit-text-source");
			item.node?.classList.add("edit-text-source");
			for (const member of hiddenMembers) {
				member.artwork?.classList.add("edit-text-source");
				member.node?.classList.add("edit-text-source");
			}
			if (!item.draft && (hiddenMembers.length ? !hiddenMembers.every(member => member.artwork) : !item.artwork)) input.style.background = "#fff";
		}
		item.surface.append(input);
		this.syncActiveEditShells();
		if (!editing.rich) this.fitTextInput();
		if (source) this.paintSourceText(source);
		input.addEventListener("input", () => {
			if (this.input !== editing || editing.composing) return;
			if (editing.source) {
				const selection = document.getSelection();
				const anchor = selection?.anchorNode;
				const glyphSpan = (anchor?.nodeType === 1 ? anchor : anchor?.parentElement)?.closest?.("span[data-glyph]");
				if (glyphSpan && glyphSpan.textContent !== glyphSpan.dataset.sourceChar) glyphSpan.removeAttribute("data-glyph");
			}
			editing.rich?.readInput();
			this.recordSourceText();
			this.options.onTextChange();
			this.previewSourceText();
		});
		input.addEventListener("compositionstart", () => {
			if (this.input !== editing) return;
			editing.rich?.remember();
			if (editing.rich) editing.rich.beforeCaret = editing.rich.selection();
			this.rememberSourceSelection();
			editing.composing = true;
		});
		input.addEventListener("compositionend", () => {
			if (this.input !== editing) return;
			editing.composing = false;
			editing.compositionEndedAt = performance.now();
			if (editing.compositionWaitFinish) editing.compositionClearTimer?.();
			editing.rich?.readInput();
			this.recordSourceText();
			this.options.onTextChange();
			Promise.resolve().then(() => {
				if (this.input !== editing) return;
				if (editing.compositionWaitFinish) {
					editing.compositionWaitFinish(true);
				} else if (editing.commitAfterComposition) {
					const pending = editing.pendingSelectTarget;
					editing.pendingSelectTarget = null;
					if (pending) this.selectAfterText(pending.target, pending.index, pending.point);
					else this.commitText();
				} else {
					this.previewSourceText();
				}
			});
		});
		input.addEventListener("paste", event => {
			if (this.input !== editing) return;
			if (editing.rich) {
				editing.rich.paste(event).catch(error => { if (this.input === editing) this.setTextError(error); });
				return;
			}
			event.preventDefault();
			const copy = this.options.getTextClipboard ? this.options.getTextClipboard() : this.richClipboard;
			if (copy && event.clipboardData.getData(RICH_CLIPBOARD) === copy.token && event.clipboardData.getData("text/plain") === copy.text && this.options.onRichInput) {
				const data = new Map([RICH_CLIPBOARD, "text/plain"].map(key => [key, event.clipboardData.getData(key)]));
				const value = editTextValue(input), caret = editTextSelection(input, editing.range);
				Promise.resolve(this.options.onRichInput()).then(ready => {
					if (ready && this.input === editing && editing.rich.text === value && (!caret || editing.rich.selection().every((at, i) => at === caret[i])))
						return editing.rich.paste({ preventDefault() {}, clipboardData: { getData: key => data.get(key) || "" } });
				}).catch(error => { if (this.input === editing) this.setTextError(error); });
				return;
			}
			document.execCommand("insertText", false, event.clipboardData.getData("text/plain"));
		});
		input.addEventListener("beforeinput", event => {
			if (this.input !== editing) return;
			if (editing.rich) {
				if (event.inputType === "historyUndo" || event.inputType === "historyRedo") {
					event.preventDefault(); editing.rich.undo(event.inputType === "historyUndo" ? -1 : 1); return;
				}
				if (!editing.composing && ["deleteContentBackward", "deleteContentForward"].includes(event.inputType) && input.querySelector("br[data-text-wrap]")) {
					event.preventDefault();
					const rich = editing.rich, range = rich.selection();
					if (range[0] === range[1]) {
						const bounds = [0, ...Array.from(graphemes.segment(rich.text), part => part.index + part.segment.length)];
						if (event.inputType === "deleteContentBackward") range[0] = bounds.findLast(at => at < range[0]) ?? 0;
						else range[1] = bounds.find(at => at > range[1]) ?? rich.text.length;
					}
					rich.replace([], null, range); return;
				}
				if (!editing.composing) {
					editing.rich.remember();
					const range = event.getTargetRanges()[0];
					editing.rich.beforeCaret = range ? editTextSelection(input, range) : editing.rich.selection();
				}
			}
			if (editing.source && (event.inputType === "historyUndo" || event.inputType === "historyRedo")) {
				event.preventDefault();
				this.restoreSourceText(event.inputType === "historyUndo" ? -1 : 1);
				return;
			}
			this.rememberSourceSelection();
			if (event.inputType.startsWith("format")) event.preventDefault();
			if (event.inputType === "insertLineBreak") {
				event.preventDefault();
				document.execCommand("insertParagraph");
			}
		});
		input.addEventListener("blur", (event) => {
			if (this.input !== editing) return;
			editing.rich?.remember();
			const selection = document.getSelection();
			if (selection?.rangeCount && input.contains(selection.anchorNode)) editing.range = selection.getRangeAt(0).cloneRange();
			if (event.relatedTarget?.closest(".edit-object") && this.viewer.contains(event.relatedTarget)) return;
			if (!this.options.textControls?.some(control => control === event.relatedTarget || control.contains(event.relatedTarget))
				&& !this.options.keepTextFocus?.() && !this.options.busy()) this.commitText();
		});
		input.addEventListener("focus", () => {
			if (this.input !== editing) return;
			if (editing.range) {
				const selection = document.getSelection();
				selection.removeAllRanges();
				selection.addRange(editing.range);
				editing.range = null;
			}
		});
		input.addEventListener("keydown", (event) => {
			if (this.input !== editing) return;
			if (event.key === "F3" && !event.ctrlKey && !event.metaKey && !event.altKey) return;
			if ((event.ctrlKey || event.metaKey) && !event.altKey && (["s", "w", "tab"].includes(event.key.toLowerCase())
				|| !event.shiftKey && ["f", "o", "p"].includes(event.key.toLowerCase()))) return;
			event.stopPropagation();
			if (event.isComposing || editing.composing || editing.saving) {
				return;
			}
			if ((event.ctrlKey || event.metaKey) && event.shiftKey && !event.altKey && ["c", "v"].includes(event.key.toLowerCase()) && this.options.onBrushShortcut) {
				event.preventDefault();
				this.options.onBrushShortcut(event.key.toLowerCase() === "c" ? "copy" : "paste");
				return;
			}
			if ((editing.rich || this.options.onTextFormat) && (event.ctrlKey || event.metaKey) && !event.altKey && ["b", "i", "u"].includes(event.key.toLowerCase())) {
				event.preventDefault();
				const key = { b: "bold", i: "italic", u: "underline" }[event.key.toLowerCase()];
				if (this.options.onTextFormat) this.options.onTextFormat(key);
				else editing.rich.apply({ [key]: editing.rich.state()[key] !== true });
			} else if ((editing.source || editing.rich) && (event.ctrlKey || event.metaKey) && !event.altKey && ["z", "y"].includes(event.key.toLowerCase())) {
				event.preventDefault();
				this.textUndo(event.key.toLowerCase() === "y" || event.shiftKey ? 1 : -1);
			} else if (event.key === "Tab" && !event.ctrlKey && !event.metaKey && !event.altKey) {
				event.preventDefault();
				if (editing.item.tableCell && this.options.onTextTab) {
					this.options.onTextTab(editing, event.shiftKey);
					return;
				}
				if (!event.shiftKey) {
					if (editing.rich) editing.rich.replace([{ text: "    ", format: { ...editing.rich.typing } }]);
					else document.execCommand("insertText", false, "    ");
				}
			} else if (event.key === "Escape") {
				event.preventDefault();
				if (performance.now() - (editing.compositionEndedAt || 0) < 60) return;
				if (this.isBrushTool()) {
					this.setTool("");
					return;
				}
				this.closeText();
				this.focus();
			} else if (event.key === "Enter" && (event.ctrlKey || event.metaKey)) {
				event.preventDefault();
				this.commitText();
			}
		});
		input.addEventListener("pointerup", event => {
			if (this.input !== editing || event.button !== 0 || this.tool !== "brush-apply" || editing.composing || editing.saving) return;
			queueMicrotask(() => {
				if (this.input === editing && this.tool === "brush-apply" && !editing.composing && !editing.saving) {
					this.options.onBrushInline?.(editing);
				}
			});
		});
		if (this.tool === "brush-apply") input.classList.add("editing-brush-apply");
		input.addEventListener("copy", event => { if (this.input !== editing) return; this.copyText(event); });
		input.addEventListener("cut", event => { if (this.input !== editing) return; this.copyText(event, true); });
		if (editing.rich) editing.rich.render();
		input.focus({ preventScroll: true });
		if (!item.draft) document.getSelection().selectAllChildren(input);
		if (editing.rich) editing.rich.selection();
		if (source) this.paintSourceSelection();
		this.options.onTextChange();
	}

	textUndo(direction) {
		if (this.input?.rich) this.input.rich.undo(direction);
		else this.restoreSourceText(direction);
	}
	copyText(event, cut = false) {
		const editing = this.input;
		if (!editing || editing.composing || editing.saving) return;
		if (editing.rich) return editing.rich.copy(event, cut);
		if (editing.item.selectionIDs) return;
		const range = editTextSelection(editing.input, editing.range);
		if (!range || range[0] === range[1]) return;
		const [start, end] = range.sort((a, b) => a - b), text = editTextValue(editing.input).slice(start, end);
		const model = richTextModel({ ...editing.item, ...editing.style, text });
		const font = editing.fontData || editing.fontResource;
		const clipboard = { token: randomID(), text, runs: model.runs, scope: this.options.textClipboardScope?.(),
			fonts: new Map(font ? [[editing.item.font, font]] : []), faces: new Map([[editing.item.font, editing.face]]), choices: new Map(),
			paragraphs: text.split("\n").map(() => ({ align: "left" })) };
		if (this.options.setTextClipboard) this.options.setTextClipboard(clipboard);
		else this.richClipboard = clipboard;
		event.preventDefault();
		event.clipboardData.setData("text/plain", text);
		event.clipboardData.setData(RICH_CLIPBOARD, clipboard.token);
		if (cut) document.execCommand("delete");
	}

	fitTextInput(deferShift = false) {
		const editing = this.input;
		if (!editing || editing.source) return;
		const { input, frame, item, rich } = editing;
		const layout = rich?.model.layout || item;
		const autoWidth = Boolean(rich?.model.autoWidth && !layout.wrap);
		const width = item.tableCell
			? Math.max(0, frame.width) * PX_PER_MM
			: Math.max(0, frame.width - (rich ? 0 : layout.leftIndent || 0) - (rich ? 0 : layout.rightIndent || 0)) * PX_PER_MM;
		const minHeight = item.tableCell ? `${Math.max(frame.height, 0) * PX_PER_MM}px` : "0px";
		Object.assign(input.style, { width: autoWidth ? "fit-content" : `${width}px`, minWidth: "4px", minHeight, height: "auto" });
		if (!deferShift && !item.tableCell && rich) {
			let shift = 0;
			if (autoWidth && !rich.initialAutoWidth) {
				const align = richTextUniformAlign(rich.model, rich.text);
				if (align === "center" || align === "right") {
					const liveW = input.offsetWidth / PX_PER_MM;
					if (Number.isFinite(liveW) && liveW > 0 && frame.width > 0) {
						shift = align === "center" ? (frame.width - liveW) / 2 : frame.width - liveW;
					}
				}
			}
			if ((editing.autoShift || 0) !== shift) {
				editing.autoShift = shift;
				const [a, b, c, d, e, f] = frame.matrix;
				input.style.transform = `matrix(${a},${b},${c},${d},${(e + a * shift) * PX_PER_MM},${(f + b * shift) * PX_PER_MM})`;
			}
		}
	}

	setTextError(error) {
		const editing = this.input;
		if (!editing) return;
		const previous = editing.error || "";
		editing.error = error ? String(error.message || error) : "";
		editing.missingGlyphs = error?.missingGlyphs || null;
		if (editing.error) {
			editing.input.setAttribute("data-invalid", "true");
			editing.input.title = editing.error;
		} else {
			editing.input.removeAttribute("data-invalid");
			editing.input.removeAttribute("title");
		}
		if (editing.error || previous) this.options.onTextError?.(editing.error, previous);
	}

	promoteText(rich) {
		const editing = this.input;
		if (!editing || editing.rich || editing.composing || editing.saving) return false;
		const caret = editTextSelection(editing.input, editing.range) || [0, 0];
		const value = editTextValue(editing.input);
		const session = new RichTextSession(this, rich.model, rich.faces, rich.fonts, rich.resources);
		const base = { ...session.typing }, fonts = new Map();
		const current = { value, style: editing.style, face: editing.face, fontData: editing.fontData, fontChoice: editing.fontChoice, caret };
		const values = editing.history ? editing.history.entries.slice(0, editing.history.index + 1) : [{ value: editing.item.text }];
		for (const entry of [...values, current]) {
			const format = { ...base, ...entry.style };
			if (entry.fontData) {
				let key = fonts.get(entry.fontData);
				if (!key) {
					key = `temp-font-${randomID()}`; fonts.set(entry.fontData, key);
					session.imports.set(key, entry.fontData); session.faces.set(key, entry.face);
					document.fonts.add(entry.face);
					if (entry.fontChoice) session.choices.set(key, entry.fontChoice);
				}
				format.font = key;
			}
			const before = session.model.runs;
			session.model.runs = normalizeRuns([{ text: entry.value, format }]);
			session.typing = format;
			session.caret = entry.caret || caret;
			session.record(before);
		}
		if (rich.frame) {
			editing.frame = rich.frame;
			editing.item = { ...editing.item, richReflow: rich.reflow, textFrame: rich.frame };
		}
		editing.rich = session;
		editing.source = false;
		clearTimeout(editing.previewTimer);
		editing.previewTimer = null;
		editing.previewResolve?.();
		editing.previewResolve = null;
		editing.input.style.writingMode = "";
		document.removeEventListener("selectionchange", editing.selectionListener);
		editing.history = null;
		editing.range = null;
		const [a, b, c, d, e, f] = editing.frame.matrix, left = 0;
		editing.input.style.setProperty("--text-matrix-scale", String(Math.min(Math.hypot(a, b), Math.hypot(c, d)) || 1));
		editing.input.style.transform = `matrix(${a},${b},${c},${d},${(e + a * left) * PX_PER_MM},${(f + b * left) * PX_PER_MM})`;
		session.render();
		session.preview();
		this.options.onTextChange();
		return true;
	}

	rememberSourceSelection() {
		const editing = this.input;
		if (editing?.history && !editing.composing) editing.history.entries[editing.history.index].caret = editTextSelection(editing.input);
	}

	recordSourceText() {
		const editing = this.input;
		if (!editing?.history || editing.composing) return;
		const { history, input } = editing, value = editTextValue(input);
		const previous = history.entries[history.index];
		if (previous.value === value && previous.fontData === editing.fontData && previous.style === editing.style && !!previous.reflow === !!editing.reflow) return;
		history.entries.splice(++history.index, Infinity, { value, caret: editTextSelection(input), face: editing.face,
			fontData: editing.fontData, fontChoice: editing.fontChoice, style: editing.style, reflow: editing.reflow });
	}

	restoreSourceText(direction) {
		const editing = this.input, history = editing?.history;
		if (!history || editing.composing || editing.saving) return;
		const index = history.index + direction;
		if (index < 0 || index >= history.entries.length) return;
		history.index = index;
		const entry = history.entries[index], fragment = document.createDocumentFragment(), positions = [];
		if (entry.face) {
			if (![...editing.faces?.values() || []].includes(editing.face)) document.fonts.delete(editing.face);
			document.fonts.add(entry.face);
			Object.assign(editing, { face: entry.face, fontData: entry.fontData, fontChoice: entry.fontChoice, style: entry.style, reflow: entry.reflow });
			editing.input.style.fontFamily = `"${entry.face.family}"`;
			if (Number.isFinite(entry.style?.size || editing.item.size)) editing.input.style.fontSize = `${(entry.style?.size || editing.item.size) * PX_PER_MM * sourceTextScale(editing)}px`;
			editing.input.style.color = entry.style?.color || editing.item.color;
		}
		let position = 0;
		for (const text of entry.value.split("\n")) {
			const paragraph = document.createElement("div");
			const node = document.createTextNode(text);
			paragraph.append(node);
			positions.push({ node, start: position, end: position + text.length });
			if (!text) paragraph.append(document.createElement("br"));
			fragment.append(paragraph);
			position += text.length + 1;
		}
		editing.input.replaceChildren(fragment);
		restoreTextSelection(positions, entry.caret);
		this.options.onTextChange();
		this.previewSourceText(true);
	}

	previewSourceText(immediate = false) {
		const editing = this.input;
		if (!editing?.source || editing.saving || editing.composing) return Promise.resolve();
		clearTimeout(editing.previewTimer);
		editing.previewTimer = null;
		editing.previewResolve?.();
		editing.previewResolve = null;
		const seq = editing.previewSeq = (editing.previewSeq || 0) + 1;
		const run = async () => {
			if (this.input !== editing || editing.rich || editing.saving || editing.composing || editing.previewSeq !== seq) return;
			const value = editTextValue(editing.input), font = editing.fontData;
			const size = editing.style?.size ?? (editing.item.selectionIDs ? null : editing.item.size), color = editing.style?.color ?? null, reflow = !!editing.reflow;
			if (value === "") {
				this.setTextError(null);
				return;
			}
			const current = () => this.input === editing && !editing.rich && !editing.composing && !editing.saving && editing.previewSeq === seq
				&& editing.fontData === font
				&& (editing.style?.size ?? (editing.item.selectionIDs ? null : editing.item.size)) === size
				&& (editing.style?.color ?? null) === color && !!editing.reflow === reflow && editTextValue(editing.input) === value;
			try {
				const source = await this.options.onPreviewText(editing.item, value, font, size, reflow, color);
				if (!current()) return;
				if (source?.recoveredFont) {
					const { face, fontData, fontChoice } = source.recoveredFont;
					if (face) {
						if (![...editing.faces?.values() || []].includes(editing.face) && editing.face !== face) document.fonts.delete(editing.face);
						document.fonts.add(face);
						editing.face = face;
						editing.input.style.fontFamily = `"${face.family}"`;
					}
					editing.fontData = fontData;
					editing.fontChoice = fontChoice;
					if (editing.history && editing.history.index > 0) {
						Object.assign(editing.history.entries[editing.history.index], { face: editing.face, fontData, fontChoice });
					}
					this.options.onTextChange();
				}
				this.setTextError(null);
				this.paintSourceText(source);
			} catch (err) {
				if (!current()) return;
				this.setTextError(err);
			}
		};
		if (immediate) return run();
		return new Promise(resolve => {
			editing.previewResolve = resolve;
			editing.previewTimer = setTimeout(() => {
				editing.previewTimer = null;
				editing.previewResolve = null;
				run().finally(resolve);
			}, 200);
		});
	}

	paintSourceText(source) {
		const editing = this.input, { input, item, face, frame } = editing;
		const caret = editTextSelection(input, editing.range);
		const displayScale = sourceTextScale(editing), unit = PX_PER_MM * displayScale;
		const size = (editing.style?.size || item.size) * unit;
		const context = measureContext();
		context.font = `${source.italic ? "italic" : "normal"} ${source.weight || 400} ${size}px "${face.family}"`;
		let dxSum = 0, dySum = 0;
		for (const run of source.runs) {
			for (let i = 1; i < (run.positions?.length || 0); i++) {
				dxSum += Math.abs(run.positions[i][0] - run.positions[i - 1][0]);
				dySum += Math.abs(run.positions[i][1] - run.positions[i - 1][1]);
			}
		}
		editing.vertical = dySum > dxSum * 1.5;
		Object.assign(input.style, { writingMode: "", fontSize: `${size}px`, lineHeight: `${size}px`, fontWeight: String(source.weight || 400), fontStyle: source.italic ? "italic" : "normal" });
		const fragment = document.createDocumentFragment(), positions = [], glyphPositions = [];
		let line, lineIndex = -1, naturalX = 0, position = 0, glyphIndex = 0;
		let left = Infinity, top = Infinity, right = -Infinity, bottom = -Infinity;
		for (const run of source.runs) {
			const runFace = editing.fontData ? face : editing.faces?.get(run.font) || face;
			const runSize = (editing.style?.size ?? run.size ?? editing.item.size) * unit;
			const weight = (run.weight ?? source.weight) || 400, italic = run.italic ?? source.italic;
			const scale = (run.scale ?? source.scale) || 1, vscale = (run.vscale ?? source.vscale) || 1;
			const rotation = run.rotation ?? source.rotation ?? 0, angle = rotation * Math.PI / 180;
			const cos = Math.cos(angle), sin = Math.sin(angle);
			context.font = `${italic ? "italic" : "normal"} ${weight} ${runSize}px "${runFace.family}"`;
			const metrics = context.measureText("Mg"), baseline = metrics.fontBoundingBoxAscent, lineHeight = baseline + metrics.fontBoundingBoxDescent;
			if (!line || run.line) {
				if (line) position++;
				line = document.createElement("div");
				line.style.height = `${size}px`;
				fragment.append(line);
				lineIndex++;
				naturalX = 0;
			}
			let x = run.x * unit, y = run.y * unit, index = 0;
			if (!run.text) {
				left = Math.min(left, x);
				top = Math.min(top, y - baseline);
				right = Math.max(right, x);
				bottom = Math.max(bottom, y + lineHeight - baseline);
			}
			const chars = [...run.text];
			const runColor = editing.style?.color ?? run.color ?? item.color;
			const runOpacity = String((run.alpha ?? item.alpha ?? 255) / 255);
			const includeBox = (bx, by, adv) => {
				for (const dx of [0, adv * scale]) {
					for (const dy of [-baseline * vscale, (lineHeight - baseline) * vscale]) {
						const px = bx + dx * cos - dy * sin, py = by + dx * sin + dy * cos;
						left = Math.min(left, px);
						top = Math.min(top, py);
						right = Math.max(right, px);
						bottom = Math.max(bottom, py);
					}
				}
			};
			while (index < chars.length) {
				const count = source.glyphCounts?.[glyphIndex] || 1;
				const glyph = source.glyphs?.[glyphIndex];
				x = run.positions[index][0] * unit;
				y = run.positions[index][1] * unit;
				if (!glyph && count === 1) {
					let endIdx = index + 1;
					const firstChar = chars[index];
					let firstAdv = context.measureText(firstChar).width;
					let totalNatural = firstAdv;
					let batchTracking = null;
					let accumError = 0;
					let prevX = x, prevY = y, prevAdv = firstAdv;
					while (endIdx < chars.length) {
						const nextGlyphIdx = glyphIndex + (endIdx - index);
						if ((source.glyphCounts?.[nextGlyphIdx] || 1) !== 1 || source.glyphs?.[nextGlyphIdx]) break;
						const nx = run.positions[endIdx][0] * unit;
						const ny = run.positions[endIdx][1] * unit;
						const ddx = nx - prevX, ddy = ny - prevY;
						const localDx = ddx * cos + ddy * sin;
						const localDy = -ddx * sin + ddy * cos;
						if (Math.abs(localDy) > 0.35) break;
						const expectedStep = prevAdv * scale;
						const extra = (localDx - expectedStep) / (scale || 1);
						if (batchTracking === null) {
							batchTracking = extra;
						} else {
							const diff = extra - batchTracking;
							if (Math.abs(diff) > 0.35 || Math.abs(accumError + diff) > 0.5) break;
							accumError += diff;
						}
						const nextAdv = context.measureText(chars[endIdx]).width;
						totalNatural += nextAdv;
						prevX = nx;
						prevY = ny;
						prevAdv = nextAdv;
						endIdx++;
					}
					const segLen = endIdx - index;
					const segText = segLen === 1 ? firstChar : chars.slice(index, endIdx).join("");
					const tracking = segLen > 1 && batchTracking !== null && Math.abs(batchTracking) > 0.05 ? batchTracking : 0;
					const span = document.createElement("span"), node = document.createTextNode(segText);
					span.append(node);
					Object.assign(span.style, {
						display: "inline-block", verticalAlign: "top", fontFamily: `"${runFace.family}"`, fontSize: `${runSize}px`, lineHeight: `${lineHeight}px`,
						fontWeight: String(weight), fontStyle: italic ? "italic" : "normal", color: runColor,
						opacity: runOpacity, transformOrigin: `left ${baseline}px`,
						letterSpacing: tracking ? `${tracking}px` : "0px",
						marginRight: tracking ? `${-tracking}px` : "",
						transform: `translate(${x - naturalX}px,${y - baseline - lineIndex * size}px) rotate(${rotation}deg) scale(${scale},${vscale})`,
					});
					line.append(span);
					positions.push({ node, start: position, end: position + segText.length });
					position += segText.length;
					const spanAdvance = totalNatural + tracking * Math.max(0, segLen - 1);
					includeBox(x, y, spanAdvance);
					naturalX += spanAdvance;
					index = endIdx;
					glyphIndex += segLen;
					continue;
				}
				const char = chars.slice(index, index + count).join("");
				const span = document.createElement("span"), node = document.createTextNode(char);
				span.append(node);
				if (glyph) {
					span.dataset.glyph = glyph;
					span.dataset.sourceChar = char;
					glyphPositions.push({ span, start: position, end: position + char.length });
				}
				Object.assign(span.style, { display: "inline-block", verticalAlign: "top", fontFamily: `"${runFace.family}"`, fontSize: `${runSize}px`, lineHeight: `${lineHeight}px`,
					fontWeight: String(weight), fontStyle: italic ? "italic" : "normal", color: runColor,
					opacity: runOpacity, transformOrigin: `left ${baseline}px`,
					transform: `translate(${x - naturalX}px,${y - baseline - lineIndex * size}px) rotate(${rotation}deg) scale(${scale},${vscale})` });
				line.append(span);
				positions.push({ node, start: position, end: position + char.length });
				position += char.length;
				const advance = context.measureText(glyph || char).width;
				if (glyph) {
					const naturalAdvance = [...char].reduce((width, value) => width + context.measureText(value).width, 0);
					span.style.width = `${advance}px`;
					span.style.letterSpacing = `${(advance - naturalAdvance) / count}px`;
				}
				includeBox(x, y, advance);
				naturalX += advance;
				index += count;
				glyphIndex += count;
			}
			if (!line.hasChildNodes()) {
				const node = document.createTextNode("");
				line.append(node, document.createElement("br"));
				positions.push({ node, start: position, end: position });
			}
		}
		if (!Number.isFinite(left)) { left = top = 0; right = bottom = size; }
		for (const line of fragment.children) line.style.transform = `translate(${-left}px,${-top}px)`;
		input.replaceChildren(fragment);
		const [a, b, c, d, e, f] = frame.matrix.map((value, index) => index < 4 ? value / displayScale : value);
		Object.assign(input.style, {
			width: `${right - left}px`, minWidth: "0px",
			minHeight: "0px", height: `${bottom - top}px`,
			transform: `matrix(${a},${b},${c},${d},${e * PX_PER_MM + a * left + c * top},${f * PX_PER_MM + b * left + d * top})`,
		});
		restoreTextSelection(positions, caret, editing.range);
		editing.glyphPositions = glyphPositions;
		this.paintSourceSelection();
	}

	paintSourceSelection() {
		const editing = this.input;
		if (!editing?.glyphPositions) return;
		const caret = editTextSelection(editing.input, editing.range), start = caret ? Math.min(...caret) : 0, end = caret ? Math.max(...caret) : 0;
		for (const glyph of editing.glyphPositions) glyph.span.toggleAttribute("data-selected", glyph.start < end && glyph.end > start);
	}

	setTextStyle(values) {
		const editing = this.input;
		if (!editing || !values) return;
		if (editing.rich) { editing.rich.apply(values); return; }
		const { face, fontData, fontChoice, ...rest } = values;
		if (face) {
			if (![...editing.faces?.values() || []].includes(editing.face) && editing.face !== face) document.fonts.delete(editing.face);
			document.fonts.add(face);
			editing.face = face;
			editing.input.style.fontFamily = `"${face.family}"`;
		}
		if ("fontData" in values) editing.fontData = fontData;
		if ("fontChoice" in values) editing.fontChoice = fontChoice;
		const style = { ...editing.style };
		for (const [key, value] of Object.entries(rest)) if (value !== undefined) style[key] = value;
		for (const key of Object.keys(style)) if (!editing.item.selectionIDs && style[key] === editing.item[key]) delete style[key];
		editing.style = Object.keys(style).length ? style : null;
		const item = { ...editing.item, ...editing.style };
		if (Number.isFinite(item.size) && item.size > 0) editing.input.style.fontSize = `${item.size * PX_PER_MM * sourceTextScale(editing)}px`;
		if (item.color) {
			editing.input.style.color = item.color;
			if ("color" in rest) for (const span of editing.input.querySelectorAll("span")) span.style.color = item.color;
		}
		this.recordSourceText();
		this.fitTextInput();
		this.options.onTextChange();
		if ("size" in rest || face || "fontData" in values || editing.item.selectionIDs) this.previewSourceText(true);
	}

	textChanged() {
		const editing = this.input;
		if (!editing) return false;
		if (editing.rich) return Boolean(editing.refreshPending) || (!editing.item.draft || Boolean(editing.rich.text.trim())) && editing.rich.changed;
		const value = editTextValue(editing.input);
		return (!editing.item.draft || Boolean(value.trim()))
			&& (value !== editing.item.text || Boolean(editing.fontData || editing.style || editing.reflow));
	}

	commitText() {
		const editing = this.input;
		if (!editing) return Promise.resolve(true);
		if (editing.commitPromise) return editing.commitPromise;
		if (editing.saving || editing.preparingCommit) return Promise.resolve(false);
		if (editing.composing) {
			if (editing.compositionCommitPromise) return editing.compositionCommitPromise;
			editing.commitAfterComposition = true;
			const clearSeq = this.clearSeq;
			const wait = new Promise(resolve => {
				let settled = false;
				let finished = false;
				const settle = result => {
					if (settled) return;
					settled = true;
					clearTimeout(timer);
					if (editing.compositionWaitFinish === finish) editing.compositionWaitFinish = null;
					if (editing.compositionCancel === cancel) editing.compositionCancel = null;
					if (editing.compositionClearTimer === clearTimer) editing.compositionClearTimer = null;
					if (editing.compositionCommitPromise === wait) editing.compositionCommitPromise = null;
					resolve(result);
				};
				const clearTimer = () => clearTimeout(timer);
				const cancel = () => {
					editing.pendingSelectTarget = null;
					settle(true);
				};
				const finish = (synced = false) => {
					if (settled || finished) return;
					finished = true;
					clearTimeout(timer);
					if (editing.compositionWaitFinish === finish) editing.compositionWaitFinish = null;
					if (editing.compositionCancel === cancel) editing.compositionCancel = null;
					if (editing.compositionClearTimer === clearTimer) editing.compositionClearTimer = null;
					editing.composing = false;
					if (this.input !== editing) {
						settle(true);
						return;
					}
					if (!synced) {
						editing.rich?.readInput();
						this.recordSourceText();
						this.options.onTextChange();
					}
					if (editing.compositionCommitPromise === wait) editing.compositionCommitPromise = null;
					Promise.resolve(this.commitText()).then(result => settle(Boolean(result)), () => settle(false));
				};
				editing.compositionWaitFinish = finish;
				editing.compositionCancel = cancel;
				editing.compositionClearTimer = clearTimer;
				const timer = setTimeout(() => finish(false), 300);
			});
			editing.compositionCommitPromise = wait;
			wait.then(saved => {
				const pending = editing.pendingSelectTarget;
				editing.pendingSelectTarget = null;
				if (saved && pending && this.clearSeq === clearSeq) this.selectAfterText(pending.target, pending.index, pending.point);
			});
			return wait;
		}
		editing.commitAfterComposition = false;
		const promise = (async () => {
			const preparation = this.options.prepareTextCommit?.();
			if (preparation) {
				editing.preparingCommit = true;
				try { await preparation; }
				finally { editing.preparingCommit = false; }
				if (this.input !== editing) return !this.input;
			}
			const value = editTextValue(editing.input);
			if (!this.textChanged()) {
				this.closeText();
				return true;
			}
			editing.saving = true;
			editing.input.contentEditable = "false";
			let saved = false;
			try {
				saved = value === "" && !editing.item.draft && !editing.item.tableCell && (!editing.item.selectionIDs || editing.item.paragraphIDs)
					? await this.options.onDelete(editing.item.paragraphIDs ? { ...editing.item, id: editing.item.paragraphIDs, items: editing.item.items } : editing.item)
					: editing.rich ? await this.options.onCommitRichText(editing.item, editing.rich.model, editing.rich.fonts)
					: await this.options.onCommitText(editing.style ? { ...editing.item, ...editing.style } : editing.item, value, editing.fontData, editing.style?.color ?? null, !!editing.reflow);
			} catch (error) {
				if (this.input === editing) this.setTextError(error);
			}
			if (this.input !== editing) {
				return Boolean(saved);
			}
			if (saved) {
				this.closeText();
			} else {
				editing.saving = false;
				const keepHidden = target => {
					if (!target || target.tableCell) return;
					if (!target.artwork?.isConnected && target.surface?.isConnected && target.id) {
						const selector = target.parent ? `[data-ofd-child="${CSS.escape(target.id)}"]` : `[data-ofd-object="${CSS.escape(target.id)}"]`;
						target.artwork = target.surface.querySelector(selector) || target.artwork;
					}
					target.artwork?.classList.add("edit-text-source");
					target.node?.classList.add("edit-text-source");
				};
				keepHidden(editing.item);
				for (const member of editing.hiddenMembers || []) keepHidden(member);
				editing.input.contentEditable = "true";
				editing.input.focus({ preventScroll: true });
				this.options.onTextChange();
			}
			return Boolean(saved);
		})().finally(() => {
			if (editing.commitPromise === promise) editing.commitPromise = null;
		});
		editing.commitPromise = promise;
		return promise;
	}

	closeText(silent = false) {
		const editing = this.input;
		this.setTextError(null);
		this.input = null;
		if (editing) {
			editing.compositionCancel?.();
			clearTimeout(editing.previewTimer);
			editing.previewTimer = null;
			editing.previewResolve?.();
			editing.previewResolve = null;
			if (editing.selectionListener) document.removeEventListener("selectionchange", editing.selectionListener);
			editing.rich?.destroy();
			editing.input.remove();
			if (editing.item.tableCell) {
				editing.item.tableCell.item.node?.classList.remove("edit-table-editing");
				const currentTable = this.pageItem(editing.item.tableCell.item.index, editing.item.tableCell.item.id);
				currentTable?.node?.classList.remove("edit-table-editing");
			}
			const clearSource = node => {
				if (!node) return;
				node.classList.remove("edit-text-source");
				if (!node.classList.length) node.removeAttribute("class");
			};
			clearSource(editing.item.artwork);
			clearSource(editing.item.node);
			for (const member of editing.hiddenMembers || []) {
				clearSource(member.artwork);
				clearSource(member.node);
			}
			if (editing.item.surface?.isConnected) {
				for (const node of editing.item.surface.querySelectorAll(".edit-text-source")) clearSource(node);
			}
			for (const face of editing.faces?.values() || []) document.fonts.delete(face);
			document.fonts.delete(editing.face);
			if (!silent) {
				if (editing.item.paragraphIDs && editing.item.sourceItem) {
					const sourceItem = editing.item.sourceItem;
					const alive = sourceItem.node && this.nodes.get(sourceItem.node) === sourceItem
						|| this.pageItem(sourceItem.index, sourceItem.id) === sourceItem;
					if (alive) {
						if (this.selected === editing.item) this.select(sourceItem);
						else this.place(sourceItem);
					} else if (this.selected === editing.item) {
						this.select(null);
					}
				} else if (editing.item.selectionIDs && this.selected === editing.item) this.setSelection(editing.item.items);
				if (editing.item.draft && this.selected === editing.item) this.select(null);
			}
			this.syncItemDOM(editing.item);
			this.syncActiveEditShells();
			if (!silent) this.options.onTextChange();
		}
	}

	startCrop(item, pagePreview) {
		this.cancel();
		this.closeCrop();
		this.setTool("");
		const bounds = item.imageBounds;
		const minW = Math.min(1, Math.max(0, bounds.width));
		const minH = Math.min(1, Math.max(0, bounds.height));
		const x = Math.max(bounds.x, Math.min(item.x, bounds.x + Math.max(0, bounds.width - minW)));
		const y = Math.max(bounds.y, Math.min(item.y, bounds.y + Math.max(0, bounds.height - minH)));
		const box = { x, y, width: Math.max(minW, Math.min(item.x + item.width, bounds.x + bounds.width) - x),
			height: Math.max(minH, Math.min(item.y + item.height, bounds.y + bounds.height) - y) };
		const original = item.surface.querySelector(".ofd-svg");
		original.replaceWith(pagePreview.svg);
		const { preview, node: mask } = this.createPreview(item.surface, item.page, "path", { fill: true, fillColor: "rgba(255,255,255,0.72)" });
		mask.setAttribute("fill-rule", "evenodd");
		const node = document.createElement("div");
		node.className = "edit-layer edit-crop";
		for (const corner of ["nw", "n", "ne", "e", "se", "s", "sw", "w"]) node.append(this.acquireHandle(corner));
		item.surface.append(node);
		item.surface.classList.add("cropping");
		this.crop = { item, box, initialBox: { ...box }, node, mask, preview, original, pagePreview };
		this.syncActiveEditShells();
		this.paintCrop();
		this.focus();
	}

	paintCrop() {
		const { item, box, node, mask } = this.crop;
		const rectangle = b => `M${b.x} ${b.y}h${b.width}v${b.height}h${-b.width}Z`;
		mask.setAttribute("d", rectangle(item.imageBounds) + rectangle(box));
		Object.assign(node.style, { left: `${box.x * PX_PER_MM}px`, top: `${box.y * PX_PER_MM}px`, width: `${box.width * PX_PER_MM}px`, height: `${box.height * PX_PER_MM}px` });
		this.options.onCropChange();
	}

	cropChanged() {
		return Boolean(this.crop && ["x", "y", "width", "height"].some(key => this.crop.box[key] !== this.crop.initialBox[key]));
	}

	commitCrop() {
		if (this.cropCommit) return this.cropCommit;
		const crop = this.crop;
		if (!crop) return Promise.resolve(true);
		if (this.options.busy()) return Promise.resolve(false);
		if (!this.cropChanged()) {
			this.closeCrop();
			return Promise.resolve(true);
		}
		crop.committing = true;
		const promise = Promise.resolve().then(() => this.options.onCrop(crop.item, crop.box)).then(saved => {
			if (saved) {
				if (this.crop === crop) this.closeCrop(true);
			} else if (this.crop === crop) {
				crop.committing = false;
			}
			return Boolean(saved);
		}, error => {
			if (this.crop === crop) crop.committing = false;
			throw error;
		}).finally(() => {
			if (this.cropCommit === promise) this.cropCommit = null;
		});
		this.cropCommit = promise;
		return promise;
	}

	closeCrop(keepPreview = false) {
		if (!this.crop) return;
		if (this.drag?.crop) this.cancel();
		const crop = this.crop;
		this.crop = null;
		this.releaseHandlesIn(crop.node);
		crop.node.remove();
		crop.preview.remove();
		const committed = Boolean(keepPreview && crop.committing);
		if (!committed) crop.pagePreview.svg.replaceWith(crop.original);
		if (!keepPreview || committed) {
			crop.pagePreview.urls.forEach(url => URL.revokeObjectURL(url));
			crop.original = null;
			crop.pagePreview = null;
		}
		crop.item.surface.classList.remove("cropping");
		this.syncActiveEditShells();
		this.options.onCropChange();
	}
}

export function fontFaceStyle(data) {
	const style = { weight: "400", style: "normal" };
	const bytes = ArrayBuffer.isView(data) ? new DataView(data.buffer, data.byteOffset, data.byteLength) : new DataView(data);
	if (bytes.byteLength < 12) return style;
	const count = bytes.getUint16(4);
	for (let i = 0; i < count && 12 + (i + 1) * 16 <= bytes.byteLength; i++) {
		const record = 12 + i * 16;
		if (bytes.getUint32(record) !== 0x68656164) continue;
		const offset = bytes.getUint32(record + 8), length = bytes.getUint32(record + 12);
		if (length < 46 || offset + length > bytes.byteLength) return style;
		const flags = bytes.getUint16(offset + 44);
		return { weight: flags & 1 ? "700" : "400", style: flags & 2 ? "italic" : "normal" };
	}
	return style;
}

export function richTextModel(item) {
	return { runs: [{ text: item.text || "", format: { font: item.font || "", size: item.size, color: item.color || "#000000",
		bold: Boolean(item.bold), italic: Boolean(item.italic), underline: Boolean(item.underline), strikeout: Boolean(item.strikeout),
		shadow: Boolean(item.shadow), background: item.background || "" } }],
		layout: { wrap: Boolean(item.wrap), align: item.align || "left", lineHeight: item.paragraphHeight || 0,
			letterSpacing: item.letterSpacing || 0, wordSpacing: item.wordSpacing || 0, leftIndent: item.leftIndent || 0, rightIndent: item.rightIndent || 0,
			firstLineIndent: item.firstLineIndent || 0, autoBidi: true, autoSpace: Boolean(item.autoSpace), compressPunct: Boolean(item.compressPunct), syntheticBoldAdvance: Boolean(item.syntheticBoldAdvance) } };
}

export function richTextAlignment(model, start = 0, end = model.runs.reduce((n, run) => n + run.text.length, 0)) {
	const text = model.runs.map(run => run.text).join("");
	const [first, last] = paragraphRange(text, start, end);
	const align = model.paragraphs?.[first]?.align || model.layout.align || "left";
	for (let i = first + 1; i <= last; i++) if ((model.paragraphs?.[i]?.align || model.layout.align || "left") !== align) return "";
	return align;
}

export function richTextLayout(model, start = 0, end = model.runs.reduce((n, run) => n + run.text.length, 0)) {
	const [first, last] = paragraphRange(model.runs.map(run => run.text).join(""), start, end);
	const value = { ...model.layout, ...model.paragraphs?.[first] };
	for (const key of ["lineHeight", "letterSpacing", "leftIndent", "rightIndent", "firstLineIndent"]) {
		value[key] ??= 0;
		for (let i = first + 1; i <= last; i++) if ((model.paragraphs?.[i]?.[key] ?? model.layout[key] ?? 0) !== value[key]) value[key] = undefined;
	}
	value.align = richTextAlignment(model, start, end);
	return value;
}

export function editTextValue(input) {
	let text = "", previous;
	for (const node of input.childNodes) {
		if (node.nodeName === "BR" && node.dataset.textWrap) continue;
		const block = node.nodeName === "DIV" || node.nodeName === "P";
		if (previous && (block || previous.nodeName === "DIV" || previous.nodeName === "P") && previous.nodeName !== "BR") text += "\n";
		text += node.nodeType === 3 ? node.textContent : node.nodeName === "BR" ? (node.nextSibling ? "\n" : "") : editTextValue(node);
		previous = node;
	}
	return text;
}

export function pagePoint(x, y, rect, page, rotation) {
	const u = (x - rect.left) / rect.width;
	const v = (y - rect.top) / rect.height;
	const points = [[u, v], [v, 1 - u], [1 - u, 1 - v], [1 - v, u]];
	const point = points[rotation / 90];
	return { x: point[0] * page.width, y: point[1] * page.height };
}

export function objectTransform(box, dx, dy, corner = "") {
	if (!corner) {
		return { x: dx, y: dy, scale: 1 };
	}
	if (!(box.width > 1e-6 && box.height > 1e-6)) {
		return { x: 0, y: 0, scale: 1 };
	}
	const left = corner.includes("w");
	const top = corner.includes("n");
	const x = left ? -dx : dx;
	const y = top ? -dy : dy;
	const minimum = Math.min(1, 1 / Math.min(box.width, box.height));
	const scale = Math.max(minimum, 1 + (x * box.width + y * box.height) / (box.width ** 2 + box.height ** 2));
	return { x: left ? box.width * (1 - scale) : 0, y: top ? box.height * (1 - scale) : 0, scale };
}

export function frameTransform(item, dx, dy, corner = "") {
	if (!corner) return { x: dx, y: dy, scale: 1 };
	if (!(item.width > 1e-6 && item.height > 1e-6)) return { x: 0, y: 0, scale: 1 };
	const { box, matrix } = item.frame || { box: { x: 0, y: 0, width: item.table.width, height: item.table.height }, matrix: item.table.matrix };
	const [a, b, c, d, e, f] = matrix;
	const lx = corner.includes("w") ? box.x : box.x + box.width;
	const ly = corner.includes("n") ? box.y : box.y + box.height;
	const fx = corner.includes("w") ? box.x + box.width : box.x;
	const fy = corner.includes("n") ? box.y + box.height : box.y;
	const fixedX = a * fx + c * fy + e, fixedY = b * fx + d * fy + f;
	const vx = a * lx + c * ly + e - fixedX, vy = b * lx + d * ly + f - fixedY;
	const lenSq = vx * vx + vy * vy;
	if (!(lenSq > 1e-12)) return { x: 0, y: 0, scale: 1 };
	const minimum = Math.min(1, 1 / Math.min(item.width, item.height));
	const scale = Math.max(minimum, 1 + (dx * vx + dy * vy) / lenSq);
	return { x: (fixedX - item.x) * (1 - scale), y: (fixedY - item.y) * (1 - scale), scale };
}

export function textTransform(box, dx, dy, corner) {
	if (corner !== "n" && corner !== "s") return objectTransform(box, dx, dy, corner);
	if (!(box.height > 1e-6)) return { x: 0, y: 0, scale: 1 };
	const top = corner === "n";
	const scale = Math.max(Math.min(1, 1 / box.height), 1 + (top ? -dy : dy) / box.height);
	return { x: box.width * (1 - scale) / 2,
		y: top ? box.height * (1 - scale) : 0, scale };
}

export const FRAMED_SHAPES = new Set([
	"rectangle", "rounded-rectangle", "ellipse", "triangle", "diamond", "hexagon",
	"star", "callout", "check", "cross", "checkbox", "crossbox",
]);

export const OPEN_SHAPES = new Set(["line", "arrow", "double-arrow", "check", "cross", "checkbox", "crossbox"]);

export function lineShape(shape) {
	return shape === "line" || shape === "arrow" || shape === "double-arrow";
}

export function framedShape(shape) {
	return FRAMED_SHAPES.has(shape);
}

export function openShape(shape) {
	return OPEN_SHAPES.has(shape);
}

export function selectionBounds(items) {
	let x = Infinity, y = Infinity, right = -Infinity, bottom = -Infinity;
	for (const item of items) {
		x = Math.min(x, item.x); y = Math.min(y, item.y);
		right = Math.max(right, item.x + item.width); bottom = Math.max(bottom, item.y + item.height);
	}
	return { x, y, width: right - x, height: bottom - y };
}

export function constrainedPoint(from, to, shape, shift) {
	let dx = to.x - from.x, dy = to.y - from.y;
	if (shift && lineShape(shape)) {
		const directions = [[1, 0], [1, 1], [0, 1], [-1, 1], [-1, 0], [-1, -1], [0, -1], [1, -1]];
		const [x, y] = directions[(Math.round(Math.atan2(dy, dx) / (Math.PI / 4)) + 8) % 8];
		const length = (dx * x + dy * y) / (x * x + y * y);
		dx = x * length;
		dy = y * length;
	} else if (shift) {
		const size = Math.max(Math.abs(dx), Math.abs(dy));
		dx = (dx < 0 ? -1 : 1) * size;
		dy = (dy < 0 ? -1 : 1) * size;
	}
	return { x: from.x + dx, y: from.y + dy };
}

export function reshapeBox(item, dx, dy, handle, shift) {
	const box = item.geometry;
	if (!dx && !dy && !shift) return { ...box };
	if (lineShape(item.shape)) {
		const start = { x: box.x, y: box.y }, end = { x: box.x + box.width, y: box.y + box.height };
		const fixed = handle === "start" ? end : start, moving = handle === "start" ? start : end;
		const point = constrainedPoint(fixed, { x: moving.x + dx, y: moving.y + dy }, "line", shift);
		const from = handle === "start" ? point : fixed, to = handle === "start" ? fixed : point;
		return from.x === to.x && from.y === to.y ? null
			: { x: from.x, y: from.y, width: to.x - from.x, height: to.y - from.y };
	}
	if (shift && handle.length === 2) {
		const change = objectTransform(box, dx, dy, handle);
		return { x: box.x + change.x, y: box.y + change.y, width: box.width * change.scale, height: box.height * change.scale };
	}
	let x = box.x, y = box.y, right = x + box.width, bottom = y + box.height;
	const minWidth = Math.min(1, box.width), minHeight = Math.min(1, box.height);
	if (handle.includes("w")) x = Math.min(x + dx, right - minWidth);
	if (handle.includes("e")) right = Math.max(right + dx, x + minWidth);
	if (handle.includes("n")) y = Math.min(y + dy, bottom - minHeight);
	if (handle.includes("s")) bottom = Math.max(bottom + dy, y + minHeight);
	return { x, y, width: right - x, height: bottom - y };
}

export function reshapeFrame(frame, dx, dy, handle, shift) {
	const [a, b, c, d] = frame.matrix, determinant = a * d - b * c;
	return reshapeBox({ geometry: frame.box }, (d * dx - c * dy) / determinant, (a * dy - b * dx) / determinant, handle, shift);
}

export function canEditObject(item, capability) {
	if (!item) return false;
	const objects = item.selectionIDs || item.paragraphIDs ? [item] : item.items || [item];
	return objects.every(object => Boolean(object.capabilities?.[capability] || capability === "move" && object.capabilities?.transform));
}

export function missingGlyphMessage(diagnostic, action = "请更换字体") {
	if (!diagnostic) return "";
	const characters = Array.from(diagnostic.characters);
	const sample = characters.slice(0, 8).map(char => /[\p{C}\p{Z}\p{M}]/u.test(char)
		? `U+${char.codePointAt(0).toString(16).toUpperCase().padStart(4, "0")}` : char).join("、");
	return `字体缺字（${sample}${characters.length > 8 ? `等${characters.length}字` : ""}），${action}`;
}

export function objectEditReason(item) {
	const labels = { fontUnavailable: "字体不可用", unsupportedColor: "暂不支持此颜色", unsupportedStyle: "暂不支持此样式",
		unsupportedContainer: "暂不支持此对象结构", invalidObject: "对象数据异常" };
	const reasons = (item?.items || (item ? [item] : [])).map(object => {
		const reason = object.capabilities?.reason || "";
		if (!reason) return "";
		const message = labels[object.capabilities.reasonCode] || "暂不支持此对象特性";
		const available = object.capabilities.transform ? object.capabilities.paint ? "仍可移动、改色" : "仍可移动"
			: object.capabilities.replaceImage ? "仍可替换图片" : object.capabilities.copy && object.capabilities.delete ? "仍可复制、删除"
			: object.capabilities.delete ? "仍可删除" : "暂不可编辑";
		return object.capabilities.missingGlyphs ? missingGlyphMessage(object.capabilities.missingGlyphs, available) : `${message}，${available}`;
	});
	return [...new Set(reasons.filter(Boolean))].join(" · ");
}

export function selectedText(item) {
	if (item?.selectionIDs || item?.paragraphIDs) return item;
	if (!item?.items) return item?.type === "TextObject" ? item : null;
	if (!item.items.every(member => member.type === "TextObject")) return null;
	const text = { ...item, type: "TextObject" };
	const formats = item.items.flatMap(member => member.richText ? member.richText.runs.map(run => run.format) : [{ ...member, ...richTextModel(member).runs[0].format }]);
	for (const key of ["font", "fontName", "size", "color", "bold", "italic", "underline", "strikeout", "shadow", "background"]) {
		const value = formats[0][key];
		text[key] = formats.every(format => format[key] === value) ? value : undefined;
	}
	const layouts = item.items.map(member => member.richText ? { ...richTextLayout(member.richText), wrap: Boolean(member.richText.layout.wrap) } : {
		align: member.align || "left", wrap: Boolean(member.wrap), lineHeight: member.paragraphHeight || 0,
		letterSpacing: member.letterSpacing || 0, leftIndent: member.leftIndent || 0, rightIndent: member.rightIndent || 0, firstLineIndent: member.firstLineIndent || 0,
	});
	for (const key of ["align", "wrap", "lineHeight", "letterSpacing", "leftIndent", "rightIndent", "firstLineIndent"]) {
		const values = layouts.map(layout => layout[key]);
		text[key === "lineHeight" ? "paragraphHeight" : key] = values.every(value => value === values[0]) ? values[0] : undefined;
	}
	return text;
}

function sourceTextScale(editing) {
	if (!editing.source) return 1;
	const [a, b, c, d] = editing.frame.matrix;
	return Math.max(Math.hypot(a, b), Math.hypot(c, d)) || 1;
}

function textFrameBox(item) {
	return { x: 0, y: 0, width: item.paragraphWidth ?? item.textFrame.width, height: item.textFrame.height };
}

function graphemeRange(text, start, end) {
	const boundaries = [0, ...Array.from(graphemes.segment(text), segment => segment.index + segment.segment.length)];
	const from = boundaries.findLast(offset => offset <= start) ?? 0;
	return start === end ? [from, from] : [from, boundaries.find(offset => offset >= end) ?? text.length];
}

function paragraphRange(text, start, end) {
	const first = text.slice(0, start).split("\n").length - 1;
	return [first, end > start ? text.slice(0, end - 1).split("\n").length - 1 : first];
}

function replaceParagraphs(model, text, start, end, inserted, paragraphs) {
	if (!model.paragraphs?.length && !paragraphs?.length) return;
	const first = text.slice(0, start).split("\n").length - 1, last = text.slice(0, end).split("\n").length - 1;
	const current = model.paragraphs?.length ? model.paragraphs : text.split("\n").map(() => ({ align: "" }));
	model.paragraphs = [...current.slice(0, first),
		...inserted.split("\n").map((_, i) => ({ ...(paragraphs?.[i] || current[first]) })), ...current.slice(last + 1)];
}

function measureContext() {
	return textMeasureContext ||= document.createElement("canvas").getContext("2d");
}

export function orientedCursor(corner, matrix, rotation) {
	const [a, b, c, d] = matrix;
	const lx = corner.includes("e") ? 1 : corner.includes("w") ? -1 : 0;
	const ly = corner.includes("s") ? 1 : corner.includes("n") ? -1 : 0;
	const vx = a * lx + c * ly, vy = b * lx + d * ly;
	const angle = Math.atan2(vy, vx) * 180 / Math.PI + rotation;
	return ["ew-resize", "nwse-resize", "ns-resize", "nesw-resize"][(Math.round(angle / 45) % 4 + 4) % 4];
}

function collectTextPositions(input) {
	const positions = [];
	let offset = 0;
	for (const [index, paragraph] of [...input.children].entries()) {
		if (index) offset++;
		const walker = document.createTreeWalker(paragraph, NodeFilter.SHOW_TEXT);
		let node;
		while ((node = walker.nextNode())) {
			positions.push({ node, start: offset, end: offset + node.textContent.length });
			offset += node.textContent.length;
		}
	}
	return positions;
}

function isJustifyWordPart(ch) {
	return /^[0-9A-Za-z._\-%'+]$/.test(ch);
}

function isJustifyNoBreakBefore(ch) {
	return /^[，。、；：！？）》】」』”’,.!?;:)\]}]/.test(ch);
}

function isJustifyNoBreakAfter(ch) {
	return /^[（《【「『“‘(\[{]/.test(ch);
}

function isEastAsianAutoSpaceCJKChar(ch) {
	const cp = ch?.codePointAt(0) || 0;
	return (cp >= 0x4E00 && cp <= 0x9FFF) || (cp >= 0x3400 && cp <= 0x4DBF) || (cp >= 0xF900 && cp <= 0xFAFF)
		|| (cp >= 0x3040 && cp <= 0x30FF) || (cp >= 0xAC00 && cp <= 0xD7AF) || (cp >= 0x20000 && cp <= 0x2FA1F);
}

function isEastAsianAutoSpaceLatinOrDigitChar(ch) {
	const cp = ch?.codePointAt(0) || 0;
	return (cp >= 0x30 && cp <= 0x39) || (cp >= 0x41 && cp <= 0x5A) || (cp >= 0x61 && cp <= 0x7A)
		|| (cp >= 0x00C0 && cp <= 0x024F && /\p{L}/u.test(ch));
}

function isEastAsianAutoSpacePairChar(prev, next) {
	return (isEastAsianAutoSpaceCJKChar(prev) && isEastAsianAutoSpaceLatinOrDigitChar(next))
		|| (isEastAsianAutoSpaceLatinOrDigitChar(prev) && isEastAsianAutoSpaceCJKChar(next));
}

function isFullWidthOpenPunctChar(ch) {
	return /^[（《【「『“‘〔〈｛［〖〘〚〝]$/.test(ch);
}

function isFullWidthCloseOrStopPunctChar(ch) {
	return /^[，。、；：！？）》】」』”’〕〉｝］．〖〙〛〞]$/.test(ch);
}

function isEastAsianPunctPairChar(prev, next) {
	const pClose = isFullWidthCloseOrStopPunctChar(prev), pOpen = isFullWidthOpenPunctChar(prev);
	const nClose = isFullWidthCloseOrStopPunctChar(next), nOpen = isFullWidthOpenPunctChar(next);
	return (pClose && (nClose || nOpen)) || (pOpen && nOpen);
}

function eastAsianLineCompressCap(parts, steps, start, end, stepBase = 0) {
	let total = 0;
	for (let k = start; k < end; k++) {
		const ch = parts[k].text, sz = parts[k].size;
		if (!(sz > 0)) continue;
		if (isFullWidthCloseOrStopPunctChar(ch)) {
			if (k + 1 < end && isEastAsianPunctPairChar(ch, parts[k + 1].text)) continue;
			const cap = Math.min(sz * 0.28, Math.max(0, steps[k - stepBase] - sz * 0.55));
			if (cap > 0.01) total += cap;
		} else if (isFullWidthOpenPunctChar(ch) && k > start) {
			if (isEastAsianPunctPairChar(parts[k - 1].text, ch)) continue;
			const cap = Math.min(sz * 0.28, Math.max(0, steps[k - 1 - stepBase] - sz * 0.35));
			if (cap > 0.01) total += cap;
		}
	}
	return total;
}

function compressEastAsianMeasuredLine(parts, steps, start, end, overflow, stepBase = 0) {
	if (!(overflow > 0)) return true;
	const total = eastAsianLineCompressCap(parts, steps, start, end, stepBase);
	if (total < overflow) return false;
	const ratio = overflow / total;
	for (let k = start; k < end; k++) {
		const ch = parts[k].text, sz = parts[k].size;
		if (!(sz > 0)) continue;
		if (isFullWidthCloseOrStopPunctChar(ch)) {
			if (k + 1 < end && isEastAsianPunctPairChar(ch, parts[k + 1].text)) continue;
			const cap = Math.min(sz * 0.28, Math.max(0, steps[k - stepBase] - sz * 0.55));
			if (cap > 0.01) steps[k - stepBase] -= cap * ratio;
		} else if (isFullWidthOpenPunctChar(ch) && k > start) {
			if (isEastAsianPunctPairChar(parts[k - 1].text, ch)) continue;
			const cap = Math.min(sz * 0.28, Math.max(0, steps[k - 1 - stepBase] - sz * 0.35));
			if (cap > 0.01) steps[k - 1 - stepBase] -= cap * ratio;
		}
	}
	return true;
}

let distributeMeasureHost = null;
let distributeMeasureCanvasCtx = null;
const distributeGlyphWidthCache = new Map();
let distributeGlyphFontGeneration = 0;
let distributeGlyphFontsSize = typeof document !== "undefined" ? (document.fonts?.size ?? 0) : 0;

export function clearDistributeGlyphWidthCache() {
	distributeGlyphFontGeneration++;
	distributeGlyphFontsSize = typeof document !== "undefined" ? (document.fonts?.size ?? 0) : 0;
	distributeGlyphWidthCache.clear();
}

if (typeof document !== "undefined") {
	document.fonts?.addEventListener?.("loadingdone", clearDistributeGlyphWidthCache);
}

function getDistributeCanvasCtx() {
	if (distributeMeasureCanvasCtx) return distributeMeasureCanvasCtx;
	try {
		if (typeof OffscreenCanvas === "function") {
			distributeMeasureCanvasCtx = new OffscreenCanvas(1, 1).getContext("2d");
		}
	} catch {}
	if (!distributeMeasureCanvasCtx) {
		distributeMeasureCanvasCtx = document.createElement("canvas").getContext("2d");
	}
	return distributeMeasureCanvasCtx;
}

function buildCanvasFontString(computed) {
	const style = computed.fontStyle || "normal";
	const variant = computed.fontVariant === "small-caps" || computed.fontVariantCaps === "small-caps" ? "small-caps" : "normal";
	const weight = computed.fontWeight || "400";
	const size = computed.fontSize || "16px";
	const family = computed.fontFamily || "sans-serif";
	return `${style} ${variant} ${weight} ${size} ${family}`;
}

function measureCanvasTokenWidth(ctx, fontKey, text) {
	if (!ctx || !text) return 0;
	const fontsSize = typeof document !== "undefined" ? (document.fonts?.size ?? 0) : 0;
	if (fontsSize !== distributeGlyphFontsSize) {
		distributeGlyphFontGeneration++;
		distributeGlyphFontsSize = fontsSize;
		distributeGlyphWidthCache.clear();
	}
	const cacheKey = `${distributeGlyphFontGeneration}\0${fontKey}\0${text}`;
	const cached = distributeGlyphWidthCache.get(cacheKey);
	if (cached !== undefined) return cached;
	if (ctx.font !== fontKey) ctx.font = fontKey;
	const width = ctx.measureText(text).width;
	if (distributeGlyphWidthCache.size >= 8192) distributeGlyphWidthCache.clear();
	distributeGlyphWidthCache.set(cacheKey, width);
	return width;
}

function measureEastAsianParagraph(copy, range, spacing, wordSpacing, mode, wrap, autoSpace, compressPunct, syntheticBoldAdvance, firstIndent) {
	const copyRect = copy.getBoundingClientRect();
	if (!(copyRect.width > 0)) return undefined;
	const style = getComputedStyle(copy);
	if (style.direction === "rtl") return null;
	const ctx = getDistributeCanvasCtx();
	const parts = [];
	for (const span of copy.children) {
		const node = span.firstChild;
		if (node?.nodeType !== 3) continue;
		const spanStyle = getComputedStyle(span);
		const sz = parseFloat(span.style.fontSize) || parseFloat(spanStyle.fontSize) || 0;
		const css = span.style.cssText;
		const synBold = span.dataset.synBold === "true";
		const fontKey = buildCanvasFontString(spanStyle);
		const stretch = spanStyle.fontStretch || "normal";
		const useCanvas = Boolean(ctx && (stretch === "normal" || stretch === "100%"));
		if (!useCanvas) {
			copy.style.whiteSpace = "pre";
			copy.style.letterSpacing = "0px";
			copy.style.wordSpacing = "0px";
			copy.style.textIndent = "0px";
		}
		for (const part of graphemes.segment(node.textContent)) {
			let adv;
			if (useCanvas) {
				adv = measureCanvasTokenWidth(ctx, fontKey, part.segment);
			} else {
				range.setStart(node, part.index);
				range.setEnd(node, part.index + part.segment.length);
				adv = range.getBoundingClientRect().width;
			}
			parts.push({ text: part.segment, adv, size: sz, style: css, synBold });
		}
	}
	if (!parts.length) return null;
	const n = parts.length;
	const baseWork = parts.map(p => {
		let w = Math.max(0, p.adv + (p.text === " " ? wordSpacing : 0)) + spacing;
		if (syntheticBoldAdvance && p.synBold && p.adv > 0 && !/^\s$/.test(p.text) && !/^\p{Mn}+$/u.test(p.text)) w += p.size * 0.032;
		return w;
	});
	const work = baseWork.slice();
	for (let i = 0; i + 1 < n; i++) {
		const cur = parts[i].text, next = parts[i + 1].text;
		if (autoSpace && isEastAsianAutoSpacePairChar(cur, next)) {
			const sz = Math.max(parts[i].size, parts[i + 1].size);
			if (sz > 0) work[i] += sz * 0.25;
		} else if (compressPunct && isEastAsianPunctPairChar(cur, next)) {
			const sz = Math.min(parts[i].size, parts[i + 1].size);
			if (sz > 0) work[i] = Math.max(sz * 0.35, work[i] - sz * 0.50);
		}
	}
	const breaks = new Array(n + 1).fill(true);
	for (let i = 0; i + 1 < n; i++) {
		const cur = parts[i].text, next = parts[i + 1].text;
		if ((isJustifyWordPart(cur) && isJustifyWordPart(next)) || isJustifyNoBreakAfter(cur) || isJustifyNoBreakBefore(next)) {
			breaks[i + 1] = false;
		}
	}
	const sums = new Array(n + 1).fill(0);
	for (let i = 0; i < n; i++) sums[i + 1] = sums[i] + work[i];
	const lineRanges = [];
	if (!wrap) {
		lineRanges.push([0, n]);
	} else {
		for (let start = 0; start < n;) {
			const available = start === 0 ? Math.max(1, copyRect.width - firstIndent) : copyRect.width;
			let end = start, legal = start;
			for (let cand = start + 1; cand <= n; cand++) {
				let visible = cand;
				while (visible > start && parts[visible - 1].text === " ") visible--;
				let length = sums[visible] - sums[start];
				if (visible > start) {
					length -= spacing;
					if (visible < n && work[visible - 1] !== baseWork[visible - 1]) length -= work[visible - 1] - baseWork[visible - 1];
				}
				if (length > available && end > start) {
					if (compressPunct) {
						let saved = 0, restored = false;
						if (visible > start && visible < n && work[visible - 1] !== baseWork[visible - 1]) {
							saved = work[visible - 1];
							work[visible - 1] = baseWork[visible - 1];
							restored = true;
						}
						const capW = eastAsianLineCompressCap(parts, work, start, visible);
						if (restored) work[visible - 1] = saved;
						if (capW >= length - available) {
							end = cand;
							if (breaks[end]) legal = end;
							continue;
						}
					}
					break;
				}
				end = cand;
				if (breaks[end]) legal = end;
				if (length > available) break;
			}
			if (end < n && legal > start) end = legal;
			if (end <= start) end = start + 1;
			lineRanges.push([start, end]);
			start = end;
		}
	}
	return lineRanges.map(([start, end], lineIdx) => {
		const available = lineIdx === 0 ? Math.max(1, copyRect.width - firstIndent) : copyRect.width;
		let visible = end;
		while (visible > start && parts[visible - 1].text === " ") visible--;
		const steps = work.slice(start, end);
		if (visible > start && visible < n && work[visible - 1] !== baseWork[visible - 1]) {
			steps[visible - 1 - start] = baseWork[visible - 1];
		}
		if (wrap && compressPunct && visible > start) {
			let len = 0;
			for (let k = start; k < visible; k++) len += steps[k - start];
			len -= spacing;
			if (len > available) compressEastAsianMeasuredLine(parts, steps, start, visible, len - available, start);
		}
		let lineLen = 0;
		for (let k = start; k < visible; k++) lineLen += steps[k - start];
		if (visible > start) lineLen -= spacing;
		const remain = visible - start > 1 ? Math.max(0, available - lineLen - 0.1) : 0;
		if (remain > 0.1 && (mode === "distributed" || (mode === "justify" && lineIdx < lineRanges.length - 1))) {
			const count = visible - start;
			if (mode === "distributed") {
				const extra = remain / (count - 1);
				for (let k = start; k < visible - 1; k++) steps[k - start] += extra;
			} else {
				const preferred = new Set(), fallback = new Set();
				for (let k = start; k < visible - 1; k++) {
					const cur = parts[k].text, next = parts[k + 1].text;
					if (isJustifyWordPart(cur) && isJustifyWordPart(next)) continue;
					fallback.add(k);
					if (!isJustifyNoBreakAfter(cur) && !isJustifyNoBreakBefore(next)) preferred.add(k);
				}
				const gapSet = preferred.size ? preferred : fallback;
				let rem = remain;
				if (autoSpace && gapSet.size) {
					const autoIdxs = [];
					let autoCap = 0;
					for (const k of gapSet) {
						if (isEastAsianAutoSpacePairChar(parts[k].text, parts[k + 1].text)) {
							const sz = Math.max(parts[k].size, parts[k + 1].size);
							if (sz > 0) {
								autoIdxs.push({ k, cap: sz * 0.25 });
								autoCap += sz * 0.25;
							}
						}
					}
					if (autoIdxs.length && autoCap > 0) {
						const take = Math.min(rem, autoCap);
						for (const item of autoIdxs) steps[item.k - start] += take * (item.cap / autoCap);
						rem -= take;
					}
				}
				if (rem > 0.05 && gapSet.size) {
					const others = autoSpace ? [...gapSet].filter(k => !isEastAsianAutoSpacePairChar(parts[k].text, parts[k + 1].text)) : [...gapSet];
					const targets = others.length ? others : [...gapSet];
					const each = rem / targets.length;
					for (const k of targets) steps[k - start] += each;
				}
			}
		}
		const spans = [];
		for (let k = start; k < end; k++) {
			let tracking = steps[k - start] - parts[k].adv - (parts[k].text === " " ? wordSpacing : 0);
			if (k === visible - 1 && tracking > 0) tracking = 0;
			else if (k >= visible) tracking = 0;
			tracking = Math.round(tracking * 100) / 100;
			const prev = spans.at(-1);
			if (prev && prev.style === parts[k].style && prev.tracking === tracking) prev.text += parts[k].text;
			else spans.push({ style: parts[k].style, tracking, text: parts[k].text });
		}
		return spans;
	});
}

function measureDistributedParagraphs(input, entries, containerWidth) {
	if (!distributeMeasureHost || !distributeMeasureHost.isConnected) {
		const created = document.createElement("div");
		Object.assign(created.style, {
			position: "fixed", left: "-99999px", top: "0px",
			width: "1px", height: "1px", overflow: "hidden",
			visibility: "hidden", pointerEvents: "none", contain: "strict",
		});
		document.body.append(created);
		distributeMeasureHost = created;
	}
	const host = distributeMeasureHost;
	const probe = input.cloneNode(false);
	Object.assign(probe.style, {
		position: "relative",
		left: "0px",
		top: "0px",
		transform: "none",
		visibility: "hidden",
		pointerEvents: "none",
		width: `${containerWidth}px`,
	});
	probe.contentEditable = "false";
	const items = entries.map(entry => {
		const paragraph = entry?.paragraph || entry;
		const mode = entry?.mode || "distributed";
		const copy = paragraph.cloneNode(true);
		copy.style.textAlign = "left";
		probe.append(copy);
		return { copy, mode, wrap: entry?.wrap !== false, autoSpace: Boolean(entry?.autoSpace), compressPunct: Boolean(entry?.compressPunct), syntheticBoldAdvance: Boolean(entry?.syntheticBoldAdvance), firstIndent: entry?.firstIndent || 0 };
	});
	host.replaceChildren(probe);
	try {
		const range = document.createRange();
		const ctx = getDistributeCanvasCtx();
		return items.map(({ copy, mode, wrap, autoSpace, compressPunct, syntheticBoldAdvance, firstIndent }) => {
			const style = getComputedStyle(copy);
			const spacing = parseFloat(style.letterSpacing) || 0;
			const wordSpacing = parseFloat(style.wordSpacing) || 0;
			if (autoSpace || compressPunct || syntheticBoldAdvance) {
				return measureEastAsianParagraph(copy, range, spacing, wordSpacing, mode, wrap, autoSpace, compressPunct, syntheticBoldAdvance, firstIndent);
			}
			const copyRect = copy.getBoundingClientRect();
			if (!(copyRect.width > 0)) return undefined;
			if (style.direction === "rtl") return null;
			const tokens = [];
			const tokenAdvances = [];
			for (const span of copy.children) {
				const node = span.firstChild;
				if (node?.nodeType !== 3) continue;
				const css = span.style.cssText;
				const spanStyle = ctx ? getComputedStyle(span) : null;
				const fontKey = spanStyle ? buildCanvasFontString(spanStyle) : "";
				for (const part of graphemes.segment(node.textContent)) {
					tokens.push({ node, start: part.index, end: part.index + part.segment.length, text: part.segment, style: css });
					const adv = ctx ? measureCanvasTokenWidth(ctx, fontKey, part.segment) + spacing + (part.segment === " " ? wordSpacing : 0) : 0;
					tokenAdvances.push(adv > 0 ? adv : 0);
				}
			}
			const total = tokens.length;
			if (!total) return [];
			const rectCache = new Array(total);
			const rectAt = idx => {
				let r = rectCache[idx];
				if (!r) {
					const t = tokens[idx];
					range.setStart(t.node, t.start);
					range.setEnd(t.node, t.end);
					r = range.getBoundingClientRect();
					rectCache[idx] = r;
				}
				return r;
			};
			const isZeroRect = r => r.width === 0 && r.height === 0;
			const resolveValidIdx = (idx, minIdx) => {
				let cur = idx;
				while (cur > minIdx && isZeroRect(rectAt(cur))) cur--;
				return cur;
			};
			const onSameLine = (top, bottom, idx, minIdx) => {
				const r = rectAt(resolveValidIdx(idx, minIdx));
				if (isZeroRect(r)) return false;
				return r.top < bottom - 0.5 && r.bottom > top + 0.5;
			};
			const lines = [];
			let lineStart = 0;
			let lineIdx = 0;
			while (lineStart < total) {
				let anchorIdx = lineStart;
				while (anchorIdx < total && isZeroRect(rectAt(anchorIdx))) anchorIdx++;
				if (anchorIdx >= total) {
					lines.push({ start: lineStart, end: total });
					break;
				}
				const r0 = rectAt(anchorIdx);
				let lineTop = r0.top, lineBottom = r0.bottom;
				let lineEnd;
				if (lineStart === total - 1 || onSameLine(lineTop, lineBottom, total - 1, anchorIdx)) {
					lineEnd = total - 1;
				} else {
					const availWidth = lineIdx === 0 ? Math.max(1, copyRect.width - firstIndent) : copyRect.width;
					let est = anchorIdx;
					let acc = 0;
					while (est < total - 1) {
						const nextW = tokenAdvances[est];
						if (est > anchorIdx && acc + nextW > availWidth + 1) break;
						acc += nextW;
						est++;
					}
					let lo = anchorIdx;
					let hi = total - 1;
					if (est > anchorIdx && est < total - 1) {
						if (onSameLine(lineTop, lineBottom, est, anchorIdx)) {
							const re = rectAt(resolveValidIdx(est, anchorIdx));
							if (!isZeroRect(re)) {
								if (re.top < lineTop) lineTop = re.top;
								if (re.bottom > lineBottom) lineBottom = re.bottom;
							}
							lo = est;
							let step = 4;
							while (lo < total - 1) {
								const probeIdx = Math.min(total - 1, lo + step);
								if (onSameLine(lineTop, lineBottom, probeIdx, anchorIdx)) {
									const rp = rectAt(resolveValidIdx(probeIdx, anchorIdx));
									if (!isZeroRect(rp)) {
										if (rp.top < lineTop) lineTop = rp.top;
										if (rp.bottom > lineBottom) lineBottom = rp.bottom;
									}
									lo = probeIdx;
									step <<= 1;
								} else {
									hi = probeIdx;
									break;
								}
							}
						} else {
							hi = est;
						}
					}
					while (lo + 1 < hi) {
						const mid = (lo + hi) >>> 1;
						if (onSameLine(lineTop, lineBottom, mid, anchorIdx)) {
							const rm = rectAt(resolveValidIdx(mid, anchorIdx));
							if (!isZeroRect(rm)) {
								if (rm.top < lineTop) lineTop = rm.top;
								if (rm.bottom > lineBottom) lineBottom = rm.bottom;
							}
							lo = mid;
						} else {
							hi = mid;
						}
					}
					lineEnd = lo;
				}
				lines.push({ start: lineStart, end: lineEnd + 1 });
				lineStart = lineEnd + 1;
				lineIdx++;
			}
			if (mode === "justify" && lines.length <= 1) return null;
			return lines.map((line, index) => {
				let end = line.end;
				while (end > line.start && tokens[end - 1].text === " ") end--;
				const visCount = end - line.start;
				let lineRight = 0;
				if (visCount > 0) {
					const firstVis = tokens[line.start];
					const lastVis = tokens[end - 1];
					range.setStart(firstVis.node, firstVis.start);
					range.setEnd(lastVis.node, lastVis.end);
					const lastRect = rectAt(resolveValidIdx(end - 1, line.start));
					lineRight = Math.max(range.getBoundingClientRect().right, isZeroRect(lastRect) ? 0 : lastRect.right);
				}
				const remain = visCount > 1 ? Math.max(0, copyRect.right - lineRight + spacing - 0.15) : 0;
				let gapSet = null;
				let extra = 0;
				if (mode === "distributed") {
					extra = visCount > 1 ? remain / (visCount - 1) : 0;
				} else if (mode === "justify" && index < lines.length - 1 && visCount > 1 && remain > 0.1) {
					const preferred = new Set();
					const fallback = new Set();
					for (let i = 0; i < visCount - 1; i++) {
						const cur = tokens[line.start + i].text, next = tokens[line.start + i + 1].text;
						if (isJustifyWordPart(cur) && isJustifyWordPart(next)) continue;
						fallback.add(i);
						if (!isJustifyNoBreakAfter(cur) && !isJustifyNoBreakBefore(next)) preferred.add(i);
					}
					gapSet = preferred.size ? preferred : fallback;
					if (gapSet.size) extra = remain / gapSet.size;
				}
				const spans = [];
				for (let idx = line.start; idx < line.end; idx++) {
					const i = idx - line.start;
					const part = tokens[idx];
					let tracking = spacing;
					if (i === visCount - 1) tracking = 0;
					else if (i < visCount - 1) tracking = gapSet ? (gapSet.has(i) ? spacing + extra : spacing) : spacing + extra;
					const prev = spans.at(-1);
					if (prev && prev.style === part.style && prev.tracking === tracking) prev.text += part.text;
					else spans.push({ style: part.style, tracking, text: part.text });
				}
				return spans;
			});
		});
	} finally {
		host.replaceChildren();
	}
}

function collectParagraphInkRects(paragraph) {
	const rects = [];
	const visit = node => {
		for (let child = node.firstElementChild; child; child = child.nextElementSibling) {
			if (child.tagName !== "SPAN") continue;
			if (child.firstElementChild) {
				visit(child);
				continue;
			}
			if (!child.textContent) continue;
			const fontSize = parseFloat(child.style.fontSize) || 0;
			for (const rect of child.getClientRects()) {
				if (rect.width > 0 && rect.height > 0) {
					rects.push({ left: rect.left, top: rect.top, right: rect.right, bottom: rect.bottom, width: rect.width, height: rect.height, fontSize });
				}
			}
		}
	};
	visit(paragraph);
	return rects;
}

function applyDistributedParagraph(paragraph, rows) {
	if (!rows.length) return;
	const fragment = document.createDocumentFragment();
	for (const [index, spans] of rows.entries()) {
		if (index) {
			const wrap = document.createElement("br");
			wrap.dataset.textWrap = "true";
			fragment.append(wrap);
		}
		const row = document.createElement("span");
		row.style.whiteSpace = "pre";
		for (const item of spans) {
			const span = document.createElement("span");
			span.style.cssText = item.style;
			span.style.letterSpacing = `${item.tracking}px`;
			span.textContent = item.text;
			row.append(span);
		}
		fragment.append(row);
	}
	paragraph.replaceChildren(fragment);
}

function segmentIntersectsBox(a, b, box, pad = 0) {
	let t0 = 0, t1 = 1;
	const dx = b.x - a.x, dy = b.y - a.y;
	for (const [p, q] of [[-dx, a.x - (box.x - pad)], [dx, box.x + box.width + pad - a.x], [-dy, a.y - (box.y - pad)], [dy, box.y + box.height + pad - a.y]]) {
		if (Math.abs(p) < 1e-12) {
			if (q < 0) return false;
		} else {
			const r = q / p;
			if (p < 0) { if (r > t1) return false; if (r > t0) t0 = r; }
			else { if (r < t0) return false; if (r < t1) t1 = r; }
		}
	}
	return t0 <= t1;
}

function simulateInkPressure(last, dist, dt) {
	if (!last) return 0.62;
	const speed = dist / Math.max(1, dt);
	const target = 0.22 + 0.7 / (1 + speed * 2.2);
	const prev = last.pressure ?? 0.62;
	return prev + (target - prev) * 0.35;
}

function drawInkSegment(ctx, prev, point, style, pressure) {
	if (!pressure) {
		ctx.strokeStyle = style.strokeColor;
		ctx.fillStyle = style.strokeColor;
		ctx.lineWidth = style.lineWidth;
		ctx.lineCap = "round";
		ctx.lineJoin = "round";
		if (!prev) {
			ctx.beginPath();
			ctx.arc(point.x, point.y, style.lineWidth / 2, 0, Math.PI * 2);
			ctx.fill();
			return;
		}
		ctx.beginPath();
		ctx.moveTo(prev.x, prev.y);
		ctx.lineTo(point.x, point.y);
		ctx.stroke();
		return;
	}
	ctx.fillStyle = style.strokeColor;
	const r2 = style.lineWidth * point.pressure / 2;
	if (r2 > 0) {
		ctx.beginPath();
		ctx.arc(point.x, point.y, r2, 0, Math.PI * 2);
		ctx.fill();
	}
	if (!prev) return;
	const r1 = style.lineWidth * prev.pressure / 2;
	const dx = point.x - prev.x, dy = point.y - prev.y, length = Math.hypot(dx, dy);
	if ((r2 > 0 || r1 > 0) && length > Math.abs(r2 - r1)) {
		const ux = dx / length, uy = dy / length, a = (r1 - r2) / length, b = Math.sqrt(Math.max(0, 1 - a * a));
		const nx = a * ux - b * uy, ny = a * uy + b * ux, mx = a * ux + b * uy, my = a * uy - b * ux;
		ctx.beginPath();
		ctx.moveTo(prev.x + r1 * mx, prev.y + r1 * my);
		ctx.lineTo(point.x + r2 * mx, point.y + r2 * my);
		ctx.lineTo(point.x + r2 * nx, point.y + r2 * ny);
		ctx.lineTo(prev.x + r1 * nx, prev.y + r1 * ny);
		ctx.closePath();
		ctx.fill();
	}
}

function drawInkStroke(ctx, points, style, pressure) {
	if (!points.length) return;
	if (!pressure) {
		ctx.strokeStyle = style.strokeColor;
		ctx.fillStyle = style.strokeColor;
		ctx.lineWidth = style.lineWidth;
		ctx.lineCap = "round";
		ctx.lineJoin = "round";
		if (points.length === 1) {
			ctx.beginPath();
			ctx.arc(points[0].x, points[0].y, style.lineWidth / 2, 0, Math.PI * 2);
			ctx.fill();
			return;
		}
		ctx.beginPath();
		ctx.moveTo(points[0].x, points[0].y);
		for (let i = 1; i < points.length; i++) ctx.lineTo(points[i].x, points[i].y);
		ctx.stroke();
		return;
	}
	for (let i = 0; i < points.length; i++) drawInkSegment(ctx, i ? points[i - 1] : null, points[i], style, true);
}

function simplifyInkPoints(points, lineWidth, pressure) {
	const round2 = value => Math.round(value * 100) / 100;
	const pack = list => {
		const out = [];
		for (const p of list) {
			const item = { x: round2(p.x), y: round2(p.y), pressure: round2(Math.max(0, Math.min(1, p.pressure))) };
			const prev = out.at(-1);
			if (prev && prev.x === item.x && prev.y === item.y && (!pressure || prev.pressure === item.pressure)) continue;
			out.push(item);
		}
		return out;
	};
	if (points.length <= 2) return pack(points);
	const keep = new Uint8Array(points.length);
	keep[0] = 1;
	keep[points.length - 1] = 1;
	const epsilon = Math.max(0.06, Math.min(0.18, lineWidth * 0.08));
	const stack = [[0, points.length - 1]];
	while (stack.length) {
		const [first, last] = stack.pop();
		const a = points[first], b = points[last];
		const dx = b.x - a.x, dy = b.y - a.y, lenSq = dx * dx + dy * dy;
		let maxErr = 0, index = -1;
		for (let i = first + 1; i < last; i++) {
			const p = points[i];
			let err, t = 0;
			if (lenSq < 1e-12) {
				err = Math.hypot(p.x - a.x, p.y - a.y);
			} else {
				t = Math.max(0, Math.min(1, ((p.x - a.x) * dx + (p.y - a.y) * dy) / lenSq));
				err = Math.hypot(p.x - (a.x + dx * t), p.y - (a.y + dy * t));
			}
			if (pressure) {
				const pInterp = a.pressure + (b.pressure - a.pressure) * t;
				err = Math.max(err, Math.abs(p.pressure - pInterp) * lineWidth * 0.5);
			}
			if (err > maxErr) { maxErr = err; index = i; }
		}
		if (maxErr > epsilon && index >= 0) {
			keep[index] = 1;
			if (index - first > 1) stack.push([first, index]);
			if (last - index > 1) stack.push([index, last]);
		}
	}
	const kept = [];
	for (let i = 0; i < points.length; i++) if (keep[i]) kept.push(points[i]);
	return pack(kept);
}

function normalizeRuns(runs) {
	const result = [];
	for (const run of runs) {
		if (!run.text) continue;
		const format = Object.fromEntries(FORMAT_KEYS.map(key => [key, run.format[key] ?? (["font", "color", "background"].includes(key) ? "" : key === "size" ? 0 : false)]));
		const previous = result.at(-1);
		if (previous && FORMAT_KEYS.every(key => previous.format[key] === format[key])) previous.text += run.text;
		else result.push({ text: run.text, format });
	}
	const text = result.map(run => run.text).join(""), whole = [];
	let index = 0, end = result[0]?.text.length || 0;
	for (const part of graphemes.segment(text)) {
		while (part.index >= end && index < result.length - 1) end += result[++index].text.length;
		const format = result[index].format, previous = whole.at(-1);
		if (previous && FORMAT_KEYS.every(key => previous.format[key] === format[key])) previous.text += part.segment;
		else whole.push({ text: part.segment, format: { ...format } });
	}
	return whole;
}

function sliceRuns(runs, start, end) {
	let offset = 0;
	return runs.flatMap(run => {
		const text = run.text.slice(Math.max(0, start - offset), Math.max(0, end - offset));
		offset += run.text.length;
		return text ? [{ text, format: { ...run.format } }] : [];
	});
}

function textChange(before, after) {
	const sameFormat = (a, b) => a && b && FORMAT_KEYS.every(key => a.format[key] === b.format[key]);
	let first = 0, lastBefore = before.length - 1, lastAfter = after.length - 1, start = 0;
	let endBefore = before.reduce((length, run) => length + run.text.length, 0);
	let endAfter = after.reduce((length, run) => length + run.text.length, 0);
	while (sameFormat(before[first], after[first]) && before[first].text === after[first].text) start += before[first++].text.length;
	while (lastBefore >= first && lastAfter >= first && sameFormat(before[lastBefore], after[lastAfter]) && before[lastBefore].text === after[lastAfter].text) {
		endBefore -= before[lastBefore--].text.length;
		endAfter -= after[lastAfter--].text.length;
	}
	if (first <= lastBefore && first <= lastAfter && sameFormat(before[first], after[first])) {
		const left = before[first].text, right = after[first].text;
		let count = 0;
		while (count < left.length && count < right.length && left[count] === right[count]) count++;
		start += count;
	}
	if (first <= lastBefore && first <= lastAfter && sameFormat(before[lastBefore], after[lastAfter])) {
		const left = before[lastBefore].text, right = after[lastAfter].text;
		let count = 0;
		while (count < Math.min(left.length, right.length, endBefore - start, endAfter - start) && left[left.length - count - 1] === right[right.length - count - 1]) count++;
		endBefore -= count;
		endAfter -= count;
	}
	return { start, before: sliceRuns(before, start, endBefore), after: sliceRuns(after, start, endAfter) };
}

function svgPathBounds(d) {
	if (!d || typeof d !== "string") return null;
	const tokens = d.match(/[a-zA-Z]|[-+]?(?:\d+\.?\d*|\.\d+)(?:[eE][-+]?\d+)?/g);
	if (!tokens || !tokens.length) return null;
	let minX = Infinity, minY = Infinity, maxX = -Infinity, maxY = -Infinity;
	let x = 0, y = 0, sx = 0, sy = 0, cmd = "";
	const include = (px, py) => {
		if (px < minX) minX = px;
		if (px > maxX) maxX = px;
		if (py < minY) minY = py;
		if (py > maxY) maxY = py;
	};
	let i = 0;
	while (i < tokens.length) {
		const token = tokens[i];
		if (/[a-zA-Z]/.test(token)) {
			cmd = token;
			i++;
			if (cmd === "Z" || cmd === "z") { x = sx; y = sy; }
			continue;
		}
		if (!cmd) return null;
		const rel = cmd >= "a" && cmd <= "z";
		const op = cmd.toUpperCase();
		if (op === "A" || op === "S" || op === "T") return null;
		if (op === "M" || op === "L") {
			if (i + 1 >= tokens.length) break;
			const nx = Number(tokens[i++]), ny = Number(tokens[i++]);
			x = rel ? x + nx : nx;
			y = rel ? y + ny : ny;
			if (op === "M") { sx = x; sy = y; cmd = rel ? "l" : "L"; }
			include(x, y);
		} else if (op === "H") {
			const nx = Number(tokens[i++]);
			x = rel ? x + nx : nx;
			include(x, y);
		} else if (op === "V") {
			const ny = Number(tokens[i++]);
			y = rel ? y + ny : ny;
			include(x, y);
		} else if (op === "Q") {
			if (i + 3 >= tokens.length) break;
			const x1 = Number(tokens[i++]), y1 = Number(tokens[i++]);
			const nx = Number(tokens[i++]), ny = Number(tokens[i++]);
			include(rel ? x + x1 : x1, rel ? y + y1 : y1);
			x = rel ? x + nx : nx;
			y = rel ? y + ny : ny;
			include(x, y);
		} else if (op === "C") {
			if (i + 5 >= tokens.length) break;
			const x1 = Number(tokens[i++]), y1 = Number(tokens[i++]);
			const x2 = Number(tokens[i++]), y2 = Number(tokens[i++]);
			const nx = Number(tokens[i++]), ny = Number(tokens[i++]);
			include(rel ? x + x1 : x1, rel ? y + y1 : y1);
			include(rel ? x + x2 : x2, rel ? y + y2 : y2);
			x = rel ? x + nx : nx;
			y = rel ? y + ny : ny;
			include(x, y);
		} else {
			return null;
		}
	}
	return Number.isFinite(minX) ? { minX, minY, maxX, maxY } : null;
}

function textOffsetInInput(input, targetNode, targetOffset) {
	if (targetNode === input && targetOffset === 0) return 0;
	let length = 0;
	const prevByParent = new Map();
	const stopChild = targetNode.nodeType === 1 ? targetNode.childNodes[targetOffset] || null : null;
	let enteredTarget = targetNode === input;
	const walker = document.createTreeWalker(input, NodeFilter.SHOW_ELEMENT | NodeFilter.SHOW_TEXT);
	let node;
	while ((node = walker.nextNode())) {
		if (stopChild && node === stopChild) break;
		if (enteredTarget && !targetNode.contains(node)) break;
		if (node.nodeName === "BR" && node.dataset?.textWrap) {
			if (node === targetNode) break;
			continue;
		}
		const parent = node.parentNode;
		const previous = prevByParent.get(parent);
		const block = node.nodeName === "DIV" || node.nodeName === "P";
		if (previous && (block || previous.nodeName === "DIV" || previous.nodeName === "P") && previous.nodeName !== "BR") {
			length += 1;
		}
		prevByParent.set(parent, node);
		if (node === targetNode) {
			if (node.nodeType === 3) {
				length += Math.min(targetOffset, node.nodeValue.length);
				break;
			}
			if (targetOffset === 0) break;
			enteredTarget = true;
			continue;
		}
		if (node.nodeType === 3) {
			length += node.nodeValue.length;
		} else if (node.nodeName === "BR" && node.nextSibling && node.nextSibling !== stopChild) {
			length += 1;
		}
	}
	return length;
}

function editTextSelection(input, saved) {
	const selection = document.getSelection();
	const points = saved ? [[saved.startContainer, saved.startOffset], [saved.endContainer, saved.endOffset]]
		: selection?.rangeCount ? [[selection.anchorNode, selection.anchorOffset], [selection.focusNode, selection.focusOffset]] : null;
	if (!points || points.some(([node]) => !input.contains(node))) return null;
	const first = textOffsetInInput(input, points[0][0], points[0][1]);
	if (points[0][0] === points[1][0] && points[0][1] === points[1][1]) return [first, first];
	return [first, textOffsetInInput(input, points[1][0], points[1][1])];
}

function restoreTextSelection(positions, caret, saved) {
	if (!caret || !positions.length) return;
	const endpoints = caret.map(point => {
		const entry = positions.find(entry => entry.end >= point) || positions.at(-1);
		return [entry.node, Math.max(0, Math.min(point - entry.start, entry.node.length))];
	});
	if (saved) {
		saved.setStart(...endpoints[0]);
		saved.setEnd(...endpoints[1]);
	} else document.getSelection().setBaseAndExtent(...endpoints[0], ...endpoints[1]);
}

function arrowPath(shape, box) {
	const { x, y, width: w, height: h } = box, length = Math.hypot(w, h);
	let path = `M${x} ${y}L${x + w} ${y + h}`;
	if (!length) return path;
	const head = Math.min(4, length / 3), ux = w / length, uy = h / length;
	for (const reverse of shape === "double-arrow" ? [false, true] : [false]) {
		const px = reverse ? x : x + w, py = reverse ? y : y + h, direction = reverse ? -1 : 1;
		const bx = px - ux * head * direction, by = py - uy * head * direction;
		path += `M${bx - uy * head * .45} ${by + ux * head * .45}L${px} ${py}L${bx + uy * head * .45} ${by - ux * head * .45}`;
	}
	return path;
}

function resizeCorner(node, event) {
	let corner = event.target.dataset.corner || "", distance = Infinity;
	if (!corner || corner === "rotate") return corner;
	for (const handle of node.children) {
		if (!handle.dataset.corner || handle.dataset.corner === "rotate") continue;
		const rect = handle.getBoundingClientRect();
		const next = (event.clientX - rect.left - rect.width / 2) ** 2 + (event.clientY - rect.top - rect.height / 2) ** 2;
		if (next < distance || next === distance && handle.dataset.corner === event.target.dataset.corner) {
			corner = handle.dataset.corner;
			distance = next;
		}
	}
	return corner;
}

function canRotateObject(item) {
	if (!item) return false;
	const objects = item.items || [item];
	if (objects.some(member => member.type === "Signature")) return false;
	return canEditObject(item, objects.some(member => member.scoped) ? "transform" : "arrange");
}

function isAxisAlignedMatrix(matrix) {
	if (!matrix) return true;
	const [a, b, c, d] = matrix;
	return Math.abs(b) < 1e-9 && Math.abs(c) < 1e-9 || Math.abs(a) < 1e-9 && Math.abs(d) < 1e-9;
}

function clearSelectionHandleStyle(handle) {
	if (!handle) return;
	handle.style.left = "";
	handle.style.top = "";
	handle.style.cursor = "";
	handle.style.removeProperty("--rotate-stem");
}

function clearSelectionHandleStyles(node) {
	if (!node) return;
	for (const handle of node.children) {
		if (handle.dataset.corner) clearSelectionHandleStyle(handle);
	}
}

function placeRotateHandle(handle, x, y, ux, uy) {
	handle.style.left = `calc(${x}px + ${ux * 22}px / var(--surface-scale, 1))`;
	handle.style.top = `calc(${y}px + ${uy * 22}px / var(--surface-scale, 1))`;
	handle.style.setProperty("--rotate-stem", `${Math.atan2(uy, ux) * 180 / Math.PI + 90}deg`);
}

function rotationCenter(item) {
	const bounds = selectionBounds((item.items || [item]).map(member => member.bounds || member));
	return { x: bounds.x + bounds.width / 2, y: bounds.y + bounds.height / 2 };
}

function normalizeAngle(degrees) {
	let angle = ((degrees + 180) % 360 + 360) % 360 - 180;
	if (Math.abs(angle + 180) < 1e-9) angle = 180;
	return Math.abs(angle) < 1e-9 ? 0 : angle;
}

function transformedBox(box, matrix) {
	const [a, b, c, d, e, f] = matrix;
	const points = [[box.x, box.y], [box.x + box.width, box.y], [box.x, box.y + box.height], [box.x + box.width, box.y + box.height]]
		.map(([x, y]) => [a * x + c * y + e, b * x + d * y + f]);
	const x = Math.min(...points.map(p => p[0])), y = Math.min(...points.map(p => p[1]));
	return { x, y, width: Math.max(...points.map(p => p[0])) - x, height: Math.max(...points.map(p => p[1])) - y };
}

function cropBox(box, bounds, dx, dy, corner, shift = false) {
	if (!corner) return { ...box, x: Math.max(bounds.x, Math.min(box.x + dx, bounds.x + Math.max(0, bounds.width - box.width))),
		y: Math.max(bounds.y, Math.min(box.y + dy, bounds.y + Math.max(0, bounds.height - box.height))) };
	const next = reshapeBox({ geometry: box }, dx, dy, corner, Boolean(shift && corner.length === 2));
	if (shift && corner.length === 2 && box.width > 1e-6 && box.height > 1e-6) {
		const fixedX = corner.includes("w") ? box.x + box.width : box.x;
		const fixedY = corner.includes("n") ? box.y + box.height : box.y;
		const maxW = Math.max(0, corner.includes("w") ? fixedX - bounds.x : bounds.x + bounds.width - fixedX);
		const maxH = Math.max(0, corner.includes("n") ? fixedY - bounds.y : bounds.y + bounds.height - fixedY);
		const minScale = Math.min(1, 1 / Math.min(box.width, box.height));
		const maxScale = Math.min(maxW / box.width, maxH / box.height);
		const targetScale = Math.min(next.width / box.width, next.height / box.height);
		const scale = Math.max(0, Math.min(maxScale, Math.max(minScale, targetScale)));
		const width = Math.max(0, box.width * scale), height = Math.max(0, box.height * scale);
		const x = corner.includes("w") ? fixedX - width : fixedX;
		const y = corner.includes("n") ? fixedY - height : fixedY;
		return { x, y, width, height };
	}
	const x = Math.max(bounds.x, next.x), y = Math.max(bounds.y, next.y);
	return { x, y, width: Math.max(0, Math.min(bounds.x + bounds.width, next.x + next.width) - x),
		height: Math.max(0, Math.min(bounds.y + bounds.height, next.y + next.height) - y) };
}

const STAR_UNIT_POINTS = (() => {
	const raw = new Array(10);
	for (let i = 0; i < 6; i++) {
		const angle = i * Math.PI / 5;
		const radius = i % 2 === 1 ? 0.382 : 1;
		raw[i] = [i === 0 || i === 5 ? 0 : Math.sin(angle) * radius, -Math.cos(angle) * radius];
	}
	for (let i = 6; i < 10; i++) raw[i] = [-raw[10 - i][0], raw[10 - i][1]];
	const minX = raw[8][0], maxX = raw[2][0], minY = raw[0][1], maxY = raw[4][1];
	return raw.map(([px, py]) => [(px - minX) / (maxX - minX), (py - minY) / (maxY - minY)]);
})();

function shapeSVGTag(shape) {
	return shape === "line" ? "line" : shape === "ellipse" ? "ellipse" : shape === "rectangle" ? "rect" : "path";
}

function roundedRectSVGPath(x, y, w, h, r) {
	return `M${x + r} ${y}L${x + w - r} ${y}A${r} ${r} 0 0 1 ${x + w} ${y + r}L${x + w} ${y + h - r}A${r} ${r} 0 0 1 ${x + w - r} ${y + h}L${x + r} ${y + h}A${r} ${r} 0 0 1 ${x} ${y + h - r}L${x} ${y + r}A${r} ${r} 0 0 1 ${x + r} ${y}Z`;
}

function framedShapePath(shape, box) {
	const { x, y, width: w, height: h } = box;
	if (!(w > 0 && h > 0)) return "";
	switch (shape) {
		case "rounded-rectangle":
			return roundedRectSVGPath(x, y, w, h, Math.min(w, h) * 0.2);
		case "triangle":
			return `M${x + w / 2} ${y}L${x + w} ${y + h}L${x} ${y + h}Z`;
		case "diamond":
			return `M${x + w / 2} ${y}L${x + w} ${y + h / 2}L${x + w / 2} ${y + h}L${x} ${y + h / 2}Z`;
		case "hexagon":
			return `M${x + w * 0.25} ${y}L${x + w * 0.75} ${y}L${x + w} ${y + h * 0.5}L${x + w * 0.75} ${y + h}L${x + w * 0.25} ${y + h}L${x} ${y + h * 0.5}Z`;
		case "star":
			return `${STAR_UNIT_POINTS.map(([ux, uy], i) => `${i ? "L" : "M"}${x + ux * w} ${y + uy * h}`).join("")}Z`;
		case "callout": {
			const cy = y + h * 0.78;
			return `M${x} ${y}L${x + w} ${y}L${x + w} ${cy}L${x + w * 0.42} ${cy}L${x + w * 0.2} ${y + h}L${x + w * 0.24} ${cy}L${x} ${cy}Z`;
		}
		case "check":
			return `M${x + w * 0.12} ${y + h * 0.54}L${x + w * 0.38} ${y + h * 0.82}L${x + w * 0.88} ${y + h * 0.18}`;
		case "cross":
			return `M${x + w * 0.15} ${y + h * 0.15}L${x + w * 0.85} ${y + h * 0.85}M${x + w * 0.85} ${y + h * 0.15}L${x + w * 0.15} ${y + h * 0.85}`;
		case "checkbox":
			return `${roundedRectSVGPath(x, y, w, h, Math.min(w, h) * 0.14)}M${x + w * 0.2} ${y + h * 0.52}L${x + w * 0.42} ${y + h * 0.76}L${x + w * 0.82} ${y + h * 0.26}`;
		case "crossbox":
			return `${roundedRectSVGPath(x, y, w, h, Math.min(w, h) * 0.14)}M${x + w * 0.25} ${y + h * 0.25}L${x + w * 0.75} ${y + h * 0.75}M${x + w * 0.75} ${y + h * 0.25}L${x + w * 0.25} ${y + h * 0.75}`;
		default:
			return `M${x} ${y}L${x + w} ${y}L${x + w} ${y + h}L${x} ${y + h}Z`;
	}
}

function paintShape(node, shape, box) {
	const { x, y, width, height } = box;
	const attributes = lineShape(shape) && shape !== "line" ? { d: arrowPath(shape, box) }
		: shape === "line" ? { x1: x, y1: y, x2: x + width, y2: y + height }
		: shape === "ellipse" ? { cx: x + width / 2, cy: y + height / 2, rx: width / 2, ry: height / 2 }
		: shape === "rectangle" ? { x, y, width, height }
		: { d: framedShapePath(shape, box) };
	for (const [key, value] of Object.entries(attributes)) {
		node.setAttribute(key, String(value));
	}
}

export function createHeaderFooterController(deps) {
	const { el, getState, documentTab, documentContentKey, isForegroundDocument, formDialogOpen, callTabWASM, changeDocument, fontManager, fontPicker, sizePicker, textFormatButtons, textFontChoice, editorFonts, readTextFont, setStatus, canvasEditor, ensureLocalFonts, pageView, updateObjectControls, updatePendingChanges, syncColorIndicator, displayPoints, setDisabled } = deps;
	const applyDisabled = (node, value) => {
		if (!node) return;
		if (setDisabled) {
			setDisabled(node, value);
			return;
		}
		const next = Boolean(value);
		if (node.disabled !== next) node.disabled = next;
		const parent = node.parentElement;
		if (parent?.classList.contains("is-input-unit") || parent?.classList.contains("editor-number")) {
			parent.classList.toggle("is-disabled", next);
		}
	};
	const HF_PT_TO_MM = 25.4 / 72;
	const HF_MM_TO_PT = 72 / 25.4;
	const HF_LINE_GAP_MM = 1.6;
	const q = (root, sel) => root.querySelector(sel);
	const group = el.editorHeaderFooterGroup;
	const panel = el.headerFooterPanel;
	const ui = {
		tokenSelect: q(group, "#hfTokenSelect"),
		lineStyle: q(group, "#hfLineStyle"),
		rangeMode: q(group, "#hfRangeMode"),
		removeRule: q(group, "#hfRemoveRule"),
		layoutAction: q(group, "#hfLayoutAction"),
		optRuleRow: q(panel, "#hfOptRuleRow"),
		ruleSelect: q(panel, "#hfRuleSelect"),
		ruleAdd: q(panel, "#hfRuleAdd"),
		removeAll: q(panel, "#hfRemoveAll"),
		optNumbering: q(panel, "#hfOptNumbering"),
		optLayout: q(panel, "#hfOptLayout"),
		optRangeMode: q(panel, "#hfOptRangeMode"),
		optPages: q(panel, "#hfOptPages"),
		optOverlap: q(panel, "#hfOptOverlap"),
		optDiffFirst: q(panel, "#hfOptDiffFirst"),
		optDiffOddEven: q(panel, "#hfOptDiffOddEven"),
		pageStart: q(panel, "#hfPageStart"),
		pageStyle: q(panel, "#hfPageStyle"),
		dateFormat: q(panel, "#hfDateFormat"),
		batesPrefix: q(panel, "#hfBatesPrefix"),
		batesSuffix: q(panel, "#hfBatesSuffix"),
		batesDigits: q(panel, "#hfBatesDigits"),
		batesStart: q(panel, "#hfBatesStart"),
		batesStep: q(panel, "#hfBatesStep"),
		batesSample: q(panel, "#hfBatesSample"),
		headerOffset: q(panel, "#hfHeaderOffset"),
		footerOffset: q(panel, "#hfFooterOffset"),
		marginLeft: q(panel, "#hfMarginLeft"),
		marginRight: q(panel, "#hfMarginRight"),
		opacity: q(panel, "#hfOpacity"),
		parity: q(panel, "#hfParity"),
		optStatus: q(panel, "#hfOptStatus"),
		optCancel: q(panel, "#hfOptCancel"),
		optTabs: [...panel.querySelectorAll("[data-hf-opt-tab]")],
		optScopes: [...panel.querySelectorAll("[data-hf-scope]")],
		textBg: el.editorTools.querySelector("#textBackground"),
		paragraphControls: [...el.editorTools.querySelectorAll(".editor-paragraph button, .editor-paragraph input")],
	};
	const hfState = {
		active: false,
		opening: false,
		rules: [],
		managedObjects: {},
		managedByTab: new WeakMap(),
		draft: null,
		initialSig: "",
		anchorPageIndex: 0,
		activeBand: "header",
		activeSlotKey: "center",
		activeSlotEl: null,
		footerStyleCustom: false,
		optTab: "numbering",
		optScope: "both",
		docTitle: "",
		submitting: false,
		loadSeq: 0,
		layers: new Map(),
		hiddenByPage: new Map(),
		tipEl: null,
		optSnapshot: null,
		savedCaret: null,
	};
	const managedCacheKey = () => {
		const state = getState();
		return `${documentContentKey(state)}:${state.editorInfo?.revision ?? -1}`;
	};
	const getManagedCache = owner => {
		if (!owner) return null;
		const cached = hfState.managedByTab.get(owner);
		return cached && cached.key === managedCacheKey() ? cached.map : null;
	};
	const setManagedCache = (owner, map) => {
		if (!owner) return;
		hfState.managedByTab.set(owner, { key: managedCacheKey(), map: map && typeof map === "object" ? map : {} });
	};
	const cloneHFBand = band => ({
		...band,
		normal: { ...band.normal },
		first: { ...band.first },
		even: { ...band.even },
		line: { ...band.line },
	});
	const cloneHFDraft = rule => rule ? ({
		...rule,
		header: cloneHFBand(rule.header),
		footer: cloneHFBand(rule.footer),
		bates: { ...rule.bates },
	}) : null;
	const defaultFontChoice = () => {
		const choice = textFontChoice() || fontManager.editorFonts().find(f => !f.disabled);
		if (choice) return choice;
		const docFont = getState().doc?.fonts?.find(f => f?.id && f.embedded);
		return docFont ? { id: `embedded:${docFont.id}`, name: docFont.fontName || docFont.familyName || docFont.id, embedded: true } : null;
	};
	const resolveChoiceForDocFontID = docFontID => {
		if (!docFontID) return defaultFontChoice();
		const matched = fontManager.editorFonts().find(f => f?.embedded && f.id === `embedded:${docFontID}`);
		if (matched) return matched;
		const docFont = getState().doc?.fonts?.find(f => f?.id === docFontID);
		return { id: `embedded:${docFontID}`, name: docFont?.fontName || docFont?.familyName || docFontID, embedded: true };
	};
	const hfPageDims = pageIdx => {
		const info = getState().doc?.pages?.[pageIdx] || { width: 210, height: 297 };
		return {
			w: Math.max(40, Number(info.width) || 210),
			h: Math.max(40, Number(info.height) || 297),
		};
	};
	const hfResolveBandMetrics = (band, pageIdx) => {
		const { w, h } = hfPageDims(pageIdx);
		const landscape = w > h;
		const defEdge = landscape ? 10 : 12.5;
		const defMargin = landscape ? 20 : 25;
		let edge = band?.edgeOffset > 0 ? band.edgeOffset : Math.min(defEdge, h * 0.08);
		edge = Math.min(h * 0.45, Math.max(0, edge));
		let ml = band?.marginLeft > 0 ? band.marginLeft : Math.min(defMargin, w * 0.12);
		let mr = band?.marginRight > 0 ? band.marginRight : Math.min(defMargin, w * 0.12);
		if (ml + mr >= w - 4) {
			const scale = Math.max(0, w - 4) / Math.max(1, ml + mr);
			ml *= scale;
			mr *= scale;
		}
		return {
			w,
			h,
			edge: Math.round(edge * 10) / 10,
			ml: Math.round(ml * 10) / 10,
			mr: Math.round(mr * 10) / 10,
		};
	};
	const defaultHFBand = fontChoice => ({
		normal: { left: "", center: "", right: "" },
		first: { left: "", center: "", right: "" },
		even: { left: "", center: "", right: "" },
		fontChoice,
		sizePt: 9,
		color: "#5a626a",
		bold: false,
		italic: false,
		underline: false,
		opacityPct: 100,
		edgeOffset: 0,
		marginLeft: 0,
		marginRight: 0,
		line: { style: "none", widthPt: 0.7, color: "#b4bcc4" },
	});
	const defaultHFRule = (presetRange = "") => {
		const fc = defaultFontChoice();
		const trimmed = presetRange ? presetRange.trim() : "";
		return {
			id: "",
			name: "",
			rangeMode: trimmed ? "custom" : "all",
			pages: trimmed,
			parity: "all",
			differentFirst: false,
			differentOddEven: false,
			header: defaultHFBand(fc),
			footer: defaultHFBand(fc),
			pageStart: 1,
			pageStyle: "arabic",
			dateFormat: "2006-01-02",
			date: "",
			bates: { prefix: "", suffix: "", digits: 6, start: 1, step: 1 },
			overlap: "overlay",
		};
	};
	const hfSlotsEmpty = slots => !slots || (!String(slots.left || "").trim() && !String(slots.center || "").trim() && !String(slots.right || "").trim());
	const hfBandHasText = (band, rule) => {
		if (!band) return false;
		if (!hfSlotsEmpty(band.normal)) return true;
		if (rule.differentFirst && !hfSlotsEmpty(band.first)) return true;
		return Boolean(rule.differentOddEven && !hfSlotsEmpty(band.even));
	};
	const hfBandHasContent = (band, rule) => hfBandHasText(band, rule) || Boolean(band?.line?.style && band.line.style !== "none");
	const hfNormalizeServerBand = raw => {
		const def = defaultHFBand(defaultFontChoice());
		if (!raw) return def;
		const slots = s => ({ left: s?.left || "", center: s?.center || "", right: s?.right || "" });
		return {
			normal: slots(raw.normal),
			first: slots(raw.first),
			even: slots(raw.even),
			fontChoice: raw.font ? resolveChoiceForDocFontID(raw.font) : def.fontChoice,
			sizePt: raw.size > 0 ? Math.round(raw.size * HF_MM_TO_PT * 10) / 10 : def.sizePt,
			color: raw.color || def.color,
			bold: Boolean(raw.bold),
			italic: Boolean(raw.italic),
			underline: Boolean(raw.underline),
			opacityPct: raw.opacity > 0 && raw.opacity < 1 ? Math.round(raw.opacity * 100) : 100,
			edgeOffset: raw.edgeOffset > 0 ? Math.round(raw.edgeOffset * 10) / 10 : 0,
			marginLeft: raw.marginLeft > 0 ? Math.round(raw.marginLeft * 10) / 10 : 0,
			marginRight: raw.marginRight > 0 ? Math.round(raw.marginRight * 10) / 10 : 0,
			line: {
				style: raw.line?.style || "none",
				widthPt: raw.line?.width > 0 ? Math.round(raw.line.width * HF_MM_TO_PT * 10) / 10 : def.line.widthPt,
				color: raw.line?.color || def.line.color,
			},
		};
	};
	const hfNormalizeServerRule = raw => {
		const pages = String(raw?.pages || "").trim();
		return {
			id: raw?.id || "",
			name: raw?.name || "",
			rangeMode: pages ? "custom" : "all",
			pages,
			parity: raw?.parity || "all",
			differentFirst: Boolean(raw?.differentFirst),
			differentOddEven: Boolean(raw?.differentOddEven),
			header: hfNormalizeServerBand(raw?.header),
			footer: hfNormalizeServerBand(raw?.footer),
			pageStart: raw?.pageStart > 0 ? raw.pageStart : 1,
			pageStyle: raw?.pageStyle || "arabic",
			dateFormat: raw?.dateFormat || "2006-01-02",
			date: String(raw?.date || "").trim(),
			bates: {
				prefix: raw?.bates?.prefix || "",
				suffix: raw?.bates?.suffix || "",
				digits: raw?.bates?.digits > 0 ? raw.bates.digits : 6,
				start: raw?.bates?.start > 0 ? raw.bates.start : 1,
				step: raw?.bates?.step > 0 ? raw.bates.step : 1,
			},
			overlap: raw?.overlap || "overlay",
		};
	};
	const hfFormatChinese = (n, upper) => {
		const digits = upper ? ["零", "壹", "贰", "叁", "肆", "伍", "陆", "柒", "捌", "玖"] : ["零", "一", "二", "三", "四", "五", "六", "七", "八", "九"];
		const small = upper ? ["", "拾", "佰", "仟"] : ["", "十", "百", "千"];
		if (n === 0) return digits[0];
		const big = ["", "万", "亿"];
		const groupStr = (v, leading) => {
			let s = "", zero = false;
			for (let i = 3; i >= 0; i--) {
				const d = Math.floor(v / 10 ** i) % 10;
				if (d === 0) { if (s) zero = true; continue; }
				if (zero) { s += digits[0]; zero = false; }
				if (!upper && !leading && i === 1 && d === 1 && !s) s += small[i];
				else s += digits[d] + small[i];
			}
			return s;
		};
		const parts = [];
		for (let v = n; v > 0; v = Math.floor(v / 10000)) parts.push(v % 10000);
		let out = "", needZero = false;
		for (let i = parts.length - 1; i >= 0; i--) {
			const g = parts[i];
			if (g === 0) { needZero = Boolean(out); continue; }
			if (needZero || (out && g < 1000)) out += digits[0];
			needZero = false;
			out += groupStr(g, Boolean(out)) + (big[i] || "");
		}
		return out;
	};
	const hfFormatRoman = (n, lower) => {
		if (n <= 0 || n > 3999) return String(n);
		const vals = [1000, 900, 500, 400, 100, 90, 50, 40, 10, 9, 5, 4, 1];
		const syms = ["M", "CM", "D", "CD", "C", "XC", "L", "XL", "X", "IX", "V", "IV", "I"];
		let s = "";
		for (let i = 0; i < vals.length; i++) {
			while (n >= vals[i]) { s += syms[i]; n -= vals[i]; }
		}
		return lower ? s.toLowerCase() : s;
	};
	const hfFormatAlpha = (n, lower) => {
		if (n <= 0) return String(n);
		const base = lower ? 97 : 65;
		let s = "";
		while (n > 0) {
			n--;
			s = String.fromCharCode(base + (n % 26)) + s;
			n = Math.floor(n / 26);
		}
		return s;
	};
	const hfFormatPageNum = (n, style, total) => {
		switch (style) {
			case "padded": return String(n).padStart(Math.max(2, String(Math.max(n, total)).length), "0");
			case "chinese": return hfFormatChinese(n, false);
			case "chineseUpper": return hfFormatChinese(n, true);
			case "romanUpper": return hfFormatRoman(n, false);
			case "romanLower": return hfFormatRoman(n, true);
			case "alphaUpper": return hfFormatAlpha(n, false);
			case "alphaLower": return hfFormatAlpha(n, true);
			default: return String(n);
		}
	};
	const hfFormatDate = (fmt, fixedDate = "") => {
		if (fixedDate) return fixedDate;
		const d = new Date();
		const y = String(d.getFullYear()), m = String(d.getMonth() + 1).padStart(2, "0"), day = String(d.getDate()).padStart(2, "0");
		if (fmt === "2006/01/02") return `${y}/${m}/${day}`;
		if (fmt === "2006年01月02日") return `${y}年${m}月${day}日`;
		if (fmt === "01/02/2006") return `${m}/${day}/${y}`;
		return `${y}-${m}-${day}`;
	};
	const hfFormatBates = (bates, seq) => `${bates?.prefix || ""}${String(Math.max(0, seq)).padStart(Math.max(1, Number(bates?.digits) || 6), "0")}${bates?.suffix || ""}`;
	const hfParseCustomPages = (rawExpr, totalPages) => {
		const raw = String(rawExpr || "").replace(/，/g, ",").trim();
		if (!raw) return [];
		const out = [], seen = new Set();
		for (const part of raw.split(",")) {
			const item = part.trim();
			if (!item) continue;
			const dash = item.indexOf("-");
			if (dash >= 0) {
				const a = Number(item.slice(0, dash).trim()), b = Number(item.slice(dash + 1).trim());
				if (Number.isInteger(a) && Number.isInteger(b) && a >= 1 && b >= a) {
					for (let p = a; p <= Math.min(b, totalPages); p++) {
						if (!seen.has(p - 1)) { seen.add(p - 1); out.push(p - 1); }
					}
				}
			} else {
				const p = Number(item);
				if (Number.isInteger(p) && p >= 1 && p <= totalPages && !seen.has(p - 1)) { seen.add(p - 1); out.push(p - 1); }
			}
		}
		out.sort((a, b) => a - b);
		return out;
	};
	const hfPageHasBandOutput = (rule, pageType) => {
		const hHas = !hfSlotsEmpty(rule.header[pageType]) || Boolean(rule.header.line.style && rule.header.line.style !== "none");
		const fHas = !hfSlotsEmpty(rule.footer[pageType]) || Boolean(rule.footer.line.style && rule.footer.line.style !== "none");
		return hHas || fHas;
	};
	const hfBuildRangeMeta = rule => {
		const totalPages = Math.max(1, getState().doc?.pageCount || 1);
		const firstEmpty = rule.differentFirst && !hfPageHasBandOutput(rule, "first");
		if (rule.rangeMode === "all") {
			return { mode: "all", totalPages, sectionTotal: totalPages, firstEmpty };
		}
		const pages = rule.rangeMode === "current"
			? [Math.max(0, Math.min(totalPages - 1, hfState.anchorPageIndex || 0))]
			: hfParseCustomPages(rule.pages, totalPages);
		const posMap = new Map();
		const appliedOrderMap = new Map();
		let order = 0;
		for (let i = 0; i < pages.length; i++) {
			const p = pages[i];
			posMap.set(p, i);
			const isEven = (p + 1) % 2 === 0;
			if (rule.parity === "odd" && isEven) continue;
			if (rule.parity === "even" && !isEven) continue;
			const pType = rule.differentFirst && i === 0 ? "first" : rule.differentOddEven && isEven ? "even" : "normal";
			appliedOrderMap.set(p, order);
			if (hfPageHasBandOutput(rule, pType)) order++;
		}
		return { mode: rule.rangeMode, totalPages, sectionTotal: Math.max(1, pages.length), pages, posMap, appliedOrderMap, firstEmpty };
	};
	const hfExpandTemplate = (tmpl, vars) => tmpl ? String(tmpl).replace(/\{\s*(page|total|doc_total|date|bates|title|filename)\s*\}/gi, (_, key) => vars[key.toLowerCase()] ?? "") : "";
	const hfBandObj = (name = hfState.activeBand) => name === "footer" ? hfState.draft.footer : hfState.draft.header;
	const hfPageContext = (pageIdx, meta) => {
		const rule = hfState.draft;
		const isEven = (pageIdx + 1) % 2 === 0;
		let posInRange = -1, applied = false, appliedOrder = 0;
		if (meta.mode === "all") {
			if (pageIdx >= 0 && pageIdx < meta.totalPages) {
				posInRange = pageIdx;
				if (rule.parity === "odd") {
					applied = !isEven;
					appliedOrder = Math.floor(pageIdx / 2);
				} else if (rule.parity === "even") {
					applied = isEven;
					appliedOrder = Math.floor(pageIdx / 2);
				} else {
					applied = true;
					appliedOrder = pageIdx;
				}
				if (applied && meta.firstEmpty && pageIdx > 0 && rule.parity !== "even") {
					appliedOrder = Math.max(0, appliedOrder - 1);
				}
			}
		} else if (meta.posMap.has(pageIdx)) {
			posInRange = meta.posMap.get(pageIdx);
			if (meta.appliedOrderMap.has(pageIdx)) {
				applied = true;
				appliedOrder = meta.appliedOrderMap.get(pageIdx);
			}
		}
		const pageType = rule.differentFirst && posInRange === 0 ? "first" : rule.differentOddEven && isEven ? "even" : "normal";
		const sectionTotal = meta.sectionTotal;
		const logicalPage = rule.pageStart + Math.max(0, posInRange);
		const fileName = documentTab()?.state?.fileName || "";
		return {
			applied,
			pageType,
			vars: {
				page: hfFormatPageNum(logicalPage, rule.pageStyle, Math.max(rule.pageStart + sectionTotal - 1, sectionTotal)),
				total: hfFormatPageNum(sectionTotal, rule.pageStyle, sectionTotal),
				doc_total: hfFormatPageNum(meta.totalPages, rule.pageStyle, meta.totalPages),
				date: hfFormatDate(rule.dateFormat, rule.date),
				bates: hfFormatBates(rule.bates, rule.bates.start + appliedOrder * rule.bates.step),
				title: hfState.docTitle || "",
				filename: fileName || hfState.docTitle || "",
			},
		};
	};
	const hfShowTip = (clientX, clientY, text) => {
		if (!hfState.tipEl) {
			const tip = document.createElement("div");
			tip.className = "edit-hf-tip";
			document.body.append(tip);
			hfState.tipEl = tip;
		}
		hfState.tipEl.textContent = text;
		hfState.tipEl.style.left = `${clientX + 14}px`;
		hfState.tipEl.style.top = `${clientY - 12}px`;
		hfState.tipEl.hidden = false;
	};
	const hfHideTip = () => {
		if (hfState.tipEl) hfState.tipEl.hidden = true;
	};
	const restoreHiddenArtwork = (pageIdx = null) => {
		if (pageIdx !== null) {
			const nodes = hfState.hiddenByPage.get(pageIdx);
			if (nodes) {
				for (const node of nodes) node.classList.remove("hf-editing-hidden");
				hfState.hiddenByPage.delete(pageIdx);
			}
			return;
		}
		for (const nodes of hfState.hiddenByPage.values()) {
			for (const node of nodes) node.classList.remove("hf-editing-hidden");
		}
		hfState.hiddenByPage.clear();
	};
	const hideManagedArtwork = (pageIdx, surface) => {
		restoreHiddenArtwork(pageIdx);
		if (!hfState.active || !hfState.draft?.id || !surface) return;
		const ids = hfState.managedObjects?.[hfState.draft.id]?.[String(pageIdx)];
		if (!ids?.length) return;
		const artwork = getSurfaceArtworkMap(surface);
		const list = [];
		for (const oid of ids) {
			const entry = artwork.get(String(oid));
			if (entry?.node && entry.node.isConnected) {
				entry.node.classList.add("hf-editing-hidden");
				list.push(entry.node);
			}
		}
		if (list.length) hfState.hiddenByPage.set(pageIdx, list);
	};
	const hfPopulateRuleSelect = selectedID => {
		const hasRules = hfState.rules.length > 0;
		ui.optRuleRow.hidden = !hasRules;
		ui.removeAll.hidden = hfState.rules.length < 2;
		if (!hasRules) return;
		const frag = document.createDocumentFragment();
		for (let i = 0; i < hfState.rules.length; i++) {
			const r = hfState.rules[i];
			const tag = r.pages ? ` (${r.pages})` : "";
			frag.append(new Option(r.name || `规则${i + 1}${tag}`, r.id));
		}
		if (!selectedID) frag.append(new Option("新建规则", ""));
		ui.ruleSelect.replaceChildren(frag);
		ui.ruleSelect.value = selectedID || "";
	};
	const syncBarControls = () => {
		if (!hfState.draft) return;
		const rule = hfState.draft;
		const band = hfBandObj();
		ui.lineStyle.value = band.line.style || "none";
		ui.lineStyle.title = hfState.activeBand === "footer" ? "页脚边线" : "页眉边线";
		ui.rangeMode.value = rule.rangeMode;
		ui.rangeMode.title = rule.rangeMode === "custom" && rule.pages.trim() ? `指定页码：${rule.pages.trim()}` : "范围";
		ui.removeRule.disabled = !rule.id && !hfBandHasContent(rule.header, rule) && !hfBandHasContent(rule.footer, rule);
	};
	const syncOptionsDialog = () => {
		if (!hfState.draft) return;
		const rule = hfState.draft;
		hfPopulateRuleSelect(rule.id);
		for (const btn of ui.optTabs) btn.dataset.selected = String(btn.dataset.hfOptTab === hfState.optTab);
		ui.optNumbering.hidden = hfState.optTab !== "numbering";
		ui.optLayout.hidden = hfState.optTab !== "layout";
		ui.pageStart.value = String(rule.pageStart);
		ui.pageStyle.value = rule.pageStyle;
		const fmt = rule.dateFormat || "2006-01-02";
		if (![...ui.dateFormat.options].some(o => o.value === fmt)) ui.dateFormat.append(new Option(fmt, fmt));
		ui.dateFormat.value = fmt;
		ui.batesPrefix.value = rule.bates.prefix;
		ui.batesSuffix.value = rule.bates.suffix;
		ui.batesDigits.value = String(rule.bates.digits);
		ui.batesStart.value = String(rule.bates.start);
		ui.batesStep.value = String(rule.bates.step);
		ui.batesSample.value = hfFormatBates(rule.bates, rule.bates.start);
		for (const btn of ui.optScopes) btn.dataset.selected = String(btn.dataset.hfScope === hfState.optScope);
		const curPage = getState().pageIndex || 0;
		const hM = hfResolveBandMetrics(rule.header, curPage);
		const fM = hfResolveBandMetrics(rule.footer, curPage);
		const targetBand = hfState.optScope === "footer" ? rule.footer : rule.header;
		const targetM = hfState.optScope === "footer" ? fM : hM;
		const customRange = rule.rangeMode === "custom";
		ui.optRangeMode.value = rule.rangeMode;
		ui.optPages.disabled = !customRange;
		if (document.activeElement !== ui.optPages) ui.optPages.value = customRange ? rule.pages : "";
		ui.optOverlap.value = rule.overlap || "overlay";
		ui.optDiffFirst.checked = Boolean(rule.differentFirst);
		ui.optDiffOddEven.checked = Boolean(rule.differentOddEven);
		if (document.activeElement !== ui.headerOffset) ui.headerOffset.value = String(hM.edge);
		if (document.activeElement !== ui.footerOffset) ui.footerOffset.value = String(fM.edge);
		applyDisabled(ui.headerOffset, hfState.optScope === "footer");
		applyDisabled(ui.footerOffset, hfState.optScope === "header");
		if (document.activeElement !== ui.marginLeft) ui.marginLeft.value = String(targetM.ml);
		if (document.activeElement !== ui.marginRight) ui.marginRight.value = String(targetM.mr);
		if (document.activeElement !== ui.opacity) ui.opacity.value = String(targetBand.opacityPct);
		ui.parity.value = rule.parity;
	};
	const resolvePreviewFontFamily = band => {
		const fc = band.fontChoice;
		if (!fc) return "sans-serif";
		if (fc.embedded) {
			const docID = fc.id.slice(9);
			const face = getState().svgFonts?.get(docID);
			if (face?.family) return `"${face.family}", "${fc.name}", sans-serif`;
		}
		return fc.name ? `"${fc.name}", sans-serif` : "sans-serif";
	};
	const applyStyleToSlotNode = (node, band) => {
		const sizePx = Math.max(6, (band.sizePt || 9) * HF_PT_TO_MM * PX_PER_MM);
		node.style.fontSize = `${sizePx.toFixed(2)}px`;
		node.style.fontFamily = resolvePreviewFontFamily(band);
		node.style.color = band.color || "#5a626a";
		node.style.fontWeight = band.bold ? "700" : "400";
		node.style.fontStyle = band.italic ? "italic" : "normal";
		node.style.textDecoration = band.underline ? "underline" : "none";
		node.style.opacity = String(Math.max(0.05, Math.min(1, (band.opacityPct || 100) / 100)));
	};
	const applyRuleLineStyle = (node, band, x1Px, widthPx, centerYPx, visible) => {
		const style = band.line.style || "none";
		if (!visible || style === "none" || widthPx <= 0) {
			node.hidden = true;
			return 0;
		}
		const lwPx = Math.max(1, Math.max(0.05, (band.line.widthPt || 0.7) * HF_PT_TO_MM) * PX_PER_MM);
		const color = band.line.color || "#b4bcc4";
		node.hidden = false;
		node.style.left = `${x1Px.toFixed(1)}px`;
		node.style.width = `${widthPx.toFixed(1)}px`;
		node.style.opacity = String(Math.max(0.05, Math.min(1, (band.opacityPct || 100) / 100)));
		node.style.borderTop = "none";
		node.style.borderBottom = "none";
		if (style === "double") {
			const sepPx = Math.max(0.6 * PX_PER_MM, lwPx * 2.4);
			const totalH = sepPx + lwPx;
			node.style.height = `${Math.max(0, sepPx - lwPx).toFixed(2)}px`;
			node.style.top = `${(centerYPx - totalH / 2).toFixed(1)}px`;
			node.style.borderTop = `${lwPx.toFixed(2)}px solid ${color}`;
			node.style.borderBottom = `${lwPx.toFixed(2)}px solid ${color}`;
			return totalH;
		}
		node.style.height = "0px";
		node.style.top = `${(centerYPx - lwPx / 2).toFixed(1)}px`;
		node.style.borderTop = `${lwPx.toFixed(2)}px ${style === "dashed" ? "dashed" : "solid"} ${color}`;
		return lwPx;
	};
	const updateLayerVisuals = (pageIdx, entry, meta) => {
		if (!hfState.draft || !entry) return;
		const rule = hfState.draft;
		const rangeMeta = meta || hfBuildRangeMeta(rule);
		const hM = hfResolveBandMetrics(rule.header, pageIdx);
		const fM = hfResolveBandMetrics(rule.footer, pageIdx);
		const activeM = hfState.activeBand === "footer" ? fM : hM;
		const pw = hM.w, phPx = hM.h * PX_PER_MM, lineGapPx = HF_LINE_GAP_MM * PX_PER_MM;
		const ctx = hfPageContext(pageIdx, rangeMeta);
		const bandData = [
			{ key: "header", band: rule.header, m: hM, box: entry.headerBand, line: entry.headerLine, slots: entry.headerSlots, hasText: false, leftPx: 0, availPx: 0 },
			{ key: "footer", band: rule.footer, m: fM, box: entry.footerBand, line: entry.footerLine, slots: entry.footerSlots, hasText: false, leftPx: 0, availPx: 0 },
		];
		for (const item of bandData) {
			item.availPx = Math.max(24, (pw - item.m.ml - item.m.mr) * PX_PER_MM);
			item.leftPx = item.m.ml * PX_PER_MM;
			item.box.style.left = `${item.leftPx.toFixed(1)}px`;
			item.box.style.width = `${item.availPx.toFixed(1)}px`;
			item.box.classList.toggle("is-active", ctx.applied && hfState.activeBand === item.key);
			item.box.classList.toggle("is-skipped", !ctx.applied);
			if (item.key === "header") {
				item.box.style.top = `${(item.m.edge * PX_PER_MM).toFixed(1)}px`;
				item.box.style.bottom = "";
			} else {
				item.box.style.bottom = `${(item.m.edge * PX_PER_MM).toFixed(1)}px`;
				item.box.style.top = "";
			}
			const slotModel = item.band[ctx.pageType];
			const slotActive = {};
			for (const sk of ["left", "center", "right"]) {
				const node = item.slots[sk];
				node.dataset.pageType = ctx.pageType;
				node.contentEditable = ctx.applied ? "plaintext-only" : "false";
				applyStyleToSlotNode(node, item.band);
				const rawVal = slotModel[sk] || "";
				const isFocused = document.activeElement === node;
				if (!isFocused) {
					const shown = ctx.applied ? hfExpandTemplate(rawVal, ctx.vars) : "";
					if (node.textContent !== shown) node.textContent = shown;
				}
				const nonEmpty = Boolean((isFocused ? node.textContent : rawVal).trim());
				if (nonEmpty) item.hasText = true;
				slotActive[sk] = nonEmpty || isFocused;
				node.classList.toggle("is-empty", !nonEmpty);
			}
			const fontPx = (item.band.sizePt || 9) * HF_PT_TO_MM * PX_PER_MM;
			const sideW = Math.min(Math.floor(item.availPx * 0.2), Math.max(44, Math.ceil(fontPx * 2.4)));
			let cols = "repeat(3, minmax(0, 1fr))";
			if (slotActive.center && !slotActive.left && !slotActive.right) cols = `${sideW}px minmax(0, 1fr) ${sideW}px`;
			else if ((slotActive.left || slotActive.right) && !slotActive.center) cols = `minmax(0, 1fr) ${sideW}px minmax(0, 1fr)`;
			item.box.style.gridTemplateColumns = cols;
		}
		const heights = bandData.map(item => Math.max(item.box.offsetHeight || 0, (item.band.sizePt || 9) * HF_PT_TO_MM * 1.2 * PX_PER_MM));
		let headerGuideY = (hM.edge + Math.max(5, (rule.header.sizePt || 9) * HF_PT_TO_MM * 1.6)) * PX_PER_MM;
		let footerGuideY = phPx - (fM.edge + Math.max(5, (rule.footer.sizePt || 9) * HF_PT_TO_MM * 1.6)) * PX_PER_MM;
		for (let i = 0; i < bandData.length; i++) {
			const item = bandData[i], boxH = heights[i];
			if (item.key === "header") {
				const topPx = item.m.edge * PX_PER_MM;
				const lineY = item.hasText ? topPx + boxH + lineGapPx : topPx;
				const lineH = applyRuleLineStyle(item.line, item.band, item.leftPx, item.availPx, lineY, ctx.applied);
				headerGuideY = Math.max(topPx + boxH + 6, lineH > 0 ? lineY + lineH / 2 + 4 : 0);
			} else {
				const bottomPx = item.m.edge * PX_PER_MM;
				const textTopPx = phPx - bottomPx - boxH;
				const lineY = item.hasText ? textTopPx - lineGapPx : phPx - bottomPx;
				const lineH = applyRuleLineStyle(item.line, item.band, item.leftPx, item.availPx, lineY, ctx.applied);
				footerGuideY = Math.min(textTopPx - 6, lineH > 0 ? lineY - lineH / 2 - 4 : Infinity);
			}
		}
		headerGuideY = Math.min(phPx * 0.48, Math.max(12, headerGuideY));
		footerGuideY = Math.max(phPx * 0.52, Math.min(phPx - 12, footerGuideY));
		entry.guideHTop.style.top = `${headerGuideY.toFixed(1)}px`;
		entry.guideHBot.style.top = `${footerGuideY.toFixed(1)}px`;
		entry.guideVLeft.style.left = `${(activeM.ml * PX_PER_MM).toFixed(1)}px`;
		entry.guideVRight.style.left = `${((pw - activeM.mr) * PX_PER_MM).toFixed(1)}px`;
		entry.veil.style.top = `${headerGuideY.toFixed(1)}px`;
		entry.veil.style.height = `${Math.max(0, footerGuideY - headerGuideY).toFixed(1)}px`;
	};
	const pruneDisconnectedLayers = () => {
		for (const [pageIdx, entry] of hfState.layers) {
			if (!entry.layer.isConnected) {
				hfState.layers.delete(pageIdx);
				hfState.hiddenByPage.delete(pageIdx);
			}
		}
	};
	const refreshAllLayers = () => {
		if (!hfState.draft) return;
		pruneDisconnectedLayers();
		const meta = hfBuildRangeMeta(hfState.draft);
		for (const [pageIdx, entry] of hfState.layers) updateLayerVisuals(pageIdx, entry, meta);
	};
	const startGuideDrag = (event, guide, pageIdx, surface) => {
		event.preventDefault();
		event.stopPropagation();
		const { w: pw, h: ph } = hfPageDims(pageIdx);
		const rect = surface.getBoundingClientRect();
		if (!(rect.width > 0 && rect.height > 0)) return;
		const rot = getState().rotation || 0;
		const pageBox = { width: pw, height: ph };
		const startPt = pagePoint(event.clientX, event.clientY, rect, pageBox, rot);
		const target = event.currentTarget;
		const pointerId = event.pointerId;
		try { target.setPointerCapture?.(pointerId); } catch {}
		target.classList.add("is-dragging");
		const initH = hfResolveBandMetrics(hfState.draft.header, pageIdx).edge;
		const initF = hfResolveBandMetrics(hfState.draft.footer, pageIdx).edge;
		const activeM = hfResolveBandMetrics(hfBandObj(), pageIdx);
		const initL = activeM.ml, initR = activeM.mr;
		const snap = v => Math.round(v * 2) / 2;
		let finished = false;
		const onMove = ev => {
			if (finished || ev.pointerId !== pointerId) return;
			if (!hfState.draft) { onUp(); return; }
			if (ev.pointerType !== "touch" && typeof ev.buttons === "number" && (ev.buttons & 1) === 0) {
				onUp();
				return;
			}
			const curPt = pagePoint(ev.clientX, ev.clientY, rect, pageBox, rot);
			const dx = curPt.x - startPt.x, dy = curPt.y - startPt.y;
			if (guide === "header") {
				const next = snap(Math.max(2, Math.min(ph * 0.42, initH + dy)));
				hfState.draft.header.edgeOffset = next;
				hfShowTip(ev.clientX, ev.clientY, `顶距 ${next.toFixed(1)} mm`);
			} else if (guide === "footer") {
				const next = snap(Math.max(2, Math.min(ph * 0.42, initF - dy)));
				hfState.draft.footer.edgeOffset = next;
				hfShowTip(ev.clientX, ev.clientY, `底距 ${next.toFixed(1)} mm`);
			} else if (guide === "left") {
				const next = snap(Math.max(2, Math.min(pw * 0.42, initL + dx)));
				if (!hfState.footerStyleCustom) hfState.draft.header.marginLeft = hfState.draft.footer.marginLeft = next;
				else hfBandObj().marginLeft = next;
				hfShowTip(ev.clientX, ev.clientY, `左距 ${next.toFixed(1)} mm`);
			} else if (guide === "right") {
				const next = snap(Math.max(2, Math.min(pw * 0.42, initR - dx)));
				if (!hfState.footerStyleCustom) hfState.draft.header.marginRight = hfState.draft.footer.marginRight = next;
				else hfBandObj().marginRight = next;
				hfShowTip(ev.clientX, ev.clientY, `右距 ${next.toFixed(1)} mm`);
			}
			refreshAllLayers();
		};
		const onVisibility = () => {
			if (document.hidden) onUp();
		};
		const onUp = ev => {
			if (finished) return;
			if (ev && (ev.type === "pointerup" || ev.type === "pointercancel") && typeof ev.pointerId === "number" && ev.pointerId !== pointerId) return;
			finished = true;
			try {
				if (target.hasPointerCapture?.(pointerId)) target.releasePointerCapture(pointerId);
			} catch {}
			target.classList.remove("is-dragging");
			target.removeEventListener("lostpointercapture", onUp);
			window.removeEventListener("pointermove", onMove, true);
			window.removeEventListener("pointerup", onUp, true);
			window.removeEventListener("pointercancel", onUp, true);
			window.removeEventListener("blur", onUp);
			document.removeEventListener("visibilitychange", onVisibility);
			hfHideTip();
			if (hfState.draft) {
				updatePendingChanges();
				if (panel.open) syncOptionsDialog();
			}
		};
		target.addEventListener("lostpointercapture", onUp);
		window.addEventListener("pointermove", onMove, true);
		window.addEventListener("pointerup", onUp, true);
		window.addEventListener("pointercancel", onUp, true);
		window.addEventListener("blur", onUp);
		document.addEventListener("visibilitychange", onVisibility);
	};
	const captureSlotCaret = node => {
		const sel = window.getSelection();
		if (!sel || sel.rangeCount === 0 || !node.contains(sel.anchorNode)) return;
		const range = sel.getRangeAt(0);
		const pre = document.createRange();
		pre.selectNodeContents(node);
		pre.setEnd(range.startContainer, range.startOffset);
		const start = pre.toString().length;
		pre.setEnd(range.endContainer, range.endOffset);
		hfState.savedCaret = { node, start, end: pre.toString().length };
	};
	const placeSlotCaret = (node, offset) => {
		const sel = window.getSelection();
		if (!sel) return;
		const textNode = node.firstChild;
		const range = document.createRange();
		if (textNode && textNode.nodeType === 3) {
			range.setStart(textNode, Math.min(textNode.textContent.length, Math.max(0, offset)));
		} else {
			range.selectNodeContents(node);
			range.collapse(false);
		}
		range.collapse(true);
		sel.removeAllRanges();
		sel.addRange(range);
		hfState.savedCaret = { node, start: offset, end: offset };
	};
	const createLayerForSurface = (pageIdx, surface, meta) => {
		const layer = document.createElement("div");
		layer.className = "edit-hf-layer";
		const stop = ev => ev.stopPropagation();
		layer.addEventListener("pointerdown", stop);
		layer.addEventListener("mousedown", stop);
		layer.addEventListener("click", stop);
		const veil = document.createElement("div");
		veil.className = "edit-hf-veil";
		const makeGuide = (cls, type) => {
			const node = document.createElement("div");
			node.className = cls;
			node.addEventListener("pointerdown", ev => startGuideDrag(ev, type, pageIdx, surface));
			return node;
		};
		const guideHTop = makeGuide("edit-hf-guide-h", "header");
		const guideHBot = makeGuide("edit-hf-guide-h", "footer");
		const guideVLeft = makeGuide("edit-hf-guide-v", "left");
		const guideVRight = makeGuide("edit-hf-guide-v", "right");
		const buildBand = bandKey => {
			const bandEl = document.createElement("div");
			bandEl.className = `edit-hf-band is-${bandKey}`;
			const lineEl = document.createElement("div");
			lineEl.className = "edit-hf-ruleline";
			lineEl.hidden = true;
			const placeholders = { left: "左侧", center: bandKey === "header" ? "页眉" : "页脚", right: "右侧" };
			const slots = {};
			for (const slotKey of ["left", "center", "right"]) {
				const slotEl = document.createElement("div");
				slotEl.className = "edit-hf-slot is-empty";
				slotEl.dataset.band = bandKey;
				slotEl.dataset.slot = slotKey;
				slotEl.dataset.placeholder = placeholders[slotKey];
				slotEl.spellcheck = false;
				slotEl.addEventListener("focus", () => {
					const pType = slotEl.dataset.pageType || "normal";
					hfState.activeBand = bandKey;
					hfState.activeSlotKey = slotKey;
					hfState.activeSlotEl = slotEl;
					const raw = hfBandObj(bandKey)[pType][slotKey] || "";
					if (slotEl.textContent !== raw) slotEl.textContent = raw;
					slotEl.classList.toggle("is-empty", !raw.trim());
					updateObjectControls(null, true);
					refreshAllLayers();
				});
				slotEl.addEventListener("input", () => {
					const pType = slotEl.dataset.pageType || "normal";
					const val = slotEl.textContent.replace(/\r\n?/g, "\n");
					hfBandObj(bandKey)[pType][slotKey] = val;
					slotEl.classList.toggle("is-empty", !val.trim());
					captureSlotCaret(slotEl);
					refreshAllLayers();
					syncBarControls();
					updatePendingChanges();
				});
				slotEl.addEventListener("keyup", () => captureSlotCaret(slotEl));
				slotEl.addEventListener("mouseup", () => captureSlotCaret(slotEl));
				slotEl.addEventListener("blur", () => {
					captureSlotCaret(slotEl);
					refreshAllLayers();
				});
				slotEl.addEventListener("keydown", ev => {
					if (ev.key === "Escape") {
						ev.preventDefault();
						ev.stopPropagation();
						close();
					} else if (ev.key === "Tab") {
						ev.preventDefault();
						ev.stopPropagation();
						const order = [
							["header", "left"], ["header", "center"], ["header", "right"],
							["footer", "left"], ["footer", "center"], ["footer", "right"],
						];
						const idx = order.findIndex(([b, s]) => b === bandKey && s === slotKey);
						const next = order[(idx + (ev.shiftKey ? -1 : 1) + order.length) % order.length];
						locateBand(next[0], next[1], pageIdx);
					} else if ((ev.ctrlKey || ev.metaKey) && !ev.altKey && !ev.shiftKey) {
						const formatKey = { b: "bold", i: "italic", u: "underline" }[ev.key.toLowerCase()];
						if (formatKey) {
							ev.preventDefault();
							ev.stopPropagation();
							controller.toggleFormat(formatKey);
						}
					}
				});
				bandEl.append(slotEl);
				slots[slotKey] = slotEl;
			}
			layer.append(lineEl, bandEl);
			return { bandEl, lineEl, slots };
		};
		layer.append(veil, guideVLeft, guideVRight, guideHTop, guideHBot);
		const header = buildBand("header");
		const footer = buildBand("footer");
		surface.append(layer);
		const entry = {
			layer,
			surface,
			veil,
			guideHTop,
			guideHBot,
			guideVLeft,
			guideVRight,
			headerBand: header.bandEl,
			headerLine: header.lineEl,
			headerSlots: header.slots,
			footerBand: footer.bandEl,
			footerLine: footer.lineEl,
			footerSlots: footer.slots,
		};
		hfState.layers.set(pageIdx, entry);
		hideManagedArtwork(pageIdx, surface);
		updateLayerVisuals(pageIdx, entry, meta);
		return entry;
	};
	const syncSurfaceLayer = (pageIdx, surface, meta = null) => {
		if (!hfState.active || !surface) return;
		const existing = hfState.layers.get(pageIdx);
		if (existing && existing.surface === surface && existing.layer.isConnected) {
			hideManagedArtwork(pageIdx, surface);
			updateLayerVisuals(pageIdx, existing, meta);
		} else {
			existing?.layer.remove();
			createLayerForSurface(pageIdx, surface, meta);
		}
	};
	const mountVisibleSurfaces = () => {
		if (!hfState.active || !hfState.draft) return;
		pruneDisconnectedLayers();
		const state = getState();
		const meta = hfBuildRangeMeta(hfState.draft);
		const nodes = state.pageWindow?.nodes;
		if (nodes && nodes.size) {
			for (const [idx, shell] of nodes) {
				const surface = shell?._surface || shell?.querySelector(":scope > .page-surface");
				if (surface && surface.querySelector(":scope > .ofd-svg")) syncSurfaceLayer(idx, surface, meta);
			}
			return;
		}
		const pageCount = state.doc?.pageCount || 0;
		const start = Math.max(0, state.pageIndex || 0);
		const end = Math.min(pageCount, start + (state.pageLayout || 1));
		for (let i = start; i < end; i++) {
			const shell = pageView.pageShell(i);
			const surface = shell?._surface || shell?.querySelector(":scope > .page-surface");
			if (surface) syncSurfaceLayer(i, surface, meta);
		}
	};
	const clearLayers = () => {
		for (const entry of hfState.layers.values()) entry.layer.remove();
		hfState.layers.clear();
		hfState.activeSlotEl = null;
		restoreHiddenArtwork();
		hfHideTip();
	};
	const scrollBandIntoView = (pageIdx, bandKey) => {
		const entry = hfState.layers.get(pageIdx);
		const viewer = el.viewerPanel;
		const box = bandKey === "footer" ? entry?.footerBand : entry?.headerBand;
		if (!box || !viewer) return;
		const vRect = viewer.getBoundingClientRect();
		const bRect = box.getBoundingClientRect();
		const pad = 44;
		if (bRect.top < vRect.top + pad || bRect.bottom > vRect.bottom - pad) {
			const targetTop = bandKey === "footer"
				? viewer.scrollTop + (bRect.bottom - vRect.bottom) + pad
				: viewer.scrollTop + (bRect.top - vRect.top) - pad;
			viewer.scrollTo({ top: Math.max(0, targetTop), behavior: "smooth" });
		}
	};
	const focusPageSlot = (pageIdx, bandKey = "header", slotKey = "center") => {
		const entry = hfState.layers.get(pageIdx);
		const node = (bandKey === "footer" ? entry?.footerSlots : entry?.headerSlots)?.[slotKey];
		if (!node || node.contentEditable === "false") return false;
		node.focus({ preventScroll: true });
		placeSlotCaret(node, node.textContent.length);
		return true;
	};
	const locateBand = (bandKey, slotKey = hfState.activeSlotKey || "center", pageIdx = getState().pageIndex || 0) => {
		if (!hfState.active || !hfState.draft) return;
		hfState.activeBand = bandKey === "footer" ? "footer" : "header";
		hfState.activeSlotKey = slotKey || "center";
		scrollBandIntoView(pageIdx, hfState.activeBand);
		if (!focusPageSlot(pageIdx, hfState.activeBand, hfState.activeSlotKey)) {
			updateObjectControls(null, true);
			refreshAllLayers();
		}
	};
	const close = () => {
		hfState.opening = false;
		if (!hfState.active) return;
		hfState.active = false;
		hfState.draft = null;
		hfState.initialSig = "";
		hfState.optSnapshot = null;
		hfState.savedCaret = null;
		clearLayers();
		if (panel.open) panel.close();
		group.hidden = true;
		updatePendingChanges();
		if (getState().editing) {
			updateObjectControls(null, true);
			if (!canvasEditor.input) canvasEditor.focus();
		}
	};
	const syncSavedResult = owner => {
		const res = getState().lastHeaderFooterResult;
		hfState.rules = Array.isArray(res?.rules) ? res.rules : [];
		hfState.managedObjects = res?.managedObjects && typeof res.managedObjects === "object" ? res.managedObjects : {};
		setManagedCache(owner, hfState.managedObjects);
	};
	const buildPayload = rule => {
		const convertBand = (band, needFont) => {
			const fc = needFont ? band.fontChoice : null;
			const docID = fc?.embedded ? fc.id.slice(9) : "";
			const hasLine = Boolean(band.line.style && band.line.style !== "none");
			return {
				normal: { ...band.normal },
				first: { ...band.first },
				even: { ...band.even },
				font: docID,
				size: Math.max(1, (band.sizePt || 9) * HF_PT_TO_MM),
				color: band.color || "#5a626a",
				bold: Boolean(band.bold),
				italic: Boolean(band.italic),
				underline: Boolean(band.underline),
				opacity: band.opacityPct >= 100 ? 0 : Math.max(0.01, Math.min(1, band.opacityPct / 100)),
				edgeOffset: Math.max(0, band.edgeOffset || 0),
				marginLeft: Math.max(0, band.marginLeft || 0),
				marginRight: Math.max(0, band.marginRight || 0),
				line: {
					style: band.line.style || "none",
					width: hasLine ? Math.max(0.05, (band.line.widthPt || 0.7) * HF_PT_TO_MM) : 0,
					color: hasLine ? (band.line.color || "#b4bcc4") : "",
				},
			};
		};
		const pages = rule.rangeMode === "current" ? String((hfState.anchorPageIndex || 0) + 1) : rule.rangeMode === "custom" ? rule.pages.trim() : "";
		const needHeaderFont = hfBandHasText(rule.header, rule);
		const needFooterFont = hfBandHasText(rule.footer, rule);
		const headerFont = needHeaderFont ? rule.header.fontChoice : null;
		const footerFont = needFooterFont ? rule.footer.fontChoice : null;
		const payload = {
			id: rule.id || "",
			name: rule.name || "",
			pages,
			parity: rule.parity || "all",
			differentFirst: Boolean(rule.differentFirst),
			differentOddEven: Boolean(rule.differentOddEven),
			header: convertBand(rule.header, needHeaderFont),
			footer: convertBand(rule.footer, needFooterFont),
			pageStart: Math.max(1, rule.pageStart || 1),
			pageStyle: rule.pageStyle || "arabic",
			dateFormat: rule.dateFormat || "2006-01-02",
			date: rule.date || "",
			filename: documentTab()?.state?.fileName || "",
			bates: {
				prefix: rule.bates.prefix || "",
				suffix: rule.bates.suffix || "",
				digits: Math.max(1, rule.bates.digits || 6),
				start: Math.max(1, rule.bates.start || 1),
				step: Math.max(1, rule.bates.step || 1),
			},
			overlap: rule.overlap || "overlay",
		};
		return { payload, headerFont, footerFont };
	};
	const draftSignature = rule => {
		if (!rule) return "";
		const { payload, headerFont, footerFont } = buildPayload(rule);
		return JSON.stringify([payload, headerFont?.id || "", footerFont?.id || ""]);
	};
	const hasChanges = () => {
		if (!hfState.active || !hfState.draft) return false;
		const rule = hfState.draft;
		if (!rule.id && !hfBandHasContent(rule.header, rule) && !hfBandHasContent(rule.footer, rule)) return false;
		return !hfState.initialSig || draftSignature(rule) !== hfState.initialSig;
	};
	const commit = async () => {
		if (!hfState.active || !hfState.draft || hfState.submitting || document.body.hasAttribute("data-busy")) return false;
		const rule = hfState.draft;
		if (!hfBandHasContent(rule.header, rule) && !hfBandHasContent(rule.footer, rule)) {
			if (rule.id) return await removeRule(rule.id);
			close();
			return true;
		}
		if (rule.id && hfState.initialSig && draftSignature(rule) === hfState.initialSig) {
			close();
			return true;
		}
		if (rule.rangeMode === "custom" && !rule.pages.trim()) {
			openOptionsDialog("layout", true);
			ui.optStatus.textContent = "请输入指定页码";
			return false;
		}
		const owner = documentTab();
		hfState.submitting = true;
		try {
			const { payload, headerFont, footerFont } = buildPayload(rule);
			let headerBytes = null, footerBytes = null;
			if (headerFont && !headerFont.embedded) headerBytes = await readTextFont(headerFont, owner);
			if (footerFont && !footerFont.embedded) {
				if (headerFont && !headerFont.embedded && (footerFont === headerFont || footerFont.id === headerFont.id)) {
					payload.footer.font = "__same_as_header__";
				} else {
					footerBytes = await readTextFont(footerFont, owner);
				}
			}
			if (!isForegroundDocument(owner) || !hfState.active) return false;
			const saved = await changeDocument("ofdgoHeaderFooterAction", null, "apply", JSON.stringify(payload), headerBytes, footerBytes);
			if (!saved || !isForegroundDocument(owner)) return false;
			syncSavedResult(owner);
			close();
			return true;
		} catch (err) {
			if (isForegroundDocument(owner)) setStatus(err.message);
			return false;
		} finally {
			hfState.submitting = false;
		}
	};
	const removeRule = async ruleID => {
		if (!hfState.active || hfState.submitting || document.body.hasAttribute("data-busy")) return false;
		const owner = documentTab();
		hfState.submitting = true;
		try {
			const saved = await changeDocument("ofdgoHeaderFooterAction", null, "remove", JSON.stringify({ ruleID: ruleID || "" }));
			if (!saved || !isForegroundDocument(owner)) return false;
			syncSavedResult(owner);
			close();
			return true;
		} finally {
			hfState.submitting = false;
		}
	};
	const applyStyleUpdate = mutator => {
		if (!hfState.active || !hfState.draft) return false;
		if (hfState.activeBand === "footer") hfState.footerStyleCustom = true;
		mutator(hfBandObj());
		if (hfState.activeBand === "header" && !hfState.footerStyleCustom) mutator(hfState.draft.footer);
		refreshAllLayers();
		updateObjectControls(null, true);
		updatePendingChanges();
		return true;
	};
	const insertTokenAtActiveSlot = token => {
		if (!hfState.active || !hfState.draft || !token) return;
		let target = hfState.activeSlotEl;
		if (!target || !target.isConnected || target.contentEditable === "false") {
			const entry = hfState.layers.get(getState().pageIndex || 0);
			target = (hfState.activeBand === "footer" ? entry?.footerSlots : entry?.headerSlots)?.[hfState.activeSlotKey || "center"];
			if (!target || target.contentEditable === "false") return;
		}
		const bandKey = target.dataset.band || hfState.activeBand;
		const slotKey = target.dataset.slot || hfState.activeSlotKey;
		const pType = target.dataset.pageType || "normal";
		const raw = hfBandObj(bandKey)[pType][slotKey] || "";
		let start = raw.length, end = raw.length;
		if (hfState.savedCaret?.node === target) {
			start = Math.min(raw.length, Math.max(0, hfState.savedCaret.start));
			end = Math.min(raw.length, Math.max(start, hfState.savedCaret.end));
		}
		const nextVal = raw.slice(0, start) + token + raw.slice(end);
		hfBandObj(bandKey)[pType][slotKey] = nextVal;
		target.focus({ preventScroll: true });
		target.textContent = nextVal;
		target.classList.toggle("is-empty", !nextVal.trim());
		placeSlotCaret(target, start + token.length);
		refreshAllLayers();
		syncBarControls();
		updatePendingChanges();
	};
	const captureOptSnapshot = () => {
		if (!hfState.optSnapshot && hfState.draft) {
			hfState.optSnapshot = {
				draft: cloneHFDraft(hfState.draft),
				footerStyleCustom: hfState.footerStyleCustom,
				initialSig: hfState.initialSig,
				anchorPageIndex: hfState.anchorPageIndex,
			};
		}
	};
	const cancelOptionsDialog = () => {
		if (hfState.optSnapshot) {
			restoreHiddenArtwork();
			hfState.draft = hfState.optSnapshot.draft;
			hfState.footerStyleCustom = hfState.optSnapshot.footerStyleCustom;
			hfState.initialSig = hfState.optSnapshot.initialSig;
			hfState.anchorPageIndex = hfState.optSnapshot.anchorPageIndex;
			hfState.optSnapshot = null;
			mountVisibleSurfaces();
			updateObjectControls(null, true);
			updatePendingChanges();
		}
		ui.optStatus.textContent = "";
		if (panel.open) panel.close();
	};
	const openOptionsDialog = (tab = hfState.optTab, focusPages = false) => {
		if (!hfState.active || !hfState.draft) return;
		captureOptSnapshot();
		if (tab === "numbering" || tab === "layout") hfState.optTab = tab;
		ui.optStatus.textContent = "";
		syncOptionsDialog();
		if (!panel.open) panel.showModal();
		if (focusPages && !ui.optPages.disabled) ui.optPages.focus();
	};
	const findManagedRuleForObject = (map, pageIdx, objID) => {
		if (!map) return "";
		const pageKey = String(pageIdx), oid = String(objID);
		for (const [rid, byPage] of Object.entries(map)) {
			if (byPage?.[pageKey]?.includes(oid)) return rid;
		}
		return "";
	};
	el.viewerPanel.addEventListener("pointerdown", ev => {
		if (!hfState.active || panel.open || ev.button !== 0 || hfState.submitting || document.body.hasAttribute("data-busy")) return;
		const rect = el.viewerPanel.getBoundingClientRect();
		const left = rect.left + (el.viewerPanel.clientLeft || 0), top = rect.top + (el.viewerPanel.clientTop || 0);
		if (ev.clientX < left || ev.clientX >= left + el.viewerPanel.clientWidth || ev.clientY < top || ev.clientY >= top + el.viewerPanel.clientHeight) return;
		const target = ev.target instanceof Element ? ev.target : ev.target?.parentElement;
		if (target?.closest(".edit-hf-band, .edit-hf-guide-h, .edit-hf-guide-v")) return;
		ev.preventDefault();
		ev.stopPropagation();
		void commit();
	}, true);
	const tryOpenFromSurfaceDblClick = (surface, pageIdx, clientX, clientY) => {
		if (hfState.active || hfState.opening) return false;
		const state = getState();
		if (!state.editing || !state.ready || document.body.hasAttribute("data-busy") || canvasEditor.input || canvasEditor.crop) return false;
		const pageInfo = pageView.pageInfo?.(pageIdx) || state.doc?.pages?.[pageIdx];
		if (!pageInfo || !surface) return false;
		const rect = surface.getBoundingClientRect();
		if (!(rect.width > 0 && rect.height > 0)) return false;
		const pt = pagePoint(clientX, clientY, rect, pageInfo, state.rotation || 0);
		const edgeZone = Math.min(24, pageInfo.height * 0.12);
		let band = "";
		if (pt.y <= edgeZone) band = "header";
		else if (pt.y >= pageInfo.height - edgeZone) band = "footer";
		if (!band) return false;
		const xRatio = pt.x / Math.max(1, pageInfo.width);
		const slot = xRatio < 0.34 ? "left" : xRatio > 0.66 ? "right" : "center";
		void controller.open("", band, slot, "", pageIdx);
		return true;
	};
	el.viewerPanel.addEventListener("dblclick", event => {
		const state = getState();
		if (hfState.active || hfState.opening || !state.editing || !state.ready || document.body.hasAttribute("data-busy") || formDialogOpen() || canvasEditor.input || canvasEditor.crop) return;
		const raw = event.target === el.viewerPanel ? document.elementFromPoint?.(event.clientX, event.clientY) : event.target;
		const target = raw instanceof Element ? raw : raw?.parentElement;
		if (!target || target.closest(".edit-hf-layer, .edit-table-control")) return;
		const shell = target.closest("[data-page-index]");
		const surface = target.closest(".page-surface") || shell?._surface || shell?.querySelector(":scope > .page-surface");
		if (!surface || !shell) return;
		const pageIdx = Number(shell.dataset.pageIndex);
		if (!Number.isInteger(pageIdx) || pageIdx < 0) return;
		const hitItem = canvasEditor.selected && canvasEditor.selected.index === pageIdx && !canvasEditor.selected.items ? canvasEditor.selected : null;
		if (hitItem) {
			void controller.tryOpenForObject(hitItem).then(opened => {
				if (!opened && !hfState.active && !hfState.opening && !canvasEditor.input) {
					tryOpenFromSurfaceDblClick(surface, pageIdx, event.clientX, event.clientY);
				}
			});
			return;
		}
		tryOpenFromSurfaceDblClick(surface, pageIdx, event.clientX, event.clientY);
	});
	ui.tokenSelect.addEventListener("change", () => {
		const token = ui.tokenSelect.value;
		ui.tokenSelect.value = "";
		if (token) insertTokenAtActiveSlot(token);
	});
	ui.ruleSelect.addEventListener("change", () => {
		const found = hfState.rules.find(r => r.id === ui.ruleSelect.value);
		restoreHiddenArtwork();
		hfState.draft = found ? hfNormalizeServerRule(found) : defaultHFRule();
		hfState.footerStyleCustom = Boolean(found);
		hfState.initialSig = draftSignature(hfState.draft);
		syncOptionsDialog();
		mountVisibleSurfaces();
		updateObjectControls(null, true);
		updatePendingChanges();
	});
	ui.ruleAdd.addEventListener("click", () => {
		restoreHiddenArtwork();
		hfState.draft = defaultHFRule();
		hfState.footerStyleCustom = false;
		hfState.initialSig = "";
		syncOptionsDialog();
		mountVisibleSurfaces();
		updateObjectControls(null, true);
		updatePendingChanges();
	});
	ui.lineStyle.addEventListener("change", () => {
		if (!hfState.draft) return;
		if (hfState.activeBand === "footer") hfState.footerStyleCustom = true;
		hfBandObj().line.style = ui.lineStyle.value || "none";
		updateObjectControls(null, true);
		refreshAllLayers();
		updatePendingChanges();
	});
	ui.rangeMode.addEventListener("change", () => {
		if (!hfState.draft) return;
		const nextMode = ui.rangeMode.value || "all";
		if (nextMode === "custom") captureOptSnapshot();
		if (nextMode === "current") hfState.anchorPageIndex = getState().pageIndex || 0;
		hfState.draft.rangeMode = nextMode;
		syncBarControls();
		refreshAllLayers();
		updatePendingChanges();
		if (nextMode === "custom") openOptionsDialog("layout", true);
	});
	ui.layoutAction.addEventListener("click", () => openOptionsDialog());
	ui.removeRule.addEventListener("click", () => {
		if (!hfState.draft) return;
		if (hfState.draft.id) {
			void removeRule(hfState.draft.id);
			return;
		}
		for (const band of [hfState.draft.header, hfState.draft.footer]) {
			band.normal = { left: "", center: "", right: "" };
			band.first = { left: "", center: "", right: "" };
			band.even = { left: "", center: "", right: "" };
			band.line.style = "none";
		}
		refreshAllLayers();
		updateObjectControls(null, true);
		updatePendingChanges();
	});
	ui.removeAll.addEventListener("click", () => {
		void removeRule("");
	});
	for (const btn of ui.optTabs) {
		btn.addEventListener("click", () => {
			hfState.optTab = btn.dataset.hfOptTab;
			syncOptionsDialog();
		});
	}
	for (const btn of ui.optScopes) {
		btn.addEventListener("click", () => {
			hfState.optScope = btn.dataset.hfScope;
			syncOptionsDialog();
		});
	}
	const syncOptInputs = ev => {
		if (!hfState.draft) return;
		const rule = hfState.draft;
		const src = ev?.target || null;
		ui.optStatus.textContent = "";
		rule.pageStart = Math.max(1, Math.trunc(Number(ui.pageStart.value) || 1));
		rule.pageStyle = ui.pageStyle.value || "arabic";
		rule.dateFormat = ui.dateFormat.value || "2006-01-02";
		rule.bates.prefix = ui.batesPrefix.value;
		rule.bates.suffix = ui.batesSuffix.value;
		rule.bates.digits = Math.max(1, Math.trunc(Number(ui.batesDigits.value) || 6));
		rule.bates.start = Math.max(1, Math.trunc(Number(ui.batesStart.value) || 1));
		rule.bates.step = Math.max(1, Math.trunc(Number(ui.batesStep.value) || 1));
		ui.batesSample.value = hfFormatBates(rule.bates, rule.bates.start);
		const prevMode = rule.rangeMode;
		rule.rangeMode = ui.optRangeMode.value || "all";
		if (src === ui.optRangeMode && rule.rangeMode === "current") hfState.anchorPageIndex = getState().pageIndex || 0;
		const customRange = rule.rangeMode === "custom";
		ui.optPages.disabled = !customRange;
		if (src === ui.optPages && customRange) {
			rule.pages = ui.optPages.value.trim();
		} else if (src === ui.optRangeMode && customRange && prevMode !== "custom") {
			ui.optPages.value = rule.pages;
			if (ev?.type === "change") ui.optPages.focus();
		}
		rule.overlap = ui.optOverlap.value || "overlay";
		rule.differentFirst = Boolean(ui.optDiffFirst.checked);
		rule.differentOddEven = Boolean(ui.optDiffOddEven.checked);
		rule.parity = ui.parity.value || "all";
		if (src === ui.headerOffset && hfState.optScope !== "footer") {
			const v = Number(ui.headerOffset.value);
			if (Number.isFinite(v) && v >= 0) rule.header.edgeOffset = Math.round(v * 10) / 10;
		}
		if (src === ui.footerOffset && hfState.optScope !== "header") {
			const v = Number(ui.footerOffset.value);
			if (Number.isFinite(v) && v >= 0) rule.footer.edgeOffset = Math.round(v * 10) / 10;
		}
		const applyBandMutator = fn => {
			if (hfState.optScope === "both") {
				fn(rule.header);
				fn(rule.footer);
			} else {
				hfState.footerStyleCustom = true;
				fn(hfState.optScope === "footer" ? rule.footer : rule.header);
			}
		};
		if (src === ui.marginLeft) {
			const v = Number(ui.marginLeft.value);
			if (Number.isFinite(v) && v >= 0) applyBandMutator(b => { b.marginLeft = Math.round(v * 10) / 10; });
		}
		if (src === ui.marginRight) {
			const v = Number(ui.marginRight.value);
			if (Number.isFinite(v) && v >= 0) applyBandMutator(b => { b.marginRight = Math.round(v * 10) / 10; });
		}
		if (src === ui.opacity) {
			const v = Number(ui.opacity.value);
			if (Number.isFinite(v)) applyBandMutator(b => { b.opacityPct = Math.max(1, Math.min(100, v || 100)); });
		}
		refreshAllLayers();
		syncBarControls();
		updatePendingChanges();
	};
	for (const input of [
		ui.pageStart, ui.pageStyle, ui.dateFormat, ui.batesPrefix, ui.batesSuffix,
		ui.batesDigits, ui.batesStart, ui.batesStep, ui.optRangeMode, ui.optPages,
		ui.optOverlap, ui.optDiffFirst, ui.optDiffOddEven,
		ui.headerOffset, ui.footerOffset, ui.marginLeft, ui.marginRight,
		ui.opacity, ui.parity,
	]) {
		input.addEventListener("input", syncOptInputs);
		input.addEventListener("change", syncOptInputs);
	}
	for (const input of [ui.headerOffset, ui.footerOffset, ui.marginLeft, ui.marginRight]) {
		input.addEventListener("blur", syncOptionsDialog);
	}
	ui.optCancel.addEventListener("click", cancelOptionsDialog);
	panel.addEventListener("cancel", ev => {
		ev.preventDefault();
		cancelOptionsDialog();
	});
	el.headerFooterForm.addEventListener("submit", ev => {
		ev.preventDefault();
		syncOptInputs();
		if (hfState.draft?.rangeMode === "custom" && !hfState.draft.pages.trim()) {
			ui.optStatus.textContent = "请输入指定页码";
			ui.optPages.focus();
			return;
		}
		hfState.optSnapshot = null;
		panel.close();
	});
	const controller = {
		isActive() { return hfState.active; },
		hasChanges,
		setDialogStatus(message) { ui.optStatus.textContent = message || ""; },
		close,
		commit,
		syncPageSurface: syncSurfaceLayer,
		syncAllSurfaces() {
			if (!hfState.active) return;
			syncBarControls();
			mountVisibleSurfaces();
		},
		syncToolbar(reset = false) {
			if (!hfState.active || !hfState.draft) return false;
			const state = getState();
			const band = hfBandObj();
			const disabled = !state.editing || !state.ready || state.exporting;
			el.editorImageGroup.hidden = true;
			el.editorTableGroup.hidden = true;
			group.hidden = false;
			ui.tokenSelect.disabled = disabled;
			ui.lineStyle.disabled = disabled;
			ui.rangeMode.disabled = disabled;
			ui.layoutAction.disabled = disabled;
			syncBarControls();
			if (disabled) ui.removeRule.disabled = true;
			fontPicker.setDisabled(disabled);
			sizePicker.setDisabled(disabled);
			applyDisabled(el.textColorButton, disabled);
			applyDisabled(el.textColor, disabled);
			for (const btn of textFormatButtons) {
				const key = btn.dataset.textFormat;
				const supported = key === "bold" || key === "italic" || key === "underline";
				applyDisabled(btn, disabled || !supported);
				btn.setAttribute("data-pressed", String(!disabled && supported && Boolean(band[key])));
			}
			if (ui.textBg) applyDisabled(ui.textBg, true);
			for (const ctrl of ui.paragraphControls) {
				applyDisabled(ctrl, true);
				if (ctrl.hasAttribute("data-pressed")) ctrl.setAttribute("data-pressed", "false");
			}
			const fc = band.fontChoice;
			const docID = fc?.embedded ? fc.id.slice(9) : "";
			const list = editorFonts(docID ? { font: docID, fontName: fc.name || docID } : null);
			state.textFonts = list;
			const selected = fc ? (list.find(f => f === fc || (f.embedded && fc.embedded && f.id === fc.id) || (!f.embedded && !fc.embedded && f.name === fc.name)) || list[0]) : list.find(f => !f.disabled) || list[0];
			if (!band.fontChoice && selected && !selected.disabled) {
				band.fontChoice = selected;
				if (!hfState.footerStyleCustom && hfState.activeBand === "header" && !hfState.draft.footer.fontChoice) {
					hfState.draft.footer.fontChoice = selected;
				}
			}
			fontPicker.setFonts(list, selected || null, false);
			sizePicker.setSize(displayPoints((band.sizePt || 9) * HF_PT_TO_MM), reset);
			el.textColor.classList.remove("mixed-color");
			el.textColor.dataset.mixed = "";
			if (reset || document.activeElement !== el.textColor) el.textColor.value = band.color || "#5a626a";
			syncColorIndicator(el.textColor);
			if (el.shapeGroupTitle.textContent !== "样式") el.shapeGroupTitle.textContent = "样式";
			if (el.shapeFillLabel.textContent !== "填充") el.shapeFillLabel.textContent = "填充";
			if (el.shapeStrokeLabel.textContent !== "边线") el.shapeStrokeLabel.textContent = "边线";
			applyDisabled(el.shapeFill, true);
			applyDisabled(el.shapeFillColor, true);
			el.shapeFill.setAttribute("data-pressed", "false");
			const hasLine = Boolean(band.line.style && band.line.style !== "none");
			const lineColor = band.line.color || "#b4bcc4";
			applyDisabled(el.shapeStroke, disabled);
			applyDisabled(el.shapeStrokeColor, disabled);
			el.shapeStroke.setAttribute("data-pressed", String(!disabled && hasLine));
			el.shapeStrokeColor.classList.remove("mixed-color");
			el.shapeStrokeColor.dataset.mixed = "";
			if (reset || document.activeElement !== el.shapeStrokeColor) el.shapeStrokeColor.value = lineColor;
			syncColorIndicator(el.shapeStrokeColor);
			applyDisabled(el.shapeWidth, disabled || !hasLine);
			el.shapeWidth.placeholder = "";
			if (reset || document.activeElement !== el.shapeWidth) el.shapeWidth.value = String(band.line.widthPt);
			return true;
		},
		handleShapeStyle(target) {
			if (!hfState.active || !hfState.draft) return false;
			const band = hfBandObj();
			if (hfState.activeBand === "footer") hfState.footerStyleCustom = true;
			if (target === el.shapeStroke) {
				band.line.style = band.line.style && band.line.style !== "none" ? "none" : "solid";
			} else if (target === el.shapeStrokeColor) {
				band.line.color = el.shapeStrokeColor.value || "#b4bcc4";
				if (!band.line.style || band.line.style === "none") band.line.style = "solid";
			} else if (target === el.shapeWidth) {
				const lw = Number(el.shapeWidth.value);
				if (!(lw > 0 && Number.isFinite(lw))) {
					el.shapeWidth.value = String(band.line.widthPt);
					return false;
				}
				band.line.widthPt = Math.max(0.1, Math.round(lw * 10) / 10);
			} else {
				return false;
			}
			refreshAllLayers();
			updateObjectControls(null, true);
			updatePendingChanges();
			return true;
		},
		applyFont(choice) {
			if (!choice || choice.disabled) return false;
			return applyStyleUpdate(b => { b.fontChoice = choice; });
		},
		applySize(sizePt) {
			if (!(sizePt > 0 && Number.isFinite(sizePt))) return false;
			return applyStyleUpdate(b => { b.sizePt = Math.round(sizePt * 10) / 10; });
		},
		applyColor(hex) {
			if (!hex) return false;
			return applyStyleUpdate(b => { b.color = hex; });
		},
		toggleFormat(key) {
			if (key !== "bold" && key !== "italic" && key !== "underline") return false;
			const next = !hfBandObj()[key];
			return applyStyleUpdate(b => { b[key] = next; });
		},
		async tryOpenForObject(item) {
			if (hfState.active || hfState.opening || !item || item.items) return false;
			const owner = documentTab();
			if (!owner) return false;
			const { w: pw, h: ph } = hfPageDims(item.index);
			const cx = (Number(item.x) || 0) + (Number(item.width) || 0) / 2;
			const cy = (Number(item.y) || 0) + (Number(item.height) || 0) / 2;
			let map = getManagedCache(owner);
			if (!map) {
				const zone = Math.min(48, ph * 0.25);
				if (cy > zone && cy < ph - zone) return false;
				hfState.opening = true;
				try {
					const res = await callTabWASM(owner, "ofdgoHeaderFooterAction", "list", "");
					if (!isForegroundDocument(owner)) return false;
					map = res?.managedObjects && typeof res.managedObjects === "object" ? res.managedObjects : {};
					setManagedCache(owner, map);
				} catch {
					return false;
				} finally {
					hfState.opening = false;
				}
			}
			const matchedRuleID = findManagedRuleForObject(map, item.index, item.id);
			if (!matchedRuleID) return false;
			const band = cy < ph / 2 ? "header" : "footer";
			const ratio = cx / pw;
			const slot = ratio < 0.34 ? "left" : ratio > 0.66 ? "right" : "center";
			void this.open("", band, slot, matchedRuleID, item.index);
			return true;
		},
		async open(presetRange = "", focusBand = "header", focusSlot = "center", preferRuleID = "", targetPageIdx = null) {
			const owner = documentTab();
			const state = getState();
			if (hfState.opening || !owner || !owner.state.editing || !owner.state.ready || document.body.hasAttribute("data-busy")) return;
			if (ensureLocalFonts) void ensureLocalFonts({ tab: owner, syncEditor: true }).then(() => { if (hfState.active) controller.syncToolbar(false); });
			const seq = ++hfState.loadSeq;
			hfState.opening = true;
			canvasEditor.setTool("");
			canvasEditor.clear?.();
			hfState.rules = [];
			hfState.managedObjects = {};
			hfState.docTitle = state.doc?.meta?.title || "";
			try {
				const res = await callTabWASM(owner, "ofdgoHeaderFooterAction", "list", "");
				if (seq !== hfState.loadSeq || !isForegroundDocument(owner)) return;
				hfState.rules = Array.isArray(res?.rules) ? res.rules : [];
				hfState.managedObjects = res?.managedObjects && typeof res.managedObjects === "object" ? res.managedObjects : {};
				setManagedCache(owner, hfState.managedObjects);
				if (res?.title) hfState.docTitle = res.title;
			} catch (err) {
				if (seq !== hfState.loadSeq || !isForegroundDocument(owner)) return;
				setStatus(err.message);
				return;
			} finally {
				if (seq === hfState.loadSeq) hfState.opening = false;
			}
			const matched = preferRuleID ? hfState.rules.find(r => r.id === preferRuleID) : null;
			if (presetRange || (!matched && !hfState.rules.length)) {
				hfState.draft = defaultHFRule(presetRange);
				hfState.footerStyleCustom = false;
			} else {
				hfState.draft = hfNormalizeServerRule(matched || hfState.rules[0]);
				hfState.footerStyleCustom = true;
			}
			let focusPage = Number.isInteger(targetPageIdx) && targetPageIdx >= 0 ? targetPageIdx : (state.pageIndex || 0);
			hfState.anchorPageIndex = focusPage;
			const meta = hfBuildRangeMeta(hfState.draft);
			if (meta.mode === "custom" && meta.pages.length && !meta.posMap.has(focusPage)) {
				focusPage = meta.pages[0];
				if (!hfState.layers.has(focusPage)) await pageView.renderPage(focusPage);
			}
			hfState.active = true;
			hfState.activeBand = focusBand === "footer" ? "footer" : "header";
			hfState.activeSlotKey = focusSlot || "center";
			hfState.initialSig = hfState.draft?.id ? draftSignature(hfState.draft) : "";
			mountVisibleSurfaces();
			locateBand(hfState.activeBand, hfState.activeSlotKey, focusPage);
		},
	};
	return controller;
}
