import { bindDropdownPointer, positionDropdown } from "./ofdgo_util.js";

export const DEFAULT_FONT_FAMILIES = [
	["DengXian", "等线"],
	["Microsoft YaHei", "微软雅黑"],
	["PingFang SC", "苹方-简", "苹方 简体"],
	["Noto Sans SC", "Noto Sans CJK SC"],
	["Source Han Sans SC", "Source Han Sans CN", "思源黑体", "思源黑体 CN"],
];

const DATABASE = "ofdgo";
const DATABASE_VERSION = 3;
const FACE_META_STORE = "faceMeta";
const FONT_BLOBS_STORE = "fontBlobs";
const FONT_READ_CACHE_LIMIT = 8;
const FONT_READ_CACHE_BYTES = 32 * 1024 * 1024;
const FONT_BLOB_CACHE_LIMIT = 64;
const FONT_BLOB_CACHE_BYTES = 128 * 1024 * 1024;
const SFNT_HEAD_PREFETCH = 8192;
const SFNT_MAX_FACES = 4096;
const SFNT_MAX_TABLES = 4096;
const SFNT_MAX_TABLE_BYTES = 4 * 1024 * 1024;
const FACE_BATCH_INVALIDATE = 24;
const FONT_STORE_BATCH = 16;
const USER_FONT_EAGER_LIMIT = 24;
const CONVERT_FONT_FALLBACK_LIMIT = 16;
const FONT_PICKER_VIRTUAL_THRESHOLD = 36;
const FONT_PICKER_OVERSCAN = 6;
const FONT_PICKER_DEFAULT_HEIGHT = 30;
const FONT_IMPORT_CONCURRENCY = 4;
const SHA256_WORKER_MIN_BYTES = 4096;
const SHA256_WORKER_IDLE_MS = 30000;
const BOLD_STYLE_RE = /\b(?:bold|semibold|demibold|extrabold|ultrabold|black|heavy)\b|粗体|加粗|特粗/i;
const ITALIC_STYLE_RE = /\b(?:italic|oblique)\b|斜体/i;
const utf8Encoder = new TextEncoder();
const utf16beDecoder = new TextDecoder("utf-16be");
const fontNormLabelCache = new WeakMap();
const fontSearchTextCache = new WeakMap();
const fontAliasesCache = new WeakMap();

function normalizeFontQueryText(value) {
	return String(value || "").normalize("NFKC").toLocaleLowerCase().replace(/\s+/g, " ").trim();
}

function getFontNormalizedLabel(font) {
	if (!font || typeof font !== "object") return "";
	const raw = font.menuFamily || font.fullName || font.name || "";
	const cached = fontNormLabelCache.get(font);
	if (cached && cached.raw === raw) return cached.norm;
	const norm = raw.normalize("NFKC").toLocaleLowerCase();
	fontNormLabelCache.set(font, { raw, norm });
	return norm;
}

function getFontSearchText(font) {
	if (!font || typeof font !== "object") return "";
	const namesLen = font.names?.length || 0;
	const sig = `${font.menuFamily || ""}\0${font.menuStyle || ""}\0${font.fullName || ""}\0${font.name || ""}\0${font.family || ""}\0${font.style || ""}\0${font.postscriptName || ""}\0${namesLen}`;
	const cached = fontSearchTextCache.get(font);
	if (cached && cached.sig === sig) return cached.text;
	const parts = [font.menuFamily, font.menuStyle, font.fullName, font.name, font.family, font.style, font.postscriptName];
	if (namesLen) parts.push(...font.names);
	const text = normalizeFontQueryText(parts.filter(Boolean).join(" "));
	fontSearchTextCache.set(font, { sig, text });
	return text;
}
const MAC_ROMAN_HIGH = [
	0x00C4, 0x00C5, 0x00C7, 0x00C9, 0x00D1, 0x00D6, 0x00DC, 0x00E1, 0x00E0, 0x00E2, 0x00E4, 0x00E3, 0x00E5, 0x00E7, 0x00E9, 0x00E8,
	0x00EA, 0x00EB, 0x00ED, 0x00EC, 0x00EE, 0x00EF, 0x00F1, 0x00F3, 0x00F2, 0x00F4, 0x00F6, 0x00F5, 0x00FA, 0x00F9, 0x00FB, 0x00FC,
	0x2020, 0x00B0, 0x00A2, 0x00A3, 0x00A7, 0x2022, 0x00B6, 0x00DF, 0x00AE, 0x00A9, 0x2122, 0x00B4, 0x00A8, 0x2260, 0x00C6, 0x00D8,
	0x221E, 0x00B1, 0x2264, 0x2265, 0x00A5, 0x00B5, 0x2202, 0x2211, 0x220F, 0x03C0, 0x222B, 0x00AA, 0x00BA, 0x03A9, 0x00E6, 0x00F8,
	0x00BF, 0x00A1, 0x00AC, 0x221A, 0x0192, 0x2248, 0x2206, 0x00AB, 0x00BB, 0x2026, 0x00A0, 0x00C0, 0x00C3, 0x00D5, 0x0152, 0x0153,
	0x2013, 0x2014, 0x201C, 0x201D, 0x2018, 0x2019, 0x00F7, 0x25CA, 0x00FF, 0x0178, 0x2044, 0x20AC, 0x2039, 0x203A, 0xFB01, 0xFB02,
	0x2021, 0x00B7, 0x201A, 0x201E, 0x2030, 0x00C2, 0x00CA, 0x00C1, 0x00CB, 0x00C8, 0x00CD, 0x00CE, 0x00CF, 0x00CC, 0x00D3, 0x00D4,
	0xF8FF, 0x00D2, 0x00DA, 0x00DB, 0x00D9, 0x0131, 0x02C6, 0x02DC, 0x00AF, 0x02D8, 0x02D9, 0x02DA, 0x00B8, 0x02DD, 0x02DB, 0x02C7,
];
const SHA256_K = [
	0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
	0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
	0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
	0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
	0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
	0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
	0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
	0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2,
];

export class FontPicker {
	constructor(input, toggle, list, onChange, onOpen, groupFonts) {
		Object.assign(this, {
			input, toggle, list, onChange, onOpen, groupFonts,
			fonts: [], groups: [], records: [], matches: [], options: new Map(),
			value: "", active: -1, open: false, selectedOption: null,
			virtualItemHeight: FONT_PICKER_DEFAULT_HEIGHT, virtualHeightMeasured: false,
			virtualRange: null, virtualFrame: 0,
			topSpacer: null, bottomSpacer: null,
		});
		input.addEventListener("input", () => this.show(input.value));
		input.addEventListener("focus", () => input.select());
		input.addEventListener("pointerdown", event => { if (event.button === 0 && !this.open) event.preventDefault(); });
		input.addEventListener("click", () => { if (!this.open) { input.focus(); input.select(); this.show(); } });
		input.addEventListener("keydown", event => this.keyDown(event));
		input.addEventListener("blur", () => {
			if (this.listPointer.isInteracting()) return;
			if (this.changing) {
				if (this.open) this.close();
				return;
			}
			this.commitExact();
			this.close();
		});
		toggle.addEventListener("pointerdown", event => event.preventDefault());
		toggle.addEventListener("click", () => {
			if (this.open) this.close();
			else { input.focus(); input.select(); this.show(); }
		});
		list.addEventListener("scroll", () => {
			if (!this.open || !this.matches || this.matches.length <= FONT_PICKER_VIRTUAL_THRESHOLD || this.virtualFrame) return;
			this.virtualFrame = requestAnimationFrame(() => {
				this.virtualFrame = 0;
				if (this.open) this.renderVirtualWindow(false);
			});
		}, { passive: true });
		this.listPointer = bindDropdownPointer(list, index => this.choose(index), () => {
			if (this.open && !this.input.disabled && document.activeElement !== this.input) this.input.focus({ preventScroll: true });
		});
		window.addEventListener("resize", () => { this.virtualHeightMeasured = false; this.close(); });
		window.addEventListener("blur", () => this.close());
	}

	setFonts(fonts, selected, preserve = false) {
		const open = preserve && this.open;
		if (!open) this.close();
		this.fonts = fonts;
		this.records = null;
		this.options.clear();
		this.groups = fonts.map((_, index) => [index]);
		this.names = new Map();
		for (const font of fonts) {
			const name = getFontNormalizedLabel(font);
			this.names.set(name, (this.names.get(name) || 0) + 1);
		}
		const key = font => font ? (font.richKey ? `r:${font.richKey}` : `${font.embedded ? "e" : font.file || ["stored", "upload"].includes(font.source) ? "u" : "s"}:${font.id ?? font.postscriptName ?? ""}`) : "";
		this.value = !fonts.length ? "" : selected === null ? "-1" : String(Math.max(0, fonts.findIndex(font => key(font) === key(selected))));
		if (open) {
			const active = this.matches[this.active]?.font;
			this.show(this.query, false);
			const index = active ? this.matches.findIndex(({ font }) => !font.disabled && key(font) === key(active)) : -1;
			if (index >= 0) this.activate(index);
		} else this.restore();
		if (this.groupFonts) this.grouping = this.groupFonts(fonts).then(groups => {
			if (this.fonts !== fonts) return;
			this.groups = groups;
			this.records = null;
			this.options.clear();
			this.names.clear();
			for (const group of groups) {
				const idx = group.find(i => !fonts[i].bold && !fonts[i].italic && !fonts[i].disabled) ?? group[0];
				const font = fonts[idx], name = getFontNormalizedLabel(font);
				this.names.set(name, (this.names.get(name) || 0) + 1);
			}
			if (this.open) {
				const active = this.matches[this.active]?.index;
				this.show(this.query, false);
				const index = this.matches.findIndex(({ group, font }) => group.includes(active) && !font.disabled);
				if (index >= 0) this.activate(index);
			}
			else this.restore();
		}).catch(() => {});
	}

	setDisabled(disabled) {
		const next = Boolean(disabled);
		if (this.input.disabled !== next) this.input.disabled = next;
		if (this.toggle.disabled !== next) this.toggle.disabled = next;
		this.input.parentElement?.classList.toggle("is-disabled", next);
		if (next && this.open) this.close();
	}

	restore() {
		const font = this.fonts[Number(this.value)];
		const value = font?.menuFamily || font?.fullName || font?.name || "";
		if (this.input.value !== value) {
			this.input.value = value;
			if (document.activeElement === this.input) this.input.select();
		}
		if (this.input.scrollLeft) this.input.scrollLeft = 0;
		const title = font ? [this.input.value, this.sourceLabel(font)].filter(Boolean).join(" · ") : "";
		if (this.input.title !== title) this.input.title = title;
	}

	sourceLabel(font) {
		const name = getFontNormalizedLabel(font);
		if ((this.names.get(name) || 0) < 2) return "";
		return font.embedded ? "内嵌" : font.file || ["stored", "upload"].includes(font.source) ? "上传" : "系统";
	}

	getOptionNode(font, index) {
		let option = this.options.get(index);
		if (!option) {
			option = document.createElement("div");
			option.className = "font-option";
			option.id = `${this.list.id}-${index}`;
			option.dataset.index = String(index);
			const name = document.createElement("span");
			name.textContent = font.menuFamily || font.fullName || font.name;
			option.append(name);
			const source = this.sourceLabel(font);
			if (source) {
				const label = document.createElement("span");
				label.className = "font-option-source";
				label.textContent = source;
				option.append(label);
			}
			option.title = [...new Set([font.fullName, font.name].filter(Boolean))].join(" · ");
			this.options.set(index, option);
		}
		option.setAttribute("data-disabled", String(Boolean(font.disabled)));
		return option;
	}

	renderVirtualWindow(force = false) {
		const total = this.matches.length;
		if (!total) {
			this.virtualRange = null;
			this.selectedOption = null;
			const empty = document.createElement("div");
			empty.className = "font-search-empty";
			empty.textContent = this.fonts.length ? "暂无匹配字体" : "暂无字体";
			this.list.replaceChildren(empty);
			return;
		}
		if (total <= FONT_PICKER_VIRTUAL_THRESHOLD) {
			this.virtualRange = { start: 0, end: total };
			const frag = document.createDocumentFragment();
			for (let i = 0; i < total; i++) {
				const { font, index } = this.matches[i];
				frag.append(this.getOptionNode(font, index));
			}
			this.list.replaceChildren(frag);
			this.syncSelectedOption();
			return;
		}
		const itemHeight = this.virtualItemHeight || FONT_PICKER_DEFAULT_HEIGHT;
		const viewHeight = this.list.clientHeight || 288;
		const maxScrollTop = Math.max(0, total * itemHeight - viewHeight);
		const scrollTop = Math.min(this.list.scrollTop || 0, maxScrollTop);
		const start = Math.min(Math.max(0, total - 1), Math.max(0, Math.floor(scrollTop / itemHeight) - FONT_PICKER_OVERSCAN));
		const visibleCount = Math.ceil(viewHeight / itemHeight);
		const end = Math.min(total, start + visibleCount + FONT_PICKER_OVERSCAN * 2);
		if (!force && this.virtualRange && this.virtualRange.start === start && this.virtualRange.end === end) {
			this.syncSelectedOption();
			return;
		}
		this.virtualRange = { start, end };
		if (!this.topSpacer) {
			this.topSpacer = document.createElement("div");
			this.topSpacer.style.pointerEvents = "none";
		}
		if (!this.bottomSpacer) {
			this.bottomSpacer = document.createElement("div");
			this.bottomSpacer.style.pointerEvents = "none";
		}
		this.topSpacer.style.height = `${start * itemHeight}px`;
		this.bottomSpacer.style.height = `${Math.max(0, total - end) * itemHeight}px`;
		const frag = document.createDocumentFragment();
		frag.append(this.topSpacer);
		let sampleNode = null;
		for (let i = start; i < end; i++) {
			const { font, index } = this.matches[i];
			const node = this.getOptionNode(font, index);
			if (!sampleNode) sampleNode = node;
			frag.append(node);
		}
		frag.append(this.bottomSpacer);
		this.list.replaceChildren(frag);
		if (!this.virtualHeightMeasured && sampleNode && this.open) {
			const measured = sampleNode.offsetHeight;
			if (measured >= 16 && measured <= 80) {
				this.virtualHeightMeasured = true;
				if (Math.abs(measured - this.virtualItemHeight) >= 1) {
					this.virtualItemHeight = measured;
					this.topSpacer.style.height = `${start * measured}px`;
					this.bottomSpacer.style.height = `${Math.max(0, total - end) * measured}px`;
				}
			}
		}
		this.syncSelectedOption();
	}

	syncSelectedOption() {
		const activeMatch = this.active >= 0 && this.active < this.matches.length ? this.matches[this.active] : null;
		const option = activeMatch ? this.options.get(activeMatch.index) : null;
		const connected = option && option.parentNode === this.list ? option : null;
		if (this.selectedOption !== connected) {
			this.selectedOption?.setAttribute("data-selected", "false");
			connected?.setAttribute("data-selected", "true");
			this.selectedOption = connected;
		}
	}

	show(query = "", load = true) {
		if (this.input.disabled) return;
		const queryChanged = this.query !== query;
		this.query = query;
		const terms = normalizeFontQueryText(query).split(" ").filter(Boolean);
		if (!this.records) this.records = this.groups.map(group => {
			let text = "";
			for (let i = 0; i < group.length; i++) {
				const part = getFontSearchText(this.fonts[group[i]]);
				if (part) text = text ? `${text} ${part}` : part;
			}
			return { group, text };
		});
		this.matches = this.records.filter(({ text }) => terms.every(term => text.includes(term))).map(({ group }) => {
			const index = group.find(index => !this.fonts[index].bold && !this.fonts[index].italic && !this.fonts[index].disabled) ?? group[0];
			return { font: this.fonts[index], index, group };
		});
		this.virtualRange = null;
		if (!this.open) this.list.showPopover();
		if (queryChanged) this.list.scrollTop = 0;
		this.open = true;
		this.position();
		if (!this.open) return;
		const selected = this.matches.findIndex(({ font, group }) => !font.disabled && group.includes(Number(this.value)));
		const target = selected < 0 ? this.matches.findIndex(({ font }) => !font.disabled) : selected;
		this.renderVirtualWindow(true);
		this.activate(target);
		if (load) this.onOpen?.();
	}

	position() {
		if (!this.open) return;
		if (!positionDropdown(this.list, this.input.parentElement)) this.close();
	}

	activate(index) {
		this.active = index;
		if (index >= 0 && index < this.matches.length && this.matches.length > FONT_PICKER_VIRTUAL_THRESHOLD) {
			const itemHeight = this.virtualItemHeight || FONT_PICKER_DEFAULT_HEIGHT;
			const itemTop = index * itemHeight;
			const itemBottom = itemTop + itemHeight;
			const viewTop = this.list.scrollTop;
			const viewHeight = this.list.clientHeight || 288;
			if (itemTop < viewTop) this.list.scrollTop = itemTop;
			else if (itemBottom > viewTop + viewHeight) this.list.scrollTop = Math.max(0, itemBottom - viewHeight);
			this.renderVirtualWindow(false);
		}
		this.syncSelectedOption();
		if (this.selectedOption) {
			this.selectedOption.scrollIntoView({ block: "nearest" });
		}
	}

	choose(index) {
		if (!this.fonts[index] || this.fonts[index].disabled) return;
		const prevValue = this.value;
		const nextValue = String(index);
		const changed = prevValue !== nextValue;
		this.value = nextValue;
		this.close();
		if (changed) {
			const rollback = () => {
				if (this.value === nextValue) {
					this.value = prevValue;
					this.restore();
				}
			};
			const task = this.changing = Promise.resolve(this.onChange()).then(ok => {
				if (ok === false) rollback();
				return ok;
			}, () => {
				rollback();
				return false;
			}).finally(() => { if (this.changing === task) this.changing = null; });
			return task;
		}
	}

	commitExact() {
		const value = this.input.value.trim().toLocaleLowerCase();
		const matches = font => font && !font.disabled
			&& [font.menuFamily, font.fullName, font.name, font.postscriptName, ...(font.names || [])].some(name => name?.toLocaleLowerCase() === value);
		const selected = Number(this.value);
		let index = matches(this.fonts[selected]) ? selected : -1;
		if (index < 0) index = this.fonts.findIndex(font => !font.embedded && matches(font));
		if (index < 0) index = this.fonts.findIndex(matches);
		if (index >= 0) return this.choose(index);
	}

	prepareCommit(event) {
		if (this.open && (!event || ![this.input, this.toggle, this.list].some(node => node.contains(event.target)))) {
			this.commitExact();
			this.close();
		}
		return this.changing;
	}

	close() {
		if (this.virtualFrame) {
			cancelAnimationFrame(this.virtualFrame);
			this.virtualFrame = 0;
		}
		this.listPointer?.reset();
		if (this.open) { this.open = false; this.list.hidePopover(); }
		this.restore();
	}

	keyDown(event) {
		if (event.isComposing || event.key === "Tab" && (event.ctrlKey || event.metaKey || event.altKey)) return;
		if (!["Escape", "Enter", "ArrowDown", "ArrowUp", "PageDown", "PageUp", "Tab"].includes(event.key)) return;
		event.stopPropagation();
		if (event.key === "Escape") {
			event.preventDefault();
			this.close();
		} else if (event.key === "Enter") {
			event.preventDefault();
			if (this.open && this.active >= 0) this.choose(this.matches[this.active].index);
			else { this.commitExact(); this.close(); }
		} else if (["ArrowDown", "ArrowUp", "PageDown", "PageUp"].includes(event.key)) {
			event.preventDefault();
			if (!this.open) { this.show(); return; }
			const direction = event.key === "ArrowDown" || event.key === "PageDown" ? 1 : -1;
			const step = event.key.startsWith("Page") ? Math.max(1, Math.floor((this.list.clientHeight || 288) / (this.virtualItemHeight || FONT_PICKER_DEFAULT_HEIGHT)) - 1) : 1;
			let next = -1;
			if (step > 1) {
				const start = Math.max(0, Math.min(this.matches.length - 1, (this.active < 0 ? 0 : this.active) + direction * step));
				for (let i = start; i >= 0 && i < this.matches.length; i += direction) {
					if (!this.matches[i].font.disabled) { next = i; break; }
				}
				if (next < 0) {
					for (let i = start - direction; i >= 0 && i < this.matches.length; i -= direction) {
						if (!this.matches[i].font.disabled) { next = i; break; }
					}
				}
			} else {
				for (let i = this.active + direction; i >= 0 && i < this.matches.length; i += direction) {
					if (!this.matches[i].font.disabled) { next = i; break; }
				}
			}
			if (next >= 0) this.activate(next);
		} else if (event.key === "Tab") { this.commitExact(); this.close(); }
	}
}

const WORD_FONT_SIZES = [
	{ label: "初号", points: 42 },
	{ label: "小初", points: 36 },
	{ label: "一号", points: 26 },
	{ label: "小一", points: 24 },
	{ label: "二号", points: 22 },
	{ label: "小二", points: 18 },
	{ label: "三号", points: 16 },
	{ label: "小三", points: 15 },
	{ label: "四号", points: 14 },
	{ label: "小四", points: 12 },
	{ label: "五号", points: 10.5 },
	{ label: "小五", points: 9 },
	{ label: "六号", points: 7.5 },
	{ label: "小六", points: 6.5 },
	{ label: "七号", points: 5.5 },
	{ label: "八号", points: 5 },
	{ label: "5", points: 5 },
	{ label: "5.5", points: 5.5 },
	{ label: "6.5", points: 6.5 },
	{ label: "7.5", points: 7.5 },
	{ label: "8", points: 8 },
	{ label: "9", points: 9 },
	{ label: "10", points: 10 },
	{ label: "10.5", points: 10.5 },
	{ label: "11", points: 11 },
	{ label: "12", points: 12 },
	{ label: "14", points: 14 },
	{ label: "16", points: 16 },
	{ label: "18", points: 18 },
	{ label: "20", points: 20 },
	{ label: "22", points: 22 },
	{ label: "24", points: 24 },
	{ label: "26", points: 26 },
	{ label: "28", points: 28 },
	{ label: "36", points: 36 },
	{ label: "48", points: 48 },
	{ label: "72", points: 72 },
];
const WORD_FONT_SIZE_BY_LABEL = new Map(WORD_FONT_SIZES.map(item => [item.label, item.points]));
const WORD_CHINESE_SIZES = WORD_FONT_SIZES.slice(0, 16);

export function parseTextSizePoints(text) {
	const raw = String(text ?? "").normalize("NFKC").trim();
	if (!raw) return null;
	if (WORD_FONT_SIZE_BY_LABEL.has(raw)) return WORD_FONT_SIZE_BY_LABEL.get(raw);
	const cleaned = raw.replace(/\s*(?:pt|磅)$/i, "");
	if (!/^(?:\d+(?:\.\d*)?|\.\d+)$/.test(cleaned)) return NaN;
	const value = Number(cleaned);
	return Number.isFinite(value) && value >= 1 ? value : NaN;
}

function formatTextSize(points) {
	if (!Number.isFinite(points)) return "";
	const matched = WORD_CHINESE_SIZES.find(item => Math.abs(item.points - points) < 1e-4);
	return matched ? matched.label : String(points);
}

export class SizePicker {
	constructor(input, toggle, list, onChange, onOpen) {
		Object.assign(this, { input, toggle, list, onChange, onOpen, value: "", active: -1, selectedOption: null, open: false, dirty: false, changing: null, rendered: false, selectOnMouseUp: false });
		input.addEventListener("input", () => {
			this.dirty = true;
			if (this.open) this.activate(this.matchIndex(input.value));
		});
		input.addEventListener("focus", () => input.select());
		input.addEventListener("pointerdown", () => { this.selectOnMouseUp = document.activeElement !== input; });
		input.addEventListener("mouseup", event => {
			if (!this.selectOnMouseUp) return;
			this.selectOnMouseUp = false;
			event.preventDefault();
		});
		input.addEventListener("keydown", event => this.keyDown(event));
		input.addEventListener("blur", () => {
			if (this.listPointer.isInteracting()) return;
			this.commit();
		});
		toggle.addEventListener("pointerdown", event => event.preventDefault());
		toggle.addEventListener("click", () => {
			if (this.open) this.close();
			else { input.focus(); input.select(); this.show(); }
		});
		this.listPointer = bindDropdownPointer(list, index => this.choose(index), () => {
			if (this.open && !this.input.disabled && document.activeElement !== this.input) this.input.focus({ preventScroll: true });
		});
		window.addEventListener("resize", () => this.close());
		window.addEventListener("blur", () => this.close());
	}

	setDisabled(disabled) {
		const next = Boolean(disabled);
		if (this.input.disabled !== next) this.input.disabled = next;
		if (this.toggle.disabled !== next) this.toggle.disabled = next;
		this.input.parentElement?.classList.toggle("is-disabled", next);
		if (next && this.open) this.close();
	}

	setSize(points, reset = false) {
		const next = formatTextSize(points);
		this.value = next;
		const placeholder = next ? "" : "混合";
		if (this.input.placeholder !== placeholder) this.input.placeholder = placeholder;
		if (reset || this.input.disabled || document.activeElement !== this.input) {
			this.dirty = false;
			this.restore();
		}
	}

	restore() {
		if (this.input.value !== this.value) {
			this.input.value = this.value;
			if (document.activeElement === this.input) this.input.select();
		}
		if (this.input.scrollLeft) this.input.scrollLeft = 0;
	}

	matchIndex(text = this.input.value) {
		const raw = String(text ?? "").normalize("NFKC").trim();
		if (!raw) return -1;
		const exact = WORD_FONT_SIZES.findIndex(item => item.label === raw);
		if (exact >= 0) return exact;
		const points = parseTextSizePoints(raw);
		if (!Number.isFinite(points)) return -1;
		const formatted = formatTextSize(points);
		return WORD_FONT_SIZES.findIndex(item => item.label === formatted);
	}

	show() {
		if (this.input.disabled) return;
		if (!this.rendered) {
			const fragment = document.createDocumentFragment();
			WORD_FONT_SIZES.forEach((entry, index) => {
				const option = document.createElement("div");
				option.className = "size-option";
				option.dataset.index = String(index);
				const label = document.createElement("span");
				label.textContent = entry.label;
				option.append(label);
				fragment.append(option);
			});
			this.list.replaceChildren(fragment);
			this.rendered = true;
		}
		if (!this.open) this.list.showPopover();
		this.open = true;
		this.position();
		if (!this.open) return;
		const index = this.matchIndex();
		this.list.scrollTop = 0;
		this.activate(index);
		this.onOpen?.();
	}

	position() {
		if (!this.open) return;
		if (!positionDropdown(this.list, this.input.parentElement)) this.close();
	}

	activate(index) {
		this.active = index;
		const option = index >= 0 ? this.list.children[index] : null;
		if (this.selectedOption !== option) {
			this.selectedOption?.setAttribute("data-selected", "false");
			option?.setAttribute("data-selected", "true");
			this.selectedOption = option;
		}
		if (option) option.scrollIntoView({ block: "nearest" });
	}

	applyChange() {
		const token = {};
		this.changing = token;
		let result;
		try { result = Promise.resolve(this.onChange()); }
		catch {
			if (this.changing === token) {
				this.changing = null;
				this.restore();
			}
			return Promise.resolve(false);
		}
		const task = result.then(ok => {
			if (this.changing === task) {
				this.changing = null;
				if (ok === false) this.restore();
			}
			return ok;
		}, () => {
			if (this.changing === task) {
				this.changing = null;
				this.restore();
			}
			return false;
		});
		if (this.changing === token) this.changing = task;
		return task;
	}

	choose(index) {
		const entry = WORD_FONT_SIZES[index];
		if (!entry) return;
		this.dirty = false;
		this.listPointer?.reset();
		if (this.open) { this.open = false; this.list.hidePopover(); }
		if (formatTextSize(entry.points) === this.value) {
			this.restore();
			return;
		}
		this.input.value = entry.label;
		return this.applyChange();
	}

	commit() {
		const raw = this.input.value.trim();
		const points = parseTextSizePoints(raw);
		const same = raw === this.value || (this.value !== "" && Number.isFinite(points) && formatTextSize(points) === this.value);
		const changed = this.dirty && !same;
		this.dirty = false;
		this.listPointer?.reset();
		if (this.open) { this.open = false; this.list.hidePopover(); }
		if (!changed) {
			if (!this.changing) this.restore();
			return;
		}
		return this.applyChange();
	}

	prepareCommit(event) {
		if (!event || ![this.input, this.toggle, this.list].some(node => node.contains(event.target))) {
			if (this.dirty) return this.commit() || this.changing;
			if (this.open) this.close();
		}
		return this.changing;
	}

	close() {
		this.listPointer?.reset();
		if (this.open) { this.open = false; this.list.hidePopover(); }
		this.restore();
	}

	keyDown(event) {
		if (event.isComposing || event.key === "Tab" && (event.ctrlKey || event.metaKey || event.altKey)) return;
		if (!["Escape", "Enter", "ArrowDown", "ArrowUp", "Tab"].includes(event.key)) return;
		if (event.key !== "Tab") event.stopPropagation();
		if (event.key === "Escape") {
			event.preventDefault();
			const wasOpen = this.open;
			this.dirty = false;
			this.close();
			if (!wasOpen) this.input.blur();
		} else if (event.key === "Enter") {
			event.preventDefault();
			if (event.repeat) return;
			if (this.open && this.active >= 0) this.choose(this.active);
			else this.commit();
		} else if (event.key === "ArrowDown" || event.key === "ArrowUp") {
			event.preventDefault();
			if (!this.open) { this.show(); return; }
			const direction = event.key === "ArrowDown" ? 1 : -1;
			const next = this.active < 0 ? (direction > 0 ? 0 : WORD_FONT_SIZES.length - 1) : Math.max(0, Math.min(WORD_FONT_SIZES.length - 1, this.active + direction));
			this.activate(next);
		} else if (event.key === "Tab") {
			this.commit();
		}
	}
}

export class FontManager {
	constructor({ onChange, onPermissionChange, host = null }) {
		this.host = host;
		this.userFonts = [];
		this._localFonts = [];
		this.catalog = [];
		this.catalogLoaded = false;
		this.catalogPromise = null;
		this.catalogVersion = 0;
		this.disabledVersion = 0;
		this._localEntriesCache = null;
		this.permission = "prompt";
		this.sequence = 0;
		this.database = null;
		this._readCache = new Map();
		this._readCacheBytes = 0;
		this._readPending = new Map();
		this._blobCache = new Map();
		this._blobCacheBytes = 0;
		this._blobPending = new Map();
		this._faceMetaCache = null;
		this._fileFacesPending = new Map();
		this._wasmInspectQueue = Promise.resolve();
		this.matchedUserFontIDs = null;
		this.onPermissionChange = onPermissionChange;
		this.channel = typeof BroadcastChannel === "function" ? new BroadcastChannel(DATABASE) : null;
		if (this.channel) {
			this.channel.onmessage = onChange;
		}
	}

	get localFonts() {
		return this._localFonts;
	}

	set localFonts(value) {
		if (this._localFonts !== value) {
			this._localFonts = value;
			this.disabledVersion = this.disabledVersion + 1;
		}
	}

	openDatabase() {
		if (!this.database) {
			this.database = new Promise((resolve, reject) => {
				const request = indexedDB.open(DATABASE, DATABASE_VERSION);
				request.onupgradeneeded = (event) => {
					const db = request.result;
					if (!db.objectStoreNames.contains("fonts")) {
						const store = db.createObjectStore("fonts", { keyPath: "id", autoIncrement: true });
						store.createIndex("checksum", "checksum", { unique: true });
					}
					if (!db.objectStoreNames.contains(FACE_META_STORE)) {
						db.createObjectStore(FACE_META_STORE, { keyPath: "key" });
					}
					if (!db.objectStoreNames.contains(FONT_BLOBS_STORE)) {
						const blobStore = db.createObjectStore(FONT_BLOBS_STORE, { keyPath: "id" });
						if (event.oldVersion > 0 && event.oldVersion < 3) {
							const fontsStore = request.transaction.objectStore("fonts");
							fontsStore.openCursor().onsuccess = (cursorEvent) => {
								const cursor = cursorEvent.target.result;
								if (!cursor) return;
								const rec = cursor.value;
								if (rec && rec.data !== undefined) {
									const blob = rec.data instanceof Blob ? rec.data : new Blob([rec.data]);
									blobStore.put({ id: rec.id, data: blob });
									const { data: _dropped, ...meta } = rec;
									meta.size = rec.size ?? blob.size ?? 0;
									cursor.update(meta);
								}
								cursor.continue();
							};
						}
					}
				};
				request.onsuccess = () => {
					const db = request.result;
					db.onversionchange = () => {
						db.close();
						this.database = null;
					};
					resolve(db);
				};
				request.onerror = () => reject(request.error);
			}).catch((err) => {
				this.database = null;
				throw err;
			});
		}
		return this.database;
	}

	async loadFaceMetaCache() {
		if (this._faceMetaCache) return this._faceMetaCache;
		const map = new Map();
		try {
			const db = await this.openDatabase();
			if (db.objectStoreNames.contains(FACE_META_STORE)) {
				const records = await new Promise((resolve, reject) => {
					const tx = db.transaction(FACE_META_STORE, "readonly");
					const req = tx.objectStore(FACE_META_STORE).getAll();
					req.onsuccess = () => resolve(req.result || []);
					req.onerror = () => reject(req.error);
				});
				for (let i = 0; i < records.length; i++) {
					const rec = records[i];
					if (rec?.key) map.set(rec.key, rec);
				}
			}
		} catch {}
		this._faceMetaCache = map;
		return map;
	}

	async saveFaceMetaEntries(entries) {
		if (!entries.length) return;
		try {
			const db = await this.openDatabase();
			if (!db.objectStoreNames.contains(FACE_META_STORE)) return;
			await new Promise((resolve, reject) => {
				const tx = db.transaction(FACE_META_STORE, "readwrite");
				const store = tx.objectStore(FACE_META_STORE);
				for (let i = 0; i < entries.length; i++) store.put(entries[i]);
				tx.oncomplete = () => resolve();
				tx.onabort = () => reject(tx.error);
			});
		} catch {}
	}

	async transaction(mode, action) {
		const db = await this.openDatabase();
		return new Promise((resolve, reject) => {
			const tx = db.transaction("fonts", mode);
			let request;
			tx.oncomplete = () => {
				if (mode === "readwrite") {
					this.channel?.postMessage(null);
				}
				resolve(request?.result);
			};
			tx.onabort = () => reject(tx.error || new Error("字体保存失败"));
			try {
				request = action(tx.objectStore("fonts"));
			} catch (err) {
				tx.abort();
				reject(err);
			}
		});
	}

	listStored() {
		return this.transaction("readonly", (store) => store.getAll());
	}

	async store(fonts) {
		const records = new Map();
		for (const font of fonts) {
			const checksum = font.checksum || await sha256Hex(font.data);
			if (!records.has(checksum)) {
				const blob = font.data instanceof Blob ? font.data : new Blob([font.data]);
				records.set(checksum, {
					meta: {
						name: font.name,
						enabled: font.enabled,
						checksum,
						size: blob.size,
					},
					blob,
				});
			}
		}
		const db = await this.openDatabase();
		await new Promise((resolve, reject) => {
			const tx = db.transaction(["fonts", FONT_BLOBS_STORE], "readwrite");
			const fontsStore = tx.objectStore("fonts");
			const blobStore = tx.objectStore(FONT_BLOBS_STORE);
			tx.oncomplete = () => {
				this.channel?.postMessage(null);
				resolve();
			};
			tx.onabort = () => reject(tx.error || new Error("字体保存失败"));
			try {
				for (const entry of records.values()) {
					const request = fontsStore.index("checksum").getKey(entry.meta.checksum);
					request.onsuccess = () => {
						if (request.result === undefined) {
							const addReq = fontsStore.add(entry.meta);
							addReq.onsuccess = () => {
								blobStore.put({ id: addReq.result, data: entry.blob });
							};
						}
					};
				}
			} catch (err) {
				tx.abort();
				reject(err);
			}
		});
	}

	async readStoredBlob(id) {
		const db = await this.openDatabase();
		if (db.objectStoreNames.contains(FONT_BLOBS_STORE)) {
			const record = await new Promise((resolve, reject) => {
				const tx = db.transaction(FONT_BLOBS_STORE, "readonly");
				const req = tx.objectStore(FONT_BLOBS_STORE).get(id);
				req.onsuccess = () => resolve(req.result || null);
				req.onerror = () => reject(req.error);
			});
			if (record?.data !== undefined) {
				return record.data instanceof Blob ? record.data : new Blob([record.data]);
			}
		}
		const fallback = await this.transaction("readonly", (store) => store.get(id));
		if (fallback?.data !== undefined) {
			return fallback.data instanceof Blob ? fallback.data : new Blob([fallback.data]);
		}
		return null;
	}

	updateStored(id, changes) {
		return this.transaction("readwrite", (store) => {
			const request = store.get(id);
			request.onsuccess = () => {
				if (request.result) {
					store.put({ ...request.result, ...changes });
				}
			};
		});
	}

	async deleteStored(id) {
		const db = await this.openDatabase();
		const stores = db.objectStoreNames.contains(FONT_BLOBS_STORE) ? ["fonts", FONT_BLOBS_STORE] : ["fonts"];
		await new Promise((resolve, reject) => {
			const tx = db.transaction(stores, "readwrite");
			tx.oncomplete = () => {
				this.channel?.postMessage(null);
				resolve();
			};
			tx.onabort = () => reject(tx.error || new Error("字体删除失败"));
			try {
				tx.objectStore("fonts").delete(id);
				if (stores.length > 1) tx.objectStore(FONT_BLOBS_STORE).delete(id);
			} catch (err) {
				tx.abort();
				reject(err);
			}
		});
	}

	queryLocal() {
		if (this.catalogPromise) return this.catalogPromise;
		const task = (async () => {
			try {
				const available = this.host ? await this.host.fonts() : await window.queryLocalFonts();
				this.catalog = this.host ? available : available.map(font => ({ family: font.family, fullName: font.fullName,
					postscriptName: font.postscriptName, style: font.style, blob: () => font.blob() }));
				this.catalogLoaded = true;
				this.invalidateLocalEntries();
				this.permission = "granted";
				this.onPermissionChange();
				return this.catalog;
			} catch (err) {
				if (err && err.name === "NotAllowedError") {
					this.permission = "denied";
					this.onPermissionChange();
				}
				throw err;
			} finally {
				if (this.catalogPromise === task) this.catalogPromise = null;
			}
		})();
		this.catalogPromise = task;
		return task;
	}

	async files(fonts) {
		const result = [];
		for (const font of fonts) {
			if (!font.enabled) {
				continue;
			}
			const data = this.host ? await this.read(font) : (await this.readBlob(font) || await this.read(font));
			if (!data) continue;
			const item = { name: font.name, data };
			if (font.checksum) item.checksum = font.checksum;
			if (data?.byteLength !== undefined) item.size = data.byteLength;
			else if (data?.size !== undefined) item.size = data.size;
			else if (font.size !== undefined) item.size = font.size;
			result.push(item);
		}
		return result;
	}

	_cacheKey(item) {
		if (!item) return null;
		return item.checksum || item.id || (item.postscriptName ? `local:${item.postscriptName}\0${item.style || ""}` : item);
	}

	_touchReadCache(key, bytes) {
		if (!key || !bytes || !bytes.byteLength || bytes.byteLength > FONT_READ_CACHE_BYTES) return;
		const existing = this._readCache.get(key);
		if (existing) {
			this._readCacheBytes -= existing.byteLength;
			this._readCache.delete(key);
		}
		this._readCache.set(key, bytes);
		this._readCacheBytes += bytes.byteLength;
		while (this._readCache.size > FONT_READ_CACHE_LIMIT || this._readCacheBytes > FONT_READ_CACHE_BYTES) {
			const oldestKey = this._readCache.keys().next().value;
			const oldest = this._readCache.get(oldestKey);
			this._readCache.delete(oldestKey);
			this._readCacheBytes -= oldest?.byteLength || 0;
		}
	}

	_touchBlobCache(key, blob) {
		if (!key || !(blob instanceof Blob) || blob.size > FONT_BLOB_CACHE_BYTES) return;
		const existing = this._blobCache.get(key);
		if (existing) {
			this._blobCacheBytes -= existing.size;
			this._blobCache.delete(key);
		}
		this._blobCache.set(key, blob);
		this._blobCacheBytes += blob.size;
		while (this._blobCache.size > FONT_BLOB_CACHE_LIMIT || this._blobCacheBytes > FONT_BLOB_CACHE_BYTES) {
			const oldestKey = this._blobCache.keys().next().value;
			const oldest = this._blobCache.get(oldestKey);
			this._blobCache.delete(oldestKey);
			this._blobCacheBytes -= oldest?.size || 0;
		}
	}

	_evictReadCache(font) {
		if (!font) return;
		const keys = [font.checksum, font.id, this._cacheKey(font), font];
		for (let i = 0; i < keys.length; i++) {
			const key = keys[i];
			if (!key) continue;
			if (this._readCache.has(key)) {
				this._readCacheBytes -= this._readCache.get(key)?.byteLength || 0;
				this._readCache.delete(key);
			}
			if (this._blobCache.has(key)) {
				this._blobCacheBytes -= this._blobCache.get(key)?.size || 0;
				this._blobCache.delete(key);
			}
		}
	}

	async readBlob(item) {
		if (!item) return null;
		if (item.nativeFile) return item.nativeFile;
		if (item.data instanceof Blob) return item.data;
		const key = this._cacheKey(item);
		if (item.blob || item.source === "stored" && item.id != null) {
			const cached = this._blobCache.get(key);
			if (cached) {
				this._blobCache.delete(key);
				this._blobCache.set(key, cached);
				return cached;
			}
			let pending = this._blobPending.get(key);
			if (!pending) {
				pending = Promise.resolve(item.blob ? item.blob() : this.readStoredBlob(item.id)).then(blob => {
					if (blob instanceof Blob) this._touchBlobCache(key, blob);
					return blob;
				}).finally(() => {
					if (this._blobPending.get(key) === pending) this._blobPending.delete(key);
				});
				this._blobPending.set(key, pending);
			}
			return pending;
		}
		if (ArrayBuffer.isView(item.data) || item.data instanceof ArrayBuffer) {
			const cached = this._blobCache.get(key);
			if (cached) {
				this._blobCache.delete(key);
				this._blobCache.set(key, cached);
				return cached;
			}
			const blob = new Blob([item.data]);
			this._touchBlobCache(key, blob);
			return blob;
		}
		return null;
	}

	async read(font) {
		if (font.nativeFile) return font.nativeFile;
		if (font.blob || font.data instanceof Blob || font.source === "stored" && font.id != null) {
			const key = this._cacheKey(font);
			const cached = this._readCache.get(key);
			if (cached) {
				this._readCache.delete(key);
				this._readCache.set(key, cached);
				return cached;
			}
			let pending = this._readPending.get(key);
			if (!pending) {
				pending = (async () => {
					const blob = font.data instanceof Blob ? font.data : await this.readBlob(font);
					if (!blob) throw new Error("字体数据不可用");
					const bytes = new Uint8Array(await blob.arrayBuffer());
					this._touchReadCache(key, bytes);
					return bytes;
				})().finally(() => {
					if (this._readPending.get(key) === pending) this._readPending.delete(key);
				});
				this._readPending.set(key, pending);
			}
			return pending;
		}
		return font.data;
	}

	editorFonts() {
		return [...this.userFonts.filter(font => font.enabled).flatMap(file => {
			if (!file.faces) return [file];
			if (!file.faces.length) return [{ ...file, disabled: true }];
			return file.faces.map(face => ({ ...face, id: face.index ? `${file.id}:${face.index}` : file.id, name: file.name, file }));
		}), ...this.catalog];
	}

	invalidateLocalEntries() {
		this.catalogVersion += 1;
		this._localEntriesCache = null;
	}

	_enqueueWASMInspect(task) {
		const run = this._wasmInspectQueue.then(task, task);
		this._wasmInspectQueue = run.then(() => {}, () => {});
		return run;
	}

	async loadFileFaces(file, inspect = null, current = () => true, metaCache = null, persist = true) {
		if (!file || !file.enabled) return null;
		if (file.faces) return file.faces;
		const cache = metaCache || await this.loadFaceMetaCache();
		if (!current()) return null;
		const metaKey = userFaceMetaKey(file);
		const cached = metaKey ? cache.get(metaKey) : null;
		if (cached && Array.isArray(cached.faces) && cached.faces.length) {
			file.faces = cached.faces;
			return file.faces;
		}
		const pendingKey = metaKey || file.id || file;
		let pending = this._fileFacesPending.get(pendingKey);
		if (!pending) {
			pending = (async () => {
				try {
					const sourceData = file.data || await this.readBlob(file);
					let faces = sourceData ? await probeSFNTFaces(sourceData) : null;
					if (!current()) return null;
					if (!faces && typeof inspect === "function") {
						faces = await this._enqueueWASMInspect(async () => {
							if (!current()) return null;
							return inspect(await this.read(file), false);
						});
					}
					if (!current()) return null;
					if (Array.isArray(faces) && faces.length) {
						file.faces = faces;
						if (metaKey) {
							const record = { key: metaKey, faces };
							cache.set(metaKey, record);
							if (persist) this.saveFaceMetaEntries([record]);
						}
						return faces;
					}
					if (typeof inspect === "function") {
						file.faces = [];
						return [];
					}
					return null;
				} catch {
					if (current() && typeof inspect === "function") file.faces = [];
					return null;
				}
			})().finally(() => {
				if (this._fileFacesPending.get(pendingKey) === pending) this._fileFacesPending.delete(pendingKey);
			});
			this._fileFacesPending.set(pendingKey, pending);
		}
		return pending;
	}

	async loadFaces(inspect, current = () => true) {
		const concurrency = Math.min(4, Math.max(2, navigator.hardwareConcurrency || 4));
		const pendingUsers = this.userFonts.filter(font => font.enabled && !font.faces);
		const pendingCatalog = this.catalog.filter(font => font.blob && !font.menuFamily && !font.metadataFailed);
		if (!pendingUsers.length && !pendingCatalog.length || !current()) return;
		const metaCache = await this.loadFaceMetaCache();
		if (!current()) return;
		if (pendingUsers.length && current()) {
			const uncachedUsers = [];
			for (let i = 0; i < pendingUsers.length; i++) {
				const file = pendingUsers[i];
				if (!file.enabled || file.faces) continue;
				const metaKey = userFaceMetaKey(file);
				const cached = metaKey ? metaCache.get(metaKey) : null;
				if (cached && Array.isArray(cached.faces) && cached.faces.length) {
					file.faces = cached.faces;
				} else {
					uncachedUsers.push(file);
				}
			}
			if (uncachedUsers.length && current()) {
				const newUserMeta = [];
				let userCursor = 0;
				const userWorkers = Math.min(concurrency, uncachedUsers.length);
				await Promise.all(Array.from({ length: userWorkers }, async () => {
					while (current()) {
						const idx = userCursor++;
						if (idx >= uncachedUsers.length) break;
						const file = uncachedUsers[idx];
						if (!file.enabled || file.faces) continue;
						const metaKey = userFaceMetaKey(file);
						const hadKey = metaKey && metaCache.has(metaKey);
						const faces = await this.loadFileFaces(file, inspect, current, metaCache, false);
						if (!current()) return;
						if (metaKey && !hadKey && Array.isArray(faces) && faces.length) {
							newUserMeta.push({ key: metaKey, faces });
						}
					}
				}));
				if (newUserMeta.length) this.saveFaceMetaEntries(newUserMeta);
			}
		}
		if (!pendingCatalog.length || !current()) return;
		const newMeta = [];
		let dirtyCount = 0;
		let cursor = 0;
		const workerCount = Math.min(concurrency, pendingCatalog.length);
		this.loadingFaces = true;
		try {
			await Promise.all(Array.from({ length: workerCount }, async () => {
				while (current()) {
					const idx = cursor++;
					if (idx >= pendingCatalog.length) break;
					const font = pendingCatalog[idx];
					try {
						const blob = await this.readBlob(font);
						if (!current()) break;
						const metaKey = font.postscriptName && blob instanceof Blob ? faceMetaKey(font, blob.size) : "";
						const cached = metaKey ? metaCache.get(metaKey) : null;
						if (cached) {
							Object.assign(font, {
								index: cached.index,
								menuFamily: cached.menuFamily,
								menuStyle: cached.menuStyle,
								familyKey: cached.familyKey,
								bold: cached.bold,
								italic: cached.italic,
								names: cached.names,
							});
							dirtyCount++;
						} else {
							let faces = blob instanceof Blob ? await probeSFNTFaces(blob) : null;
							if (!current()) break;
							if (!faces) {
								faces = await this._enqueueWASMInspect(async () => {
									if (!current()) return null;
									return inspect(await this.read(font), false);
								});
							}
							if (!current() || !faces) break;
							const psLower = font.postscriptName?.toLocaleLowerCase();
							const fullLower = font.fullName?.toLocaleLowerCase();
							const face = faces.find(item => item.postscriptName === font.postscriptName)
								|| (psLower ? faces.find(item => item.postscriptName?.toLocaleLowerCase() === psLower) : null)
								|| (fullLower ? faces.find(item => item.fullName?.toLocaleLowerCase() === fullLower) : null)
								|| (faces.length === 1 ? faces[0] : null);
							if (face) {
								const info = {
									index: face.index,
									menuFamily: face.menuFamily,
									menuStyle: face.menuStyle,
									familyKey: face.familyKey,
									bold: face.bold,
									italic: face.italic,
									names: face.names,
								};
								Object.assign(font, info);
								if (metaKey) {
									const record = { key: metaKey, ...info };
									metaCache.set(metaKey, record);
									newMeta.push(record);
								}
								dirtyCount++;
							} else {
								font.metadataFailed = true;
							}
						}
						if (dirtyCount >= FACE_BATCH_INVALIDATE) {
							this.invalidateLocalEntries();
							dirtyCount = 0;
						}
					} catch {
						if (current()) font.metadataFailed = true;
					}
				}
			}));
		} finally {
			this.loadingFaces = false;
			if (dirtyCount > 0) this.invalidateLocalEntries();
			if (newMeta.length) this.saveFaceMetaEntries(newMeta);
		}
	}

	async defaultFont(order, inspect, current = () => true) {
		const fonts = this.editorFonts().filter(font => !font.disabled);
		if (!fonts.length) return;
		const families = DEFAULT_FONT_FAMILIES;
		const sample = "中文汉字编辑水印，。！？";
		if (this.host && typeof this.host.defaultFont === "function" && !this.userFonts.some(font => font.enabled) && this.catalog.length) {
			try {
				const nativeIndex = await this.host.defaultFont(families, sample);
				if (!current()) return;
				if (nativeIndex >= 0 && nativeIndex < this.catalog.length && !this.catalog[nativeIndex]?.disabled) {
					return this.catalog[nativeIndex];
				}
			} catch {}
		}
		const indices = await order(fonts, families);
		let fallback = fonts.length;
		for (const index of indices) {
			if (!current()) return;
			try {
				await inspect(fonts[index], sample);
				if (current()) return fonts[index];
			} catch (error) {
				if (error.missingGlyphs) fallback = Math.min(fallback, index);
			}
		}
		if (current()) return fonts[fallback];
	}

	needsUserFontMatch() {
		let count = 0;
		for (let i = 0; i < this.userFonts.length; i++) {
			if (this.userFonts[i].enabled) {
				count++;
				if (count > USER_FONT_EAGER_LIMIT) return true;
			}
		}
		return false;
	}

	async hydrateUserFaces() {
		const pending = this.userFonts.filter(f => f.enabled && !f.faces && f.checksum);
		if (!pending.length) return;
		const cache = await this.loadFaceMetaCache();
		for (let i = 0; i < pending.length; i++) {
			const file = pending[i];
			const cached = cache.get(userFaceMetaKey(file));
			if (cached && Array.isArray(cached.faces) && cached.faces.length) file.faces = cached.faces;
		}
	}

	userEntries() {
		const entries = new Map();
		const addKey = (name, font) => {
			const trimmed = String(name || "").trim();
			if (!trimmed) return;
			const key = /\.(?:ttf|otf|ttc|otc)$/i.test(trimmed) ? trimmed : `${trimmed}.ttf`;
			if (!entries.has(key)) entries.set(key, font);
		};
		for (let i = 0; i < this.userFonts.length; i++) {
			const font = this.userFonts[i];
			if (!font.enabled) continue;
			addKey(font.name, font);
			if (Array.isArray(font.faces)) {
				for (let j = 0; j < font.faces.length; j++) {
					const face = font.faces[j];
					addKey(face.fullName, font);
					addKey(face.family, font);
					addKey(face.menuFamily, font);
					addKey(face.postscriptName, font);
					if (Array.isArray(face.names)) {
						for (let k = 0; k < face.names.length; k++) addKey(face.names[k], font);
					}
				}
			}
		}
		return entries;
	}

	async matchUserFonts(matchFn, prev = null) {
		await this.hydrateUserFaces();
		const entries = this.userEntries();
		const matched = entries.size ? await matchFn([...entries.keys()]) : [];
		const ids = new Set(matched.map(name => entries.get(name)?.id).filter(Boolean));
		const same = prev instanceof Set && prev.size === ids.size && [...ids].every(id => prev.has(id));
		return { ids, changed: !same && (ids.size > 0 || (prev instanceof Set && prev.size > 0)) };
	}

	sessionFiles(includeLocal = true, convertFallback = false) {
		if (!this.needsUserFontMatch()) {
			return this.files(includeLocal ? this.records() : this.userFonts);
		}
		let users = [];
		if (this.matchedUserFontIDs instanceof Set) {
			users = this.userFonts.filter(f => f.enabled && this.matchedUserFontIDs.has(f.id));
		} else if (convertFallback) {
			const prefKeys = [...DEFAULT_FONT_FAMILIES.flat(), "simsun", "simhei", "simfang", "simkai", "msyh", "deng", "宋体", "黑体", "仿宋", "楷体"].map(normalizeAliasKey);
			const primary = [];
			const rest = [];
			for (let i = 0; i < this.userFonts.length; i++) {
				const f = this.userFonts[i];
				if (!f.enabled) continue;
				const keys = [f.name, ...(Array.isArray(f.faces) ? f.faces.flatMap(fc => [fc.menuFamily, fc.fullName, fc.family, fc.postscriptName]) : [])].filter(Boolean).map(normalizeAliasKey);
				if (keys.some(k => prefKeys.includes(k))) primary.push(f);
				else rest.push(f);
			}
			users = [...primary, ...rest].slice(0, CONVERT_FONT_FALLBACK_LIMIT);
		}
		return this.files(includeLocal ? [...this.localFonts, ...users] : users);
	}

	async addFiles(files, onProgress = null) {
		const list = Array.from(files || []);
		if (!list.length) return { saved: true, changed: false };
		let saved = true;
		let persistedAny = false;
		let changed = false;
		let completed = 0;
		const metaCache = await this.loadFaceMetaCache();
		try {
			for (let start = 0; start < list.length; start += FONT_STORE_BATCH) {
				const end = Math.min(list.length, start + FONT_STORE_BATCH);
				const batchLen = end - start;
				const batch = new Array(batchLen);
				const metaBatch = [];
				let cursor = 0;
				const workerCount = Math.min(FONT_IMPORT_CONCURRENCY, batchLen);
				await Promise.all(Array.from({ length: workerCount }, async () => {
					while (true) {
						const offset = cursor++;
						if (offset >= batchLen) break;
						const file = list[start + offset];
						const bytes = new Uint8Array(await file.arrayBuffer());
						const [checksum, faces] = await Promise.all([sha256Hex(bytes), probeSFNTFaces(bytes)]);
						const blob = file instanceof Blob && file.size === bytes.byteLength ? file : new Blob([bytes]);
						const rec = this.record(file.name, blob, "upload");
						rec.checksum = checksum;
						if (Array.isArray(faces) && faces.length) {
							rec.faces = faces;
							const metaKey = userFaceMetaKey(rec);
							if (metaKey && !metaCache.has(metaKey)) {
								const entry = { key: metaKey, faces };
								metaCache.set(metaKey, entry);
								metaBatch.push(entry);
							}
						}
						batch[offset] = rec;
						completed++;
						onProgress?.(completed, list.length);
					}
				}));
				if (saved) {
					try {
						await this.store(batch);
						persistedAny = true;
						if (metaBatch.length) await this.saveFaceMetaEntries(metaBatch);
					} catch {
						saved = false;
						this.userFonts.push(...batch);
					}
				} else {
					this.userFonts.push(...batch);
				}
			}
			changed = !saved;
		} finally {
			if (persistedAny) {
				try {
					if (await this.restore()) changed = true;
				} catch {}
			}
		}
		if (saved && navigator.storage?.persist) {
			navigator.storage.persist().catch(() => false);
		}
		return { saved, changed };
	}

	async change(font, changes) {
		if (!changes) this._evictReadCache(font);
		if (font.source === "stored") {
			if (changes) {
				await this.updateStored(font.id, changes);
			} else {
				await this.deleteStored(font.id);
			}
			await this.restore();
		} else if (changes) {
			Object.assign(font, changes);
			if (this.localFonts.includes(font)) this.disabledVersion += 1;
			this.invalidateLocalEntries();
		} else {
			this.localFonts = this.localFonts.filter((item) => item.id !== font.id);
			this.userFonts = this.userFonts.filter((item) => item.id !== font.id);
			this.invalidateLocalEntries();
		}
	}

	async restore() {
		const stored = await this.listStored();
		const previous = new Map(this.userFonts.map((font) => [font.id, font]));
		const fonts = stored.map((font) => {
			const prev = previous.get(font.id);
			const same = prev?.checksum === font.checksum;
			const { data, ...meta } = font;
			return {
				...meta,
				...(data !== undefined ? { data } : {}),
				faces: same ? prev.faces : undefined,
				source: "stored",
			};
		});
		fonts.push(...this.userFonts.filter((font) => font.source === "upload"));
		if (fonts.length === this.userFonts.length && fonts.every((font, index) => {
			const old = this.userFonts[index];
			return font.id === old.id && font.name === old.name && font.enabled === old.enabled && font.checksum === old.checksum;
		})) {
			return false;
		}
		this.userFonts = fonts;
		return true;
	}

	record(name, data, source) {
		this.sequence += 1;
		return {
			id: `${source}-${this.sequence}`,
			name: name || "font.ttf",
			data,
			enabled: true,
			source,
		};
	}

	records() {
		return [...this.localFonts, ...this.userFonts];
	}

	localName(font) {
		const name = font.fullName || font.family || font.postscriptName || "local-font";
		return `${name}.ttf`;
	}

	localEntries(fonts = this.catalog, localFonts = this.localFonts) {
		const useOwn = localFonts === this.localFonts;
		const cached = this._localEntriesCache;
		if (useOwn && cached && cached.fonts === fonts && cached.localFonts === localFonts && cached.version === this.catalogVersion && cached.disabledVersion === this.disabledVersion && (cached.entries.size > 0 || !fonts.length)) {
			return cached.entries;
		}
		let disabled = null;
		let disabledList = null;
		const list = localFonts || [];
		for (let i = 0; i < list.length; i++) {
			const font = list[i];
			if (!font.enabled) {
				disabled ||= new Set();
				disabled.add(font.name);
				(disabledList ||= []).push(font.name);
			}
		}
		const disabledKey = disabledList ? disabledList.sort().join("\0") : "";
		if (!useOwn && cached && cached.fonts === fonts && cached.version === this.catalogVersion && cached.disabledKey === disabledKey && (cached.entries.size > 0 || !fonts.length)) {
			return cached.entries;
		}
		const entries = new Map();
		const byLower = new Map();
		for (let i = 0; i < fonts.length; i++) {
			const font = fonts[i];
			const primaryName = this.localName(font);
			if (disabled?.has(primaryName)) continue;
			const style = font.style || "";
			const bold = typeof font.bold === "boolean" ? font.bold : BOLD_STYLE_RE.test(style);
			const italic = typeof font.italic === "boolean" ? font.italic : ITALIC_STYLE_RE.test(style);
			const priority = !bold && !italic ? 4 : bold && !italic ? 3 : !bold ? 2 : 1;
			const familyStyle = font.family && font.style ? `${font.family} ${font.style}`.trim() : (font.family || font.style || "").trim();
			const names = [primaryName];
			if (font.family) names.push(`${font.family}.ttf`);
			if (font.postscriptName) names.push(`${font.postscriptName}.ttf`);
			if (familyStyle) names.push(`${familyStyle}.ttf`);
			if (font.names?.length) {
				for (let j = 0; j < font.names.length; j++) {
					const alias = font.names[j];
					if (alias) names.push(`${alias}.ttf`);
				}
			}
			for (let j = 0; j < names.length; j++) {
				const name = names[j];
				const key = name.toLowerCase();
				const previous = byLower.get(key);
				if (!previous || priority > previous.priority) {
					if (previous && previous.name !== name) entries.delete(previous.name);
					entries.set(name, font);
					byLower.set(key, { name, priority });
				}
			}
		}
		this._localEntriesCache = { fonts, localFonts: useOwn ? localFonts : null, version: this.catalogVersion, disabledVersion: useOwn ? this.disabledVersion : -1, disabledKey, entries };
		return entries;
	}

	canReadLocal() {
		return !!this.host || typeof window.queryLocalFonts === "function";
	}

	async refreshPermission() {
		if (this.host) {
			this.permission = "granted";
			this.onPermissionChange();
			return;
		}
		if (!this.canReadLocal() || !navigator.permissions?.query) {
			this.onPermissionChange();
			return;
		}
		try {
			const permission = await navigator.permissions.query({ name: "local-fonts" });
			this.permission = permission.state;
			permission.onchange = () => {
				this.permission = permission.state;
				this.onPermissionChange();
			};
		} catch {
			this.permission = "prompt";
		}
		this.onPermissionChange();
	}
}

function sha256JS(bytes) {
	const total = ((bytes.length + 9 + 63) >> 6) << 6;
	const padded = new Uint8Array(total);
	padded.set(bytes);
	padded[bytes.length] = 0x80;
	const view = new DataView(padded.buffer);
	const bits = bytes.length * 8;
	view.setUint32(total - 8, Math.floor(bits / 0x100000000));
	view.setUint32(total - 4, bits >>> 0);
	let h0 = 0x6a09e667, h1 = 0xbb67ae85, h2 = 0x3c6ef372, h3 = 0xa54ff53a;
	let h4 = 0x510e527f, h5 = 0x9b05688c, h6 = 0x1f83d9ab, h7 = 0x5be0cd19;
	const w = new Uint32Array(64);
	const rotr = (x, n) => (x >>> n) | (x << (32 - n));
	for (let offset = 0; offset < total; offset += 64) {
		for (let i = 0; i < 16; i++) w[i] = view.getUint32(offset + i * 4);
		for (let i = 16; i < 64; i++) {
			const s0 = rotr(w[i - 15], 7) ^ rotr(w[i - 15], 18) ^ (w[i - 15] >>> 3);
			const s1 = rotr(w[i - 2], 17) ^ rotr(w[i - 2], 19) ^ (w[i - 2] >>> 10);
			w[i] = (w[i - 16] + s0 + w[i - 7] + s1) >>> 0;
		}
		let a = h0, b = h1, c = h2, d = h3, e = h4, f = h5, g = h6, h = h7;
		for (let i = 0; i < 64; i++) {
			const t1 = (h + (rotr(e, 6) ^ rotr(e, 11) ^ rotr(e, 25)) + ((e & f) ^ (~e & g)) + SHA256_K[i] + w[i]) >>> 0;
			const t2 = ((rotr(a, 2) ^ rotr(a, 13) ^ rotr(a, 22)) + ((a & b) ^ (a & c) ^ (b & c))) >>> 0;
			h = g; g = f; f = e; e = (d + t1) >>> 0;
			d = c; c = b; b = a; a = (t1 + t2) >>> 0;
		}
		h0 = (h0 + a) >>> 0; h1 = (h1 + b) >>> 0; h2 = (h2 + c) >>> 0; h3 = (h3 + d) >>> 0;
		h4 = (h4 + e) >>> 0; h5 = (h5 + f) >>> 0; h6 = (h6 + g) >>> 0; h7 = (h7 + h) >>> 0;
	}
	return [h0, h1, h2, h3, h4, h5, h6, h7].map(value => value.toString(16).padStart(8, "0")).join("");
}

let sha256Worker = null;
let sha256WorkerFailed = false;
let sha256WorkerSeq = 0;
let sha256WorkerIdleTimer = 0;
const sha256WorkerPending = new Map();

function clearSHA256WorkerIdleTimer() {
	if (sha256WorkerIdleTimer) {
		clearTimeout(sha256WorkerIdleTimer);
		sha256WorkerIdleTimer = 0;
	}
}

function scheduleSHA256WorkerIdleTerminate() {
	clearSHA256WorkerIdleTimer();
	if (!sha256Worker || sha256WorkerPending.size > 0) return;
	sha256WorkerIdleTimer = setTimeout(() => {
		sha256WorkerIdleTimer = 0;
		if (!sha256Worker || sha256WorkerPending.size > 0) return;
		const worker = sha256Worker;
		sha256Worker = null;
		try { worker.terminate(); } catch {}
	}, SHA256_WORKER_IDLE_MS);
}

function ensureSHA256Worker() {
	if (sha256Worker) {
		clearSHA256WorkerIdleTimer();
		return sha256Worker;
	}
	if (sha256WorkerFailed || typeof Worker !== "function" || typeof Blob !== "function" || typeof URL?.createObjectURL !== "function") return null;
	let blobUrl = "";
	const revokeBlobUrl = () => {
		if (!blobUrl) return;
		URL.revokeObjectURL(blobUrl);
		blobUrl = "";
	};
	try {
		const script = `const SHA256_K=${JSON.stringify(SHA256_K)};${sha256JS.toString()};self.onmessage=e=>{const{id,bytes}=e.data;try{self.postMessage({id,hex:sha256JS(new Uint8Array(bytes))});}catch(err){self.postMessage({id,error:err?.message||"校验计算失败"});}};`;
		blobUrl = URL.createObjectURL(new Blob([script], { type: "text/javascript" }));
		const worker = new Worker(blobUrl);
		worker.onmessage = ({ data }) => {
			revokeBlobUrl();
			const entry = sha256WorkerPending.get(data.id);
			if (entry) {
				sha256WorkerPending.delete(data.id);
				if (data.error) entry.reject(new Error(data.error));
				else entry.resolve(data.hex);
			}
			if (sha256Worker === worker && sha256WorkerPending.size === 0) scheduleSHA256WorkerIdleTerminate();
		};
		worker.onerror = () => {
			revokeBlobUrl();
			clearSHA256WorkerIdleTimer();
			sha256WorkerFailed = true;
			if (sha256Worker === worker) sha256Worker = null;
			for (const entry of sha256WorkerPending.values()) entry.reject(new Error("后台线程异常"));
			sha256WorkerPending.clear();
			worker.terminate();
		};
		sha256Worker = worker;
		return worker;
	} catch {
		revokeBlobUrl();
		sha256WorkerFailed = true;
		return null;
	}
}

async function sha256Hex(data) {
	const bytes = data instanceof Uint8Array ? data : new Uint8Array(data);
	if (crypto?.subtle) {
		const digest = await crypto.subtle.digest("SHA-256", bytes);
		return Array.from(new Uint8Array(digest), byte => byte.toString(16).padStart(2, "0")).join("");
	}
	if (bytes.byteLength >= SHA256_WORKER_MIN_BYTES) {
		const worker = ensureSHA256Worker();
		if (worker) {
			try {
				clearSHA256WorkerIdleTimer();
				const copy = bytes.slice();
				const id = ++sha256WorkerSeq;
				return await new Promise((resolve, reject) => {
					sha256WorkerPending.set(id, { resolve, reject });
					try {
						worker.postMessage({ id, bytes: copy.buffer }, [copy.buffer]);
					} catch (err) {
						sha256WorkerPending.delete(id);
						if (sha256Worker === worker && sha256WorkerPending.size === 0) scheduleSHA256WorkerIdleTerminate();
						reject(err);
					}
				});
			} catch {}
		}
	}
	return sha256JS(bytes);
}

function faceMetaKey(font, size) {
	return `${font.postscriptName || ""}\0${font.style || ""}\0${size}`;
}

function userFaceMetaKey(file) {
	return file?.checksum ? `user:${file.checksum}` : "";
}

function decodeMacRoman(bytes) {
	let out = "";
	for (let i = 0; i < bytes.length; i++) {
		const b = bytes[i];
		out += String.fromCharCode(b < 0x80 ? b : MAC_ROMAN_HIGH[b - 0x80]);
	}
	return out;
}

function normalizeAliasKey(name) {
	let cleaned = name.replace(/\\/g, "/");
	const slash = cleaned.lastIndexOf("/");
	if (slash >= 0) cleaned = cleaned.slice(slash + 1);
	cleaned = cleaned.trim().replace(/\.(?:ttf|otf|ttc|otc|woff2?|pfb|pfa)$/i, "");
	return cleaned.toLowerCase().replace(/[\s_-]+/g, "");
}

function parseNameTable(bytes) {
	if (!bytes || bytes.byteLength < 6) return null;
	const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
	const format = view.getUint16(0, false);
	if (format > 1) return null;
	const count = view.getUint16(2, false);
	const storage = view.getUint16(4, false);
	if (6 + count * 12 > storage || storage > bytes.byteLength) return null;
	const records = [];
	const values = new Map();
	for (let i = 0; i < count; i++) {
		const off = 6 + i * 12;
		const platform = view.getUint16(off, false);
		const encoding = view.getUint16(off + 2, false);
		const language = view.getUint16(off + 4, false);
		const nameID = view.getUint16(off + 6, false);
		const length = view.getUint16(off + 8, false);
		const strOffset = view.getUint16(off + 10, false);
		records.push({ platform, encoding, language, nameID });
		if (nameID !== 1 && nameID !== 2 && nameID !== 4 && nameID !== 5 && nameID !== 6 && nameID !== 8 && nameID !== 16 && nameID !== 17) {
			continue;
		}
		const start = storage + strOffset;
		const end = start + length;
		if (end > bytes.byteLength) continue;
		let decoded = "";
		if (platform === 0 || platform === 3 && (encoding === 0 || encoding === 1 || encoding === 10)) {
			if (length % 2 !== 0) continue;
			decoded = utf16beDecoder.decode(bytes.subarray(start, end));
		} else if (platform === 1 && encoding === 0) {
			decoded = decodeMacRoman(bytes.subarray(start, end));
		} else {
			continue;
		}
		values.set(`${platform}:${encoding}:${language}:${nameID}`, decoded);
	}
	return { records, values };
}

function isValidSFNTVersion(tag) {
	return tag === 0x00010000 || tag === 0x4f54544f || tag === 0x74727565;
}

async function buildTableFaceInfo(tables, index, platform = 3, language = 0x0804) {
	const parsed = parseNameTable(tables.name);
	if (!parsed) return null;
	const { records, values } = parsed;
	const lookup = (p, e, l, id) => values.get(`${p}:${e}:${l}:${id}`) || "";
	const findName = (...ids) => {
		for (let i = 0; i < ids.length; i++) {
			const id = ids[i];
			for (let j = 0; j < records.length; j++) {
				const rec = records[j];
				if (rec.nameID === id) {
					const val = lookup(rec.platform, rec.encoding, rec.language, id).trim();
					if (val) return val;
				}
			}
		}
		return "";
	};
	const findLocalized = (...ids) => {
		for (let i = 0; i < ids.length; i++) {
			const id = ids[i];
			for (let j = 0; j < records.length; j++) {
				const rec = records[j];
				if (rec.platform === platform && rec.language === language && rec.nameID === id) {
					const val = lookup(rec.platform, rec.encoding, rec.language, id).trim();
					if (val) return val;
				}
			}
		}
		return findName(...ids);
	};
	const names = [];
	const seen = new Set();
	for (let i = 0; i < records.length; i++) {
		const rec = records[i];
		let text = lookup(rec.platform, rec.encoding, rec.language, rec.nameID);
		if (rec.nameID === 1 || rec.nameID === 16) {
			const styleText = lookup(rec.platform, rec.encoding, rec.language, rec.nameID + 1);
			if (styleText && text) text = `${text} ${styleText}`;
		} else if (rec.nameID !== 4 && rec.nameID !== 6) {
			continue;
		}
		const trimmed = text.trim();
		if (!trimmed) continue;
		const norm = normalizeAliasKey(trimmed);
		if (!norm || seen.has(norm)) continue;
		seen.add(norm);
		names.push(trimmed);
	}
	let bold = false;
	let italic = false;
	let keyParts = null;
	const family1 = findName(1);
	const version5 = findName(5);
	if (family1 && version5) {
		const baseHex = await sha256Hex(utf8Encoder.encode(`${family1}\0${version5}\0${findName(8)}`));
		keyParts = [utf8Encoder.encode(baseHex)];
	}
	const head = tables.head;
	if (head && head.byteLength >= 46) {
		if (keyParts) keyParts.push(head.subarray(4, 8));
		const macStyle = new DataView(head.buffer, head.byteOffset, head.byteLength).getUint16(44, false);
		bold = (macStyle & 1) !== 0;
		italic = (macStyle & 2) !== 0;
	}
	const os2 = tables["OS/2"];
	if (os2 && os2.byteLength >= 64) {
		if (keyParts) keyParts.push(os2.subarray(58, 62));
		const fsSelection = new DataView(os2.buffer, os2.byteOffset, os2.byteLength).getUint16(62, false);
		bold = (fsSelection & 32) !== 0;
		italic = (fsSelection & 1) !== 0 || (fsSelection & 512) !== 0;
	}
	let familyKey = "";
	if (keyParts) {
		let total = 0;
		for (let i = 0; i < keyParts.length; i++) total += keyParts[i].byteLength;
		const combined = new Uint8Array(total);
		let offset = 0;
		for (let i = 0; i < keyParts.length; i++) {
			combined.set(keyParts[i], offset);
			offset += keyParts[i].byteLength;
		}
		familyKey = await sha256Hex(combined);
	}
	const menuFamily = findLocalized(1) || findLocalized(16, 4, 6);
	const menuStyle = findLocalized(2) || findLocalized(17);
	const fullName = findLocalized(4, 6, 16, 1);
	if (!fullName) return null;
	return {
		index,
		fullName,
		family: findLocalized(16, 1),
		style: findLocalized(17, 2),
		postscriptName: findName(6),
		names,
		menuFamily,
		menuStyle,
		familyKey,
		bold,
		italic,
	};
}

async function probeSFNTFaces(source) {
	let fileSize = 0;
	let headBytes = null;
	let rawBytes = null;
	try {
		if (source instanceof Blob) {
			fileSize = source.size;
			if (fileSize < 12) return null;
			headBytes = new Uint8Array(await source.slice(0, Math.min(fileSize, SFNT_HEAD_PREFETCH)).arrayBuffer());
		} else if (ArrayBuffer.isView(source)) {
			rawBytes = new Uint8Array(source.buffer, source.byteOffset, source.byteLength);
			fileSize = rawBytes.byteLength;
			if (fileSize < 12) return null;
			headBytes = rawBytes;
		} else if (source instanceof ArrayBuffer) {
			rawBytes = new Uint8Array(source);
			fileSize = rawBytes.byteLength;
			if (fileSize < 12) return null;
			headBytes = rawBytes;
		} else {
			return null;
		}
		if (headBytes.byteLength < 12) return null;
		const readRange = async (offset, length) => {
			if (offset < 0 || length < 0 || offset + length > fileSize) return null;
			if (rawBytes) return rawBytes.subarray(offset, offset + length);
			if (offset + length <= headBytes.byteLength) return headBytes.subarray(offset, offset + length);
			const buf = await source.slice(offset, offset + length).arrayBuffer();
			return buf.byteLength === length ? new Uint8Array(buf) : null;
		};
		const headView = new DataView(headBytes.buffer, headBytes.byteOffset, headBytes.byteLength);
		const sig = headView.getUint32(0, false);
		let offsets;
		if (isValidSFNTVersion(sig)) {
			offsets = [0];
		} else if (sig === 0x74746366) {
			const version = headView.getUint32(4, false);
			const count = headView.getUint32(8, false);
			if (version !== 0x00010000 && version !== 0x00020000) return null;
			if (count === 0 || count > SFNT_MAX_FACES || count > Math.floor((fileSize - 12) / 4)) return null;
			const rawOffsets = await readRange(12, count * 4);
			if (!rawOffsets) return null;
			const offView = new DataView(rawOffsets.buffer, rawOffsets.byteOffset, rawOffsets.byteLength);
			offsets = new Array(count);
			for (let i = 0; i < count; i++) {
				const off = offView.getUint32(i * 4, false);
				if (off > fileSize - 12) return null;
				offsets[i] = off;
			}
		} else {
			return null;
		}
		const faces = [];
		const tableCache = new Map();
		for (let index = 0; index < offsets.length; index++) {
			const faceOffset = offsets[index];
			const sfntHeader = faceOffset === 0 ? headBytes.subarray(0, 12) : await readRange(faceOffset, 12);
			if (!sfntHeader) return null;
			const sfntView = new DataView(sfntHeader.buffer, sfntHeader.byteOffset, sfntHeader.byteLength);
			if (!isValidSFNTVersion(sfntView.getUint32(0, false))) return null;
			const tableCount = sfntView.getUint16(4, false);
			const dirOffset = faceOffset + 12;
			if (tableCount === 0 || tableCount > SFNT_MAX_TABLES || tableCount > Math.floor((fileSize - dirOffset) / 16)) return null;
			const directory = await readRange(dirOffset, tableCount * 16);
			if (!directory) return null;
			const dirView = new DataView(directory.buffer, directory.byteOffset, directory.byteLength);
			const seenTags = new Set();
			const tables = {};
			for (let i = 0; i < tableCount; i++) {
				const base = i * 16;
				const tag = String.fromCharCode(directory[base], directory[base + 1], directory[base + 2], directory[base + 3]);
				const start = dirView.getUint32(base + 8, false);
				const length = dirView.getUint32(base + 12, false);
				if (start > fileSize || length > fileSize - start || seenTags.has(tag)) return null;
				seenTags.add(tag);
				if (tag !== "name" && tag !== "head" && tag !== "OS/2") continue;
				if (length > SFNT_MAX_TABLE_BYTES) return null;
				const cacheKey = `${start}:${length}`;
				let data = tableCache.get(cacheKey);
				if (!data) {
					data = length > 0 ? await readRange(start, length) : new Uint8Array(0);
					if (!data) return null;
					tableCache.set(cacheKey, data);
				}
				tables[tag] = data;
			}
			const face = await buildTableFaceInfo(tables, index);
			if (!face) return null;
			faces.push(face);
		}
		return faces.length ? faces : null;
	} catch {
		return null;
	}
}

export function textFontSource(font) {
	return font.embedded ? "embedded" : font.file || ["stored", "upload"].includes(font.source) ? "upload" : "system";
}

export function groupFontRangeLocally(fonts, start, end, offset = 0) {
	const count = end - start;
	const groups = [];
	const keys = new Array(count);
	const styles = new Map();
	const ambiguous = new Set();
	for (let i = 0; i < count; i++) {
		const font = fonts[start + i];
		const familyKey = font?.familyKey || "";
		const key = `${familyKey}\0${textFontSource(font)}`;
		keys[i] = key;
		if (!familyKey) continue;
		const styleBit = (font.bold ? 1 : 0) | (font.italic ? 2 : 0);
		const prevMask = styles.get(key) || 0;
		if (prevMask & (1 << styleBit)) ambiguous.add(key);
		styles.set(key, prevMask | (1 << styleBit));
	}
	const indexes = new Map();
	for (let i = 0; i < count; i++) {
		const font = fonts[start + i];
		const key = keys[i];
		const index = offset + i;
		if (!font?.familyKey || ambiguous.has(key)) {
			groups.push([index]);
			continue;
		}
		let groupIdx = indexes.get(key);
		if (groupIdx === undefined) {
			groupIdx = groups.length;
			indexes.set(key, groupIdx);
			groups.push([index]);
		} else {
			groups[groupIdx].push(index);
		}
	}
	return groups;
}

function stripSubsetFontPrefix(name) {
	const value = String(name || "").trim();
	return /^[A-Z]{6}\+/.test(value) ? value.slice(7).trim() : value;
}

export function normalizeFontAlias(name) {
	let cleaned = stripSubsetFontPrefix(name).replace(/\\/g, "/");
	const slash = cleaned.lastIndexOf("/");
	if (slash >= 0) cleaned = cleaned.slice(slash + 1);
	cleaned = cleaned.replace(/\.(?:ttf|otf|ttc|otc|woff2?|pfb|pfa)$/i, "");
	return cleaned.normalize("NFKC").toLocaleLowerCase().replace(/[\s_-]+/g, "");
}

export function fontChoiceStyle(font) {
	const style = String(font?.style || font?.menuStyle || "");
	const bold = typeof font?.bold === "boolean" ? font.bold : BOLD_STYLE_RE.test(style);
	const italic = typeof font?.italic === "boolean" ? font.italic : ITALIC_STYLE_RE.test(style);
	return { bold, italic };
}

export function fontChoiceAliases(font) {
	if (!font || typeof font !== "object") return new Set();
	const namesLen = font.names?.length || 0;
	const sig = `${font.postscriptName || ""}\0${font.fullName || ""}\0${font.family || ""}\0${font.menuFamily || ""}\0${font.name || ""}\0${font.fontName || ""}\0${font.familyName || ""}\0${namesLen}`;
	const cached = fontAliasesCache.get(font);
	if (cached && cached.sig === sig) return cached.set;
	const set = new Set();
	const add = value => {
		const norm = normalizeFontAlias(value);
		if (norm) set.add(norm);
	};
	add(font.postscriptName);
	add(font.fullName);
	add(font.family);
	add(font.menuFamily);
	add(font.name);
	add(font.fontName);
	add(font.familyName);
	for (const alias of font.names || []) add(alias);
	fontAliasesCache.set(font, { sig, set });
	return set;
}

export function fontAliasesIntersect(a, b) {
	if (!a.size || !b.size) return false;
	for (const value of a) if (b.has(value)) return true;
	return false;
}
