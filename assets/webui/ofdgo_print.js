import { sanitizeFileName, stripDocumentExtensions } from "./ofdgo_util.js";

const BROWSER_PRINT_DESTROYED_TIMEOUT_MS = 60000;
const BROWSER_PRINT_FALLBACK_DELAY_MS = 800;
const PRINT_PREVIEW_LRU_LIMIT = 8;
let printQueue = Promise.resolve();
let printInstanceSequence = 0;

export class PrintDialog {
	constructor(options) {
		Object.assign(this, options);
		this.instanceId = String(++printInstanceSequence);
		const panel = this.panel || document.querySelector("#printPanel");
		this.el = Object.fromEntries(["Panel", "Form", "Settings", "Printer", "Format", "Properties", "Copies", "Collation", "Duplex", "BackReverse", "BackRotate", "Contents", "Scope", "Range", "Parity", "Reverse", "ExcelLayout", "ExcelAutoLandscape", "Mode", "Paper", "Width", "Height", "Orientation", "Scaling", "Scale", "MarginTop", "MarginRight", "MarginBottom", "MarginLeft", "Grid", "PageOrder", "Gap", "Binding", "BookletSheets", "SheetFrom", "SheetTo", "Overlap", "Sides", "Rotate", "Grayscale", "Borders", "CropMarks", "Raster", "DPI", "DPIValue", "TileOnlyLarge", "Labels", "Preview", "Previous", "Next", "PreviewNumber", "PageControl", "PageCount", "Status", "Spinner", "ProgressTrack", "ProgressBar", "Cancel", "Submit"].map(name => [name, name === "Panel" ? panel : panel.querySelector(`#print${name}`)]));
		this.printerOptions = this.el.Printer.innerHTML;
		this.paperOptions = this.el.Paper.innerHTML;
		this.settings = new WeakMap();
		this.queue = Promise.resolve();
		this.sequence = 0;
		this.runningSequence = 0;
		this.urls = [];
		this.previewURL = null;
		this.previewOwned = false;
		this.previewLRU = new Map();
		this.previewLRULayout = null;
		this.pendingPreviewCleanup = false;
		this.pendingDiscardContexts = [];
		this.nativePrintSubmitted = false;
		this.nativePrintWait = null;
		this.workersPromise = null;
		this.aborting = false;
		this.el.Settings.addEventListener("input", event => { if (event.target === this.el.Printer) this.choosePrinter(); else if (event.target !== this.el.Format) this.schedule(); });
		this.el.Properties.addEventListener("click", () => this.properties());
		this.el.Form.addEventListener("submit", event => { event.preventDefault(); this.print(); });
		this.el.Cancel.addEventListener("click", () => {
			if (this.aborting) return;
			if (this.running && this.waiting !== "native") { this.abortPrint(); return; }
			this.el.Panel.close();
		});
		this.el.Panel.addEventListener("close", () => this.close());
		this.el.Panel.addEventListener("cancel", event => {
			if (this.waiting === "native" || this.aborting) { event.preventDefault(); return; }
			if (this.running) { event.preventDefault(); this.abortPrint(); }
		});
		this.el.Previous.addEventListener("click", () => this.preview(this.side - 1));
		this.el.Next.addEventListener("click", () => this.preview(this.side + 1));
		this.el.PreviewNumber.addEventListener("change", () => this.preview(Number(this.el.PreviewNumber.value) - 1));
		this.el.PreviewNumber.addEventListener("keydown", event => {
			if (event.key !== "Enter") return;
			event.preventDefault();
			if (!event.repeat) this.el.PreviewNumber.dispatchEvent(new Event("change"));
		});
		this.observer = new ResizeObserver(([entry]) => { this.previewSize = entry.contentRect; this.resize(); });
		this.observer.observe(this.el.Preview);
		this.printMedia = typeof window.matchMedia === "function" ? window.matchMedia("print") : null;
		this.browserPrintTimer = 0;
		this.destroyedPrintTimer = 0;
		this.browserPrintBlurred = false;
		this.browserPrintMediaMatched = false;
		this.browserPrinting = false;
		this.scheduleBrowserPrintFallback = () => {
			if (this.waiting !== "browser" || this.browserPrinting) return;
			clearTimeout(this.browserPrintTimer);
			this.browserPrintTimer = setTimeout(() => {
				this.browserPrintTimer = 0;
				if (this.waiting === "browser" && !this.browserPrinting && !this.printMedia?.matches && document.hasFocus()) this.finishPrint("打印窗口已关闭");
			}, BROWSER_PRINT_FALLBACK_DELAY_MS);
		};
		this.browserPrintBlur = () => {
			if (this.waiting !== "browser") return;
			this.browserPrintBlurred = true;
			clearTimeout(this.browserPrintTimer);
			this.browserPrintTimer = 0;
		};
		this.browserPrintFocus = () => {
			if (this.waiting !== "browser" || !this.browserPrintBlurred || this.printMedia?.matches) return;
			this.browserPrinting = false;
			this.scheduleBrowserPrintFallback();
		};
		this.browserPrintMediaChange = event => {
			if (this.waiting !== "browser") return;
			if (event.matches) {
				this.browserPrintMediaMatched = true;
				this.browserPrinting = true;
				clearTimeout(this.browserPrintTimer);
				this.browserPrintTimer = 0;
			} else {
				this.browserPrinting = false;
				if (this.browserPrintMediaMatched) this.scheduleBrowserPrintFallback();
			}
		};
		this.browserPrintVisibility = () => {
			if (this.waiting !== "browser") return;
			if (document.visibilityState !== "visible") {
				this.browserPrintBlurred = true;
				clearTimeout(this.browserPrintTimer);
				this.browserPrintTimer = 0;
			} else if (this.browserPrintBlurred && !this.printMedia?.matches) {
				this.browserPrinting = false;
				this.scheduleBrowserPrintFallback();
			}
		};
		this.afterPrint = () => {
			this.browserPrinting = false;
			if (this.waiting === "browser") this.finishPrint("打印窗口已关闭");
		};
		this.beforePrint = () => {
			if (this.waiting === "browser") {
				this.browserPrinting = true;
				clearTimeout(this.browserPrintTimer);
				this.browserPrintTimer = 0;
			}
			if (!this.context || !this.el.Panel.open) return;
			const root = document.querySelector("#ofdgoPrintDocument");
			const owned = Boolean(this.releasePrint && root?.dataset.printOwner === this.instanceId);
			if (!owned || !root.children.length) {
				this.root = root || this.createRoot();
				if (this.root.dataset.printOwner && !owned) {
					for (const img of this.root.querySelectorAll("img")) img.src = "";
				}
				delete this.root.dataset.printOwner;
				this.root.textContent = "请先在OFDGo中打开打印预览，准备完整文档后打印";
			}
		};
		window.addEventListener("afterprint", this.afterPrint);
		window.addEventListener("beforeprint", this.beforePrint);
	}

	open(context) {
		if (this.context || this.waiting || this.destroyed) return;
		const saved = this.settings.get(context.tab)?.get(context.document);
		this.context = context;
		this.restoring = true;
		this.prepared = false;
		this.preparedExcelKey = "";
		this.layout = null;
		this.clearPreviewCache();
		this.job = this.profile = null;
		this.side = 0;
		this.sequence++;
		this.el.Printer.innerHTML = this.printerOptions;
		this.el.Paper.innerHTML = this.paperOptions;
		this.el.Form.reset();
		this.orientation = saved?.orientation ?? this.el.Orientation.value;
		this.duplexBeforeBooklet = saved?.duplex ?? this.el.Duplex.value;
		this.scalingBeforeBooklet = saved?.scaling ?? this.el.Scaling.value;
		this.restore(saved);
		this.mode = this.el.Mode.value;
		if (!saved) this.el.Scope.value = context.selection.length ? "selected" : "all";
		this.el.Scope.querySelector('option[value="selected"]').disabled = !context.selection.length;
		this.el.Sides.value = this.manual() ? "front" : "all";
		if (!saved) this.el.Contents.value = context.annotations ? "documentAndAnnotations" : "document";
		this.status();
		this.el.Preview.replaceChildren();
		this.show(this.el.Panel);
		this.loadDevices(saved);
	}

	isDevice() { return this.el.Printer.value.startsWith("device:"); }
	manual() { return this.el.Duplex.value.startsWith("manual"); }

	createPaperOption(paper) {
		const option = new Option(paper.name, paper.id ? `id:${paper.id}` : `${paper.width},${paper.height}`);
		option.dataset.paperId = paper.id || "";
		option.dataset.width = String(paper.width);
		option.dataset.height = String(paper.height);
		return option;
	}

	selectPaper(options, customPaper) {
		const el = this.el.Paper;
		const paperId = options?.paperId || "";
		const width = options?.width, height = options?.height;
		let matched = paperId ? [...el.options].find(option => option.dataset.paperId === paperId) : null;
		if (!matched && width > 0 && height > 0) {
			matched = [...el.options].find(option => option.value === `${width},${height}` || Number(option.dataset.width) === width && Number(option.dataset.height) === height);
		}
		if (matched) {
			el.value = matched.value;
			return true;
		}
		if (customPaper && width > 0 && height > 0) {
			el.value = "custom";
			this.el.Width.value = width;
			this.el.Height.value = height;
			return true;
		}
		el.value = "";
		return false;
	}

	releaseSideURL(url, owned) {
		if (!url) return;
		if (owned) URL.revokeObjectURL(url);
		else if (!url.startsWith("blob:")) this.nativeHost?.call("release", {svgUrl:url}).catch(() => {});
	}

	isPreviewURLCached(url) {
		if (!url || !this.previewLRU.size) return false;
		for (const entry of this.previewLRU.values()) {
			if (entry.url === url) return true;
		}
		return false;
	}

	clearPreviewCache() {
		if (this.previewLRU.size) {
			for (const entry of this.previewLRU.values()) {
				if (entry.url && entry.url !== this.previewURL) {
					this.releaseSideURL(entry.url, entry.owned);
				}
			}
			this.previewLRU.clear();
		}
		this.previewLRULayout = null;
	}

	getPreviewLRU(index) {
		if (this.previewLRULayout !== this.layout) return null;
		const entry = this.previewLRU.get(index);
		if (!entry) return null;
		this.previewLRU.delete(index);
		this.previewLRU.set(index, entry);
		return entry;
	}

	putPreviewLRU(layout, index, entry) {
		if (!layout || !entry?.url) return;
		if (this.previewLRULayout !== layout) {
			this.clearPreviewCache();
			this.previewLRULayout = layout;
		}
		const prev = this.previewLRU.get(index);
		if (prev && prev.url !== entry.url && prev.url !== this.previewURL) {
			this.releaseSideURL(prev.url, prev.owned);
		}
		this.previewLRU.delete(index);
		this.previewLRU.set(index, entry);
		if (this.previewLRU.size > PRINT_PREVIEW_LRU_LIMIT) {
			for (const [oldSide, oldEntry] of this.previewLRU) {
				if (this.previewLRU.size <= PRINT_PREVIEW_LRU_LIMIT) break;
				if (oldSide === index || oldEntry.url === this.previewURL) continue;
				this.previewLRU.delete(oldSide);
				this.releaseSideURL(oldEntry.url, oldEntry.owned);
			}
		}
	}

	clearPreviewURL() {
		if (!this.previewURL) return;
		if (!this.isPreviewURLCached(this.previewURL)) {
			this.releaseSideURL(this.previewURL, this.previewOwned);
		}
		this.previewURL = null;
		this.previewOwned = false;
	}

	waitNativePrint() {
		if (!this.nativePrintSubmitted || !this.nativeHost) return this.nativePrintWait || Promise.resolve();
		if (!this.nativePrintWait) {
			this.nativePrintWait = this.nativeHost.call("window.waitPrint", {}).catch(() => {}).finally(() => {
				this.nativePrintSubmitted = false;
				this.nativePrintWait = null;
			});
		}
		return this.nativePrintWait;
	}

	async loadDevices(saved) {
		const sequence = ++this.sequence;
		const selected = saved?.values.Printer;
		this.loading = true;
		this.controls();
		const browser = this.el.Printer.querySelector('option[value="browser"]');
		browser.disabled = !!this.nativeHost || typeof window.print !== "function";
		if (browser.disabled) this.el.Printer.value = "pdf";
		try {
			if (this.nativeHost) {
				this.status("正在读取设备", true);
				const capabilities = await this.nativeHost.call("print.capabilities", {});
				if (!this.current(sequence)) return;
				this.capabilities = capabilities;
				browser.disabled = !capabilities.systemDialog;
				const printers = capabilities.direct ? await this.nativeHost.call("print.printers", {}) : [];
				if (!this.current(sequence)) return;
				for (const printer of printers) this.el.Printer.add(new Option(printer.name, `device:${printer.name}`));
				const printer = printers.find(printer => printer.default) || printers[0];
				this.el.Printer.value = printer ? `device:${printer.name}` : capabilities.systemDialog ? "browser" : "pdf";
			}
		} catch (error) { if (this.current(sequence)) this.status(error.message); }
		finally {
			if (this.current(sequence)) {
				this.loading = false;
				if ([...this.el.Printer.options].some(option => option.value === selected && !option.disabled)) this.el.Printer.value = selected;
				await this.choosePrinter(this.el.Printer.value === selected ? saved : null);
			}
		}
	}

	async choosePrinter(saved) {
		const sequence = ++this.sequence;
		const previousOption = this.el.Paper.selectedOptions[0];
		const paper = this.el.Paper.value === "custom" || this.el.Paper.value === "source"
			? this.el.Paper.value
			: previousOption?.dataset.width ? `${previousOption.dataset.width},${previousOption.dataset.height}` : this.el.Paper.value;
		this.layout = this.job = this.profile = null;
		this.clearPreviewCache();
		this.loading = true;
		this.status();
		this.controls();
		if (!this.isDevice()) {
			this.el.Paper.innerHTML = this.paperOptions;
			this.el.Paper.value = paper;
			if (!this.el.Paper.value) {
				const [width, height] = paper.split(",").map(Number);
				if (width > 0 && height > 0 && Number.isFinite(width) && Number.isFinite(height)) {
					this.el.Paper.value = "custom";
					this.el.Width.value = width;
					this.el.Height.value = height;
				} else this.el.Paper.value = "210,297";
			}
		}
		this.el.Properties.hidden = true;
		try {
			if (this.isDevice()) {
				this.status("正在读取纸张", true);
				const profile = await this.nativeHost.call("print.query", {printer:this.el.Printer.value.slice(7), copies:1, duplex:"simplex"});
				if (!this.current(sequence)) return;
				this.profile = profile;
				this.el.Paper.replaceChildren(...profile.papers.map(paper => this.createPaperOption(paper)));
				if (profile.customPaper) this.el.Paper.add(new Option("自定尺寸", "custom"));
				if (!this.selectPaper(profile.options, profile.customPaper)) throw new Error("设备默认纸张不在支持列表中");
				this.el.Orientation.value = profile.options.orientation;
				if (Number(profile.maxCopies) > 0) this.el.Copies.max = String(Math.trunc(Number(profile.maxCopies)));
				else this.el.Copies.removeAttribute("max");
				this.el.Copies.value = 1;
				this.el.Grayscale.checked = profile.options.color === "grayscale";
				this.el.Grayscale.disabled = !profile.color;
				this.el.Properties.hidden = !profile.properties;
			} else {
				this.el.Copies.removeAttribute("max");
				this.el.Grayscale.disabled = false;
			}
		} catch (error) { if (this.current(sequence)) { this.status(error.message); return; } }
		finally { if (this.current(sequence)) { this.loading = false; this.controls(); } }
		if (this.current(sequence)) {
			this.restore(saved);
			if (this.el.Scope.value === "selected" && !this.context.selection.length) this.el.Scope.value = "all";
			this.restoring = false;
			this.schedule();
		}
	}

	async properties() {
		if (!this.isDevice() || this.running || this.loading) return;
		const sequence = this.sequence;
		const printer = this.el.Printer.value.slice(7);
		this.loading = true;
		this.status("正在打开属性", true);
		this.controls();
		let before = null;
		let after = null;
		let failed = null;
		try {
			before = await this.nativeHost.call("print.query", {printer}).catch(() => null);
			if (!this.current(sequence)) return;
			await this.nativeHost.call("print.properties", {printer});
			if (!this.current(sequence)) return;
			after = await this.nativeHost.call("print.query", {printer});
		} catch (error) {
			failed = error;
		} finally {
			if (this.current(sequence)) {
				this.loading = false;
				if (failed) {
					this.status(failed.message);
					this.controls();
				} else if (after) {
					this.syncDeviceProfile(before, after);
					this.controls();
					this.schedule();
				} else {
					this.controls();
				}
			}
		}
	}

	syncDeviceProfile(before, after) {
		const el = this.el;
		const currentPaper = el.Paper.value;
		const currentWidth = el.Width.value;
		const currentHeight = el.Height.value;
		el.Paper.replaceChildren(...after.papers.map(paper => this.createPaperOption(paper)));
		if (after.customPaper) el.Paper.add(new Option("自定尺寸", "custom"));
		const paperChanged = !before || (after.options.paperId || "") !== (before.options.paperId || "") || after.options.width !== before.options.width || after.options.height !== before.options.height;
		if (!paperChanged) {
			el.Paper.value = currentPaper;
			if (el.Paper.value === "custom") {
				el.Width.value = currentWidth;
				el.Height.value = currentHeight;
			}
		}
		if (paperChanged || !el.Paper.value) {
			this.selectPaper(after.options, after.customPaper);
		}
		if (!el.Paper.value && el.Paper.options.length) el.Paper.selectedIndex = 0;
		if (before && after.options.orientation && after.options.orientation !== before.options.orientation && el.Mode.value !== "booklet") {
			el.Orientation.value = after.options.orientation;
		}
		if (before && after.options.duplex && after.options.duplex !== before.options.duplex) {
			if ([...el.Duplex.options].some(option => option.value === after.options.duplex)) el.Duplex.value = after.options.duplex;
		}
		const maxCopies = Number(after.maxCopies) > 0 ? Math.trunc(Number(after.maxCopies)) : 0;
		if (maxCopies > 0) el.Copies.max = String(maxCopies);
		else el.Copies.removeAttribute("max");
		if (before && after.options.copies > 0 && after.options.copies !== before.options.copies) {
			el.Copies.value = maxCopies > 0 ? Math.min(maxCopies, after.options.copies) : after.options.copies;
		} else if (maxCopies > 0 && Number(el.Copies.value) > maxCopies) {
			el.Copies.value = maxCopies;
		}
		el.Grayscale.disabled = !after.color;
		if (!after.color) el.Grayscale.checked = after.options.color === "grayscale";
		else if (before && after.options.color && after.options.color !== before.options.color) el.Grayscale.checked = after.options.color === "grayscale";
		el.Properties.hidden = !after.properties;
		this.profile = after;
	}

	deviceOptions() {
		const option = this.el.Paper.selectedOptions[0];
		const [width, height] = this.el.Paper.value === "custom"
			? [Number(this.el.Width.value), Number(this.el.Height.value)]
			: option?.dataset.width ? [Number(option.dataset.width), Number(option.dataset.height)] : this.el.Paper.value.split(",").map(Number);
		const paperId = this.el.Paper.value === "custom" ? "" : option?.dataset.paperId || "";
		const manual = this.manual(), partial = this.el.Sides.value !== "all";
		return {printer:this.el.Printer.value.slice(7), ...(paperId ? {paperId} : {}), width, height, orientation:this.el.Orientation.value,
			copies:Number(this.el.Copies.value), collation:this.el.Collation.checked ? "collated" : "uncollated",
			duplex:manual || partial ? "simplex" : this.el.Duplex.value, color:this.el.Grayscale.checked ? "grayscale" : "color",
			scale:1, pagesPerSide:1, margins:{top:0,right:0,bottom:0,left:0},
			...(this.capabilities?.backgrounds ? {backgrounds:true} : {}), ...(this.capabilities?.headersFooters ? {headersFooters:false} : {})};
	}

	options(profile) {
		const el = this.el;
		const number = name => {
			const value = Number(el[name].value);
			if (!el[name].value.trim() || !Number.isFinite(value)) throw new Error("请输入有效数值");
			return value;
		};
		const option = el.Paper.selectedOptions[0];
		let [paperWidth, paperHeight] = el.Paper.value === "source" ? [0, 0]
			: el.Paper.value === "custom" ? [number("Width"), number("Height")]
			: option?.dataset.width ? [Number(option.dataset.width), Number(option.dataset.height)] : el.Paper.value.split(",").map(Number);
		if (el.Orientation.value === "landscape") [paperWidth, paperHeight] = [paperHeight, paperWidth];
		if (profile) [paperWidth, paperHeight] = [profile.width, profile.height];
		const scope = el.Scope.value;
		const [rows, columns] = el.Grid.value.split(",").map(Number);
		if (scope === "selected" && !this.context.selection.length) throw new Error("未选择页面");
		if (scope === "range" && !el.Range.value.trim()) throw new Error("请输入页码范围");
		const manual = this.manual(), duplex = el.Duplex.value.replace("manualL", "l").replace("manualS", "s");
		if (manual && this.isDevice() && number("Copies") !== 1) throw new Error("手动双面每次仅支持1份");
		return {
			...(scope === "current" ? {pages:[this.context.page]} : scope === "selected" ? {pages:this.context.selection} : scope === "range" ? {pageRange:el.Range.value.trim()} : {}),
			mode:el.Mode.value, scaling:el.Scaling.value, paperWidth, paperHeight,
			margins:{top:number("MarginTop"), right:number("MarginRight"), bottom:number("MarginBottom"), left:number("MarginLeft")},
			...(profile ? {printableArea:{x:profile.printableArea.x, y:profile.printableArea.y, w:profile.printableArea.width, h:profile.printableArea.height}} : {}),
			copies:this.isDevice() ? number("Copies") : 1, collate:el.Collation.checked, duplex,
			scale:el.Scale.disabled ? 1 : number("Scale") / 100, rotate:el.Rotate.checked, reverse:el.Reverse.checked !== (manual && el.Sides.value === "back" && el.BackReverse.checked), parity:el.Parity.value, sides:el.Sides.value,
			backRotate:manual && el.BackRotate.checked,
			rows, columns, pageOrder:el.PageOrder.value, gap:el.Gap.disabled ? 0 : number("Gap"), binding:el.Binding.value, bookletSheets:!el.BookletSheets.disabled && el.BookletSheets.value ? number("BookletSheets") : 0, overlap:el.Overlap.disabled ? 0 : number("Overlap"),
			...(el.Mode.value === "booklet" ? {sheetFrom:el.SheetFrom.value ? number("SheetFrom") : 0, sheetTo:el.SheetTo.value ? number("SheetTo") : 0} : {}),
			...(this.context?.xlsxSheetPrint ? {excelLayout:el.ExcelLayout.value, excelAutoLandscape:!el.ExcelAutoLandscape.disabled && el.ExcelAutoLandscape.checked} : {}),
			contents:el.Contents.value, grayscale:el.Grayscale.checked, borders:el.Borders.checked, cropMarks:el.CropMarks.checked, raster:el.Raster.checked, dpi:number("DPI"), tileOnlyLarge:el.TileOnlyLarge.checked, labels:el.Labels.checked
		};
	}

	schedule() {
		const el = this.el, mode = el.Mode.value;
		const source = el.Paper.querySelector('option[value="source"]');
		if (source) source.disabled = mode !== "single";
		if (mode !== "single" && el.Paper.value === "source") el.Paper.value = "210,297";
		if (mode === "booklet" && this.mode !== "booklet") {
			this.orientation = el.Orientation.value;
			this.duplexBeforeBooklet = el.Duplex.value;
			this.scalingBeforeBooklet = el.Scaling.value;
			el.Scaling.value = "shrink";
			el.Duplex.value = this.isDevice() && !this.profile?.duplex ? "manualShortEdge" : "shortEdge";
		} else if (mode !== "booklet" && this.mode === "booklet") {
			el.Orientation.value = this.orientation;
			el.Duplex.value = this.duplexBeforeBooklet;
			el.Scaling.value = this.scalingBeforeBooklet;
		}
		if (mode === "booklet") el.Orientation.value = "landscape";
		this.mode = mode;
		if (this.isDevice() && !this.profile?.duplex && ["longEdge", "shortEdge"].includes(el.Duplex.value)) el.Duplex.value = el.Duplex.value === "longEdge" ? "manualLongEdge" : "manualShortEdge";
		if (mode === "booklet" && el.Duplex.value === "simplex") el.Duplex.value = this.isDevice() && !this.profile?.duplex ? "manualShortEdge" : "shortEdge";
		if (el.Duplex.value === "simplex") el.Sides.value = "all";
		const isManual = this.manual();
		el.Sides.querySelector('option[value="all"]').disabled = isManual;
		if (isManual && el.Sides.value === "all") el.Sides.value = "front";
		for (const option of el.Duplex.options) option.disabled = this.isDevice() && !this.profile?.duplex && ["longEdge", "shortEdge"].includes(option.value) || mode === "booklet" && ["simplex", "longEdge", "manualLongEdge"].includes(option.value);
		el.Orientation.disabled = mode === "booklet" || el.Paper.value === "source";
		const rows = {device:this.isDevice(), export:el.Printer.value === "pdf", sides:el.Duplex.value !== "simplex", manual:isManual, range:el.Scope.value === "range", xlsx:Boolean(this.context?.xlsxSheetPrint), paper:el.Paper.value === "custom", scale:el.Scaling.value === "custom" || mode === "poster", multiple:mode === "multiple", gap:mode === "multiple" || mode === "booklet", booklet:mode === "booklet", poster:mode === "poster"};
		for (const row of el.Panel.querySelectorAll("[data-print-row]")) {
			row.hidden = !rows[row.dataset.printRow];
			for (const input of row.querySelectorAll("input, select")) {
				input.disabled = row.hidden;
			}
		}
		el.ExcelAutoLandscape.disabled = !rows.xlsx || el.ExcelLayout.value === "sheet";
		el.Scaling.disabled = mode === "poster" || mode === "booklet";
		el.DPI.disabled = !el.Raster.checked && !el.Grayscale.checked;
		const sequence = ++this.sequence;
		this.layout = null;
		this.clearPreviewCache();
		this.job = null;
		this.status();
		this.controls();
		clearTimeout(this.timer);
		this.timer = setTimeout(() => {
			this.queue = this.queue.catch(() => {}).then(() => this.refresh(sequence));
		}, 160);
	}

	reload(updates) {
		if (!this.context || this.destroyed) return;
		if (updates) Object.assign(this.context, updates);
		this.prepared = false;
		this.preparedExcelKey = "";
		this.layout = null;
		this.clearPreviewCache();
		this.job = null;
		this.previewSequence = (this.previewSequence || 0) + 1;
		this.schedule();
	}

	async refresh(sequence) {
		if (!this.current(sequence)) return;
		const context = this.context;
		try {
			if (!this.el.Form.checkValidity()) {
				this.status("请检查打印设置");
				return;
			}
			this.status("正在准备预览", true);
			const deviceOptions = this.isDevice() ? this.deviceOptions() : null;
			const profile = deviceOptions ? await this.nativeHost.call("print.query", deviceOptions) : null;
			if (!this.current(sequence)) return;
			this.profile = profile;
			const options = this.options(profile);
			const excelKey = context.xlsxSheetPrint ? `${options.excelLayout || ""}:${options.excelAutoLandscape ? 1 : 0}` : "";
			const needPrepare = !this.prepared || excelKey !== this.preparedExcelKey;
			const layout = await context.call(needPrepare ? "ofdgoPreparePrint" : "ofdgoLayoutPrint", options);
			if (!this.current(sequence)) return;
			this.prepared = true;
			this.preparedExcelKey = excelKey;
			this.layout = layout;
			if (this.isDevice()) {
				const maxCopies = Number(this.profile?.maxCopies) > 0 ? Math.trunc(Number(this.profile.maxCopies)) : 0;
				if (maxCopies > 0) this.el.Copies.max = String(maxCopies);
				else this.el.Copies.removeAttribute("max");
			}
			await this.preview(Math.min(this.side, layout.sides.length - 1));
			if (!this.current(sequence) || this.layout !== layout) return;
			this.job = {deviceOptions, fingerprint:profile?.fingerprint, manual:this.manual(), sides:options.sides, backContent:layout.backContent};
			const permissions = context.permissions;
			const permissionNotice = permissions?.declared && (!permissions.print || permissions.copies === 0)
				? "文件声明禁止打印，仍可打印"
				: permissions?.declared && permissions.copies > 0
					? `文件声明限印 ${permissions.copies} 份，仍可自由设置`
					: "";
			this.status(permissionNotice);
			if (layout.sides.some(side => side.placements.some(placement => placement.clipped))) this.status("内容超出可打印区域");
			if (this.manual() && options.sides === "back" && !layout.backContent) this.status("背面为空白");
		} catch (error) {
			if (this.current(sequence)) this.status(error.message);
		} finally {
			if (this.current(sequence)) this.controls();
		}
	}

	current(sequence = this.sequence) { return sequence === this.sequence && this.context && !this.context.tab.closed; }

	async preview(index) {
		if (!this.layout || this.running) return;
		if (!Number.isInteger(index) || index < 0 || index >= this.layout.sides.length) { this.controls(); return; }
		const sequence = this.sequence, preview = this.previewSequence = (this.previewSequence || 0) + 1;
		const layout = this.layout;
		this.side = index;
		this.controls();
		try {
			const cached = this.getPreviewLRU(index);
			let url, owned, blob, bytes, external, fromCache = false;
			if (cached) {
				({ url, owned, blob, bytes, external } = cached);
				fromCache = true;
			} else {
				const result = await this.context.call("ofdgoPrintSide", index);
				external = typeof result?.svgUrl === "string" && result.svgUrl.length > 0;
				if (!this.current(sequence) || preview !== this.previewSequence) {
					if (external) this.releaseSideURL(result.svgUrl, false);
					return;
				}
				blob = external ? null : new Blob([result?.svg || ""], {type:"image/svg+xml"});
				url = external ? result.svgUrl : URL.createObjectURL(blob);
				owned = !external;
				bytes = external ? (Number(result.svgBytes) || 0) : blob.size;
			}
			const img = new Image();
			img.src = url;
			try { await img.decode(); }
			catch (error) {
				if (fromCache) this.previewLRU.delete(index);
				if (url !== this.previewURL) this.releaseSideURL(url, owned);
				throw error;
			}
			if (!this.current(sequence) || preview !== this.previewSequence) {
				if (!fromCache) this.releaseSideURL(url, owned);
				return;
			}
			const previousURL = this.previewURL;
			const previousOwned = this.previewOwned;
			this.previewURL = url;
			this.previewOwned = owned;
			this.putPreviewLRU(layout, index, { url, owned, blob, bytes, external });
			const frame = document.createElement("div");
			frame.style.position = "relative";
			const frag = document.createDocumentFragment();
			frag.append(img);
			const side = this.layout.sides[index];
			const area = this.profile?.printableArea;
			if (area && side.width > 0 && side.height > 0) {
				const box = document.createElement("div");
				box.style.cssText = `position:absolute;left:${area.x / side.width * 100}%;top:${area.y / side.height * 100}%;width:${area.width / side.width * 100}%;height:${area.height / side.height * 100}%;border:1px dashed #88949e;pointer-events:none;box-sizing:border-box;`;
				frag.append(box);
			}
			frame.append(frag);
			this.el.Preview.replaceChildren(frame);
			if (previousURL && previousURL !== url && !this.isPreviewURLCached(previousURL)) {
				this.releaseSideURL(previousURL, previousOwned);
			}
			this.resize();
		} catch (error) { if (this.current(sequence) && preview === this.previewSequence) { this.status(error.message); this.layout = null; this.clearPreviewCache(); this.controls(); } }
	}

	resize() {
		const img = this.el.Preview.querySelector("img"), side = this.layout?.sides[this.side];
		if (!img || !side || !this.previewSize) return;
		const factor = Math.min(this.previewSize.width / side.width, this.previewSize.height / side.height);
		const width = `${Math.max(1, side.width * factor)}px`;
		const height = `${Math.max(1, side.height * factor)}px`;
		img.style.width = width;
		img.style.height = height;
		if (img.parentElement && img.parentElement !== this.el.Preview) {
			img.parentElement.style.width = width;
			img.parentElement.style.height = height;
		}
	}

	status(text = "", busy = false, completed = 0, total = 0) {
		this.el.Status.textContent = total ? `${text} · ${completed} / ${total}` : text;
		this.el.Spinner.hidden = !busy;
		this.el.ProgressTrack.hidden = !busy || !total;
		const ratio = total ? Math.max(0, Math.min(1, completed / total)) : 0;
		this.el.ProgressBar.style.transform = `scaleX(${ratio})`;
	}

	controls() {
		const count = this.layout?.sides.length || 0, busy = !!this.running || !!this.loading;
		this.el.DPIValue.textContent = this.el.DPI.value;
		this.el.Settings.disabled = busy;
		this.el.Submit.disabled = !count || !this.job || busy;
		if (this.el.Printer.value !== "pdf" && this.manual() && this.el.Sides.value === "back" && !this.layout?.backContent) this.el.Submit.disabled = true;
		this.el.Previous.disabled = busy || !count || this.side === 0;
		this.el.Next.disabled = busy || !count || this.side + 1 === count;
		this.el.PreviewNumber.disabled = busy || !count;
		this.el.PreviewNumber.parentElement?.classList.toggle("is-disabled", this.el.PreviewNumber.disabled);
		this.el.PreviewNumber.max = count || 1;
		this.el.PreviewNumber.value = count ? this.side + 1 : 1;
		this.el.PageCount.textContent = String(count);
		this.el.PageControl.style.setProperty("--page-width", `${String(count || 1).length + 0.5}ch`);
		this.el.Cancel.textContent = busy && this.waiting !== "native" ? "取消" : "关闭";
		this.el.Cancel.disabled = this.waiting === "native" || this.aborting;
	}

	restore(saved) {
		for (const [name, value] of Object.entries(saved?.values || {})) {
			if (name === "Printer") continue;
			const node = this.el[name];
			if (node.type === "checkbox") node.checked = value;
			else if (!node.options || [...node.options].some(option => option.value === value)) node.value = value;
		}
	}

	remember() {
		const context = this.context;
		if (!context || this.restoring) return;
		let settings = this.settings.get(context.tab);
		if (!settings) this.settings.set(context.tab, settings = new Map());
		const values = {};
		for (const [name, node] of Object.entries(this.el)) if (node.closest("#printSettings") && name !== "Sides" && node.matches("input, select")) values[name] = node.type === "checkbox" ? node.checked : node.value;
		settings.set(context.document, {values, orientation:this.orientation, duplex:this.duplexBeforeBooklet, scaling:this.scalingBeforeBooklet});
	}

	createRoot() {
		const root = document.createElement("div");
		root.id = "ofdgoPrintDocument";
		document.body.append(root);
		return root;
	}

	watchBrowserPrint() {
		this.clearBrowserPrintWatch();
		window.addEventListener("blur", this.browserPrintBlur);
		window.addEventListener("focus", this.browserPrintFocus);
		document.addEventListener("visibilitychange", this.browserPrintVisibility);
		this.printMedia?.addEventListener?.("change", this.browserPrintMediaChange);
	}

	clearBrowserPrintWatch() {
		clearTimeout(this.browserPrintTimer);
		this.browserPrintTimer = 0;
		clearTimeout(this.destroyedPrintTimer);
		this.destroyedPrintTimer = 0;
		this.browserPrintBlurred = false;
		this.browserPrintMediaMatched = false;
		this.browserPrinting = false;
		window.removeEventListener("blur", this.browserPrintBlur);
		window.removeEventListener("focus", this.browserPrintFocus);
		document.removeEventListener("visibilitychange", this.browserPrintVisibility);
		this.printMedia?.removeEventListener?.("change", this.browserPrintMediaChange);
	}

	armDestroyedPrintTimeout() {
		clearTimeout(this.destroyedPrintTimer);
		this.destroyedPrintTimer = setTimeout(async () => {
			this.destroyedPrintTimer = 0;
			if (this.destroyed && (this.waiting === "browser" || this.waiting === "native")) {
				if (this.nativePrintSubmitted || this.nativePrintWait) await this.waitNativePrint();
				if (this.destroyed && (this.waiting === "browser" || this.waiting === "native")) this.finishPrint();
			}
		}, BROWSER_PRINT_DESTROYED_TIMEOUT_MS);
	}

	async print() {
		if (!this.layout || !this.job || this.running) return;
		this.previewSequence++;
		if (this.el.Printer.value === "pdf") return this.pdf();
		const sequence = this.sequence, context = this.context;
		const job = this.job;
		this.running = "print";
		this.runningSequence = sequence;
		this.controls();
		this.status("正在等待打印", true);
		const previous = printQueue;
		let release;
		printQueue = new Promise(resolve => { release = resolve; });
		await previous;
		if (!this.current(sequence)) {
			release();
			if (this.running === "print" && this.runningSequence === sequence) {
				this.running = false;
				this.runningSequence = 0;
				if (!this.destroyed) this.controls();
			}
			return;
		}
		this.releasePrint = release;
		try {
			this.root = document.querySelector("#ofdgoPrintDocument") || this.createRoot();
			for (const img of this.root.querySelectorAll("img")) img.src = "";
			this.root.replaceChildren();
			this.root.dataset.printOwner = this.instanceId;
			const raster = this.el.Raster.checked || this.el.Grayscale.checked;
			const sides = this.layout.sides;
			const layout = this.layout;
			const pageSizeNames = new Map();
			const pageRules = [];
			const sidePageNames = new Array(sides.length);
			for (let i = 0; i < sides.length; i++) {
				const side = sides[i];
				const sizeKey = `${side.width}mm ${side.height}mm`;
				let pageName = pageSizeNames.get(sizeKey);
				if (!pageName) {
					pageName = `ofdgoPrintSize${pageSizeNames.size}`;
					pageSizeNames.set(sizeKey, pageName);
					pageRules.push(`@page ${pageName}{size:${sizeKey};margin:0}`);
				}
				sidePageNames[i] = pageName;
			}
			const style = document.createElement("style");
			style.textContent = pageRules.join("");
			const concurrency = Math.min(sides.length, raster ? 4 : 6);
			const sections = new Array(sides.length);
			let nextIndex = 0;
			let completed = 0;
			let totalBytes = 0;
			let firstError = null;
			this.status("正在准备纸面", true, 0, sides.length);
			const runWorker = async () => {
				while (!firstError) {
					if (!this.current(sequence)) throw new DOMException("打印已取消", "AbortError");
					const i = nextIndex++;
					if (i >= sides.length) break;
					const lru = this.previewLRULayout === layout ? this.previewLRU.get(i) : null;
					let url, owned, bytes;
					if (lru?.blob) {
						if (firstError || !this.current(sequence)) throw new DOMException("打印已取消", "AbortError");
						url = URL.createObjectURL(lru.blob);
						owned = true;
						bytes = lru.bytes || lru.blob.size;
					} else if (lru?.external && lru.url) {
						if (firstError || !this.current(sequence)) throw new DOMException("打印已取消", "AbortError");
						this.previewLRU.delete(i);
						if (this.previewURL === lru.url) {
							this.previewURL = null;
							this.previewOwned = false;
						}
						url = lru.url;
						owned = false;
						bytes = lru.bytes || 0;
					} else {
						const result = await context.call("ofdgoPrintSide", i);
						const external = typeof result?.svgUrl === "string" && result.svgUrl.length > 0;
						if (firstError || !this.current(sequence)) {
							if (external) this.releaseSideURL(result.svgUrl, false);
							throw new DOMException("打印已取消", "AbortError");
						}
						if (external) {
							url = result.svgUrl;
							owned = false;
							bytes = Number(result.svgBytes) || 0;
						} else {
							const blob = new Blob([result?.svg || ""], {type:"image/svg+xml"});
							url = URL.createObjectURL(blob);
							owned = true;
							bytes = blob.size;
						}
					}
					if (firstError || !this.current(sequence)) {
						this.releaseSideURL(url, owned);
						throw new DOMException("打印已取消", "AbortError");
					}
					this.urls.push({url, owned});
					totalBytes += bytes;
					const deferDecode = raster && sides.length > 8 || totalBytes > 32 * 1024 * 1024;
					const img = new Image(), section = document.createElement("section"), side = sides[i];
					img.decoding = deferDecode ? "async" : "sync";
					const loaded = deferDecode ? new Promise((resolve, reject) => {
						img.addEventListener("load", resolve, {once:true});
						img.addEventListener("error", () => reject(new Error("纸面加载失败")), {once:true});
					}) : null;
					img.src = url;
					section.append(img);
					section.style.cssText = `page:${sidePageNames[i]};width:${side.width}mm;height:${side.height}mm`;
					if (deferDecode) {
						if (!img.complete) await loaded;
					} else {
						await img.decode();
					}
					if (firstError || !this.current(sequence)) throw new DOMException("打印已取消", "AbortError");
					sections[i] = section;
					completed++;
					if (this.current(sequence)) this.status("正在准备纸面", true, completed, sides.length);
				}
			};
			const workers = Promise.all(Array.from({ length: Math.max(1, concurrency) }, () => runWorker().catch(err => {
				if (!firstError) firstError = err;
			})));
			this.workersPromise = workers;
			try {
				await workers;
			} finally {
				if (this.workersPromise === workers) this.workersPromise = null;
			}
			if (firstError) throw firstError;
			const printFrag = document.createDocumentFragment();
			printFrag.append(style);
			for (let i = 0; i < sections.length; i++) {
				if (sections[i]) printFrag.append(sections[i]);
			}
			this.root.replaceChildren(printFrag);
			await document.fonts.ready;
			if (!this.current(sequence)) throw new DOMException("打印已取消", "AbortError");
			if (this.el.Panel.open) {
				this.previousTitle = document.title;
				document.title = this.printTitle = context.name;
			}
			this.waiting = this.nativeHost ? "native" : "browser";
			this.nativePrintController = this.nativeHost ? new AbortController() : null;
			this.controls();
			this.status(job.deviceOptions ? "正在提交打印" : "正在打开打印", true);
			if (job.deviceOptions) {
				this.nativePrintSubmitted = true;
				const result = await this.nativeHost.call("print", {...job.deviceOptions, fingerprint:job.fingerprint}, this.nativePrintController.signal);
				this.nativePrintSubmitted = false;
				if (this.releasePrint === release && !this.aborting) this.finishPrint(result?.submitted ? "打印已提交" : "打印作业未被接受");
				if (this.current(sequence) && result?.submitted && job.manual && job.sides === "front") {
					if (job.backContent) { this.el.Sides.value = "back"; this.schedule(); }
					else this.status("背面为空白");
				}
			} else if (this.nativeHost) {
				const capabilities = await this.nativeHost.call("print.capabilities", {}, this.nativePrintController.signal);
				if (!this.current(sequence)) throw new DOMException("打印已取消", "AbortError");
				if (!capabilities.systemDialog) throw new Error("当前运行时不支持系统打印");
				if (!capabilities.dialogCompletion) {
					this.waiting = "browser";
					this.controls();
					this.watchBrowserPrint();
				}
				this.nativePrintSubmitted = true;
				await this.nativeHost.call("print.dialog", {kind:"system"}, this.nativePrintController.signal);
				this.nativePrintSubmitted = false;
				if (capabilities.dialogCompletion && this.releasePrint === release && !this.aborting) this.finishPrint("打印窗口已关闭");
			} else if (typeof window.print === "function") {
				this.watchBrowserPrint();
				window.print();
			}
			else throw new Error("当前浏览器不支持打印");
		} catch (error) {
			if (this.nativePrintSubmitted || this.nativePrintWait) await this.waitNativePrint();
			if (this.releasePrint === release && !this.aborting) this.finishPrint();
			if (this.current(sequence)) {
				this.status(error.name === "AbortError" ? "打印已取消" : error.message);
			}
		} finally {
			if (this.current(sequence)) {
				if (!this.waiting) this.running = false;
				this.controls();
			}
		}
	}

	async abortPrint() {
		if (this.aborting) return;
		this.aborting = true;
		this.el.Cancel.disabled = true;
		const exporting = this.running === "pdf";
		this.sequence++;
		if (this.context) this.cancel(this.context.tab);
		try {
			if (this.workersPromise) await this.workersPromise.catch(() => {});
			if (this.nativePrintSubmitted || this.nativePrintWait) {
				this.nativePrintController?.abort();
				await this.waitNativePrint();
			}
		} finally {
			this.aborting = false;
			this.finishPrint(exporting ? "导出已取消" : "打印已取消");
		}
	}

	finishPrint(message = "") {
		this.clearBrowserPrintWatch();
		this.nativePrintController = null;
		this.nativePrintSubmitted = false;
		if (this.previousTitle !== undefined) {
			if (document.title === this.printTitle) document.title = this.previousTitle;
			delete this.previousTitle;
		}
		if (this.releasePrint && this.root && this.root.dataset.printOwner === this.instanceId) {
			for (const img of this.root.querySelectorAll("img")) img.src = "";
			this.root.replaceChildren();
			delete this.root.dataset.printOwner;
		}
		for (const entry of this.urls) this.releaseSideURL(entry.url, entry.owned);
		this.urls = [];
		this.releasePrint?.();
		this.releasePrint = null;
		this.waiting = this.running = false;
		this.runningSequence = 0;
		if (this.pendingPreviewCleanup) {
			this.pendingPreviewCleanup = false;
			this.clearPreviewCache();
			this.clearPreviewURL();
		}
		if (this.pendingDiscardContexts.length) {
			const contexts = this.pendingDiscardContexts.splice(0);
			for (const context of contexts) {
				this.queue = this.queue.catch(() => {}).then(() => context.call("ofdgoDiscardPrint").catch(() => {}));
			}
		}
		if (this.destroyed) {
			window.removeEventListener("afterprint", this.afterPrint);
			return;
		}
		this.status(message);
		this.controls();
	}

	async pdf() {
		if (!this.layout || this.running) return;
		const sequence = this.sequence, context = this.context;
		const format = this.el.Format.value;
		const spec = {
			pdf: {ext:".pdf", description:"PDF", mime:"application/pdf"},
			xps: {ext:".xps", description:"XPS", mime:"application/vnd.ms-xpsdocument"},
			oxps: {ext:".oxps", description:"OXPS", mime:"application/oxps"}
		}[format];
		const name = `${sanitizeFileName(stripDocumentExtensions(context.name), "OFDGo")}-打印${spec.ext}`;
		this.running = "pdf";
		this.runningSequence = sequence;
		this.controls();
		this.status("正在生成文件", true);
		let file = null;
		try {
			file = this.savePicker ? await this.savePicker({suggestedName:name, types:[{description:spec.description, accept:{[spec.mime]:[spec.ext]}}]}) : null;
			if (!this.current(sequence)) return;
			if (file && this.detachOverwrittenSources) {
				await this.detachOverwrittenSources(file);
				if (!this.current(sequence)) return;
			}
			const result = await context.call("ofdgoPrintPDF", format, file);
			if (this.current(sequence)) {
				if (result.blob) await this.download(result.blob, result.mime, name);
				if (this.current(sequence)) this.status("文件已生成");
			}
		} catch (error) {
			if (this.current(sequence)) this.status(error.name === "AbortError" ? "导出已取消" : error.message);
		} finally {
			await this.release?.(file);
			if (this.running === "pdf" && this.runningSequence === sequence) {
				this.running = false;
				this.runningSequence = 0;
				if (!this.destroyed) this.controls();
			}
		}
	}

	close() {
		const context = this.context;
		this.remember();
		this.sequence++;
		clearTimeout(this.timer);
		if (context) this.cancel(context.tab);
		this.el.Preview.replaceChildren();
		this.context = null;
		if (this.waiting || this.workersPromise || this.aborting) {
			this.pendingPreviewCleanup = true;
			if (context) this.pendingDiscardContexts.push(context);
			return;
		}
		this.finishPrint();
		this.clearPreviewCache();
		this.clearPreviewURL();
		if (context) this.queue = this.queue.catch(() => {}).then(() => context.call("ofdgoDiscardPrint").catch(() => {}));
	}

	destroy() {
		this.destroyed = true;
		if (this.waiting !== "browser") this.clearBrowserPrintWatch();
		this.close();
		this.observer.disconnect();
		window.removeEventListener("beforeprint", this.beforePrint);
		if (this.waiting === "native") {
			this.nativePrintController?.abort();
			this.armDestroyedPrintTimeout();
			window.removeEventListener("afterprint", this.afterPrint);
		} else if (this.waiting === "browser") {
			this.armDestroyedPrintTimeout();
		} else {
			window.removeEventListener("afterprint", this.afterPrint);
		}
	}
}
